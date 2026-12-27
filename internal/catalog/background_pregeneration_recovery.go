package catalog

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	backgroundPregenerationRecoveryInvalidPayload = "background_pregeneration.invalid_payload"
	backgroundPregenerationRecoveryMissingLink    = "background_pregeneration.missing_coordinator"
	backgroundPregenerationRecoveryStale          = "background_pregeneration.stale_coordinator"
	backgroundPregenerationRecoveryLeaseExpired   = "background_pregeneration.lease_expired"
)

// ReapExpiredBackgroundPregeneration recovers the domain-owned leases that the
// generic job reaper intentionally skips. Each exact expired lease is handled
// in its own transaction.
func (repository *Repository) ReapExpiredBackgroundPregeneration(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, ErrBackgroundPregenerationInvalidInput
	}
	candidates, err := repository.jobs.ListExpiredDomainRecoveryJobs(ctx, "media", BackgroundPregenerationJobKind, limit)
	if err != nil {
		return 0, err
	}

	recoveredCount := 0
	for _, candidate := range candidates {
		tx, beginErr := repository.pool.Begin(ctx)
		if beginErr != nil {
			return recoveredCount, beginErr
		}

		var coordinatorID, libraryID string
		lookupErr := tx.QueryRow(ctx, `
			SELECT coordinator_id::text,library_id::text
			FROM carlina.library_background_pregeneration_jobs
			WHERE job_id=$1::uuid
		`, candidate.ID).Scan(&coordinatorID, &libraryID)
		linked := lookupErr == nil
		if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
			_ = tx.Rollback(ctx)
			return recoveredCount, lookupErr
		}

		coordinatorState := ""
		if linked {
			// Wake and profile replacement take this library lock before current
			// profile or coordinator locks. Keep the same order while recovering.
			if _, err = tx.Exec(ctx,
				`SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
				"media.derivative_background_pregeneration:"+libraryID,
				derivativeSchedulingSeed,
			); err != nil {
				_ = tx.Rollback(ctx)
				return recoveredCount, err
			}
			var lockedCoordinatorID, lockedLibraryID string
			lookupErr = tx.QueryRow(ctx, `
				SELECT coordinator_id::text,library_id::text,state
				FROM carlina.library_background_pregeneration_jobs
				WHERE job_id=$1::uuid
				FOR UPDATE
			`, candidate.ID).Scan(&lockedCoordinatorID, &lockedLibraryID, &coordinatorState)
			if errors.Is(lookupErr, pgx.ErrNoRows) {
				linked = false
			} else if lookupErr != nil {
				_ = tx.Rollback(ctx)
				return recoveredCount, lookupErr
			} else {
				coordinatorID, libraryID = lockedCoordinatorID, lockedLibraryID
			}
		}

		var payload struct {
			CoordinatorID string `json:"coordinator_id"`
		}
		payloadValid := json.Unmarshal(candidate.Payload, &payload) == nil && uuidPattern.MatchString(payload.CoordinatorID)
		validLink := linked && payloadValid && payload.CoordinatorID == coordinatorID
		failure := jobs.Failure{
			Code:      backgroundPregenerationRecoveryInvalidPayload,
			Message:   "invalid background pregeneration coordinator payload",
			Retryable: false,
		}
		if !linked {
			failure.Code = backgroundPregenerationRecoveryMissingLink
			failure.Message = "background pregeneration coordinator is missing"
		} else if validLink && coordinatorState == "queued" {
			failure = jobs.Failure{
				Code:      backgroundPregenerationRecoveryLeaseExpired,
				Message:   "background pregeneration worker lease expired",
				Retryable: true,
			}
		} else if validLink {
			failure.Code = backgroundPregenerationRecoveryStale
			failure.Message = "background pregeneration coordinator is no longer queued"
		}

		recovered, recoverErr := repository.jobs.RecoverExpiredDomainJobTx(
			ctx,
			tx,
			candidate.ID,
			"media",
			BackgroundPregenerationJobKind,
			candidate.IdempotencyKey,
			failure,
		)
		if recoverErr != nil {
			_ = tx.Rollback(ctx)
			if errors.Is(recoverErr, jobs.ErrLeaseLost) {
				continue
			}
			return recoveredCount, recoverErr
		}

		if linked && (recovered.State == jobs.StateDead || recovered.State == jobs.StateCancelled) {
			if _, err = tx.Exec(ctx, `
				UPDATE carlina.library_background_pregeneration_jobs
				SET state='cancelled',updated_at=clock_timestamp()
				WHERE coordinator_id=$1::uuid AND state IN ('queued','running')
			`, coordinatorID); err != nil {
				_ = tx.Rollback(ctx)
				return recoveredCount, err
			}
			if err = repository.WakeBackgroundPregeneration(ctx, tx, libraryID); err != nil {
				_ = tx.Rollback(ctx)
				return recoveredCount, err
			}
		}

		if err = tx.Commit(ctx); err != nil {
			return recoveredCount, err
		}
		recoveredCount++
	}
	return recoveredCount, nil
}
