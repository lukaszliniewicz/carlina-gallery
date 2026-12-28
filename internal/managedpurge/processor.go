package managedpurge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const JobKind = "source.purge"

// Processor is worker-only. The object plan is read exclusively from the
// database; neither its store key nor object key can enter a job payload.
type Processor struct {
	pool   *pgxpool.Pool
	jobs   *jobs.Repository
	stores map[string]storage.ObjectStore
	// Folders is nil if the gallery changes no folders on this server.
	Folders Folders
}

func NewProcessor(pool *pgxpool.Pool, jobRepository *jobs.Repository, stores []storage.ObjectStore) (*Processor, error) {
	if pool == nil || jobRepository == nil {
		return nil, fmt.Errorf("managed purge processor requires database and jobs")
	}
	m := make(map[string]storage.ObjectStore, len(stores))
	for _, s := range stores {
		if s != nil {
			m[s.BackendKey()] = s
		}
	}
	return &Processor{pool: pool, jobs: jobRepository, stores: m}, nil
}
func (p *Processor) ProcessManagedPurge(ctx context.Context, job jobs.Job) error {
	id, err := purgeIDFromJob(job)
	if err != nil {
		return ErrInvalidInput
	}
	if file, err := p.isOfFile(ctx, id); err != nil {
		return err
	} else if file {
		return p.purgeFile(ctx, job, id)
	}
	marked, err := database.Retry(ctx, func() (*purgeItem, error) {
		return p.processManagedPurgeOnce(ctx, job, id)
	})
	if err != nil || marked == nil {
		return err
	}
	// The delete follows its committed marker and is never repeated here.
	if err = p.deleteOne(ctx, job, *marked); err != nil {
		// The marker remains durable; the next lease always resolves it by
		// an exact Stat before any further effect.  In particular a present
		// object converges to reconcile_required rather than another Delete.
		return err
	}
	return p.deferOrComplete(ctx, job, id)
}

// processManagedPurgeOnce runs one serializable pass. It returns an item only
// after committing its delete marker.
func (p *Processor) processManagedPurgeOnce(ctx context.Context, job jobs.Job, id string) (*purgeItem, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Re-fence immediately on every bounded worker pass.  The subsequent marker
	// heartbeat remains in the marker transaction, while this prevents a large
	// immutable plan from spending most of a short lease merely revalidating it.
	if _, err = p.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
		return nil, err
	}
	intent, err := lockPurge(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if intent.state == StateCompleted {
		_, err = p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit(ctx)
	}
	if intent.state == StateRolledBack {
		return nil, ErrUnavailable
	}
	if !intent.authorized {
		started, _, err := purgePlanFlags(ctx, tx, intent.id)
		if err != nil {
			return nil, err
		}
		// Once a durable delete marker exists, the object may already be gone.
		// Never return the logical asset to Trash with a partial physical plan;
		// preserve the tombstones and require reconciliation instead.
		if started {
			return nil, p.reconcileAndCommit(ctx, tx, intent, job, FailureAuthorityLost)
		}
		if err = p.rollback(ctx, tx, intent, FailureAuthorityLost); err != nil {
			return nil, err
		}
		_, err = p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit(ctx)
	}
	item, found, err := lockNextUnverifiedPurgeItem(ctx, tx, intent.id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, p.deferOrCompleteTx(ctx, tx, job, intent)
	}
	store := p.stores[item.backend]
	if store == nil {
		// No delete marker has been published and therefore no external effect
		// is possible. A missing configured store is a pre-effect failure: roll
		// the entire fenced plan back instead of leaving an un-actionable
		// reconcile_required parent.
		if err = p.rollback(ctx, tx, intent, FailureStoreUnavailable); err != nil {
			return nil, err
		}
		if _, err = p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{}); err != nil {
			return nil, err
		}
		return nil, tx.Commit(ctx)
	}
	if !item.started {
		// Fence the exact live lease in the same transaction as the durable
		// delete marker.  A reclaimed, expired or cancelled job cannot publish
		// a marker and therefore cannot reach the external store call.
		if _, err = p.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.managed_purge_plan_items SET delete_started_at=clock_timestamp(),delete_started_job_id=$3::uuid,delete_started_attempt=$4,delete_started_lease_token=$5::uuid WHERE purge_id=$1::uuid AND ordinal=$2 AND delete_started_at IS NULL`, intent.id, item.ordinal, job.ID, job.AttemptCount, job.LeaseToken); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation) VALUES($1::uuid,$2::uuid,$3::uuid,'delete_started',$4) ON CONFLICT DO NOTHING`, intent.id, intent.asset, intent.library, intent.generation); err != nil {
			return nil, err
		}
		if err = tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &item, nil
	}
	// A durable marker was committed before this attempt. Reconcile by exact
	// immutable snapshot: absence is success; anything else is never guessed.
	info, e := store.Stat(ctx, item.key)
	if errors.Is(e, storage.ErrObjectNotFound) {
		if err = markVerified(ctx, tx, intent, item); err != nil {
			return nil, err
		}
		return nil, p.deferOrCompleteTx(ctx, tx, job, intent)
	}
	if e != nil {
		return nil, p.reconcileAndCommit(ctx, tx, intent, job, FailureStoreUnavailable)
	}
	if info.Bytes != item.bytes || info.SHA256 != "" && info.SHA256 != item.sha {
		return nil, p.reconcileAndCommit(ctx, tx, intent, job, FailureStoreAmbiguous)
	}
	return nil, p.reconcileAndCommit(ctx, tx, intent, job, FailureStoreAmbiguous)
}

func (p *Processor) deferOrComplete(ctx context.Context, job jobs.Job, purgeID string) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.deferOrCompleteOnce(ctx, job, purgeID)
	})
	return err
}

func (p *Processor) deferOrCompleteOnce(ctx context.Context, job jobs.Job, purgeID string) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = p.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
		return err
	}
	intent, err := lockPurge(ctx, tx, purgeID)
	if err != nil {
		return err
	}
	return p.deferOrCompleteTx(ctx, tx, job, intent)
}

func (p *Processor) deferOrCompleteTx(ctx context.Context, tx pgx.Tx, job jobs.Job, intent purgeIntent) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items WHERE purge_id=$1::uuid AND verified_at IS NULL)`, intent.id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		if _, err := p.jobs.ContinueTx(ctx, tx, job.CurrentLease(), jobs.Failure{Code: "source.purge_continuation", Message: "managed purge continuation queued", Retryable: true}); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return ErrContinuation
	}
	if err := p.complete(ctx, tx, intent); err != nil {
		return err
	}
	if _, err := p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Processor) deleteOne(ctx context.Context, job jobs.Job, item purgeItem) error {
	store := p.stores[item.backend]
	if store == nil {
		return ErrUnavailable
	}
	if err := store.Delete(ctx, item.key); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
		return err
	}
	// Only the record of the delete is repeated, not the delete.
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.verifyDeletedOnce(ctx, job, item)
	})
	return err
}

func (p *Processor) verifyDeletedOnce(ctx context.Context, job jobs.Job, item purgeItem) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Preserve the worker→intent canonical order on post-delete verification;
	// the heartbeat locks and revalidates the exact live job before we touch
	// the parent/authority witnesses.
	if _, err = p.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
		return err
	}
	intent, err := lockPurge(ctx, tx, item.purge)
	if err != nil {
		return err
	}
	if err = markVerified(ctx, tx, intent, item); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Processor) FailManagedPurge(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	if id, err := purgeIDFromJob(job); err == nil {
		if file, err := p.isOfFile(ctx, id); err == nil && file {
			return p.failPurgeOfFile(ctx, job, id, failure)
		}
	}
	return p.jobs.Fail(ctx, job.CurrentLease(), failure)
}

// ReapExpiredManagedPurges is deliberately domain-owned. A generic durable-job
// reaper cannot know whether a process crashed before the delete marker (safe
// rollback) or after it (reconciliation only).
func (p *Processor) ReapExpiredManagedPurges(ctx context.Context, limit int) (int, error) {
	expired, err := p.jobs.ListExpiredDomainRecoveryJobs(ctx, "source", JobKind, limit)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, job := range expired {
		id, parseErr := purgeIDFromJob(job)
		if parseErr != nil {
			continue
		}
		recovered, reapErr := database.Retry(ctx, func() (bool, error) {
			if file, err := p.isOfFile(ctx, id); err == nil && file {
				return p.reapPurgeOfFile(ctx, job, id)
			}
			return p.reapExpiredPurgeOnce(ctx, job, id)
		})
		if reapErr != nil {
			return count, reapErr
		}
		if recovered {
			count++
		}
	}
	return count, nil
}

// reapExpiredPurgeOnce recovers one expired job and reports whether it did.
func (p *Processor) reapExpiredPurgeOnce(ctx context.Context, job jobs.Job, id string) (bool, error) {
	tx, beginErr := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if beginErr != nil {
		return false, beginErr
	}
	// Domain expiry recovery follows the same worker→intent canonical order
	// as ordinary processing. The helper locks the exact expired lease now;
	// RecoverExpiredDomainJobTx revalidates it before terminal publication.
	if _, lockErr := p.jobs.LockExpiredDomainJobTx(ctx, tx, job.ID, "source", JobKind, job.IdempotencyKey); lockErr != nil {
		_ = tx.Rollback(ctx)
		return false, skippedUnlessConflict(lockErr)
	}
	intent, lockErr := lockPurge(ctx, tx, id)
	if lockErr != nil {
		_ = tx.Rollback(ctx)
		return false, skippedUnlessConflict(lockErr)
	}
	started, _, lockErr := purgePlanFlags(ctx, tx, intent.id)
	if lockErr != nil {
		_ = tx.Rollback(ctx)
		return false, lockErr
	}
	if !started && intent.state == StatePending {
		if lockErr = p.rollback(ctx, tx, intent, FailureLeaseRecovered); lockErr != nil {
			_ = tx.Rollback(ctx)
			return false, lockErr
		}
	}
	if started && intent.state == StatePending {
		if _, lockErr = tx.Exec(ctx, `UPDATE carlina.managed_purge_intents SET state='reconcile_required',failure_code='lease_recovered',completed_at=clock_timestamp() WHERE purge_id=$1::uuid`, intent.id); lockErr != nil {
			_ = tx.Rollback(ctx)
			return false, lockErr
		}
		if _, lockErr = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation,failure_code) VALUES($1::uuid,$2::uuid,$3::uuid,'reconcile_required',$4,'lease_recovered')`, intent.id, intent.asset, intent.library, intent.generation); lockErr != nil {
			_ = tx.Rollback(ctx)
			return false, lockErr
		}
		if _, lockErr = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'managed_purge.reconcile_required','managed_purge',$4,'failure',$5,jsonb_build_object('failure_code','lease_recovered'))`, intent.user, intent.session, intent.library, intent.id, intent.request); lockErr != nil {
			_ = tx.Rollback(ctx)
			return false, lockErr
		}
	}
	// Recovery always terminally closes this exact lease. Before a marker the
	// parent was rolled back, and after one it was made reconcile_required;
	// either way requeueing would strand a worker against a terminal intent.
	failure := jobs.Failure{Code: "source.purge_lease_expired", Message: "managed purge lease expired", Retryable: false}
	if _, lockErr = p.jobs.RecoverExpiredDomainJobTx(ctx, tx, job.ID, "source", JobKind, job.IdempotencyKey, failure); lockErr != nil {
		_ = tx.Rollback(ctx)
		return false, skippedUnlessConflict(lockErr)
	}
	if lockErr = tx.Commit(ctx); lockErr != nil {
		return false, lockErr
	}
	return true, nil
}

// skippedUnlessConflict passes over a job that cannot be locked, but keeps a
// cancelled transaction so that it runs again.
func skippedUnlessConflict(err error) error {
	if database.IsTransactionConflict(err) {
		return err
	}
	return nil
}

type purgeIntent struct {
	id, asset, library, revision, user, session, request string
	generation, policy, hold                             int64
	state                                                State
	authorized                                           bool
}
type purgeItem struct {
	purge                   string
	ordinal                 int
	blob, backend, key, sha string
	bytes                   int64
	started, verified       bool
}

// lockIntent locks the one mutable intent row.
func lockIntent(ctx context.Context, tx pgx.Tx, id string) (purgeIntent, error) {
	var in purgeIntent
	err := tx.QueryRow(ctx, `SELECT purge_id::text,asset_id::text,library_id::text,observed_revision_id::text,created_by_user_id::text,created_by_session_id::text,request_id,execution_generation,policy_generation,hold_generation,state FROM carlina.managed_purge_intents WHERE purge_id=$1::uuid FOR UPDATE`, id).Scan(&in.id, &in.asset, &in.library, &in.revision, &in.user, &in.session, &in.request, &in.generation, &in.policy, &in.hold, &in.state)
	if errors.Is(err, pgx.ErrNoRows) {
		return in, ErrNotFound
	}
	return in, err
}

// lockPurge locks the intent and then the canonical live authority witnesses. It
// intentionally does not load the immutable plan: historical plans are unbounded,
// while a lease handles just one next item.
func lockPurge(ctx context.Context, tx pgx.Tx, id string) (purgeIntent, error) {
	in, err := lockIntent(ctx, tx, id)
	if err != nil {
		return in, err
	}
	var ok bool
	err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id JOIN carlina.users u ON u.user_id=$2::uuid JOIN carlina.sessions s ON s.session_id=$3::uuid AND s.user_id=u.user_id JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id JOIN carlina.managed_purge_intents i ON i.purge_id=$7::uuid WHERE a.asset_id=$1::uuid AND a.library_id=$4::uuid AND a.current_revision_id=$5::uuid AND a.lifecycle_generation=$6 AND a.lifecycle_purge_id=i.purge_id AND a.state='purge_pending' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state IN ('purge_pending','purged') AND b.purpose='original' AND u.state='active' AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND m.state='active' AND m.role='owner' AND p.generation=i.policy_generation AND p.eligibility_enabled AND h.generation=i.hold_generation AND NOT h.held AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id) FOR UPDATE OF a FOR SHARE OF r,b,u,s,m,p,h,i`, in.asset, in.user, in.session, in.library, in.revision, in.generation, in.id).Scan(&ok)
	in.authorized = err == nil && ok
	if errors.Is(err, pgx.ErrNoRows) {
		return in, nil
	}
	return in, err
}

func purgePlanFlags(ctx context.Context, tx pgx.Tx, purgeID string) (started, pending bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items WHERE purge_id=$1::uuid AND delete_started_at IS NOT NULL), EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items WHERE purge_id=$1::uuid AND verified_at IS NULL)`, purgeID).Scan(&started, &pending)
	return started, pending, err
}

func lockNextUnverifiedPurgeItem(ctx context.Context, tx pgx.Tx, purgeID string) (purgeItem, bool, error) {
	var item purgeItem
	err := tx.QueryRow(ctx, `SELECT purge_id::text,ordinal,blob_id::text,backend_key,object_key,sha256,byte_length,delete_started_at IS NOT NULL,verified_at IS NOT NULL FROM carlina.managed_purge_plan_items WHERE purge_id=$1::uuid AND verified_at IS NULL ORDER BY ordinal LIMIT 1 FOR UPDATE`, purgeID).Scan(&item.purge, &item.ordinal, &item.blob, &item.backend, &item.key, &item.sha, &item.bytes, &item.started, &item.verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return item, false, nil
	}
	return item, err == nil, err
}
func markVerified(ctx context.Context, tx pgx.Tx, in purgeIntent, item purgeItem) error {
	if _, err := tx.Exec(ctx, `UPDATE carlina.managed_purge_plan_items SET verified_at=clock_timestamp() WHERE purge_id=$1::uuid AND ordinal=$2 AND verified_at IS NULL`, in.id, item.ordinal); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.blobs SET state='purged' WHERE blob_id=$1::uuid AND state='purge_pending'`, item.blob); err != nil {
		return err
	}
	return nil
}
func (p *Processor) complete(ctx context.Context, tx pgx.Tx, in purgeIntent) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items WHERE purge_id=$1::uuid AND verified_at IS NULL)`, in.id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return ErrUnavailable
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.managed_purge_intents SET state='completed',completed_at=clock_timestamp(),failure_code=NULL WHERE purge_id=$1::uuid AND state IN ('pending','reconcile_required')`, in.id); err != nil {
		return err
	}
	// Advance the cursor authority before changing the lifecycle head.  The
	// deferred lifecycle fence then observes the epoch in this same transaction.
	if _, err := tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1,last_projection_xid=pg_current_xact_id() WHERE library_id=$1::uuid`, in.library); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET state='purged',purged_at=clock_timestamp(),lifecycle_generation=lifecycle_generation+1,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND lifecycle_purge_id=$2::uuid AND state='purge_pending'`, in.asset, in.id); err != nil {
		return err
	}
	if err := previews.Forget(ctx, tx, []string{in.asset}); err != nil {
		return err
	}
	if err := faces.Forget(ctx, tx, []string{in.asset}); err != nil {
		return err
	}
	if err := photos.Refresh(ctx, tx, []string{in.asset}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation) VALUES($1::uuid,$2::uuid,$3::uuid,'completed',$4)`, in.id, in.asset, in.library, in.generation+1); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'managed_purge.completed','managed_purge',$4,'success',$5,jsonb_build_object('generation',to_jsonb($6::bigint)))`, in.user, in.session, in.library, in.id, in.request, in.generation+1); err != nil {
		return err
	}
	return nil
}
func (p *Processor) rollback(ctx context.Context, tx pgx.Tx, in purgeIntent, code FailureCode) error {
	if _, err := tx.Exec(ctx, `UPDATE carlina.managed_purge_intents SET state='rolled_back',failure_code=$2,completed_at=clock_timestamp() WHERE purge_id=$1::uuid AND state='pending'`, in.id, string(code)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.blobs b SET state='available' FROM carlina.managed_purge_plan_items p WHERE p.purge_id=$1::uuid AND p.blob_id=b.blob_id AND b.state='purge_pending' AND p.delete_started_at IS NULL`, in.id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1,last_projection_xid=pg_current_xact_id() WHERE library_id=$1::uuid`, in.library); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET state='trashed',lifecycle_generation=lifecycle_generation+1,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND lifecycle_purge_id=$2::uuid AND state='purge_pending'`, in.asset, in.id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation,failure_code) VALUES($1::uuid,$2::uuid,$3::uuid,'rolled_back',$4,$5)`, in.id, in.asset, in.library, in.generation+1, string(code))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'managed_purge.rolled_back','managed_purge',$4,'success',$5,jsonb_build_object('generation',to_jsonb($6::bigint),'failure_code',$7::text))`, in.user, in.session, in.library, in.id, in.request, in.generation+1, string(code))
	return err
}
func (p *Processor) reconcile(ctx context.Context, tx pgx.Tx, in purgeIntent, job jobs.Job, code FailureCode) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.managed_purge_intents SET state='reconcile_required',failure_code=$2,completed_at=clock_timestamp() WHERE purge_id=$1::uuid AND state='pending'`, in.id, string(code))
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_events(purge_id,asset_id,library_id,transition,generation,failure_code) VALUES($1::uuid,$2::uuid,$3::uuid,'reconcile_required',$4,$5)`, in.id, in.asset, in.library, in.generation, string(code)); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'managed_purge.reconcile_required','managed_purge',$4,'failure',$5,jsonb_build_object('failure_code',$6::text))`, in.user, in.session, in.library, in.id, in.request, string(code)); err != nil {
			return err
		}
	}
	_, err = p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
	return err
}

func (p *Processor) reconcileAndCommit(ctx context.Context, tx pgx.Tx, in purgeIntent, job jobs.Job, code FailureCode) error {
	if err := p.reconcile(ctx, tx, in, job, code); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func purgeIDFromJob(job jobs.Job) (string, error) {
	if !strings.HasPrefix(job.IdempotencyKey, "source.purge.") {
		return "", ErrInvalidInput
	}
	var raw map[string]string
	if json.Unmarshal(job.Payload, &raw) != nil || raw["purge_id"] == "" || len(raw) != 1 || raw["purge_id"] != strings.TrimPrefix(job.IdempotencyKey, "source.purge.") || !uuid.MatchString(raw["purge_id"]) {
		return "", ErrInvalidInput
	}
	return raw["purge_id"], nil
}
