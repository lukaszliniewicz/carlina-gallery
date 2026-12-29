//go:build integration

package database

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Somebody has paid for these results, and lists and search show them.
func TestMigration153KeepsWhatModelsHaveSeen(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := applyMigrationsThrough(t.Context(), pool, 152); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "previews")
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
	changed := gallery.AddPhoto(t, testsupport.Original{Name: "b.jpg"})
	// The triggers of the time ask for a run with a lease behind every row.
	if _, err := pool.Exec(t.Context(), `
		DO $$ DECLARE run uuid := gen_random_uuid(); submission uuid := gen_random_uuid(); BEGIN
			SET LOCAL session_replication_role = replica;
			INSERT INTO carlina.analysis_runs (run_id, access_id, library_id, request_key, request_digest, definition, manifest, manifest_hash,
				taxonomy_version_id, item_count, batch_size, max_in_flight, lease_seconds)
			SELECT run, run, library_id, 'run', repeat('a', 64), '{"model": "example"}', '{}', repeat('a', 64), run, 2, 1, 1, 30 FROM carlina.libraries;
			INSERT INTO carlina.analysis_submissions (submission_id, run_id, batch_id, request_key, request_digest, receipt, publication_generation, created_at)
			VALUES (submission, run, run, 'one', repeat('a', 64), '{}', 1, '2026-01-02 03:04:05Z');
			INSERT INTO carlina.analysis_component_results (item_id, run_id, batch_id, submission_id, component, result, publication_generation)
			SELECT asset.asset_id, run, run, submission, component, result::jsonb, 1
			FROM carlina.assets AS asset, (VALUES
				('tags', '{"source": "model", "status": "ok", "data": {"status": "ok", "assertions": [{"node_id": "00000000-0000-4000-8000-000000000001"}], "proposals": [{"label": "Harbour"}]}}'),
				('caption', '{"source": "model", "status": "failed"}'),
				('ocr', '{"source": "model", "status": "ok", "data": {"status": "ok", "assessment": "readable", "text": "Fish\nmarket", "languages": []}}'),
				('landmarks', '{"source": "model", "status": "ok", "data": {"status": "ok", "candidates": [{"name": "Old lighthouse"}, {"name": "New bridge"}]}}')
			) AS seen (component, result);
			INSERT INTO carlina.analysis_asset_component_heads (asset_id, revision_id, library_id, component, item_id, generation)
			SELECT asset.asset_id, asset.current_revision_id, asset.library_id, component, item_id, 1
			FROM carlina.analysis_component_results JOIN carlina.assets AS asset ON asset.asset_id = item_id;
		END $$`); err != nil {
		t.Fatal(err)
	}
	gallery.ReplaceOriginal(t, changed.AssetID, testsupport.Original{Name: "b.jpg", SHA256: fmt.Sprintf("%064d", 7)})
	if err := applyMigrationsThrough(t.Context(), pool, 153); err != nil {
		t.Fatal(err)
	}
	rows, _ := pool.Query(t.Context(), `
		SELECT concat_ws(' | ', asset_id = $1::uuid AND revision_id = $2::uuid, detail, text, tag_ids, proposed, model, shown, entry_id, made_at AT TIME ZONE 'UTC')
		FROM carlina.photo_descriptions ORDER BY detail`, photo.AssetID, photo.RevisionID)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"t | landmarks | Old lighthouse\nNew bridge | {} | {} | example | t | 2026-01-02 03:04:05",
		"t | tags |  | {00000000-0000-4000-8000-000000000001} | {Harbour} | example | t | 2026-01-02 03:04:05",
		"t | text | Fish\nmarket | {} | {} | example | t | 2026-01-02 03:04:05",
	}
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
