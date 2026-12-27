package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const jobColumns = `
	job_id::text, queue, kind, payload, state, priority, idempotency_key,
	max_attempts, attempt_count, failure_count, available_at, lease_owner, lease_token::text,
	lease_expires_at, cancel_requested_at, progress, result, last_error_code,
	last_error_message, created_at, updated_at, started_at, finished_at
`

const claimCommitReconcileTimeout = 5 * time.Second

// Repository owns durable queue and outbox state in one PostgreSQL database.
type Repository struct {
	pool    *pgxpool.Pool
	options Options
}

// ClaimFence runs inside the same transaction as a durable claim, before the
// candidate query can observe or mutate a queued row.  It is deliberately a
// narrow callback instead of a dependency on a particular authority domain:
// queue users may bind their own transactional admission witness without
// coupling jobs to catalog, media, or authorization packages.
type ClaimFence func(context.Context, pgx.Tx) error

// New validates queue limits and returns a repository. Migrations must already
// be current before the repository is used.
func New(pool *pgxpool.Pool, options Options) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("jobs repository requires a database pool")
	}
	normalized, err := options.normalized()
	if err != nil {
		return nil, err
	}
	return &Repository{pool: pool, options: normalized}, nil
}

// Enqueue inserts a durable job or returns an identical job for an idempotent
// replay. Reusing a key for different immutable input is rejected.
func (repository *Repository) Enqueue(ctx context.Context, request EnqueueRequest) (EnqueueResult, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return EnqueueResult{}, fmt.Errorf("begin enqueue transaction: %w", err)
	}
	defer rollback(transaction)

	result, err := repository.EnqueueTx(ctx, transaction, request)
	if err != nil {
		return EnqueueResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return EnqueueResult{}, fmt.Errorf("commit enqueue transaction: %w", err)
	}
	return result, nil
}

// EnqueueTx permits a catalog mutation and its job creation to commit
// atomically in a caller-owned PostgreSQL transaction.
func (repository *Repository) EnqueueTx(ctx context.Context, transaction pgx.Tx, request EnqueueRequest) (EnqueueResult, error) {
	request, err := normalizeEnqueue(request)
	if err != nil {
		return EnqueueResult{}, err
	}

	var idempotencyKey any
	if request.IdempotencyKey != "" {
		idempotencyKey = request.IdempotencyKey
	}
	var availableAt any
	if !request.AvailableAt.IsZero() {
		availableAt = request.AvailableAt.UTC()
	}

	job, err := scanJob(transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (
			queue, kind, payload, priority, idempotency_key, max_attempts, available_at
		)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6, COALESCE($7, clock_timestamp()))
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING `+jobColumns,
		request.Queue,
		request.Kind,
		[]byte(request.Payload),
		request.Priority,
		idempotencyKey,
		request.MaxAttempts,
		availableAt,
	))
	if err == nil {
		return EnqueueResult{Job: job, Created: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return EnqueueResult{}, fmt.Errorf("insert durable job: %w", err)
	}
	if request.IdempotencyKey == "" {
		return EnqueueResult{}, fmt.Errorf("insert durable job returned no row")
	}

	existing, err := scanJob(transaction.QueryRow(ctx, `
		SELECT `+jobColumns+`
		FROM carlina.jobs
		WHERE idempotency_key = $1
	`, request.IdempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return EnqueueResult{}, fmt.Errorf("idempotent durable job disappeared")
	}
	if err != nil {
		return EnqueueResult{}, fmt.Errorf("read idempotent durable job: %w", err)
	}
	existingPayload, normalizeErr := normalizeJSON(existing.Payload, maxPayloadBytes)
	if normalizeErr != nil {
		return EnqueueResult{}, fmt.Errorf("normalize stored idempotent job payload: %w", normalizeErr)
	}
	if existing.Queue != request.Queue || existing.Kind != request.Kind ||
		existing.Priority != request.Priority || existing.MaxAttempts != request.MaxAttempts ||
		string(existingPayload) != string(request.Payload) {
		return EnqueueResult{}, ErrIdempotencyConflict
	}
	return EnqueueResult{Job: existing, Created: false}, nil
}

// Get returns a durable job by ID.
func (repository *Repository) Get(ctx context.Context, jobID string) (Job, error) {
	if !validUUID(jobID) {
		return Job{}, ErrNotFound
	}
	job, err := scanJob(repository.pool.QueryRow(ctx, `
		SELECT `+jobColumns+` FROM carlina.jobs WHERE job_id = $1::uuid
	`, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("read durable job: %w", err)
	}
	return job, nil
}

// Claim recovers expired work in the requested queue, then atomically claims
// the highest-priority available row using SKIP LOCKED. The bool is false when
// no work is currently available.
func (repository *Repository) Claim(ctx context.Context, queue, workerID string) (Job, bool, error) {
	return repository.ClaimWithFence(ctx, queue, workerID, nil)
}

// ClaimWithFence has Claim's exact lease and recovery semantics, but calls
// fence in its claim transaction before it selects a candidate. A fence error
// rolls the transaction back, so it cannot leave a recovered or claimed row
// behind.
func (repository *Repository) ClaimWithFence(ctx context.Context, queue, workerID string, fence ClaimFence) (Job, bool, error) {
	return repository.claim(ctx, queue, "", "", workerID, fence)
}

// ClaimQueueTx claims the next eligible job in queue using the caller-owned
// transaction. Callers must perform domain authorization and admission fences
// before calling this method, then commit the job lease and its domain receipt
// atomically. The transaction is never begun, committed, or rolled back here.
// An uncertain caller commit cannot be reconciled by this method; recovery must
// use the domain receipt.
func (repository *Repository) ClaimQueueTx(ctx context.Context, transaction pgx.Tx, queue, workerID string) (Job, bool, error) {
	if err := validateIdentifier("queue", queue); err != nil {
		return Job{}, false, err
	}
	workerID, err := validateWorkerID(workerID)
	if err != nil {
		return Job{}, false, err
	}
	if transaction == nil {
		return Job{}, false, fmt.Errorf("claim requires a caller-owned transaction")
	}
	return repository.claimNextTx(ctx, transaction, queue, "", "", workerID)
}

// ClaimKind recovers expired work in the requested queue, then atomically
// claims the highest-priority available row of one kind using SKIP LOCKED.
// The bool is false when no matching work is currently available. It keeps
// the same lease and attempt semantics as Claim, while allowing workers to
// reserve capacity for latency-sensitive work without taking unrelated jobs.
func (repository *Repository) ClaimKind(ctx context.Context, queue, kind, workerID string) (Job, bool, error) {
	return repository.ClaimKindWithFence(ctx, queue, kind, workerID, nil)
}

// ClaimKindWithFence has ClaimKind's exact lease and recovery semantics while
// admitting a caller-owned transactional fence before it selects a candidate.
func (repository *Repository) ClaimKindWithFence(ctx context.Context, queue, kind, workerID string, fence ClaimFence) (Job, bool, error) {
	if err := validateIdentifier("kind", kind); err != nil {
		return Job{}, false, err
	}
	return repository.claim(ctx, queue, kind, "", workerID, fence)
}

// ClaimExcludingKindWithFence has Claim's exact priority, lease, recovery, and
// transactional-fence semantics while excluding one kind. It lets a worker
// give a reserved kind its own lane without allowing that kind's global
// priority to starve the remaining work classes.
func (repository *Repository) ClaimExcludingKindWithFence(ctx context.Context, queue, excludedKind, workerID string, fence ClaimFence) (Job, bool, error) {
	if err := validateIdentifier("kind", excludedKind); err != nil {
		return Job{}, false, err
	}
	return repository.claim(ctx, queue, "", excludedKind, workerID, fence)
}

func (repository *Repository) claim(ctx context.Context, queue, kind, excludedKind, workerID string, fence ClaimFence) (Job, bool, error) {
	if err := validateIdentifier("queue", queue); err != nil {
		return Job{}, false, err
	}
	workerID, err := validateWorkerID(workerID)
	if err != nil {
		return Job{}, false, err
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, false, fmt.Errorf("begin claim transaction: %w", err)
	}
	defer rollback(transaction)
	if fence != nil {
		if err := fence(ctx, transaction); err != nil {
			return Job{}, false, err
		}
	}

	job, found, err := repository.claimNextTx(ctx, transaction, queue, kind, excludedKind, workerID)
	if err != nil {
		return Job{}, false, err
	}
	if !found {
		if err := transaction.Commit(ctx); err != nil {
			return Job{}, false, fmt.Errorf("commit empty claim transaction: %w", err)
		}
		return Job{}, false, nil
	}
	return repository.commitClaim(ctx, transaction, job)
}

func (repository *Repository) claimNextTx(ctx context.Context, transaction pgx.Tx, queue, kind, excludedKind, workerID string) (Job, bool, error) {
	if _, err := repository.reapExpiredJobsTx(ctx, transaction, queue, repository.options.ReapLimit); err != nil {
		return Job{}, false, err
	}
	var kindFilter any
	if kind != "" {
		kindFilter = kind
	}
	var excludedKindFilter any
	if excludedKind != "" {
		excludedKindFilter = excludedKind
	}

	job, err := scanJob(transaction.QueryRow(ctx, `
		WITH candidate AS (
			SELECT job_id
			FROM carlina.jobs
			WHERE queue = $1
			  AND ($2::text IS NULL OR kind = $2)
			  AND ($3::text IS NULL OR kind <> $3)
			  AND state = 'queued'
			  AND available_at <= clock_timestamp()
			  AND failure_count < max_attempts
			ORDER BY priority DESC, available_at, created_at, job_id
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE carlina.jobs AS job
		SET state = 'running',
			attempt_count = job.attempt_count + 1,
			lease_owner = $4,
			lease_token = gen_random_uuid(),
			lease_expires_at = clock_timestamp() + ($5::bigint * interval '1 millisecond'),
			started_at = COALESCE(job.started_at, clock_timestamp()),
			updated_at = clock_timestamp()
		FROM candidate
		WHERE job.job_id = candidate.job_id
		RETURNING `+qualifiedJobColumns("job"),
		queue,
		kindFilter,
		excludedKindFilter,
		workerID,
		repository.options.LeaseDuration.Milliseconds(),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("claim durable job: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.job_attempts (
			job_id, attempt_number, worker_id, lease_token
		)
		VALUES ($1::uuid, $2, $3, $4::uuid)
	`, job.ID, job.AttemptCount, workerID, job.LeaseToken); err != nil {
		return Job{}, false, fmt.Errorf("record job attempt: %w", err)
	}
	return job, true, nil
}

func (repository *Repository) commitClaim(ctx context.Context, transaction pgx.Tx, job Job) (Job, bool, error) {
	commitErr := transaction.Commit(ctx)
	if commitErr == nil {
		return job, true, nil
	}
	reconciliationContext, cancel := context.WithTimeout(context.Background(), claimCommitReconcileTimeout)
	defer cancel()

	reconciliation, err := repository.pool.Begin(reconciliationContext)
	if err != nil {
		return Job{}, false, fmt.Errorf("reconcile claim commit: begin transaction: %w", err)
	}
	defer rollback(reconciliation)

	var locked bool
	if err := reconciliation.QueryRow(reconciliationContext, `
			SELECT TRUE
			FROM carlina.jobs
			WHERE job_id = $1::uuid
			FOR UPDATE
		`, job.ID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Job{}, false, fmt.Errorf("commit claim transaction: %w", commitErr)
		}
		return Job{}, false, fmt.Errorf("reconcile claim commit: lock job row: %w", err)
	}

	current, err := scanJob(reconciliation.QueryRow(reconciliationContext, `
			SELECT `+jobColumns+`
			FROM carlina.jobs
			WHERE job_id = $1::uuid
			  AND state = 'running'
			  AND lease_owner = $2
			  AND lease_token = $3::uuid
			  AND attempt_count = $4
			  AND lease_expires_at > clock_timestamp()
		`, job.ID, job.LeaseOwner, job.LeaseToken, job.AttemptCount))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Job{}, false, fmt.Errorf("commit claim transaction: %w", commitErr)
		}
		return Job{}, false, fmt.Errorf("reconcile claim commit: read job lease: %w", err)
	}
	return current, true, nil
}

// Heartbeat extends a live lease and optionally replaces its bounded progress
// object. The returned job exposes a pending cancellation request.
func (repository *Repository) Heartbeat(ctx context.Context, lease Lease, progress json.RawMessage) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	defer rollback(transaction)

	job, err := repository.HeartbeatTx(ctx, transaction, lease, progress)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit heartbeat transaction: %w", err)
	}
	return job, nil
}

// HeartbeatTx fences and extends a live lease, updates its bounded progress,
// and records the attempt heartbeat in a caller-owned PostgreSQL transaction.
// The returned job exposes a pending cancellation request without cancelling
// the lease, so callers can roll back their domain mutation and acknowledge it.
func (repository *Repository) HeartbeatTx(ctx context.Context, transaction pgx.Tx, lease Lease, progress json.RawMessage) (Job, error) {
	progress, err := normalizeProgress(progress)
	if err != nil {
		return Job{}, fmt.Errorf("job progress: %w", err)
	}
	if _, err := repository.lockLiveLease(ctx, transaction, lease); err != nil {
		return Job{}, err
	}
	var progressValue any
	if progress != nil {
		progressValue = []byte(progress)
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET lease_expires_at = clock_timestamp() + ($4::bigint * interval '1 millisecond'),
			progress = COALESCE($5::jsonb, progress),
			updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		lease.JobID,
		lease.WorkerID,
		lease.Token,
		repository.options.LeaseDuration.Milliseconds(),
		progressValue,
	))
	if err != nil {
		return Job{}, fmt.Errorf("extend job lease: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.job_attempts
		SET last_heartbeat_at = clock_timestamp()
		WHERE job_id = $1::uuid AND attempt_number = $2 AND lease_token = $3::uuid
	`, job.ID, job.AttemptCount, job.LeaseToken)
	if err != nil {
		return Job{}, fmt.Errorf("record job heartbeat: %w", err)
	}
	if command.RowsAffected() != 1 {
		return Job{}, fmt.Errorf("record job heartbeat: expected one attempt, updated %d", command.RowsAffected())
	}
	return job, nil
}

// Complete commits only queue state and outbox events. Use CompleteTx inside a
// caller-owned transaction when a domain effect must be atomic with success.
func (repository *Repository) Complete(ctx context.Context, lease Lease, completion Completion) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin completion transaction: %w", err)
	}
	defer rollback(transaction)

	job, err := repository.CompleteTx(ctx, transaction, lease, completion)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit completion transaction: %w", err)
	}
	return job, nil
}

// CompleteTx fences success, closes the current attempt, and appends events in
// the caller's transaction. A concurrent cancellation causes the transaction
// to fail before any success state can commit.
func (repository *Repository) CompleteTx(ctx context.Context, transaction pgx.Tx, lease Lease, completion Completion) (Job, error) {
	result, err := normalizeResult(completion.Result)
	if err != nil {
		return Job{}, fmt.Errorf("job result: %w", err)
	}
	locked, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if locked.CancelRequestedAt != nil {
		return Job{}, ErrCancellationRequested
	}
	if err := finishAttempt(ctx, transaction, locked, "succeeded", Failure{}); err != nil {
		return Job{}, err
	}
	var resultValue any
	if result != nil {
		resultValue = []byte(result)
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'succeeded', result = $4::jsonb,
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			last_error_code = NULL, last_error_message = NULL,
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		lease.JobID, lease.WorkerID, lease.Token, resultValue,
	))
	if err != nil {
		return Job{}, fmt.Errorf("complete durable job: %w", err)
	}
	for _, event := range completion.Events {
		if _, _, err := repository.AppendEventTx(ctx, transaction, event); err != nil {
			return Job{}, fmt.Errorf("append completion event: %w", err)
		}
	}
	return job, nil
}

// Fail records a classified attempt failure. Retryable work is rescheduled
// with bounded exponential delay until MaxAttempts, after which it is dead.
func (repository *Repository) Fail(ctx context.Context, lease Lease, failure Failure) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin failure transaction: %w", err)
	}
	defer rollback(transaction)

	job, err := repository.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit failure transaction: %w", err)
	}
	return job, nil
}

// FailTx is the caller-owned transaction form of Fail.
func (repository *Repository) FailTx(ctx context.Context, transaction pgx.Tx, lease Lease, failure Failure) (Job, error) {
	failure, err := normalizeFailure(failure)
	if err != nil {
		return Job{}, err
	}
	locked, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if locked.CancelRequestedAt != nil {
		return repository.cancelLockedJob(ctx, transaction, locked)
	}

	nextFailureCount := locked.FailureCount
	if nextFailureCount < locked.MaxAttempts {
		nextFailureCount++
	}
	willRetry := failure.Retryable && nextFailureCount < locked.MaxAttempts
	attemptStatus := "failed"
	if willRetry {
		attemptStatus = "retryable"
	}
	if err := finishAttempt(ctx, transaction, locked, attemptStatus, failure); err != nil {
		return Job{}, err
	}
	if willRetry {
		delay := repository.options.RetryDelay(nextFailureCount)
		job, err := scanJob(transaction.QueryRow(ctx, `
			UPDATE carlina.jobs
			SET state = 'queued',
				failure_count = LEAST(failure_count + 1, max_attempts),
				available_at = clock_timestamp() + ($6::bigint * interval '1 millisecond'),
				lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
				last_error_code = $4, last_error_message = NULLIF($5, ''),
				updated_at = clock_timestamp()
			WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
			RETURNING `+jobColumns,
			lease.JobID, lease.WorkerID, lease.Token,
			failure.Code, failure.Message, delay.Milliseconds(),
		))
		if err != nil {
			return Job{}, fmt.Errorf("reschedule durable job: %w", err)
		}
		return job, nil
	}

	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'dead',
			failure_count = LEAST(failure_count + 1, max_attempts),
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			last_error_code = $4, last_error_message = NULLIF($5, ''),
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		lease.JobID, lease.WorkerID, lease.Token, failure.Code, failure.Message,
	))
	if err != nil {
		return Job{}, fmt.Errorf("dead-letter durable job: %w", err)
	}
	return job, nil
}

// Defer is the standalone transaction form of the neutral resource/dependency
// handoff. Waiting for capacity must not exhaust the attempt failure budget.
func (repository *Repository) Defer(ctx context.Context, lease Lease, reason Failure) (Job, error) {
	return repository.deferStandalone(ctx, lease, reason, 0)
}

// DeferFor returns a neutral resource/dependency handoff to the timed queue
// after the requested fixed delay. It does not consume the failure budget.
func (repository *Repository) DeferFor(ctx context.Context, lease Lease, reason Failure,
	delay time.Duration,
) (Job, error) {
	if err := validateDeferralDelay(delay); err != nil {
		return Job{}, err
	}
	return repository.deferStandalone(ctx, lease, reason, delay)
}

func (repository *Repository) deferStandalone(ctx context.Context, lease Lease, reason Failure,
	delay time.Duration,
) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin deferral transaction: %w", err)
	}
	defer rollback(transaction)
	job, err := repository.deferTx(ctx, transaction, lease, reason, delay)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit deferral transaction: %w", err)
	}
	return job, nil
}

// DeferTx closes a retryable attempt and returns the job to the timed queue
// without consuming its bounded failure budget. Actual work failures continue
// through FailTx. Repeated neutral handoffs back off by increasing attempt
// number and remain reclaimable even when MaxAttempts is one.
func (repository *Repository) DeferTx(ctx context.Context, transaction pgx.Tx, lease Lease,
	reason Failure,
) (Job, error) {
	return repository.deferTx(ctx, transaction, lease, reason, 0)
}

// DeferForTx defers a neutral handoff for a fixed delay inside a caller-owned
// transaction. A fixed delay must be between 1ms and 24h, inclusive.
func (repository *Repository) DeferForTx(ctx context.Context, transaction pgx.Tx, lease Lease,
	reason Failure, delay time.Duration,
) (Job, error) {
	if err := validateDeferralDelay(delay); err != nil {
		return Job{}, err
	}
	return repository.deferTx(ctx, transaction, lease, reason, delay)
}

func validateDeferralDelay(delay time.Duration) error {
	if delay < time.Millisecond || delay > 24*time.Hour {
		return fmt.Errorf("fixed deferral delay must be between 1ms and 24h")
	}
	return nil
}

// A zero delay is private to this transition helper and selects the existing
// attempt-based backoff used by Defer and DeferTx.
func (repository *Repository) deferTx(ctx context.Context, transaction pgx.Tx, lease Lease,
	reason Failure, delay time.Duration,
) (Job, error) {
	reason, err := normalizeFailure(reason)
	if err != nil {
		return Job{}, err
	}
	if !reason.Retryable {
		return Job{}, fmt.Errorf("deferred job reason must be retryable")
	}
	locked, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if locked.CancelRequestedAt != nil {
		return Job{}, ErrCancellationRequested
	}
	if err := finishAttempt(ctx, transaction, locked, "retryable", reason); err != nil {
		return Job{}, err
	}
	delayAttempt := locked.AttemptCount
	var delayMicroseconds int64
	if delay == 0 {
		if delayAttempt > 32767 {
			delayAttempt = 32767
		}
		delay = repository.options.RetryDelay(int16(delayAttempt))
		// Keep Defer and DeferTx's existing millisecond truncation exactly.
		delayMicroseconds = delay.Milliseconds() * int64(time.Millisecond/time.Microsecond)
	} else {
		delayMicroseconds = delay.Microseconds()
		if delay%time.Microsecond != 0 {
			delayMicroseconds++
		}
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'queued',
			available_at = clock_timestamp() + ($6::bigint * interval '1 microsecond'),
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			last_error_code = $4, last_error_message = NULLIF($5, ''),
			updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		lease.JobID, lease.WorkerID, lease.Token,
		reason.Code, reason.Message, delayMicroseconds,
	))
	if err != nil {
		return Job{}, fmt.Errorf("defer durable job: %w", err)
	}
	return job, nil
}

// ContinueTx is a neutral, immediate bounded-work handoff. Unlike DeferTx it
// does not apply failure backoff or consume failure budget; callers must have
// completed one durable bounded unit before using it.
func (repository *Repository) ContinueTx(ctx context.Context, transaction pgx.Tx, lease Lease, reason Failure) (Job, error) {
	reason, err := normalizeFailure(reason)
	if err != nil {
		return Job{}, err
	}
	if !reason.Retryable {
		return Job{}, fmt.Errorf("continuation reason must be retryable")
	}
	locked, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if locked.CancelRequestedAt != nil {
		return Job{}, ErrCancellationRequested
	}
	if err := finishAttempt(ctx, transaction, locked, "retryable", reason); err != nil {
		return Job{}, err
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state='queued',available_at=clock_timestamp(),lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,
			last_error_code=$4,last_error_message=NULLIF($5,''),updated_at=clock_timestamp()
		WHERE job_id=$1::uuid AND lease_owner=$2 AND lease_token=$3::uuid
		RETURNING `+jobColumns, lease.JobID, lease.WorkerID, lease.Token, reason.Code, reason.Message))
	if err != nil {
		return Job{}, fmt.Errorf("continue durable job: %w", err)
	}
	return job, nil
}

// WaitTx closes the current attempt without consuming failure retries and
// parks the job until a domain event explicitly makes its dependency ready.
// The caller must change its corresponding domain-work row in the same
// transaction. Waiting jobs remain cancellable and are never claimable.
func (repository *Repository) WaitTx(ctx context.Context, transaction pgx.Tx, lease Lease, reason Failure) (Job, error) {
	reason, err := normalizeFailure(reason)
	if err != nil {
		return Job{}, err
	}
	locked, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if locked.CancelRequestedAt != nil {
		return Job{}, ErrCancellationRequested
	}
	if err := finishAttempt(ctx, transaction, locked, "waiting", reason); err != nil {
		return Job{}, err
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'waiting',
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			last_error_code = $4, last_error_message = NULLIF($5, ''),
			updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		lease.JobID, lease.WorkerID, lease.Token, reason.Code, reason.Message,
	))
	if err != nil {
		return Job{}, fmt.Errorf("park durable job for dependency: %w", err)
	}
	return job, nil
}

// RequestCancellation immediately cancels queued or dependency-waiting work
// and marks running work for cooperative cancellation. Terminal requests are
// idempotent.
func (repository *Repository) RequestCancellation(ctx context.Context, jobID string) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin cancellation transaction: %w", err)
	}
	defer rollback(transaction)

	job, err := repository.RequestCancellationTx(ctx, transaction, jobID)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit cancellation transaction: %w", err)
	}
	return job, nil
}

// RequestCancellationTx is the transaction-scoped form used by domain
// aggregates that must lock their own state before the durable job.
func (repository *Repository) RequestCancellationTx(ctx context.Context, transaction pgx.Tx, jobID string) (Job, error) {
	job, err := repository.lockJob(ctx, transaction, jobID)
	if err != nil {
		return Job{}, err
	}
	switch job.State {
	case StateQueued, StateWaiting:
		job, err = scanJob(transaction.QueryRow(ctx, `
			UPDATE carlina.jobs
			SET state = 'cancelled', cancel_requested_at = clock_timestamp(),
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE job_id = $1::uuid
			RETURNING `+jobColumns,
			job.ID,
		))
	case StateRunning:
		job, err = scanJob(transaction.QueryRow(ctx, `
			UPDATE carlina.jobs
			SET cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()),
				updated_at = clock_timestamp()
			WHERE job_id = $1::uuid
			RETURNING `+jobColumns,
			job.ID,
		))
	case StateSucceeded, StateCancelled, StateDead:
		// Terminal cancellation is deliberately idempotent.
	default:
		return Job{}, fmt.Errorf("unknown durable job state %q", job.State)
	}
	if err != nil {
		return Job{}, fmt.Errorf("request job cancellation: %w", err)
	}
	return job, nil
}

// AcknowledgeCancellation lets the current lease owner finish cleanup and
// transition a cancellation-requested running job to cancelled.
func (repository *Repository) AcknowledgeCancellation(ctx context.Context, lease Lease) (Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin cancellation acknowledgement: %w", err)
	}
	defer rollback(transaction)

	job, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	if job.CancelRequestedAt == nil {
		return Job{}, ErrCancellationNotRequested
	}
	job, err = repository.cancelLockedJob(ctx, transaction, job)
	if err != nil {
		return Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit cancellation acknowledgement: %w", err)
	}
	return job, nil
}

// ReapExpiredJobs recovers abandoned running jobs across all queues. Claim
// also invokes the same bounded recovery for its own queue.
func (repository *Repository) ReapExpiredJobs(ctx context.Context) (int, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin job lease recovery: %w", err)
	}
	defer rollback(transaction)

	count, err := repository.reapExpiredJobsTx(ctx, transaction, "", repository.options.ReapLimit)
	if err != nil {
		return 0, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit job lease recovery: %w", err)
	}
	return count, nil
}

func (repository *Repository) reapExpiredJobsTx(ctx context.Context, transaction pgx.Tx, queue string, limit int) (int, error) {
	rows, err := transaction.Query(ctx, `
		SELECT `+jobColumns+`
		FROM carlina.jobs
		WHERE state = 'running'
		  AND lease_expires_at <= clock_timestamp()
		  AND ($1::text = '' OR queue = $1)
		  AND NOT EXISTS(
			SELECT 1
			FROM carlina.domain_recovered_job_kinds recovered
			WHERE recovered.queue=carlina.jobs.queue AND recovered.kind=carlina.jobs.kind
		  )
		ORDER BY lease_expires_at, job_id
		FOR UPDATE SKIP LOCKED
		LIMIT $2
	`, queue, limit)
	if err != nil {
		return 0, fmt.Errorf("select expired job leases: %w", err)
	}
	expired := make([]Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired job lease: %w", scanErr)
		}
		expired = append(expired, job)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired job leases: %w", err)
	}
	rows.Close()

	for _, job := range expired {
		attemptStatus := "lease_expired"
		failure := Failure{Code: "lease_expired", Message: "worker lease expired before a terminal acknowledgement"}
		if job.CancelRequestedAt != nil {
			attemptStatus = "cancelled"
			failure = Failure{}
		}
		if err := finishAttempt(ctx, transaction, job, attemptStatus, failure); err != nil {
			return 0, err
		}

		var updateErr error
		switch {
		case job.CancelRequestedAt != nil:
			_, updateErr = transaction.Exec(ctx, `
				UPDATE carlina.jobs
				SET state = 'cancelled',
					lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE job_id = $1::uuid
			`, job.ID)
		case job.FailureCount < job.MaxAttempts-1:
			nextFailureCount := job.FailureCount + 1
			delay := repository.options.RetryDelay(nextFailureCount)
			_, updateErr = transaction.Exec(ctx, `
				UPDATE carlina.jobs
				SET state = 'queued',
					failure_count = failure_count + 1,
					available_at = clock_timestamp() + ($2::bigint * interval '1 millisecond'),
					lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
					cancel_requested_at = NULL,
					last_error_code = 'lease_expired',
					last_error_message = 'worker lease expired before a terminal acknowledgement',
					updated_at = clock_timestamp()
				WHERE job_id = $1::uuid
			`, job.ID, delay.Milliseconds())
		default:
			_, updateErr = transaction.Exec(ctx, `
			UPDATE carlina.jobs
				SET state = 'dead',
					failure_count = LEAST(failure_count + 1, max_attempts),
					lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
					last_error_code = 'lease_expired',
					last_error_message = 'worker lease expired before a terminal acknowledgement',
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE job_id = $1::uuid
			`, job.ID)
		}
		if updateErr != nil {
			return 0, fmt.Errorf("recover expired job %s: %w", job.ID, updateErr)
		}
	}
	return len(expired), nil
}

// ListExpiredDomainRecoveryJobs returns an unlocked bounded snapshot of a
// registered domain-recovered kind. Its owner must follow that recovery path's
// transaction lock order before publishing domain effects;
// RecoverExpiredDomainJobTx locks and revalidates the exact durable job.
// Keeping the jobs package ignorant of domain tables avoids a queue-to-domain
// import dependency.
func (repository *Repository) ListExpiredDomainRecoveryJobs(ctx context.Context, queue, kind string, limit int) ([]Job, error) {
	if err := validateIdentifier("queue", queue); err != nil {
		return nil, err
	}
	if err := validateIdentifier("kind", kind); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("domain recovery limit must be between 1 and 1000")
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT `+jobColumns+`
		FROM carlina.jobs job
		WHERE job.queue=$1 AND job.kind=$2
		  AND job.state='running'
		  AND job.lease_expires_at<=clock_timestamp()
		  AND EXISTS(
			SELECT 1 FROM carlina.domain_recovered_job_kinds recovered
			WHERE recovered.queue=job.queue AND recovered.kind=job.kind
		  )
		ORDER BY job.lease_expires_at,job.job_id
		LIMIT $3
	`, queue, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("list expired domain-recovered jobs: %w", err)
	}
	defer rows.Close()
	jobs := make([]Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan expired domain-recovered job: %w", scanErr)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired domain-recovered jobs: %w", err)
	}
	return jobs, nil
}

// RecoverExpiredDomainJobTx finishes one exact expired lease in the caller's
// transaction.  The caller is responsible for any domain publication before
// commit when the returned state is terminal.  A changed, renewed, foreign, or
// otherwise non-expired job returns ErrLeaseLost and has no effect.
func (repository *Repository) RecoverExpiredDomainJobTx(ctx context.Context, transaction pgx.Tx, jobID, queue, kind, idempotencyKey string, failure Failure) (Job, error) {
	if !validUUID(jobID) || validateIdentifier("queue", queue) != nil || validateIdentifier("kind", kind) != nil {
		return Job{}, ErrNotFound
	}
	failure, err := normalizeFailure(failure)
	if err != nil {
		return Job{}, err
	}
	locked, err := repository.lockJob(ctx, transaction, jobID)
	if err != nil {
		return Job{}, err
	}
	var now time.Time
	if err = transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return Job{}, fmt.Errorf("read database clock: %w", err)
	}
	if locked.Queue != queue || locked.Kind != kind || locked.IdempotencyKey != idempotencyKey || locked.State != StateRunning || locked.LeaseExpiresAt == nil || locked.LeaseExpiresAt.After(now) {
		return Job{}, ErrLeaseLost
	}
	if locked.CancelRequestedAt != nil {
		return repository.cancelLockedJob(ctx, transaction, locked)
	}

	nextFailureCount := locked.FailureCount
	if nextFailureCount < locked.MaxAttempts {
		nextFailureCount++
	}
	willRetry := failure.Retryable && nextFailureCount < locked.MaxAttempts
	attemptStatus := "lease_expired"
	if !willRetry {
		attemptStatus = "failed"
	}
	if err = finishAttempt(ctx, transaction, locked, attemptStatus, failure); err != nil {
		return Job{}, err
	}
	if willRetry {
		delay := repository.options.RetryDelay(nextFailureCount)
		job, updateErr := scanJob(transaction.QueryRow(ctx, `
			UPDATE carlina.jobs
			SET state='queued', failure_count=LEAST(failure_count+1,max_attempts),
				available_at=clock_timestamp()+($4::bigint * interval '1 millisecond'),
				lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,cancel_requested_at=NULL,
				last_error_code=$2,last_error_message=NULLIF($3,''),updated_at=clock_timestamp()
			WHERE job_id=$1::uuid
			RETURNING `+jobColumns,
			locked.ID, failure.Code, failure.Message, delay.Milliseconds(),
		))
		if updateErr != nil {
			return Job{}, fmt.Errorf("reschedule expired domain-recovered job: %w", updateErr)
		}
		return job, nil
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state='dead', failure_count=LEAST(failure_count+1,max_attempts),
			lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,
			last_error_code=$2,last_error_message=NULLIF($3,''),
			finished_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE job_id=$1::uuid
		RETURNING `+jobColumns,
		locked.ID, failure.Code, failure.Message,
	))
	if err != nil {
		return Job{}, fmt.Errorf("dead-letter expired domain-recovered job: %w", err)
	}
	return job, nil
}

// LockExpiredDomainJobTx acquires the exact expired domain lease before its
// owner locks domain rows. It establishes the canonical job→domain lock order;
// RecoverExpiredDomainJobTx revalidates it again immediately before terminal
// publication so a renewed/cancelled lease cannot be recovered stale.
func (repository *Repository) LockExpiredDomainJobTx(ctx context.Context, transaction pgx.Tx, jobID, queue, kind, idempotencyKey string) (Job, error) {
	if !validUUID(jobID) || validateIdentifier("queue", queue) != nil || validateIdentifier("kind", kind) != nil {
		return Job{}, ErrNotFound
	}
	locked, err := repository.lockJob(ctx, transaction, jobID)
	if err != nil {
		return Job{}, err
	}
	var now time.Time
	if err = transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return Job{}, fmt.Errorf("read database clock: %w", err)
	}
	if locked.Queue != queue || locked.Kind != kind || locked.IdempotencyKey != idempotencyKey || locked.State != StateRunning || locked.LeaseExpiresAt == nil || locked.LeaseExpiresAt.After(now) {
		return Job{}, ErrLeaseLost
	}
	return locked, nil
}

func (repository *Repository) cancelLockedJob(ctx context.Context, transaction pgx.Tx, job Job) (Job, error) {
	if err := finishAttempt(ctx, transaction, job, "cancelled", Failure{}); err != nil {
		return Job{}, err
	}
	cancelled, err := scanJob(transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'cancelled',
			cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()),
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+jobColumns,
		job.ID, job.LeaseOwner, job.LeaseToken,
	))
	if err != nil {
		return Job{}, fmt.Errorf("cancel running job: %w", err)
	}
	return cancelled, nil
}

// LockLiveLeaseTx validates and locks one live lease in a caller-owned
// transaction without extending it. Domain publication must take the job lock
// before locking linked revision rows to preserve the job-before-revision
// order.
func (repository *Repository) LockLiveLeaseTx(ctx context.Context, transaction pgx.Tx, lease Lease) (Job, error) {
	return repository.lockLiveLease(ctx, transaction, lease)
}

func (repository *Repository) lockLiveLease(ctx context.Context, transaction pgx.Tx, lease Lease) (Job, error) {
	workerID, err := validateWorkerID(lease.WorkerID)
	if err != nil || !validUUID(lease.JobID) || !validUUID(lease.Token) {
		return Job{}, ErrLeaseLost
	}
	lease.WorkerID = workerID
	job, err := repository.lockJob(ctx, transaction, lease.JobID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Job{}, ErrLeaseLost
		}
		return Job{}, err
	}
	var databaseNow time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		return Job{}, fmt.Errorf("read database clock: %w", err)
	}
	if job.State != StateRunning || job.LeaseOwner != lease.WorkerID || job.LeaseToken != lease.Token ||
		job.LeaseExpiresAt == nil || !job.LeaseExpiresAt.After(databaseNow) {
		return Job{}, ErrLeaseLost
	}
	return job, nil
}

func (repository *Repository) lockJob(ctx context.Context, transaction pgx.Tx, jobID string) (Job, error) {
	if !validUUID(jobID) {
		return Job{}, ErrNotFound
	}
	job, err := scanJob(transaction.QueryRow(ctx, `
		SELECT `+jobColumns+`
		FROM carlina.jobs
		WHERE job_id = $1::uuid
		FOR UPDATE
	`, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("lock durable job: %w", err)
	}
	return job, nil
}

func finishAttempt(ctx context.Context, transaction pgx.Tx, job Job, status string, failure Failure) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.job_attempts
		SET status = $4, finished_at = clock_timestamp(),
			last_heartbeat_at = clock_timestamp(),
			error_code = NULLIF($5, ''), error_message = NULLIF($6, '')
		WHERE job_id = $1::uuid AND attempt_number = $2 AND lease_token = $3::uuid
		  AND status = 'running'
	`, job.ID, job.AttemptCount, job.LeaseToken, status, failure.Code, failure.Message)
	if err != nil {
		return fmt.Errorf("finish job attempt: %w", err)
	}
	if command.RowsAffected() != 1 {
		return fmt.Errorf("finish job attempt: expected one running attempt, updated %d", command.RowsAffected())
	}
	return nil
}

type scanner interface {
	Scan(...any) error
}

func scanJob(row scanner) (Job, error) {
	var job Job
	var state string
	var payload []byte
	var progress []byte
	var result []byte
	var idempotencyKey sql.NullString
	var leaseOwner sql.NullString
	var leaseToken sql.NullString
	var leaseExpiresAt sql.NullTime
	var cancelRequestedAt sql.NullTime
	var lastErrorCode sql.NullString
	var lastErrorMessage sql.NullString
	var startedAt sql.NullTime
	var finishedAt sql.NullTime

	err := row.Scan(
		&job.ID,
		&job.Queue,
		&job.Kind,
		&payload,
		&state,
		&job.Priority,
		&idempotencyKey,
		&job.MaxAttempts,
		&job.AttemptCount,
		&job.FailureCount,
		&job.AvailableAt,
		&leaseOwner,
		&leaseToken,
		&leaseExpiresAt,
		&cancelRequestedAt,
		&progress,
		&result,
		&lastErrorCode,
		&lastErrorMessage,
		&job.CreatedAt,
		&job.UpdatedAt,
		&startedAt,
		&finishedAt,
	)
	if err != nil {
		return Job{}, err
	}
	job.State = State(state)
	job.Payload = json.RawMessage(payload)
	job.Progress = json.RawMessage(progress)
	job.Result = json.RawMessage(result)
	job.IdempotencyKey = nullableString(idempotencyKey)
	job.LeaseOwner = nullableString(leaseOwner)
	job.LeaseToken = nullableString(leaseToken)
	job.LeaseExpiresAt = nullableTime(leaseExpiresAt)
	job.CancelRequestedAt = nullableTime(cancelRequestedAt)
	job.LastErrorCode = nullableString(lastErrorCode)
	job.LastErrorMessage = nullableString(lastErrorMessage)
	job.StartedAt = nullableTime(startedAt)
	job.FinishedAt = nullableTime(finishedAt)
	return job, nil
}

func qualifiedJobColumns(alias string) string {
	return `
		` + alias + `.job_id::text, ` + alias + `.queue, ` + alias + `.kind,
		` + alias + `.payload, ` + alias + `.state, ` + alias + `.priority,
		` + alias + `.idempotency_key, ` + alias + `.max_attempts,
		` + alias + `.attempt_count, ` + alias + `.failure_count, ` + alias + `.available_at,
		` + alias + `.lease_owner, ` + alias + `.lease_token::text,
		` + alias + `.lease_expires_at, ` + alias + `.cancel_requested_at,
		` + alias + `.progress, ` + alias + `.result, ` + alias + `.last_error_code,
		` + alias + `.last_error_message, ` + alias + `.created_at,
		` + alias + `.updated_at, ` + alias + `.started_at, ` + alias + `.finished_at
	`
}

func nullableString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}

func nullableTime(value sql.NullTime) *time.Time {
	if value.Valid {
		copy := value.Time
		return &copy
	}
	return nil
}

func rollback(transaction pgx.Tx) {
	rollbackContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(rollbackContext)
}
