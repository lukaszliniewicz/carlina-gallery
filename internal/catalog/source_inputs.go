package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	// ErrSourceInputCapacity means the configured byte or object budget is full.
	ErrSourceInputCapacity = errors.New("temporary source input capacity is exhausted")
	// ErrSourceInputUnavailable means the input is not currently available for this operation.
	ErrSourceInputUnavailable = errors.New("temporary source input is unavailable")
	// ErrInvalidSourceInput means a source-input request or witness is malformed.
	ErrInvalidSourceInput = errors.New("invalid temporary source input request")
)

// SourceInputState is the durable state of one temporary source input.
type SourceInputState string

const (
	SourceInputStaging    SourceInputState = "staging"
	SourceInputReady      SourceInputState = "ready"
	SourceInputReclaiming SourceInputState = "reclaiming"

	sourceInputMaxHoldsPerInput = 256
	// How many temporary inputs a store holds at once, and how long a ready one
	// stays after its last use. The space they may fill is a saved setting.
	sourceInputMaxObjects  = 256
	sourceInputIdleSeconds = 30
)

// SourceInputReservation is a bounded physical input reservation. It records
// lease/resource ownership only; it does not authorize reading a catalog source.
type SourceInputReservation struct {
	InputID            string
	StoreID            string
	BackendKey         string
	ProducerJobID      string
	ProducerLeaseToken string
	ProducerLeaseOwner string
	ReservedBytes      int64
	ObjectKey          string
	State              SourceInputState
	SHA256             string
	ReadyAt            *time.Time
	LastUsedAt         *time.Time
}

// SourceInputHold proves one live consumer lease's hold on a ready input. The
// nested reservation supplies the physical backend/key but grants no source-read
// authority.
type SourceInputHold struct {
	HoldID      string
	InputID     string
	JobID       string
	LeaseToken  string
	LeaseOwner  string
	Reservation SourceInputReservation
}

// SourceInputReclaim is a short claim to delete exactly one reserved input.
// It intentionally contains no source path or catalog authority.
type SourceInputReclaim struct {
	InputID      string
	ObjectKey    string
	BackendKey   string
	ReclaimToken string
}

type sourceInputBudget struct {
	StoreID    string
	BackendKey string
}

type sourceInputReclaimCandidate struct {
	InputID            string
	ObjectKey          string
	State              SourceInputState
	ProducerJobID      string
	ProducerLeaseToken string
	ProducerLeaseOwner string
}

type sourceInputLeaseWitness struct {
	JobID      string
	LeaseToken string
	LeaseOwner string
}

type sourceInputJobRow struct {
	JobID          string
	State          string
	LeaseOwner     string
	LeaseToken     string
	LeaseExpiresAt *time.Time
}

// RegisterSourceInputBudget adds the row of an active local store that is
// locked while its temporary space changes. Calling it again does nothing.
func (repository *Repository) RegisterSourceInputBudget(ctx context.Context, backendKey string) error {
	if !validSourceInputBackendKey(backendKey) || repository == nil || repository.pool == nil {
		return ErrInvalidSourceInput
	}
	var storeExists bool
	err := repository.pool.QueryRow(ctx, `
		WITH store AS (
			SELECT store_id FROM carlina.stores
			WHERE backend_key = $1 AND kind = 'local' AND state = 'active'
		), budget AS (
			INSERT INTO carlina.source_input_budgets (store_id)
			SELECT store_id FROM store
			ON CONFLICT (store_id) DO NOTHING
		)
		SELECT EXISTS (SELECT 1 FROM store)
	`, backendKey).Scan(&storeExists)
	if err != nil {
		return fmt.Errorf("register source input budget: %w", err)
	}
	if !storeExists {
		return ErrNotFound
	}
	return nil
}

// ReserveSourceInput reserves capacity before a producer reads the complete
// source. Callers must first revalidate the pinned source target and current
// source authorization in their owning workflow.
func (repository *Repository) ReserveSourceInput(
	ctx context.Context,
	producer jobs.Lease,
	backendKey string,
	bytes int64,
) (SourceInputReservation, error) {
	if !validSourceInputBackendKey(backendKey) || bytes <= 0 || repository == nil || repository.pool == nil {
		return SourceInputReservation{}, ErrInvalidSourceInput
	}
	transaction, err := repository.pool.BeginTx(ctx, database.Repeatable)
	if err != nil {
		return SourceInputReservation{}, fmt.Errorf("begin source input reservation: %w", err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()

	reservation, err := repository.reserveSourceInputTx(ctx, transaction, producer, backendKey, bytes)
	if err != nil {
		return SourceInputReservation{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SourceInputReservation{}, fmt.Errorf("commit source input reservation: %w", err)
	}
	return reservation, nil
}

// reserveSourceInputTx is the transactional core used by ReserveSourceInput.
// It remains private so reservation creation does not grant an external caller
// a second transaction boundary.
func (repository *Repository) reserveSourceInputTx(
	ctx context.Context,
	transaction pgx.Tx,
	producer jobs.Lease,
	backendKey string,
	bytes int64,
) (SourceInputReservation, error) {
	if transaction == nil || !validSourceInputBackendKey(backendKey) || bytes <= 0 {
		return SourceInputReservation{}, ErrInvalidSourceInput
	}
	producerJob, err := repository.lockSourceInputLeaseTx(ctx, transaction, producer, true)
	if err != nil {
		return SourceInputReservation{}, err
	}

	budget, err := lockSourceInputBudgetTx(ctx, transaction, backendKey, true)
	if err != nil {
		return SourceInputReservation{}, err
	}
	// Read after the budget row is locked, so that no reservation which waited
	// for it goes by an older size.
	limits, err := importsettings.ReadForShare(ctx, transaction)
	if err != nil {
		return SourceInputReservation{}, err
	}
	// The lease may expire while waiting for the serialized store budget or for
	// the limits. The same job row is already locked, so this recheck preserves
	// job-before-budget ordering while refreshing the database-clock expiry decision.
	producerJob, err = repository.lockSourceInputLeaseTx(ctx, transaction, producer, true)
	if err != nil {
		return SourceInputReservation{}, err
	}

	existing, err := sourceInputByProducerTx(ctx, transaction, producerJob.ID, producerJob.LeaseToken)
	if err == nil {
		if existing.StoreID != budget.StoreID || existing.BackendKey != backendKey || existing.ReservedBytes != bytes ||
			existing.ProducerJobID != producerJob.ID || existing.ProducerLeaseToken != producerJob.LeaseToken ||
			existing.ProducerLeaseOwner != producerJob.LeaseOwner {
			return SourceInputReservation{}, ErrIdempotencyConflict
		}
		if existing.State == SourceInputReclaiming {
			return SourceInputReservation{}, ErrSourceInputUnavailable
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SourceInputReservation{}, fmt.Errorf("read source input reservation replay: %w", err)
	}

	// The limits are for new reservations. One that has begun is finished.
	if bytes > limits.LargestFileBytes {
		return SourceInputReservation{}, storage.ErrObjectTooLarge
	}
	var hasCapacity bool
	err = transaction.QueryRow(ctx, `
		SELECT COALESCE(SUM(reserved_bytes), 0)::numeric <= $1::numeric
			AND COUNT(*) < $2
		FROM carlina.source_input_reservations
		WHERE store_id = $3::uuid
	`, limits.TemporarySpaceBytes-bytes, sourceInputMaxObjects, budget.StoreID).Scan(&hasCapacity)
	if err != nil {
		return SourceInputReservation{}, fmt.Errorf("measure source input capacity: %w", err)
	}
	if !hasCapacity {
		return SourceInputReservation{}, ErrSourceInputCapacity
	}

	var inputID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&inputID); err != nil {
		return SourceInputReservation{}, fmt.Errorf("allocate source input identity: %w", err)
	}
	objectKey, err := storage.SourceInputObjectKey(inputID)
	if err != nil {
		return SourceInputReservation{}, ErrInvalidSourceInput
	}
	_, err = transaction.Exec(ctx, `
		INSERT INTO carlina.source_input_reservations (
			input_id, store_id, producer_job_id, producer_lease_token, producer_lease_owner,
			reserved_bytes, object_key, state
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, 'staging')
	`, inputID, budget.StoreID, producerJob.ID, producerJob.LeaseToken, producerJob.LeaseOwner, bytes, objectKey)
	if err != nil {
		return SourceInputReservation{}, fmt.Errorf("insert source input reservation: %w", err)
	}
	reservation, err := sourceInputByIDTx(ctx, transaction, inputID, true)
	if err != nil {
		return SourceInputReservation{}, fmt.Errorf("read inserted source input reservation: %w", err)
	}
	return reservation, nil
}

// PublishSourceInputTx publishes a completed staging reservation in a
// caller-owned transaction. The caller owns exact byte/hash verification and
// all source-origin, current-source, and catalog publication fences. This
// primitive attaches no catalog fact and grants no byte-read authority.
func (repository *Repository) PublishSourceInputTx(
	ctx context.Context,
	transaction pgx.Tx,
	producer jobs.Lease,
	reservation SourceInputReservation,
	sha256 string,
	bytes int64,
) error {
	if transaction == nil || !validSourceInputReservationWitness(reservation) || !digestPattern.MatchString(sha256) || bytes <= 0 {
		return ErrInvalidSourceInput
	}
	if repository == nil || repository.jobs == nil {
		return ErrInvalidSourceInput
	}
	producerJob, err := repository.lockSourceInputLeaseTx(ctx, transaction, producer, true)
	if err != nil {
		return err
	}
	budget, err := lockSourceInputBudgetTx(ctx, transaction, reservation.BackendKey, true)
	if err != nil {
		return err
	}
	producerJob, err = repository.lockSourceInputLeaseTx(ctx, transaction, producer, true)
	if err != nil {
		return err
	}
	current, err := sourceInputByIDTx(ctx, transaction, reservation.InputID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceInputUnavailable
	}
	if err != nil {
		return fmt.Errorf("lock source input for publication: %w", err)
	}
	if current.StoreID != budget.StoreID || current.BackendKey != reservation.BackendKey ||
		current.InputID != reservation.InputID || current.ObjectKey != reservation.ObjectKey ||
		current.ProducerJobID != producerJob.ID || current.ProducerLeaseToken != producerJob.LeaseToken ||
		current.ProducerLeaseOwner != producerJob.LeaseOwner || current.ReservedBytes != bytes ||
		reservation.StoreID != current.StoreID || reservation.ProducerJobID != current.ProducerJobID ||
		reservation.ProducerLeaseToken != current.ProducerLeaseToken || reservation.ProducerLeaseOwner != current.ProducerLeaseOwner ||
		reservation.ReservedBytes != current.ReservedBytes {
		return ErrIdempotencyConflict
	}
	if current.State == SourceInputReclaiming {
		return ErrSourceInputUnavailable
	}
	if current.State == SourceInputReady {
		if current.SHA256 == sha256 {
			return nil
		}
		return ErrIdempotencyConflict
	}
	if current.State != SourceInputStaging {
		return ErrSourceInputUnavailable
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.source_input_reservations
		SET state = 'ready', sha256 = $2, ready_at = clock_timestamp(), last_used_at = NULL
		WHERE input_id = $1::uuid AND store_id = $3::uuid AND state = 'staging'
	`, reservation.InputID, sha256, budget.StoreID)
	if err != nil {
		return fmt.Errorf("publish source input reservation: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrSourceInputUnavailable
	}
	return nil
}

// HoldSourceInputTx pins a ready input to one live media-consumer lease. The
// caller MUST revalidate the owning inspection, preview or pyramid
// target and its source authorization in this same transaction before calling.
// This method proves lease/resource ownership only; it never authorizes reading
// managed originals, cache keys, or a catalog source. Each input retains at
// most 256 hold rows: exact replays still work at the cap, ReleaseSourceInput
// frees a slot, and a newly reserved input has a separate hold ledger.
func (repository *Repository) HoldSourceInputTx(
	ctx context.Context,
	transaction pgx.Tx,
	consumer jobs.Lease,
	inputID string,
) (SourceInputHold, error) {
	if transaction == nil || !uuidPattern.MatchString(inputID) || repository == nil || repository.jobs == nil {
		return SourceInputHold{}, ErrInvalidSourceInput
	}
	consumerJob, err := repository.lockSourceInputLeaseTx(ctx, transaction, consumer, false)
	if err != nil {
		return SourceInputHold{}, err
	}
	budget, err := lockSourceInputBudgetByInputTx(ctx, transaction, inputID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceInputHold{}, ErrSourceInputUnavailable
	}
	if err != nil {
		return SourceInputHold{}, fmt.Errorf("lock source input budget for hold: %w", err)
	}
	consumerJob, err = repository.lockSourceInputLeaseTx(ctx, transaction, consumer, false)
	if err != nil {
		return SourceInputHold{}, err
	}
	reservation, err := sourceInputByIDTx(ctx, transaction, inputID, true)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (reservation.StoreID != budget.StoreID || reservation.State != SourceInputReady)) {
		return SourceInputHold{}, ErrSourceInputUnavailable
	}
	if err != nil {
		return SourceInputHold{}, fmt.Errorf("lock ready source input: %w", err)
	}

	var holdID, holdOwner string
	err = transaction.QueryRow(ctx, `
		SELECT hold_id::text, lease_owner
		FROM carlina.source_input_holds
	WHERE input_id = $1::uuid AND job_id = $2::uuid AND lease_token = $3::uuid
	`, inputID, consumerJob.ID, consumerJob.LeaseToken).Scan(&holdID, &holdOwner)
	if err == nil {
		if holdOwner != consumerJob.LeaseOwner {
			return SourceInputHold{}, ErrIdempotencyConflict
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return SourceInputHold{}, fmt.Errorf("read source input hold replay: %w", err)
	} else {
		var existingHolds int64
		if err := transaction.QueryRow(ctx, `
			SELECT count(*)
			FROM carlina.source_input_holds
			WHERE input_id = $1::uuid
		`, inputID).Scan(&existingHolds); err != nil {
			return SourceInputHold{}, fmt.Errorf("count source input holds: %w", err)
		}
		if existingHolds >= sourceInputMaxHoldsPerInput {
			return SourceInputHold{}, ErrSourceInputCapacity
		}
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_input_holds (input_id, job_id, lease_token, lease_owner)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
			RETURNING hold_id::text, lease_owner
			`, inputID, consumerJob.ID, consumerJob.LeaseToken, consumerJob.LeaseOwner).Scan(&holdID, &holdOwner)
		if err != nil {
			return SourceInputHold{}, fmt.Errorf("insert source input hold: %w", err)
		}
	}
	var lastUsed time.Time
	err = transaction.QueryRow(ctx, `
		UPDATE carlina.source_input_reservations
		SET last_used_at = clock_timestamp()
		WHERE input_id = $1::uuid AND store_id = $2::uuid AND state = 'ready'
		RETURNING last_used_at
	`, inputID, budget.StoreID).Scan(&lastUsed)
	if err != nil {
		return SourceInputHold{}, fmt.Errorf("record source input use: %w", err)
	}
	reservation.LastUsedAt = &lastUsed
	return SourceInputHold{
		HoldID:      holdID,
		InputID:     inputID,
		JobID:       consumerJob.ID,
		LeaseToken:  consumerJob.LeaseToken,
		LeaseOwner:  holdOwner,
		Reservation: reservation,
	}, nil
}

// ReleaseSourceInput drops one exact hold idempotently, including after its job
// has become terminal. Only an actually deleted hold refreshes last_used_at.
func (repository *Repository) ReleaseSourceInput(ctx context.Context, hold SourceInputHold) error {
	return repository.releaseSourceInput(ctx, hold, 0)
}

// FinishSourceInput drops a hold when everything has been made that needs the original.
// The input then goes at once, mostly before the system has written it to the disk.
func (repository *Repository) FinishSourceInput(ctx context.Context, hold SourceInputHold) error {
	return repository.releaseSourceInput(ctx, hold, sourceInputIdleSeconds)
}

func (repository *Repository) releaseSourceInput(ctx context.Context, hold SourceInputHold, idleSeconds int) error {
	if !validSourceInputHoldWitness(hold) || repository == nil || repository.pool == nil {
		return ErrInvalidSourceInput
	}
	transaction, err := repository.pool.BeginTx(ctx, database.Repeatable)
	if err != nil {
		return fmt.Errorf("begin source input hold release: %w", err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()

	_, err = lockSourceInputBudgetByInputTx(ctx, transaction, hold.InputID, false)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock source input budget for hold release: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		DELETE FROM carlina.source_input_holds
		WHERE hold_id = $1::uuid AND input_id = $2::uuid AND job_id = $3::uuid
			AND lease_token = $4::uuid AND lease_owner = $5
	`, hold.HoldID, hold.InputID, hold.JobID, hold.LeaseToken, hold.LeaseOwner)
	if err != nil {
		return fmt.Errorf("delete source input hold: %w", err)
	}
	if result.RowsAffected() == 0 {
		var holdIDExists bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.source_input_holds WHERE hold_id = $1::uuid
			)
		`, hold.HoldID).Scan(&holdIDExists); err != nil {
			return fmt.Errorf("check source input hold identity: %w", err)
		}
		if holdIDExists {
			return ErrSourceInputUnavailable
		}
	} else {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_input_reservations
			SET last_used_at = clock_timestamp() - make_interval(secs => $2)
			WHERE input_id = $1::uuid AND state = 'ready'
		`, hold.InputID, idleSeconds); err != nil {
			return fmt.Errorf("record released source input use: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source input hold release: %w", err)
	}
	return nil
}

// SourceInputLost is the failure of a job that found such an input.
const SourceInputLost = "media.source_input_lost"

// DiscardSourceInput gives up an input whose file is gone or damaged, as it can be after
// a power cut. The next job that needs the original has it fetched again.
func (repository *Repository) DiscardSourceInput(ctx context.Context, hold SourceInputHold) error {
	if !validSourceInputHoldWitness(hold) || repository == nil || repository.pool == nil {
		return ErrInvalidSourceInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if _, err := lockSourceInputBudgetByInputTx(ctx, transaction, hold.InputID, false); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("lock source input budget of a lost input: %w", err)
		}
		// Whoever looks for something to delete takes over a claim that is out of date.
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_input_reservations
			SET state = 'reclaiming', reclaim_token = gen_random_uuid(), reclaim_expires_at = clock_timestamp()
			WHERE input_id = $1::uuid AND state = 'ready'`, hold.InputID); err != nil {
			return fmt.Errorf("discard lost source input: %w", err)
		}
		return nil
	})
}

// unknownSourceInputs returns those of the IDs for which there is no reservation.
func (repository *Repository) unknownSourceInputs(ctx context.Context, inputIDs []string) ([]string, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT input_id::text FROM unnest($1::uuid[]) AS file (input_id)
		WHERE NOT EXISTS (SELECT FROM carlina.source_input_reservations AS reservation WHERE reservation.input_id = file.input_id)`, inputIDs)
	if err != nil {
		return nil, fmt.Errorf("find source inputs without a reservation: %w", err)
	}
	unknown, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find source inputs without a reservation: %w", err)
	}
	return unknown, nil
}

// ClaimSourceInputReclamation assigns a short deletion token to expired staging,
// idle ready inputs, or expired reclamation claims. Existing running producer
// and consumer lease identities remain resource witnesses while their leases
// are unexpired, including while cooperative cancellation is being acknowledged.
// This transaction is on the disk when it returns, and with it everything that was
// made of the inputs, so they can be deleted.
func (repository *Repository) ClaimSourceInputReclamation(
	ctx context.Context,
	backendKey string,
	limit int,
) ([]SourceInputReclaim, error) {
	if !validSourceInputBackendKey(backendKey) || limit < 1 || limit > 256 || repository == nil || repository.pool == nil {
		return nil, ErrInvalidSourceInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin source input reclamation claim: %w", err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()

	budget, err := lockSourceInputBudgetTx(ctx, transaction, backendKey, true)
	if err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		WITH database_clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT reservation.input_id::text, reservation.object_key, reservation.state,
			reservation.producer_job_id::text, reservation.producer_lease_token::text,
			reservation.producer_lease_owner
		FROM carlina.source_input_reservations AS reservation
		CROSS JOIN database_clock
		WHERE reservation.store_id = $1::uuid
		  AND (
			reservation.state = 'staging'
			OR (reservation.state = 'ready' AND COALESCE(
				reservation.last_used_at + make_interval(secs => $2),
				reservation.ready_at + interval '10 minutes'
			) <= database_clock.now)
			OR (reservation.state = 'reclaiming' AND reservation.reclaim_expires_at <= database_clock.now)
		  )
		ORDER BY reservation.input_id
		LIMIT 256
	`, budget.StoreID, sourceInputIdleSeconds)
	if err != nil {
		return nil, fmt.Errorf("find source input reclamation candidates: %w", err)
	}
	candidates := make([]sourceInputReclaimCandidate, 0, 256)
	for rows.Next() {
		var candidate sourceInputReclaimCandidate
		if err := rows.Scan(
			&candidate.InputID,
			&candidate.ObjectKey,
			&candidate.State,
			&candidate.ProducerJobID,
			&candidate.ProducerLeaseToken,
			&candidate.ProducerLeaseOwner,
		); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read source input reclamation candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate source input reclamation claims: %w", err)
	}
	rows.Close()

	claims := make([]SourceInputReclaim, 0, limit)
	for _, candidate := range candidates {
		if len(claims) >= limit {
			break
		}
		if candidate.State != SourceInputReclaiming {
			witnesses, err := sourceInputLeaseWitnessesTx(ctx, transaction, candidate)
			if err != nil {
				return nil, fmt.Errorf("read source input lease witnesses: %w", err)
			}
			jobIDs := sourceInputWitnessJobIDs(witnesses)
			unlockedJobs, err := sourceInputJobRowsTx(ctx, transaction, jobIDs, false)
			if err != nil {
				return nil, fmt.Errorf("read source input lease witnesses: %w", err)
			}
			if len(unlockedJobs) != len(jobIDs) {
				continue
			}
			unlockedNow, err := sourceInputDatabaseNow(ctx, transaction)
			if err != nil {
				return nil, err
			}
			if sourceInputHasLiveWitness(witnesses, unlockedJobs, unlockedNow) {
				continue
			}

			if _, err := transaction.Exec(ctx, `SAVEPOINT source_input_job_probe`); err != nil {
				return nil, fmt.Errorf("begin nonblocking source input job probe: %w", err)
			}
			lockedJobs, err := sourceInputJobRowsTx(ctx, transaction, jobIDs, true)
			if err != nil {
				if rollbackErr := rollbackSourceInputJobProbe(ctx, transaction); rollbackErr != nil {
					return nil, fmt.Errorf("lock source input lease witnesses: %w", err)
				}
				return nil, fmt.Errorf("lock source input lease witnesses: %w", err)
			}
			if len(lockedJobs) != len(jobIDs) {
				if err := rollbackSourceInputJobProbe(ctx, transaction); err != nil {
					return nil, err
				}
				continue
			}
			lockedNow, err := sourceInputDatabaseNow(ctx, transaction)
			if err != nil {
				if rollbackErr := rollbackSourceInputJobProbe(ctx, transaction); rollbackErr != nil {
					return nil, err
				}
				return nil, err
			}
			if sourceInputHasLiveWitness(witnesses, lockedJobs, lockedNow) {
				if err := rollbackSourceInputJobProbe(ctx, transaction); err != nil {
					return nil, err
				}
				continue
			}
			// SKIP LOCKED made this a nonblocking budget->job probe. Keep these
			// now-verified job row locks through the claim update to close the
			// heartbeat/CAS window; ordinary job->budget workers can never wait here.
			if _, err := transaction.Exec(ctx, `RELEASE SAVEPOINT source_input_job_probe`); err != nil {
				return nil, fmt.Errorf("finish nonblocking source input job probe: %w", err)
			}
		}

		var claim SourceInputReclaim
		err := transaction.QueryRow(ctx, `
			UPDATE carlina.source_input_reservations
			SET state = 'reclaiming', reclaim_token = gen_random_uuid(),
				reclaim_expires_at = clock_timestamp() + interval '30 seconds'
			WHERE input_id = $1::uuid AND store_id = $2::uuid AND state = $3
			RETURNING input_id::text, object_key, reclaim_token::text
		`, candidate.InputID, budget.StoreID, candidate.State).Scan(
			&claim.InputID,
			&claim.ObjectKey,
			&claim.ReclaimToken,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("claim source input reclamation: %w", err)
		}
		claim.BackendKey = budget.BackendKey
		claims = append(claims, claim)
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source input reclamation claim: %w", err)
	}
	return claims, nil
}

// CompleteSourceInputReclamation removes the durable reservation only after the
// caller has successfully called storage.LocalStore.DeleteSourceInput for this
// exact InputID, or DeleteSourceInputs for a batch containing it (including
// successful missing-byte retries through those methods). A generic object
// Delete is insufficient because it can leave the reservation-owned staging
// file behind. Failed external deletion must leave this row charged. An expired
// claim remains completable until another claim replaces its token: the object
// cannot be reserved or held during reclamation, and any later reservation gets
// a fresh input UUID and physical key.
func (repository *Repository) CompleteSourceInputReclamation(ctx context.Context, claim SourceInputReclaim) error {
	if !validSourceInputReclaimWitness(claim) || repository == nil || repository.pool == nil {
		return ErrInvalidSourceInput
	}
	transaction, err := repository.pool.BeginTx(ctx, database.Repeatable)
	if err != nil {
		return fmt.Errorf("begin source input reclamation completion: %w", err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()

	budget, err := lockSourceInputBudgetTx(ctx, transaction, claim.BackendKey, false)
	if err != nil {
		return err
	}
	reservation, err := sourceInputByIDTx(ctx, transaction, claim.InputID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceInputUnavailable
	}
	if err != nil {
		return fmt.Errorf("lock source input reclamation target: %w", err)
	}
	if reservation.StoreID != budget.StoreID || reservation.BackendKey != claim.BackendKey ||
		reservation.ObjectKey != claim.ObjectKey || reservation.State != SourceInputReclaiming {
		return ErrSourceInputUnavailable
	}
	var currentToken string
	err = transaction.QueryRow(ctx, `
		SELECT reclaim_token::text
		FROM carlina.source_input_reservations
		WHERE input_id = $1::uuid AND state = 'reclaiming'
	`, claim.InputID).Scan(&currentToken)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && currentToken != claim.ReclaimToken) {
		return ErrSourceInputUnavailable
	}
	if err != nil {
		return fmt.Errorf("read source input reclamation token: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		DELETE FROM carlina.source_input_reservations
		WHERE input_id = $1::uuid AND store_id = $2::uuid AND state = 'reclaiming' AND reclaim_token = $3::uuid
	`, claim.InputID, budget.StoreID, claim.ReclaimToken)
	if err != nil {
		return fmt.Errorf("remove source input reservation: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrSourceInputUnavailable
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source input reclamation completion: %w", err)
	}
	return nil
}

func (repository *Repository) lockSourceInputLeaseTx(
	ctx context.Context,
	transaction pgx.Tx,
	lease jobs.Lease,
	producer bool,
) (jobs.Job, error) {
	if repository == nil || repository.jobs == nil || transaction == nil {
		return jobs.Job{}, ErrInvalidSourceInput
	}
	job, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.CancelRequestedAt != nil {
		return jobs.Job{}, jobs.ErrCancellationRequested
	}
	if producer {
		if job.Kind != "source.materialize" && job.Kind != "source.input" {
			return jobs.Job{}, ErrInvalidSourceInput
		}
	} else if job.Kind != "media.inspect" && job.Kind != "media.preview" && job.Kind != "media.faces" &&
		job.Kind != "media.face_mark" && job.Kind != "media.deep_zoom_pyramid" {
		return jobs.Job{}, ErrInvalidSourceInput
	}
	return job, nil
}

func lockSourceInputBudgetTx(
	ctx context.Context,
	transaction pgx.Tx,
	backendKey string,
	activeOnly bool,
) (sourceInputBudget, error) {
	if transaction == nil || !validSourceInputBackendKey(backendKey) {
		return sourceInputBudget{}, ErrInvalidSourceInput
	}
	query := `
		SELECT budget.store_id::text, store.backend_key
		FROM carlina.stores AS store
		JOIN carlina.source_input_budgets AS budget ON budget.store_id = store.store_id
		WHERE store.backend_key = $1 AND store.kind = 'local'
	`
	if activeOnly {
		query += ` AND store.state = 'active'`
	}
	query += ` FOR UPDATE OF budget`
	var budget sourceInputBudget
	err := transaction.QueryRow(ctx, query, backendKey).Scan(&budget.StoreID, &budget.BackendKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return sourceInputBudget{}, ErrSourceInputUnavailable
	}
	if err != nil {
		return sourceInputBudget{}, fmt.Errorf("lock source input budget: %w", err)
	}
	return budget, nil
}

func lockSourceInputBudgetByInputTx(
	ctx context.Context,
	transaction pgx.Tx,
	inputID string,
	activeOnly bool,
) (sourceInputBudget, error) {
	if transaction == nil || !uuidPattern.MatchString(inputID) {
		return sourceInputBudget{}, ErrInvalidSourceInput
	}
	query := `
		SELECT budget.store_id::text, store.backend_key
		FROM carlina.source_input_reservations AS reservation
		JOIN carlina.source_input_budgets AS budget ON budget.store_id = reservation.store_id
		JOIN carlina.stores AS store ON store.store_id = budget.store_id
		WHERE reservation.input_id = $1::uuid AND store.kind = 'local'
	`
	if activeOnly {
		query += ` AND store.state = 'active'`
	}
	query += ` FOR UPDATE OF budget`
	var budget sourceInputBudget
	err := transaction.QueryRow(ctx, query, inputID).Scan(&budget.StoreID, &budget.BackendKey)
	if err != nil {
		return sourceInputBudget{}, err
	}
	return budget, nil
}

func sourceInputLeaseWitnessesTx(
	ctx context.Context,
	transaction pgx.Tx,
	candidate sourceInputReclaimCandidate,
) ([]sourceInputLeaseWitness, error) {
	witnesses := []sourceInputLeaseWitness{{
		JobID:      candidate.ProducerJobID,
		LeaseToken: candidate.ProducerLeaseToken,
		LeaseOwner: candidate.ProducerLeaseOwner,
	}}
	if candidate.State != SourceInputReady {
		return witnesses, nil
	}
	rows, err := transaction.Query(ctx, `
		SELECT job_id::text, lease_token::text, lease_owner
		FROM carlina.source_input_holds
		WHERE input_id = $1::uuid
		ORDER BY job_id, lease_token
	`, candidate.InputID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var witness sourceInputLeaseWitness
		if err := rows.Scan(&witness.JobID, &witness.LeaseToken, &witness.LeaseOwner); err != nil {
			return nil, err
		}
		witnesses = append(witnesses, witness)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return witnesses, nil
}

func sourceInputWitnessJobIDs(witnesses []sourceInputLeaseWitness) []string {
	seen := make(map[string]struct{}, len(witnesses))
	jobIDs := make([]string, 0, len(witnesses))
	for _, witness := range witnesses {
		if _, exists := seen[witness.JobID]; exists {
			continue
		}
		seen[witness.JobID] = struct{}{}
		jobIDs = append(jobIDs, witness.JobID)
	}
	sort.Strings(jobIDs)
	return jobIDs
}

func sourceInputJobRowsTx(
	ctx context.Context,
	transaction pgx.Tx,
	jobIDs []string,
	lockSkipLocked bool,
) (map[string]sourceInputJobRow, error) {
	result := make(map[string]sourceInputJobRow, len(jobIDs))
	if len(jobIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(jobIDs))
	arguments := make([]any, len(jobIDs))
	for index, jobID := range jobIDs {
		placeholders[index] = fmt.Sprintf("$%d::uuid", index+1)
		arguments[index] = jobID
	}
	query := `
		SELECT job_id::text, state, lease_owner, lease_token::text, lease_expires_at
		FROM carlina.jobs
		WHERE job_id IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY job_id
	`
	if lockSkipLocked {
		query += ` FOR UPDATE SKIP LOCKED`
	}
	rows, err := transaction.Query(ctx, query, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var job sourceInputJobRow
		var leaseOwner, leaseToken sql.NullString
		var leaseExpiresAt sql.NullTime
		if err := rows.Scan(&job.JobID, &job.State, &leaseOwner, &leaseToken, &leaseExpiresAt); err != nil {
			return nil, err
		}
		if leaseOwner.Valid {
			job.LeaseOwner = leaseOwner.String
		}
		if leaseToken.Valid {
			job.LeaseToken = leaseToken.String
		}
		if leaseExpiresAt.Valid {
			expiresAt := leaseExpiresAt.Time
			job.LeaseExpiresAt = &expiresAt
		}
		result[job.JobID] = job
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func sourceInputDatabaseNow(ctx context.Context, transaction pgx.Tx) (time.Time, error) {
	var now time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read database clock for source input lease check: %w", err)
	}
	return now, nil
}

func sourceInputHasLiveWitness(
	witnesses []sourceInputLeaseWitness,
	jobsByID map[string]sourceInputJobRow,
	now time.Time,
) bool {
	for _, witness := range witnesses {
		job, exists := jobsByID[witness.JobID]
		if exists && job.State == string(jobs.StateRunning) && job.LeaseOwner == witness.LeaseOwner &&
			job.LeaseToken == witness.LeaseToken && job.LeaseExpiresAt != nil && job.LeaseExpiresAt.After(now) {
			// Cancellation is deliberately ignored for GC: a running worker can
			// still own an open descriptor until terminal cancellation is acked.
			return true
		}
	}
	return false
}

func rollbackSourceInputJobProbe(ctx context.Context, transaction pgx.Tx) error {
	if _, err := transaction.Exec(ctx, `ROLLBACK TO SAVEPOINT source_input_job_probe`); err != nil {
		return fmt.Errorf("roll back partial nonblocking source input job probe: %w", err)
	}
	if _, err := transaction.Exec(ctx, `RELEASE SAVEPOINT source_input_job_probe`); err != nil {
		return fmt.Errorf("release source input job probe savepoint: %w", err)
	}
	return nil
}

type sourceInputScanner interface {
	Scan(dest ...any) error
}

func sourceInputByProducerTx(ctx context.Context, transaction pgx.Tx, jobID, token string) (SourceInputReservation, error) {
	return scanSourceInputReservation(transaction.QueryRow(ctx, sourceInputReservationSelect+`
		WHERE reservation.producer_job_id = $1::uuid AND reservation.producer_lease_token = $2::uuid
		FOR UPDATE OF reservation
	`, jobID, token))
}

func sourceInputByIDTx(ctx context.Context, transaction pgx.Tx, inputID string, lock bool) (SourceInputReservation, error) {
	query := sourceInputReservationSelect + ` WHERE reservation.input_id = $1::uuid`
	if lock {
		query += ` FOR UPDATE OF reservation`
	}
	return scanSourceInputReservation(transaction.QueryRow(ctx, query, inputID))
}

const sourceInputReservationSelect = `
	SELECT reservation.input_id::text, reservation.store_id::text, store.backend_key,
		reservation.producer_job_id::text, reservation.producer_lease_token::text,
		reservation.producer_lease_owner, reservation.reserved_bytes, reservation.object_key,
		reservation.state, reservation.sha256, reservation.ready_at, reservation.last_used_at
	FROM carlina.source_input_reservations AS reservation
	JOIN carlina.stores AS store ON store.store_id = reservation.store_id
`

func scanSourceInputReservation(row sourceInputScanner) (SourceInputReservation, error) {
	var reservation SourceInputReservation
	var sha256 sql.NullString
	var readyAt, lastUsedAt sql.NullTime
	err := row.Scan(
		&reservation.InputID,
		&reservation.StoreID,
		&reservation.BackendKey,
		&reservation.ProducerJobID,
		&reservation.ProducerLeaseToken,
		&reservation.ProducerLeaseOwner,
		&reservation.ReservedBytes,
		&reservation.ObjectKey,
		&reservation.State,
		&sha256,
		&readyAt,
		&lastUsedAt,
	)
	if err != nil {
		return SourceInputReservation{}, err
	}
	if sha256.Valid {
		reservation.SHA256 = sha256.String
	}
	if readyAt.Valid {
		ready := readyAt.Time
		reservation.ReadyAt = &ready
	}
	if lastUsedAt.Valid {
		lastUsed := lastUsedAt.Time
		reservation.LastUsedAt = &lastUsed
	}
	return reservation, nil
}

func validSourceInputBackendKey(backendKey string) bool {
	return identifierPattern.MatchString(backendKey)
}

func validSourceInputReservationWitness(reservation SourceInputReservation) bool {
	if !uuidPattern.MatchString(reservation.InputID) || !uuidPattern.MatchString(reservation.StoreID) ||
		!uuidPattern.MatchString(reservation.ProducerJobID) || !uuidPattern.MatchString(reservation.ProducerLeaseToken) ||
		!validSourceInputBackendKey(reservation.BackendKey) || reservation.ReservedBytes <= 0 {
		return false
	}
	objectKey, err := storage.SourceInputObjectKey(reservation.InputID)
	return err == nil && objectKey == reservation.ObjectKey
}

func validSourceInputHoldWitness(hold SourceInputHold) bool {
	return uuidPattern.MatchString(hold.HoldID) && uuidPattern.MatchString(hold.InputID) &&
		uuidPattern.MatchString(hold.JobID) && uuidPattern.MatchString(hold.LeaseToken) &&
		hold.LeaseOwner != "" && hold.LeaseOwner == stringTrimmed(hold.LeaseOwner) &&
		len(hold.LeaseOwner) <= 200 && hold.Reservation.InputID == hold.InputID
}

func validSourceInputReclaimWitness(claim SourceInputReclaim) bool {
	if !uuidPattern.MatchString(claim.InputID) || !uuidPattern.MatchString(claim.ReclaimToken) || !validSourceInputBackendKey(claim.BackendKey) {
		return false
	}
	objectKey, err := storage.SourceInputObjectKey(claim.InputID)
	return err == nil && objectKey == claim.ObjectKey
}

func stringTrimmed(value string) string {
	return strings.TrimSpace(value)
}
