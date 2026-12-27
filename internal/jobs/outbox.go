package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const eventColumns = `
	event_id, topic, aggregate_type, aggregate_id, payload, idempotency_key,
	state, max_attempts, attempt_count, available_at, lease_owner,
	lease_token::text, lease_expires_at, last_error_code, last_error_message,
	created_at, updated_at, published_at, dead_at
`

// AppendEvent stores a transactional outbox event in its own transaction.
func (repository *Repository) AppendEvent(ctx context.Context, input NewEvent) (Event, bool, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Event{}, false, fmt.Errorf("begin outbox append transaction: %w", err)
	}
	defer rollback(transaction)

	event, created, err := repository.AppendEventTx(ctx, transaction, input)
	if err != nil {
		return Event{}, false, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Event{}, false, fmt.Errorf("commit outbox append transaction: %w", err)
	}
	return event, created, nil
}

// AppendEventTx lets a domain mutation and its notification commit atomically.
func (repository *Repository) AppendEventTx(ctx context.Context, transaction pgx.Tx, input NewEvent) (Event, bool, error) {
	input, err := normalizeEvent(input)
	if err != nil {
		return Event{}, false, err
	}
	var idempotencyKey any
	if input.IdempotencyKey != "" {
		idempotencyKey = input.IdempotencyKey
	}
	var availableAt any
	if !input.AvailableAt.IsZero() {
		availableAt = input.AvailableAt.UTC()
	}

	event, err := scanEvent(transaction.QueryRow(ctx, `
		INSERT INTO carlina.outbox (
			topic, aggregate_type, aggregate_id, payload,
			idempotency_key, max_attempts, available_at
		)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, COALESCE($7, clock_timestamp()))
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING `+eventColumns,
		input.Topic,
		input.AggregateType,
		input.AggregateID,
		[]byte(input.Payload),
		idempotencyKey,
		input.MaxAttempts,
		availableAt,
	))
	if err == nil {
		return event, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Event{}, false, fmt.Errorf("append outbox event: %w", err)
	}
	if input.IdempotencyKey == "" {
		return Event{}, false, fmt.Errorf("append outbox event returned no row")
	}

	existing, err := scanEvent(transaction.QueryRow(ctx, `
		SELECT `+eventColumns+`
		FROM carlina.outbox
		WHERE idempotency_key = $1
	`, input.IdempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, false, fmt.Errorf("idempotent outbox event disappeared")
	}
	if err != nil {
		return Event{}, false, fmt.Errorf("read idempotent outbox event: %w", err)
	}
	existingPayload, normalizeErr := normalizeJSON(existing.Payload, maxPayloadBytes)
	if normalizeErr != nil {
		return Event{}, false, fmt.Errorf("normalize stored idempotent event payload: %w", normalizeErr)
	}
	if existing.Topic != input.Topic || existing.AggregateType != input.AggregateType ||
		existing.AggregateID != input.AggregateID || existing.MaxAttempts != input.MaxAttempts ||
		string(existingPayload) != string(input.Payload) {
		return Event{}, false, ErrIdempotencyConflict
	}
	return existing, false, nil
}

// ClaimEvent recovers expired event leases, then claims the oldest available
// event with SKIP LOCKED. The bool is false when no event is ready.
func (repository *Repository) ClaimEvent(ctx context.Context, workerID string) (Event, bool, error) {
	workerID, err := validateWorkerID(workerID)
	if err != nil {
		return Event{}, false, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Event{}, false, fmt.Errorf("begin outbox claim transaction: %w", err)
	}
	defer rollback(transaction)

	if _, err := repository.reapExpiredEventsTx(ctx, transaction, repository.options.ReapLimit); err != nil {
		return Event{}, false, err
	}
	event, err := scanEvent(transaction.QueryRow(ctx, `
		WITH candidate AS (
			SELECT event_id
			FROM carlina.outbox
			WHERE state = 'pending'
			  AND available_at <= clock_timestamp()
			  AND attempt_count < max_attempts
			ORDER BY available_at, created_at, event_id
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE carlina.outbox AS event
		SET state = 'leased',
			attempt_count = event.attempt_count + 1,
			lease_owner = $1,
			lease_token = gen_random_uuid(),
			lease_expires_at = clock_timestamp() + ($2::bigint * interval '1 millisecond'),
			updated_at = clock_timestamp()
		FROM candidate
		WHERE event.event_id = candidate.event_id
		RETURNING `+qualifiedEventColumns("event"),
		workerID,
		repository.options.LeaseDuration.Milliseconds(),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		if err := transaction.Commit(ctx); err != nil {
			return Event{}, false, fmt.Errorf("commit empty outbox claim transaction: %w", err)
		}
		return Event{}, false, nil
	}
	if err != nil {
		return Event{}, false, fmt.Errorf("claim outbox event: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Event{}, false, fmt.Errorf("commit outbox claim transaction: %w", err)
	}
	return event, true, nil
}

// HeartbeatEvent extends a live outbox delivery lease.
func (repository *Repository) HeartbeatEvent(ctx context.Context, lease EventLease) (Event, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Event{}, fmt.Errorf("begin outbox heartbeat transaction: %w", err)
	}
	defer rollback(transaction)

	if _, err := repository.lockLiveEvent(ctx, transaction, lease); err != nil {
		return Event{}, err
	}
	event, err := scanEvent(transaction.QueryRow(ctx, `
		UPDATE carlina.outbox
		SET lease_expires_at = clock_timestamp() + ($4::bigint * interval '1 millisecond'),
			updated_at = clock_timestamp()
		WHERE event_id = $1 AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+eventColumns,
		lease.EventID, lease.WorkerID, lease.Token,
		repository.options.LeaseDuration.Milliseconds(),
	))
	if err != nil {
		return Event{}, fmt.Errorf("extend outbox lease: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Event{}, fmt.Errorf("commit outbox heartbeat transaction: %w", err)
	}
	return event, nil
}

// PublishEvent marks a fenced outbox event delivered.
func (repository *Repository) PublishEvent(ctx context.Context, lease EventLease) (Event, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Event{}, fmt.Errorf("begin outbox publish transaction: %w", err)
	}
	defer rollback(transaction)

	if _, err := repository.lockLiveEvent(ctx, transaction, lease); err != nil {
		return Event{}, err
	}
	event, err := scanEvent(transaction.QueryRow(ctx, `
		UPDATE carlina.outbox
		SET state = 'published',
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			published_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE event_id = $1 AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+eventColumns,
		lease.EventID, lease.WorkerID, lease.Token,
	))
	if err != nil {
		return Event{}, fmt.Errorf("publish outbox event: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Event{}, fmt.Errorf("commit outbox publication: %w", err)
	}
	return event, nil
}

// FailEvent reschedules a retryable publication or moves it to the dead-letter
// state when it is permanent or attempts are exhausted.
func (repository *Repository) FailEvent(ctx context.Context, lease EventLease, failure Failure) (Event, error) {
	failure, err := normalizeFailure(failure)
	if err != nil {
		return Event{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Event{}, fmt.Errorf("begin outbox failure transaction: %w", err)
	}
	defer rollback(transaction)

	locked, err := repository.lockLiveEvent(ctx, transaction, lease)
	if err != nil {
		return Event{}, err
	}
	willRetry := failure.Retryable && locked.AttemptCount < locked.MaxAttempts
	if willRetry {
		delay := repository.options.RetryDelay(locked.AttemptCount)
		event, err := scanEvent(transaction.QueryRow(ctx, `
			UPDATE carlina.outbox
			SET state = 'pending',
				available_at = clock_timestamp() + ($6::bigint * interval '1 millisecond'),
				lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
				last_error_code = $4, last_error_message = NULLIF($5, ''),
				updated_at = clock_timestamp()
			WHERE event_id = $1 AND lease_owner = $2 AND lease_token = $3::uuid
			RETURNING `+eventColumns,
			lease.EventID, lease.WorkerID, lease.Token,
			failure.Code, failure.Message, delay.Milliseconds(),
		))
		if err != nil {
			return Event{}, fmt.Errorf("reschedule outbox event: %w", err)
		}
		if err := transaction.Commit(ctx); err != nil {
			return Event{}, fmt.Errorf("commit outbox retry: %w", err)
		}
		return event, nil
	}

	event, err := scanEvent(transaction.QueryRow(ctx, `
		UPDATE carlina.outbox
		SET state = 'dead',
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			last_error_code = $4, last_error_message = NULLIF($5, ''),
			dead_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE event_id = $1 AND lease_owner = $2 AND lease_token = $3::uuid
		RETURNING `+eventColumns,
		lease.EventID, lease.WorkerID, lease.Token, failure.Code, failure.Message,
	))
	if err != nil {
		return Event{}, fmt.Errorf("dead-letter outbox event: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Event{}, fmt.Errorf("commit outbox dead letter: %w", err)
	}
	return event, nil
}

// ReapExpiredEvents recovers abandoned outbox leases.
func (repository *Repository) ReapExpiredEvents(ctx context.Context) (int, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin outbox lease recovery: %w", err)
	}
	defer rollback(transaction)

	count, err := repository.reapExpiredEventsTx(ctx, transaction, repository.options.ReapLimit)
	if err != nil {
		return 0, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit outbox lease recovery: %w", err)
	}
	return count, nil
}

func (repository *Repository) reapExpiredEventsTx(ctx context.Context, transaction pgx.Tx, limit int) (int, error) {
	rows, err := transaction.Query(ctx, `
		SELECT `+eventColumns+`
		FROM carlina.outbox
		WHERE state = 'leased' AND lease_expires_at <= clock_timestamp()
		ORDER BY lease_expires_at, event_id
		FOR UPDATE SKIP LOCKED
		LIMIT $1
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("select expired outbox leases: %w", err)
	}
	expired := make([]Event, 0)
	for rows.Next() {
		event, scanErr := scanEvent(rows)
		if scanErr != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired outbox lease: %w", scanErr)
		}
		expired = append(expired, event)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired outbox leases: %w", err)
	}
	rows.Close()

	for _, event := range expired {
		var commandErr error
		if event.AttemptCount < event.MaxAttempts {
			delay := repository.options.RetryDelay(event.AttemptCount)
			_, commandErr = transaction.Exec(ctx, `
				UPDATE carlina.outbox
				SET state = 'pending',
					available_at = clock_timestamp() + ($2::bigint * interval '1 millisecond'),
					lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
					last_error_code = 'lease_expired',
					last_error_message = 'publisher lease expired before acknowledgement',
					updated_at = clock_timestamp()
				WHERE event_id = $1
			`, event.ID, delay.Milliseconds())
		} else {
			_, commandErr = transaction.Exec(ctx, `
				UPDATE carlina.outbox
				SET state = 'dead',
					lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
					last_error_code = 'lease_expired',
					last_error_message = 'publisher lease expired before acknowledgement',
					dead_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE event_id = $1
			`, event.ID)
		}
		if commandErr != nil {
			return 0, fmt.Errorf("recover expired outbox event %d: %w", event.ID, commandErr)
		}
	}
	return len(expired), nil
}

func (repository *Repository) lockLiveEvent(ctx context.Context, transaction pgx.Tx, lease EventLease) (Event, error) {
	workerID, err := validateWorkerID(lease.WorkerID)
	if err != nil || lease.EventID < 1 || !validUUID(lease.Token) {
		return Event{}, ErrLeaseLost
	}
	lease.WorkerID = workerID
	event, err := scanEvent(transaction.QueryRow(ctx, `
		SELECT `+eventColumns+`
		FROM carlina.outbox
		WHERE event_id = $1
		FOR UPDATE
	`, lease.EventID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, ErrLeaseLost
	}
	if err != nil {
		return Event{}, fmt.Errorf("lock outbox event: %w", err)
	}
	var databaseNow time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		return Event{}, fmt.Errorf("read database clock: %w", err)
	}
	if event.State != OutboxLeased || event.LeaseOwner != lease.WorkerID || event.LeaseToken != lease.Token ||
		event.LeaseExpiresAt == nil || !event.LeaseExpiresAt.After(databaseNow) {
		return Event{}, ErrLeaseLost
	}
	return event, nil
}

func scanEvent(row scanner) (Event, error) {
	var event Event
	var state string
	var payload []byte
	var idempotencyKey sql.NullString
	var leaseOwner sql.NullString
	var leaseToken sql.NullString
	var leaseExpiresAt sql.NullTime
	var lastErrorCode sql.NullString
	var lastErrorMessage sql.NullString
	var publishedAt sql.NullTime
	var deadAt sql.NullTime

	err := row.Scan(
		&event.ID,
		&event.Topic,
		&event.AggregateType,
		&event.AggregateID,
		&payload,
		&idempotencyKey,
		&state,
		&event.MaxAttempts,
		&event.AttemptCount,
		&event.AvailableAt,
		&leaseOwner,
		&leaseToken,
		&leaseExpiresAt,
		&lastErrorCode,
		&lastErrorMessage,
		&event.CreatedAt,
		&event.UpdatedAt,
		&publishedAt,
		&deadAt,
	)
	if err != nil {
		return Event{}, err
	}
	event.State = OutboxState(state)
	event.Payload = json.RawMessage(payload)
	event.IdempotencyKey = nullableString(idempotencyKey)
	event.LeaseOwner = nullableString(leaseOwner)
	event.LeaseToken = nullableString(leaseToken)
	event.LeaseExpiresAt = nullableTime(leaseExpiresAt)
	event.LastErrorCode = nullableString(lastErrorCode)
	event.LastErrorMessage = nullableString(lastErrorMessage)
	event.PublishedAt = nullableTime(publishedAt)
	event.DeadAt = nullableTime(deadAt)
	return event, nil
}

func qualifiedEventColumns(alias string) string {
	return `
		` + alias + `.event_id, ` + alias + `.topic, ` + alias + `.aggregate_type,
		` + alias + `.aggregate_id, ` + alias + `.payload, ` + alias + `.idempotency_key,
		` + alias + `.state, ` + alias + `.max_attempts, ` + alias + `.attempt_count,
		` + alias + `.available_at, ` + alias + `.lease_owner,
		` + alias + `.lease_token::text, ` + alias + `.lease_expires_at,
		` + alias + `.last_error_code, ` + alias + `.last_error_message,
		` + alias + `.created_at, ` + alias + `.updated_at,
		` + alias + `.published_at, ` + alias + `.dead_at
	`
}
