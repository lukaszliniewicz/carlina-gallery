package upload

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// UnfinishedFor is how long an upload waits for somebody to go on with it. A
// request takes two hours at most and marks the upload and its file when it
// begins, so nothing that is older is in use.
const UnfinishedFor = 24 * time.Hour

const failureExpired = "expired"

// Expire ends the uploads that nobody has gone on with, and deletes what is left
// of them on this server. Nothing is deleted in Nextcloud: what has arrived there
// is found by the next scan. If the file is sent again, the upload goes on.
func (repository *Repository) Expire(ctx context.Context) (int64, error) {
	cutoff := repository.now().Add(-UnfinishedFor)
	// What has become a photo already is up to the import.
	ended, err := repository.pool.Exec(ctx, `
		UPDATE carlina.upload_intents
		SET state = 'failed', failure_code = $2, completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE state IN ('receiving', 'publishing', 'reconciling') AND materialization_id IS NULL AND updated_at < $1`,
		cutoff, failureExpired)
	if err != nil {
		err = fmt.Errorf("end the uploads that nobody has finished: %w", err)
	}
	if repository.spool != nil {
		err = errors.Join(err, repository.spool.RemoveUnused(ctx, cutoff))
	}
	return ended.RowsAffected(), errors.Join(err, repository.removeLeftParts(ctx))
}

// goOn marks an upload that is sent again, so that it does not expire meanwhile.
// One that has expired continues where it was.
func goOn(ctx context.Context, transaction pgx.Tx, uploadID string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.upload_intents
		SET state = CASE WHEN state <> 'failed' THEN state WHEN remote_outcome = 'verified' THEN 'reconciling' ELSE 'receiving' END,
			failure_code = NULL, completed_at = CASE WHEN state <> 'failed' THEN completed_at END, updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid`, uploadID); err != nil {
		return fmt.Errorf("go on with an upload: %w", err)
	}
	return nil
}
