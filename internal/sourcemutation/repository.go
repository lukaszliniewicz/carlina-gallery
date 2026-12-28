package sourcemutation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

const maximumHistory = 20
const retryBudget = 30 * time.Second

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type Repository struct {
	pool *pgxpool.Pool
	jobs *jobs.Repository
}

func NewRepository(pool *pgxpool.Pool, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil || jobRepository == nil {
		return nil, fmt.Errorf("source mutation repository requires database and jobs")
	}
	return &Repository{pool: pool, jobs: jobRepository}, nil
}

func (r *Repository) Status(ctx context.Context, actor Actor, assetID string) (Status, error) {
	if !validActor(actor, false) || !uuid.MatchString(assetID) {
		return Status{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, fmt.Errorf("begin source mutation status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, err := authorize(ctx, tx, actor, assetID, false)
	if err != nil {
		return Status{}, classify(err)
	}
	s, err := readStatus(ctx, tx, a)
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit source mutation status: %w", err)
	}
	return s, nil
}

func (r *Repository) Apply(ctx context.Context, actor Actor, in Input) (Status, error) {
	if !validActor(actor, true) || !validInput(in) {
		return Status{}, ErrInvalidInput
	}
	digest := digestInput(in)
	retryCtx, cancel := boundedContext(ctx)
	defer cancel()
	var last error
	for attempt := 0; ; attempt++ {
		s, err := r.applyOnce(retryCtx, actor, in, digest)
		if err == nil {
			return s, nil
		}
		if !database.IsTransactionConflict(err) {
			return r.resolve(ctx, actor, in, digest, err)
		}
		last = err
		if err = waitRetry(retryCtx, attempt); err != nil {
			return r.resolve(ctx, actor, in, digest, last)
		}
	}
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, in Input, digest string) (Status, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	s, err := r.applyInTx(ctx, tx, actor, in, digest)
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, err
	}
	return s, nil
}

// applyInTx is the exact ordinary per-item publication path. Batch issuance
// calls it inside its parent/item transaction so a cancellation cannot race
// between creating a child job and recording its durable linkage.
func (r *Repository) applyInTx(ctx context.Context, tx pgx.Tx, actor Actor, in Input, digest string) (Status, error) {
	a, err := authorize(ctx, tx, actor, in.AssetID, false)
	if err != nil {
		return Status{}, err
	}
	if a.revisionID != in.ExpectedRevisionID {
		return Status{}, ErrRevision
	}
	if !a.writable {
		return Status{}, ErrAccessDenied
	}
	binding, err := access.LockAssetSourceBinding(ctx, tx, a.assetID, a.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return Status{}, ErrNotFound
	}
	if err != nil {
		return Status{}, err
	}
	if binding == "nextcloud_dav" {
		// The binding lock can wait behind a grant/credential change. Revalidate
		// the browser session, CSRF, membership and exact ready revision after
		// acquiring it before publishing a remote command.
		a, err = authorize(ctx, tx, actor, in.AssetID, true)
		if err != nil {
			return Status{}, err
		}
		if a.revisionID != in.ExpectedRevisionID {
			return Status{}, ErrRevision
		}
		return r.applyNextcloudOnce(ctx, tx, actor, in, digest, a)
	}
	if binding != "" {
		return Status{}, ErrUnsupported
	}
	// A waited source/asset lock is not durable authority; reacquire browser and
	// exact managed-original fences before considering replay or publication.
	a, err = authorize(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return Status{}, err
	}
	if !a.writable {
		return Status{}, ErrAccessDenied
	}
	if a.revisionID != in.ExpectedRevisionID {
		return Status{}, ErrRevision
	}
	replay, err := findReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if err != nil {
		return Status{}, err
	}
	if replay.found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		s, err := readStatus(ctx, tx, a)
		if err != nil {
			return Status{}, err
		}
		s.Replayed = true
		return s, nil
	}
	if a.generation != in.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	if (in.Operation == Trash && a.state != Active) || (in.Operation == Restore && a.state != Trashed) {
		return Status{}, ErrGeneration
	}
	pending := TrashPending
	if in.Operation == Restore {
		pending = RestorePending
	}
	mutationID, err := insertIntent(ctx, tx, actor, in, digest, a)
	if err != nil {
		return Status{}, err
	}
	if _, err = r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: "source.mutation", Payload: mutationPayload(mutationID, a.generation+1), Priority: 900, IdempotencyKey: "source.mutation." + mutationID, MaxAttempts: 5}); err != nil {
		return Status{}, fmt.Errorf("enqueue source mutation: %w", err)
	}
	if err = insertEvent(ctx, tx, mutationID, a, in.Operation, "requested", a.state, pending, ""); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, actor, a.libraryID, mutationID, in.Operation, "requested", a.generation+1); err != nil {
		return Status{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.assets SET state=$4,lifecycle_generation=$3,lifecycle_mutation_id=$5::uuid,trashed_at=CASE WHEN $4='active' THEN NULL ELSE COALESCE(trashed_at,clock_timestamp()) END,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND library_id=$2::uuid AND lifecycle_generation=$6 AND state=$7`, a.assetID, a.libraryID, a.generation+1, string(pending), mutationID, a.generation, string(a.state))
	if err != nil {
		return Status{}, err
	}
	if result.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	if err = advanceTrashProjection(ctx, tx, a.libraryID); err != nil {
		return Status{}, err
	}
	a.generation++
	a.state = pending
	s, err := readStatus(ctx, tx, a)
	if err != nil {
		return Status{}, err
	}
	return s, nil
}

func (r *Repository) resolve(ctx context.Context, actor Actor, in Input, digest string, err error) (Status, error) {
	if !concurrency(err) {
		return Status{}, classify(err)
	}
	retryCtx, cancel := boundedContext(ctx)
	defer cancel()
	for n := 0; ; n++ {
		s, found, e := r.resolveOnce(retryCtx, actor, in, digest)
		if !database.IsTransactionConflict(e) {
			if e != nil {
				return Status{}, classify(e)
			}
			if found {
				return s, nil
			}
			return Status{}, ErrGeneration
		}
		if waitRetry(retryCtx, n) != nil {
			return Status{}, ErrGeneration
		}
	}
}
func (r *Repository) resolveOnce(ctx context.Context, actor Actor, in Input, d string) (Status, bool, error) {
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return Status{}, false, e
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, e := authorize(ctx, tx, actor, in.AssetID, false)
	if e != nil {
		return Status{}, false, e
	}
	if !a.writable {
		return Status{}, false, ErrAccessDenied
	}
	if a.revisionID != in.ExpectedRevisionID {
		return Status{}, false, ErrRevision
	}
	b, e := access.LockAssetSourceBinding(ctx, tx, a.assetID, a.libraryID)
	if errors.Is(e, access.ErrSourceAuthorityLost) {
		return Status{}, false, ErrNotFound
	}
	if e != nil {
		return Status{}, false, e
	}
	if b == "nextcloud_dav" {
		a, e = authorize(ctx, tx, actor, in.AssetID, true)
		if e != nil {
			return Status{}, false, e
		}
		if !a.writable {
			return Status{}, false, ErrAccessDenied
		}
		if a.revisionID != in.ExpectedRevisionID {
			return Status{}, false, ErrRevision
		}
		re, e := findReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
		if e != nil {
			return Status{}, false, e
		}
		if !re.found {
			return Status{}, false, tx.Commit(ctx)
		}
		if re.digest != d {
			return Status{}, false, ErrReplayConflict
		}
		s, e := readStatus(ctx, tx, a)
		if e != nil {
			return Status{}, false, e
		}
		s.Replayed = true
		return s, true, tx.Commit(ctx)
	}
	if b != "" {
		return Status{}, false, ErrUnsupported
	}
	a, e = authorize(ctx, tx, actor, in.AssetID, true)
	if e != nil {
		return Status{}, false, e
	}
	if !a.writable {
		return Status{}, false, ErrAccessDenied
	}
	if a.revisionID != in.ExpectedRevisionID {
		return Status{}, false, ErrRevision
	}
	re, e := findReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if e != nil {
		return Status{}, false, e
	}
	if !re.found {
		if e = tx.Commit(ctx); e != nil {
			return Status{}, false, e
		}
		return Status{}, false, nil
	}
	if re.digest != d {
		return Status{}, false, ErrReplayConflict
	}
	s, e := readStatus(ctx, tx, a)
	if e != nil {
		return Status{}, false, e
	}
	s.Replayed = true
	e = tx.Commit(ctx)
	return s, true, e
}

type asset struct {
	assetID, libraryID, revisionID, mutationID string
	generation                                 int64
	state                                      LifecycleState
	writable, editable, managed                bool
}

func authorize(ctx context.Context, tx pgx.Tx, actor Actor, id string, lock bool) (asset, error) {
	clause := ""
	if lock {
		clause = " FOR UPDATE OF asset,current_revision,current_revision_blob FOR SHARE OF session,user_row,membership"
	}
	var a asset
	var role string
	restoreMaterializationGap := false
	e := tx.QueryRow(ctx, `SELECT asset.asset_id::text,asset.library_id::text,asset.current_revision_id::text,asset.lifecycle_generation,asset.state,membership.role,(asset.source_attachment_generation=0 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id)) FROM carlina.assets asset JOIN carlina.asset_revisions current_revision ON current_revision.revision_id=asset.current_revision_id AND current_revision.asset_id=asset.asset_id AND current_revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=current_revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND current_revision.state='ready' AND current_revision_blob.state='available' AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active' AND ((asset.source_attachment_generation=0 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id) AND current_revision_blob.purpose='original') OR (asset.state IN ('active','trash_pending','trashed','restore_pending') AND current_revision_blob.purpose IN ('original','cache','source') AND (`+access.CurrentAssetSourceVisibilitySQL+` OR EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav' JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.users source_owner ON source_owner.user_id=ca.user_id JOIN carlina.library_memberships source_membership ON source_membership.library_id=sa.library_id AND source_membership.user_id=ca.user_id JOIN carlina.connector_credentials cc ON cc.connector_account_id=ca.connector_account_id AND cc.secret_kind='app_password' AND cc.state='active' JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.source_mutation_intents i ON i.mutation_id=asset.lifecycle_mutation_id AND i.target_kind='nextcloud_dav' WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id AND so.mutation_id=i.mutation_id AND so.mutation_generation=asset.lifecycle_generation AND NOT so.is_collection AND ((asset.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND i.execution_generation=asset.lifecycle_generation) OR (asset.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND i.execution_generation=asset.lifecycle_generation) OR (asset.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND i.execution_generation+1=asset.lifecycle_generation)) AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND source_owner.state='active' AND source_membership.state='active' AND source_membership.role IN ('owner','manager','contributor') AND sd.action='include'))))`+clause, id, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&a.assetID, &a.libraryID, &a.revisionID, &a.generation, &a.state, &role, &a.managed)
	if errors.Is(e, pgx.ErrNoRows) {
		// A successfully restored in-root object may already be active but still
		// require a successor materialization because its immutable name/mtime
		// witness changed. It remains catalog-hidden; only its own lifecycle
		// Status may traverse this exact terminal restore authority.
		e = tx.QueryRow(ctx, `SELECT asset.asset_id::text,asset.library_id::text,asset.current_revision_id::text,asset.lifecycle_generation,asset.state,membership.role,false FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id JOIN carlina.source_assets sa ON sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav' JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.users owner_row ON owner_row.user_id=ca.user_id JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=asset.library_id AND owner_membership.user_id=ca.user_id JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active' JOIN carlina.source_selection_policies policy ON policy.policy_id=sb.active_policy_id AND policy.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions decision ON decision.source_object_id=so.source_object_id AND decision.policy_id=policy.policy_id AND decision.source_binding_id=sb.source_binding_id JOIN carlina.source_mutation_intents intent ON intent.mutation_id=asset.lifecycle_mutation_id AND intent.target_kind='nextcloud_dav' JOIN carlina.nextcloud_mutation_remote_evidence evidence ON evidence.mutation_id=intent.mutation_id AND evidence.evidence_kind='restore_verified' WHERE asset.asset_id=$1::uuid AND asset.state='active' AND revision.state='ready' AND blob.state='available' AND blob.purpose IN ('original','cache','source') AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active' AND intent.operation='restore' AND intent.execution_generation+1=asset.lifecycle_generation AND so.mutation_id=intent.mutation_id AND so.mutation_generation=asset.lifecycle_generation AND so.mutation_state='active' AND so.state IN ('active','missing') AND NOT so.is_collection AND so.external_id='fileid:'||evidence.remote_file_id AND so.path=evidence.observed_path AND so.name=evidence.observed_name AND so.etag=evidence.observed_etag AND so.content_length=evidence.observed_byte_length AND so.media_type=evidence.observed_media_type AND so.modified_at IS NOT DISTINCT FROM evidence.observed_modified_at AND so.permissions=evidence.observed_permissions AND (sg.root_path='/' OR evidence.observed_path=sg.root_path OR left(evidence.observed_path,length(sg.root_path)+1)=sg.root_path||'/') AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND owner_row.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND decision.action='include'`+clause, id, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&a.assetID, &a.libraryID, &a.revisionID, &a.generation, &a.state, &role, &a.managed)
		if e == nil {
			restoreMaterializationGap = true
		}
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return asset{}, ErrNotFound
	}
	if e != nil {
		return asset{}, e
	}
	a.writable = role == "owner" || role == "manager" || role == "contributor"
	a.editable = a.writable && a.managed
	if !a.editable && a.writable && !restoreMaterializationGap {
		// The browser receives only this boolean. The full source identity and
		// capability proof remain private to the authoritative Apply query.
		var mutable bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav' JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.connector_credentials cc ON cc.connector_account_id=ca.connector_account_id AND cc.secret_kind='app_password' AND cc.state='active' WHERE sa.asset_id=$1::uuid AND sa.library_id=$2::uuid AND so.identity_kind='fileid' AND so.state='active' AND so.mutation_state IN ('active','trashed') AND NOT so.is_collection AND (so.handled_version<>so.version) IS NOT TRUE AND position('D' in upper(coalesce(so.permissions,'')))>0 AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND ca.server_url=`+nextcloudsettings.SavedAddressSQL+` AND ca.user_id=$3::uuid AND coalesce(ca.capabilities #>> '{files,undelete}','false')='true')`, a.assetID, a.libraryID, actor.UserID).Scan(&mutable)
		if e != nil {
			return asset{}, e
		}
		a.editable = mutable
	}
	return a, nil
}

type replay struct {
	found  bool
	digest string
}

func findReplay(ctx context.Context, tx pgx.Tx, asset, user, key string) (replay, error) {
	var d string
	e := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.source_mutation_intents WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, asset, user, key).Scan(&d)
	if errors.Is(e, pgx.ErrNoRows) {
		return replay{}, nil
	}
	return replay{true, d}, e
}
func insertIntent(ctx context.Context, tx pgx.Tx, actor Actor, in Input, d string, a asset) (string, error) {
	var id string
	e := tx.QueryRow(ctx, `INSERT INTO carlina.source_mutation_intents(asset_id,library_id,observed_revision_id,execution_generation,operation,target_kind,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,'managed_original',$6::uuid,$7::uuid,$8,$9,$10) RETURNING mutation_id::text`, a.assetID, a.libraryID, a.revisionID, a.generation+1, string(in.Operation), actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, d).Scan(&id)
	return id, e
}
func insertEvent(ctx context.Context, tx pgx.Tx, id string, a asset, op Operation, transition string, from, to LifecycleState, failure string) error {
	_, e := tx.Exec(ctx, `INSERT INTO carlina.asset_lifecycle_events(asset_id,library_id,mutation_id,generation,operation,transition,from_state,to_state,observed_revision_id,failure_code) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8,$9::uuid,NULLIF($10,''))`, a.assetID, a.libraryID, id, a.generation+1, op, transition, from, to, a.revisionID, failure)
	return e
}
func insertAudit(ctx context.Context, tx pgx.Tx, actor Actor, library, id string, op Operation, transition string, g int64) error {
	d, _ := json.Marshal(map[string]any{"operation": op, "transition": transition, "generation": g})
	_, e := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'source_mutation',$5,'success',$6,$7::jsonb)`, actor.UserID, actor.SessionID, library, "source_mutation."+string(op), id, actor.RequestID, d)
	return e
}

// advanceTrashProjection is deliberately called only after the exact asset
// lifecycle CAS has succeeded.  The database's deferred pair of validators
// then proves both directions: every lifecycle head change has an epoch, and
// every non-initial epoch has a same-transaction append-only event.  This
// keeps the established asset/domain locks ahead of the library epoch lock.
func advanceTrashProjection(ctx context.Context, tx pgx.Tx, libraryID string) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID)
	if err != nil {
		return fmt.Errorf("advance trash projection: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func readStatus(ctx context.Context, tx pgx.Tx, a asset) (Status, error) {
	s := Status{AssetID: a.assetID, LibraryID: a.libraryID, CurrentRevisionID: a.revisionID, Generation: a.generation, LifecycleState: a.state, Editable: a.editable, AllowedOperations: []Operation{}, History: []History{}}
	if a.editable {
		if a.state == Active {
			s.AllowedOperations = []Operation{Trash}
		}
		if a.state == Trashed {
			s.AllowedOperations = []Operation{Restore}
		}
	}
	if a.state == TrashPending || a.state == RestorePending {
		var m Mutation
		e := tx.QueryRow(ctx, `SELECT i.mutation_id::text,i.operation,i.execution_generation,i.created_at FROM carlina.source_mutation_intents i WHERE i.mutation_id=(SELECT lifecycle_mutation_id FROM carlina.assets WHERE asset_id=$1::uuid)`, a.assetID).Scan(&m.MutationID, &m.Operation, &m.ExecutionGeneration, &m.CreatedAt)
		if e != nil {
			return s, e
		}
		s.ActiveMutation = &m
	}
	rows, e := tx.Query(ctx, `SELECT e.lifecycle_event_id::text,e.mutation_id::text,e.operation,e.transition,e.to_state,e.failure_code,e.created_at,u.display_name FROM carlina.asset_lifecycle_events e JOIN carlina.source_mutation_intents i ON i.mutation_id=e.mutation_id JOIN carlina.users u ON u.user_id=i.created_by_user_id WHERE e.asset_id=$1::uuid ORDER BY e.generation DESC LIMIT $2`, a.assetID, maximumHistory)
	if e != nil {
		return s, e
	}
	defer rows.Close()
	for rows.Next() {
		var h History
		var op string
		var state string
		var failure sql.NullString
		if e = rows.Scan(&h.LifecycleEventID, &h.MutationID, &op, &h.Transition, &state, &failure, &h.CreatedAt, &h.CreatedBy); e != nil {
			return s, e
		}
		h.Operation = Operation(op)
		h.State = LifecycleState(state)
		if failure.Valid {
			h.FailureCode = failure.String
		}
		s.History = append(s.History, h)
	}
	return s, rows.Err()
}
func mutationPayload(id string, g int64) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"mutation_id": id, "execution_generation": g})
	return b
}
func digestInput(in Input) string {
	b, _ := json.Marshal(struct {
		A, R string
		G    int64
		O    Operation
	}{in.AssetID, in.ExpectedRevisionID, in.ExpectedGeneration, in.Operation})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func validActor(a Actor, write bool) bool {
	if !uuid.MatchString(a.UserID) || !uuid.MatchString(a.SessionID) || strings.TrimSpace(a.CSRFHash) == "" {
		return false
	}
	if write && (strings.TrimSpace(a.RequestID) == "" || len(a.RequestID) > 128) {
		return false
	}
	return true
}
func validInput(i Input) bool {
	return uuid.MatchString(i.AssetID) && uuid.MatchString(i.ExpectedRevisionID) && i.ExpectedGeneration >= 0 && (i.Operation == Trash || i.Operation == Restore) && strings.TrimSpace(i.IdempotencyKey) != "" && len(i.IdempotencyKey) <= 512
}
func boundedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, retryBudget)
}
func waitRetry(ctx context.Context, n int) error {
	d := 5 * time.Millisecond
	for x := 0; x < n && d < 100*time.Millisecond; x++ {
		d *= 2
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func concurrency(e error) bool {
	var p *pgconn.PgError
	return errors.Is(e, ErrGeneration) || database.IsTransactionConflict(e) || (errors.As(e, &p) && p.Code == "23505")
}
func classify(e error) error {
	if e == nil || errors.Is(e, ErrAccessDenied) || errors.Is(e, ErrNotFound) || errors.Is(e, ErrInvalidInput) || errors.Is(e, ErrGeneration) || errors.Is(e, ErrRevision) || errors.Is(e, ErrReplayConflict) || errors.Is(e, ErrUnsupported) {
		return e
	}
	if concurrency(e) {
		return ErrGeneration
	}
	return e
}

var _ = sql.ErrNoRows
