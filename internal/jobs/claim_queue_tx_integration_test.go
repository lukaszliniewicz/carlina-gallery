//go:build integration

package jobs

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestClaimQueueTxAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8,
		MinConnections: 0,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	repository, err := New(pool, Options{
		LeaseDuration: time.Minute,
		RetryBase:     time.Millisecond,
		RetryMax:      5 * time.Millisecond,
		ReapLimit:     100,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS carlina.integration_job_effects (
			job_id uuid PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
		)
	`); err != nil {
		t.Fatalf("create claim transaction domain-effect fixture: %v", err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var fixtureIDs []string
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		for _, jobID := range fixtureIDs {
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.integration_job_effects WHERE job_id = $1::uuid
			`, jobID); err != nil {
				t.Errorf("delete claim transaction effect fixture %s: %v", jobID, err)
			}
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.job_attempts WHERE job_id = $1::uuid
			`, jobID); err != nil {
				t.Errorf("delete claim transaction attempt fixture %s: %v", jobID, err)
			}
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.jobs WHERE job_id = $1::uuid
			`, jobID); err != nil {
				t.Errorf("delete claim transaction job fixture %s: %v", jobID, err)
			}
		}
	})
	newFixtureInQueue := func(name, queue string) Job {
		t.Helper()
		result, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue:          queue,
			Kind:           "test.claim_transaction",
			IdempotencyKey: fmt.Sprintf("itest:claim-tx:%s:%s", suffix, name),
		})
		if err != nil {
			t.Fatalf("enqueue claim transaction fixture %s: %v", name, err)
		}
		fixtureIDs = append(fixtureIDs, result.Job.ID)
		return result.Job
	}
	newFixture := func(name string) Job {
		return newFixtureInQueue(name, fmt.Sprintf("itest.claim-tx.%s.%s", suffix, name))
	}

	t.Run("rollback leaves job queued without an attempt", func(t *testing.T) {
		fixture := newFixture("rollback")
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin caller transaction: %v", err)
		}
		claimed, found, err := repository.ClaimQueueTx(ctx, transaction, fixture.Queue, "worker-rollback")
		if err != nil || !found || claimed.ID != fixture.ID || claimed.State != StateRunning || claimed.AttemptCount != 1 {
			_ = transaction.Rollback(ctx)
			t.Fatalf("ClaimQueueTx() = %+v, found=%t, error=%v", claimed, found, err)
		}
		if err := transaction.Rollback(ctx); err != nil {
			t.Fatalf("rollback caller transaction: %v", err)
		}

		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || current.State != StateQueued || current.AttemptCount != 0 {
			t.Fatalf("job after caller rollback = %+v, error=%v", current, err)
		}
		assertClaimTxAttempts(t, ctx, pool, fixture.ID, 0)
	})

	t.Run("lease completion and domain effect commit atomically", func(t *testing.T) {
		fixture := newFixture("atomic-effect")
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin caller transaction: %v", err)
		}
		defer rollback(transaction)
		claimed, found, err := repository.ClaimQueueTx(ctx, transaction, fixture.Queue, "worker-atomic")
		if err != nil || !found || claimed.ID != fixture.ID || claimed.LeaseToken == "" {
			t.Fatalf("ClaimQueueTx() = %+v, found=%t, error=%v", claimed, found, err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.integration_job_effects (job_id) VALUES ($1::uuid)
		`, claimed.ID); err != nil {
			t.Fatalf("insert domain receipt: %v", err)
		}
		completed, err := repository.CompleteTx(ctx, transaction, claimed.CurrentLease(), Completion{})
		if err != nil || completed.State != StateSucceeded {
			t.Fatalf("CompleteTx() = %+v, error=%v", completed, err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatalf("commit job and domain receipt: %v", err)
		}

		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || current.State != StateSucceeded || current.AttemptCount != 1 {
			t.Fatalf("committed job = %+v, error=%v", current, err)
		}
		assertClaimTxAttempts(t, ctx, pool, fixture.ID, 1)
		var effects int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_effects WHERE job_id = $1::uuid
		`, fixture.ID).Scan(&effects); err != nil || effects != 1 {
			t.Fatalf("committed domain receipt count = %d, error=%v", effects, err)
		}
	})

	t.Run("multiple claims in one transaction are distinct", func(t *testing.T) {
		commonQueue := fmt.Sprintf("itest.claim-tx.%s.same-tx", suffix)
		firstFixture := newFixtureInQueue("same-tx-first", commonQueue)
		secondFixture := newFixtureInQueue("same-tx-second", commonQueue)
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin caller transaction: %v", err)
		}
		defer rollback(transaction)
		first, found, err := repository.ClaimQueueTx(ctx, transaction, firstFixture.Queue, "worker-same-tx-first")
		if err != nil || !found {
			t.Fatalf("first ClaimQueueTx() = %+v, found=%t, error=%v", first, found, err)
		}
		second, found, err := repository.ClaimQueueTx(ctx, transaction, firstFixture.Queue, "worker-same-tx-second")
		claimedIDs := map[string]bool{first.ID: true, second.ID: true}
		if err != nil || !found || first.ID == second.ID || !claimedIDs[firstFixture.ID] || !claimedIDs[secondFixture.ID] {
			t.Fatalf("second ClaimQueueTx() = %+v, first=%s, found=%t, error=%v", second, first.ID, found, err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatalf("commit caller transaction: %v", err)
		}
		for _, job := range []Job{first, second} {
			current, err := repository.Get(ctx, job.ID)
			if err != nil || current.State != StateRunning || current.AttemptCount != 1 {
				t.Fatalf("committed claim %s = %+v, error=%v", job.ID, current, err)
			}
			assertClaimTxAttempts(t, ctx, pool, job.ID, 1)
		}
	})

	t.Run("concurrent caller transactions do not claim a locked job twice", func(t *testing.T) {
		fixture := newFixture("concurrent")
		firstTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin first caller transaction: %v", err)
		}
		defer rollback(firstTx)
		secondTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin second caller transaction: %v", err)
		}
		defer rollback(secondTx)

		first, found, err := repository.ClaimQueueTx(ctx, firstTx, fixture.Queue, "worker-concurrent-first")
		if err != nil || !found || first.ID != fixture.ID {
			t.Fatalf("first ClaimQueueTx() = %+v, found=%t, error=%v", first, found, err)
		}
		type claimResult struct {
			job   Job
			found bool
			err   error
		}
		secondResult := make(chan claimResult, 1)
		go func() {
			job, found, err := repository.ClaimQueueTx(ctx, secondTx, fixture.Queue, "worker-concurrent-second")
			secondResult <- claimResult{job: job, found: found, err: err}
		}()
		select {
		case result := <-secondResult:
			if result.err != nil || result.found || result.job.ID != "" {
				t.Fatalf("second ClaimQueueTx() = %+v, found=%t, error=%v", result.job, result.found, result.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("second ClaimQueueTx() blocked on the first transaction's row lock")
		}
		if err := firstTx.Commit(ctx); err != nil {
			t.Fatalf("commit first caller transaction: %v", err)
		}
		if err := secondTx.Commit(ctx); err != nil {
			t.Fatalf("commit second caller transaction: %v", err)
		}
		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || current.State != StateRunning || current.LeaseToken != first.LeaseToken || current.AttemptCount != 1 {
			t.Fatalf("job after competing claims = %+v, first=%+v, error=%v", current, first, err)
		}
		assertClaimTxAttempts(t, ctx, pool, fixture.ID, 1)
	})

	t.Run("validates queue and worker and rejects nil transaction", func(t *testing.T) {
		fixture := newFixture("validation")
		invalidQueueTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin invalid-queue transaction: %v", err)
		}
		if _, found, err := repository.ClaimQueueTx(ctx, invalidQueueTx, "invalid queue", "worker-valid"); err == nil || found {
			_ = invalidQueueTx.Rollback(ctx)
			t.Fatalf("ClaimQueueTx(invalid queue) found=%t, error=%v", found, err)
		}
		if err := invalidQueueTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback invalid-queue transaction: %v", err)
		}

		invalidWorkerTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin invalid-worker transaction: %v", err)
		}
		if _, found, err := repository.ClaimQueueTx(ctx, invalidWorkerTx, fixture.Queue, " "); err == nil || found {
			_ = invalidWorkerTx.Rollback(ctx)
			t.Fatalf("ClaimQueueTx(invalid worker) found=%t, error=%v", found, err)
		}
		if err := invalidWorkerTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback invalid-worker transaction: %v", err)
		}

		if _, found, err := repository.ClaimQueueTx(ctx, nil, fixture.Queue, "worker-nil-tx"); err == nil || found {
			t.Fatalf("ClaimQueueTx(nil transaction) found=%t, error=%v", found, err)
		}
		current, err := repository.Get(ctx, fixture.ID)
		if err != nil || current.State != StateQueued || current.AttemptCount != 0 {
			t.Fatalf("job after invalid ClaimQueueTx() calls = %+v, error=%v", current, err)
		}
		assertClaimTxAttempts(t, ctx, pool, fixture.ID, 0)
	})
}

func assertClaimTxAttempts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string, want int) {
	t.Helper()
	var attempts int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.job_attempts WHERE job_id = $1::uuid
	`, jobID).Scan(&attempts); err != nil || attempts != want {
		t.Fatalf("job %s attempt rows = %d, want %d, error=%v", jobID, attempts, want, err)
	}
}
