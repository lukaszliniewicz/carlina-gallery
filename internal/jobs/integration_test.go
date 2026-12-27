//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestDurableQueueAndOutboxAgainstPostgreSQL(t *testing.T) {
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
		LeaseDuration: 10 * time.Second,
		RetryBase:     time.Millisecond,
		RetryMax:      5 * time.Millisecond,
		ReapLimit:     100,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	queue := func(name string) string { return "itest." + name + "." + suffix }
	key := func(name string) string { return "itest:" + suffix + ":" + name }

	t.Run("kind-filtered claims preserve queue semantics", func(t *testing.T) {
		claimQueue := queue("claim-kind")
		for _, request := range []EnqueueRequest{
			{
				Queue: claimQueue, Kind: "media.derivative_operation", Priority: 1,
				IdempotencyKey: key("claim-kind-background"),
			},
			{
				Queue: claimQueue, Kind: "media.inspect", Priority: 10,
				IdempotencyKey: key("claim-kind-inspection-low"),
			},
			{
				Queue: claimQueue, Kind: "media.inspect", Priority: 100,
				IdempotencyKey: key("claim-kind-inspection-high"),
			},
		} {
			if _, err := repository.Enqueue(ctx, request); err != nil {
				t.Fatalf("enqueue %s: %v", request.IdempotencyKey, err)
			}
		}

		inspection, found, err := repository.ClaimKind(ctx, claimQueue, "media.inspect", "worker-inspection")
		if err != nil || !found || inspection.Kind != "media.inspect" || inspection.Priority != 100 || inspection.AttemptCount != 1 {
			t.Fatalf("ClaimKind(high inspection) = %+v, %t, %v", inspection, found, err)
		}
		if _, err := repository.Complete(ctx, inspection.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete high inspection: %v", err)
		}

		background, found, err := repository.ClaimExcludingKindWithFence(ctx, claimQueue, "media.inspect", "worker-general", nil)
		if err != nil || !found || background.Kind != "media.derivative_operation" || background.Priority != 1 {
			t.Fatalf("ClaimExcludingKindWithFence(background) = %+v, %t, %v", background, found, err)
		}
		if _, err := repository.Complete(ctx, background.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete background: %v", err)
		}

		inspection, found, err = repository.ClaimKind(ctx, claimQueue, "media.inspect", "worker-inspection")
		if err != nil || !found || inspection.Kind != "media.inspect" || inspection.Priority != 10 {
			t.Fatalf("ClaimKind(low inspection) = %+v, %t, %v", inspection, found, err)
		}
		if _, err := repository.Complete(ctx, inspection.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete low inspection: %v", err)
		}
		fenced, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: claimQueue, Kind: "media.inspect", IdempotencyKey: key("claim-kind-fenced"),
		})
		if err != nil {
			t.Fatalf("enqueue fenced claim fixture: %v", err)
		}
		fenceErr := errors.New("claim admission denied")
		if _, found, err := repository.ClaimWithFence(ctx, claimQueue, "worker-fenced", func(context.Context, pgx.Tx) error {
			return fenceErr
		}); found || !errors.Is(err, fenceErr) {
			t.Fatalf("ClaimWithFence() found=%t, error=%v", found, err)
		}
		stillQueued, err := repository.Get(ctx, fenced.Job.ID)
		if err != nil || stillQueued.State != StateQueued || stillQueued.AttemptCount != 0 {
			t.Fatalf("fenced claim left job mutated: %+v, %v", stillQueued, err)
		}
		reclaimed, found, err := repository.ClaimKind(ctx, claimQueue, "media.inspect", "worker-inspection")
		if err != nil || !found || reclaimed.ID != fenced.Job.ID || reclaimed.AttemptCount != 1 {
			t.Fatalf("fenced job normal claim = %+v, %t, %v", reclaimed, found, err)
		}
		if _, err := repository.Complete(ctx, reclaimed.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete normally reclaimed fenced job: %v", err)
		}
		if _, found, err := repository.ClaimKind(ctx, claimQueue, "media.inspect", "worker-inspection"); err != nil || found {
			t.Fatalf("ClaimKind(empty) found=%t, error=%v", found, err)
		}
		if _, _, err := repository.ClaimKind(ctx, claimQueue, "invalid kind", "worker-inspection"); err == nil {
			t.Fatal("ClaimKind(invalid kind) error = nil")
		}
		if _, _, err := repository.ClaimExcludingKindWithFence(ctx, claimQueue, "invalid kind", "worker-general", nil); err == nil {
			t.Fatal("ClaimExcludingKindWithFence(invalid kind) error = nil")
		}
	})

	t.Run("idempotency retry cancellation and fencing", func(t *testing.T) {
		request := EnqueueRequest{
			Queue:          queue("lifecycle"),
			Kind:           "catalog.reconcile",
			Payload:        json.RawMessage(`{"z":2,"a":1}`),
			Priority:       7,
			IdempotencyKey: key("lifecycle"),
			MaxAttempts:    2,
		}
		first, err := repository.Enqueue(ctx, request)
		if err != nil || !first.Created {
			t.Fatalf("first Enqueue() = %+v, %v", first, err)
		}
		request.Payload = json.RawMessage(`{ "a": 1, "z": 2 }`)
		replay, err := repository.Enqueue(ctx, request)
		if err != nil || replay.Created || replay.Job.ID != first.Job.ID {
			t.Fatalf("idempotent Enqueue() = %+v, %v", replay, err)
		}
		request.Payload = json.RawMessage(`{"a":99}`)
		if _, err := repository.Enqueue(ctx, request); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("conflicting Enqueue() error = %v", err)
		}

		claimed, ok, err := repository.Claim(ctx, first.Job.Queue, "worker-a")
		if err != nil || !ok || claimed.State != StateRunning || claimed.AttemptCount != 1 {
			t.Fatalf("first Claim() = %+v, %t, %v", claimed, ok, err)
		}
		if _, ok, err := repository.Claim(ctx, first.Job.Queue, "worker-unused"); err != nil || ok {
			t.Fatalf("second Claim() ok=%t, error=%v", ok, err)
		}
		heartbeat, err := repository.Heartbeat(ctx, claimed.CurrentLease(), json.RawMessage(`{"completed":3,"total":10}`))
		if err != nil || heartbeat.LeaseExpiresAt == nil || heartbeat.CancelRequestedAt != nil {
			t.Fatalf("Heartbeat() = %+v, %v", heartbeat, err)
		}
		retried, err := repository.Fail(ctx, heartbeat.CurrentLease(), Failure{
			Code: "source_unavailable", Message: "fixture source is temporarily unavailable", Retryable: true,
		})
		if err != nil || retried.State != StateQueued || retried.AttemptCount != 1 {
			t.Fatalf("retryable Fail() = %+v, %v", retried, err)
		}
		second := claimJobEventually(t, ctx, repository, first.Job.Queue, "worker-b")
		if second.AttemptCount != 2 {
			t.Fatalf("second attempt count = %d", second.AttemptCount)
		}
		dead, err := repository.Fail(ctx, second.CurrentLease(), Failure{
			Code: "source_unavailable", Message: "fixture remains unavailable", Retryable: true,
		})
		if err != nil || dead.State != StateDead || dead.FinishedAt == nil {
			t.Fatalf("exhausted Fail() = %+v, %v", dead, err)
		}
		if _, err := repository.Complete(ctx, claimed.CurrentLease(), Completion{}); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale Complete() error = %v", err)
		}

		queuedCancel, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("cancel-queued"), Kind: "metadata.extract", IdempotencyKey: key("cancel-queued"),
		})
		if err != nil {
			t.Fatalf("enqueue queued cancellation: %v", err)
		}
		cancelled, err := repository.RequestCancellation(ctx, queuedCancel.Job.ID)
		if err != nil || cancelled.State != StateCancelled || cancelled.CancelRequestedAt == nil {
			t.Fatalf("queued RequestCancellation() = %+v, %v", cancelled, err)
		}
		if _, ok, err := repository.Claim(ctx, queuedCancel.Job.Queue, "worker-c"); err != nil || ok {
			t.Fatalf("claim cancelled queued job ok=%t, error=%v", ok, err)
		}

		runningCancel, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("cancel-running"), Kind: "derivative.generate", IdempotencyKey: key("cancel-running"),
		})
		if err != nil {
			t.Fatalf("enqueue running cancellation: %v", err)
		}
		running := claimJobEventually(t, ctx, repository, runningCancel.Job.Queue, "worker-d")
		requested, err := repository.RequestCancellation(ctx, running.ID)
		if err != nil || requested.State != StateRunning || requested.CancelRequestedAt == nil {
			t.Fatalf("running RequestCancellation() = %+v, %v", requested, err)
		}
		if _, err := repository.Complete(ctx, running.CurrentLease(), Completion{}); !errors.Is(err, ErrCancellationRequested) {
			t.Fatalf("Complete() after cancellation error = %v", err)
		}
		heartbeat, err = repository.Heartbeat(ctx, running.CurrentLease(), nil)
		if err != nil || heartbeat.CancelRequestedAt == nil {
			t.Fatalf("Heartbeat() cancellation visibility = %+v, %v", heartbeat, err)
		}
		cancelled, err = repository.AcknowledgeCancellation(ctx, heartbeat.CurrentLease())
		if err != nil || cancelled.State != StateCancelled {
			t.Fatalf("AcknowledgeCancellation() = %+v, %v", cancelled, err)
		}
	})

	t.Run("transactional heartbeat fences and rolls back atomically", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			CREATE TABLE IF NOT EXISTS carlina.integration_job_heartbeat_effects (
				job_id uuid PRIMARY KEY,
				applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
			)
		`); err != nil {
			t.Fatalf("create heartbeat effect table: %v", err)
		}

		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("heartbeat-tx"), Kind: "test.heartbeat", IdempotencyKey: key("heartbeat-tx"),
		})
		if err != nil {
			t.Fatalf("enqueue heartbeat fixture: %v", err)
		}
		claimed := claimJobEventually(t, ctx, repository, queued.Job.Queue, "worker-heartbeat-tx")
		beforeHeartbeat, err := repository.Get(ctx, claimed.ID)
		if err != nil || beforeHeartbeat.LeaseExpiresAt == nil {
			t.Fatalf("read initial heartbeat job = %+v, %v", beforeHeartbeat, err)
		}
		if err := exactProgressObject(beforeHeartbeat.Progress, map[string]int64{}); err != nil {
			t.Fatalf("initial heartbeat progress = %s, %v", beforeHeartbeat.Progress, err)
		}
		leaseBefore := *beforeHeartbeat.LeaseExpiresAt
		var heartbeatBefore time.Time
		if err := pool.QueryRow(ctx, `
			SELECT last_heartbeat_at
			FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = $2
		`, claimed.ID, claimed.AttemptCount).Scan(&heartbeatBefore); err != nil {
			t.Fatalf("read initial attempt heartbeat: %v", err)
		}

		rollbackTransaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin heartbeat rollback transaction: %v", err)
		}
		if _, err := rollbackTransaction.Exec(ctx, `
			INSERT INTO carlina.integration_job_heartbeat_effects (job_id) VALUES ($1::uuid)
		`, claimed.ID); err != nil {
			_ = rollbackTransaction.Rollback(ctx)
			t.Fatalf("insert rollback domain effect: %v", err)
		}
		rolledBack, err := repository.HeartbeatTx(ctx, rollbackTransaction, claimed.CurrentLease(), json.RawMessage(`{ "z": 2, "a": 1 }`))
		rolledBackProgressErr := exactProgressObject(rolledBack.Progress, map[string]int64{"a": 1, "z": 2})
		if err != nil || rolledBackProgressErr != nil ||
			rolledBack.LeaseExpiresAt == nil || rolledBack.CancelRequestedAt != nil {
			_ = rollbackTransaction.Rollback(ctx)
			t.Fatalf("HeartbeatTx(rollback) = %+v, operation=%v, progress=%v", rolledBack, err, rolledBackProgressErr)
		}
		var rollbackProgress []byte
		var rollbackLease time.Time
		err = rollbackTransaction.QueryRow(ctx, `
			SELECT progress, lease_expires_at FROM carlina.jobs WHERE job_id = $1::uuid
		`, claimed.ID).Scan(&rollbackProgress, &rollbackLease)
		rollbackProgressErr := exactProgressObject(rollbackProgress, map[string]int64{"a": 1, "z": 2})
		if err != nil || rollbackProgressErr != nil || !rollbackLease.Equal(*rolledBack.LeaseExpiresAt) {
			_ = rollbackTransaction.Rollback(ctx)
			t.Fatalf("heartbeat state inside rollback transaction = progress %s lease %s operation=%v progress=%v", rollbackProgress, rollbackLease, err, rollbackProgressErr)
		}
		var heartbeatInsideRollback time.Time
		var rollbackEffectsInside int
		if err := rollbackTransaction.QueryRow(ctx, `
			SELECT last_heartbeat_at FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = $2
		`, claimed.ID, claimed.AttemptCount).Scan(&heartbeatInsideRollback); err != nil {
			_ = rollbackTransaction.Rollback(ctx)
			t.Fatalf("read attempt heartbeat inside rollback transaction: %v", err)
		}
		if err := rollbackTransaction.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_heartbeat_effects WHERE job_id = $1::uuid
		`, claimed.ID).Scan(&rollbackEffectsInside); err != nil || rollbackEffectsInside != 1 {
			_ = rollbackTransaction.Rollback(ctx)
			t.Fatalf("rollback domain effect inside transaction = %d, error = %v; want 1", rollbackEffectsInside, err)
		}
		if err := rollbackTransaction.Rollback(ctx); err != nil {
			t.Fatalf("rollback heartbeat transaction: %v", err)
		}

		var rollbackEffects int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_heartbeat_effects WHERE job_id = $1::uuid
		`, claimed.ID).Scan(&rollbackEffects); err != nil || rollbackEffects != 0 {
			t.Fatalf("rollback domain effects = %d, error = %v; want 0", rollbackEffects, err)
		}
		rolledBackJob, err := repository.Get(ctx, claimed.ID)
		rolledBackPersistedProgressErr := exactProgressObject(rolledBackJob.Progress, map[string]int64{})
		if err != nil || rolledBackPersistedProgressErr != nil || rolledBackJob.LeaseExpiresAt == nil ||
			!rolledBackJob.LeaseExpiresAt.Equal(leaseBefore) {
			t.Fatalf("job after HeartbeatTx rollback = %+v, operation=%v, progress=%v", rolledBackJob, err, rolledBackPersistedProgressErr)
		}
		var heartbeatAfterRollback time.Time
		if err := pool.QueryRow(ctx, `
			SELECT last_heartbeat_at
			FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = $2
		`, claimed.ID, claimed.AttemptCount).Scan(&heartbeatAfterRollback); err != nil || !heartbeatAfterRollback.Equal(heartbeatBefore) {
			t.Fatalf("attempt heartbeat after rollback = %s, error = %v; want %s", heartbeatAfterRollback, err, heartbeatBefore)
		}
		if heartbeatInsideRollback.IsZero() {
			t.Fatal("heartbeat inside rollback transaction was not read")
		}

		commitTransaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin heartbeat commit transaction: %v", err)
		}
		if _, err := commitTransaction.Exec(ctx, `
			INSERT INTO carlina.integration_job_heartbeat_effects (job_id) VALUES ($1::uuid)
		`, claimed.ID); err != nil {
			_ = commitTransaction.Rollback(ctx)
			t.Fatalf("insert committed domain effect: %v", err)
		}
		committed, err := repository.HeartbeatTx(ctx, commitTransaction, claimed.CurrentLease(), json.RawMessage(`{"completed":3,"total":10}`))
		committedProgressErr := exactProgressObject(committed.Progress, map[string]int64{"completed": 3, "total": 10})
		if err != nil || committedProgressErr != nil ||
			committed.LeaseExpiresAt == nil || committed.CancelRequestedAt != nil {
			_ = commitTransaction.Rollback(ctx)
			t.Fatalf("HeartbeatTx(commit) = %+v, operation=%v, progress=%v", committed, err, committedProgressErr)
		}
		var committedProgress []byte
		var committedLease time.Time
		err = commitTransaction.QueryRow(ctx, `
			SELECT progress, lease_expires_at FROM carlina.jobs WHERE job_id = $1::uuid
		`, claimed.ID).Scan(&committedProgress, &committedLease)
		committedStoredProgressErr := exactProgressObject(committedProgress, map[string]int64{"completed": 3, "total": 10})
		if err != nil || committedStoredProgressErr != nil || !committedLease.Equal(*committed.LeaseExpiresAt) {
			_ = commitTransaction.Rollback(ctx)
			t.Fatalf("heartbeat state inside commit transaction = progress %s lease %s operation=%v progress=%v", committedProgress, committedLease, err, committedStoredProgressErr)
		}
		var heartbeatInsideCommit time.Time
		if err := commitTransaction.QueryRow(ctx, `
			SELECT last_heartbeat_at FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = $2
		`, claimed.ID, claimed.AttemptCount).Scan(&heartbeatInsideCommit); err != nil {
			_ = commitTransaction.Rollback(ctx)
			t.Fatalf("read attempt heartbeat inside commit transaction: %v", err)
		}
		if err := commitTransaction.Commit(ctx); err != nil {
			t.Fatalf("commit heartbeat transaction: %v", err)
		}

		var committedEffects int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_heartbeat_effects WHERE job_id = $1::uuid
		`, claimed.ID).Scan(&committedEffects); err != nil || committedEffects != 1 {
			t.Fatalf("committed domain effects = %d, error = %v; want 1", committedEffects, err)
		}
		var heartbeatAfterCommit time.Time
		if err := pool.QueryRow(ctx, `
			SELECT last_heartbeat_at
			FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = $2
		`, claimed.ID, claimed.AttemptCount).Scan(&heartbeatAfterCommit); err != nil || !heartbeatAfterCommit.Equal(heartbeatInsideCommit) {
			t.Fatalf("attempt heartbeat after commit = %s, error = %v; want committed %s", heartbeatAfterCommit, err, heartbeatInsideCommit)
		}
		committedJob, err := repository.Get(ctx, claimed.ID)
		committedPersistedProgressErr := exactProgressObject(committedJob.Progress, map[string]int64{"completed": 3, "total": 10})
		if err != nil || committedPersistedProgressErr != nil ||
			committedJob.LeaseExpiresAt == nil ||
			!committedJob.LeaseExpiresAt.Equal(*committed.LeaseExpiresAt) {
			t.Fatalf("job after HeartbeatTx commit = %+v, operation=%v, progress=%v", committedJob, err, committedPersistedProgressErr)
		}

		staleTransaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin stale heartbeat transaction: %v", err)
		}
		staleLease := committed.CurrentLease()
		staleLease.Token = "018f0c6e-6e55-7c68-91cc-9f50c5f09ba8"
		if _, err := repository.HeartbeatTx(ctx, staleTransaction, staleLease, nil); !errors.Is(err, ErrLeaseLost) {
			_ = staleTransaction.Rollback(ctx)
			t.Fatalf("HeartbeatTx(stale lease) error = %v, want ErrLeaseLost", err)
		}
		if err := staleTransaction.Rollback(ctx); err != nil {
			t.Fatalf("rollback stale heartbeat transaction: %v", err)
		}

		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs
			SET lease_expires_at = clock_timestamp() - interval '1 second'
			WHERE job_id = $1::uuid
		`, committed.ID); err != nil {
			t.Fatalf("expire heartbeat fixture lease: %v", err)
		}
		expiredTransaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin expired heartbeat transaction: %v", err)
		}
		if _, err := repository.HeartbeatTx(ctx, expiredTransaction, committed.CurrentLease(), nil); !errors.Is(err, ErrLeaseLost) {
			_ = expiredTransaction.Rollback(ctx)
			t.Fatalf("HeartbeatTx(expired lease) error = %v, want ErrLeaseLost", err)
		}
		if err := expiredTransaction.Rollback(ctx); err != nil {
			t.Fatalf("rollback expired heartbeat transaction: %v", err)
		}

		cancelQueued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("heartbeat-cancel"), Kind: "test.heartbeat", IdempotencyKey: key("heartbeat-cancel"),
		})
		if err != nil {
			t.Fatalf("enqueue cancellation heartbeat fixture: %v", err)
		}
		cancelClaimed := claimJobEventually(t, ctx, repository, cancelQueued.Job.Queue, "worker-heartbeat-cancel")
		if _, err := repository.RequestCancellation(ctx, cancelClaimed.ID); err != nil {
			t.Fatalf("request heartbeat cancellation: %v", err)
		}
		cancelTransaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin cancellation heartbeat transaction: %v", err)
		}
		if _, err := cancelTransaction.Exec(ctx, `
			INSERT INTO carlina.integration_job_heartbeat_effects (job_id) VALUES ($1::uuid)
		`, cancelClaimed.ID); err != nil {
			_ = cancelTransaction.Rollback(ctx)
			t.Fatalf("insert cancellation domain effect: %v", err)
		}
		cancelHeartbeat, err := repository.HeartbeatTx(ctx, cancelTransaction, cancelClaimed.CurrentLease(), nil)
		if err != nil || cancelHeartbeat.CancelRequestedAt == nil || cancelHeartbeat.State != StateRunning {
			_ = cancelTransaction.Rollback(ctx)
			t.Fatalf("HeartbeatTx(cancellation requested) = %+v, %v", cancelHeartbeat, err)
		}
		if err := cancelTransaction.Rollback(ctx); err != nil {
			t.Fatalf("rollback cancellation heartbeat transaction: %v", err)
		}
		var cancellationEffects int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_heartbeat_effects WHERE job_id = $1::uuid
		`, cancelClaimed.ID).Scan(&cancellationEffects); err != nil || cancellationEffects != 0 {
			t.Fatalf("cancelled heartbeat domain effects = %d, error = %v; want 0", cancellationEffects, err)
		}
	})

	t.Run("dependency waits do not consume retries", func(t *testing.T) {
		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("waiting"), Kind: "test.dependency", IdempotencyKey: key("waiting"), MaxAttempts: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed := claimJobEventually(t, ctx, repository, queued.Job.Queue, "worker-waiting")
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		waiting, err := repository.WaitTx(ctx, transaction, claimed.CurrentLease(), Failure{
			Code: "dependency.pending", Message: "fixture dependency is pending",
		})
		if err != nil || waiting.State != StateWaiting || waiting.AttemptCount != 1 || waiting.FinishedAt != nil {
			_ = transaction.Rollback(ctx)
			t.Fatalf("WaitTx() = %+v, %v", waiting, err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, found, err := repository.Claim(ctx, queued.Job.Queue, "worker-cannot-claim-waiting"); err != nil || found {
			t.Fatalf("Claim(waiting) found=%t, error=%v", found, err)
		}
		var attemptStatus string
		if err := pool.QueryRow(ctx, `
			SELECT status FROM carlina.job_attempts
			WHERE job_id = $1::uuid AND attempt_number = 1
		`, waiting.ID).Scan(&attemptStatus); err != nil || attemptStatus != "waiting" {
			t.Fatalf("waiting attempt status=%q, error=%v", attemptStatus, err)
		}
		cancelled, err := repository.RequestCancellation(ctx, waiting.ID)
		if err != nil || cancelled.State != StateCancelled {
			t.Fatalf("RequestCancellation(waiting) = %+v, %v", cancelled, err)
		}
	})

	t.Run("wait then wake does not exhaust a one-failure budget", func(t *testing.T) {
		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("wait-wake"), Kind: "test.dependency", IdempotencyKey: key("wait-wake"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		first := claimJobEventually(t, ctx, repository, queued.Job.Queue, "worker-wait-wake-first")
		if first.AttemptCount != 1 || first.FailureCount != 0 {
			t.Fatalf("first claim = %+v", first)
		}
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		waiting, err := repository.WaitTx(ctx, transaction, first.CurrentLease(), Failure{
			Code: "dependency.pending", Message: "fixture dependency is pending",
		})
		if err != nil || waiting.State != StateWaiting || waiting.FailureCount != 0 {
			_ = transaction.Rollback(ctx)
			t.Fatalf("WaitTx() = %+v, %v", waiting, err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = 'queued', available_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE job_id = $1::uuid AND state = 'waiting'
		`, waiting.ID); err != nil {
			t.Fatalf("wake dependency job: %v", err)
		}
		second := claimJobEventually(t, ctx, repository, queued.Job.Queue, "worker-wait-wake-second")
		if second.AttemptCount != 2 || second.FailureCount != 0 {
			t.Fatalf("reclaimed job = %+v", second)
		}
		dead, err := repository.Fail(ctx, second.CurrentLease(), Failure{
			Code: "fixture.failed", Message: "the sole retryable failure", Retryable: true,
		})
		if err != nil || dead.State != StateDead || dead.FailureCount != 1 {
			t.Fatalf("Fail() = %+v, %v", dead, err)
		}
		if _, found, err := repository.Claim(ctx, queued.Job.Queue, "worker-wait-wake-exhausted"); err != nil || found {
			t.Fatalf("Claim(exhausted) found=%t, error=%v", found, err)
		}
	})

	t.Run("neutral defer backs off without consuming failure budget", func(t *testing.T) {
		deferringRepository, err := New(pool, Options{
			LeaseDuration: 10 * time.Second, RetryBase: time.Second,
			RetryMax: 4 * time.Second, ReapLimit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		queued, err := deferringRepository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("defer"), Kind: "test.generation_handoff",
			IdempotencyKey: key("defer"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		first := claimJobEventually(t, ctx, deferringRepository, queued.Job.Queue, "worker-defer-one")
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		deferred, err := deferringRepository.DeferTx(ctx, transaction, first.CurrentLease(), Failure{
			Code: "generation.changed", Message: "fixture generation changed", Retryable: true,
		})
		if err != nil || deferred.State != StateQueued || deferred.FailureCount != 0 ||
			deferred.AttemptCount != 1 || deferred.FinishedAt != nil {
			_ = transaction.Rollback(ctx)
			t.Fatalf("first DeferTx() = %+v, %v", deferred, err)
		}
		firstDelay := deferred.AvailableAt.Sub(deferred.UpdatedAt)
		if firstDelay < 900*time.Millisecond || firstDelay > 1100*time.Millisecond {
			_ = transaction.Rollback(ctx)
			t.Fatalf("first defer delay = %s, want approximately 1s", firstDelay)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, found, err := deferringRepository.Claim(ctx, queued.Job.Queue, "worker-defer-too-early"); err != nil || found {
			t.Fatalf("Claim(before deferred availability) found=%t, error=%v", found, err)
		}
		if _, err := deferringRepository.Complete(ctx, first.CurrentLease(), Completion{}); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Complete(stale deferred lease) error = %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs SET available_at = clock_timestamp()
			WHERE job_id = $1::uuid AND state = 'queued'
		`, deferred.ID); err != nil {
			t.Fatal(err)
		}
		second := claimJobEventually(t, ctx, deferringRepository, queued.Job.Queue, "worker-defer-two")
		transaction, err = pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		deferredAgain, err := deferringRepository.DeferTx(ctx, transaction, second.CurrentLease(), Failure{
			Code: "generation.changed", Message: "fixture generation remains stale", Retryable: true,
		})
		if err != nil || deferredAgain.State != StateQueued || deferredAgain.FailureCount != 0 ||
			deferredAgain.AttemptCount != 2 {
			_ = transaction.Rollback(ctx)
			t.Fatalf("second DeferTx() = %+v, %v", deferredAgain, err)
		}
		secondDelay := deferredAgain.AvailableAt.Sub(deferredAgain.UpdatedAt)
		if secondDelay < 1900*time.Millisecond || secondDelay > 2100*time.Millisecond || secondDelay <= firstDelay {
			_ = transaction.Rollback(ctx)
			t.Fatalf("second defer delay = %s after %s, want approximately 2s", secondDelay, firstDelay)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs SET available_at = clock_timestamp()
			WHERE job_id = $1::uuid AND state = 'queued'
		`, deferredAgain.ID); err != nil {
			t.Fatal(err)
		}
		third := claimJobEventually(t, ctx, deferringRepository, queued.Job.Queue, "worker-defer-current")
		if third.AttemptCount != 3 || third.FailureCount != 0 || third.ID != queued.Job.ID {
			t.Fatalf("reclaimed deferred job = %+v", third)
		}
		completed, err := deferringRepository.Complete(ctx, third.CurrentLease(), Completion{})
		if err != nil || completed.State != StateSucceeded || completed.FailureCount != 0 {
			t.Fatalf("Complete(current generation) = %+v, %v", completed, err)
		}
		var statuses []string
		rows, err := pool.Query(ctx, `
			SELECT status FROM carlina.job_attempts
			WHERE job_id = $1::uuid ORDER BY attempt_number
		`, completed.ID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var status string
			if err := rows.Scan(&status); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			statuses = append(statuses, status)
		}
		rows.Close()
		if fmt.Sprint(statuses) != "[retryable retryable succeeded]" {
			t.Fatalf("deferred attempt statuses = %v", statuses)
		}

		cancelInput, err := deferringRepository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("defer-cancel"), Kind: "test.generation_handoff",
			IdempotencyKey: key("defer-cancel"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		cancelClaim := claimJobEventually(t, ctx, deferringRepository,
			cancelInput.Job.Queue, "worker-defer-cancel")
		if _, err := deferringRepository.RequestCancellation(ctx, cancelClaim.ID); err != nil {
			t.Fatal(err)
		}
		transaction, err = pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deferringRepository.DeferTx(ctx, transaction, cancelClaim.CurrentLease(), Failure{
			Code: "generation.changed", Retryable: true,
		}); !errors.Is(err, ErrCancellationRequested) {
			_ = transaction.Rollback(ctx)
			t.Fatalf("DeferTx(cancel requested) error = %v", err)
		}
		if err := transaction.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		cancelled, err := deferringRepository.AcknowledgeCancellation(ctx, cancelClaim.CurrentLease())
		if err != nil || cancelled.State != StateCancelled || cancelled.FailureCount != 0 {
			t.Fatalf("AcknowledgeCancellation(after defer) = %+v, %v", cancelled, err)
		}
	})

	t.Run("immediate continuation closes a live lease without consuming retry budget", func(t *testing.T) {
		continuingRepository, err := New(pool, Options{
			LeaseDuration: 10 * time.Second, RetryBase: time.Second,
			RetryMax: 4 * time.Second, ReapLimit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		queued, err := continuingRepository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("continue"), Kind: "test.bounded_work",
			IdempotencyKey: key("continue"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		first := claimJobEventually(t, ctx, continuingRepository, queued.Job.Queue, "worker-continue-one")
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		continued, err := continuingRepository.ContinueTx(ctx, transaction, first.CurrentLease(), Failure{
			Code: "bounded.continuation", Message: "one durable item finished", Retryable: true,
		})
		if err != nil || continued.State != StateQueued || continued.FailureCount != 0 || continued.AttemptCount != 1 ||
			continued.LeaseOwner != "" || continued.LeaseToken != "" || continued.LastErrorCode != "bounded.continuation" {
			_ = transaction.Rollback(ctx)
			t.Fatalf("ContinueTx() = %+v, %v", continued, err)
		}
		if delay := continued.AvailableAt.Sub(continued.UpdatedAt); delay < -100*time.Millisecond || delay > 100*time.Millisecond {
			_ = transaction.Rollback(ctx)
			t.Fatalf("ContinueTx availability delay = %s, want immediate", delay)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := continuingRepository.Complete(ctx, first.CurrentLease(), Completion{}); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Complete(stale continued lease) error=%v, want ErrLeaseLost", err)
		}
		second := claimJobEventually(t, ctx, continuingRepository, queued.Job.Queue, "worker-continue-two")
		if second.AttemptCount != 2 || second.FailureCount != 0 {
			t.Fatalf("claim after ContinueTx = %+v", second)
		}
		if _, err := continuingRepository.Complete(ctx, second.CurrentLease(), Completion{}); err != nil {
			t.Fatalf("complete after continuation: %v", err)
		}
		var statuses []string
		rows, err := pool.Query(ctx, `SELECT status FROM carlina.job_attempts WHERE job_id=$1::uuid ORDER BY attempt_number`, queued.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var status string
			if err := rows.Scan(&status); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			statuses = append(statuses, status)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if fmt.Sprint(statuses) != "[retryable succeeded]" {
			t.Fatalf("continuation attempt statuses=%v", statuses)
		}

		cancelled, err := continuingRepository.Enqueue(ctx, EnqueueRequest{Queue: queue("continue-cancel"), Kind: "test.bounded_work", IdempotencyKey: key("continue-cancel")})
		if err != nil {
			t.Fatal(err)
		}
		cancelLease := claimJobEventually(t, ctx, continuingRepository, cancelled.Job.Queue, "worker-continue-cancel")
		if _, err := continuingRepository.RequestCancellation(ctx, cancelLease.ID); err != nil {
			t.Fatal(err)
		}
		transaction, err = pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := continuingRepository.ContinueTx(ctx, transaction, cancelLease.CurrentLease(), Failure{Code: "bounded.continuation", Retryable: true}); !errors.Is(err, ErrCancellationRequested) {
			_ = transaction.Rollback(ctx)
			t.Fatalf("ContinueTx(cancel requested) error=%v", err)
		}
		if err := transaction.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		expired, err := continuingRepository.Enqueue(ctx, EnqueueRequest{Queue: queue("continue-expired"), Kind: "test.bounded_work", IdempotencyKey: key("continue-expired")})
		if err != nil {
			t.Fatal(err)
		}
		expiredLease := claimJobEventually(t, ctx, continuingRepository, expired.Job.Queue, "worker-continue-expired")
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, expiredLease.ID); err != nil {
			t.Fatal(err)
		}
		transaction, err = pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := continuingRepository.ContinueTx(ctx, transaction, expiredLease.CurrentLease(), Failure{Code: "bounded.continuation", Retryable: true}); !errors.Is(err, ErrLeaseLost) {
			_ = transaction.Rollback(ctx)
			t.Fatalf("ContinueTx(expired lease) error=%v", err)
		}
		if err := transaction.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("skip locked claims independent work", func(t *testing.T) {
		claimQueue := queue("skip-locked")
		for index := range 2 {
			if _, err := repository.Enqueue(ctx, EnqueueRequest{
				Queue: claimQueue, Kind: "test.lock", IdempotencyKey: key(fmt.Sprintf("lock-%d", index)),
			}); err != nil {
				t.Fatalf("enqueue lock job %d: %v", index, err)
			}
		}
		lockTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin row lock: %v", err)
		}
		defer func() { _ = lockTx.Rollback(context.Background()) }()
		var lockedID string
		if err := lockTx.QueryRow(ctx, `
			SELECT job_id::text FROM carlina.jobs
			WHERE queue = $1 AND state = 'queued'
			ORDER BY created_at, job_id
			FOR UPDATE
			LIMIT 1
		`, claimQueue).Scan(&lockedID); err != nil {
			t.Fatalf("lock first queued row: %v", err)
		}
		skipped, ok, err := repository.Claim(ctx, claimQueue, "worker-skip")
		if err != nil || !ok || skipped.ID == lockedID {
			t.Fatalf("SKIP LOCKED Claim() = %+v, %t, %v; locked=%s", skipped, ok, err, lockedID)
		}
		if err := lockTx.Rollback(ctx); err != nil {
			t.Fatalf("release row lock: %v", err)
		}
		unlocked := claimJobEventually(t, ctx, repository, claimQueue, "worker-lock")
		if unlocked.ID != lockedID {
			t.Fatalf("unlocked claim ID = %s, want %s", unlocked.ID, lockedID)
		}
		for _, job := range []Job{skipped, unlocked} {
			if _, err := repository.Complete(ctx, job.CurrentLease(), Completion{}); err != nil {
				t.Fatalf("complete lock fixture %s: %v", job.ID, err)
			}
		}
	})

	t.Run("crash recovery and atomic domain effect", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			CREATE TABLE IF NOT EXISTS carlina.integration_job_effects (
				job_id uuid PRIMARY KEY,
				applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
			)
		`); err != nil {
			t.Fatalf("create integration effect table: %v", err)
		}

		queued, err := repository.Enqueue(ctx, EnqueueRequest{
			Queue: queue("restart"), Kind: "test.effect", IdempotencyKey: key("restart"), MaxAttempts: 3,
		})
		if err != nil {
			t.Fatalf("enqueue restart fixture: %v", err)
		}
		abandoned := claimJobEventually(t, ctx, repository, queued.Job.Queue, "worker-before-restart")
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs
			SET lease_expires_at = clock_timestamp() - interval '1 second'
			WHERE job_id = $1::uuid
		`, abandoned.ID); err != nil {
			t.Fatalf("expire abandoned lease: %v", err)
		}

		restarted, err := New(pool, repository.options)
		if err != nil {
			t.Fatalf("restart New() error = %v", err)
		}
		recovered := claimJobEventually(t, ctx, restarted, queued.Job.Queue, "worker-after-restart")
		if recovered.ID != abandoned.ID || recovered.AttemptCount != 2 || recovered.FailureCount != 1 {
			t.Fatalf("recovered job = %+v, abandoned = %+v", recovered, abandoned)
		}

		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin domain transaction: %v", err)
		}
		defer func() { _ = transaction.Rollback(context.Background()) }()
		command, err := transaction.Exec(ctx, `
			INSERT INTO carlina.integration_job_effects (job_id)
			VALUES ($1::uuid)
			ON CONFLICT (job_id) DO NOTHING
		`, recovered.ID)
		if err != nil || command.RowsAffected() != 1 {
			t.Fatalf("apply idempotent domain effect: rows=%d, error=%v", command.RowsAffected(), err)
		}
		completed, err := restarted.CompleteTx(ctx, transaction, recovered.CurrentLease(), Completion{
			Result: json.RawMessage(`{"applied":true}`),
			Events: []NewEvent{{
				Topic:          "job.succeeded",
				AggregateType:  "job",
				AggregateID:    recovered.ID,
				Payload:        json.RawMessage(`{"effect":"fixture"}`),
				IdempotencyKey: key("restart-succeeded"),
				MaxAttempts:    3,
			}},
		})
		if err != nil || completed.State != StateSucceeded {
			t.Fatalf("CompleteTx() = %+v, %v", completed, err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatalf("commit domain transaction: %v", err)
		}

		var effects int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.integration_job_effects WHERE job_id = $1::uuid
		`, recovered.ID).Scan(&effects); err != nil || effects != 1 {
			t.Fatalf("domain effect count = %d, error=%v", effects, err)
		}
		if _, err := restarted.Complete(ctx, abandoned.CurrentLease(), Completion{}); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("abandoned lease completion error = %v", err)
		}
		var statuses []string
		rows, err := pool.Query(ctx, `
			SELECT status FROM carlina.job_attempts
			WHERE job_id = $1::uuid ORDER BY attempt_number
		`, recovered.ID)
		if err != nil {
			t.Fatalf("query attempt statuses: %v", err)
		}
		for rows.Next() {
			var status string
			if err := rows.Scan(&status); err != nil {
				t.Fatalf("scan attempt status: %v", err)
			}
			statuses = append(statuses, status)
		}
		rows.Close()
		if len(statuses) != 2 || statuses[0] != "lease_expired" || statuses[1] != "succeeded" {
			t.Fatalf("attempt statuses = %v", statuses)
		}
		if _, ok, err := restarted.Claim(ctx, queued.Job.Queue, "worker-after-completion"); err != nil || ok {
			t.Fatalf("post-restart Claim() ok=%t, error=%v", ok, err)
		}
	})

	t.Run("concurrent claims are unique", func(t *testing.T) {
		concurrentQueue := queue("concurrent")
		const count = 8
		for index := range count {
			if _, err := repository.Enqueue(ctx, EnqueueRequest{
				Queue: concurrentQueue, Kind: "test.concurrent", IdempotencyKey: key(fmt.Sprintf("concurrent-%d", index)),
			}); err != nil {
				t.Fatalf("enqueue concurrent job %d: %v", index, err)
			}
		}
		type claimResult struct {
			job Job
			ok  bool
			err error
		}
		results := make(chan claimResult, count)
		var wait sync.WaitGroup
		for index := range count {
			wait.Add(1)
			go func(worker int) {
				defer wait.Done()
				job, ok, err := repository.Claim(ctx, concurrentQueue, fmt.Sprintf("worker-concurrent-%d", worker))
				results <- claimResult{job: job, ok: ok, err: err}
			}(index)
		}
		wait.Wait()
		close(results)
		claimed := make(map[string]Job, count)
		for result := range results {
			if result.err != nil || !result.ok {
				t.Fatalf("concurrent Claim() = %+v", result)
			}
			if _, duplicate := claimed[result.job.ID]; duplicate {
				t.Fatalf("job %s was claimed twice", result.job.ID)
			}
			claimed[result.job.ID] = result.job
		}
		if len(claimed) != count {
			t.Fatalf("unique claims = %d, want %d", len(claimed), count)
		}
		for _, job := range claimed {
			if _, err := repository.Complete(ctx, job.CurrentLease(), Completion{}); err != nil {
				t.Fatalf("complete concurrent job %s: %v", job.ID, err)
			}
		}
	})

	t.Run("outbox retry publication idempotency and dead letters", func(t *testing.T) {
		// The restart test committed exactly one pending completion event.
		event := claimEventEventually(t, ctx, repository, "publisher-a")
		if event.IdempotencyKey != key("restart-succeeded") {
			t.Fatalf("claimed completion event key = %q", event.IdempotencyKey)
		}
		retried, err := repository.FailEvent(ctx, event.CurrentLease(), Failure{
			Code: "subscriber_unavailable", Message: "fixture subscriber is unavailable", Retryable: true,
		})
		if err != nil || retried.State != OutboxPending {
			t.Fatalf("retryable FailEvent() = %+v, %v", retried, err)
		}
		event = claimEventEventually(t, ctx, repository, "publisher-b")
		heartbeat, err := repository.HeartbeatEvent(ctx, event.CurrentLease())
		if err != nil || heartbeat.State != OutboxLeased {
			t.Fatalf("HeartbeatEvent() = %+v, %v", heartbeat, err)
		}
		published, err := repository.PublishEvent(ctx, heartbeat.CurrentLease())
		if err != nil || published.State != OutboxPublished || published.PublishedAt == nil {
			t.Fatalf("PublishEvent() = %+v, %v", published, err)
		}
		if _, err := repository.PublishEvent(ctx, heartbeat.CurrentLease()); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale PublishEvent() error = %v", err)
		}

		input := NewEvent{
			Topic: "catalog.changed", AggregateType: "library", AggregateID: "fixture-library",
			Payload: json.RawMessage(`{"revision":1}`), IdempotencyKey: key("outbox-idempotent"),
		}
		first, created, err := repository.AppendEvent(ctx, input)
		if err != nil || !created {
			t.Fatalf("first AppendEvent() = %+v, %t, %v", first, created, err)
		}
		replay, created, err := repository.AppendEvent(ctx, input)
		if err != nil || created || replay.ID != first.ID {
			t.Fatalf("idempotent AppendEvent() = %+v, %t, %v", replay, created, err)
		}
		input.Payload = json.RawMessage(`{"revision":2}`)
		if _, _, err := repository.AppendEvent(ctx, input); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("conflicting AppendEvent() error = %v", err)
		}
		idempotentEvent := claimEventEventually(t, ctx, repository, "publisher-c")
		if idempotentEvent.ID != first.ID {
			t.Fatalf("claimed event ID = %d, want %d", idempotentEvent.ID, first.ID)
		}
		if _, err := repository.PublishEvent(ctx, idempotentEvent.CurrentLease()); err != nil {
			t.Fatalf("publish idempotent event: %v", err)
		}

		deadInput, _, err := repository.AppendEvent(ctx, NewEvent{
			Topic: "test.dead", AggregateType: "job", AggregateID: "fixture-dead",
			Payload: json.RawMessage(`{}`), IdempotencyKey: key("outbox-dead"), MaxAttempts: 1,
		})
		if err != nil {
			t.Fatalf("append dead-letter fixture: %v", err)
		}
		deadClaim := claimEventEventually(t, ctx, repository, "publisher-dead")
		if deadClaim.ID != deadInput.ID {
			t.Fatalf("dead event claim ID = %d, want %d", deadClaim.ID, deadInput.ID)
		}
		dead, err := repository.FailEvent(ctx, deadClaim.CurrentLease(), Failure{
			Code: "invalid_event", Message: "fixture event is permanently invalid", Retryable: false,
		})
		if err != nil || dead.State != OutboxDead || dead.DeadAt == nil {
			t.Fatalf("permanent FailEvent() = %+v, %v", dead, err)
		}
	})

	report := Inspect(ctx, pool)
	if !report.Healthy() || report.InconsistentJobAttempts != 0 {
		t.Fatalf("Inspect() = %+v", report)
	}
	if report.Status != "warning" || len(report.Warnings) == 0 {
		t.Fatalf("Inspect() should expose test dead letters: %+v", report)
	}
}

func claimJobEventually(t *testing.T, ctx context.Context, repository *Repository, queue, worker string) Job {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		job, ok, err := repository.Claim(ctx, queue, worker)
		if err != nil {
			t.Fatalf("Claim(%s) error = %v", queue, err)
		}
		if ok {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("Claim(%s) did not return work before deadline", queue)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func claimEventEventually(t *testing.T, ctx context.Context, repository *Repository, worker string) Event {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		event, ok, err := repository.ClaimEvent(ctx, worker)
		if err != nil {
			t.Fatalf("ClaimEvent() error = %v", err)
		}
		if ok {
			return event
		}
		if time.Now().After(deadline) {
			t.Fatal("ClaimEvent() did not return work before deadline")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
