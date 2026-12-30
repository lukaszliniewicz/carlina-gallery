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
	linkErr := repository.linkPhotos(ctx, cutoff, 1000)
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
	return ended.RowsAffected(), errors.Join(linkErr, err, repository.removeLeftParts(ctx))
}

// linkPhotos finishes what the gallery did not come to when it stopped right after
// a photo was in the library. Otherwise nobody would know who has added the photo,
// and this person could not correct or delete it. It reads so many of them at a time.
func (repository *Repository) linkPhotos(ctx context.Context, cutoff time.Time, atOnce int) error {
	type photo struct{ UploadID, JobID, RevisionID string }
	var problems error
	for last := "00000000-0000-0000-0000-000000000000"; ; {
		rows, _ := repository.pool.Query(ctx, `
			SELECT intent.upload_id::text, COALESCE(ingest.job_id::text, ''), ingest.revision_id::text
			FROM carlina.upload_intents AS intent
			JOIN carlina.managed_ingests AS ingest ON ingest.library_id = intent.library_id AND ingest.idempotency_key = 'upload:' || intent.upload_id::text
			WHERE intent.destination_kind = 'managed_originals' AND intent.asset_id IS NULL AND intent.upload_id > $3::uuid
			  AND (intent.state = 'receiving' AND intent.updated_at < $1 OR intent.failure_code = $2)
			ORDER BY intent.upload_id LIMIT $4`, cutoff, failureExpired, last, atOnce)
		photos, err := pgx.CollectRows(rows, pgx.RowToStructByPos[photo])
		if err != nil {
			return errors.Join(problems, fmt.Errorf("read which uploads have a photo: %w", err))
		}
		if len(photos) == 0 {
			return problems
		}
		last = photos[len(photos)-1].UploadID
		for _, photo := range photos {
			if err := repository.linkPhoto(ctx, cutoff, photo.UploadID, photo.JobID, photo.RevisionID); err != nil {
				problems = errors.Join(problems, fmt.Errorf("link an upload with its photo: %w", err))
			}
		}
	}
}

func (repository *Repository) linkPhoto(ctx context.Context, cutoff time.Time, uploadID, jobID, revisionID string) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := lockInspection(ctx, transaction, jobID, revisionID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.upload_intents AS intent
		SET state = CASE revision.state WHEN 'pending_metadata' THEN 'inspecting' ELSE revision.state END,
			failure_code = CASE WHEN revision.state = 'failed' THEN 'inspection_failed' END,
			completed_at = CASE WHEN revision.state <> 'pending_metadata' THEN COALESCE(revision.inspected_at, clock_timestamp()) END,
			byte_length = ingest.byte_length, sha256 = ingest.sha256, detected_media_type = ingest.media_type,
			job_id = ingest.job_id, asset_id = ingest.asset_id, revision_id = ingest.revision_id, updated_at = clock_timestamp()
		FROM carlina.managed_ingests AS ingest JOIN carlina.asset_revisions AS revision ON revision.revision_id = ingest.revision_id
		WHERE intent.upload_id = $3::uuid AND intent.asset_id IS NULL
		  AND (intent.state = 'receiving' AND intent.updated_at < $1 OR intent.failure_code = $2)
		  AND ingest.library_id = intent.library_id AND ingest.idempotency_key = 'upload:' || intent.upload_id::text
		  AND revision.state IN ('pending_metadata', 'ready', 'failed')`, cutoff, failureExpired, uploadID); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}

// lockInspection has to come before an upload is linked with its photo, and says how
// far the photo is. A trigger tells the upload when the inspection ends, and it does
// not know the upload before. So whoever ends it waits, or has ended it already. They
// lock the job before the photo, and so does this.
func lockInspection(ctx context.Context, transaction pgx.Tx, jobID, revisionID string) (state string, err error) {
	if _, err := transaction.Exec(ctx, `SELECT FROM carlina.jobs WHERE job_id = NULLIF($1, '')::uuid FOR KEY SHARE`, jobID); err != nil {
		return "", fmt.Errorf("lock the inspection of a photo: %w", err)
	}
	err = transaction.QueryRow(ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id = $1::uuid FOR SHARE`, revisionID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	if err != nil {
		return "", fmt.Errorf("read the photo of an upload: %w", err)
	}
	return state, nil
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
