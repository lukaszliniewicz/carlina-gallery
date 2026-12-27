package places

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	resultScopeTTL                 = 5 * time.Minute
	defaultExpiredScopeCleanupSize = 256
	maximumExpiredScopeCleanupSize = 1_024
	maximumActiveScopesPerSession  = 32
	resultScopeSerializationBudget = 2 * time.Second
	resultScopeSerializationBase   = 5 * time.Millisecond
	resultScopeSerializationMax    = 50 * time.Millisecond
)

// ErrResultScopeUnavailable deliberately conflates an unknown, foreign,
// expired, revoked, or otherwise unusable result scope.
var ErrResultScopeUnavailable = errors.New("places result scope is unavailable")

// ResultActor is the minimal session witness for a Places result. CSRF remains
// an HTTP concern and is intentionally neither stored nor returned here.
type ResultActor struct{ UserID, SessionID string }

// ResultScopeCreateInput is the private creation request. MapFilterToken is
// consumed only to establish authority and never persisted with the scope.
type ResultScopeCreateInput struct {
	Actor          ResultActor
	MapFilterToken string
	Bounds         Bounds
}

// ResultScope is the deliberately tiny public-safe creation response.
type ResultScope struct {
	ID        string    `json:"result_id"`
	ExpiresAt time.Time `json:"-"`
}

// ResultScopeService is the narrow API-facing contract. Timeline composition
// lives in catalog so Places never imports its consumer (and catalog's own
// integration fixtures remain acyclic).
type ResultScopeService interface {
	CreateResultScope(context.Context, ResultScopeCreateInput) (ResultScope, error)
	CleanupExpiredResultScopes(context.Context, int) (int, error)
}

// ResultMapAccessResolver must prove that the map token belongs to exactly
// this actor, revalidating its session and current memberships. The existing
// actor-less map resolver cannot safely satisfy this interface.
type ResultMapAccessResolver interface {
	ResolveResultMapAccess(context.Context, string, string, string) (Scope, error)
}

// ResultMapAccessResolverInTransaction is implemented by the PostgreSQL
// identity repository. Keeping it optional preserves the narrow resolver seam
// for focused tests while production publication re-observes map authority in
// the serializable result transaction itself.
type ResultMapAccessResolverInTransaction interface {
	ResolveResultMapAccessInTransaction(context.Context, pgx.Tx, string, string, string) (Scope, error)
}

// ResultRepository owns opaque spatial scope creation and resolution.
// It is separate from Viewport so map rendering retains its bounded cluster
// semantics and cannot accidentally become a destructive result set.
type ResultRepository struct {
	pool interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}
	resolver ResultMapAccessResolver
	now      func() time.Time
}

// NewResultRepository wires the explicit actor-bound map resolver.
func NewResultRepository(pool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, resolver ResultMapAccessResolver) (*ResultRepository, error) {
	if pool == nil || resolver == nil {
		return nil, fmt.Errorf("places result repository dependencies are required")
	}
	return &ResultRepository{pool: pool, resolver: resolver, now: time.Now}, nil
}

func (r *ResultRepository) CreateResultScope(ctx context.Context, input ResultScopeCreateInput) (ResultScope, error) {
	actor, err := normalizeResultActor(input.Actor)
	if err != nil {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	bounds, err := normalizeResultBounds(input.Bounds)
	if err != nil || strings.TrimSpace(input.MapFilterToken) == "" {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	transactionalResolver, resolvesInTransaction := r.resolver.(ResultMapAccessResolverInTransaction)
	var retryCtx context.Context
	var cancel context.CancelFunc
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	for attempt := 0; ; attempt++ {
		attemptCtx := ctx
		if attempt > 0 {
			// The ordinary first attempt is allowed the caller's complete deadline.
			// A small independent budget exists only after PostgreSQL has actually
			// asked us to retry a serialization failure.
			if retryCtx == nil {
				retryCtx, cancel = resultScopeSerializationRetryContext(ctx)
			}
			if err := waitResultScopeSerializationRetry(retryCtx, attempt-1, resultScopeRetryJitterDigest(bounds, input.MapFilterToken)); err != nil {
				if ctx.Err() != nil {
					return ResultScope{}, ctx.Err()
				}
				return ResultScope{}, ErrResultScopeUnavailable
			}
			attemptCtx = retryCtx
		}
		var scope Scope
		if !resolvesInTransaction {
			// Focused resolvers without transaction support retain the narrow seam,
			// but must still be re-observed for every serialization retry.
			resolved, resolveErr := r.resolver.ResolveResultMapAccess(attemptCtx, input.MapFilterToken, actor.UserID, actor.SessionID)
			if resolveErr != nil {
				return ResultScope{}, ErrResultScopeUnavailable
			}
			scope, resolveErr = normalizeScope(resolved)
			if resolveErr != nil || len(scope.Libraries) == 0 {
				return ResultScope{}, ErrResultScopeUnavailable
			}
		}
		result, createErr := r.createResultScopeOnce(attemptCtx, actor, bounds, input.MapFilterToken, scope, transactionalResolver)
		if createErr == nil {
			return result, nil
		}
		if !database.IsTransactionConflict(createErr) {
			if ctx.Err() != nil {
				return ResultScope{}, ctx.Err()
			}
			if retryCtx != nil && retryCtx.Err() != nil {
				return ResultScope{}, ErrResultScopeUnavailable
			}
			return ResultScope{}, createErr
		}
		if ctx.Err() != nil {
			return ResultScope{}, ctx.Err()
		}
	}
}

// createResultScopeOnce publishes exactly one complete scope inside one
// serializable transaction. Its caller retries only transactions PostgreSQL
// has cancelled because of a concurrent one, so an unsuccessful attempt cannot leave a
// partially published selector behind.
func (r *ResultRepository) createResultScopeOnce(ctx context.Context, actor ResultActor, bounds Bounds, mapToken string, scope Scope, transactionalResolver ResultMapAccessResolverInTransaction) (ResultScope, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return ResultScope{}, fmt.Errorf("begin places result scope: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if transactionalResolver != nil {
		resolved, resolveErr := transactionalResolver.ResolveResultMapAccessInTransaction(ctx, tx, mapToken, actor.UserID, actor.SessionID)
		if database.IsTransactionConflict(resolveErr) {
			return ResultScope{}, resolveErr
		}
		if resolveErr != nil {
			return ResultScope{}, ErrResultScopeUnavailable
		}
		scope, resolveErr = normalizeScope(resolved)
		if resolveErr != nil || len(scope.Libraries) == 0 {
			return ResultScope{}, ErrResultScopeUnavailable
		}
	}
	now := r.now().UTC()
	expires := now.Add(resultScopeTTL)
	// Scope rows contain private selector geometry. Opportunistically remove a
	// bounded expired cohort on creation; session deletion provides the other
	// lifecycle path through the schema's cascading owner key.
	if _, err := purgeExpiredResultScopes(ctx, tx, now, defaultExpiredScopeCleanupSize); err != nil {
		return ResultScope{}, fmt.Errorf("purge expired places result scopes: %w", err)
	}
	// Lock the session row to serialize the active-scope cap. It also fences a
	// concurrent revoke between actor-bound map authorization and publication.
	var lockedSession string
	if err := tx.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE session_id=$1::uuid AND user_id=$2::uuid FOR UPDATE`, actor.SessionID, actor.UserID).Scan(&lockedSession); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ResultScope{}, ErrResultScopeUnavailable
		}
		return ResultScope{}, fmt.Errorf("lock places result session: %w", err)
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.places_result_scopes WHERE session_id=$1::uuid AND expires_at>$2`, actor.SessionID, now).Scan(&active); err != nil {
		return ResultScope{}, fmt.Errorf("count active places result scopes: %w", err)
	}
	if active >= maximumActiveScopesPerSession {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	selectorDocument, err := scope.Selector.CanonicalJSON()
	if err != nil || scope.SelectorDigest == "" {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	selectorDigest := scope.SelectorDigest
	var result ResultScope
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.places_result_scopes(
			selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,created_at,expires_at)
		SELECT 'places-result-v2',$1,$2::jsonb,$3::uuid,$4::uuid,$5,$6,$7,$8,$9,$10,$11,
			LEAST($12, session.idle_expires_at, session.absolute_expires_at)
		FROM carlina.sessions AS session
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=session.user_id
		WHERE session.session_id=$4::uuid AND session.user_id=$3::uuid
		  AND session.revoked_at IS NULL AND session.idle_expires_at>$11 AND session.absolute_expires_at>$11
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'
		RETURNING result_id::text, expires_at`, selectorDigest, selectorDocument, actor.UserID, actor.SessionID,
		bounds.West, bounds.South, bounds.East, bounds.North, bounds.West > bounds.East, scope.CoarseGeohashLength, now, expires).Scan(&result.ID, &result.ExpiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ResultScope{}, ErrResultScopeUnavailable
		}
		return ResultScope{}, fmt.Errorf("create places result scope: %w", err)
	}
	for _, library := range scope.Libraries {
		command, err := tx.Exec(ctx, `
			INSERT INTO carlina.places_result_scope_members(result_id,library_id)
			SELECT $1::uuid, membership.library_id
			FROM carlina.library_memberships AS membership
			WHERE membership.library_id=$2::uuid AND membership.user_id=$3::uuid
			  AND membership.state='active' AND membership.location_precision IN ('exact','coarse')`, result.ID, library.LibraryID, actor.UserID)
		if err != nil {
			return ResultScope{}, fmt.Errorf("store places result library: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ResultScope{}, ErrResultScopeUnavailable
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ResultScope{}, fmt.Errorf("commit places result scope: %w", err)
	}
	result.ExpiresAt = result.ExpiresAt.UTC()
	return result, nil
}

// CleanupExpiredResultScopes is the normal process maintenance hook. Each
// transaction deletes no more than maximum locked expired scopes, but one call
// drains successive batches until it encounters a short batch or its context
// expires. The caller normally runs this at a one-minute cadence; cleanup is
// best effort rather than an exact physical-retention guarantee under outage or
// sustained expiry backlog, and never needs a browser create request.
func (r *ResultRepository) CleanupExpiredResultScopes(ctx context.Context, maximum int) (int, error) {
	if maximum == 0 {
		maximum = defaultExpiredScopeCleanupSize
	}
	if maximum < 1 || maximum > maximumExpiredScopeCleanupSize {
		return 0, fmt.Errorf("places result cleanup maximum must be between 1 and %d", maximumExpiredScopeCleanupSize)
	}
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return total, fmt.Errorf("begin places result cleanup: %w", err)
		}
		deleted, purgeErr := purgeExpiredResultScopes(ctx, tx, r.now().UTC(), maximum)
		if purgeErr != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return total, fmt.Errorf("purge expired places result scopes: %w", purgeErr)
		}
		if err := tx.Commit(ctx); err != nil {
			return total, fmt.Errorf("commit places result cleanup: %w", err)
		}
		total += deleted
		if deleted < maximum {
			return total, nil
		}
	}
}

func resultScopeSerializationRetryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, resultScopeSerializationBudget)
}

// resultScopeRetryJitterDigest never enters persisted scope authority or a
// response. It merely gives simultaneous opaque-token retries a stable local
// stagger before their next fresh authorization observation.
func resultScopeRetryJitterDigest(bounds Bounds, mapToken string) string {
	tokenDigest := sha256.Sum256([]byte(mapToken))
	sum := sha256.Sum256([]byte(fmt.Sprintf("places-result-retry-v1\x00%.12g\x00%.12g\x00%.12g\x00%.12g\x00%s", bounds.West, bounds.South, bounds.East, bounds.North, hex.EncodeToString(tokenDigest[:]))))
	return hex.EncodeToString(sum[:])
}

func waitResultScopeSerializationRetry(ctx context.Context, attempt int, digest string) error {
	delay := resultScopeSerializationBase
	for i := 0; i < attempt && delay < resultScopeSerializationMax; i++ {
		delay *= 2
	}
	if delay > resultScopeSerializationMax {
		delay = resultScopeSerializationMax
	}
	var jitter uint8
	for i := range digest {
		jitter = jitter*33 + digest[i]
	}
	delay += time.Duration((int(jitter)+attempt*17)%11) * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func purgeExpiredResultScopes(ctx context.Context, tx pgx.Tx, now time.Time, maximum int) (int, error) {
	command, err := tx.Exec(ctx, `
		WITH expired AS (
			SELECT result_id FROM carlina.places_result_scopes
			WHERE expires_at <= $1 ORDER BY expires_at,result_id LIMIT $2 FOR UPDATE SKIP LOCKED
		)
		DELETE FROM carlina.places_result_scopes AS scope USING expired WHERE scope.result_id=expired.result_id`, now, maximum)
	if err != nil {
		return 0, err
	}
	return int(command.RowsAffected()), nil
}

// TimelineScope is the safe, transaction-bound bridge consumed by catalog.
// It has no coordinates, selector values, feature IDs, or map token.
type TimelineScope struct {
	ResultID       string                    `json:"-"`
	UserID         string                    `json:"-"`
	SelectorDigest string                    `json:"-"`
	CursorDigest   string                    `json:"-"`
	LibraryIDs     []string                  `json:"-"`
	Selector       catalogpredicate.Selector `json:"-"`
}

// ResolveTimelineScopeInTransaction revalidates one opaque result scope in
// the same repeatable-read transaction that catalog will page.
func (r *ResultRepository) ResolveTimelineScopeInTransaction(ctx context.Context, tx pgx.Tx, actor ResultActor, resultID string) (TimelineScope, error) {
	actor, err := normalizeResultActor(actor)
	if err != nil || !validResultID(resultID) {
		return TimelineScope{}, ErrResultScopeUnavailable
	}
	resultID = strings.ToLower(strings.TrimSpace(resultID))
	resolved, err := resolveResultScope(ctx, tx, actor, resultID, r.now().UTC())
	if err != nil {
		return TimelineScope{}, err
	}
	return TimelineScope{ResultID: resultID, UserID: actor.UserID, SelectorDigest: resolved.selectorDigest, CursorDigest: resolved.cursorDigest, LibraryIDs: resolved.libraries, Selector: resolved.selector}, nil
}

type resolvedResultScope struct {
	selectorDigest string
	cursorDigest   string
	libraries      []string
	selector       catalogpredicate.Selector
}

func resolveResultScope(ctx context.Context, tx pgx.Tx, actor ResultActor, resultID string, now time.Time) (resolvedResultScope, error) {
	rows, err := tx.Query(ctx, `
		SELECT scope.selector_version, scope.selector_digest, scope.selector_document, member.library_id::text, membership.membership_revision,
			membership.location_precision, COALESCE(state.cursor_epoch,0),
			COALESCE(analysis.generation,0), COALESCE(taxonomy.generation,0), COALESCE(tags.generation,0)
		FROM carlina.places_result_scopes AS scope
		JOIN carlina.sessions AS session ON session.session_id=scope.session_id AND session.user_id=scope.user_id
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=scope.user_id
		JOIN carlina.places_result_scope_members AS member ON member.result_id=scope.result_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=member.library_id AND membership.user_id=scope.user_id
		LEFT JOIN carlina.places_result_library_states AS state ON state.library_id=member.library_id
		LEFT JOIN carlina.library_analysis_projection_epochs AS analysis ON analysis.library_id=member.library_id
		LEFT JOIN carlina.taxonomy_states AS taxonomy ON taxonomy.library_id=member.library_id
		LEFT JOIN carlina.catalog_tag_projection_library_states AS tags ON tags.library_id=member.library_id
		WHERE scope.result_id=$1::uuid AND scope.user_id=$2::uuid AND scope.session_id=$3::uuid AND scope.expires_at>$4
		  AND session.revoked_at IS NULL AND session.idle_expires_at>$4 AND session.absolute_expires_at>$4
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active' AND membership.state='active'
		ORDER BY member.library_id`, resultID, actor.UserID, actor.SessionID, now)
	if err != nil {
		return resolvedResultScope{}, fmt.Errorf("read places result scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"places-result-cursor-v3", capturedate.EffectiveSelectorVersion}
	var result resolvedResultScope
	for rows.Next() {
		var libraryID, precision string
		var revision, epoch int64
		var textWitness catalogpredicate.TextAuthorityWitness
		var version, selector string
		var document []byte
		if err := rows.Scan(&version, &selector, &document, &libraryID, &revision, &precision, &epoch, &textWitness.AnalysisGeneration, &textWitness.TaxonomyGeneration, &textWitness.TagGeneration); err != nil {
			return resolvedResultScope{}, fmt.Errorf("scan places result scope: %w", err)
		}
		if result.selectorDigest == "" {
			if version != "places-result-v2" {
				return resolvedResultScope{}, ErrResultScopeUnavailable
			}
			decoded, decodeErr := catalogpredicate.DecodeSelectorJSON(document)
			if decodeErr != nil || decoded.Digest() == "" || decoded.Digest() != selector {
				return resolvedResultScope{}, ErrResultScopeUnavailable
			}
			result.selectorDigest = selector
			result.selector = decoded
		} else if version != "places-result-v2" || selector != result.selectorDigest {
			return resolvedResultScope{}, ErrResultScopeUnavailable
		}
		result.libraries = append(result.libraries, libraryID)
		parts = append(parts, libraryID, fmt.Sprintf("%d", revision), precision, fmt.Sprintf("%d", epoch))
		if result.selector.Descriptor().Features&(catalogpredicate.HasText|catalogpredicate.HasAnalysisTags) != 0 {
			textWitness.LibraryID = libraryID
			parts = append(parts, textWitness.DigestParts()...)
		}
	}
	if err := rows.Err(); err != nil {
		return resolvedResultScope{}, fmt.Errorf("iterate places result scope: %w", err)
	}
	if result.selectorDigest == "" || len(result.libraries) == 0 {
		return resolvedResultScope{}, ErrResultScopeUnavailable
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	result.cursorDigest = hex.EncodeToString(digest[:])
	return result, nil
}

func normalizeResultActor(actor ResultActor) (ResultActor, error) {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) {
		return ResultActor{}, errors.New("invalid result actor")
	}
	return actor, nil
}
func validResultID(value string) bool {
	return uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(value)))
}
func normalizeResultBounds(bounds Bounds) (Bounds, error) {
	normalized, err := normalizeQuery(ViewportQuery{Bounds: bounds, Zoom: 0, Limit: 1})
	if err != nil {
		return Bounds{}, err
	}
	return normalized.Bounds, nil
}
func resultSelectorDigest(bounds Bounds, coarse int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("places-result-v1\x00%.12g\x00%.12g\x00%.12g\x00%.12g\x00%d", bounds.West, bounds.South, bounds.East, bounds.North, coarse)))
	return hex.EncodeToString(sum[:])
}
