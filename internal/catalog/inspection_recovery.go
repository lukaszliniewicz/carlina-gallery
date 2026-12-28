package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// codeLeaseExpired is the failure of an inspection whose worker was gone. A photo at
// which this happens again and again is given up, because it can be the reason.
const codeLeaseExpired = "media.lease_expired"

// ReapExpiredInspections recovers expired media inspection leases using the
// same retry policy as ordinary inspection failures. Each exact lease and its
// terminal revision projection are committed in one transaction.
func (repository *Repository) ReapExpiredInspections(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, fmt.Errorf("media inspection recovery limit must be between 1 and 1000")
	}

	candidates, err := repository.jobs.ListExpiredDomainRecoveryJobs(ctx, "media", "media.inspect", limit)
	if err != nil {
		return 0, err
	}

	failure := jobs.Failure{
		Code:      codeLeaseExpired,
		Message:   "media inspection worker lease expired",
		Retryable: true,
	}
	count := 0
	for _, candidate := range candidates {
		tx, err := repository.pool.Begin(ctx)
		if err != nil {
			return count, err
		}

		_, err = func() (jobs.Job, error) {
			defer rollback(tx)

			if err := lockInspectedSource(ctx, tx, candidate.ID); err != nil {
				return jobs.Job{}, err
			}
			if _, err := repository.jobs.LockExpiredDomainJobTx(ctx, tx, candidate.ID, "media", "media.inspect", candidate.IdempotencyKey); err != nil {
				return jobs.Job{}, err
			}
			recovered, recoverErr := repository.jobs.RecoverExpiredDomainJobTx(
				ctx, tx, candidate.ID, "media", "media.inspect", candidate.IdempotencyKey, failure,
			)
			if recoverErr != nil {
				return jobs.Job{}, recoverErr
			}
			if recovered.State == jobs.StateDead {
				if err := markInspectionFailedTx(ctx, tx, candidate.ID, media.InspectionVersion, failure.Code); err != nil {
					return jobs.Job{}, err
				}
			}
			if err := tx.Commit(ctx); err != nil {
				return jobs.Job{}, fmt.Errorf("commit expired media inspection recovery: %w", err)
			}
			return recovered, nil
		}()
		if err != nil {
			if errors.Is(err, jobs.ErrLeaseLost) {
				continue
			}
			return count, err
		}
		count++
	}
	return count, nil
}
