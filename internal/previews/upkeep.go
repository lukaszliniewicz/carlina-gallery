package previews

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	// The queue gets more photos when fewer than topUpBelow can be made now, so
	// it never holds a whole library. Photos whose source does not answer keep
	// waiting in it. They hold up the others only when there are maximumWaiting.
	topUpBelow     = 50
	maximumWaiting = 1000
	// permissionCheckLimit is up to how many waiting photos the settings page
	// leaves out those whose source is withdrawn. Checking that for a whole
	// library would take seconds, every time the page refreshes its number.
	permissionCheckLimit = 5000
	// cleanUpBatch is how many files or jobs one transaction removes.
	cleanUpBatch = 100
)

// incomplete selects active photos that lack a picture they should have. $1 is
// the current round, $2 says whether every photo needs a large one. Whether the
// source is still permitted is left to stillPermitted.
const incomplete = `
	SELECT asset.asset_id, asset.library_id, asset.current_revision_id, revision.blob_id,
		revision.created_at AS revision_created_at, COALESCE(revision.captured_local AT TIME ZONE 'UTC', asset.created_at) AS taken_at
	FROM carlina.assets AS asset
	LEFT JOIN carlina.previews AS small
	  ON small.revision_id = asset.current_revision_id AND small.size = 'small' AND small.made_with >= $1::integer
	LEFT JOIN carlina.previews AS medium
	  ON medium.revision_id = asset.current_revision_id AND medium.size = 'medium' AND medium.made_with >= $1::integer
	LEFT JOIN carlina.previews AS large
	  ON large.revision_id = asset.current_revision_id AND large.size = 'large'
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND (small.size IS NULL OR medium.size IS NULL OR large.made_with < $1::integer OR ($2::boolean AND large.size IS NULL))`

// stillPermitted is permitted as a sub-select. That makes PostgreSQL check one
// photo at a time. It would otherwise collect the sources of the whole library
// first, which takes seconds.
const stillPermitted = `(SELECT ` + permitted + `)`

// TopUp adds photos to a queue that is nearly empty, the newest ones first.
// It leaves out photos whose previews could not be made. It reports whether
// there was nothing to add because every photo has what it needs.
func (repository *Repository) TopUp(ctx context.Context) (complete bool, err error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return false, err
	}
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		var ready, unfinished int
		if err := transaction.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE state = 'running' OR available_at <= now()), count(*) FROM carlina.jobs
			WHERE state IN ('queued', 'waiting', 'running') AND kind = '`+JobKind+`' AND priority = $1`, priorityRest).Scan(&ready, &unfinished); err != nil {
			return err
		}
		if ready >= topUpBelow || unfinished >= maximumWaiting {
			return nil
		}
		rows, err := transaction.Query(ctx, topUpQuery, chosen.Round, chosen.LargeInAdvance, MaximumRequest)
		if err != nil {
			return err
		}
		assetIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		complete = len(assetIDs) == 0
		_, err = Request(ctx, transaction, assetIDs, false, priorityRest)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("top up previews: %w", err)
	}
	return complete, nil
}

// originalWithinReach leaves out photos whose folder cannot be read at the
// moment. They stay visible, but nobody can make a picture of them.
const originalWithinReach = `NOT EXISTS (
	SELECT FROM carlina.source_assets AS attached
	JOIN carlina.source_bindings AS source ON source.source_binding_id = attached.source_binding_id
	WHERE attached.asset_id = asset.asset_id AND (source.state <> 'active' OR source.unavailable_since IS NOT NULL))`

// The inner ORDER BY lets PostgreSQL go through the photos in their final order
// and stop after enough of them, instead of checking the source of every one.
const topUpQuery = `
	SELECT asset.asset_id::text
	FROM (` + incomplete + ` ORDER BY taken_at DESC, asset_id) AS asset
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = asset.blob_id AND current_revision_blob.library_id = asset.library_id
	WHERE NOT EXISTS (
		SELECT FROM carlina.jobs AS job
		WHERE job.idempotency_key = 'preview:' || asset.asset_id
		  AND (job.finished_at IS NULL OR job.finished_at > asset.revision_created_at)
	  ) AND ` + stillPermitted + ` AND ` + originalWithinReach + `
	ORDER BY asset.taken_at DESC, asset.asset_id
	LIMIT $3`

// Status is what the settings page shows. The numbers count active photos of all
// libraries.
type Status struct {
	LargeInAdvance bool `json:"large_in_advance"`
	// Waiting photos lack a picture that they should have, by the rule of TopUp.
	// A large number includes photos whose source is withdrawn or out of reach.
	Waiting int `json:"waiting"`
	// Failed photos stay as they are until RetryFailed or MakeAgain is called.
	Failed int `json:"failed"`
}

func (repository *Repository) Status(ctx context.Context) (Status, error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return Status{}, err
	}
	status := Status{LargeInAdvance: chosen.LargeInAdvance}
	err = repository.pool.QueryRow(ctx, `SELECT count(*) `+waitingPhotos, chosen.Round, chosen.LargeInAdvance).Scan(&status.Waiting)
	if err == nil && status.Waiting > 0 && status.Waiting <= permissionCheckLimit {
		err = repository.pool.QueryRow(ctx, `SELECT count(*) `+waitingPhotos+` AND `+stillPermitted+` AND `+originalWithinReach, chosen.Round, chosen.LargeInAdvance).Scan(&status.Waiting)
	}
	if err != nil {
		return Status{}, fmt.Errorf("count waiting previews: %w", err)
	}
	err = repository.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.jobs AS job
		JOIN carlina.assets AS asset ON asset.asset_id = (job.payload ->> 'asset_id')::uuid
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		WHERE job.state = 'dead' AND job.kind = '`+JobKind+`' AND job.idempotency_key IS NOT NULL
		  AND asset.state = 'active' AND job.finished_at > revision.created_at`).Scan(&status.Failed)
	if err != nil {
		return Status{}, fmt.Errorf("count failed previews: %w", err)
	}
	return status, nil
}

const waitingPhotos = `
	FROM (` + incomplete + `) AS asset
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = asset.blob_id AND current_revision_blob.library_id = asset.library_id
	WHERE NOT EXISTS (
		SELECT FROM carlina.jobs AS job
		WHERE job.idempotency_key = 'preview:' || asset.asset_id
		  AND job.state = 'dead' AND job.finished_at > asset.revision_created_at
	  )`

// RetryFailed gives every photo whose previews could not be made another chance.
// A job whose photo is gone in the meantime ends when it runs.
func (repository *Repository) RetryFailed(ctx context.Context, actor settings.Actor) error {
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := settings.RequireAdministrator(ctx, transaction, actor); err != nil {
			return err
		}
		_, err := transaction.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = 'queued', priority = $1, available_at = now(), failure_count = 0, finished_at = NULL,
				cancel_requested_at = NULL, last_error_code = NULL, last_error_message = NULL, updated_at = now()
			WHERE job_id IN (
				SELECT job_id FROM carlina.jobs
				WHERE state = 'dead' AND kind = '`+JobKind+`' AND idempotency_key IS NOT NULL
				-- The same order as in a request, so that the two cannot block each other.
				ORDER BY idempotency_key FOR UPDATE
			)`, priorityRest)
		return err
	})
	if err != nil {
		return fmt.Errorf("retry failed previews: %w", err)
	}
	return nil
}

// CleanUp removes files that nothing refers to any more once they are due, and
// finished jobs after a day. deleteFile returns no error for a file that is
// already gone. Files that cannot be deleted stay on the list for another hour.
//
// It stops at the end of its time and reports whether it was done by then. After
// all previews were made again, hundreds of thousands of files are due at once.
func (repository *Repository) CleanUp(
	ctx context.Context, end time.Time, deleteFile func(ctx context.Context, storeKey, objectKey string) error,
) (complete bool, err error) {
	var postponed int
	for deleted := cleanUpBatch; deleted == cleanUpBatch && time.Now().Before(end); {
		var failed int
		if deleted, failed, err = repository.deleteFiles(ctx, end, deleteFile); err != nil {
			return false, fmt.Errorf("delete preview files: %w", err)
		}
		postponed += failed
	}
	for deleted := cleanUpBatch; deleted == cleanUpBatch && time.Now().Before(end); {
		if deleted, err = repository.deleteJobs(ctx); err != nil {
			return false, fmt.Errorf("delete finished preview jobs: %w", err)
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

// deleteJobs leaves a failed job in place as long as its photo exists, because
// it is the record of the failure.
func (repository *Repository) deleteJobs(ctx context.Context) (int, error) {
	deleted, err := repository.pool.Exec(ctx, `
		DELETE FROM carlina.jobs WHERE job_id IN (
			SELECT job.job_id FROM carlina.jobs AS job
			WHERE job.kind = '`+JobKind+`' AND job.updated_at < now() - interval '1 day'
			  AND (job.state IN ('succeeded', 'cancelled') OR (job.state = 'dead' AND job.idempotency_key IS NULL))
			  AND NOT EXISTS (SELECT FROM carlina.source_input_holds AS hold WHERE hold.job_id = job.job_id)
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)`, cleanUpBatch)
	return int(deleted.RowsAffected()), err
}
