// Package photos keeps the list of all photos that can be shown, and which of the
// faces of people are in one of them.
package photos

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

// listed says which photos belong into carlina.listed_photos, and with what. The
// columns are in the order of the table. Whether a person may see the source is
// not part of it.
//
// The date is what a clock showed where the photo was taken: as somebody has
// corrected it, or by the camera, the name of the file or the file itself.
//
// A photo that somebody moves to the trash or back is at once where it is going.
// One that is being deleted for good is listed until it is gone, because the
// deletion can fail.
const listed = `
	SELECT asset.asset_id, revision.revision_id, COALESCE(source_asset.source_binding_id, asset.library_id) AS origin_id,
		source_object.folder_id, revision.source_filename AS name, asset.created_at AS added_at,
		COALESCE(correction.captured_local, revision.captured_local, revision.name_date, file.taken_at,
			asset.created_at AT TIME ZONE 'UTC' - interval '2000 years') AS taken_at,
		CASE WHEN correction.captured_local IS NOT NULL THEN CASE WHEN correction.day_only THEN 'corrected day' ELSE 'correction' END
			WHEN revision.captured_local IS NOT NULL THEN 'camera'
			WHEN revision.name_date IS NOT NULL THEN CASE WHEN revision.name_date_is_day THEN 'day in name' ELSE 'name' END
			WHEN file.taken_at IS NOT NULL THEN 'file'
			ELSE 'import' END AS taken_from,
		CASE WHEN correction.captured_local IS NOT NULL THEN correction.offset_minutes
			WHEN revision.captured_local IS NOT NULL THEN revision.captured_offset_minutes
			WHEN revision.name_date IS NULL
				THEN (EXTRACT(EPOCH FROM file.taken_at - revision.source_modified_at AT TIME ZONE 'UTC') / 60)::smallint
			END AS taken_offset,
		LEAST(2.5, GREATEST(0.5, revision.width::real / revision.height))::real AS proportion,
		CASE WHEN asset.state NOT IN ('active', 'restore_pending') THEN asset.trashed_at END AS trashed_at
	FROM carlina.assets AS asset
	JOIN carlina.libraries AS library ON library.library_id = asset.library_id
	JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
	JOIN carlina.blobs AS original
	  ON original.blob_id = revision.blob_id AND (original.state = 'available' OR asset.state = 'purge_pending')
	CROSS JOIN LATERAL (SELECT revision.source_modified_at AT TIME ZONE library.time_zone AS taken_at) AS file
	LEFT JOIN carlina.capture_date_correction_states AS correction_state ON correction_state.asset_id = asset.asset_id
	LEFT JOIN carlina.capture_date_correction_revisions AS correction
	  ON correction.correction_revision_id = correction_state.active_correction_revision_id
	LEFT JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = asset.asset_id
	LEFT JOIN carlina.source_objects AS source_object ON source_object.source_object_id = source_asset.source_object_id
	LEFT JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source_asset.source_binding_id
	LEFT JOIN carlina.source_selection_decisions AS source_selection_decision
	  ON source_selection_decision.source_object_id = source_asset.source_object_id
	 AND source_selection_decision.policy_id = source_binding.active_policy_id
	WHERE ` + access.ListedStateSQL + `
	  AND CASE WHEN source_asset.asset_id IS NULL THEN original.purpose = 'original' ELSE ` + access.ListedFileSQL + ` END`

const columns = `asset_id, revision_id, origin_id, folder_id, name, added_at, taken_at, taken_from, taken_offset, proportion, trashed_at`

// refreshLimit is how many photos Repair puts right in one transaction.
const refreshLimit = 1000

// Refresh brings the list up to date with some photos. Whoever changes anything
// that the list depends on calls it in the same transaction, after the change.
func Refresh(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	return refresh(ctx, transaction, `asset_id = ANY($1::uuid[])`, assetIDs)
}

// RefreshFiles is Refresh for the photos of some files.
func RefreshFiles(ctx context.Context, transaction pgx.Tx, fileIDs []string) error {
	return refresh(ctx, transaction, `asset_id IN (SELECT asset_id FROM carlina.source_assets WHERE source_object_id = ANY($1::uuid[]))`, fileIDs)
}

// RefreshSources is Refresh for all photos of some sources.
func RefreshSources(ctx context.Context, transaction pgx.Tx, sourceIDs []string) error {
	return refresh(ctx, transaction, `asset_id IN (SELECT asset_id FROM carlina.source_assets WHERE source_binding_id = ANY($1::uuid[]))`, sourceIDs)
}

func refresh(ctx context.Context, transaction pgx.Tx, chosen string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Two transactions can change different things about one photo. With this lock
	// the second one waits, and then sees what the first one has changed.
	rows, _ := transaction.Query(ctx, `
		SELECT asset_id::text FROM carlina.assets WHERE `+chosen+` ORDER BY asset_id FOR NO KEY UPDATE`, ids)
	assetIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("lock photos for their list: %w", err)
	}
	// PostgreSQL keeps the order of this many joins. With the IDs themselves it
	// begins with these photos, and with a subquery it would read all there are.
	if _, err := transaction.Exec(ctx, `
		WITH wanted AS MATERIALIZED (
			`+listed+` AND asset.asset_id = ANY($1::uuid[])
		), gone AS (
			DELETE FROM carlina.listed_photos AS photo
			WHERE asset_id = ANY($1::uuid[]) AND NOT EXISTS (SELECT FROM wanted WHERE wanted.asset_id = photo.asset_id)
		)
		INSERT INTO carlina.listed_photos AS photo (`+columns+`)
		SELECT * FROM wanted
		ON CONFLICT (asset_id) DO UPDATE
		SET (`+columns+`) = ROW (EXCLUDED.*)
		WHERE photo IS DISTINCT FROM EXCLUDED`, assetIDs); err != nil {
		return fmt.Errorf("bring the list of photos up to date: %w", err)
	}
	// Somebody who changes people locks their faces in the same order.
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.person_faces AS face SET origin_id = changed.origin_id
		FROM (
			SELECT face.face_id, photo.origin_id FROM carlina.person_faces AS face
			LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = face.asset_id AND photo.trashed_at IS NULL
			WHERE face.asset_id = ANY($1::uuid[]) AND face.origin_id IS DISTINCT FROM photo.origin_id
			ORDER BY face.face_id FOR NO KEY UPDATE OF face
		) AS changed
		WHERE face.face_id = changed.face_id`, assetIDs); err != nil {
		return fmt.Errorf("bring the faces in photos up to date: %w", err)
	}
	return nil
}

// Differences returns photos for which the list or their faces are wrong. There are
// none, unless somebody has forgotten to call Refresh.
func Differences(ctx context.Context, database interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) ([]string, error) {
	rows, err := database.Query(ctx, `
		SELECT asset_id::text FROM (`+listed+`) AS wanted
		FULL JOIN carlina.listed_photos AS present USING (asset_id)
		WHERE wanted IS DISTINCT FROM present
		UNION
		SELECT face.asset_id::text FROM carlina.person_faces AS face
		LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = face.asset_id AND photo.trashed_at IS NULL
		WHERE face.origin_id IS DISTINCT FROM photo.origin_id
		ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("compare the list of photos: %w", err)
	}
	differences, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("compare the list of photos: %w", err)
	}
	return differences, nil
}

// RefreshFileDates is Refresh for the photos of a library whose date comes from the file.
// The time zone of the library decides which one that is. They can be many, so each page
// of them has a transaction of its own.
func RefreshFileDates(ctx context.Context, pool *pgxpool.Pool, libraryID string) error {
	last := "00000000-0000-0000-0000-000000000000"
	for {
		rows, _ := pool.Query(ctx, `
			SELECT asset_id::text FROM carlina.listed_photos JOIN carlina.assets USING (asset_id)
			WHERE library_id = $1::uuid AND taken_from = 'file' AND asset_id > $2::uuid
			ORDER BY asset_id LIMIT $3`, libraryID, last, refreshLimit)
		assetIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("list the photos with the date of their file: %w", err)
		}
		if len(assetIDs) == 0 {
			return nil
		}
		if err := refreshInTurn(ctx, pool, assetIDs); err != nil {
			return err
		}
		last = assetIDs[len(assetIDs)-1]
	}
}

// Repair corrects the list and returns how many photos were wrong.
func Repair(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	differences, err := Differences(ctx, pool)
	if err != nil {
		return 0, err
	}
	for assetIDs := range slices.Chunk(differences, refreshLimit) {
		if err := refreshInTurn(ctx, pool, assetIDs); err != nil {
			return 0, err
		}
	}
	return len(differences), nil
}

// refreshInTurn is Refresh in transactions of its own. They hold nothing while they wait
// for somebody who is changing one of the photos and may want another one next.
func refreshInTurn(ctx context.Context, pool *pgxpool.Pool, assetIDs []string) error {
	var free []string
	if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
		rows, err := transaction.Query(ctx, `
			SELECT asset_id::text FROM carlina.assets WHERE asset_id = ANY($1::uuid[]) FOR NO KEY UPDATE SKIP LOCKED`, assetIDs)
		if err != nil {
			return fmt.Errorf("lock photos for their list: %w", err)
		}
		if free, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("lock photos for their list: %w", err)
		}
		return Refresh(ctx, transaction, free)
	}); err != nil {
		return err
	}
	for _, assetID := range assetIDs {
		if slices.Contains(free, assetID) {
			continue
		}
		if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
			return Refresh(ctx, transaction, []string{assetID})
		}); err != nil {
			return err
		}
	}
	return nil
}
