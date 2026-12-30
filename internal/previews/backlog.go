package previews

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
)

// Backlog is what goes over the whole library in the background: the photos that
// lack something, and the jobs that make it. A photo has at most one such job.
// A failed job stays as the record of the failure until somebody tries again.
type Backlog struct {
	Kind string // the kind of the jobs
	// With are the kinds of other jobs for the same photos. They count as failed, and
	// get another chance, together with these.
	With []string
	// Key and the ID of the photo are the idempotency key of its job.
	Key      string
	Priority int16
	// Incomplete selects the active photos that lack something, with their
	// asset_id, library_id, blob_id, revision_created_at and taken_at. It is a query
	// whose arguments the methods get. Whether the source is still permitted is left
	// to stillPermitted.
	Incomplete string
}

// stillPermitted is permitted as a sub-select. That makes PostgreSQL check one
// photo at a time. It would otherwise collect the sources of the whole library
// first, which takes seconds.
const stillPermitted = `(SELECT ` + permitted + `)`

// originalWithinReach leaves out photos whose folder cannot be read at the
// moment. They stay visible, but nobody can make a picture of them.
const originalWithinReach = `NOT EXISTS (
	SELECT FROM carlina.source_assets AS attached
	JOIN carlina.source_bindings AS source ON source.source_binding_id = attached.source_binding_id
	WHERE attached.asset_id = asset.asset_id AND (source.state <> 'active' OR source.unavailable_since IS NOT NULL))`

// Next returns photos for a queue that is nearly empty, the newest ones first. It
// leaves out photos that failed. complete says that there are none left because
// every photo has what it needs.
func (backlog Backlog) Next(ctx context.Context, transaction pgx.Tx, arguments ...any) (assetIDs []string, complete bool, err error) {
	var ready, unfinished int
	if err := transaction.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE state = 'running' OR available_at <= now()), count(*) FROM carlina.jobs
		WHERE state IN ('queued', 'waiting', 'running') AND kind = $1 AND priority = $2`, backlog.Kind, backlog.Priority).Scan(&ready, &unfinished); err != nil {
		return nil, false, err
	}
	if ready >= topUpBelow || unfinished >= maximumWaiting {
		return nil, false, nil
	}
	// The inner ORDER BY lets PostgreSQL go through the photos in their final order
	// and stop after enough of them, instead of checking the source of every one.
	rows, err := transaction.Query(ctx, fmt.Sprintf(`
		SELECT asset.asset_id::text
		FROM (%s ORDER BY taken_at DESC, asset_id) AS asset
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = asset.blob_id AND current_revision_blob.library_id = asset.library_id
		WHERE NOT EXISTS (
			SELECT FROM carlina.jobs AS job
			WHERE job.idempotency_key = '%s' || asset.asset_id
			  AND (job.finished_at IS NULL OR job.finished_at > asset.revision_created_at)
		  ) AND %s AND %s
		ORDER BY asset.taken_at DESC, asset.asset_id
		LIMIT %d`, backlog.Incomplete, backlog.Key, stillPermitted, originalWithinReach, MaximumRequest), arguments...)
	if err != nil {
		return nil, false, err
	}
	assetIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return assetIDs, err == nil && len(assetIDs) == 0, err
}

// Count returns how many photos lack something, by the rule of Next, and how many
// of them failed. A large number of waiting ones includes photos whose source is
// withdrawn or out of reach.
func (backlog Backlog) Count(ctx context.Context, pool *pgxpool.Pool, arguments ...any) (waiting, failed int, err error) {
	photos := `SELECT count(*)
		FROM (` + backlog.Incomplete + `) AS asset
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = asset.blob_id AND current_revision_blob.library_id = asset.library_id
		WHERE NOT EXISTS (
			SELECT FROM carlina.jobs AS job
			WHERE job.idempotency_key = '` + backlog.Key + `' || asset.asset_id
			  AND job.state = 'dead' AND job.finished_at > asset.revision_created_at
		  )`
	err = pool.QueryRow(ctx, photos, arguments...).Scan(&waiting)
	if err == nil && waiting > 0 && waiting <= permissionCheckLimit {
		err = pool.QueryRow(ctx, photos+` AND `+stillPermitted+` AND `+originalWithinReach, arguments...).Scan(&waiting)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("count waiting photos: %w", err)
	}
	err = pool.QueryRow(ctx, `
		SELECT count(DISTINCT asset.asset_id)
		FROM carlina.jobs AS job
		JOIN carlina.assets AS asset ON asset.asset_id = (job.payload ->> 'asset_id')::uuid
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		WHERE job.state = 'dead' AND job.kind = ANY($1::text[]) AND job.idempotency_key IS NOT NULL
		  AND asset.state = 'active' AND job.finished_at > revision.created_at`, append([]string{backlog.Kind}, backlog.With...)).Scan(&failed)
	if err != nil {
		return 0, 0, fmt.Errorf("count failed photos: %w", err)
	}
	return waiting, failed, nil
}

// Retry gives every photo that failed another chance. A job whose photo is gone in
// the meantime ends when it runs.
func (backlog Backlog) Retry(ctx context.Context, transaction pgx.Tx) error {
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'queued', priority = CASE WHEN kind = $1 THEN $2 ELSE priority END,
			available_at = now(), failure_count = 0, finished_at = NULL,
			cancel_requested_at = NULL, last_error_code = NULL, last_error_message = NULL, updated_at = now()
		WHERE job_id IN (
			SELECT job_id FROM carlina.jobs
			WHERE state = 'dead' AND (kind = $1 OR kind = ANY($3::text[])) AND idempotency_key IS NOT NULL
			-- The same order as in a request, so that the two cannot block each other.
			ORDER BY idempotency_key FOR UPDATE
		)`, backlog.Kind, backlog.Priority, backlog.With)
	return err
}

// Forget frees the keys of failed jobs. Those of photos that are gone would wait
// for a second chance for ever. A job that is still in the queue finds nothing to
// do and ends.
func (backlog Backlog) Forget(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs SET idempotency_key = NULL
		WHERE state = 'dead' AND idempotency_key IN (SELECT $2 || asset_id FROM unnest($1::uuid[]) AS asset_id)`, assetIDs, backlog.Key)
	return err
}
