package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	// Keep one source.prepare transaction comfortably bounded. This controls
	// durable request creation, not remote reading or media work.
	defaultPreparationBatchSize = 250
	maximumPreparationBatchSize = 1000

	// A scalar decision lookup preserves the unique object/policy identity and
	// keeps generic plans from rescanning an entire policy for every object
	// when a freshly reconciled scan is incorrectly estimated at one row.
	preparationFrontierCountSQL = `
		SELECT count(*)
		FROM carlina.source_objects AS object
		WHERE object.source_binding_id = $2::uuid AND object.seen_scan_id = $1::uuid
		  AND object.state = 'active' AND object.mutation_state = 'active' AND object.is_collection = FALSE
		  AND (
			SELECT TRUE FROM carlina.source_selection_decisions AS decision
			WHERE decision.source_object_id = object.source_object_id
			  AND decision.source_binding_id = $2::uuid AND decision.policy_id = $3::uuid
			  AND decision.action = 'include'
		  ) IS TRUE`
)

// errPreparationAuthorityLost is intentionally private: workers translate it
// into a terminal cancellation rather than exposing a source-policy detail.
var errPreparationAuthorityLost = errors.New("source preparation authority is no longer current")

type preparationSnapshot struct {
	BindingID           string
	LibraryID           string
	Kind                string
	PolicyID            string
	SelectionGeneration int64
	SelectionDigest     string
	AuthorityRevision   int64
}

func (repository *Repository) startPreparation(ctx context.Context, session identity.Session, bindingID string,
	input StartPreparationInput, requestID string,
) (PreparationResult, error) {
	bindingID = strings.ToLower(strings.TrimSpace(bindingID))
	input.ScanID = strings.ToLower(strings.TrimSpace(input.ScanID))
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(input.ScanID) {
		return PreparationResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return PreparationResult{}, fmt.Errorf("begin source preparation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return PreparationResult{}, err
	}
	snapshot, err := repository.lockPreparationSnapshot(ctx, transaction, bindingID, session.User.ID)
	if err != nil {
		return PreparationResult{}, err
	}
	result, err := repository.startPreparationTx(ctx, transaction, input.ScanID, snapshot, session, requestID)
	if err != nil {
		return PreparationResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreparationResult{}, fmt.Errorf("commit source preparation: %w", err)
	}
	return result, nil
}

// startPreparationTx validates and creates or replays one preparation inside
// the caller's transaction. The caller must have already authenticated the
// actor and locked the current source binding/policy snapshot when required.
// It deliberately owns no transaction lifetime so scan completion can enqueue
// the preparation before its own commit.
func (repository *Repository) startPreparationTx(ctx context.Context, transaction pgx.Tx, scanID string,
	snapshot preparationSnapshot, session identity.Session, requestID string,
) (PreparationResult, error) {
	if err := repository.requirePreparationScan(ctx, transaction, scanID, snapshot); err != nil {
		return PreparationResult{}, err
	}
	if existing, found, err := queryPreparationBySnapshot(ctx, transaction, scanID, snapshot); err != nil {
		return PreparationResult{}, err
	} else if found {
		return PreparationResult{Preparation: existing}, nil
	}
	if err := repository.requireNoActivePreparation(ctx, transaction, snapshot.BindingID); err != nil {
		return PreparationResult{}, err
	}
	var eligible int64
	if err := transaction.QueryRow(ctx, preparationFrontierCountSQL,
		scanID, snapshot.BindingID, snapshot.PolicyID).Scan(&eligible); err != nil {
		return PreparationResult{}, fmt.Errorf("count source preparation frontier: %w", err)
	}
	var preparationID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&preparationID); err != nil {
		return PreparationResult{}, fmt.Errorf("allocate source preparation identity: %w", err)
	}
	payload, err := json.Marshal(PreparationJob{PreparationID: preparationID, RunRevision: 1, Sequence: 1})
	if err != nil {
		return PreparationResult{}, fmt.Errorf("encode source preparation job: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.prepare", Payload: payload, Priority: 5,
		IdempotencyKey: preparationJobKey(preparationID, 1, 1), MaxAttempts: 5,
	})
	if err != nil {
		return PreparationResult{}, fmt.Errorf("enqueue source preparation: %w", err)
	}
	preparation, err := scanPreparation(transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_preparations (
			preparation_id, source_binding_id, scan_id, selection_policy_id,
			selection_generation, selection_digest, authority_revision, requested_by,
			prepare_job_id, eligible_count
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8::uuid, $9::uuid, $10)
		RETURNING preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code`, preparationID, snapshot.BindingID, scanID,
		snapshot.PolicyID, snapshot.SelectionGeneration, snapshot.SelectionDigest, snapshot.AuthorityRevision,
		session.User.ID, job.Job.ID, eligible))
	if err != nil {
		return PreparationResult{}, fmt.Errorf("record source preparation: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, snapshot.LibraryID, "source.preparation.started",
		"source_preparation", preparation.ID, requestID, map[string]any{"scan_id": scanID, "eligible_count": eligible}); err != nil {
		return PreparationResult{}, err
	}
	return PreparationResult{Preparation: preparation, Created: true}, nil
}

func (repository *Repository) getPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID string,
) (Preparation, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(preparationID) {
		return Preparation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Preparation{}, fmt.Errorf("begin source preparation status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return Preparation{}, err
	}
	if _, err := repository.authorizePreparationAccess(ctx, transaction, bindingID, session.User.ID, false); err != nil {
		// Preparation status is deliberately non-enumerable across source
		// owners. A caller who cannot see the binding must not learn that an
		// otherwise-valid preparation UUID exists.
		if errors.Is(err, ErrForbidden) {
			return Preparation{}, ErrNotFound
		}
		return Preparation{}, err
	}
	preparation, err := scanPreparation(transaction.QueryRow(ctx, `
		SELECT preparation.preparation_id::text, preparation.scan_id::text, preparation.state,
			preparation.eligible_count, preparation.processed_count, preparation.enqueued_count,
			preparation.replayed_count, preparation.skipped_count, preparation.run_revision, preparation.created_at,
			preparation.updated_at, preparation.started_at, preparation.completed_at,
			preparation.failure_code
		FROM carlina.source_preparations AS preparation
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = preparation.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $3::uuid
		JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
		WHERE preparation.preparation_id = $1::uuid AND preparation.source_binding_id = $2::uuid
		  AND membership.state = 'active' AND user_record.state = 'active'`, preparationID, bindingID, session.User.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Preparation{}, ErrNotFound
	}
	if err != nil {
		return Preparation{}, fmt.Errorf("read source preparation status: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preparation{}, fmt.Errorf("commit source preparation status: %w", err)
	}
	return preparation, nil
}

// getLatestPreparation provides a durable browser recovery point without
// exposing a preparation inventory. Authorization is checked before the query,
// and provider-private DAV activity remains non-enumerable to other members.
func (repository *Repository) getLatestPreparation(ctx context.Context, session identity.Session,
	bindingID string,
) (Preparation, error) {
	bindingID = strings.ToLower(strings.TrimSpace(bindingID))
	if !uuidPattern.MatchString(bindingID) {
		return Preparation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Preparation{}, fmt.Errorf("begin latest source preparation status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return Preparation{}, err
	}
	if _, err := repository.authorizePreparationAccess(ctx, transaction, bindingID, session.User.ID, false); err != nil {
		if errors.Is(err, ErrForbidden) {
			return Preparation{}, ErrNotFound
		}
		return Preparation{}, err
	}
	preparation, err := scanPreparation(transaction.QueryRow(ctx, `
		SELECT preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code
		FROM carlina.source_preparations
		WHERE source_binding_id = $1::uuid
		ORDER BY created_at DESC, preparation_id DESC
		LIMIT 1`, bindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Preparation{}, ErrNotFound
	}
	if err != nil {
		return Preparation{}, fmt.Errorf("read latest source preparation status: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preparation{}, fmt.Errorf("commit latest source preparation status: %w", err)
	}
	return preparation, nil
}

func (repository *Repository) cancelPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID, requestID string,
) (Preparation, error) {
	return repository.transitionPreparationCancellation(ctx, session, bindingID, preparationID, requestID)
}

func (repository *Repository) transitionPreparationCancellation(ctx context.Context, session identity.Session, bindingID,
	preparationID, requestID string,
) (Preparation, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(preparationID) {
		return Preparation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Preparation{}, fmt.Errorf("begin source preparation cancellation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return Preparation{}, err
	}
	libraryID, err := repository.lockPreparationActor(ctx, transaction, bindingID, session.User.ID)
	if err != nil {
		return Preparation{}, err
	}
	var jobID string
	preparation, err := scanPreparationWithJob(transaction.QueryRow(ctx, `
		SELECT preparation.preparation_id::text, preparation.scan_id::text, preparation.state,
			preparation.eligible_count, preparation.processed_count, preparation.enqueued_count,
			preparation.replayed_count, preparation.skipped_count, preparation.run_revision, preparation.created_at,
			preparation.updated_at, preparation.started_at, preparation.completed_at,
			preparation.failure_code, preparation.prepare_job_id::text
		FROM carlina.source_preparations AS preparation
		WHERE preparation.preparation_id = $1::uuid AND preparation.source_binding_id = $2::uuid
		FOR UPDATE`, preparationID, bindingID), &jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preparation{}, ErrNotFound
	}
	if err != nil {
		return Preparation{}, fmt.Errorf("lock source preparation cancellation: %w", err)
	}
	if preparation.State == "queued" || preparation.State == "running" {
		now := repository.now().UTC()
		if err := cancelSourceJob(ctx, transaction, jobID, now); err != nil {
			return Preparation{}, fmt.Errorf("cancel source preparation job: %w", err)
		}
		preparation, err = scanPreparation(transaction.QueryRow(ctx, `
			UPDATE carlina.source_preparations
			SET state = 'cancelled', completed_at = $2, updated_at = $2
			WHERE preparation_id = $1::uuid AND state IN ('queued', 'running')
			RETURNING preparation_id::text, scan_id::text, state, eligible_count, processed_count,
				enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
				started_at, completed_at, failure_code`, preparationID, now))
		if err != nil {
			return Preparation{}, fmt.Errorf("cancel source preparation: %w", err)
		}
		if err := insertAudit(ctx, transaction, session, libraryID, "source.preparation.cancelled", "source_preparation",
			preparation.ID, requestID, map[string]any{}); err != nil {
			return Preparation{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preparation{}, fmt.Errorf("commit source preparation cancellation: %w", err)
	}
	return preparation, nil
}

func (repository *Repository) retryPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID, requestID string,
) (Preparation, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(preparationID) {
		return Preparation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Preparation{}, fmt.Errorf("begin source preparation retry: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return Preparation{}, err
	}
	snapshot, err := repository.lockPreparationSnapshot(ctx, transaction, bindingID, session.User.ID)
	if err != nil {
		return Preparation{}, err
	}
	preparation, err := queryPreparationByIDForUpdate(ctx, transaction, preparationID, snapshot.BindingID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preparation{}, ErrNotFound
	}
	if err != nil {
		return Preparation{}, err
	}
	if preparation.State != "cancelled" && preparation.State != "failed" {
		return Preparation{}, ErrConflict
	}
	if err := repository.requirePreparationScan(ctx, transaction, preparation.ScanID, snapshot); err != nil {
		return Preparation{}, err
	}
	var matches bool
	if err := transaction.QueryRow(ctx, `
		SELECT preparation.selection_policy_id = $2::uuid
			AND preparation.selection_generation = $3
			AND preparation.selection_digest = $4
			AND preparation.authority_revision = $5
		FROM carlina.source_preparations AS preparation
		WHERE preparation.preparation_id = $1::uuid`, preparationID, snapshot.PolicyID,
		snapshot.SelectionGeneration, snapshot.SelectionDigest, snapshot.AuthorityRevision).Scan(&matches); err != nil {
		return Preparation{}, fmt.Errorf("validate source preparation retry snapshot: %w", err)
	}
	if !matches {
		return Preparation{}, ErrConflict
	}
	nextRun := preparation.RunRevision + 1
	payload, err := json.Marshal(PreparationJob{PreparationID: preparationID, RunRevision: nextRun, Sequence: 1})
	if err != nil {
		return Preparation{}, fmt.Errorf("encode retried source preparation: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.prepare", Payload: payload, Priority: 5,
		IdempotencyKey: preparationJobKey(preparationID, nextRun, 1), MaxAttempts: 5,
	})
	if err != nil {
		return Preparation{}, fmt.Errorf("enqueue retried source preparation: %w", err)
	}
	preparation, err = scanPreparation(transaction.QueryRow(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'queued', prepare_job_id = $2::uuid, run_revision = $3, sequence = 1,
			cursor_source_object_id = NULL, processed_count = 0, enqueued_count = 0,
			replayed_count = 0, skipped_count = 0, failure_code = NULL, started_at = NULL, completed_at = NULL,
			updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid AND state IN ('cancelled', 'failed')
		RETURNING preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code`, preparationID, job.Job.ID, nextRun))
	if err != nil {
		return Preparation{}, fmt.Errorf("restart source preparation: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, snapshot.LibraryID, "source.preparation.retried", "source_preparation",
		preparation.ID, requestID, map[string]any{"run_revision": nextRun}); err != nil {
		return Preparation{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preparation{}, fmt.Errorf("commit source preparation retry: %w", err)
	}
	return preparation, nil
}

func (repository *Repository) processPreparationBatch(ctx context.Context, lease jobs.Lease, payload PreparationJob,
	batchSize int,
) (PreparationBatch, error) {
	if !validPreparationJob(payload) || batchSize < 1 || batchSize > maximumPreparationBatchSize {
		return PreparationBatch{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("begin source preparation batch: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	locked, err := repository.lockPreparationBatch(ctx, transaction, lease, payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.cancelStalePreparationLease(ctx, transaction, lease)
	}
	if err != nil {
		return PreparationBatch{}, err
	}
	if err := repository.revalidatePreparationAuthority(ctx, transaction, locked); err != nil {
		if errors.Is(err, errPreparationAuthorityLost) {
			return repository.cancelLockedPreparation(ctx, transaction, lease, locked.ID)
		}
		return PreparationBatch{}, err
	}
	if err := repository.revalidatePreparationStore(ctx, transaction, locked); err != nil {
		return PreparationBatch{}, err
	}
	current, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil)
	if err != nil {
		return PreparationBatch{}, err
	}
	if current.CancelRequestedAt != nil || locked.State == "cancelled" {
		return repository.cancelLockedPreparation(ctx, transaction, lease, locked.ID)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'running', started_at = COALESCE(started_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid AND state = 'queued'`, locked.ID)
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("start source preparation batch: %w", err)
	}
	if command.RowsAffected() != 1 {
		return PreparationBatch{}, ErrConflict
	}
	objectIDs, err := repository.loadPreparationObjects(ctx, transaction, locked, batchSize)
	if err != nil {
		return PreparationBatch{}, err
	}
	var enqueued, replayed, skipped int64
	lastObjectID := locked.CursorObjectID
	actor := identity.Session{User: identity.User{ID: locked.RequestedBy}}
	for _, objectID := range objectIDs {
		result, requestErr := repository.requestMaterializationTx(ctx, transaction, actor, locked.BindingID, objectID,
			"source-preparation:"+locked.ID)
		switch {
		case requestErr == nil && (result.Created || result.Requeued):
			enqueued++
		case requestErr == nil:
			replayed++
		case errors.Is(requestErr, errSourceObjectNotMaterializable), errors.Is(requestErr, ErrNotFound):
			skipped++
		default:
			return PreparationBatch{}, fmt.Errorf("prepare source object: %w", requestErr)
		}
		lastObjectID = objectID
	}
	processed := int64(len(objectIDs))
	if processed < int64(batchSize) {
		if err := repository.finishPreparationBatch(ctx, transaction, lease, locked.ID, processed, enqueued, replayed, skipped); err != nil {
			return PreparationBatch{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return PreparationBatch{}, fmt.Errorf("commit completed source preparation: %w", err)
		}
		return PreparationBatch{State: "enqueued"}, nil
	}
	nextSequence := locked.Sequence + 1
	nextPayload, err := json.Marshal(PreparationJob{PreparationID: locked.ID, RunRevision: locked.RunRevision, Sequence: nextSequence})
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("encode source preparation continuation: %w", err)
	}
	nextJob, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.prepare", Payload: nextPayload, Priority: 5,
		IdempotencyKey: preparationJobKey(locked.ID, locked.RunRevision, nextSequence), MaxAttempts: 5,
	})
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("enqueue source preparation continuation: %w", err)
	}
	command, err = transaction.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'queued', prepare_job_id = $2::uuid, sequence = $3,
			cursor_source_object_id = $4::uuid, processed_count = processed_count + $5,
			enqueued_count = enqueued_count + $6, replayed_count = replayed_count + $7,
			skipped_count = skipped_count + $8,
			updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid AND prepare_job_id = $9::uuid AND run_revision = $10 AND sequence = $11
		  AND state = 'running'`, locked.ID, nextJob.Job.ID, nextSequence, lastObjectID, processed, enqueued, replayed, skipped,
		lease.JobID, locked.RunRevision, locked.Sequence)
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("advance source preparation frontier: %w", err)
	}
	if command.RowsAffected() != 1 {
		return PreparationBatch{}, ErrConflict
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: preparationJobResult("queued")}); err != nil {
		if errors.Is(err, jobs.ErrCancellationRequested) {
			return repository.cancelLockedPreparation(ctx, transaction, lease, locked.ID)
		}
		return PreparationBatch{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreparationBatch{}, fmt.Errorf("commit source preparation continuation: %w", err)
	}
	return PreparationBatch{State: "queued"}, nil
}

func (repository *Repository) finishPreparationBatch(ctx context.Context, transaction pgx.Tx, lease jobs.Lease,
	preparationID string, processed, enqueued, replayed, skipped int64,
) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'enqueued', cursor_source_object_id = NULL,
			processed_count = processed_count + $2, enqueued_count = enqueued_count + $3,
			replayed_count = replayed_count + $4, skipped_count = skipped_count + $5,
			completed_at = clock_timestamp(), failure_code = NULL, updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid AND prepare_job_id = $6::uuid AND state = 'running'
		  AND processed_count + $2 = eligible_count`,
		preparationID, processed, enqueued, replayed, skipped, lease.JobID)
	if err != nil {
		return fmt.Errorf("finish source preparation frontier: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: preparationJobResult("enqueued")}); err != nil {
		if errors.Is(err, jobs.ErrCancellationRequested) {
			return ErrConflict
		}
		return err
	}
	return nil
}

func (repository *Repository) failPreparation(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin source preparation failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if failure.Code == "source.cancelled" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.jobs SET cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()), updated_at = clock_timestamp()
			WHERE job_id = $1::uuid AND queue = 'source' AND kind = 'source.prepare'
			  AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid`,
			lease.JobID, lease.WorkerID, lease.Token); err != nil {
			return jobs.Job{}, fmt.Errorf("request source preparation cancellation: %w", err)
		}
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateQueued {
		// FailTx retained this same durable job for a retry. The next claimant
		// must be able to perform the queued->running transition without
		// resetting the durable cursor or aggregate counters from this run.
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_preparations
			SET state = 'queued', updated_at = clock_timestamp()
			WHERE prepare_job_id = $1::uuid AND state = 'running'`, job.ID); err != nil {
			return jobs.Job{}, fmt.Errorf("requeue source preparation frontier: %w", err)
		}
	}
	if job.State == jobs.StateDead || job.State == jobs.StateCancelled {
		state := "failed"
		var code any = failure.Code
		if job.State == jobs.StateCancelled {
			state, code = "cancelled", nil
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_preparations
			SET state = $2, failure_code = $3, completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE prepare_job_id = $1::uuid AND state IN ('queued', 'running')`, job.ID, state, code); err != nil {
			return jobs.Job{}, fmt.Errorf("mark terminal source preparation failure: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit source preparation failure: %w", err)
	}
	return job, nil
}

type lockedPreparation struct {
	Preparation
	BindingID         string
	LibraryID         string
	Kind              string
	PolicyID          string
	RequestedBy       string
	AuthorityRevision int64
	CursorObjectID    string
	Sequence          int64
}

func (repository *Repository) lockPreparationBatch(ctx context.Context, transaction pgx.Tx, lease jobs.Lease,
	payload PreparationJob,
) (lockedPreparation, error) {
	var locked lockedPreparation
	var cursor sql.NullString
	var startedAt, completedAt sql.NullTime
	var failureCode sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT preparation.preparation_id::text, preparation.scan_id::text, preparation.state,
			preparation.eligible_count, preparation.processed_count, preparation.enqueued_count,
			preparation.replayed_count, preparation.skipped_count, preparation.run_revision, preparation.created_at,
			preparation.updated_at, preparation.started_at, preparation.completed_at,
			preparation.failure_code, preparation.source_binding_id::text, binding.library_id::text, binding.kind,
			preparation.selection_policy_id::text, preparation.requested_by::text, preparation.authority_revision,
			preparation.cursor_source_object_id::text, preparation.sequence
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_preparations AS preparation ON preparation.source_binding_id = binding.source_binding_id
		JOIN carlina.source_scans AS scan ON scan.scan_id = preparation.scan_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.jobs AS job ON job.job_id = preparation.prepare_job_id
		WHERE preparation.preparation_id = $1::uuid AND preparation.run_revision = $2 AND preparation.sequence = $3
		  AND preparation.state IN ('queued', 'running') AND binding.state = 'active'
		  AND binding.authority_revision = preparation.authority_revision
		  AND binding.selection_generation = preparation.selection_generation
		  AND policy.policy_id = preparation.selection_policy_id AND policy.definition_digest = preparation.selection_digest
		  AND scan.state = 'completed' AND scan.source_binding_id = binding.source_binding_id
		  AND scan.authority_revision = preparation.authority_revision
		  AND scan.selection_policy_id = preparation.selection_policy_id
		  AND scan.selection_generation = preparation.selection_generation
		  AND scan.selection_digest = preparation.selection_digest
		  AND job.job_id = $4::uuid AND job.queue = 'source' AND job.kind = 'source.prepare'
		  AND job.state = 'running' AND job.lease_owner = $5 AND job.lease_token = $6::uuid
		  AND job.lease_expires_at > clock_timestamp()
		FOR UPDATE OF binding, preparation, job`, payload.PreparationID, payload.RunRevision, payload.Sequence,
		lease.JobID, lease.WorkerID, lease.Token).Scan(
		&locked.ID, &locked.ScanID, &locked.State, &locked.EligibleCount, &locked.ProcessedCount,
		&locked.EnqueuedCount, &locked.ReplayedCount, &locked.SkippedCount, &locked.RunRevision, &locked.CreatedAt, &locked.UpdatedAt,
		&startedAt, &completedAt, &failureCode, &locked.BindingID, &locked.LibraryID, &locked.Kind,
		&locked.PolicyID, &locked.RequestedBy, &locked.AuthorityRevision, &cursor, &locked.Sequence)
	if err != nil {
		return lockedPreparation{}, err
	}
	if startedAt.Valid {
		locked.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		locked.CompletedAt = &completedAt.Time
	}
	if failureCode.Valid {
		locked.FailureCode = failureCode.String
	}
	if cursor.Valid {
		locked.CursorObjectID = cursor.String
	}
	return locked, nil
}

// revalidatePreparationAuthority runs only after lockPreparationBatch has
// locked binding -> preparation -> job. It then locks the original actor's
// membership/user and the provider authority chain before any source-object
// transition. This keeps a lost account, credential, grant, or local runtime
// from being misclassified as a harmless per-object skip.
// These read witnesses use shared locks: revocation updates still wait, while
// publication can hold the same authority snapshot without a lock upgrade.
func (repository *Repository) revalidatePreparationAuthority(ctx context.Context, transaction pgx.Tx,
	locked lockedPreparation,
) error {
	var present bool
	var err error
	switch locked.Kind {
	case "local_readonly":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.source_bindings AS binding
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
			JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
			WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
			  AND binding.kind = 'local_readonly' AND binding.runtime_available
			  AND binding.authority_revision = $3
			  AND membership.state = 'active' AND membership.role IN ('owner', 'manager', 'contributor')
			  AND user_record.state = 'active'
			FOR UPDATE OF binding
			FOR SHARE OF membership, user_record`, locked.BindingID, locked.RequestedBy,
			locked.AuthorityRevision).Scan(&present)
	case "nextcloud_dav":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.source_bindings AS binding
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
			JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
			JOIN carlina.connector_accounts AS connector
			  ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS credential
			  ON credential.credential_id = (
				SELECT active_credential.credential_id
				FROM carlina.connector_credentials AS active_credential
				WHERE active_credential.connector_account_id = connector.connector_account_id
				  AND active_credential.secret_kind = 'app_password' AND active_credential.state = 'active'
				ORDER BY active_credential.credential_id
				LIMIT 1
			  )
			WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
			  AND binding.kind = 'nextcloud_dav' AND binding.authority_revision = $3
			  AND membership.state = 'active' AND membership.role IN ('owner', 'manager', 'contributor')
			  AND user_record.state = 'active'
			  AND source_grant.state = 'active' AND connector.user_id = $2::uuid AND connector.state = 'active'
			FOR UPDATE OF binding
			FOR SHARE OF membership, user_record, source_grant, connector, credential`, locked.BindingID,
			locked.RequestedBy, locked.AuthorityRevision).Scan(&present)
	default:
		return fmt.Errorf("%w: provider kind %q", errPreparationAuthorityLost, locked.Kind)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errPreparationAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("revalidate source preparation authority: %w", err)
	}
	if !present {
		return errPreparationAuthorityLost
	}
	return nil
}

// revalidatePreparationStore fences the library's derivative destination for
// the whole batch. Without this up-front lock an offline or malformed store
// could be observed as an ErrConflict while individual object facts happened
// to be skippable, incorrectly closing the aggregate as enqueued.
func (repository *Repository) revalidatePreparationStore(ctx context.Context, transaction pgx.Tx,
	locked lockedPreparation,
) error {
	return repository.revalidatePreparationStoreForLibrary(ctx, transaction, locked.LibraryID)
}

// revalidatePreparationStoreForLibrary belongs before the per-object advisory
// lock. Both direct and frontier requests take binding, authority, then store
// locks, so neither can hold the advisory lock while waiting for the other's
// derivative destination fence. These are read witnesses: shared locks keep
// destination changes fenced while remaining compatible with publication's
// library/store locks. An exclusive library lock here would invert the
// library-before-connector order of concurrent source-backed publication.
func (repository *Repository) revalidatePreparationStoreForLibrary(ctx context.Context, transaction pgx.Tx,
	libraryID string,
) error {
	var present bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.libraries AS library
		JOIN carlina.stores AS store ON store.store_id = library.derivative_store_id
		WHERE library.library_id = $1::uuid AND store.kind = 'local' AND store.state = 'active'
		FOR SHARE OF library, store`, libraryID).Scan(&present)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("revalidate source preparation derivative store: %w", err)
	}
	if !present {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) loadPreparationObjects(ctx context.Context, transaction pgx.Tx,
	locked lockedPreparation, batchSize int,
) ([]string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT object.source_object_id::text
		FROM carlina.source_objects AS object
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = object.source_object_id
		 AND decision.source_binding_id = object.source_binding_id
		WHERE object.source_binding_id = $1::uuid AND object.seen_scan_id = $2::uuid
		  AND object.state = 'active' AND object.mutation_state = 'active' AND object.is_collection = FALSE
		  AND decision.policy_id = $3::uuid AND decision.action = 'include'
		  AND (NULLIF($4, '')::uuid IS NULL OR object.source_object_id > NULLIF($4, '')::uuid)
		ORDER BY object.source_object_id
		LIMIT $5`, locked.BindingID, locked.ScanID, locked.PolicyID, locked.CursorObjectID, batchSize)
	if err != nil {
		return nil, fmt.Errorf("load source preparation objects: %w", err)
	}
	defer rows.Close()
	objectIDs := make([]string, 0, batchSize)
	for rows.Next() {
		var objectID string
		if err := rows.Scan(&objectID); err != nil {
			return nil, fmt.Errorf("scan source preparation object: %w", err)
		}
		objectIDs = append(objectIDs, objectID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source preparation objects: %w", err)
	}
	return objectIDs, nil
}

func (repository *Repository) cancelLockedPreparation(ctx context.Context, transaction pgx.Tx, lease jobs.Lease,
	preparationID string,
) (PreparationBatch, error) {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs SET cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid`,
		lease.JobID, lease.WorkerID, lease.Token); err != nil {
		return PreparationBatch{}, err
	}
	if _, err := repository.jobs.FailTx(ctx, transaction, lease, jobs.Failure{
		Code: "source.cancelled", Message: "source preparation was cancelled", Retryable: false,
	}); err != nil {
		return PreparationBatch{}, err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparations SET state = 'cancelled', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid AND state IN ('queued', 'running')`, preparationID); err != nil {
		return PreparationBatch{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreparationBatch{}, fmt.Errorf("commit cancelled source preparation: %w", err)
	}
	return PreparationBatch{State: "cancelled"}, nil
}

func (repository *Repository) cancelStalePreparationLease(ctx context.Context, transaction pgx.Tx,
	lease jobs.Lease,
) (PreparationBatch, error) {
	// An old worker can replay a payload after its continuation committed. The
	// predecessor job is already succeeded in that case, so it must be a true
	// no-op rather than trying to fail a non-live lease or cancelling the newer
	// frontier. A live lease that no longer has a current snapshot is different:
	// it is cancelled below.
	var state string
	err := transaction.QueryRow(ctx, `
		SELECT state FROM carlina.jobs
		WHERE job_id = $1::uuid AND queue = 'source' AND kind = 'source.prepare'
		FOR KEY SHARE`, lease.JobID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return PreparationBatch{}, ErrConflict
	}
	if err != nil {
		return PreparationBatch{}, fmt.Errorf("read stale source preparation job: %w", err)
	}
	if state == string(jobs.StateSucceeded) {
		if err := transaction.Commit(ctx); err != nil {
			return PreparationBatch{}, fmt.Errorf("commit replayed source preparation lease: %w", err)
		}
		return PreparationBatch{State: "queued"}, nil
	}
	if state == string(jobs.StateCancelled) || state == string(jobs.StateDead) {
		if err := transaction.Commit(ctx); err != nil {
			return PreparationBatch{}, fmt.Errorf("commit terminal source preparation lease: %w", err)
		}
		return PreparationBatch{State: "cancelled"}, nil
	}
	// Update only the exact current job link, so a stale predecessor cannot
	// affect a successor even when a provider snapshot was invalidated.
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'cancelled', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE prepare_job_id = $1::uuid AND state IN ('queued', 'running')`, lease.JobID); err != nil {
		return PreparationBatch{}, err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs SET cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND queue = 'source' AND kind = 'source.prepare'
		  AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid`,
		lease.JobID, lease.WorkerID, lease.Token); err != nil {
		return PreparationBatch{}, err
	}
	if _, err := repository.jobs.FailTx(ctx, transaction, lease, jobs.Failure{
		Code: "source.cancelled", Message: "source preparation continuation is stale", Retryable: false,
	}); err != nil {
		return PreparationBatch{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreparationBatch{}, fmt.Errorf("commit stale source preparation lease: %w", err)
	}
	return PreparationBatch{State: "cancelled"}, nil
}

func (repository *Repository) lockPreparationSnapshot(ctx context.Context, transaction pgx.Tx, bindingID,
	actorID string,
) (preparationSnapshot, error) {
	var snapshot preparationSnapshot
	// Membership and user rows are read witnesses. Shared locks fence revocation
	// while remaining compatible with publication's authority snapshot.
	err := transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, binding.library_id::text, binding.kind,
			policy.policy_id::text, binding.selection_generation, policy.definition_digest,
			binding.authority_revision
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
		JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
		  AND membership.state = 'active' AND membership.role IN ('owner', 'manager', 'contributor')
		  AND user_record.state = 'active'
		  AND ((binding.kind = 'local_readonly' AND binding.runtime_available)
			OR (binding.kind = 'nextcloud_dav' AND EXISTS (
				SELECT 1 FROM carlina.source_grants AS source_grant
				JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
				WHERE source_grant.source_grant_id = binding.nextcloud_source_grant_id AND source_grant.state = 'active'
				  AND connector.user_id = $2::uuid AND connector.state = 'active'
				  AND EXISTS (SELECT 1 FROM carlina.connector_credentials AS credential
					WHERE credential.connector_account_id = connector.connector_account_id
					  AND credential.secret_kind = 'app_password' AND credential.state = 'active')
			)))
		FOR UPDATE OF binding, policy
		FOR SHARE OF membership, user_record`, bindingID, actorID).Scan(
		&snapshot.BindingID, &snapshot.LibraryID, &snapshot.Kind, &snapshot.PolicyID,
		&snapshot.SelectionGeneration, &snapshot.SelectionDigest, &snapshot.AuthorityRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return preparationSnapshot{}, ErrForbidden
	}
	if err != nil {
		return preparationSnapshot{}, fmt.Errorf("authorize source preparation: %w", err)
	}
	return snapshot, nil
}

func (repository *Repository) lockPreparationActor(ctx context.Context, transaction pgx.Tx, bindingID,
	actorID string,
) (string, error) {
	return repository.authorizePreparationAccess(ctx, transaction, bindingID, actorID, true)
}

// authorizePreparationAccess uses the same provider boundary as source
// binding visibility. A local binding belongs to current contributing library
// members while a DAV binding is private to its connector owner. Keeping this
// check before preparation reads or mutations avoids turning aggregate counts
// into an ownership side channel.
func (repository *Repository) authorizePreparationAccess(ctx context.Context, transaction pgx.Tx, bindingID,
	actorID string, lock bool,
) (string, error) {
	locking := ""
	if lock {
		// Keep read witnesses shared so later preparation work does not upgrade
		// the same authority rows against a publication snapshot.
		locking = " FOR UPDATE OF binding FOR SHARE OF membership, user_record"
	}
	var libraryID string
	var kind string
	err := transaction.QueryRow(ctx, `
		SELECT binding.library_id::text, binding.kind
		FROM carlina.source_bindings AS binding
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
		JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active' AND membership.state = 'active'
		  AND membership.role IN ('owner', 'manager', 'contributor') AND user_record.state = 'active'
	`+locking, bindingID, actorID).Scan(&libraryID, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", fmt.Errorf("authorize source preparation actor: %w", err)
	}
	providerLocking := ""
	if lock {
		providerLocking = " FOR UPDATE OF binding"
	}
	switch kind {
	case "local_readonly":
		var present bool
		err = transaction.QueryRow(ctx, `
			SELECT TRUE FROM carlina.source_bindings AS binding
			WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
			  AND binding.kind = 'local_readonly' AND binding.runtime_available`+providerLocking,
			bindingID).Scan(&present)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrForbidden
		}
		if err != nil {
			return "", fmt.Errorf("authorize local source preparation actor: %w", err)
		}
		if !present {
			return "", ErrForbidden
		}
	case "nextcloud_dav":
		if lock {
			providerLocking = " FOR UPDATE OF binding FOR SHARE OF source_grant, connector, credential"
		}
		var present bool
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
			JOIN carlina.connector_accounts AS connector
			  ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS credential
			  ON credential.credential_id = (
				SELECT active_credential.credential_id
				FROM carlina.connector_credentials AS active_credential
				WHERE active_credential.connector_account_id = connector.connector_account_id
				  AND active_credential.secret_kind = 'app_password' AND active_credential.state = 'active'
				ORDER BY active_credential.credential_id
				LIMIT 1
			  )
			WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
			  AND binding.kind = 'nextcloud_dav'
			  AND source_grant.state = 'active' AND source_grant.grant_revision = binding.authority_revision
			  AND connector.provider = 'nextcloud' AND connector.user_id = $2::uuid AND connector.state = 'active'`+
			providerLocking, bindingID, actorID).Scan(&present)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrForbidden
		}
		if err != nil {
			return "", fmt.Errorf("authorize Nextcloud source preparation actor: %w", err)
		}
		if !present {
			return "", ErrForbidden
		}
	default:
		return "", ErrForbidden
	}
	return libraryID, nil
}

// requireNoActivePreparation is called only after the caller has locked the
// source binding. Every preparation transition locks that binding too, making
// this a binding-serialized exclusion fence rather than an advisory snapshot.
// Scans must not advance source_objects.seen_scan_id while a preparation is
// walking its pinned scan frontier.
func (repository *Repository) requireNoActivePreparation(ctx context.Context, transaction pgx.Tx,
	bindingID string,
) error {
	var active bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.source_preparations
			WHERE source_binding_id = $1::uuid AND state IN ('queued', 'running')
		)`, bindingID).Scan(&active)
	if err != nil {
		return fmt.Errorf("check active source preparation: %w", err)
	}
	if active {
		return ErrBusy
	}
	return nil
}

func (repository *Repository) requirePreparationScan(ctx context.Context, transaction pgx.Tx, scanID string,
	snapshot preparationSnapshot,
) error {
	var newestScanID, newestState string
	err := transaction.QueryRow(ctx, `
		SELECT scan_id::text, state
		FROM carlina.source_scans
		WHERE source_binding_id = $1::uuid
		ORDER BY created_at DESC, scan_id DESC
		LIMIT 1
		FOR KEY SHARE`, snapshot.BindingID).Scan(&newestScanID, &newestState)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("lock source preparation scan frontier: %w", err)
	}
	if newestState == "running" {
		return ErrBusy
	}
	// A later failed or cancelled scan can still have updated a subset of
	// source_objects.seen_scan_id. Only the newest completed scan is therefore
	// safe to freeze as a preparation frontier.
	if newestScanID != scanID || newestState != "completed" {
		return ErrConflict
	}
	var present bool
	err = transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.source_scans
		WHERE scan_id = $1::uuid AND source_binding_id = $2::uuid AND state = 'completed'
		  AND authority_revision = $3 AND selection_policy_id = $4::uuid
		  AND selection_generation = $5 AND selection_digest = $6
		FOR KEY SHARE`, scanID, snapshot.BindingID, snapshot.AuthorityRevision, snapshot.PolicyID,
		snapshot.SelectionGeneration, snapshot.SelectionDigest).Scan(&present)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("validate source preparation scan snapshot: %w", err)
	}
	if !present {
		return ErrConflict
	}
	return nil
}

func queryPreparationBySnapshot(ctx context.Context, transaction pgx.Tx, scanID string,
	snapshot preparationSnapshot,
) (Preparation, bool, error) {
	preparation, err := scanPreparation(transaction.QueryRow(ctx, `
		SELECT preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code
		FROM carlina.source_preparations
		WHERE source_binding_id = $1::uuid AND scan_id = $2::uuid AND selection_policy_id = $3::uuid
		  AND selection_generation = $4 AND selection_digest = $5
		FOR UPDATE`, snapshot.BindingID, scanID, snapshot.PolicyID, snapshot.SelectionGeneration, snapshot.SelectionDigest))
	if errors.Is(err, pgx.ErrNoRows) {
		return Preparation{}, false, nil
	}
	if err != nil {
		return Preparation{}, false, fmt.Errorf("read source preparation replay: %w", err)
	}
	return preparation, true, nil
}

func queryPreparationByIDForUpdate(ctx context.Context, transaction pgx.Tx, preparationID,
	bindingID string,
) (Preparation, error) {
	return scanPreparation(transaction.QueryRow(ctx, `
		SELECT preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code
		FROM carlina.source_preparations
		WHERE preparation_id = $1::uuid AND source_binding_id = $2::uuid FOR UPDATE`, preparationID, bindingID))
}

func scanPreparationWithJob(row interface{ Scan(...any) error }, jobID *string) (Preparation, error) {
	var preparation Preparation
	var startedAt, completedAt sql.NullTime
	var failureCode sql.NullString
	if err := row.Scan(&preparation.ID, &preparation.ScanID, &preparation.State, &preparation.EligibleCount,
		&preparation.ProcessedCount, &preparation.EnqueuedCount, &preparation.ReplayedCount, &preparation.SkippedCount,
		&preparation.RunRevision, &preparation.CreatedAt, &preparation.UpdatedAt, &startedAt, &completedAt,
		&failureCode, jobID); err != nil {
		return Preparation{}, err
	}
	if startedAt.Valid {
		preparation.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		preparation.CompletedAt = &completedAt.Time
	}
	if failureCode.Valid {
		preparation.FailureCode = failureCode.String
	}
	return preparation, nil
}

func scanPreparation(row interface{ Scan(...any) error }) (Preparation, error) {
	var preparation Preparation
	var startedAt, completedAt sql.NullTime
	var failureCode sql.NullString
	if err := row.Scan(&preparation.ID, &preparation.ScanID, &preparation.State, &preparation.EligibleCount,
		&preparation.ProcessedCount, &preparation.EnqueuedCount, &preparation.ReplayedCount, &preparation.SkippedCount,
		&preparation.RunRevision, &preparation.CreatedAt, &preparation.UpdatedAt, &startedAt, &completedAt,
		&failureCode); err != nil {
		return Preparation{}, err
	}
	if startedAt.Valid {
		preparation.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		preparation.CompletedAt = &completedAt.Time
	}
	if failureCode.Valid {
		preparation.FailureCode = failureCode.String
	}
	return preparation, nil
}

func validPreparationJob(payload PreparationJob) bool {
	return uuidPattern.MatchString(payload.PreparationID) && payload.RunRevision > 0 && payload.Sequence > 0
}

func preparationJobKey(preparationID string, runRevision, sequence int64) string {
	return fmt.Sprintf("source.prepare:%s:%d:%d", preparationID, runRevision, sequence)
}

func preparationJobResult(state string) json.RawMessage {
	result, _ := json.Marshal(map[string]string{"state": state})
	return result
}
