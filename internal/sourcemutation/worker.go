package sourcemutation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// ProcessSourceMutation finishes one claimed source.mutation job. Logical
// managed-original quarantine has no store side effect: the durable lifecycle
// transition is the complete operation. It deliberately rechecks the durable
// actor's *current* user and contributor-or-higher membership, but never asks
// whether the browser session used to submit the intent is still live.
func (r *Repository) ProcessSourceMutation(ctx context.Context, job jobs.Job) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, r.processSourceMutationOnce(ctx, job)
	})
	return err
}

func (r *Repository) processSourceMutationOnce(ctx context.Context, job jobs.Job) error {
	jobMutationID, ok := mutationIDFromJob(job)
	if !ok {
		return ErrInvalidPayload
	}
	payload, err := decodePayload(job.Payload)
	if err != nil {
		return err
	}
	if payload.MutationID != jobMutationID {
		return ErrInvalidPayload
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return fmt.Errorf("begin source mutation execution: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	intent, assetRow, err := lockExecution(ctx, tx, jobMutationID)
	if err != nil {
		return err
	}
	if payload.ExecutionGeneration != intent.generation {
		return ErrInvalidPayload
	}
	if assetRow.generation != intent.generation || assetRow.mutationID != intent.mutationID || !pendingFor(intent.operation, assetRow.state) {
		return ErrGeneration
	}
	authority, err := executionAuthority(ctx, tx, intent, assetRow)
	if err != nil {
		return err
	}
	if !authority {
		if err = r.finishLifecycle(ctx, tx, intent, assetRow, false, "source.authority_lost"); err != nil {
			return err
		}
	} else if err = r.finishLifecycle(ctx, tx, intent, assetRow, true, ""); err != nil {
		return err
	}
	outcome := "completed"
	if !authority {
		outcome = "rolled_back"
	}
	details, _ := json.Marshal(map[string]string{"outcome": outcome})
	if _, err = r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: details}); err != nil {
		return fmt.Errorf("complete source mutation job: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit source mutation execution: %w", err)
	}
	return nil
}

type executionPayload struct {
	MutationID          string `json:"mutation_id"`
	ExecutionGeneration int64  `json:"execution_generation"`
}
type executionIntent struct {
	mutationID, assetID, libraryID, revisionID, userID, sessionID, requestID string
	operation                                                                Operation
	generation                                                               int64
}

func decodePayload(raw json.RawMessage) (executionPayload, error) {
	var p executionPayload
	if err := json.Unmarshal(raw, &p); err != nil || !uuid.MatchString(p.MutationID) || p.ExecutionGeneration < 1 {
		return executionPayload{}, fmt.Errorf("%w", ErrInvalidPayload)
	}
	// A deliberately closed payload prevents an accidental future caller from
	// smuggling paths, object keys, credentials, or source witness metadata.
	var only map[string]json.RawMessage
	if err := json.Unmarshal(raw, &only); err != nil || len(only) != 2 || only["mutation_id"] == nil || only["execution_generation"] == nil {
		return executionPayload{}, fmt.Errorf("%w", ErrInvalidPayload)
	}
	return p, nil
}

func lockExecution(ctx context.Context, tx pgx.Tx, mutationID string) (executionIntent, asset, error) {
	var i executionIntent
	var a asset
	var state string
	err := tx.QueryRow(ctx, `
		SELECT i.mutation_id::text,i.asset_id::text,i.library_id::text,i.observed_revision_id::text,
		       i.created_by_user_id::text,i.created_by_session_id::text,i.request_id,i.operation,i.execution_generation,
		       a.asset_id::text,a.library_id::text,a.current_revision_id::text,a.lifecycle_generation,a.state,COALESCE(a.lifecycle_mutation_id::text,'')
		FROM carlina.source_mutation_intents i
		JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
		WHERE i.mutation_id=$1::uuid
		FOR UPDATE OF i,a
	`, mutationID).Scan(
		&i.mutationID, &i.assetID, &i.libraryID, &i.revisionID, &i.userID, &i.sessionID, &i.requestID, &i.operation, &i.generation,
		&a.assetID, &a.libraryID, &a.revisionID, &a.generation, &state, &a.mutationID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return executionIntent{}, asset{}, ErrNotFound
	}
	if err != nil {
		return executionIntent{}, asset{}, fmt.Errorf("lock source mutation execution: %w", err)
	}
	a.state = LifecycleState(state)
	return i, a, nil
}

func mutationIDFromJob(job jobs.Job) (string, bool) {
	const prefix = "source.mutation."
	if !strings.HasPrefix(job.IdempotencyKey, prefix) {
		return "", false
	}
	id := strings.TrimPrefix(job.IdempotencyKey, prefix)
	return id, uuid.MatchString(id)
}

func executionAuthority(ctx context.Context, tx pgx.Tx, i executionIntent, a asset) (bool, error) {
	var allowed bool
	err := tx.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.assets a
		JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
		JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
		JOIN carlina.users u ON u.user_id=$3::uuid
		JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
		WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid
		  AND a.current_revision_id=$4::uuid AND a.source_attachment_generation=0
		  AND r.state='ready' AND b.state='available' AND b.purpose='original'
		  AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor')
		  AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id)
		FOR SHARE OF r,b,u,m
	`, a.assetID, a.libraryID, i.userID, i.revisionID).Scan(&allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check source mutation durable authority: %w", err)
	}
	return allowed, nil
}

func (r *Repository) finishLifecycle(ctx context.Context, tx pgx.Tx, i executionIntent, a asset, success bool, failure string) error {
	to := Active
	transition := "completed"
	if i.operation == Trash {
		to = Trashed
	}
	if !success {
		transition = "rolled_back"
		if i.operation == Restore {
			to = Trashed
		} else {
			to = Active
		}
	}
	if err := insertEvent(ctx, tx, i.mutationID, a, i.operation, transition, a.state, to, failure); err != nil {
		return err
	}
	actor := Actor{UserID: i.userID, SessionID: i.sessionID, RequestID: i.requestID}
	if err := insertAudit(ctx, tx, actor, a.libraryID, i.mutationID, i.operation, transition, a.generation+1); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `
		UPDATE carlina.assets
		SET state=$4,lifecycle_generation=$3,lifecycle_mutation_id=$5::uuid,
		    trashed_at=CASE WHEN $4='active' THEN NULL ELSE COALESCE(trashed_at,clock_timestamp()) END,
		    updated_at=clock_timestamp()
		WHERE asset_id=$1::uuid AND library_id=$2::uuid AND lifecycle_generation=$6 AND state=$7
	`, a.assetID, a.libraryID, a.generation+1, string(to), i.mutationID, a.generation, string(a.state))
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrGeneration
	}
	if err = advanceTrashProjection(ctx, tx, a.libraryID); err != nil {
		return err
	}
	return nil
}

func pendingFor(operation Operation, state LifecycleState) bool {
	return (operation == Trash && state == TrashPending) || (operation == Restore && state == RestorePending)
}

// ReapSummary is the bounded result of source.mutation's domain-owned lease
// recovery. It contains no asset/source identifiers or error details.
type ReapSummary struct {
	Retried   int
	Dead      int
	Cancelled int
}

// ReapExpiredSourceMutations handles only the registered source.mutation
// durable-job kind. The generic jobs reaper deliberately skips this kind:
// terminal recovery must roll back an exact pending asset in the same
// transaction. Candidates are intentionally read without job locks, then each
// recovery takes canonical intent/asset locks before re-locking and validating
// the exact expired job; concurrent reapers therefore converge harmlessly.
func (r *Repository) ReapExpiredSourceMutations(ctx context.Context, limit int) (ReapSummary, error) {
	candidates, err := r.jobs.ListExpiredDomainRecoveryJobs(ctx, "source", "source.mutation", limit)
	if err != nil {
		return ReapSummary{}, err
	}
	var summary ReapSummary
	for _, candidate := range candidates {
		job, recovered, err := r.reapExpiredSourceMutation(ctx, candidate)
		if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrNotFound) {
			continue
		}
		if err != nil {
			return summary, err
		}
		if !recovered {
			continue
		}
		switch job.State {
		case jobs.StateQueued:
			summary.Retried++
		case jobs.StateDead:
			summary.Dead++
		case jobs.StateCancelled:
			summary.Cancelled++
		}
	}
	return summary, nil
}

func (r *Repository) reapExpiredSourceMutation(ctx context.Context, candidate jobs.Job) (jobs.Job, bool, error) {
	mutationID, keyed := mutationIDFromJob(candidate)
	payload, payloadErr := decodePayload(candidate.Payload)
	if !keyed {
		return r.recoverExpiredUnknownMutationJob(ctx, candidate)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("begin source mutation lease recovery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	i, a, err := lockExecution(ctx, tx, mutationID)
	if errors.Is(err, ErrNotFound) {
		_ = tx.Rollback(ctx)
		return r.recoverExpiredUnknownMutationJob(ctx, candidate)
	}
	if err != nil {
		return jobs.Job{}, false, err
	}
	invalid := payloadErr != nil || payload.MutationID != mutationID || payload.ExecutionGeneration != i.generation
	ownedPending := a.generation == i.generation && a.mutationID == i.mutationID && pendingFor(i.operation, a.state)
	failure := jobs.Failure{Code: "source.mutation_lease_expired", Message: "source mutation worker lease expired", Retryable: true}
	if invalid || !ownedPending {
		// A corrupt or stale job must not consume retries and cannot modify an
		// asset now owned by another lifecycle generation.
		failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation target is stale", Retryable: false}
	}
	recovered, err := r.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "source", "source.mutation", candidate.IdempotencyKey, failure)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if (recovered.State == jobs.StateDead || recovered.State == jobs.StateCancelled) && ownedPending {
		code := "source.execution_failed"
		if recovered.State == jobs.StateCancelled {
			code = "source.cancelled"
		}
		if err = r.finishLifecycle(ctx, tx, i, a, false, code); err != nil {
			return jobs.Job{}, false, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, false, fmt.Errorf("commit source mutation lease recovery: %w", err)
	}
	return recovered, true, nil
}

func (r *Repository) recoverExpiredUnknownMutationJob(ctx context.Context, candidate jobs.Job) (jobs.Job, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("begin unknown source mutation lease recovery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	job, err := r.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "source", "source.mutation", candidate.IdempotencyKey,
		jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation payload is invalid", Retryable: false})
	if err != nil {
		return jobs.Job{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, false, fmt.Errorf("commit unknown source mutation lease recovery: %w", err)
	}
	return job, true, nil
}

// FailSourceMutation keeps transient work pending only while the durable job
// is queued for another attempt. A dead-letter or cancellation atomically
// returns the asset to its prior state, records the closed failure enum, and
// closes the claimed job; a worker failure can therefore never strand a photo
// in a hidden pending state.
func (r *Repository) FailSourceMutation(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	return database.Retry(ctx, func() (jobs.Job, error) {
		return r.failSourceMutationOnce(ctx, job, failure)
	})
}

func (r *Repository) failSourceMutationOnce(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	mutationID, ok := mutationIDFromJob(job)
	if !ok {
		return r.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation payload is invalid", Retryable: false})
	}
	payload, payloadErr := decodePayload(job.Payload)
	if payloadErr != nil || payload.MutationID != mutationID {
		failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation payload is invalid", Retryable: false}
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin source mutation failure: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	i, a, err := lockExecution(ctx, tx, mutationID)
	if errors.Is(err, ErrNotFound) {
		_ = tx.Rollback(ctx)
		return r.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation target is stale", Retryable: false})
	}
	if err != nil {
		return jobs.Job{}, err
	}
	if payloadErr == nil && payload.ExecutionGeneration != i.generation {
		failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation payload is invalid", Retryable: false}
	}
	if a.generation != i.generation || a.mutationID != i.mutationID || !pendingFor(i.operation, a.state) {
		failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation target is stale", Retryable: false}
	}
	failed, err := r.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("fail source mutation job: %w", err)
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		code := "source.execution_failed"
		if failed.State == jobs.StateCancelled {
			code = "source.cancelled"
		}
		if a.generation == i.generation && a.mutationID == i.mutationID && pendingFor(i.operation, a.state) {
			if err = r.finishLifecycle(ctx, tx, i, a, false, code); err != nil {
				return jobs.Job{}, err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit source mutation failure: %w", err)
	}
	return failed, nil
}
