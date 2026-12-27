package jobs

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// CancelTx ends a running job whose result nobody needs any more, for example
// because its photo went to the trash.
func (repository *Repository) CancelTx(ctx context.Context, transaction pgx.Tx, lease Lease) (Job, error) {
	job, err := repository.lockLiveLease(ctx, transaction, lease)
	if err != nil {
		return Job{}, err
	}
	return repository.cancelLockedJob(ctx, transaction, job)
}
