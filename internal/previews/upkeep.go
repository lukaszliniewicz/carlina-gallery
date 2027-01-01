package previews

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	// cleanUpBatch is how many files one transaction removes, and jobBatch how many
	// jobs. To find the last jobs takes a second in a large library, so there are few
	// searches.
	cleanUpBatch = 100
	jobBatch     = 1000
	// keepFull is how long a picture in full size stays. It is as large as all others of
	// the photo together, and made again in a second.
	keepFull = 30 * 24 * time.Hour
)

// backlog has the photos that lack a picture they should have, by the rule of missing.
// The arguments are those of backlogArguments.
var backlog = Backlog{Kind: JobKind, Key: "preview:", Priority: PriorityRest, Incomplete: `
	SELECT asset.asset_id, asset.library_id, revision.blob_id,
		revision.created_at AS revision_created_at, COALESCE(revision.captured_local AT TIME ZONE 'UTC', asset.created_at) AS taken_at
	FROM carlina.assets AS asset
	LEFT JOIN carlina.previews AS small
	  ON small.revision_id = asset.current_revision_id AND small.size = 'small' AND small.made_with >= $1::integer
	  AND (NOT $3::boolean OR (small.format, small.quality) = ($4::text, $5::text))
	LEFT JOIN carlina.previews AS medium
	  ON medium.revision_id = asset.current_revision_id AND medium.size = 'medium' AND medium.made_with >= $1::integer
	  AND (NOT $3::boolean OR (medium.format, medium.quality) = ($4::text, $5::text))
	LEFT JOIN carlina.previews AS large
	  ON large.revision_id = asset.current_revision_id AND large.size = 'large'
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND (small.size IS NULL OR medium.size IS NULL OR large.made_with < $1::integer OR ($2::boolean AND large.size IS NULL)
	    OR ($3::boolean AND (large.format, large.quality) <> ($4::text, $6::text)))`}

func backlogArguments(chosen Settings) []any {
	return []any{
		chosen.Round, chosen.LargeInAdvance, chosen.RemakeOthers,
		chosen.Format, chosen.For(media.PreviewSmall).Quality, chosen.Quality,
	}
}

// countOthers returns how many active photos have a picture of another format or
// quality than the chosen one that stays as it is.
func countOthers(ctx context.Context, database interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, chosen Settings) (others int, err error) {
	if chosen.RemakeOthers {
		return 0, nil
	}
	err = database.QueryRow(ctx, `
		SELECT count(DISTINCT preview.asset_id)
		FROM carlina.previews AS preview
		JOIN carlina.assets AS asset ON asset.asset_id = preview.asset_id AND asset.current_revision_id = preview.revision_id
		WHERE asset.state = 'active' AND preview.size <> 'full' AND preview.made_with >= $1
		  AND (preview.format, preview.quality) <> ($2::text, CASE preview.size WHEN 'large' THEN $3::text ELSE $4::text END)`,
		chosen.Round, chosen.Format, chosen.Quality, chosen.For(media.PreviewSmall).Quality).Scan(&others)
	if err != nil {
		return 0, fmt.Errorf("count previews of another format or quality: %w", err)
	}
	return others, nil
}

// TopUp adds photos to a queue that is nearly empty. It reports whether there was
// nothing to add because every photo has what it needs.
func (repository *Repository) TopUp(ctx context.Context) (complete bool, err error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return false, err
	}
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		var assetIDs []string
		if assetIDs, complete, err = backlog.Next(ctx, transaction, backlogArguments(chosen)...); err != nil {
			return err
		}
		_, err = Request(ctx, transaction, assetIDs, media.PreviewMedium, PriorityRest)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("top up previews: %w", err)
	}
	return complete, nil
}

// Status is what the settings page shows. The numbers count active photos of all
// libraries.
type Status struct {
	media.PreviewEncoding
	LargeInAdvance bool `json:"large_in_advance"`
	// Waiting photos lack a picture that they should have, see Backlog.Count.
	Waiting int `json:"waiting"`
	// Failed photos stay as they are until RetryFailed or MakeAgain is called.
	Failed int `json:"failed"`
	// Others have pictures of another format or quality, which stay until Remake is
	// called.
	Others int `json:"others"`
	// Photos is how many there are in all libraries.
	Photos int `json:"photos"`
}

func (repository *Repository) Status(ctx context.Context) (Status, error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return Status{}, err
	}
	status := Status{PreviewEncoding: chosen.PreviewEncoding, LargeInAdvance: chosen.LargeInAdvance}
	status.Waiting, status.Failed, err = backlog.Count(ctx, repository.pool, backlogArguments(chosen)...)
	if err == nil {
		status.Others, err = countOthers(ctx, repository.pool, chosen)
	}
	if err == nil {
		err = repository.pool.QueryRow(ctx, `SELECT count(*) FROM carlina.assets WHERE state = 'active' AND current_revision_id IS NOT NULL`).Scan(&status.Photos)
	}
	if err != nil {
		return Status{}, fmt.Errorf("previews: %w", err)
	}
	return status, nil
}

// RetryFailed gives every photo whose previews could not be made another chance.
func (repository *Repository) RetryFailed(ctx context.Context, actor settings.Actor) error {
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := settings.RequireAdministrator(ctx, transaction, actor); err != nil {
			return err
		}
		return backlog.Retry(ctx, transaction)
	})
	if err != nil {
		return fmt.Errorf("retry failed previews: %w", err)
	}
	return nil
}

// CleanUp removes files that nothing refers to any more once they are due, pictures in full
// size after a month, and finished jobs of every kind after a week. deleteFile returns no error for a file that is
// already gone. Files that cannot be deleted stay on the list for another hour.
//
// It stops at the end of its time and reports whether it was done by then. After
// all previews were made again, hundreds of thousands of files are due at once.
func (repository *Repository) CleanUp(
	ctx context.Context, end time.Time, deleteFile func(ctx context.Context, storeKey, objectKey string) error,
) (complete bool, err error) {
	if err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		return files.Remove(ctx, transaction, `preview_id IN (
			SELECT preview_id FROM carlina.previews WHERE size = 'full' AND created_at < now() - $1::interval
			LIMIT $2 FOR UPDATE SKIP LOCKED)`, keepFull, cleanUpBatch)
	}); err != nil {
		return false, fmt.Errorf("remove old previews in full size: %w", err)
	}
	var postponed int
	for deleted := cleanUpBatch; deleted == cleanUpBatch && time.Now().Before(end); {
		var failed int
		if deleted, failed, err = repository.deleteFiles(ctx, end, deleteFile); err != nil {
			return false, fmt.Errorf("delete preview files: %w", err)
		}
		postponed += failed
	}
	for deleted := jobBatch; deleted == jobBatch && time.Now().Before(end); {
		if deleted, err = repository.jobs.DeleteFinished(ctx, jobBatch); err != nil {
			return false, err
		}
	}
	complete = time.Now().Before(end)
	if postponed > 0 {
		return complete, fmt.Errorf("%d preview files could not be deleted", postponed)
	}
	return complete, nil
}

func (repository *Repository) deleteFiles(
	ctx context.Context, end time.Time, deleteFile func(ctx context.Context, storeKey, objectKey string) error,
) (seen, failed int, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		type file struct{ StoreID, StoreKey, ObjectKey string }
		rows, err := transaction.Query(ctx, `
			SELECT file.store_id::text, store.backend_key, file.object_key
			FROM carlina.preview_files_to_delete AS file
			JOIN carlina.stores AS store ON store.store_id = file.store_id
			WHERE file.delete_after <= now()
			ORDER BY file.delete_after LIMIT $1
			FOR UPDATE OF file SKIP LOCKED`, cleanUpBatch)
		if err != nil {
			return err
		}
		files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
		if err != nil {
			return err
		}
		for _, due := range files {
			if seen > 0 && time.Now().After(end) {
				break
			}
			seen++
			statement := `DELETE FROM carlina.preview_files_to_delete WHERE store_id = $1::uuid AND object_key = $2`
			if err := deleteFile(ctx, due.StoreKey, due.ObjectKey); err != nil {
				failed++
				statement = `UPDATE carlina.preview_files_to_delete SET delete_after = now() + interval '1 hour' WHERE store_id = $1::uuid AND object_key = $2`
			}
			if _, err := transaction.Exec(ctx, statement, due.StoreID, due.ObjectKey); err != nil {
				return err
			}
		}
		return nil
	})
	return seen, failed, err
}
