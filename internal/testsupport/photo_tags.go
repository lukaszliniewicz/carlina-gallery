package testsupport

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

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
