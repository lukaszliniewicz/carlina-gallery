//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestFixedDeferralDelayAndFailureBackoffAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal("open configured disposable PostgreSQL database failed")
	}
	defer pool.Close()

	repository, err := New(pool, Options{
		LeaseDuration: 10 * time.Second,
		RetryBase:     time.Second,
		RetryMax:      8 * time.Second,
		ReapLimit:     100,
	})
	if err != nil {
		t.Fatalf("create jobs repository: %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	queue := func(name string) string { return "itest.fixed-defer." + name + "." + suffix }
	key := func(name string) string { return "itest:fixed-defer:" + suffix + ":" + name }
	reason := Failure{Code: "source.input_capacity", Message: "temporary input capacity is exhausted", Retryable: true}

	t.Run("fixed delay survives repeated claims beyond failure budget", func(t *testing.T) {
		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("repeated"), Kind: "test.fixed_delay", IdempotencyKey: key("repeated"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatalf("enqueue fixed-delay job: %v", err)
		}

		for attempt := int32(1); attempt <= 12; attempt++ {
			claimed, found, err := repository.Claim(ctx, queued.Job.Queue, fmt.Sprintf("fixed-delay-worker-%d", attempt))
			if err != nil || !found || claimed.ID != queued.Job.ID || claimed.AttemptCount != attempt || claimed.FailureCount != 0 {
				t.Fatalf("Claim(%d) = %+v, found=%t, error=%v", attempt, claimed, found, err)
			}

			var deferred Job
			if attempt == 1 {
				deferred, err = repository.DeferFor(ctx, claimed.CurrentLease(), reason, 2*time.Second)
			} else {
				var transaction pgx.Tx
				transaction, err = pool.Begin(ctx)
				if err == nil {
					deferred, err = repository.DeferForTx(ctx, transaction, claimed.CurrentLease(), reason, 2*time.Second)
					if err != nil {
						_ = transaction.Rollback(ctx)
					} else if commitErr := transaction.Commit(ctx); commitErr != nil {
						err = commitErr
					}
				}
			}
			if err != nil || deferred.State != StateQueued || deferred.FailureCount != 0 || deferred.AttemptCount != attempt {
				t.Fatalf("fixed DeferFor attempt %d = %+v, error=%v", attempt, deferred, err)
			}
			assertDeferralDelay(t, deferred, 2*time.Second)
			if attempt == 1 {
				if _, err := repository.Complete(ctx, claimed.CurrentLease(), Completion{}); !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("Complete(stale first lease) error = %v, want ErrLeaseLost", err)
				}
			}
			if attempt < 12 {
				wakeQueuedJob(t, ctx, pool, deferred.ID)
			}
		}

		wakeQueuedJob(t, ctx, pool, queued.Job.ID)
		last, found, err := repository.Claim(ctx, queued.Job.Queue, "fixed-delay-worker-after-twelve")
		if err != nil || !found || last.AttemptCount != 13 || last.FailureCount != 0 || last.MaxAttempts != 1 {
			t.Fatalf("Claim(after twelve fixed deferrals) = %+v, found=%t, error=%v", last, found, err)
		}
		completed, err := repository.Complete(ctx, last.CurrentLease(), Completion{})
		if err != nil || completed.State != StateSucceeded || completed.FailureCount != 0 {
			t.Fatalf("Complete(reclaimed fixed-delay job) = %+v, %v", completed, err)
		}
	})

	t.Run("invalid fixed delays preserve the active queue lease", func(t *testing.T) {
		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("invalid"), Kind: "test.invalid_delay", IdempotencyKey: key("invalid"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, found, err := repository.Claim(ctx, queued.Job.Queue, "fixed-delay-invalid-worker")
		if err != nil || !found {
			t.Fatalf("Claim(invalid-delay job) = %+v, found=%t, error=%v", claimed, found, err)
		}
		for _, delay := range []time.Duration{0, -time.Millisecond, time.Microsecond, 24*time.Hour + time.Nanosecond} {
			if _, err := repository.DeferFor(ctx, claimed.CurrentLease(), reason, delay); err == nil {
				t.Errorf("DeferFor(delay %s) error = nil", delay)
			}
			transaction, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repository.DeferForTx(ctx, transaction, claimed.CurrentLease(), reason, delay); err == nil {
				_ = transaction.Rollback(ctx)
				t.Errorf("DeferForTx(delay %s) error = nil", delay)
				continue
			}
			if err := transaction.Rollback(ctx); err != nil {
				t.Fatalf("rollback invalid-delay transaction: %v", err)
			}
		}
		current, err := repository.Get(ctx, claimed.ID)
		if err != nil || current.State != StateRunning || current.AttemptCount != 1 || current.FailureCount != 0 ||
			current.LeaseToken != claimed.LeaseToken || current.LeaseOwner != claimed.LeaseOwner {
			t.Fatalf("job after invalid fixed delays = %+v, %v", current, err)
		}
		if _, err := repository.Complete(ctx, claimed.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete lease after rejected delays: %v", err)
		}
	})

	t.Run("fixed delays respect cancellation requests", func(t *testing.T) {
		for index, useTransaction := range []bool{false, true} {
			name := fmt.Sprintf("cancel-%d", index)
			queued, err := repository.Enqueue(ctx, EnqueueRequest{
				Queue: queue(name), Kind: "test.cancelled_delay", IdempotencyKey: key(name), MaxAttempts: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			claimed, found, err := repository.Claim(ctx, queued.Job.Queue, "fixed-delay-cancel-worker")
			if err != nil || !found {
				t.Fatalf("Claim(cancel job) = %+v, found=%t, error=%v", claimed, found, err)
			}
			if _, err := repository.RequestCancellation(ctx, claimed.ID); err != nil {
				t.Fatalf("request cancellation: %v", err)
			}
			var deferErr error
			if useTransaction {
				transaction, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				_, deferErr = repository.DeferForTx(ctx, transaction, claimed.CurrentLease(), reason, 2*time.Second)
				if rollbackErr := transaction.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
					t.Fatalf("rollback cancelled fixed-delay transaction: %v", rollbackErr)
				}
			} else {
				_, deferErr = repository.DeferFor(ctx, claimed.CurrentLease(), reason, 2*time.Second)
			}
			if !errors.Is(deferErr, ErrCancellationRequested) {
				t.Fatalf("DeferFor(cancellation requested) error = %v", deferErr)
			}
			current, err := repository.Get(ctx, claimed.ID)
			if err != nil || current.State != StateRunning || current.FailureCount != 0 || current.CancelRequestedAt == nil {
				t.Fatalf("job after rejected cancelled deferral = %+v, %v", current, err)
			}
			cancelled, err := repository.AcknowledgeCancellation(ctx, claimed.CurrentLease())
			if err != nil || cancelled.State != StateCancelled || cancelled.FailureCount != 0 {
				t.Fatalf("AcknowledgeCancellation() = %+v, %v", cancelled, err)
			}
		}
	})

	t.Run("real failures keep exponential retries and terminal budget", func(t *testing.T) {
		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("failure"), Kind: "test.real_failure", IdempotencyKey: key("failure"), MaxAttempts: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure := Failure{Code: "test.work_failed", Message: "fixture work failed", Retryable: true}
		for attempt := int32(1); attempt <= 3; attempt++ {
			claimed, found, err := repository.Claim(ctx, queued.Job.Queue, fmt.Sprintf("failure-worker-%d", attempt))
			if err != nil || !found || claimed.AttemptCount != attempt || claimed.FailureCount != int16(attempt-1) {
				t.Fatalf("Claim(failure attempt %d) = %+v, found=%t, error=%v", attempt, claimed, found, err)
			}
			failed, err := repository.Fail(ctx, claimed.CurrentLease(), failure)
			if err != nil || failed.FailureCount != int16(attempt) {
				t.Fatalf("Fail(attempt %d) = %+v, %v", attempt, failed, err)
			}
			if attempt < 3 {
				if failed.State != StateQueued {
					t.Fatalf("Fail(attempt %d) state = %s, want queued", attempt, failed.State)
				}
				assertDeferralDelay(t, failed, time.Duration(attempt)*time.Second)
				wakeQueuedJob(t, ctx, pool, failed.ID)
			} else if failed.State != StateDead {
				t.Fatalf("Fail(terminal attempt) state = %s, want dead", failed.State)
			}
		}
	})
}

func assertDeferralDelay(t *testing.T, job Job, want time.Duration) {
	t.Helper()
	delay := job.AvailableAt.Sub(job.UpdatedAt)
	if delta := delay - want; delta < -200*time.Millisecond || delta > 200*time.Millisecond {
		t.Fatalf("available_at - updated_at = %s, want %s ±200ms", delay, want)
	}
}

func wakeQueuedJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET available_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'queued'
	`, jobID); err != nil {
		t.Fatalf("make queued integration job immediately available: %v", err)
	}
}
