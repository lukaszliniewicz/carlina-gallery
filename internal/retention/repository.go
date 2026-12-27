package retention

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const retryBudget = 2 * time.Second

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("retention repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (r *Repository) LibraryPolicy(ctx context.Context, actor Actor, libraryID string) (LibraryPolicy, error) {
	if !validActor(actor, false) || !validUUID(libraryID) {
		return LibraryPolicy{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return LibraryPolicy{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	policy, err := readPolicy(ctx, tx, actor, libraryID, false)
	if err != nil {
		return LibraryPolicy{}, err
	}
	return policy, tx.Commit(ctx)
}

func (r *Repository) SetLibraryPolicy(ctx context.Context, actor Actor, in PolicyInput) (LibraryPolicy, error) {
	if !validActor(actor, true) || !validUUID(in.LibraryID) || in.ExpectedGeneration < 0 || !validKey(in.IdempotencyKey) {
		return LibraryPolicy{}, ErrInvalidInput
	}
	digest := policyDigest(in)
	return retry(ctx, digest, func(retryCtx context.Context) (LibraryPolicy, error) {
		return r.setPolicyOnce(retryCtx, actor, in, digest)
	})
}

func (r *Repository) setPolicyOnce(ctx context.Context, actor Actor, in PolicyInput, digest string) (LibraryPolicy, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return LibraryPolicy{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	policy, err := readPolicy(ctx, tx, actor, in.LibraryID, true)
	if err != nil {
		return LibraryPolicy{}, err
	}
	var replayDigest string
	err = tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.retention_library_policy_revisions WHERE library_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, in.LibraryID, actor.UserID, in.IdempotencyKey).Scan(&replayDigest)
	if err == nil {
		if replayDigest != digest {
			return LibraryPolicy{}, ErrReplayConflict
		}
		policy.Replayed = true
		return policy, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return LibraryPolicy{}, err
	}
	if policy.Generation != in.ExpectedGeneration {
		return LibraryPolicy{}, ErrGeneration
	}
	var revisionID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.retention_library_policy_revisions(library_id,generation,eligibility_enabled,supersedes_policy_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2,$3,(SELECT head_policy_revision_id FROM carlina.retention_library_policy_states WHERE library_id=$1::uuid),$4::uuid,$5::uuid,$6,$7,$8) RETURNING policy_revision_id::text`, in.LibraryID, policy.Generation+1, in.EligibilityEnabled, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, digest).Scan(&revisionID)
	if err != nil {
		return LibraryPolicy{}, err
	}
	if tag, err := tx.Exec(ctx, `UPDATE carlina.retention_library_policy_states SET generation=$2,head_policy_revision_id=$3::uuid,eligibility_enabled=$4,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$5`, in.LibraryID, policy.Generation+1, revisionID, in.EligibilityEnabled, policy.Generation); err != nil || tag.RowsAffected() != 1 {
		if err != nil {
			return LibraryPolicy{}, err
		}
		return LibraryPolicy{}, ErrGeneration
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.retention_projection_events(library_id,event_kind,policy_revision_id) VALUES($1::uuid,'policy',$2::uuid)`, in.LibraryID, revisionID); err != nil {
		return LibraryPolicy{}, err
	}
	if err := advanceTrashProjection(ctx, tx, in.LibraryID); err != nil {
		return LibraryPolicy{}, err
	}
	if err := insertAudit(ctx, tx, actor, in.LibraryID, "retention.policy.set", revisionID, policy.Generation+1); err != nil {
		return LibraryPolicy{}, err
	}
	policy.Generation++
	policy.EligibilityEnabled = in.EligibilityEnabled
	return policy, tx.Commit(ctx)
}

func (r *Repository) HoldStatus(ctx context.Context, actor Actor, assetID string) (HoldStatus, error) {
	if !validActor(actor, false) || !validUUID(assetID) {
		return HoldStatus{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return HoldStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	status, err := readHold(ctx, tx, actor, assetID, false)
	if err != nil {
		return HoldStatus{}, err
	}
	return status, tx.Commit(ctx)
}

func (r *Repository) ApplyHold(ctx context.Context, actor Actor, in HoldInput) (HoldStatus, error) {
	if !validActor(actor, true) || !validUUID(in.AssetID) || !validUUID(in.ExpectedRevisionID) || in.ExpectedGeneration < 0 || !validKey(in.IdempotencyKey) || (in.Operation != ApplyHold && in.Operation != ReleaseHold) || (in.Operation == ApplyHold && in.ClosedReasonCategory != "") || (in.Operation == ReleaseHold && in.ClosedReasonCategory != ClosedReasonAdministrative) {
		return HoldStatus{}, ErrInvalidInput
	}
	digest := holdDigest(in)
	return retryHold(ctx, digest, func(retryCtx context.Context) (HoldStatus, error) {
		return r.applyHoldOnce(retryCtx, actor, in, digest)
	})
}

func (r *Repository) applyHoldOnce(ctx context.Context, actor Actor, in HoldInput, digest string) (HoldStatus, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return HoldStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Establish source/binding authority before taking asset/hold locks. The
	// second scope read below is intentionally not a replay shortcut: it fences
	// revocation or a lifecycle/source-head change while this lock was waited.
	pre, err := readHold(ctx, tx, actor, in.AssetID, false)
	if err != nil {
		return HoldStatus{}, err
	}
	if _, err := access.LockDerivativeSourceBinding(ctx, tx, in.AssetID, pre.LibraryID); err != nil {
		if errors.Is(err, access.ErrSourceAuthorityLost) {
			return HoldStatus{}, ErrNotFound
		}
		return HoldStatus{}, err
	}
	status, err := readHold(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return HoldStatus{}, err
	}
	if status.CurrentRevisionID != in.ExpectedRevisionID {
		return HoldStatus{}, ErrRevision
	}
	var replayDigest string
	err = tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.asset_retention_hold_revisions WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, in.AssetID, actor.UserID, in.IdempotencyKey).Scan(&replayDigest)
	if err == nil {
		if replayDigest != digest {
			return HoldStatus{}, ErrReplayConflict
		}
		status.Replayed = true
		return status, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return HoldStatus{}, err
	}
	if status.Generation != in.ExpectedGeneration {
		return HoldStatus{}, ErrGeneration
	}
	if (in.Operation == ApplyHold && status.Held) || (in.Operation == ReleaseHold && !status.Held) {
		return HoldStatus{}, ErrGeneration
	}
	var revisionID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_retention_hold_revisions(asset_id,library_id,observed_revision_id,generation,operation,closed_reason_category,supersedes_hold_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,NULLIF($6,''),(SELECT head_hold_revision_id FROM carlina.asset_retention_hold_states WHERE asset_id=$1::uuid),$7::uuid,$8::uuid,$9,$10,$11) RETURNING hold_revision_id::text`, in.AssetID, status.LibraryID, status.CurrentRevisionID, status.Generation+1, string(in.Operation), string(in.ClosedReasonCategory), actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, digest).Scan(&revisionID)
	if err != nil {
		return HoldStatus{}, err
	}
	held := in.Operation == ApplyHold
	if tag, err := tx.Exec(ctx, `UPDATE carlina.asset_retention_hold_states SET generation=$2,head_hold_revision_id=$3::uuid,held=$4,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND generation=$5`, in.AssetID, status.Generation+1, revisionID, held, status.Generation); err != nil || tag.RowsAffected() != 1 {
		if err != nil {
			return HoldStatus{}, err
		}
		return HoldStatus{}, ErrGeneration
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.retention_projection_events(library_id,asset_id,event_kind,hold_revision_id) VALUES($1::uuid,$2::uuid,'hold',$3::uuid)`, status.LibraryID, in.AssetID, revisionID); err != nil {
		return HoldStatus{}, err
	}
	if err := advanceTrashProjection(ctx, tx, status.LibraryID); err != nil {
		return HoldStatus{}, err
	}
	if err := insertAudit(ctx, tx, actor, status.LibraryID, "retention.hold."+string(in.Operation), revisionID, status.Generation+1); err != nil {
		return HoldStatus{}, err
	}
	status.Generation++
	status.Held = held
	status.State = stateFor(status.Held, status.external, status.eligible)
	return status, tx.Commit(ctx)
}

func readPolicy(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string, owner bool) (LibraryPolicy, error) {
	lock := ""
	if owner {
		lock = " FOR UPDATE OF s,u,m,p"
	}
	role := "m.state='active'"
	if owner {
		role += " AND m.role='owner'"
	}
	var p LibraryPolicy
	err := tx.QueryRow(ctx, `SELECT p.library_id::text,p.generation,p.eligibility_enabled,p.retention_days FROM carlina.retention_library_policy_states p JOIN carlina.library_memberships m ON m.library_id=p.library_id JOIN carlina.sessions s ON s.session_id=$1::uuid AND s.user_id=$2::uuid JOIN carlina.users u ON u.user_id=s.user_id WHERE p.library_id=$3::uuid AND m.user_id=s.user_id AND s.csrf_hash=$4 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND `+role+lock, actor.SessionID, actor.UserID, libraryID, actor.CSRFHash).Scan(&p.LibraryID, &p.Generation, &p.EligibilityEnabled, &p.ManagedEligibilityAfterDays)
	if errors.Is(err, pgx.ErrNoRows) {
		return LibraryPolicy{}, ErrAccessDenied
	}
	return p, err
}

func readHold(ctx context.Context, tx pgx.Tx, actor Actor, assetID string, owner bool) (HoldStatus, error) {
	lock := ""
	if owner {
		lock = " FOR UPDATE OF a,h,p FOR SHARE OF r,b,s,u,m"
	}
	role := "m.state='active'"
	if owner {
		role += " AND m.role='owner'"
	}
	var status HoldStatus
	var external, eligible bool
	err := tx.QueryRow(ctx, `SELECT a.asset_id::text,a.current_revision_id::text,a.library_id::text,h.generation,h.held,
		EXISTS(SELECT 1 FROM carlina.source_assets retention_source JOIN carlina.source_bindings retention_binding ON retention_binding.source_binding_id=retention_source.source_binding_id AND retention_binding.library_id=retention_source.library_id WHERE retention_source.asset_id=a.asset_id AND retention_source.library_id=a.library_id AND retention_binding.kind='nextcloud_dav'),
		(a.state='trashed' AND p.eligibility_enabled AND a.trashed_at<=clock_timestamp()-interval '30 days')
		FROM carlina.assets a
		JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
		JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
		JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
		JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
		JOIN carlina.library_memberships m ON m.library_id=a.library_id
		JOIN carlina.sessions s ON s.session_id=$1::uuid AND s.user_id=$2::uuid
		JOIN carlina.users u ON u.user_id=s.user_id
		WHERE a.asset_id=$3::uuid AND m.user_id=s.user_id AND a.state IN ('trash_pending','trashed','restore_pending')
		  AND r.state='ready' AND b.state='available' AND s.csrf_hash=$4 AND s.revoked_at IS NULL
		  AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND `+role+`
		  AND (
			(a.source_attachment_generation=0 AND b.purpose='original' AND NOT EXISTS(SELECT 1 FROM carlina.source_assets managed_source WHERE managed_source.asset_id=a.asset_id AND managed_source.library_id=a.library_id))
			OR EXISTS(
				SELECT 1 FROM carlina.source_assets sa
				JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
				JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
				JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
				JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
				JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
				JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=sa.library_id AND owner_membership.user_id=ca.user_id
				JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active'
				JOIN carlina.source_selection_policies policy ON policy.policy_id=sb.active_policy_id AND policy.source_binding_id=sb.source_binding_id
				JOIN carlina.source_selection_decisions decision ON decision.source_object_id=so.source_object_id AND decision.policy_id=policy.policy_id AND decision.source_binding_id=sb.source_binding_id
				JOIN carlina.source_mutation_intents intent ON intent.mutation_id=a.lifecycle_mutation_id AND intent.target_kind='nextcloud_dav'
				WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id
				  AND so.mutation_id=intent.mutation_id AND so.mutation_generation=a.lifecycle_generation AND NOT so.is_collection
				  AND ((a.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND intent.execution_generation=a.lifecycle_generation)
				    OR (a.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND intent.execution_generation=a.lifecycle_generation)
				    OR (a.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND intent.operation='trash' AND intent.execution_generation+1=a.lifecycle_generation))
				  AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision
				  AND ca.state='active' AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND decision.action='include'
			)
		  )`+lock, actor.SessionID, actor.UserID, assetID, actor.CSRFHash).Scan(&status.AssetID, &status.CurrentRevisionID, &status.LibraryID, &status.Generation, &status.Held, &external, &eligible)
	if errors.Is(err, pgx.ErrNoRows) {
		return HoldStatus{}, ErrNotFound
	}
	if err != nil {
		return HoldStatus{}, err
	}
	status.external, status.eligible = external, eligible
	status.State = stateFor(status.Held, external, eligible)
	return status, nil
}

func stateFor(held, external, eligible bool) State {
	if external {
		return ExternalRetention
	}
	if held {
		return Held
	}
	if eligible {
		return RetentionEligible
	}
	return Restorable
}
func advanceTrashProjection(ctx context.Context, tx pgx.Tx, libraryID string) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func insertAudit(ctx context.Context, tx pgx.Tx, a Actor, library, event, subject string, generation int64) error {
	d, _ := json.Marshal(map[string]any{"generation": generation})
	_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'retention',$5,'success',$6,$7::jsonb)`, a.UserID, a.SessionID, library, event, subject, a.RequestID, d)
	return err
}
func validUUID(s string) bool { return uuid.MatchString(strings.ToLower(strings.TrimSpace(s))) }
func validActor(a Actor, write bool) bool {
	return validUUID(a.UserID) && validUUID(a.SessionID) && strings.TrimSpace(a.CSRFHash) != "" && (!write || (strings.TrimSpace(a.RequestID) != "" && len(a.RequestID) <= 128))
}
func validKey(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) > 0 && len(s) <= 512 && !strings.ContainsAny(s, "\r\n\t")
}
func policyDigest(in PolicyInput) string {
	return digest(fmt.Sprintf("policy|%s|%d|%t", in.LibraryID, in.ExpectedGeneration, in.EligibilityEnabled))
}
func holdDigest(in HoldInput) string {
	return digest(fmt.Sprintf("hold|%s|%s|%d|%s|%s", in.AssetID, in.ExpectedRevisionID, in.ExpectedGeneration, in.Operation, in.ClosedReasonCategory))
}
func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func retry(ctx context.Context, d string, fn func(context.Context) (LibraryPolicy, error)) (LibraryPolicy, error) {
	retryCtx, cancel := bounded(ctx)
	defer cancel()
	for n := 0; ; n++ {
		p, err := fn(retryCtx)
		if !database.IsTransactionConflict(err) {
			return p, err
		}
		if err = wait(retryCtx, n, d); err != nil {
			return LibraryPolicy{}, ErrGeneration
		}
	}
}
func retryHold(ctx context.Context, d string, fn func(context.Context) (HoldStatus, error)) (HoldStatus, error) {
	retryCtx, cancel := bounded(ctx)
	defer cancel()
	for n := 0; ; n++ {
		p, err := fn(retryCtx)
		if !database.IsTransactionConflict(err) {
			return p, err
		}
		if err = wait(retryCtx, n, d); err != nil {
			return HoldStatus{}, ErrGeneration
		}
	}
}
func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, retryBudget)
}
func wait(ctx context.Context, n int, d string) error {
	delay := time.Duration(5*(1<<min(n, 4))) * time.Millisecond
	var j byte
	for i := range d {
		j = j*33 + d[i]
	}
	delay += time.Duration(int(j)%11) * time.Millisecond
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
