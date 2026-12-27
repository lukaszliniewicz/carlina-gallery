package testsupport

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

// GiveTags leaves a photo with exactly these tags of people. It is for packages
// that internal/photochanges needs itself, and takes the same locks.
func GiveTags(ctx context.Context, pool *pgxpool.Pool, userID, sessionID, assetID string, tagIDs ...string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var entryID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&entryID); err != nil {
			return err
		}
		arguments := pgx.NamedArgs{"photo": assetID, "entry": entryID, "tags": append([]string{}, tagIDs...), "person": userID, "session": sessionID}
		for _, statement := range []string{
			`SELECT FROM carlina.assets WHERE asset_id = @photo::uuid FOR UPDATE`,
			`SELECT FROM carlina.taxonomy_states WHERE library_id = (SELECT library_id FROM carlina.assets WHERE asset_id = @photo::uuid) FOR SHARE`,
			`INSERT INTO carlina.user_tag_states (asset_id, library_id)
			SELECT asset_id, library_id FROM carlina.assets WHERE asset_id = @photo::uuid ON CONFLICT DO NOTHING`,
			`INSERT INTO carlina.user_tag_revision_members (user_tag_revision_id, asset_id, library_id, node_id)
			SELECT @entry::uuid, asset_id, library_id, tag_id FROM carlina.assets, unnest(@tags::uuid[]) AS tag_id WHERE asset_id = @photo::uuid`,
			`INSERT INTO carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id, observed_revision_id, generation,
				taxonomy_version_id, taxonomy_generation, supersedes_revision_id, created_by_user_id, created_by_session_id, request_id)
			SELECT @entry::uuid, asset_id, library_id, current_revision_id, state.generation + 1,
				taxonomy.active_taxonomy_version_id, taxonomy.generation, state.head_user_tag_revision_id, @person::uuid, @session::uuid, 'test'
			FROM carlina.assets JOIN carlina.user_tag_states AS state USING (asset_id, library_id)
			JOIN carlina.taxonomy_states AS taxonomy USING (library_id) WHERE asset_id = @photo::uuid`,
			`UPDATE carlina.user_tag_states AS state SET generation = entry.generation, head_user_tag_revision_id = entry.user_tag_revision_id,
				active_user_tag_revision_id = entry.user_tag_revision_id
			FROM carlina.user_tag_revisions AS entry
			WHERE state.asset_id = @photo::uuid AND entry.user_tag_revision_id = @entry::uuid`,
		} {
			if _, err := tx.Exec(ctx, statement, arguments); err != nil {
				return err
			}
		}
		return phototags.Refresh(ctx, tx, []string{assetID})
	})
}

// CheckPhotoTags compares the table that lists read with its definition. Photos
// that are just being read do not count: they are not shown yet.
func CheckPhotoTags(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	var wrong int
	if err := pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM ((TABLE carlina.photo_tags_now EXCEPT TABLE carlina.photo_tags)
			UNION ALL (TABLE carlina.photo_tags EXCEPT TABLE carlina.photo_tags_now)) AS tag
		JOIN carlina.assets AS asset ON asset.asset_id = tag.asset_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'`).Scan(&wrong); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 {
		t.Errorf("%d tags in the table of the lists are not what they should be", wrong)
	}
}
