package catalog

// Historical derivative preparation is intentionally a small, private
// aggregate.  It records the authority observed for a bounded catalogue page
// and hands rendering to the already-fenced derivative-operation worker.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	DerivativePreparationJobKind                    = "media.derivative_preparation"
	DerivativePreparationExecutionProjectionJobKind = "media.derivative_preparation_execution_projection"
	derivativePreparationFreezeBatch                = 250
	derivativePreparationScheduleBatch              = 50
	derivativePreparationExecutionProjectionBatch   = 250
)

// derivativePreparationRawFrontierSQL is deliberately shared with the scale
// acceptance: it is the authoritative bounded keyset discovery shape, before
// any visibility/authority hydration joins.
const derivativePreparationRawFrontierSQL = `SELECT frontier.revision_id::text AS revision_id_text,frontier.created_at FROM carlina.asset_revisions frontier WHERE frontier.library_id=$1::uuid AND frontier.state='ready' AND (($2::timestamptz IS NULL) OR (frontier.created_at,frontier.revision_id)<=($2::timestamptz,$3::uuid)) AND (($4::timestamptz IS NULL) OR (frontier.created_at,frontier.revision_id)>($4::timestamptz,$5::uuid)) ORDER BY frontier.created_at,frontier.revision_id LIMIT $6`

// derivativePreparationExecutionSQL is the entire Status execution read.
// It is intentionally bounded to one latest-run projection row and its 64
// fixed shards; per-work source/currentness rechecks belong only to the
// durable projector page.
const derivativePreparationExecutionSQL = `
	SELECT projection.state,projection.observed_visibility_generation,epoch.generation,
		COALESCE(sum(shard.queued_count),0),COALESCE(sum(shard.running_count),0),
		COALESCE(sum(shard.partial_count),0),COALESCE(sum(shard.completed_count),0),
		COALESCE(sum(shard.failed_count),0),COALESCE(sum(shard.superseded_count),0)
	FROM carlina.library_derivative_preparation_states state
	JOIN carlina.library_derivative_preparation_execution_states projection ON projection.run_id=state.latest_run_id
	JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=state.library_id
	LEFT JOIN carlina.library_derivative_preparation_execution_shards shard ON shard.run_id=projection.run_id
	WHERE state.library_id=$1::uuid
	GROUP BY projection.state,projection.observed_visibility_generation,epoch.generation`

// derivativePreparationMeasurementsSQL is the private, on-demand Schema 58
// observation read.  Unlike Status, it deliberately examines the latest exact
// workset: it derives measurements from immutable scheduled-operation
// provenance and the durable job/attempt ledger.  A clean current Schema 57
// projection is a mandatory gate, so source or authority changes make this
// result unavailable until the bounded reprojector has revalidated the run.
//
// The member and attempt aggregates are set based.  Do not replace them with
// per-operation probes: a user-triggered report can be O(the exact run), but
// must remain one snapshot query rather than an N+1 traversal.
const derivativePreparationMeasurementsSQL = `
	WITH clean_projection AS MATERIALIZED (
		SELECT projection.run_id,projection.library_id,projection.observed_visibility_generation
		FROM carlina.library_derivative_preparation_states state
		JOIN carlina.library_derivative_preparation_execution_states projection
		  ON projection.run_id=state.latest_run_id AND projection.library_id=state.library_id
		JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch
		  ON epoch.library_id=state.library_id
		WHERE state.library_id=$1::uuid
		  AND projection.state='clean'
		  AND projection.observed_visibility_generation=epoch.generation
	), exact_execution_items AS MATERIALIZED (
		-- Preserve the run/ordinal order supplied by the primary key. Besides
		-- bounding this one-run snapshot, that prevents a half-table parallel
		-- execution-item scan when unrelated historical runs share the library.
		SELECT item.run_id,item.ordinal,item.library_id,item.operation_id,item.bucket,item.visibility_generation
		FROM carlina.library_derivative_preparation_execution_items item
		WHERE item.run_id=(SELECT run_id FROM clean_projection)
		  AND item.library_id=(SELECT library_id FROM clean_projection)
		  AND item.visibility_generation=(SELECT observed_visibility_generation FROM clean_projection)
		ORDER BY item.run_id,item.ordinal
	), causal AS MATERIALIZED (
		SELECT projection.run_id,projection.library_id,projection.observed_visibility_generation,
		       item.ordinal,item.bucket,work.asset_id,work.revision_id,work.source_blob_id,
		       work.source_sha256,work.focal_revision,work.plan_digest,
		       run.derivative_policy_binding_id,run.derivative_policy_binding_generation,
		       operation.operation_id,operation.target_count,operation.job_id,
		       job.state AS job_state,job.attempt_count,job.created_at AS job_created_at
		FROM clean_projection projection
		JOIN exact_execution_items item
		  ON item.run_id=projection.run_id AND item.library_id=projection.library_id
		     AND item.visibility_generation=projection.observed_visibility_generation
		JOIN carlina.library_derivative_preparation_work_items work
		  ON work.run_id=item.run_id AND work.ordinal=item.ordinal
		     AND work.library_id=item.library_id AND work.operation_id=item.operation_id
		     AND work.classification='scheduled'
		JOIN carlina.library_derivative_preparation_runs run
		  ON run.run_id=work.run_id AND run.library_id=work.library_id
		JOIN carlina.derivative_operations operation
		  ON operation.operation_id=work.operation_id
		     AND operation.library_id=work.library_id AND operation.asset_id=work.asset_id
		     AND operation.revision_id=work.revision_id
		     AND operation.derivative_policy_binding_id=run.derivative_policy_binding_id
		     AND operation.derivative_policy_binding_generation=run.derivative_policy_binding_generation
		     AND operation.plan_digest=work.plan_digest
		     AND operation.source_focal_revision=work.focal_revision
		     AND operation.source_blob_id=work.source_blob_id AND operation.source_sha256=work.source_sha256
		JOIN carlina.jobs job
		  ON job.job_id=operation.job_id
		     AND job.queue='media' AND job.kind='media.derivative_operation'
		     AND job.payload=jsonb_build_object('operation_id',operation.operation_id::text)
	), member_evidence AS MATERIALIZED (
		SELECT causal.operation_id,causal.bucket,causal.job_state,causal.target_count,causal.attempt_count,
		       count(member.derivative_id) AS member_count,
		       count(planned.variant_id) AS planned_count,
		       bool_and(
		         member.library_id=causal.library_id AND member.asset_id=causal.asset_id
		         AND member.revision_id=causal.revision_id
		         AND member.source_focal_revision=causal.focal_revision
		         AND member.derivative_policy_binding_id=causal.derivative_policy_binding_id
		         AND member.derivative_policy_binding_generation=causal.derivative_policy_binding_generation
		         AND member.variant_id=planned.variant_id AND member.ordinal=planned.variant_ordinal
		         AND member.service_level=planned.service_level
		       ) AS exact_member_plan,
		       bool_and(
		         member.blob_id IS NOT NULL AND blob.blob_id IS NOT NULL
		         AND blob.library_id=causal.library_id AND blob.purpose='derivative'
		         AND blob.state='available'
		       ) AS all_published_available,
		       COALESCE(sum(blob.byte_length),0) AS published_output_bytes
		FROM causal
		LEFT JOIN carlina.derivatives member ON member.operation_id=causal.operation_id
		LEFT JOIN carlina.library_derivative_preparation_work_item_variants planned
		  ON planned.run_id=causal.run_id AND planned.work_ordinal=causal.ordinal
		     AND planned.variant_id=member.variant_id AND planned.variant_ordinal=member.ordinal
		     AND planned.service_level=member.service_level
		LEFT JOIN carlina.blobs blob ON blob.blob_id=member.blob_id AND blob.library_id=member.library_id
		GROUP BY causal.operation_id,causal.bucket,causal.job_state,causal.target_count,causal.attempt_count
	), attempt_evidence AS MATERIALIZED (
		SELECT causal.operation_id,
		       count(attempt.job_id) AS attempt_rows,
		       min(attempt.attempt_number) AS first_attempt,
		       max(attempt.attempt_number) AS last_attempt,
		       bool_and(
		         attempt.status IN ('retryable','lease_expired','succeeded')
		         AND attempt.finished_at IS NOT NULL AND attempt.finished_at>=attempt.started_at
		         AND attempt.started_at>=causal.job_created_at
		       ) AS complete_terminal_attempts,
		       max(attempt.attempt_number) FILTER (WHERE attempt.status='succeeded') AS succeeded_attempt,
		       min((extract(epoch FROM attempt.started_at-causal.job_created_at)*1000)::bigint) AS queue_wait_ms,
		       COALESCE(sum((extract(epoch FROM attempt.finished_at-attempt.started_at)*1000)::bigint),0) AS worker_elapsed_ms
		FROM causal
		LEFT JOIN carlina.job_attempts attempt ON attempt.job_id=causal.job_id
		GROUP BY causal.operation_id,causal.attempt_count,causal.job_created_at
	), eligible AS (
		-- The independent evidence aggregates are each O(the exact run).  Never
		-- join either one back through causal: that would invite a 140k nested
		-- loop of random probes under a badly underestimated CTE.  A FULL JOIN
		-- preserves fail-closed behavior if a malformed row reaches only one
		-- evidence branch.
		SELECT member.operation_id,member.bucket,member.job_state,member.target_count,member.attempt_count,
		       member.member_count,member.planned_count,member.exact_member_plan,
		       member.all_published_available,member.published_output_bytes,
		       attempt.attempt_rows,attempt.first_attempt,attempt.last_attempt,
		       attempt.complete_terminal_attempts,attempt.succeeded_attempt,
		       attempt.queue_wait_ms,attempt.worker_elapsed_ms
		FROM member_evidence member
		FULL JOIN attempt_evidence attempt ON attempt.operation_id=member.operation_id
	), classified AS (
		SELECT *,
		       (
		         member_count=target_count AND planned_count=target_count AND exact_member_plan
		       ) AS exact_member_shape,
		       (
		         bucket='completed' AND job_state='succeeded'
		         AND member_count=target_count AND planned_count=target_count AND exact_member_plan
		         AND all_published_available
		         AND attempt_rows=attempt_count AND first_attempt=1 AND last_attempt=attempt_count
		         AND complete_terminal_attempts AND succeeded_attempt=attempt_count
		         AND queue_wait_ms>=0 AND worker_elapsed_ms>=0
		       ) AS completed,
		       (
		         bucket='failed' AND job_state IN ('dead','cancelled')
		         AND member_count=target_count AND planned_count=target_count AND exact_member_plan
		       ) AS failed
		FROM eligible
	)
	SELECT CASE WHEN count(*) FILTER (WHERE completed)>0 THEN 'observed' ELSE 'unavailable' END,
	       count(*) FILTER (WHERE completed),
	       count(*) FILTER (WHERE failed),
	       COALESCE(sum(published_output_bytes) FILTER (WHERE completed),0)::text,
	       (percentile_disc(0.5) WITHIN GROUP (ORDER BY queue_wait_ms) FILTER (WHERE completed))::bigint,
	       (percentile_disc(0.95) WITHIN GROUP (ORDER BY queue_wait_ms) FILTER (WHERE completed))::bigint,
	       (percentile_disc(0.5) WITHIN GROUP (ORDER BY worker_elapsed_ms) FILTER (WHERE completed))::bigint,
	       (percentile_disc(0.95) WITHIN GROUP (ORDER BY worker_elapsed_ms) FILTER (WHERE completed))::bigint
	FROM classified`

var (
	ErrDerivativePreparationAccessDenied = errors.New("historical derivative preparation is not permitted")
	ErrDerivativePreparationInvalidInput = errors.New("historical derivative preparation input is invalid")
	ErrDerivativePreparationGeneration   = errors.New("historical derivative preparation generation does not match")
	ErrDerivativePreparationReplay       = errors.New("historical derivative preparation idempotency key conflicts")
	ErrDerivativePreparationNoRun        = errors.New("historical derivative preparation has no matching run")
	// ErrDerivativePreparationMeasurementsRateLimited is intentionally a
	// fact-free admission result. Callers may only use the typed retry value.
	ErrDerivativePreparationMeasurementsRateLimited = errors.New("historical derivative preparation measurements are rate limited")
)

// DerivativePreparationMeasurementsRateLimitError carries the sole safe
// admission detail: a whole-number retry delay. It never names a library,
// user, workset, or measurement state.
type DerivativePreparationMeasurementsRateLimitError struct {
	RetryAfterSeconds int64
}

func (err *DerivativePreparationMeasurementsRateLimitError) Error() string {
	return ErrDerivativePreparationMeasurementsRateLimited.Error()
}

func (err *DerivativePreparationMeasurementsRateLimitError) Unwrap() error {
	return ErrDerivativePreparationMeasurementsRateLimited
}

const derivativePreparationMeasurementsAdmissionWindowDuration = time.Minute

type derivativePreparationMeasurementsAdmissionWindow struct {
	started time.Time
	count   int32
}

// derivativePreparationMeasurementsGate bounds the one deliberately-expensive
// measurement report in this process. Authorization always precedes admission,
// so rejected foreign/revoked callers cannot learn its availability or consume
// its budget.
type derivativePreparationMeasurementsGate struct {
	mutex       sync.Mutex
	now         func() time.Time
	perMinute   int32
	concurrency chan struct{}
	windows     map[string]derivativePreparationMeasurementsAdmissionWindow
	operations  uint64
}

func newDerivativePreparationMeasurementsGate(perMinute, concurrency int32, now func() time.Time) *derivativePreparationMeasurementsGate {
	if perMinute < 1 {
		perMinute = 6
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if now == nil {
		now = time.Now
	}
	return &derivativePreparationMeasurementsGate{
		now: now, perMinute: perMinute, concurrency: make(chan struct{}, concurrency),
		windows: make(map[string]derivativePreparationMeasurementsAdmissionWindow),
	}
}

func (gate *derivativePreparationMeasurementsGate) acquire(userID string) (func(), error) {
	select {
	case gate.concurrency <- struct{}{}:
	default:
		return func() {}, &DerivativePreparationMeasurementsRateLimitError{RetryAfterSeconds: 1}
	}
	release := func() { <-gate.concurrency }
	now := gate.now().UTC()
	windowStart := now.Truncate(derivativePreparationMeasurementsAdmissionWindowDuration)
	gate.mutex.Lock()
	defer gate.mutex.Unlock()
	window := gate.windows[userID]
	if window.started.IsZero() || !window.started.Equal(windowStart) {
		window = derivativePreparationMeasurementsAdmissionWindow{started: windowStart}
	}
	if window.count >= gate.perMinute {
		retry := window.started.Add(derivativePreparationMeasurementsAdmissionWindowDuration).Sub(now)
		seconds := int64((retry + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		release()
		return func() {}, &DerivativePreparationMeasurementsRateLimitError{RetryAfterSeconds: seconds}
	}
	window.count++
	gate.windows[userID] = window
	gate.operations++
	if gate.operations%256 == 0 && len(gate.windows) > 1024 {
		for id, candidate := range gate.windows {
			if now.Sub(candidate.started) >= 2*derivativePreparationMeasurementsAdmissionWindowDuration || now.Before(candidate.started) {
				delete(gate.windows, id)
			}
		}
	}
	return release, nil
}

type DerivativePreparationActor struct{ UserID, SessionID, CSRFHash, RequestID string }
type DerivativePreparationInput struct {
	ExpectedGeneration int64
	IdempotencyKey     string
	PreparationMode    string
}
type DerivativePreparationProgress struct {
	Examined     int64 `json:"examined"`
	Frozen       int64 `json:"frozen"`
	Processed    int64 `json:"processed"`
	Scheduled    int64 `json:"scheduled"`
	AlreadyReady int64 `json:"already_ready"`
	Stale        int64 `json:"stale"`
	Ineligible   int64 `json:"ineligible"`
}
type DerivativePreparationExecutionProgress struct {
	State      string `json:"state"`
	Queued     int64  `json:"queued"`
	Running    int64  `json:"running"`
	Partial    int64  `json:"partial"`
	Completed  int64  `json:"completed"`
	Failed     int64  `json:"failed"`
	Superseded int64  `json:"superseded"`
}
type DerivativePreparationDurationDistribution struct {
	Samples int64 `json:"samples"`
	P50MS   int64 `json:"p50_ms"`
	P95MS   int64 `json:"p95_ms"`
}
type DerivativePreparationMeasurements struct {
	State                string                                     `json:"state"`
	CompletedOperations  int64                                      `json:"completed_operations"`
	FailedOperations     int64                                      `json:"failed_operations"`
	PublishedOutputBytes string                                     `json:"published_output_bytes"`
	QueueWait            *DerivativePreparationDurationDistribution `json:"queue_wait,omitempty"`
	WorkerElapsed        *DerivativePreparationDurationDistribution `json:"worker_elapsed,omitempty"`
}
type DerivativePreparationRun struct {
	State       string                                  `json:"state"`
	Progress    DerivativePreparationProgress           `json:"progress"`
	Execution   *DerivativePreparationExecutionProgress `json:"execution,omitempty"`
	Readiness   *DerivativePreparationReadiness         `json:"readiness,omitempty"`
	Preparation *DerivativePreparationOptions           `json:"preparation,omitempty"`
}
type DerivativePreparationStatus struct {
	Generation int64                     `json:"generation"`
	Run        *DerivativePreparationRun `json:"run,omitempty"`
	Replayed   bool                      `json:"replayed,omitempty"`
}
type DerivativePreparationService interface {
	DerivativePreparationStatus(context.Context, DerivativePreparationActor, string) (DerivativePreparationStatus, error)
	DerivativePreparationMeasurements(context.Context, DerivativePreparationActor, string) (DerivativePreparationMeasurements, error)
	StartDerivativePreparation(context.Context, DerivativePreparationActor, string, DerivativePreparationInput) (DerivativePreparationStatus, error)
	CancelDerivativePreparation(context.Context, DerivativePreparationActor, string, DerivativePreparationInput) (DerivativePreparationStatus, error)
	RetryDerivativePreparation(context.Context, DerivativePreparationActor, string, DerivativePreparationInput) (DerivativePreparationStatus, error)
}

type derivativePreparationPayload struct {
	RunID     string `json:"run_id"`
	LibraryID string `json:"library_id"`
}
type derivativePreparationExecutionProjectionPayload struct {
	RunID     string `json:"run_id"`
	LibraryID string `json:"library_id"`
	Epoch     int64  `json:"epoch"`
}
type derivativePreparationExecutionProjectionItem struct {
	ordinal   int64
	operation string
}
type derivativePreparationState struct {
	generation      int64
	current, latest string
}
type derivativePreparationRunRow struct {
	id, library, state             string
	scope                          derivativePolicyScope
	planDigest                     string
	cutoffCreated, freezeCreated   *time.Time
	cutoffRevision, freezeRevision string
	scheduleOrdinal                int64
	freezeClosed                   bool
	rootJob, currentJob            string
	revision                       int64
	actor                          DerivativePreparationActor
}

func (repository *Repository) DerivativePreparationStatus(ctx context.Context, actor DerivativePreparationActor, libraryID string) (DerivativePreparationStatus, error) {
	libraryID, actor, err := normalizeDerivativePreparation(actor, libraryID, false, DerivativePreparationInput{})
	if err != nil {
		return DerivativePreparationStatus{}, ErrDerivativePreparationInvalidInput
	}
	return database.Retry(ctx, func() (DerivativePreparationStatus, error) {
		return repository.derivativePreparationStatusOnce(ctx, actor, libraryID)
	})
}

func (repository *Repository) derivativePreparationStatusOnce(ctx context.Context, actor DerivativePreparationActor, libraryID string) (DerivativePreparationStatus, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = authorizeDerivativePreparation(ctx, tx, actor, libraryID); err != nil {
		return DerivativePreparationStatus{}, err
	}
	state, err := lockDerivativePreparationState(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = reconcileDerivativePreparation(ctx, tx, libraryID, state.current); err != nil {
		return DerivativePreparationStatus{}, err
	}
	status, err := readDerivativePreparationStatus(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return DerivativePreparationStatus{}, err
	}
	return status, nil
}

// DerivativePreparationMeasurements exposes only aggregate observed execution
// evidence for an owner or manager.  It intentionally does not call Status:
// Status is a control-plane read that may reconcile and create state, whereas
// this endpoint must be observational even if no preparation state exists.
func (repository *Repository) DerivativePreparationMeasurements(ctx context.Context, actor DerivativePreparationActor, libraryID string) (DerivativePreparationMeasurements, error) {
	libraryID, actor, err := normalizeDerivativePreparation(actor, libraryID, false, DerivativePreparationInput{})
	if err != nil {
		return DerivativePreparationMeasurements{}, ErrDerivativePreparationInvalidInput
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		measurements, retry, readErr := repository.derivativePreparationMeasurementsOnce(ctx, actor, libraryID)
		if !retry {
			return measurements, readErr
		}
		lastErr = readErr
	}
	return DerivativePreparationMeasurements{}, fmt.Errorf("historical derivative preparation measurements currentness retry exhausted: %w", lastErr)
}

func (repository *Repository) derivativePreparationMeasurementsOnce(ctx context.Context, actor DerivativePreparationActor, libraryID string) (DerivativePreparationMeasurements, bool, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return DerivativePreparationMeasurements{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = authorizeDerivativePreparation(ctx, tx, actor, libraryID); err != nil {
		return DerivativePreparationMeasurements{}, derivativePreparationMeasurementsRetry(err), err
	}
	// Hold the minimal latest-run/current-epoch gate through the exact aggregate.
	// It is state -> epoch -> execution, matching the invalidation queue's epoch
	// -> execution tail. The execution lock is NOWAIT so a rare worker that
	// already holds it and subsequently queues a new epoch cannot deadlock this
	// observer; the bounded outer retry acquires a fresh snapshot instead.
	if err = lockDerivativePreparationMeasurementsCurrentness(ctx, tx, libraryID); err != nil {
		return DerivativePreparationMeasurements{}, derivativePreparationMeasurementsRetry(err), err
	}
	release, err := repository.derivativePreparationMeasurementsGate.acquire(actor.UserID)
	if err != nil {
		return DerivativePreparationMeasurements{}, false, err
	}
	defer release()
	measurements, err := readDerivativePreparationMeasurements(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationMeasurements{}, derivativePreparationMeasurementsRetry(err), err
	}
	if err = tx.Commit(ctx); err != nil {
		return DerivativePreparationMeasurements{}, derivativePreparationMeasurementsRetry(err), err
	}
	return measurements, false, nil
}
func (repository *Repository) StartDerivativePreparation(ctx context.Context, actor DerivativePreparationActor, libraryID string, input DerivativePreparationInput) (DerivativePreparationStatus, error) {
	return repository.controlDerivativePreparation(ctx, actor, libraryID, input, "start")
}
func (repository *Repository) CancelDerivativePreparation(ctx context.Context, actor DerivativePreparationActor, libraryID string, input DerivativePreparationInput) (DerivativePreparationStatus, error) {
	return repository.controlDerivativePreparation(ctx, actor, libraryID, input, "cancel")
}
func (repository *Repository) RetryDerivativePreparation(ctx context.Context, actor DerivativePreparationActor, libraryID string, input DerivativePreparationInput) (DerivativePreparationStatus, error) {
	return repository.controlDerivativePreparation(ctx, actor, libraryID, input, "retry")
}

func (repository *Repository) controlDerivativePreparation(ctx context.Context, actor DerivativePreparationActor, libraryID string, input DerivativePreparationInput, action string) (DerivativePreparationStatus, error) {
	libraryID, actor, err := normalizeDerivativePreparation(actor, libraryID, true, input)
	if err != nil || (action != "start" && action != "cancel" && action != "retry") {
		return DerivativePreparationStatus{}, ErrDerivativePreparationInvalidInput
	}
	mode, valid := normalizeDerivativePreparationMode(input.PreparationMode)
	if !valid || (action != "start" && input.PreparationMode != "") {
		return DerivativePreparationStatus{}, ErrDerivativePreparationInvalidInput
	}
	input.PreparationMode = mode
	digest := derivativePreparationCommandDigest(action, input.ExpectedGeneration)
	if action == "start" && mode != "policy" {
		digest = derivativePreparationRunDigest(derivativePolicyScope{}, digest, mode)
	}
	return database.Retry(ctx, func() (DerivativePreparationStatus, error) {
		return repository.controlDerivativePreparationOnce(ctx, actor, libraryID, input, action, digest)
	})
}

func (repository *Repository) controlDerivativePreparationOnce(ctx context.Context, actor DerivativePreparationActor, libraryID string, input DerivativePreparationInput, action, digest string) (DerivativePreparationStatus, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = authorizeDerivativePreparation(ctx, tx, actor, libraryID); err != nil {
		return DerivativePreparationStatus{}, err
	}
	state, err := lockDerivativePreparationState(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = reconcileDerivativePreparation(ctx, tx, libraryID, state.current); err != nil {
		return DerivativePreparationStatus{}, err
	}
	state, err = lockDerivativePreparationState(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if replay, found, replayErr := derivativePreparationReplay(ctx, tx, actor, libraryID, input.IdempotencyKey, digest); replayErr != nil {
		return DerivativePreparationStatus{}, replayErr
	} else if found {
		status, e := readDerivativePreparationStatus(ctx, tx, libraryID)
		status.Replayed = replay
		if e != nil {
			return DerivativePreparationStatus{}, e
		}
		if e = tx.Commit(ctx); e != nil {
			return DerivativePreparationStatus{}, e
		}
		return status, nil
	}
	if state.generation != input.ExpectedGeneration {
		return DerivativePreparationStatus{}, ErrDerivativePreparationGeneration
	}
	runID, refinementOnly, err := repository.controlDerivativePreparationRefinement(ctx, tx, state, action, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if !refinementOnly {
		switch action {
		case "start":
			if state.current != "" {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			scope, err := loadExecutableDerivativePolicyScope(ctx, tx, libraryID)
			if database.IsTransactionConflict(err) {
				return DerivativePreparationStatus{}, err
			}
			if err != nil {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			if input.PreparationMode != "policy" && scope.PolicyVersion != derivativepolicy.Version {
				return DerivativePreparationStatus{}, ErrDerivativePreparationInvalidInput
			}
			var profile, profileDigest, capability string
			var ra, pv, validation int64
			err = tx.QueryRow(ctx, `SELECT runtime_activation_generation,runtime_profile_id::text,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest FROM carlina.library_derivative_policy_bindings WHERE binding_id=$1::uuid AND library_id=$2::uuid AND generation=$3`, scope.BindingID, libraryID, scope.Generation).Scan(&ra, &profile, &pv, &profileDigest, &validation, &capability)
			if err != nil {
				return DerivativePreparationStatus{}, err
			}
			var cutoffCreated *time.Time
			var cutoffRevision sql.NullString
			err = tx.QueryRow(ctx, `SELECT created_at,revision_id::text FROM carlina.asset_revisions WHERE library_id=$1::uuid ORDER BY created_at DESC,revision_id DESC LIMIT 1`, libraryID).Scan(&cutoffCreated, &cutoffRevision)
			if errors.Is(err, pgx.ErrNoRows) {
				err = nil
				cutoffCreated = nil
			}
			if err != nil {
				return DerivativePreparationStatus{}, err
			}
			plan := derivativePreparationRunDigest(scope, fmt.Sprint(ra), profile, fmt.Sprint(pv), profileDigest, fmt.Sprint(validation), capability)
			var cutoff any
			if cutoffRevision.Valid {
				cutoff = cutoffRevision.String
			}
			err = tx.QueryRow(ctx, `INSERT INTO carlina.library_derivative_preparation_runs(library_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_id,derivative_policy_definition_digest,runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest,plan_digest,cutoff_created_at,cutoff_revision_id,created_by_user_id,created_by_session_id,created_by_csrf_hash,request_id) VALUES($1::uuid,$2::uuid,$3,$4::uuid,$5,$6,$7::uuid,$8,$9,$10,$11,$12,$13,$14::uuid,$15::uuid,$16::uuid,$17,$18) RETURNING run_id::text`, libraryID, scope.BindingID, scope.Generation, scope.PolicyID, scope.DefinitionDigest, ra, profile, pv, profileDigest, validation, capability, plan, cutoffCreated, cutoff, actor.UserID, actor.SessionID, actor.CSRFHash, actor.RequestID).Scan(&runID)
			if err != nil {
				return DerivativePreparationStatus{}, err
			}
			if scope.PolicyVersion == derivativepolicy.Version {
				if err = createDerivativePreparationRefinement(ctx, tx, runID, libraryID, input.PreparationMode); err != nil {
					return DerivativePreparationStatus{}, err
				}
			}
			if err = repository.enqueueDerivativePreparation(ctx, tx, runID, libraryID, 0, true, time.Time{}); err != nil {
				return DerivativePreparationStatus{}, err
			}
		case "cancel":
			if state.current == "" {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			runID = state.current
			var jobID sql.NullString
			var runState string
			err = tx.QueryRow(ctx, `SELECT current_job_id::text,state FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, runID, libraryID).Scan(&jobID, &runState)
			if err != nil {
				return DerivativePreparationStatus{}, err
			}
			if runState == "superseded" || runState == "completed" || runState == "cancelled" || runState == "dead" {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			if jobID.Valid {
				j, e := repository.jobs.RequestCancellationTx(ctx, tx, jobID.String)
				if e != nil {
					return DerivativePreparationStatus{}, e
				}
				if j.State == jobs.StateCancelled {
					_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='cancelled',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, runID)
					_, _ = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid`, libraryID)
				} else {
					_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='cancel_requested',updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID)
				}
				if err != nil {
					return DerivativePreparationStatus{}, err
				}
			}
		case "retry":
			if state.current == "" {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			runID = state.current
			var runState string
			err = tx.QueryRow(ctx, `SELECT state FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid FOR UPDATE`, runID).Scan(&runState)
			if database.IsTransactionConflict(err) {
				return DerivativePreparationStatus{}, err
			}
			if err != nil || runState != "dead" {
				return DerivativePreparationStatus{}, ErrDerivativePreparationNoRun
			}
			_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state=CASE WHEN freeze_closed_at IS NULL THEN 'queued' ELSE 'scheduling' END,run_revision=run_revision+1,completed_at=NULL,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID)
			if err != nil {
				return DerivativePreparationStatus{}, err
			}
			if err = repository.continueDerivativePreparation(ctx, tx, runID, libraryID); err != nil {
				return DerivativePreparationStatus{}, err
			}
		}
	}
	next := state.generation + 1
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states
		SET generation=$2,
			current_run_id=CASE WHEN $5::boolean THEN current_run_id WHEN $3='cancel' AND EXISTS (
				SELECT 1 FROM carlina.library_derivative_preparation_runs
				WHERE run_id=$4::uuid AND state='cancelled'
			) THEN NULL ELSE COALESCE(current_run_id,$4::uuid) END,
			latest_run_id=$4::uuid,updated_at=clock_timestamp()
		WHERE library_id=$1::uuid`, libraryID, next, action, runID, refinementOnly)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = insertDerivativePreparationCommand(ctx, tx, actor, libraryID, runID, action, digest, input.ExpectedGeneration, next, input.IdempotencyKey); err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = insertDerivativePreparationAudit(ctx, tx, actor, libraryID, runID, "derivative_preparation."+action, "success", map[string]any{"generation": next}); err != nil {
		return DerivativePreparationStatus{}, err
	}
	status, err := readDerivativePreparationStatus(ctx, tx, libraryID)
	if err != nil {
		return DerivativePreparationStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return DerivativePreparationStatus{}, err
	}
	return status, nil
}

func (repository *Repository) enqueueDerivativePreparation(ctx context.Context, tx pgx.Tx, runID, libraryID string, batch int64, root bool, availableAt time.Time) error {
	payload, err := json.Marshal(derivativePreparationPayload{runID, libraryID})
	if err != nil {
		return err
	}
	enqueued, err := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "media", Kind: DerivativePreparationJobKind, Payload: payload, Priority: -10, MaxAttempts: 5, AvailableAt: availableAt, IdempotencyKey: fmt.Sprintf("derivative-preparation:%s:%d", runID, batch)})
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_jobs(job_id,run_id,library_id,batch_number,sequence_number)VALUES($1::uuid,$2::uuid,$3::uuid,$4,$4)`, enqueued.Job.ID, runID, libraryID, batch); err != nil {
		return err
	}
	q := `UPDATE carlina.library_derivative_preparation_runs SET current_job_id=$2::uuid,root_job_id=COALESCE(root_job_id,$2::uuid),updated_at=clock_timestamp() WHERE run_id=$1::uuid`
	_, err = tx.Exec(ctx, q, runID, enqueued.Job.ID)
	return err
}

// ProcessDerivativePreparation advances exactly one freeze or issuance page;
// native media reads are delegated to the normal derivative-operation jobs.
func (repository *Repository) ProcessDerivativePreparation(ctx context.Context, job jobs.Job) (jobs.State, error) {
	if job.Kind != DerivativePreparationJobKind {
		return "", ErrDerivativePreparationInvalidInput
	}
	payload, err := decodeDerivativePreparationPayload(job.Payload)
	if err != nil {
		return "", err
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = lockDerivativePreparationPageBindings(ctx, tx, payload); err != nil {
		return "", err
	}
	state, err := lockDerivativePreparationState(ctx, tx, payload.LibraryID)
	if err != nil {
		return "", err
	}
	run, err := lockDerivativePreparationRun(ctx, tx, payload)
	if err != nil {
		return "", err
	}
	if err = verifyDerivativePreparationJob(ctx, tx, job.ID, payload); err != nil {
		return "", err
	}
	if live, liveErr := derivativePreparationIntentLive(ctx, tx, run); liveErr != nil {
		return "", liveErr
	} else if !live {
		return repository.cancelDerivativePreparationRun(ctx, tx, job, payload, run)
	}
	if state.current != run.id {
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"superseded"}`)
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), json.RawMessage(`{"phase":"derivative_preparation"}`))
	if err != nil {
		return "", err
	}
	if err = markDerivativePreparationCoordinator(ctx, tx, run.id, job); err != nil {
		return "", err
	}
	if heartbeat.CancelRequestedAt != nil || run.state == "cancel_requested" {
		return repository.cancelDerivativePreparationRun(ctx, tx, job, payload, run)
	}
	if run.state == "queued" || run.state == "freezing" {
		return repository.freezeDerivativePreparation(ctx, tx, job, payload, run)
	}
	if run.state == "scheduling" {
		return repository.scheduleDerivativePreparation(ctx, tx, job, payload, run)
	}
	return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"terminal"}`)
}

func (repository *Repository) freezeDerivativePreparation(ctx context.Context, tx pgx.Tx, job jobs.Job, p derivativePreparationPayload, run derivativePreparationRunRow) (jobs.State, error) {
	if executable, err := derivativePreparationScopeExecutable(ctx, tx, p.LibraryID, run.scope); err != nil {
		return "", err
	} else if !executable {
		return repository.supersedeDerivativePreparation(ctx, tx, job, p, run)
	}
	_, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='freezing',updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id)
	if err != nil {
		return "", err
	}
	policyScope, policy, _, err := loadAutomaticDerivativePolicy(ctx, tx, p.LibraryID)
	if err != nil || policyScope != run.scope {
		return repository.supersedeDerivativePreparation(ctx, tx, job, p, run)
	}
	variants, err := loadAutomaticV2Variants(ctx, tx, run.scope.PolicyID)
	if err != nil {
		return "", err
	}
	mode, version, err := readDerivativePreparationMode(ctx, tx, run.id)
	if err != nil {
		return "", err
	}
	finitePlan := version > 0
	frontierLimit := derivativePreparationFreezeBatch
	if finitePlan && run.cutoffCreated == nil {
		frontierLimit = 0
	}
	type row struct {
		id, asset, blob, store, sha, filename, media          string
		created                                               time.Time
		bytes                                                 int64
		sourceWidth, sourceHeight, width, height, orientation int
		focal, attach                                         int64
		binding                                               sql.NullString
		authority, selection                                  sql.NullInt64
		digest                                                sql.NullString
	}
	type frontierKey struct {
		id      string
		created time.Time
	}
	rawRows, err := tx.Query(ctx, derivativePreparationRawFrontierSQL, p.LibraryID, run.cutoffCreated, nullableUUID(run.cutoffRevision), run.freezeCreated, nullableUUID(run.freezeRevision), frontierLimit)
	if err != nil {
		return "", err
	}
	raw := make([]frontierKey, 0, derivativePreparationFreezeBatch)
	for rawRows.Next() {
		var key frontierKey
		if err = rawRows.Scan(&key.id, &key.created); err != nil {
			rawRows.Close()
			return "", err
		}
		raw = append(raw, key)
	}
	if err = rawRows.Err(); err != nil {
		rawRows.Close()
		return "", err
	}
	rawRows.Close()
	rawIDs := make([]string, 0, len(raw))
	for _, key := range raw {
		rawIDs = append(rawIDs, key.id)
	}
	rows, err := tx.Query(ctx, `SELECT r.revision_id::text,asset.asset_id::text,r.blob_id::text,current_revision_blob.store_id::text,r.sha256,r.source_filename,r.media_type,r.created_at,r.byte_length,COALESCE(r.source_width,0),COALESCE(r.source_height,0),COALESCE(r.width,0),COALESCE(r.height,0),COALESCE(r.orientation,0),asset.focal_revision,asset.source_attachment_generation,sa.source_binding_id::text,sb.authority_revision,sb.selection_generation,sp.definition_digest FROM carlina.asset_revisions r JOIN carlina.assets asset ON asset.asset_id=r.asset_id AND asset.library_id=r.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=r.blob_id AND current_revision_blob.library_id=r.library_id LEFT JOIN carlina.source_assets sa ON sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id LEFT JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id LEFT JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id WHERE r.revision_id=ANY($1::uuid[]) AND r.library_id=$2::uuid AND asset.state='active' AND asset.current_revision_id=r.revision_id AND current_revision_blob.state='available' AND `+access.CurrentAssetSourceVisibilitySQL+` ORDER BY r.created_at,r.revision_id`, rawIDs, p.LibraryID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	frontier := make([]row, 0, derivativePreparationFreezeBatch)
	for rows.Next() {
		var x row
		if err = rows.Scan(&x.id, &x.asset, &x.blob, &x.store, &x.sha, &x.filename, &x.media, &x.created, &x.bytes, &x.sourceWidth, &x.sourceHeight, &x.width, &x.height, &x.orientation, &x.focal, &x.attach, &x.binding, &x.authority, &x.selection, &x.digest); err != nil {
			return "", err
		}
		frontier = append(frontier, x)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	bindings := make([]string, 0, len(frontier))
	for _, candidate := range frontier {
		if candidate.binding.Valid {
			bindings = append(bindings, candidate.binding.String)
		}
	}
	if err = lockDerivativePreparationBindings(ctx, tx, bindings); err != nil {
		return "", err
	}
	var frozen, ineligible, nextOrdinal int64
	ineligible += int64(len(raw) - len(frontier))
	if err = tx.QueryRow(ctx, `SELECT COALESCE(max(ordinal),-1)+1 FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid`, run.id).Scan(&nextOrdinal); err != nil {
		return "", err
	}
	for _, x := range frontier {
		bindingKind, lockErr := lockDerivativeSourceBinding(ctx, tx, x.asset, p.LibraryID)
		if lockErr == nil {
			lockErr = lockCurrentAssetSourceAuthority(ctx, tx, x.asset, p.LibraryID, bindingKind)
		}
		var currentFocal, currentAttachment int64
		var currentBlob, currentStore, currentSHA string
		var currentBinding, currentDigest sql.NullString
		var currentAuthority, currentSelection sql.NullInt64
		if lockErr == nil {
			lockErr = tx.QueryRow(ctx, `SELECT a.focal_revision,a.source_attachment_generation,r.blob_id::text,b.store_id::text,r.sha256,sa.source_binding_id::text,sb.authority_revision,sb.selection_generation,sp.definition_digest FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id LEFT JOIN carlina.source_assets sa ON sa.asset_id=a.asset_id AND sa.library_id=a.library_id LEFT JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id LEFT JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid AND a.current_revision_id=$3::uuid AND a.state='active' AND r.state='ready' AND b.state='available' FOR SHARE OF a,r,b`, x.asset, p.LibraryID, x.id).Scan(&currentFocal, &currentAttachment, &currentBlob, &currentStore, &currentSHA, &currentBinding, &currentAuthority, &currentSelection, &currentDigest)
		}
		if lockErr != nil || currentFocal != x.focal || currentAttachment != x.attach || currentBlob != x.blob || currentStore != x.store || currentSHA != x.sha || currentBinding != x.binding || currentAuthority != x.authority || currentSelection != x.selection || currentDigest != x.digest {
			ineligible++
			continue
		}
		if x.bytes < 1 || x.sourceWidth < 1 || x.sourceHeight < 1 || x.width < 1 || x.height < 1 || x.orientation < 1 || x.orientation > 8 {
			ineligible++
			continue
		}
		format, e := resolveTargetSourceFormat(x.filename, x.media)
		if e != nil {
			ineligible++
			continue
		}
		sourceFacts, e := automaticDerivativeSourceFacts(InspectionTarget{RevisionID: x.id, SourceFormat: format, Bytes: x.bytes, SourceWidth: x.sourceWidth, SourceHeight: x.sourceHeight, Width: x.width, Height: x.height, Orientation: x.orientation})
		if e != nil {
			ineligible++
			continue
		}
		plan, e := derivativepolicy.Automatic(sourceFacts, policy)
		if e != nil {
			ineligible++
			continue
		}
		selected, e := automaticV2ScheduledVariants(plan, variants)
		if e != nil {
			return "", e
		}
		var final []derivativeVariant
		if finitePlan {
			preparation, prepareErr := derivativepolicy.Prepare(sourceFacts, policy, derivativepolicy.PreparationFollowPolicy)
			if version == derivativepolicy.SinglePreviewPreparationPlanVersion {
				preparation, prepareErr = derivativepolicy.PrepareSinglePreview(sourceFacts, policy, singlePreviewPreparationStrategy(mode))
			}
			if prepareErr != nil {
				return "", prepareErr
			}
			selected, e = preparationDecisionVariants(preparation.Initial, variants, false)
			if e != nil {
				return "", e
			}
			final, e = preparationDecisionVariants(preparation.Final, variants, true)
			if e != nil {
				return "", e
			}
		}
		digest, e := canonicalDerivativeOperationDigest(selected)
		if e != nil {
			return "", e
		}
		ord := nextOrdinal + frozen
		var binding, selectionDigest any
		var authority, selection any
		if x.binding.Valid {
			binding = x.binding.String
			authority = x.authority.Int64
			selection = x.selection.Int64
			selectionDigest = x.digest.String
		}
		command, e := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_work_items(run_id,ordinal,library_id,asset_id,revision_id,source_blob_id,source_store_id,source_sha256,source_attachment_generation,source_binding_id,source_binding_authority_revision,source_selection_generation,source_selection_digest,source_byte_length,source_width,source_height,width,height,orientation,focal_revision,plan_digest)VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid,$8,$9,$10::uuid,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) ON CONFLICT DO NOTHING`, run.id, ord, p.LibraryID, x.asset, x.id, x.blob, x.store, x.sha, x.attach, binding, authority, selection, selectionDigest, x.bytes, x.sourceWidth, x.sourceHeight, x.width, x.height, x.orientation, x.focal, digest)
		if e != nil {
			return "", e
		}
		if command.RowsAffected() == 1 {
			for i, v := range selected {
				if _, e = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_work_item_variants(run_id,work_ordinal,variant_ordinal,variant_id,priority,service_level)VALUES($1::uuid,$2,$3,$4::uuid,$5,$6)`, run.id, ord, i, v.ID, v.Priority, v.ServiceLevel); e != nil {
					return "", e
				}
			}
			if len(final) > 0 {
				if e = captureDerivativePreparationRefinement(ctx, tx, run.id, ord, final); e != nil {
					return "", e
				}
			}
			frozen++
		}
	}
	if len(raw) == derivativePreparationFreezeBatch {
		last := raw[len(raw)-1]
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET freeze_cursor_created_at=$2,freeze_cursor_revision_id=$3::uuid,examined_count=examined_count+$4,frozen_count=frozen_count+$5,ineligible_count=ineligible_count+$6 WHERE run_id=$1::uuid`, run.id, last.created, last.id, len(raw), frozen, ineligible)
		if err != nil {
			return "", err
		}
		if err = repository.continueDerivativePreparation(ctx, tx, run.id, p.LibraryID); err != nil {
			return "", err
		}
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"freezing"}`)
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='scheduling',freeze_closed_at=clock_timestamp(),examined_count=examined_count+$2,frozen_count=frozen_count+$3,ineligible_count=ineligible_count+$4 WHERE run_id=$1::uuid`, run.id, len(raw), frozen, ineligible)
	if err != nil {
		return "", err
	}
	if err = repository.continueDerivativePreparation(ctx, tx, run.id, p.LibraryID); err != nil {
		return "", err
	}
	return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"frozen"}`)
}

func (repository *Repository) scheduleDerivativePreparation(ctx context.Context, tx pgx.Tx, job jobs.Job, p derivativePreparationPayload, run derivativePreparationRunRow) (jobs.State, error) {
	if executable, err := derivativePreparationScopeExecutable(ctx, tx, p.LibraryID, run.scope); err != nil {
		return "", err
	} else if !executable {
		return repository.supersedeDerivativePreparation(ctx, tx, job, p, run)
	}
	rows, err := tx.Query(ctx, `SELECT ordinal,asset_id::text,revision_id::text,source_blob_id::text,source_store_id::text,source_sha256,source_attachment_generation,source_binding_id::text,source_binding_authority_revision,source_selection_generation,source_selection_digest,source_byte_length,source_width,source_height,width,height,orientation,focal_revision,plan_digest FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification IS NULL AND ordinal>$2 ORDER BY ordinal LIMIT $3`, run.id, run.scheduleOrdinal, derivativePreparationScheduleBatch)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type work struct {
		ordinal                                               int64
		asset, revision, blob, store, sha                     string
		attach, focal                                         int64
		binding                                               sql.NullString
		authority, selection                                  sql.NullInt64
		digest                                                sql.NullString
		bytes                                                 int64
		sourceWidth, sourceHeight, width, height, orientation int
		plan                                                  string
	}
	items := []work{}
	for rows.Next() {
		var x work
		if err = rows.Scan(&x.ordinal, &x.asset, &x.revision, &x.blob, &x.store, &x.sha, &x.attach, &x.binding, &x.authority, &x.selection, &x.digest, &x.bytes, &x.sourceWidth, &x.sourceHeight, &x.width, &x.height, &x.orientation, &x.focal, &x.plan); err != nil {
			return "", err
		}
		items = append(items, x)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	bindings := make([]string, 0, len(items))
	for _, item := range items {
		if item.binding.Valid {
			bindings = append(bindings, item.binding.String)
		}
	}
	if err = lockDerivativePreparationBindings(ctx, tx, bindings); err != nil {
		return "", err
	}
	_, version, modeErr := readDerivativePreparationMode(ctx, tx, run.id)
	if modeErr != nil {
		return "", modeErr
	}
	deferredInitial := false
	counts := DerivativePreparationProgress{}
	last := run.scheduleOrdinal
	for _, item := range items {
		classification := "stale"
		var operationID any
		bindingKind, e := lockDerivativeSourceBinding(ctx, tx, item.asset, p.LibraryID)
		if e == nil {
			e = lockCurrentAssetSourceAuthority(ctx, tx, item.asset, p.LibraryID, bindingKind)
		}
		var currentFocal, attach int64
		var blob, store, sha string
		var currentBinding, currentDigest sql.NullString
		var currentAuthority, currentSelection sql.NullInt64
		if e == nil {
			e = tx.QueryRow(ctx, `SELECT a.focal_revision,a.source_attachment_generation,r.blob_id::text,b.store_id::text,r.sha256,sa.source_binding_id::text,sb.authority_revision,sb.selection_generation,sp.definition_digest
				FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
				JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
				LEFT JOIN carlina.source_assets sa ON sa.asset_id=a.asset_id AND sa.library_id=a.library_id
				LEFT JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id
				LEFT JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id
				WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid AND a.current_revision_id=$3::uuid AND a.state='active' AND r.state='ready' AND b.state='available'
				FOR SHARE OF a,r,b`, item.asset, p.LibraryID, item.revision).Scan(&currentFocal, &attach, &blob, &store, &sha, &currentBinding, &currentAuthority, &currentSelection, &currentDigest)
		}
		if e == nil {
			e = requireCurrentAssetSourceAuthority(ctx, tx, item.asset, p.LibraryID)
		}
		if e == nil && currentFocal == item.focal && attach == item.attach && blob == item.blob && store == item.store && sha == item.sha &&
			currentBinding == item.binding && currentAuthority == item.authority && currentSelection == item.selection && currentDigest == item.digest {
			vars, e2 := repository.loadDerivativePreparationVariants(ctx, tx, run.id, item.ordinal, run.scope.PolicyID)
			if e2 != nil {
				return "", e2
			}
			if digest, digestErr := canonicalDerivativeOperationDigest(vars); digestErr != nil || digest != item.plan {
				classification = "stale"
			} else if ready, readyErr := derivativePreparationOutputsReady(ctx, tx, item.revision, item.focal, run.scope, vars); readyErr != nil {
				return "", readyErr
			} else if ready {
				classification = "already_ready"
			} else {
				target := InspectionTarget{RevisionID: item.revision, AssetID: item.asset, LibraryID: p.LibraryID, BlobID: item.blob, SHA256: item.sha, Bytes: item.bytes, SourceWidth: item.sourceWidth, SourceHeight: item.sourceHeight, Width: item.width, Height: item.height, Orientation: item.orientation}
				var scheduled derivativeOperationScheduleResult
				scheduled, e2 = repository.scheduleAutomaticDerivativeOperation(ctx, tx, target, run.scope, vars)
				if e2 != nil {
					if errors.Is(e2, ErrDerivativeTargetStale) {
						return repository.supersedeDerivativePreparation(ctx, tx, job, p, run)
					}
					return "", e2
				}
				if scheduled.OperationID != "" {
					classification = "scheduled"
					operationID = scheduled.OperationID
				} else if version == derivativepolicy.SinglePreviewPreparationPlanVersion {
					// A matching live member may belong to an already issued larger
					// operation or an explicit request. Let it drain without classifying
					// this captured photo stale or advancing past its unclassified item.
					deferredInitial = true
					break
				}
			}
		}
		if classification == "scheduled" && operationID == nil {
			return "", ErrConfigurationConflict
		}
		if _, e = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_work_items SET classification=$3,operation_id=$4::uuid WHERE run_id=$1::uuid AND ordinal=$2`, run.id, item.ordinal, classification, operationID); e != nil {
			return "", e
		}
		last = item.ordinal
		counts.Processed++
		if classification == "scheduled" {
			counts.Scheduled++
		} else if classification == "already_ready" {
			counts.AlreadyReady++
		} else {
			counts.Stale++
		}
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET schedule_cursor_ordinal=$2,processed_count=processed_count+$3,scheduled_count=scheduled_count+$4,already_ready_count=already_ready_count+$5,stale_count=stale_count+$6,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, last, counts.Processed, counts.Scheduled, counts.AlreadyReady, counts.Stale)
	if err != nil {
		return "", err
	}
	if err = repository.wakeDerivativePreparationRefinement(ctx, tx, run.id, p.LibraryID, 0); err != nil {
		return "", err
	}
	if deferredInitial {
		if err = repository.continueDerivativePreparationAfter(ctx, tx, run.id, p.LibraryID, backgroundPregenerationCapacityRetryDelay); err != nil {
			return "", err
		}
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"scheduling"}`)
	}
	if len(items) == derivativePreparationScheduleBatch {
		if err = repository.continueDerivativePreparation(ctx, tx, run.id, p.LibraryID); err != nil {
			return "", err
		}
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"scheduling"}`)
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs
		SET state='completed',completed_at=clock_timestamp()
		WHERE run_id=$1::uuid AND freeze_closed_at IS NOT NULL
		  AND processed_count=frozen_count`, run.id)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, p.LibraryID, run.id)
	if err != nil {
		return "", err
	}
	return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"completed"}`)
}

func derivativePreparationOutputsReady(ctx context.Context, tx pgx.Tx, revisionID string, focalRevision int64, scope derivativePolicyScope, variants []derivativeVariant) (bool, error) {
	ids := make([]string, 0, len(variants))
	for _, variant := range variants {
		ids = append(ids, variant.ID)
	}
	var count int
	err := tx.QueryRow(ctx, `SELECT count(DISTINCT derivative.variant_id)
		FROM carlina.derivatives derivative
		JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id AND blob.library_id=derivative.library_id
		WHERE derivative.revision_id=$1::uuid AND derivative.variant_id=ANY($2::uuid[])
		  AND derivative.derivative_policy_binding_id=$3::uuid AND derivative.derivative_policy_binding_generation=$4
		  AND derivative.source_focal_revision=$5 AND blob.state='available'`, revisionID, ids, scope.BindingID, scope.Generation, focalRevision).Scan(&count)
	if err != nil {
		return false, err
	}
	return count == len(ids), nil
}

// derivativePreparationScopeExecutable contains the expected stale-binding
// constraint failure in a savepoint.  The authoritative SQL helper deliberately
// raises on a stale policy/runtime tuple; without the savepoint PostgreSQL
// would abort the coordinator transaction before it could durably supersede
// this historical run.
func derivativePreparationScopeExecutable(ctx context.Context, tx pgx.Tx, libraryID string, scope derivativePolicyScope) (bool, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT derivative_preparation_scope"); err != nil {
		return false, err
	}
	err := requireExecutableDerivativePolicyScope(ctx, tx, libraryID, scope)
	if err == nil {
		if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT derivative_preparation_scope"); releaseErr != nil {
			return false, releaseErr
		}
		return true, nil
	}
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT derivative_preparation_scope"); rollbackErr != nil {
		return false, rollbackErr
	}
	if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT derivative_preparation_scope"); releaseErr != nil {
		return false, releaseErr
	}
	var pgErr *pgconn.PgError
	if errors.Is(err, ErrDerivativeTargetStale) || (errors.As(err, &pgErr) && pgErr.Code == "23514") {
		return false, nil
	}
	return false, err
}

func (repository *Repository) loadDerivativePreparationVariants(ctx context.Context, tx pgx.Tx, runID string, ordinal int64, policyID string) ([]derivativeVariant, error) {
	rows, err := tx.Query(ctx, `SELECT v.variant_id::text,p.priority,recipe.recipe_key,format.format_key,p.service_level,p.variant_ordinal,v.generator_contract FROM carlina.library_derivative_preparation_work_item_variants p JOIN carlina.derivative_variants v ON v.variant_id=p.variant_id AND v.policy_id=$3::uuid JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=v.recipe_id AND recipe.policy_id=v.policy_id JOIN carlina.derivative_formats format ON format.format_id=v.format_id AND format.policy_id=v.policy_id WHERE p.run_id=$1::uuid AND p.work_ordinal=$2 ORDER BY p.variant_ordinal`, runID, ordinal, policyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []derivativeVariant{}
	for rows.Next() {
		var x derivativeVariant
		if err = rows.Scan(&x.ID, &x.Priority, &x.RecipeKey, &x.FormatKey, &x.ServiceLevel, &x.Ordinal, &x.GeneratorContract); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrConfigurationConflict
	}
	return out, nil
}

// lockDerivativePreparationBindings establishes the page-wide source side of
// the catalog lock graph before any candidate takes an asset lock.  PostgreSQL
// orders the unique binding IDs, while frontier/ordinal order remains only the
// classification order.  A binding disappearing after discovery is handled by
// the per-item authority recheck rather than being treated as a lock error.
func lockDerivativePreparationBindings(ctx context.Context, tx pgx.Tx, bindings []string) error {
	if len(bindings) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=ANY($1::uuid[]) ORDER BY source_binding_id FOR UPDATE`, bindings)
	if err != nil {
		return err
	}
	rows.Close()
	return rows.Err()
}

func (repository *Repository) continueDerivativePreparation(ctx context.Context, tx pgx.Tx, runID, libraryID string) error {
	return repository.continueDerivativePreparationAfter(ctx, tx, runID, libraryID, 0)
}

func (repository *Repository) continueDerivativePreparationAfter(ctx context.Context, tx pgx.Tx, runID, libraryID string, delay time.Duration) error {
	var batch int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(batch_number),-1)+1 FROM carlina.library_derivative_preparation_jobs WHERE run_id=$1::uuid`, runID).Scan(&batch); err != nil {
		return err
	}
	var availableAt time.Time
	if delay > 0 {
		availableAt = time.Now().UTC().Add(delay)
	}
	return repository.enqueueDerivativePreparation(ctx, tx, runID, libraryID, batch, false, availableAt)
}
func (repository *Repository) completeDerivativePreparationJob(ctx context.Context, tx pgx.Tx, job jobs.Job, result string) (jobs.State, error) {
	done, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(result)})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return done.State, nil
}

// markDerivativePreparationCoordinator persists the exact worker lease that
// fenced this bounded mutation.  The schema verifier reconciles it with the
// durable job attempt at commit, so direct SQL cannot manufacture progress.
func markDerivativePreparationCoordinator(ctx context.Context, tx pgx.Tx, runID string, job jobs.Job) error {
	_, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET coordinator_job_id=$2::uuid,coordinator_lease_token=$3::uuid,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID, job.ID, job.LeaseToken)
	return err
}
func (repository *Repository) cancelDerivativePreparationRun(ctx context.Context, tx pgx.Tx, job jobs.Job, p derivativePreparationPayload, run derivativePreparationRunRow) (jobs.State, error) {
	done, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation.cancelled", Message: "cancellation requested", Retryable: false})
	if err != nil {
		return "", err
	}
	if err = markDerivativePreparationCoordinator(ctx, tx, run.id, job); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='cancelled',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, p.LibraryID, run.id)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return done.State, nil
}
func (repository *Repository) supersedeDerivativePreparation(ctx context.Context, tx pgx.Tx, job jobs.Job, p derivativePreparationPayload, run derivativePreparationRunRow) (jobs.State, error) {
	done, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"superseded"}`)})
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='superseded',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, p.LibraryID, run.id)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return done.State, nil
}

func (repository *Repository) FailDerivativePreparation(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	if job.Kind != DerivativePreparationJobKind {
		return jobs.Job{}, ErrDerivativePreparationInvalidInput
	}
	p, err := decodeDerivativePreparationPayload(job.Payload)
	if err != nil {
		failed, failErr := repository.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation.invalid_payload", Message: "invalid derivative preparation coordinator payload", Retryable: false})
		if failErr != nil {
			return jobs.Job{}, failErr
		}
		return failed, nil
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	_, err = lockDerivativePreparationState(ctx, tx, p.LibraryID)
	if err != nil {
		return jobs.Job{}, err
	}
	run, err := lockDerivativePreparationRun(ctx, tx, p)
	if err != nil {
		if errors.Is(err, ErrDerivativePreparationNoRun) {
			_ = tx.Rollback(ctx)
			failed, failErr := repository.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation.orphaned", Message: "derivative preparation aggregate is unavailable", Retryable: false})
			if failErr != nil {
				return jobs.Job{}, failErr
			}
			return failed, nil
		}
		return jobs.Job{}, err
	}
	if err = verifyDerivativePreparationJob(ctx, tx, job.ID, p); err != nil {
		_ = tx.Rollback(ctx)
		failed, failErr := repository.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation.unlinked", Message: "derivative preparation coordinator is not linked to its aggregate", Retryable: false})
		if failErr != nil {
			return jobs.Job{}, failErr
		}
		return failed, nil
	}
	failed, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		if err = markDerivativePreparationCoordinator(ctx, tx, run.id, job); err != nil {
			return jobs.Job{}, err
		}
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='dead',completed_at=clock_timestamp() WHERE run_id=$1::uuid AND state NOT IN ('completed','cancelled','superseded')`, run.id)
	}
	if failed.State == jobs.StateCancelled {
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='cancelled',completed_at=clock_timestamp() WHERE run_id=$1::uuid AND state NOT IN ('completed','cancelled','superseded')`, run.id)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, p.LibraryID, run.id)
		}
	}
	if err != nil {
		return jobs.Job{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}

// ProcessDerivativePreparationExecutionProjection rebuilds no more than one
// 250-item page of the private execution projection.  Status deliberately
// never calls this path: a visibility epoch mismatch is public as refreshing
// until this durable media continuation has completed every exact recheck.
func (repository *Repository) ProcessDerivativePreparationExecutionProjection(ctx context.Context, job jobs.Job) (jobs.State, error) {
	if job.Kind != DerivativePreparationExecutionProjectionJobKind {
		return "", ErrDerivativePreparationInvalidInput
	}
	p, err := decodeDerivativePreparationExecutionProjectionPayload(job.Payload)
	if err != nil {
		return "", err
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Binding mutations take their predicate row before they queue an epoch and
	// lock projection state.  Discover and take this page's binding locks first
	// in the same ascending order, then lock/revalidate state below; this keeps
	// the projector on binding -> state -> asset/item/shard order.
	var discoveredCursor, discoveredObserved, discoveredEpoch int64
	if err = tx.QueryRow(ctx, `SELECT projection.cursor_ordinal,projection.observed_visibility_generation,
		COALESCE(epoch.generation,projection.observed_visibility_generation)
		FROM carlina.library_derivative_preparation_execution_states projection
		LEFT JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=projection.library_id
		WHERE projection.run_id=$1::uuid AND projection.library_id=$2::uuid`, p.RunID, p.LibraryID).Scan(&discoveredCursor, &discoveredObserved, &discoveredEpoch); err != nil {
		return "", err
	}
	if discoveredObserved != discoveredEpoch {
		discoveredCursor = -1
	}
	discoveryRows, err := tx.Query(ctx, `SELECT DISTINCT source_binding_id::text FROM (SELECT source_binding_id FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification='scheduled' AND ordinal>$2 AND source_binding_id IS NOT NULL ORDER BY ordinal LIMIT $3) page ORDER BY source_binding_id`, p.RunID, discoveredCursor, derivativePreparationExecutionProjectionBatch)
	if err != nil {
		return "", err
	}
	discoveredBindings := make([]string, 0)
	for discoveryRows.Next() {
		var binding string
		if err = discoveryRows.Scan(&binding); err != nil {
			discoveryRows.Close()
			return "", err
		}
		discoveredBindings = append(discoveredBindings, binding)
	}
	discoveryRows.Close()
	if err = discoveryRows.Err(); err != nil {
		return "", err
	}
	if err = lockDerivativePreparationBindings(ctx, tx, discoveredBindings); err != nil {
		return "", err
	}
	lockedBindings := make(map[string]struct{}, len(discoveredBindings))
	for _, bindingID := range discoveredBindings {
		lockedBindings[bindingID] = struct{}{}
	}
	if _, err = lockProjectionPublicationLibraryTx(ctx, tx, p.LibraryID); err != nil {
		return "", err
	}
	if _, err = repository.jobs.LockLiveLeaseTx(ctx, tx, job.CurrentLease()); err != nil {
		return "", err
	}
	var cursor, observed, current int64
	var linked string
	err = tx.QueryRow(ctx, `
		SELECT projection.cursor_ordinal,projection.observed_visibility_generation,epoch.generation,
		       projection.projection_job_id::text
		FROM carlina.library_derivative_preparation_execution_states projection
		JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=projection.library_id
		JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=projection.run_id AND state.library_id=projection.library_id
		WHERE projection.run_id=$1::uuid AND projection.library_id=$2::uuid
		FOR UPDATE OF projection`, p.RunID, p.LibraryID).Scan(&cursor, &observed, &current, &linked)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.completeDerivativePreparationExecutionProjectionOrphan(ctx, tx, job)
	}
	if err != nil {
		return "", err
	}
	if linked != job.ID || p.Epoch != current {
		return repository.completeDerivativePreparationExecutionProjectionOrphan(ctx, tx, job)
	}
	if _, err = repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), json.RawMessage(`{"phase":"derivative_preparation_execution_projection"}`)); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_states SET projection_lease_token=$2::uuid,updated_at=clock_timestamp() WHERE run_id=$1::uuid AND projection_job_id=$3::uuid`, p.RunID, job.LeaseToken, job.ID); err != nil {
		return "", err
	}
	// A new epoch restarts from a known empty shard set.  Existing item
	// identities are retained, but their previous buckets are never readable
	// while refreshing.
	if observed != current {
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_shards SET queued_count=0,running_count=0,partial_count=0,completed_count=0,failed_count=0,superseded_count=0 WHERE run_id=$1::uuid`, p.RunID); err != nil {
			return "", err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_states SET observed_visibility_generation=$2,cursor_ordinal=-1,state='refreshing',updated_at=clock_timestamp() WHERE run_id=$1::uuid`, p.RunID, current); err != nil {
			return "", err
		}
		cursor = -1
	}
	rows, err := tx.Query(ctx, `SELECT ordinal,operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification='scheduled' AND ordinal>$2 ORDER BY ordinal LIMIT $3`, p.RunID, cursor, derivativePreparationExecutionProjectionBatch)
	if err != nil {
		return "", err
	}
	items := make([]derivativePreparationExecutionProjectionItem, 0, derivativePreparationExecutionProjectionBatch)
	for rows.Next() {
		var value derivativePreparationExecutionProjectionItem
		if err = rows.Scan(&value.ordinal, &value.operation); err != nil {
			rows.Close()
			return "", err
		}
		items = append(items, value)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return "", err
	}
	if len(items) > 0 {
		bindings, lockErr := tx.Query(ctx, `SELECT DISTINCT source_binding_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND ordinal=ANY($2::bigint[]) AND source_binding_id IS NOT NULL ORDER BY source_binding_id`, p.RunID, executionProjectionOrdinals(items))
		if lockErr != nil {
			return "", lockErr
		}
		bindingIDs := make([]string, 0)
		for bindings.Next() {
			var binding string
			if lockErr = bindings.Scan(&binding); lockErr != nil {
				bindings.Close()
				return "", lockErr
			}
			bindingIDs = append(bindingIDs, binding)
		}
		bindings.Close()
		if lockErr = bindings.Err(); lockErr != nil {
			return "", lockErr
		}
		for _, bindingID := range bindingIDs {
			if _, locked := lockedBindings[bindingID]; !locked {
				return "", ErrDerivativeTargetStale
			}
		}
	}
	last := cursor
	for _, value := range items {
		bucket, bucketErr := derivativePreparationExecutionProjectionBucket(ctx, tx, p.RunID, value.ordinal)
		if bucketErr != nil {
			return "", bucketErr
		}
		var prior string
		var priorGeneration int64
		if err = tx.QueryRow(ctx, `SELECT bucket,visibility_generation FROM carlina.library_derivative_preparation_execution_items WHERE run_id=$1::uuid AND ordinal=$2 FOR UPDATE`, p.RunID, value.ordinal).Scan(&prior, &priorGeneration); err != nil {
			return "", err
		}
		var shard int16
		if err = tx.QueryRow(ctx, `SELECT mod(abs(hashtextextended($1,0)),64)::smallint`, value.operation).Scan(&shard); err != nil {
			return "", err
		}
		if priorGeneration != current {
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_shards SET `+executionProjectionCounter(bucket)+`=`+executionProjectionCounter(bucket)+`+1 WHERE run_id=$1::uuid AND shard=$2`, p.RunID, shard); err != nil {
				return "", err
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_items SET bucket=$3,visibility_generation=$4,updated_at=clock_timestamp() WHERE run_id=$1::uuid AND ordinal=$2`, p.RunID, value.ordinal, bucket, current); err != nil {
				return "", err
			}
		} else if prior != bucket {
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_shards SET `+executionProjectionCounter(prior)+`=`+executionProjectionCounter(prior)+`-1,`+executionProjectionCounter(bucket)+`=`+executionProjectionCounter(bucket)+`+1 WHERE run_id=$1::uuid AND shard=$2`, p.RunID, shard); err != nil {
				return "", err
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_items SET bucket=$3,visibility_generation=$4,updated_at=clock_timestamp() WHERE run_id=$1::uuid AND ordinal=$2`, p.RunID, value.ordinal, bucket, current); err != nil {
				return "", err
			}
		} else if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_items SET visibility_generation=$3,updated_at=clock_timestamp() WHERE run_id=$1::uuid AND ordinal=$2`, p.RunID, value.ordinal, current); err != nil {
			return "", err
		}
		last = value.ordinal
	}
	var now int64
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, p.LibraryID).Scan(&now); err != nil {
		return "", err
	}
	if now != current {
		return repository.completeDerivativePreparationExecutionProjectionOrphan(ctx, tx, job)
	}
	if len(items) == derivativePreparationExecutionProjectionBatch {
		nextPayload, marshalErr := json.Marshal(derivativePreparationExecutionProjectionPayload{RunID: p.RunID, LibraryID: p.LibraryID, Epoch: current})
		if marshalErr != nil {
			return "", marshalErr
		}
		next, enqueueErr := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "media", Kind: DerivativePreparationExecutionProjectionJobKind, Payload: nextPayload, Priority: -20, MaxAttempts: 5, IdempotencyKey: fmt.Sprintf("media.derivative_preparation_execution_projection:%s:%d:%d", p.RunID, current, last)})
		if enqueueErr != nil {
			return "", enqueueErr
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_states SET cursor_ordinal=$2,projection_job_id=$3::uuid,projection_lease_token=NULL,state='refreshing',updated_at=clock_timestamp() WHERE run_id=$1::uuid`, p.RunID, last, next.Job.ID); err != nil {
			return "", err
		}
	} else if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_states SET cursor_ordinal=$2,projection_job_id=NULL,projection_lease_token=NULL,state='clean',updated_at=clock_timestamp() WHERE run_id=$1::uuid AND observed_visibility_generation=$3`, p.RunID, last, current); err != nil {
		return "", err
	}
	done, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"projected"}`)})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return done.State, nil
}

func executionProjectionOrdinals(items []derivativePreparationExecutionProjectionItem) []int64 { // intentionally local/private payload only
	out := make([]int64, 0, len(items))
	for _, item := range items {
		out = append(out, item.ordinal)
	}
	return out
}
func executionProjectionCounter(bucket string) string {
	switch bucket {
	case "queued", "running", "partial", "completed", "failed", "superseded":
		return bucket + "_count"
	}
	panic("invalid private execution bucket")
}
func (repository *Repository) completeDerivativePreparationExecutionProjectionOrphan(ctx context.Context, tx pgx.Tx, job jobs.Job) (jobs.State, error) {
	done, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"superseded"}`)})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return done.State, nil
}

// FailDerivativePreparationExecutionProjection preserves liveness after the
// queue's bounded retry budget is exhausted or cancellation wins. The terminal
// job is retained for audit, while a fresh epoch-scoped continuation is
// atomically selected for the latest run; a newer invalidation wins naturally
// through its epoch.
func (repository *Repository) FailDerivativePreparationExecutionProjection(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	if job.Kind != DerivativePreparationExecutionProjectionJobKind {
		return jobs.Job{}, ErrDerivativePreparationInvalidInput
	}
	p, err := decodeDerivativePreparationExecutionProjectionPayload(job.Payload)
	if err != nil {
		return repository.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation_execution_projection.invalid_payload", Message: "invalid historical execution projection payload", Retryable: false})
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	libraryCurrent, err := lockProjectionPublicationLibraryTx(ctx, tx, p.LibraryID)
	if err != nil {
		return jobs.Job{}, err
	}
	if _, err = repository.jobs.LockLiveLeaseTx(ctx, tx, job.CurrentLease()); err != nil {
		return jobs.Job{}, err
	}
	if libraryCurrent {
		if err = lockProjectionPublicationEpochTx(ctx, tx, p.LibraryID); err != nil {
			return jobs.Job{}, err
		}
	}
	var currentEpoch int64
	var linked string
	err = tx.QueryRow(ctx, `SELECT epoch.generation,projection.projection_job_id::text FROM carlina.library_derivative_preparation_execution_states projection JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=projection.library_id JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=projection.run_id WHERE projection.run_id=$1::uuid AND projection.library_id=$2::uuid FOR UPDATE OF projection`, p.RunID, p.LibraryID).Scan(&currentEpoch, &linked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, err
	}
	projectionCurrent := err == nil && linked == job.ID && currentEpoch == p.Epoch
	failed, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		if projectionCurrent {
			if _, err = tx.Exec(ctx, `SELECT carlina.queue_library_derivative_preparation_execution_projection($1::uuid)`, p.LibraryID); err != nil {
				return jobs.Job{}, err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}

// ReapExpiredDerivativePreparationExecutionProjections owns registered
// projection leases that the generic queue intentionally skips.  It either
// returns the exact job to the queue or atomically publishes a successor for
// the latest matching epoch, so a refreshing status cannot be stranded by a
// worker crash.
func (repository *Repository) ReapExpiredDerivativePreparationExecutionProjections(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, ErrDerivativePreparationInvalidInput
	}
	candidates, err := repository.jobs.ListExpiredDomainRecoveryJobs(ctx, "media", DerivativePreparationExecutionProjectionJobKind, limit)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, candidate := range candidates {
		p, decodeErr := decodeDerivativePreparationExecutionProjectionPayload(candidate.Payload)
		tx, beginErr := repository.pool.Begin(ctx)
		if beginErr != nil {
			return count, beginErr
		}
		if decodeErr != nil {
			_, err = repository.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "media", DerivativePreparationExecutionProjectionJobKind, candidate.IdempotencyKey, jobs.Failure{Code: "derivative_preparation_execution_projection.invalid_payload", Message: "invalid historical execution projection payload", Retryable: false})
		} else {
			libraryCurrent, lockErr := lockProjectionPublicationLibraryTx(ctx, tx, p.LibraryID)
			if lockErr == nil {
				_, lockErr = repository.jobs.LockExpiredDomainJobTx(ctx, tx, candidate.ID, "media", DerivativePreparationExecutionProjectionJobKind, candidate.IdempotencyKey)
			}
			if lockErr == nil && libraryCurrent {
				lockErr = lockProjectionPublicationEpochTx(ctx, tx, p.LibraryID)
			}
			if lockErr != nil {
				_ = tx.Rollback(ctx)
				if errors.Is(lockErr, jobs.ErrLeaseLost) {
					continue
				}
				return count, lockErr
			}
			var epoch int64
			var linked string
			err = tx.QueryRow(ctx, `SELECT visibility.generation,projection.projection_job_id::text FROM carlina.library_derivative_preparation_execution_states projection JOIN carlina.library_derivative_preparation_execution_visibility_epochs visibility ON visibility.library_id=projection.library_id JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=projection.run_id WHERE projection.run_id=$1::uuid AND projection.library_id=$2::uuid FOR UPDATE OF projection`, p.RunID, p.LibraryID).Scan(&epoch, &linked)
			if errors.Is(err, pgx.ErrNoRows) || linked != candidate.ID || epoch != p.Epoch {
				_, err = repository.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "media", DerivativePreparationExecutionProjectionJobKind, candidate.IdempotencyKey, jobs.Failure{Code: "derivative_preparation_execution_projection.superseded", Message: "historical execution projection superseded", Retryable: false})
			} else if err == nil {
				var recovered jobs.Job
				recovered, err = repository.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "media", DerivativePreparationExecutionProjectionJobKind, candidate.IdempotencyKey, jobs.Failure{Code: "derivative_preparation_execution_projection.lease_expired", Message: "historical execution projection worker lease expired", Retryable: true})
				if err == nil && (recovered.State == jobs.StateDead || recovered.State == jobs.StateCancelled) {
					_, err = tx.Exec(ctx, `SELECT carlina.queue_library_derivative_preparation_execution_projection($1::uuid)`, p.LibraryID)
				}
			}
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			if errors.Is(err, jobs.ErrLeaseLost) {
				continue
			}
			return count, err
		}
		if err = tx.Commit(ctx); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// The projection recheck is deliberately per bounded work page.  It retains
// the exact source-visibility predicate used by catalog delivery, while the
// browser status path reads only a state row plus 64 shards.
func derivativePreparationExecutionProjectionBucket(ctx context.Context, tx pgx.Tx, runID string, ordinal int64) (string, error) {
	var bucket string
	err := tx.QueryRow(ctx, `
		WITH activity AS (
		 SELECT operation.target_count,job.state AS job_state,
		  (SELECT count(*) FROM (SELECT member.blob_id FROM carlina.derivatives member WHERE member.operation_id=work.operation_id LIMIT 22) bounded) AS member_count,
		  (SELECT count(*) FROM (SELECT member.blob_id FROM carlina.derivatives member WHERE member.operation_id=work.operation_id LIMIT 22) bounded WHERE blob_id IS NOT NULL) AS published_count,
		  (executable.library_id IS NOT NULL AND asset.state='active' AND asset.current_revision_id=work.revision_id
		   AND revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.blob_id=work.source_blob_id AND revision.sha256=work.source_sha256
		   AND asset.focal_revision=work.focal_revision AND asset.source_attachment_generation=work.source_attachment_generation
		   AND source_asset.source_binding_id IS NOT DISTINCT FROM work.source_binding_id
		   AND binding.authority_revision IS NOT DISTINCT FROM work.source_binding_authority_revision
		   AND binding.selection_generation IS NOT DISTINCT FROM work.source_selection_generation
		   AND policy.definition_digest IS NOT DISTINCT FROM work.source_selection_digest
		   AND `+access.CurrentAssetSourceVisibilitySQL+`) AS safe
		 FROM carlina.library_derivative_preparation_work_items work
		 JOIN carlina.library_derivative_preparation_runs run ON run.run_id=work.run_id
		 JOIN carlina.derivative_operations operation ON operation.operation_id=work.operation_id
		 JOIN carlina.jobs job ON job.job_id=operation.job_id
		 LEFT JOIN carlina.assets asset ON asset.asset_id=work.asset_id AND asset.library_id=work.library_id
		 LEFT JOIN carlina.asset_revisions revision ON revision.revision_id=work.revision_id AND revision.asset_id=work.asset_id AND revision.library_id=work.library_id
		 LEFT JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
		 LEFT JOIN carlina.source_assets source_asset ON source_asset.asset_id=work.asset_id AND source_asset.library_id=work.library_id
		 LEFT JOIN carlina.source_bindings binding ON binding.source_binding_id=source_asset.source_binding_id AND binding.library_id=source_asset.library_id
		 LEFT JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id AND policy.source_binding_id=binding.source_binding_id
		 LEFT JOIN carlina.library_derivative_policy_executable_current executable ON executable.library_id=run.library_id AND executable.binding_id=run.derivative_policy_binding_id AND executable.generation=run.derivative_policy_binding_generation
		 WHERE work.run_id=$1::uuid AND work.ordinal=$2 AND work.classification='scheduled'
		)
		SELECT CASE WHEN NOT safe THEN 'superseded'
		 WHEN member_count<>target_count OR published_count>target_count THEN 'failed'
		 WHEN job_state IN ('queued','waiting') AND published_count=0 THEN 'queued'
		 WHEN job_state='running' AND published_count=0 THEN 'running'
		 WHEN job_state IN ('queued','waiting','running') AND published_count>0 THEN 'partial'
		 WHEN job_state='succeeded' AND published_count=target_count THEN 'completed'
		 WHEN job_state IN ('dead','cancelled') THEN 'failed' ELSE 'failed' END FROM activity`, runID, ordinal).Scan(&bucket)
	return bucket, err
}

func decodeDerivativePreparationExecutionProjectionPayload(raw json.RawMessage) (derivativePreparationExecutionProjectionPayload, error) {
	var p derivativePreparationExecutionProjectionPayload
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || dec.Decode(&struct{}{}) != io.EOF || !uuidPattern.MatchString(strings.ToLower(p.RunID)) || !uuidPattern.MatchString(strings.ToLower(p.LibraryID)) || p.Epoch < 0 {
		return derivativePreparationExecutionProjectionPayload{}, ErrDerivativePreparationInvalidInput
	}
	return p, nil
}

func normalizeDerivativePreparation(a DerivativePreparationActor, library string, mutation bool, input DerivativePreparationInput) (string, DerivativePreparationActor, error) {
	library = strings.ToLower(strings.TrimSpace(library))
	a.UserID = strings.ToLower(strings.TrimSpace(a.UserID))
	a.SessionID = strings.ToLower(strings.TrimSpace(a.SessionID))
	a.CSRFHash = strings.ToLower(strings.TrimSpace(a.CSRFHash))
	a.RequestID = strings.TrimSpace(a.RequestID)
	if !uuidPattern.MatchString(library) || !uuidPattern.MatchString(a.UserID) || !uuidPattern.MatchString(a.SessionID) || !digestPattern.MatchString(a.CSRFHash) || (mutation && (!candidateBackfillRequestPattern.MatchString(a.RequestID) || input.ExpectedGeneration < 0 || input.IdempotencyKey != strings.TrimSpace(input.IdempotencyKey) || !candidateBackfillKeyPattern.MatchString(input.IdempotencyKey))) {
		return "", DerivativePreparationActor{}, ErrDerivativePreparationInvalidInput
	}
	return library, a, nil
}
func authorizeDerivativePreparation(ctx context.Context, tx pgx.Tx, a DerivativePreparationActor, library string) error {
	var locked string
	err := tx.QueryRow(ctx, `SELECT s.session_id::text FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=s.user_id AND m.library_id=$4::uuid WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager') FOR SHARE OF s,u,m`, a.SessionID, a.UserID, a.CSRFHash, library).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDerivativePreparationAccessDenied
	}
	return err
}
func derivativePreparationActorLive(ctx context.Context, tx pgx.Tx, a DerivativePreparationActor, library string) (bool, error) {
	var locked string
	err := tx.QueryRow(ctx, `SELECT s.session_id::text FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=s.user_id AND m.library_id=$3::uuid WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager') FOR SHARE OF s,u,m`, a.SessionID, a.UserID, library).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
func lockDerivativePreparationState(ctx context.Context, tx pgx.Tx, library string) (derivativePreparationState, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_states(library_id)VALUES($1::uuid)ON CONFLICT DO NOTHING`, library); err != nil {
		return derivativePreparationState{}, err
	}
	var s derivativePreparationState
	var current, latest sql.NullString
	err := tx.QueryRow(ctx, `SELECT generation,current_run_id::text,latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid FOR UPDATE`, library).Scan(&s.generation, &current, &latest)
	s.current = nullableCandidateString(current)
	s.latest = nullableCandidateString(latest)
	return s, err
}

// lockDerivativePreparationMeasurementsCurrentness is deliberately read-only:
// unlike the control-plane state lock, an absent state remains absent. For an
// existing latest run it holds the state head, its visibility epoch, and its
// matching execution projection through the aggregate, so an invalidation or
// latest-run replacement either waits behind this observation or makes the
// repeatable-read snapshot retry before the report is admitted.
func lockDerivativePreparationMeasurementsCurrentness(ctx context.Context, tx pgx.Tx, library string) error {
	var latest sql.NullString
	err := tx.QueryRow(ctx, `SELECT latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid FOR SHARE`, library).Scan(&latest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !latest.Valid {
		return err
	}
	var epoch int64
	err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid /* schema58_measurements_currentness */ FOR SHARE`, library).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var projectionState string
	err = tx.QueryRow(ctx, `SELECT state FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid AND library_id=$2::uuid FOR SHARE NOWAIT`, latest.String, library).Scan(&projectionState)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func derivativePreparationMeasurementsRetry(err error) bool {
	if database.IsTransactionConflict(err) {
		return true
	}
	var postgresError *pgconn.PgError
	return errors.As(err, &postgresError) && postgresError.Code == "55P03"
}

func readDerivativePreparationStatus(ctx context.Context, tx pgx.Tx, library string) (DerivativePreparationStatus, error) {
	var out DerivativePreparationStatus
	var state sql.NullString
	var p DerivativePreparationProgress
	err := tx.QueryRow(ctx, `SELECT s.generation,r.state,COALESCE(r.examined_count,0),COALESCE(r.frozen_count,0),COALESCE(r.processed_count,0),COALESCE(r.scheduled_count,0),COALESCE(r.already_ready_count,0),COALESCE(r.stale_count,0),COALESCE(r.ineligible_count,0) FROM carlina.library_derivative_preparation_states s LEFT JOIN carlina.library_derivative_preparation_runs r ON r.run_id=s.latest_run_id WHERE s.library_id=$1::uuid`, library).Scan(&out.Generation, &state, &p.Examined, &p.Frozen, &p.Processed, &p.Scheduled, &p.AlreadyReady, &p.Stale, &p.Ineligible)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if state.Valid {
		run := &DerivativePreparationRun{State: state.String, Progress: p}
		if p.Scheduled > 0 {
			execution, executionErr := readDerivativePreparationExecution(ctx, tx, library, p.Scheduled)
			if executionErr != nil {
				return out, executionErr
			}
			run.Execution = &execution
		}
		readiness, readinessErr := readDerivativePreparationReadiness(ctx, tx, library)
		if readinessErr != nil {
			return out, readinessErr
		}
		run.Readiness = readiness
		options, optionsErr := readDerivativePreparationOptions(ctx, tx, library)
		if optionsErr != nil {
			return out, optionsErr
		}
		run.Preparation = options
		out.Run = run
	}
	return out, nil
}

// readDerivativePreparationExecution deliberately aggregates only immutable
// scheduled-work provenance.  It neither exposes nor locks individual
// operations, members, jobs, assets, or source facts; a malformed linked row
// is a fail-closed status error rather than a guessed public bucket.
func readDerivativePreparationExecution(ctx context.Context, tx pgx.Tx, library string, scheduled int64) (DerivativePreparationExecutionProgress, error) {
	var execution DerivativePreparationExecutionProgress
	var observed, current int64
	err := tx.QueryRow(ctx, derivativePreparationExecutionSQL, library).Scan(
		&execution.State, &observed, &current, &execution.Queued, &execution.Running, &execution.Partial,
		&execution.Completed, &execution.Failed, &execution.Superseded,
	)
	if errors.Is(err, pgx.ErrNoRows) || observed != current || execution.State == "refreshing" {
		return DerivativePreparationExecutionProgress{State: "refreshing"}, nil
	}
	if err != nil || execution.State != "clean" || execution.Queued+execution.Running+execution.Partial+execution.Completed+execution.Failed+execution.Superseded != scheduled {
		return DerivativePreparationExecutionProgress{}, ErrConfigurationConflict
	}
	return execution, nil
}

func readDerivativePreparationMeasurements(ctx context.Context, tx pgx.Tx, library string) (DerivativePreparationMeasurements, error) {
	var measurements DerivativePreparationMeasurements
	var queueP50, queueP95, elapsedP50, elapsedP95 sql.NullInt64
	if err := tx.QueryRow(ctx, derivativePreparationMeasurementsSQL, library).Scan(
		&measurements.State,
		&measurements.CompletedOperations,
		&measurements.FailedOperations,
		&measurements.PublishedOutputBytes,
		&queueP50,
		&queueP95,
		&elapsedP50,
		&elapsedP95,
	); err != nil {
		return DerivativePreparationMeasurements{}, err
	}
	if measurements.State == "unavailable" {
		measurements.PublishedOutputBytes = "0"
		return measurements, nil
	}
	if measurements.State != "observed" || measurements.CompletedOperations < 1 ||
		!queueP50.Valid || !queueP95.Valid || !elapsedP50.Valid || !elapsedP95.Valid {
		return DerivativePreparationMeasurements{}, ErrConfigurationConflict
	}
	measurements.QueueWait = &DerivativePreparationDurationDistribution{
		Samples: measurements.CompletedOperations,
		P50MS:   queueP50.Int64,
		P95MS:   queueP95.Int64,
	}
	measurements.WorkerElapsed = &DerivativePreparationDurationDistribution{
		Samples: measurements.CompletedOperations,
		P50MS:   elapsedP50.Int64,
		P95MS:   elapsedP95.Int64,
	}
	return measurements, nil
}
func derivativePreparationReplay(ctx context.Context, tx pgx.Tx, a DerivativePreparationActor, library, key, digest string) (bool, bool, error) {
	var found string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.library_derivative_preparation_commands WHERE actor_user_id=$1::uuid AND library_id=$2::uuid AND idempotency_key=$3`, a.UserID, library, key).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if found != digest {
		return false, false, ErrDerivativePreparationReplay
	}
	return true, true, nil
}
func insertDerivativePreparationCommand(ctx context.Context, tx pgx.Tx, a DerivativePreparationActor, library, run, action, digest string, expected, result int64, key string) error {
	_, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_commands(library_id,run_id,command,command_sha256,expected_generation,resulting_generation,actor_user_id,actor_session_id,actor_csrf_hash,request_id,idempotency_key)VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7::uuid,$8::uuid,$9,$10,$11)`, library, run, action, digest, expected, result, a.UserID, a.SessionID, a.CSRFHash, a.RequestID, key)
	return err
}
func insertDerivativePreparationAudit(ctx context.Context, tx pgx.Tx, a DerivativePreparationActor, library, run, event, outcome string, details map[string]any) error {
	d, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details)VALUES($1::uuid,$2::uuid,$3::uuid,$4,'derivative_preparation',$5,$6,$7,$8::jsonb)`, a.UserID, a.SessionID, library, event, run, outcome, a.RequestID, d)
	return err
}
func derivativePreparationCommandDigest(action string, generation int64) string {
	v := sha256.Sum256([]byte(fmt.Sprintf("derivative-preparation-v1\x00%s\x00%d", action, generation)))
	return hex.EncodeToString(v[:])
}
func derivativePreparationRunDigest(scope derivativePolicyScope, parts ...string) string {
	v := sha256.Sum256([]byte(strings.Join(append([]string{scope.BindingID, fmt.Sprint(scope.Generation), scope.PolicyID, scope.DefinitionDigest}, parts...), "\x00")))
	return hex.EncodeToString(v[:])
}
func decodeDerivativePreparationPayload(raw json.RawMessage) (derivativePreparationPayload, error) {
	var p derivativePreparationPayload
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || dec.Decode(&struct{}{}) != io.EOF || !uuidPattern.MatchString(strings.ToLower(p.RunID)) || !uuidPattern.MatchString(strings.ToLower(p.LibraryID)) {
		return derivativePreparationPayload{}, ErrDerivativePreparationInvalidInput
	}
	return p, nil
}
func lockDerivativePreparationRun(ctx context.Context, tx pgx.Tx, p derivativePreparationPayload) (derivativePreparationRunRow, error) {
	var r derivativePreparationRunRow
	var cutoff, freeze sql.NullTime
	var cutoffID, freezeID, current, root sql.NullString
	err := tx.QueryRow(ctx, `SELECT run.run_id::text,run.library_id::text,run.state,run.derivative_policy_binding_id::text,run.derivative_policy_binding_generation,run.derivative_policy_id::text,policy.version,run.derivative_policy_definition_digest,run.plan_digest,run.cutoff_created_at,run.cutoff_revision_id::text,run.freeze_cursor_created_at,run.freeze_cursor_revision_id::text,COALESCE(run.schedule_cursor_ordinal,-1),run.freeze_closed_at IS NOT NULL,run.root_job_id::text,run.current_job_id::text,run.run_revision,run.created_by_user_id::text,run.created_by_session_id::text,run.request_id FROM carlina.library_derivative_preparation_runs run JOIN carlina.derivative_policies policy ON policy.policy_id=run.derivative_policy_id AND policy.definition_digest=run.derivative_policy_definition_digest WHERE run.run_id=$1::uuid AND run.library_id=$2::uuid FOR UPDATE OF run`, p.RunID, p.LibraryID).Scan(&r.id, &r.library, &r.state, &r.scope.BindingID, &r.scope.Generation, &r.scope.PolicyID, &r.scope.PolicyVersion, &r.scope.DefinitionDigest, &r.planDigest, &cutoff, &cutoffID, &freeze, &freezeID, &r.scheduleOrdinal, &r.freezeClosed, &root, &current, &r.revision, &r.actor.UserID, &r.actor.SessionID, &r.actor.RequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrDerivativePreparationNoRun
	}
	r.cutoffCreated = nullableTime(cutoff)
	r.cutoffRevision = nullableCandidateString(cutoffID)
	r.freezeCreated = nullableTime(freeze)
	r.freezeRevision = nullableCandidateString(freezeID)
	r.rootJob = nullableCandidateString(root)
	r.currentJob = nullableCandidateString(current)
	return r, err
}
func verifyDerivativePreparationJob(ctx context.Context, tx pgx.Tx, jobID string, p derivativePreparationPayload) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_jobs WHERE job_id=$1::uuid AND run_id=$2::uuid AND library_id=$3::uuid)`, jobID, p.RunID, p.LibraryID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDerivativePreparationInvalidInput
	}
	return nil
}
func reconcileDerivativePreparation(ctx context.Context, tx pgx.Tx, library, run string) error {
	if run == "" {
		return nil
	}
	var state string
	var jobState sql.NullString
	err := tx.QueryRow(ctx, `SELECT r.state,j.state FROM carlina.library_derivative_preparation_runs r LEFT JOIN carlina.jobs j ON j.job_id=r.current_job_id WHERE r.run_id=$1::uuid AND r.library_id=$2::uuid FOR UPDATE OF r`, run, library).Scan(&state, &jobState)
	if errors.Is(err, pgx.ErrNoRows) || err != nil || !jobState.Valid || state == "completed" || state == "cancelled" || state == "dead" || state == "superseded" {
		return err
	}
	if jobState.String == string(jobs.StateDead) {
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='dead',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, run)
	} else if jobState.String == string(jobs.StateCancelled) {
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_runs SET state='cancelled',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, run)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, library, run)
		}
	}
	return err
}
