//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// claimCatalogJobByID is the test-only equivalent of ClaimKind for fixtures
// whose queue contains unrelated work from another integration test. It
// retains the durable claim/attempt/lease shape but selects one already-known
// fixture job by primary key, so a generic queue priority cannot cross wires.
func claimCatalogJobByID(ctx context.Context, pool *pgxpool.Pool, repository *jobs.Repository,
	jobID, queue, kind, workerID string, leaseDuration time.Duration,
) (jobs.Job, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin exact catalog job claim: %w", err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var claimedID, leaseToken string
	var attemptCount int32
	err = transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state='running', attempt_count=attempt_count+1,
			lease_owner=$4, lease_token=gen_random_uuid(),
			lease_expires_at=clock_timestamp()+($5::bigint * interval '1 millisecond'),
			started_at=COALESCE(started_at,clock_timestamp()), updated_at=clock_timestamp()
		WHERE job_id=$1::uuid AND queue=$2 AND kind=$3 AND state='queued'
		  AND available_at<=clock_timestamp() AND failure_count<max_attempts
		RETURNING job_id::text,attempt_count,lease_token::text
	`, jobID, queue, kind, workerID, leaseDuration.Milliseconds()).Scan(&claimedID, &attemptCount, &leaseToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, jobs.ErrNotFound
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("claim exact catalog job: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token)
		VALUES($1::uuid,$2,$3,$4::uuid)`, claimedID, attemptCount, workerID, leaseToken); err != nil {
		return jobs.Job{}, fmt.Errorf("record exact catalog job attempt: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit exact catalog job claim: %w", err)
	}
	return repository.Get(ctx, claimedID)
}

func candidateBackfillCurrentJobID(ctx context.Context, pool *pgxpool.Pool, libraryID string) (string, error) {
	var jobID string
	err := pool.QueryRow(ctx, `
		SELECT run.current_job_id::text
		FROM carlina.capture_date_candidate_backfill_runs AS run
		JOIN carlina.jobs AS job ON job.job_id = run.current_job_id
		WHERE run.library_id=$1::uuid AND run.current_job_id IS NOT NULL
		  AND job.state='queued'
		ORDER BY run.created_at DESC LIMIT 1`, libraryID).Scan(&jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", jobs.ErrNotFound
	}
	return jobID, err
}

func sourceMutationJobID(ctx context.Context, pool *pgxpool.Pool, mutationID string) (string, error) {
	var jobID string
	err := pool.QueryRow(ctx, `
		SELECT job_id::text FROM carlina.jobs
		WHERE idempotency_key='source.mutation.'||$1`, mutationID).Scan(&jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", jobs.ErrNotFound
	}
	return jobID, err
}
