package managedpurge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

const maxOutstandingConfirmationsPerSession = 16
const maxOutstandingConfirmationsPerUser = 32

type Repository struct {
	pool *pgxpool.Pool
	jobs *jobs.Repository
}

func New(pool *pgxpool.Pool, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil || jobRepository == nil {
		return nil, fmt.Errorf("managed purge requires database and jobs")
	}
	return &Repository{pool: pool, jobs: jobRepository}, nil
}

func validActor(a Actor, csrf bool) bool {
	return uuid.MatchString(a.UserID) && uuid.MatchString(a.SessionID) && strings.TrimSpace(a.RequestID) != "" && len(a.RequestID) <= 128 && (!csrf || strings.TrimSpace(a.CSRFHash) != "")
}

func (r *Repository) CreateConfirmation(ctx context.Context, actor Actor, in ConfirmationInput) (Confirmation, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		confirmation, err := r.createConfirmationOnce(ctx, actor, in)
		if !database.IsTransactionConflict(err) || ctx.Err() != nil || time.Now().After(deadline) {
			return confirmation, err
		}
		select {
		case <-ctx.Done():
			return Confirmation{}, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (r *Repository) createConfirmationOnce(ctx context.Context, actor Actor, in ConfirmationInput) (Confirmation, error) {
	if !validActor(actor, true) || !validConfirmationInput(in) {
		return Confirmation{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Confirmation{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, err := lockEligible(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return Confirmation{}, classify(err)
	}
	if a.revision != in.ExpectedRevisionID || a.generation != in.ExpectedLifecycleGeneration || a.policyGeneration != in.ExpectedPolicyGeneration || a.holdGeneration != in.ExpectedHoldGeneration {
		return Confirmation{}, ErrStale
	}
	// Serialize only this session's short-lived confirmation admission. This is
	// deliberately an advisory lock rather than a sessions-row lock, preserving
	// the asset→authority lock order used by mutation commands.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('managed_purge_confirmation_user:'||$1::text, 0))`, actor.UserID); err != nil {
		return Confirmation{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('managed_purge_confirmation_session:'||$1::text, 0))`, actor.SessionID); err != nil {
		return Confirmation{}, err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM carlina.managed_purge_confirmations WHERE session_id=$1::uuid AND (consumed_at IS NOT NULL OR expires_at<=clock_timestamp())`, actor.SessionID); err != nil {
		return Confirmation{}, err
	}
	var outstanding int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_confirmations WHERE session_id=$1::uuid AND consumed_at IS NULL AND expires_at>clock_timestamp()`, actor.SessionID).Scan(&outstanding); err != nil {
		return Confirmation{}, err
	}
	if outstanding >= maxOutstandingConfirmationsPerSession {
		return Confirmation{}, ErrUnavailable
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_confirmations WHERE user_id=$1::uuid AND consumed_at IS NULL AND expires_at>clock_timestamp()`, actor.UserID).Scan(&outstanding); err != nil {
		return Confirmation{}, err
	}
	if outstanding >= maxOutstandingConfirmationsPerUser {
		return Confirmation{}, ErrUnavailable
	}
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return Confirmation{}, fmt.Errorf("generate purge confirmation: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	digest := digest(token)
	var expires time.Time
	err = tx.QueryRow(ctx, `INSERT INTO carlina.managed_purge_confirmations(asset_id,library_id,revision_id,lifecycle_generation,policy_generation,hold_generation,user_id,session_id,token_digest,expires_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7::uuid,$8::uuid,$9,clock_timestamp()+interval '5 minutes') RETURNING expires_at`, a.asset, a.library, a.revision, a.generation, a.policyGeneration, a.holdGeneration, actor.UserID, actor.SessionID, digest).Scan(&expires)
	if err != nil {
		return Confirmation{}, fmt.Errorf("persist purge confirmation: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Confirmation{}, err
	}
	return Confirmation{Token: token, ExpiresAt: expires}, nil
}

func (r *Repository) Apply(ctx context.Context, actor Actor, in CommandInput) (Status, error) {
	if !validActor(actor, true) || !uuid.MatchString(in.AssetID) || strings.TrimSpace(in.ConfirmationToken) == "" || in.Acknowledgement != "PURGE" || !validKey(in.IdempotencyKey) {
		return Status{}, ErrInvalidInput
	}
	// A concurrent session or membership revoke can cancel the transaction.
	// Running it again reports the winning revoke as an opaque not-found.
	return database.Retry(ctx, func() (Status, error) {
		return r.applyOnce(ctx, actor, in)
	})
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, in CommandInput) (Status, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// An already published exact command is safely replayable without attempting
	// to spend its one-time confirmation again.  The idempotency key is not a
	// capability: its stored confirmation binding must still match exactly.
	confirmationDigest := digest(in.ConfirmationToken)
	commandDigest := digest(in.AssetID + "|PURGE|" + confirmationDigest)
	if status, found, err := readReplay(ctx, tx, actor, in, confirmationDigest, commandDigest); err != nil {
		return Status{}, err
	} else if found {
		status.Replayed = true
		if err = tx.Commit(ctx); err != nil {
			return Status{}, err
		}
		return status, nil
	}
	var c confirmationRow
	err = tx.QueryRow(ctx, `SELECT asset_id::text,library_id::text,revision_id::text,lifecycle_generation,policy_generation,hold_generation FROM carlina.managed_purge_confirmations WHERE token_digest=$1 AND user_id=$2::uuid AND session_id=$3::uuid AND asset_id=$4::uuid AND consumed_at IS NULL AND expires_at>clock_timestamp() FOR UPDATE`, confirmationDigest, actor.UserID, actor.SessionID, in.AssetID).Scan(&c.asset, &c.library, &c.revision, &c.generation, &c.policyGeneration, &c.holdGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrConfirmation
	}
	if err != nil {
		return Status{}, err
	}
	a, err := lockEligible(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return Status{}, classify(err)
	}
	if a.revision != c.revision || a.generation != c.generation || a.policyGeneration != c.policyGeneration || a.holdGeneration != c.holdGeneration {
		return Status{}, ErrStale
	}
	plan, err := freezePlan(ctx, tx, a)
	if err != nil {
		return Status{}, err
	}
	if len(plan) == 0 {
		return Status{}, ErrNotEligible
	}
	var purgeID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.managed_purge_intents(asset_id,library_id,observed_revision_id,execution_generation,policy_generation,hold_generation,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,confirmation_digest) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7::uuid,$8::uuid,$9,$10,$11,$12) RETURNING purge_id::text`, a.asset, a.library, a.revision, a.generation+1, a.policyGeneration, a.holdGeneration, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, commandDigest, confirmationDigest).Scan(&purgeID)
	if err != nil {
		return Status{}, fmt.Errorf("publish purge intent: %w", err)
	}
	for n, p := range plan {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_plan_items(purge_id,ordinal,blob_id,library_id,backend_key,store_id,object_key,sha256,byte_length) VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5,$6::uuid,$7,$8,$9)`, purgeID, n+1, p.blob, p.library, p.backend, p.store, p.key, p.sha, p.bytes); err != nil {
			return Status{}, err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.blobs SET state='purge_pending' WHERE blob_id=ANY($1::uuid[]) AND state='available'`, planIDs(plan)); err != nil {
		return Status{}, err
	}
	if _, err = r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: "source.purge", Payload: purgePayload(purgeID), Priority: 1000, IdempotencyKey: "source.purge." + purgeID, MaxAttempts: 5}); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.managed_purge_confirmations SET consumed_at=clock_timestamp() WHERE token_digest=$1 AND consumed_at IS NULL`, confirmationDigest); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET state='purge_pending',lifecycle_generation=lifecycle_generation+1,lifecycle_purge_id=$2::uuid,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND state='trashed' AND lifecycle_generation=$3`, a.asset, purgeID, a.generation); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation) VALUES($1::uuid,$2::uuid,$3::uuid,'requested',$4)`, purgeID, a.asset, a.library, a.generation+1); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'managed_purge.requested','managed_purge',$4,'success',$5,jsonb_build_object('generation',to_jsonb($6::bigint)))`, actor.UserID, actor.SessionID, a.library, purgeID, actor.RequestID, a.generation+1); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1,last_projection_xid=pg_current_xact_id() WHERE library_id=$1::uuid`, a.library); err != nil {
		return Status{}, err
	}
	status := Status{AssetID: a.asset, CurrentRevisionID: a.revision, LibraryID: a.library, LifecycleGeneration: a.generation + 1, State: StatePending}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, err
	}
	return status, nil
}

func (r *Repository) Status(ctx context.Context, actor Actor, assetID string) (Status, error) {
	if !validActor(actor, false) || !uuid.MatchString(assetID) {
		return Status{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, err := readOwned(ctx, tx, actor, assetID)
	if err != nil {
		return Status{}, classify(err)
	}
	s := Status{AssetID: a.asset, CurrentRevisionID: a.revision, LibraryID: a.library, LifecycleGeneration: a.generation}
	err = tx.QueryRow(ctx, `SELECT i.state,COALESCE(i.failure_code,'') FROM carlina.assets a JOIN carlina.managed_purge_intents i ON i.purge_id=a.lifecycle_purge_id WHERE a.asset_id=$1::uuid`, a.asset).Scan(&s.State, &s.FailureCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrNotEligible
	}
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, err
	}
	return s, nil
}

func (r *Repository) CleanupExpiredConfirmations(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1024 {
		return 0, ErrInvalidInput
	}
	tag, err := r.pool.Exec(ctx, `WITH doomed AS (SELECT confirmation_id FROM carlina.managed_purge_confirmations WHERE expires_at<=clock_timestamp() OR consumed_at IS NOT NULL ORDER BY expires_at FOR UPDATE SKIP LOCKED LIMIT $1) DELETE FROM carlina.managed_purge_confirmations c USING doomed WHERE c.confirmation_id=doomed.confirmation_id`, limit)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

type assetRow struct {
	asset, library, revision                     string
	generation, policyGeneration, holdGeneration int64
}
type confirmationRow = assetRow

func readOwned(ctx context.Context, tx pgx.Tx, actor Actor, asset string) (assetRow, error) {
	var a assetRow
	err := tx.QueryRow(ctx, `SELECT a.asset_id::text,a.library_id::text,a.current_revision_id::text,a.lifecycle_generation FROM carlina.assets a JOIN carlina.sessions s ON s.session_id=$2::uuid AND s.user_id=$1::uuid JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id WHERE a.asset_id=$3::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner'`, actor.UserID, actor.SessionID, asset).Scan(&a.asset, &a.library, &a.revision, &a.generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}
func lockEligible(ctx context.Context, tx pgx.Tx, actor Actor, asset string, csrf bool) (assetRow, error) {
	a, err := readOwned(ctx, tx, actor, asset)
	if err != nil {
		return a, err
	}
	var ok bool
	// Re-read and lock every mutable authority witness in one canonical query.
	// readOwned above gives the opaque ownership classification; it is not an
	// authority fence. In particular user/membership revocation must conflict
	// with this command before a confirmation or intent can commit.
	err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id JOIN carlina.sessions s ON s.session_id=$2::uuid AND s.user_id=$1::uuid JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id WHERE a.asset_id=$3::uuid AND a.state='trashed' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original' AND p.eligibility_enabled AND a.trashed_at<=clock_timestamp()-interval '30 days' AND NOT h.held AND s.csrf_hash=$4 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner' FOR UPDATE OF a FOR SHARE OF r,b,p,h,s,u,m`, actor.UserID, actor.SessionID, asset, actor.CSRFHash).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotEligible
	}
	if err != nil {
		return a, err
	}
	err = tx.QueryRow(ctx, `SELECT generation FROM carlina.retention_library_policy_states WHERE library_id=$1::uuid`, a.library).Scan(&a.policyGeneration)
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT generation FROM carlina.asset_retention_hold_states WHERE asset_id=$1::uuid`, a.asset).Scan(&a.holdGeneration)
	}
	return a, err
}

type planItem struct {
	blob, library, backend, store, key, sha string
	bytes                                   int64
}

func freezePlan(ctx context.Context, tx pgx.Tx, a assetRow) ([]planItem, error) {
	// Every historical original must be represented in the frozen plan.  Do not
	// filter unavailable/remote rows in SQL: silently omitting one would turn an
	// irreversible logical purge into a partial physical one.
	rows, err := tx.Query(ctx, `WITH ids AS (SELECT DISTINCT r.blob_id FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.asset_id=$1::uuid AND r.library_id=$2::uuid AND b.purpose='original' UNION SELECT DISTINCT i.blob_id FROM carlina.managed_ingests i JOIN carlina.blobs b ON b.blob_id=i.blob_id AND b.library_id=i.library_id WHERE i.asset_id=$1::uuid AND i.library_id=$2::uuid AND b.purpose='original') SELECT b.blob_id::text,b.library_id::text,s.backend_key,b.store_id::text,b.object_key,b.sha256,b.byte_length,b.state,s.kind,s.state FROM ids JOIN carlina.blobs b ON b.blob_id=ids.blob_id JOIN carlina.stores s ON s.store_id=b.store_id ORDER BY b.blob_id FOR UPDATE OF b,s`, a.asset, a.library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []planItem
	for rows.Next() {
		var p planItem
		var blobState, storeKind, storeState string
		if err = rows.Scan(&p.blob, &p.library, &p.backend, &p.store, &p.key, &p.sha, &p.bytes, &blobState, &storeKind, &storeState); err != nil {
			return nil, err
		}
		if blobState != "available" || storeKind != "local" || storeState != "active" {
			return nil, ErrNotEligible
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotEligible
	}
	var blocked bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM carlina.asset_revisions r WHERE r.blob_id=ANY($1::uuid[]) AND r.asset_id<>$2::uuid
		UNION ALL SELECT 1 FROM carlina.managed_ingests i WHERE i.blob_id=ANY($1::uuid[]) AND i.asset_id<>$2::uuid
		UNION ALL SELECT 1 FROM carlina.source_materializations sm WHERE sm.cache_blob_id=ANY($1::uuid[])
		UNION ALL SELECT 1 FROM carlina.derivatives d WHERE d.blob_id=ANY($1::uuid[])
		UNION ALL SELECT 1 FROM carlina.deep_zoom_tiles t WHERE t.blob_id=ANY($1::uuid[])
		UNION ALL SELECT 1 FROM carlina.derivative_operations o JOIN carlina.jobs j ON j.job_id=o.job_id WHERE o.source_blob_id=ANY($1::uuid[]) AND (o.asset_id<>$2::uuid OR j.state IN ('queued','waiting','running'))
		UNION ALL SELECT 1 FROM carlina.deep_zoom_pyramids p JOIN carlina.jobs j ON j.job_id=p.job_id WHERE p.source_blob_id=ANY($1::uuid[]) AND (p.asset_id<>$2::uuid OR j.state IN ('queued','waiting','running'))
		UNION ALL SELECT 1 FROM carlina.deep_zoom_eviction_blobs eb JOIN carlina.deep_zoom_evictions e ON e.eviction_id=eb.eviction_id JOIN carlina.blobs b ON b.blob_id=eb.blob_id AND b.library_id=eb.library_id JOIN carlina.stores s ON s.store_id=b.store_id WHERE eb.blob_id=ANY($1::uuid[]) AND (e.asset_id<>$2::uuid OR e.state IN ('queued','deleting','failed') OR eb.backend_key<>s.backend_key OR eb.object_key<>b.object_key)
		UNION ALL SELECT 1 FROM carlina.deep_zoom_evictions e WHERE e.active_blob_id=ANY($1::uuid[]) OR e.next_blob_id=ANY($1::uuid[])
	)`, planIDs(out), a.asset).Scan(&blocked)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, ErrNotEligible
	}
	return out, nil
}
func planIDs(plan []planItem) []string {
	out := make([]string, len(plan))
	for n := range plan {
		out[n] = plan[n].blob
	}
	return out
}
func readReplay(ctx context.Context, tx pgx.Tx, actor Actor, in CommandInput, confirmationDigest, commandDigest string) (Status, bool, error) {
	var s Status
	var storedConfirmation, storedCommand string
	// First distinguish a missing key (which may proceed to confirmation lookup)
	// from an existing key whose caller no longer has authority.  Both are
	// returned as opaque errors; the distinction is only needed internally to
	// avoid turning a revoked exact replay into a consumed-token response.
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.managed_purge_intents WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3)`, in.AssetID, actor.UserID, in.IdempotencyKey).Scan(&exists)
	if err != nil {
		return s, false, err
	}
	if !exists {
		return s, false, nil
	}
	// Replay is an owner command read, not an authorization bypass.  Lock the
	// durable intent/asset and the live identity witnesses in the canonical
	// order so a revoke which wins the race is observed before returning status.
	err = tx.QueryRow(ctx, `SELECT i.asset_id::text,i.observed_revision_id::text,i.library_id::text,i.execution_generation,i.state,COALESCE(i.failure_code,''),i.confirmation_digest,i.command_sha256
		FROM carlina.managed_purge_intents i
		JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
		JOIN carlina.sessions s ON s.session_id=$3::uuid AND s.user_id=$2::uuid
		JOIN carlina.users u ON u.user_id=s.user_id
		JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
		WHERE i.asset_id=$1::uuid AND i.created_by_user_id=$2::uuid AND i.created_by_session_id=$3::uuid AND i.idempotency_key=$4
		  AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
		  AND u.state='active' AND m.state='active' AND m.role='owner'
		FOR UPDATE OF i,a FOR SHARE OF s,u,m`, in.AssetID, actor.UserID, actor.SessionID, in.IdempotencyKey).Scan(&s.AssetID, &s.CurrentRevisionID, &s.LibraryID, &s.LifecycleGeneration, &s.State, &s.FailureCode, &storedConfirmation, &storedCommand)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, ErrNotFound
	}
	if err != nil {
		return s, false, err
	}
	if storedConfirmation != confirmationDigest || storedCommand != commandDigest {
		return s, false, ErrReplayConflict
	}
	return s, true, nil
}
func validConfirmationInput(in ConfirmationInput) bool {
	return uuid.MatchString(in.AssetID) && uuid.MatchString(in.ExpectedRevisionID) && in.ExpectedLifecycleGeneration >= 0 && in.ExpectedPolicyGeneration >= 0 && in.ExpectedHoldGeneration >= 0
}
func validKey(s string) bool { return s == strings.TrimSpace(s) && len(s) > 0 && len(s) <= 512 }
func digest(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func purgePayload(id string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"purge_id": id})
	return raw
}
func classify(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrStale) || errors.Is(err, ErrConfirmation) || errors.Is(err, ErrNotEligible) {
		return err
	}
	return err
}

var _ Service = (*Repository)(nil)
