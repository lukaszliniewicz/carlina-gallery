// Package derivativewarming keeps a bounded, process-local working set of
// complete derivatives for recently ingested photographs. It is deliberately
// not a delivery cache controller: a signal is empty, every candidate is
// re-authorized in PostgreSQL, and later HTTP delivery performs its own checks.
package derivativewarming

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepublication"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	defaultBatchSize       = 256
	maxPagesPerReconcile   = 4
	reconcilePassTimeout   = 5 * time.Second
	continuationQuietDelay = 5 * time.Second
)

// Options are intentionally finite. A single service reads one object at a
// time; its database wakeup is only a prompt to reconcile durable state.
type Options struct {
	RecentWindow      time.Duration
	ReconcileInterval time.Duration
	DatabaseURL       string
	BatchSize         int
}

// Candidate contains private catalog facts. It never leaves this package or
// logs/telemetry; the cache key is immutable storage identity only.
type candidate struct {
	key          derivativecache.Key
	class        derivativecache.AdmissionClass
	createdAt    time.Time
	completedAt  time.Time
	derivativeID string
}

type frontier struct {
	completedAt  time.Time
	derivativeID string
}

type reconcileScan struct {
	newOnly   bool
	mark      frontier
	cursor    *candidate
	highWater frontier
	budget    admissionBudget
	retryable bool
	touched   []residentTouch
	cutoff    time.Time
}

// Service owns the post-publication reconciliation loop for one galleryd
// process. Nil/disabled cache construction is intentionally a no-op.
type Service struct {
	pool  *pgxpool.Pool
	cache *derivativecache.Cache
	store storage.ObjectStore
	opts  Options
	log   *slog.Logger

	mu       sync.Mutex
	frontier frontier
	awake    chan struct{}
	// Run is the sole owner of scan and fullRepairQueued. The scan is
	// process-local continuation state; PostgreSQL remains authoritative.
	scan             *reconcileScan
	fullRepairQueued bool
	// Test seams keep lifecycle ownership observable without opening a
	// PostgreSQL connection. Production always uses the concrete methods.
	listenFn           func(context.Context)
	reconcileFn        func(context.Context, bool)
	selectCandidatesFn func(context.Context, frontier, *candidate, time.Time) ([]candidate, error)
}

// New validates the narrow controller dependencies. It does not open a
// listener; Run owns that lifecycle and a dedicated database connection.
func New(pool *pgxpool.Pool, cache *derivativecache.Cache, store storage.ObjectStore, opts Options, logger *slog.Logger) (*Service, error) {
	if pool == nil || cache == nil || store == nil {
		return nil, fmt.Errorf("derivative cache warming requires database, cache, and derivative store")
	}
	if opts.RecentWindow < time.Hour || opts.RecentWindow > 365*24*time.Hour {
		return nil, fmt.Errorf("derivative cache warm recent window must be between 1h and 365d")
	}
	if opts.ReconcileInterval < 30*time.Second || opts.ReconcileInterval > 24*time.Hour {
		return nil, fmt.Errorf("derivative cache warm reconcile interval must be between 30s and 24h")
	}
	if opts.BatchSize == 0 {
		opts.BatchSize = defaultBatchSize
	}
	if opts.BatchSize < 1 || opts.BatchSize > defaultBatchSize {
		return nil, fmt.Errorf("derivative cache warm batch size must be between 1 and %d", defaultBatchSize)
	}
	if opts.DatabaseURL == "" {
		return nil, fmt.Errorf("derivative cache warming requires database URL")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{pool: pool, cache: cache, store: store, opts: opts, log: logger, awake: make(chan struct{}, 1)}, nil
}

// Enabled reports whether the backing cache is live. galleryd uses this to
// avoid starting a listener when the operator has disabled RAM caching.
func (service *Service) Enabled() bool {
	return service != nil && service.cache != nil && service.cache.Stats().Enabled
}

// Run performs a startup reconciliation, periodic repair, and best-effort
// LISTEN wakeups. Failure of LISTEN never stops reconciliation.
func (service *Service) Run(ctx context.Context) {
	if !service.Enabled() {
		return
	}
	service.runReconcile(ctx, false)
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		service.runListen(ctx)
	}()
	defer func() {
		service.scan = nil
		service.fullRepairQueued = false
		<-listenerDone
	}()
	ticker := time.NewTicker(service.opts.ReconcileInterval)
	defer ticker.Stop()
	continuationTimer := time.NewTimer(time.Hour)
	if !continuationTimer.Stop() {
		<-continuationTimer.C
	}
	defer continuationTimer.Stop()
	var continuationC <-chan time.Time
	resetContinuation := func() {
		if !continuationTimer.Stop() {
			select {
			case <-continuationTimer.C:
			default:
			}
		}
		continuationTimer.Reset(continuationQuietDelay)
		continuationC = continuationTimer.C
	}
	stopContinuation := func() {
		if !continuationTimer.Stop() {
			select {
			case <-continuationTimer.C:
			default:
			}
		}
		continuationC = nil
	}
	if service.hasPendingScan() {
		resetContinuation()
	}
	for {
		wakeC := service.awake
		if service.hasPendingScan() {
			// Keep one coalesced notification buffered until the current scan
			// completes; the continuation timer owns progress in the meantime.
			wakeC = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Notifications are the low-latency frontier path. The bounded
			// periodic pass is authoritative over the complete recent window:
			// it repairs commit-order races and late durable rows that a
			// completion frontier cannot represent.
			if service.hasPendingScan() {
				if service.scan.newOnly {
					service.fullRepairQueued = true
				}
				continue
			}
			service.runReconcile(ctx, false)
			if service.hasPendingScan() {
				resetContinuation()
			} else {
				stopContinuation()
			}
		case <-wakeC:
			service.runReconcile(ctx, true)
			if service.hasPendingScan() {
				resetContinuation()
			} else {
				stopContinuation()
			}
		case <-continuationC:
			continuationC = nil
			service.runReconcile(ctx, false)
			if service.hasPendingScan() {
				resetContinuation()
				continue
			}
			if service.fullRepairQueued && ctx.Err() == nil {
				service.fullRepairQueued = false
				service.runReconcile(ctx, false)
				if service.hasPendingScan() {
					resetContinuation()
				} else {
					stopContinuation()
				}
			} else {
				service.fullRepairQueued = false
				stopContinuation()
			}
		}
	}
}

func (service *Service) runListen(ctx context.Context) {
	if service.listenFn != nil {
		service.listenFn(ctx)
		return
	}
	service.listen(ctx)
}

func (service *Service) runReconcile(ctx context.Context, newOnly bool) {
	if service.reconcileFn != nil {
		service.reconcileFn(ctx, newOnly)
		return
	}
	service.reconcile(ctx, newOnly)
}

func (service *Service) wake() {
	select {
	case service.awake <- struct{}{}:
	default: // PostgreSQL notifications are intentionally coalesced.
	}
}

func (service *Service) listen(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		connection, err := pgx.Connect(ctx, service.opts.DatabaseURL)
		if err == nil {
			_, err = connection.Exec(ctx, "LISTEN "+derivativepublication.Channel)
		}
		if err == nil {
			backoff = time.Second
			for ctx.Err() == nil {
				_, err = connection.WaitForNotification(ctx)
				if err != nil {
					break
				}
				service.wake()
			}
		}
		if connection != nil {
			closeContext, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = connection.Close(closeContext)
			closeCancel()
		}
		if ctx.Err() != nil {
			return
		}
		// Connection details and errors can contain private network facts; keep
		// operator logs closed and let the periodic reconciler retain correctness.
		service.log.Warn("derivative cache warming listener unavailable; reconciliation continues")
		wait := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
		if backoff < time.Minute {
			backoff *= 2
			if backoff > time.Minute {
				backoff = time.Minute
			}
		}
	}
}

func (service *Service) reconcile(ctx context.Context, newOnly bool) {
	if ctx.Err() != nil {
		service.scan = nil
		service.fullRepairQueued = false
		return
	}
	if !service.Enabled() {
		return
	}
	if service.scan == nil {
		service.mu.Lock()
		mark := service.frontier
		service.mu.Unlock()
		if !newOnly {
			mark = frontier{}
		}
		service.scan = &reconcileScan{
			newOnly:   newOnly,
			mark:      mark,
			highWater: mark,
			budget:    service.admissionBudget(newOnly),
			cutoff:    time.Now().Add(-service.opts.RecentWindow).UTC(),
		}
	}
	service.advanceScan(ctx)
}

func (service *Service) hasPendingScan() bool {
	return service.scan != nil
}

func (service *Service) advanceScan(ctx context.Context) {
	scan := service.scan
	if scan == nil {
		return
	}
	passCtx, cancel := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancel()

	pagesProcessed := 0
	for pagesProcessed < maxPagesPerReconcile {
		if ctx.Err() != nil {
			scan.touched = service.retouchNewestFirst(scan.touched)
			service.scan = nil
			service.fullRepairQueued = false
			return
		}
		pagesProcessed++
		candidates, err := service.selectCandidates(passCtx, scan.mark, scan.cursor, scan.cutoff)
		if err != nil {
			if ctx.Err() != nil {
				scan.touched = service.retouchNewestFirst(scan.touched)
				service.scan = nil
				service.fullRepairQueued = false
				return
			}
			service.log.Warn("derivative cache warming reconciliation unavailable")
			scan.touched = service.retouchNewestFirst(scan.touched)
			return
		}
		if len(candidates) == 0 {
			service.finishScan(scan)
			return
		}

		for index := range candidates {
			if ctx.Err() != nil {
				scan.touched = service.retouchNewestFirst(scan.touched)
				service.scan = nil
				service.fullRepairQueued = false
				return
			}
			if passCtx.Err() != nil {
				scan.touched = service.retouchNewestFirst(scan.touched)
				return
			}
			candidate := candidates[index]
			batchRetryable, batchTouched, processed := service.admitCandidatePage(
				passCtx, candidates[index:index+1], 0, &scan.budget,
			)
			scan.retryable = scan.retryable || batchRetryable
			scan.touched = append(scan.touched, batchTouched...)
			if processed == 0 {
				// The page suffix is deliberately discarded at a yield. Re-select
				// it on continuation so current PostgreSQL authority is rechecked.
				scan.touched = service.retouchNewestFirst(scan.touched)
				return
			}
			scan.cursor = &candidate
			scan.highWater = laterFrontier(scan.highWater, candidate)
			if ctx.Err() != nil {
				scan.touched = service.retouchNewestFirst(scan.touched)
				service.scan = nil
				service.fullRepairQueued = false
				return
			}
			if passCtx.Err() != nil {
				// An attempted candidate, including a cancelled read, is accounted
				// once. The next selection starts after it and retries it only if a
				// later fresh scan is needed because this scan is retryable.
				scan.touched = service.retouchNewestFirst(scan.touched)
				return
			}
		}

		if len(candidates) < service.opts.BatchSize {
			service.finishScan(scan)
			return
		}
		if passCtx.Err() != nil {
			scan.touched = service.retouchNewestFirst(scan.touched)
			return
		}
	}
	scan.touched = service.retouchNewestFirst(scan.touched)
}

func (service *Service) finishScan(scan *reconcileScan) {
	scan.touched = service.retouchNewestFirst(scan.touched)
	if service.scan != scan {
		return
	}
	if !scan.retryable {
		// The selector orders by revision creation time, not completion order.
		// Publish only after every candidate reached a terminal outcome.
		service.publishFrontier(scan.highWater)
	}
	service.scan = nil
}

// admitCandidates returns true when any candidate needs a future retry. A
// retryable outcome intentionally prevents publication of the whole scan's
// high-water frontier: ordering is by revision creation time, so advancing
// only around one failed candidate could hide another completion below it.
type residentTouch struct {
	key   derivativecache.Key
	class derivativecache.AdmissionClass
}

func (service *Service) admitCandidates(ctx context.Context, candidates []candidate, budget *admissionBudget) (retryable bool, touched []residentTouch) {
	retryable, touched, next := service.admitCandidatePage(ctx, candidates, 0, budget)
	if next < len(candidates) {
		// The legacy helper is all-or-one-page. An interrupted page is
		// retryable to callers that do not retain its unprocessed suffix.
		retryable = true
	}
	return retryable, touched
}

func (service *Service) admitCandidatePage(ctx context.Context, candidates []candidate, start int, budget *admissionBudget) (retryable bool, touched []residentTouch, next int) {
	next = start
	for next < len(candidates) {
		if ctx.Err() != nil {
			return retryable, touched, next
		}
		candidate := candidates[next]
		if candidate.key.Bytes > budget.remaining(candidate.class) {
			// Deliberately bounded: this candidate is older than bytes already
			// reserved for this pass, not a failed cache fill.
			next++
			continue
		}
		// Charge every selected candidate, including an already-resident one,
		// before considering later/older rows. The authoritative pass models
		// the desired newest byte-bounded set, not just new store reads.
		budget.consume(candidate.class, candidate.key.Bytes)
		if residentClass, found := service.cache.Inspect(candidate.key); found {
			// Inspect deliberately does not touch LRU. Keep repeated same-class
			// reconciliation equally inert: newest-first scanning must not make
			// older residents appear newer merely because they were rechecked.
			if residentClass != candidate.class && service.cache.SetClass(candidate.key, candidate.class) != nil {
				retryable = true
			} else if residentClass != candidate.class {
				touched = append(touched, residentTouch{key: candidate.key, class: candidate.class})
			}
			next++
			continue
		}
		// Charge before I/O, not after Commit. A corrupt or temporarily missing
		// object remains retryable on the next bounded pass, but cannot make one
		// low-priority reconciliation read an unbounded recent cohort.
		if service.fill(ctx, candidate) {
			touched = append(touched, residentTouch{key: candidate.key, class: candidate.class})
		} else {
			// BeginFill contention/insufficient capacity and every open/read/hash/
			// close failure are retryable. Do not loop inside this reconciliation:
			// the next signal or bounded ticker gets a fresh chance.
			retryable = true
		}
		// An attempted candidate consumes its byte budget exactly once, even if
		// its bounded store read was cancelled partway through.
		next++
	}
	return retryable, touched, next
}

// retouchNewestFirst reverses the selector's newest-to-oldest processing
// order before touching LRU. Cache insertion is push-front, so this final
// no-I/O pass makes the newest admitted/reclassified derivative most recent
// and leaves same-class rechecks entirely inert.
func (service *Service) retouchNewestFirst(touched []residentTouch) []residentTouch {
	retained := touched[:0]
	for _, entry := range touched {
		class, found := service.cache.Inspect(entry.key)
		if found && class == entry.class {
			retained = append(retained, entry)
		}
	}
	for index := len(retained) - 1; index >= 0; index-- {
		entry := retained[index]
		_ = service.cache.SetClass(entry.key, entry.class)
	}
	return retained
}

type admissionBudget struct{ small, lightbox int64 }

func (service *Service) admissionBudget(newOnly bool) admissionBudget {
	stats := service.cache.Stats()
	if newOnly {
		// A wakeup may replace up to one protected working set per class. This
		// is what makes a fresh curation cohort displace stale residency while
		// bounding a coalesced 1000-photo publication burst.
		return admissionBudget{small: stats.CurationSmallTarget, lightbox: stats.CurationLightboxTarget}
	}
	return admissionBudget{
		// An authoritative pass defines the desired newest byte-bounded set,
		// not merely the currently vacant portion of it. Residents consume
		// their class budget in admitCandidates just like cache misses, so a
		// late-committed newer candidate can replace stale residency.
		small:    stats.CurationSmallTarget,
		lightbox: stats.CurationLightboxTarget,
	}
}

func (budget admissionBudget) remaining(class derivativecache.AdmissionClass) int64 {
	if class == derivativecache.CurationLightbox {
		return budget.lightbox
	}
	return budget.small
}

func (budget *admissionBudget) consume(class derivativecache.AdmissionClass, bytes int64) {
	if class == derivativecache.CurationLightbox {
		budget.lightbox -= bytes
		return
	}
	budget.small -= bytes
}

func (service *Service) publishFrontier(value frontier) {
	service.mu.Lock()
	defer service.mu.Unlock()
	if value.completedAt.After(service.frontier.completedAt) ||
		(value.completedAt.Equal(service.frontier.completedAt) && value.derivativeID > service.frontier.derivativeID) {
		service.frontier = value
	}
}

func laterFrontier(current frontier, candidate candidate) frontier {
	if candidate.completedAt.After(current.completedAt) ||
		(candidate.completedAt.Equal(current.completedAt) && candidate.derivativeID > current.derivativeID) {
		return frontier{completedAt: candidate.completedAt, derivativeID: candidate.derivativeID}
	}
	return current
}

func (service *Service) fill(ctx context.Context, candidate candidate) bool {
	fill, err := service.cache.BeginFill(candidate.key, candidate.class)
	if err != nil {
		return false // full/in-flight/oversize entries are ordinary bounded outcomes.
	}
	committed := false
	defer func() {
		if !committed {
			fill.Abort()
		}
	}()
	result, err := service.store.Open(ctx, candidate.key.ObjectKey, 0, candidate.key.Bytes)
	if err != nil {
		return false
	}
	if result.Offset != 0 || result.Length != candidate.key.Bytes || result.Object.Bytes != candidate.key.Bytes {
		_ = result.Reader.Close()
		return false
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(fill, hash), result.Reader)
	closeErr := result.Reader.Close()
	if err != nil || closeErr != nil || written != candidate.key.Bytes {
		return false
	}
	var expected [sha256.Size]byte
	copy(expected[:], candidate.key.SHA256[:])
	if hex.EncodeToString(hash.Sum(nil)) != hex.EncodeToString(expected[:]) {
		return false
	}
	if err := fill.Commit(); err != nil {
		return false
	}
	committed = true
	return true
}

func (service *Service) selectCandidates(ctx context.Context, mark frontier, cursor *candidate, cutoff time.Time) (result []candidate, err error) {
	if service.selectCandidatesFn != nil {
		return service.selectCandidatesFn(ctx, mark, cursor, cutoff)
	}
	stats := service.cache.Stats()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin derivative cache warm selection: %w", err)
	}
	var rows pgx.Rows
	defer func() {
		if rows != nil {
			rows.Close()
		}
		rollbackCtx, cancel := context.WithTimeout(context.Background(), reconcilePassTimeout)
		rollbackErr := tx.Rollback(rollbackCtx)
		cancel()
		if err == nil && rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			result = nil
			err = fmt.Errorf("roll back derivative cache warm selection: %w", rollbackErr)
		}
	}()
	// OFFSET 0 fences the measured quadratic plan into unique-witness lookups;
	// the lateral lookups preserve the exact join predicates and add no filter.
	rows, err = tx.Query(ctx, `
		WITH candidates AS (
			SELECT derivative.derivative_id::text, derivative.completed_at,
				blob.object_key, store.backend_key, blob.sha256, blob.byte_length,
				recipe.recipe_key, format.format_key,
				CASE recipe.recipe_key WHEN 'lightbox' THEN definition.preferred_format ELSE definition.catalogue_format END AS preferred_format,
				COALESCE(array_position(string_to_array(NULLIF(definition.fallback_formats, ''), ','), format.format_key), 999) AS fallback_rank,
				revision.revision_id::text, revision.created_at
			FROM carlina.derivatives AS derivative
			JOIN LATERAL (SELECT witness.* FROM carlina.asset_revisions AS witness WHERE witness.revision_id=derivative.revision_id AND witness.asset_id=derivative.asset_id AND witness.library_id=derivative.library_id OFFSET 0) AS revision ON true
			JOIN carlina.assets AS asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
			JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
			JOIN carlina.libraries AS library ON library.library_id=derivative.library_id
			JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id=library.library_id AND binding.binding_id=derivative.derivative_policy_binding_id AND binding.generation=derivative.derivative_policy_binding_generation
			JOIN carlina.derivative_policies AS policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest AND policy.version=$1
			JOIN carlina.derivative_policy_v3_definitions AS definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest
			JOIN carlina.derivative_variants AS variant ON variant.variant_id=derivative.variant_id AND variant.policy_id=policy.policy_id AND variant.generator_contract=$2
			JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=policy.policy_id
			JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id AND format.policy_id=policy.policy_id
			JOIN LATERAL (SELECT witness.* FROM carlina.blobs AS witness WHERE witness.blob_id=derivative.blob_id AND witness.library_id=derivative.library_id OFFSET 0) AS blob ON true
			JOIN carlina.stores AS store ON store.store_id=blob.store_id
			WHERE derivative.completed_at IS NOT NULL AND derivative.blob_id IS NOT NULL
			  AND revision.created_at >= $3::timestamptz
			  AND revision.state='ready' AND asset.state='active' AND asset.current_revision_id=revision.revision_id
			  AND asset.focal_revision=derivative.source_focal_revision
			  AND blob.state='available' AND blob.purpose='derivative' AND store.state IN ('active','read_only')
			  AND library.derivative_store_id=store.store_id
			  AND store.backend_key=$11
			  AND recipe.recipe_key IN ('dense','tile','catalogue','lightbox')
			  AND blob.byte_length > 0 AND blob.byte_length <= $4
			  AND (format.format_key=CASE recipe.recipe_key WHEN 'lightbox' THEN definition.preferred_format ELSE definition.catalogue_format END
			       OR array_position(string_to_array(NULLIF(definition.fallback_formats, ''), ','), format.format_key) IS NOT NULL)
			  AND `+access.CurrentAssetSourceVisibilitySQL+`
		), preferred AS (
			SELECT DISTINCT ON (revision_id, recipe_key) *
			FROM candidates
			ORDER BY revision_id, recipe_key,
				CASE WHEN format_key = preferred_format THEN 0 ELSE fallback_rank END,
				completed_at DESC, derivative_id DESC
		)
		SELECT derivative_id, created_at, completed_at, object_key, backend_key, sha256, byte_length, recipe_key
		FROM preferred
		WHERE ($5::timestamptz IS NULL OR completed_at>$5 OR (completed_at=$5 AND derivative_id>$6))
		  AND ($8::timestamptz IS NULL OR created_at<$8 OR (created_at=$8 AND (completed_at<$9 OR (completed_at=$9 AND derivative_id<$10))))
		ORDER BY created_at DESC, completed_at DESC, derivative_id DESC
		LIMIT $7
	`, pgx.QueryExecModeExec, derivativepolicy.Version, derivativepolicy.RenderContract, cutoff, stats.MaxEntry,
		nullableFrontier(mark.completedAt), mark.derivativeID, service.opts.BatchSize,
		nullableCursorCreated(cursor), nullableCursorCompleted(cursor), nullableCursorID(cursor), service.store.BackendKey())
	if err != nil {
		return nil, fmt.Errorf("select derivative cache warm candidates: %w", err)
	}
	result = make([]candidate, 0, service.opts.BatchSize)
	for rows.Next() {
		var entry candidate
		var objectKey, backendKey, shaText, recipe string
		if err := rows.Scan(&entry.derivativeID, &entry.createdAt, &entry.completedAt, &objectKey, &backendKey, &shaText, &entry.key.Bytes, &recipe); err != nil {
			return nil, fmt.Errorf("scan derivative cache warm candidate: %w", err)
		}
		decoded, err := hex.DecodeString(shaText)
		if err != nil || len(decoded) != sha256.Size {
			return nil, errors.New("invalid derivative cache warm candidate")
		}
		copy(entry.key.SHA256[:], decoded)
		entry.key.ObjectKey, entry.key.BackendKey = objectKey, backendKey
		switch recipe {
		case "lightbox":
			entry.class = derivativecache.CurationLightbox
		case "dense", "tile", "catalogue":
			entry.class = derivativecache.CurationSmall
		default:
			return nil, errors.New("invalid derivative cache warm recipe")
		}
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate derivative cache warm candidates: %w", err)
	}
	return result, nil
}

func nullableFrontier(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func nullableCursorCreated(cursor *candidate) any {
	if cursor == nil {
		return nil
	}
	return cursor.createdAt
}

func nullableCursorCompleted(cursor *candidate) any {
	if cursor == nil {
		return nil
	}
	return cursor.completedAt
}

func nullableCursorID(cursor *candidate) any {
	if cursor == nil {
		return nil
	}
	return cursor.derivativeID
}
