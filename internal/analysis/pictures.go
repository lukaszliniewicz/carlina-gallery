package analysis

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// validPicture reports whether an analysis can be given previews of this size.
func validPicture(size media.PreviewSize) bool {
	return size == media.PreviewMedium || size == media.PreviewLarge
}

// readyPicture returns the preview that an analysis of a revision gets, or
// ErrInputNotReady.
func readyPicture(ctx context.Context, tx pgx.Tx, revisionID string, size media.PreviewSize) (previews.File, error) {
	picture, err := previews.Find(ctx, tx, revisionID, size)
	if errors.Is(err, previews.ErrNotFound) || (err == nil && picture.Bytes > MaxInputBytes) {
		return previews.File{}, ErrInputNotReady
	}
	return picture, safeDB(err)
}

// sortOutPicturesTx lets the photos of a run wait that have no picture yet, and
// puts those back into the queue that have one. It asks for the missing pictures
// every time, which changes nothing for those that are on their way. A photo whose
// picture cannot be made, or is too large to be sent, has failed.
//
// The caller has locked the photos of the run.
func sortOutPicturesTx(ctx context.Context, tx pgx.Tx, run runRecord) error {
	rows, err := tx.Query(ctx, `
		SELECT item.asset_id::text, item.job_id::text, COALESCE(picture.byte_length, 0)
		FROM carlina.analysis_run_items AS item
		JOIN carlina.jobs AS job ON job.job_id = item.job_id AND job.state IN ('queued', 'waiting')
		LEFT JOIN carlina.previews AS picture ON picture.revision_id = item.revision_id AND picture.size = $2
		WHERE item.run_id = $1::uuid
		ORDER BY item.asset_id`, run.ID, run.Picture)
	if err != nil {
		return safeDB(err)
	}
	var ready, waiting, failed, tooLarge, missing []string
	jobOf := map[string]string{}
	var assetID, jobID string
	var length int64
	if _, err = pgx.ForEachRow(rows, []any{&assetID, &jobID, &length}, func() error {
		switch {
		case length == 0:
			missing = append(missing, assetID)
			jobOf[assetID] = jobID
		case length > MaxInputBytes:
			tooLarge = append(tooLarge, jobID)
		default:
			ready = append(ready, jobID)
		}
		return nil
	}); err != nil {
		return safeDB(err)
	}
	for photos := range slices.Chunk(missing, previews.MaximumRequest) {
		states, err := previews.Request(ctx, tx, photos, run.Picture == media.PreviewLarge, previews.PriorityAI)
		if err != nil {
			return safeDB(err)
		}
		for _, photo := range photos {
			if states[photo] == previews.Failed {
				failed = append(failed, jobOf[photo])
			} else {
				waiting = append(waiting, jobOf[photo])
			}
		}
	}
	for _, change := range []struct {
		jobs        []string
		state, code string
	}{
		{ready, "queued", ""},
		{waiting, "waiting", "analysis.input_pending"},
		{failed, "dead", "analysis.input_failed"},
		{tooLarge, "dead", "analysis.input_too_large"},
	} {
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = $2, last_error_code = NULLIF($3, ''), last_error_message = NULL,
				finished_at = CASE WHEN $2 = 'dead' THEN clock_timestamp() END, updated_at = clock_timestamp()
			WHERE job_id = ANY($1::uuid[]) AND state <> $2`, change.jobs, change.state, change.code); err != nil {
			return safeDB(err)
		}
	}
	return nil
}
