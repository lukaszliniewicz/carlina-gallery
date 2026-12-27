//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestClaimCommitReconciliationAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 16,
		MinConnections: 0,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	defer pool.Close()
	repository, err := New(pool, Options{
		LeaseDuration: 2 * time.Minute,
		RetryBase:     time.Millisecond,
		RetryMax:      5 * time.Millisecond,
		ReapLimit:     100,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	newFixture := func(t *testing.T, name string) Job {
		t.Helper()
		queue := fmt.Sprintf("itest.claim-commit.%s.%s", suffix, name)
		result, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue:          queue,
			Kind:           "test.claim_commit",
			IdempotencyKey: fmt.Sprintf("itest:claim-commit:%s:%s", suffix, name),
		})
		if err != nil {
			t.Fatalf("enqueue claim commit fixture: %v", err)
		}
		t.Cleanup(func() {
			cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.job_attempts WHERE job_id = $1::uuid
			`, result.Job.ID); err != nil {
				t.Errorf("delete claim commit fixture attempts: %v", err)
			}
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.jobs WHERE job_id = $1::uuid
			`, result.Job.ID); err != nil {
				t.Errorf("delete claim commit fixture: %v", err)
			}
		})
		return result.Job
	}

	t.Run("committed claim with lost acknowledgment is handed off", func(t *testing.T) {
		fixture := newFixture(t, "lost-ack")
		claimTransaction, claimed := beginSyntheticClaim(t, ctx, pool, fixture, "worker-lost-ack")
		defer rollback(claimTransaction)

		claimContext, cancelClaim := context.WithCancel(ctx)
		defer cancelClaim()
		wrapped := commitResultTx{
			Tx: claimTransaction,
			commit: func(context.Context) error {
				if err := claimTransaction.Commit(ctx); err != nil {
					return err
				}
				cancelClaim()
				return context.Canceled
			},
		}
		recovered, found, err := repository.commitClaim(claimContext, wrapped, claimed)
		if err != nil || !found || !sameClaimLease(recovered, claimed) || !reflect.DeepEqual(recovered, claimed) {
			t.Fatalf("commitClaim() found=%t, same_job=%t, error=%v", found, reflect.DeepEqual(recovered, claimed), err)
		}

		completed, err := repository.Complete(ctx, recovered.CurrentLease(), Completion{})
		if err != nil || completed.State != StateSucceeded {
			t.Fatalf("Complete() state=%q, error=%v", completed.State, err)
		}
		assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateSucceeded, 1, 1, 0, 1)
	})

	t.Run("rolled back claim returns the original commit error", func(t *testing.T) {
		fixture := newFixture(t, "rollback")
		claimTransaction, claimed := beginSyntheticClaim(t, ctx, pool, fixture, "worker-rollback")
		defer rollback(claimTransaction)

		claimContext, cancelClaim := context.WithCancel(ctx)
		defer cancelClaim()
		wrapped := commitResultTx{
			Tx: claimTransaction,
			commit: func(context.Context) error {
				if err := claimTransaction.Rollback(ctx); err != nil {
					return err
				}
				cancelClaim()
				return context.Canceled
			},
		}
		recovered, found, err := repository.commitClaim(claimContext, wrapped, claimed)
		if found || recovered.ID != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("commitClaim() found=%t, empty=%t, canceled=%t", found, recovered.ID == "", errors.Is(err, context.Canceled))
		}
		assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateQueued, 0, 0, 0, 0)
	})

	t.Run("reconciliation failure is not reported as cancellation", func(t *testing.T) {
		fixture := newFixture(t, "reconcile-error")
		claimTransaction, claimed := beginSyntheticClaim(t, ctx, pool, fixture, "worker-reconcile-error")
		defer rollback(claimTransaction)

		closedPoolConfig, err := pgxpool.ParseConfig(databaseURL)
		if err != nil {
			t.Fatal("parse reconciliation pool configuration")
		}
		closedPoolConfig.MinConns = 0
		closedPool, err := pgxpool.NewWithConfig(ctx, closedPoolConfig)
		if err != nil {
			t.Fatal("create reconciliation pool")
		}
		closedPool.Close()
		closedRepository, err := New(closedPool, repository.options)
		if err != nil {
			t.Fatal("create repository for closed reconciliation pool")
		}

		claimContext, cancelClaim := context.WithCancel(ctx)
		defer cancelClaim()
		wrapped := commitResultTx{
			Tx: claimTransaction,
			commit: func(context.Context) error {
				if err := claimTransaction.Commit(ctx); err != nil {
					return err
				}
				cancelClaim()
				return context.Canceled
			},
		}
		recovered, found, err := closedRepository.commitClaim(claimContext, wrapped, claimed)
		if found || recovered.ID != "" || err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("commitClaim() found=%t empty=%t error_present=%t canceled=%t",
				found, recovered.ID == "", err != nil, errors.Is(err, context.Canceled))
		}

		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || !sameClaimLease(current, claimed) {
			t.Fatalf("live repository found original lease=%t", err == nil && sameClaimLease(current, claimed))
		}
		completed, err := repository.Complete(ctx, current.CurrentLease(), Completion{})
		if err != nil || completed.State != StateSucceeded {
			t.Fatalf("Complete() state=%q, error_present=%t", completed.State, err != nil)
		}
		assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateSucceeded, 1, 1, 0, 1)
	})

	t.Run("replacement lease is preserved after a lost acknowledgment", func(t *testing.T) {
		fixture := newFixture(t, "replacement")
		claimTransaction, claimed := beginSyntheticClaim(t, ctx, pool, fixture, "worker-original")
		defer rollback(claimTransaction)

		claimContext, cancelClaim := context.WithCancel(ctx)
		defer cancelClaim()
		var replacement Job
		wrapped := commitResultTx{
			Tx: claimTransaction,
			commit: func(context.Context) error {
				if err := claimTransaction.Commit(ctx); err != nil {
					return err
				}
				if _, err := repository.Defer(ctx, claimed.CurrentLease(), Failure{
					Code:      "test.claim_replaced",
					Retryable: true,
				}); err != nil {
					return err
				}
				replacement = claimJobEventually(t, ctx, repository, fixture.Queue, "worker-replacement")
				cancelClaim()
				return context.Canceled
			},
		}
		recovered, found, err := repository.commitClaim(claimContext, wrapped, claimed)
		if found || recovered.ID != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("commitClaim() found=%t, empty=%t, canceled=%t", found, recovered.ID == "", errors.Is(err, context.Canceled))
		}
		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || current.State != StateRunning || current.AttemptCount != 2 ||
			current.LeaseOwner != replacement.LeaseOwner || current.LeaseToken != replacement.LeaseToken ||
			current.LeaseToken == claimed.LeaseToken {
			t.Fatalf("replacement lease preserved=%t, state=%q, attempt_count=%d", err == nil && current.State == StateRunning && current.LeaseToken == replacement.LeaseToken, current.State, current.AttemptCount)
		}
		assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateRunning, 2, 2, 1, 1)
		assertClaimAttempt(t, ctx, pool, fixture.ID, 1, "retryable", true)
		assertClaimAttempt(t, ctx, pool, fixture.ID, 2, "running", false)
	})

	t.Run("in-flight claim commit is serialized by stable job ID", func(t *testing.T) {
		t.Run("commit", func(t *testing.T) {
			fixture := newFixture(t, "inflight-commit")
			assertInFlightClaimReconciliation(t, ctx, pool, repository, fixture, true)
		})
		t.Run("rollback", func(t *testing.T) {
			fixture := newFixture(t, "inflight-rollback")
			assertInFlightClaimReconciliation(t, ctx, pool, repository, fixture, false)
		})
	})
}

type commitResultTx struct {
	pgx.Tx
	commit func(context.Context) error
}

func (transaction commitResultTx) Commit(ctx context.Context) error {
	return transaction.commit(ctx)
}

func beginSyntheticClaim(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queued Job, workerID string) (pgx.Tx, Job) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin synthetic claim: %v", err)
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'running', attempt_count = attempt_count + 1,
			lease_owner = $2, lease_token = gen_random_uuid(),
			lease_expires_at = clock_timestamp() + interval '2 minutes',
			started_at = COALESCE(started_at, clock_timestamp()),
			updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'queued'
		RETURNING `+jobColumns,
		queued.ID, workerID,
	))
	if err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatalf("prepare synthetic claim: %v", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.job_attempts (
			job_id, attempt_number, worker_id, lease_token
		)
		VALUES ($1::uuid, $2, $3, $4::uuid)
	`, job.ID, job.AttemptCount, workerID, job.LeaseToken); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatalf("prepare synthetic claim attempt: %v", err)
	}
	return transaction, job
}

func sameClaimLease(current, original Job) bool {
	return current.ID == original.ID && current.State == StateRunning &&
		current.LeaseOwner == original.LeaseOwner && current.LeaseToken == original.LeaseToken &&
		current.AttemptCount == original.AttemptCount && current.LeaseExpiresAt != nil
}

func assertClaimCommitCounts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string,
	state State, attempts int32, rows, running, closed int64,
) {
	t.Helper()
	var currentState string
	var attemptCount int32
	var attemptRows int64
	var runningAttempts int64
	var closedAttempts int64
	if err := pool.QueryRow(ctx, `
		SELECT job.state, job.attempt_count, count(attempt.job_id),
			count(attempt.job_id) FILTER (WHERE attempt.status = 'running'),
			count(attempt.job_id) FILTER (WHERE attempt.finished_at IS NOT NULL)
		FROM carlina.jobs AS job
		LEFT JOIN carlina.job_attempts AS attempt ON attempt.job_id = job.job_id
		WHERE job.job_id = $1::uuid
		GROUP BY job.job_id
	`, jobID).Scan(&currentState, &attemptCount, &attemptRows, &runningAttempts, &closedAttempts); err != nil {
		t.Fatalf("read claim commit fixture summary: %v", err)
	}
	if State(currentState) != state || attemptCount != attempts || attemptRows != rows ||
		runningAttempts != running || closedAttempts != closed {
		t.Fatalf("claim commit summary state=%q attempts=%d rows=%d running=%d closed=%d",
			currentState, attemptCount, attemptRows, runningAttempts, closedAttempts)
	}
}

func assertClaimAttempt(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string,
	attemptNumber int32, expectedStatus string, expectedClosed bool,
) {
	t.Helper()
	var status string
	var closed bool
	err := pool.QueryRow(ctx, `
		SELECT status, finished_at IS NOT NULL
		FROM carlina.job_attempts
		WHERE job_id = $1::uuid AND attempt_number = $2
	`, jobID, attemptNumber).Scan(&status, &closed)
	if err != nil || status != expectedStatus || closed != expectedClosed {
		t.Fatalf("attempt %d status=%q closed=%t error=%v", attemptNumber, status, closed, err)
	}
}

func assertInFlightClaimReconciliation(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	repository *Repository, fixture Job, commit bool,
) {
	t.Helper()
	workerID := "worker-inflight"
	claimTransaction, claimed := beginSyntheticClaim(t, ctx, pool, fixture, workerID)
	defer rollback(claimTransaction)

	claimContext, cancelClaim := context.WithCancel(ctx)
	defer cancelClaim()
	commitCalled := make(chan struct{})
	wrapped := commitResultTx{
		Tx: claimTransaction,
		commit: func(context.Context) error {
			close(commitCalled)
			cancelClaim()
			return context.Canceled
		},
	}
	result := make(chan struct {
		job   Job
		found bool
		err   error
	}, 1)
	go func() {
		job, found, err := repository.commitClaim(claimContext, wrapped, claimed)
		result <- struct {
			job   Job
			found bool
			err   error
		}{job: job, found: found, err: err}
	}()

	select {
	case <-commitCalled:
	case <-time.After(time.Second):
		t.Fatal("claim Commit() was not reached")
	}
	waitForClaimCommitLockWait(t, ctx, pool)
	if commit {
		if err := claimTransaction.Commit(ctx); err != nil {
			t.Fatalf("resolve in-flight claim with commit: %v", err)
		}
	} else if err := claimTransaction.Rollback(ctx); err != nil {
		t.Fatalf("resolve in-flight claim with rollback: %v", err)
	}

	select {
	case outcome := <-result:
		if commit {
			if outcome.err != nil || !outcome.found || !sameClaimLease(outcome.job, claimed) {
				t.Fatalf("commit reconciliation found=%t same_lease=%t error=%v",
					outcome.found, sameClaimLease(outcome.job, claimed), outcome.err)
			}
			if _, err := repository.Complete(ctx, outcome.job.CurrentLease(), Completion{}); err != nil {
				t.Fatalf("complete reconciled in-flight claim: %v", err)
			}
			assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateSucceeded, 1, 1, 0, 1)
		} else {
			if outcome.found || outcome.job.ID != "" || !errors.Is(outcome.err, context.Canceled) {
				t.Fatalf("rollback reconciliation found=%t empty=%t canceled=%t",
					outcome.found, outcome.job.ID == "", errors.Is(outcome.err, context.Canceled))
			}
			assertClaimCommitCounts(t, ctx, pool, fixture.ID, StateQueued, 0, 0, 0, 0)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("claim reconciliation did not finish after resolving the old transaction")
	}
}

func waitForClaimCommitLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE state = 'active'
				  AND wait_event_type = 'Lock'
				  AND query LIKE '%SELECT TRUE%'
				  AND query LIKE '%FROM carlina.jobs%'
				  AND query LIKE '%FOR UPDATE%'
			)
		`).Scan(&waiting); err != nil {
			t.Fatalf("observe claim reconciliation lock wait: %v", err)
		}
		if waiting {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context ended while observing claim reconciliation lock wait: %v", ctx.Err())
		case <-timer.C:
			t.Fatal("claim reconciliation did not wait on the in-flight job row")
		case <-ticker.C:
		}
	}
}
