//go:build integration

package database

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Pages, lists and search read tables and views. If all that stay have the same rows
// without the old runs, a gallery that was used with them looks the same.
func TestMigration175ChangesNothingThatPeopleSee(t *testing.T) {
	const number = 175
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Before 153, the results of the runs were what people saw.
	if err := applyMigrationsThrough(t.Context(), pool, 152); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "previews")
	session := gallery.SignIn(t, gallery.UserID)
	var photos []string
	for _, name := range []string{"seen.jpg", "corrected.jpg", "replaced.jpg"} {
		photos = append(photos, gallery.AddPhoto(t, testsupport.Original{Name: name}).AssetID)
	}
	// The triggers of the time ask for a lease behind every row.
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		for _, statement := range []string{`
			INSERT INTO carlina.analysis_access_grants (access_id, library_id, user_id, auth_revision, token_hash, destination, picture, allow_managed,
				approved_sources, approved_external, created_at, expires_at)
			SELECT @run::uuid, library_id, @person::uuid, 1, repeat('a', 64), 'A model', 'medium', TRUE, '[]', TRUE, '2026-01-01Z', '2026-01-02Z' FROM carlina.libraries`, `
			INSERT INTO carlina.analysis_runs (run_id, access_id, library_id, request_key, request_digest, definition, manifest, manifest_hash,
				taxonomy_version_id, item_count, batch_size, max_in_flight, lease_seconds)
			SELECT @run::uuid, @run::uuid, library_id, 'run', repeat('a', 64), '{"model": "example"}', '{}', repeat('a', 64), @run::uuid, 3, 1, 1, 30 FROM carlina.libraries`, `
			INSERT INTO carlina.analysis_run_states (run_id) VALUES (@run::uuid)`, `
			INSERT INTO carlina.jobs (job_id, queue, kind, payload, attempt_count, state, finished_at)
			SELECT asset_id, 'analysis-' || replace(@run, '-', ''), 'analysis-asset-v1', jsonb_build_object('item_id', asset_id), 1, 'succeeded', now() FROM carlina.assets`, `
			INSERT INTO carlina.job_attempts (job_id, attempt_number, lease_token, worker_id, status, finished_at)
			SELECT asset_id, 1, gen_random_uuid(), 'a model', 'succeeded', now() FROM carlina.assets`, `
			INSERT INTO carlina.analysis_run_items (item_id, run_id, library_id, ordinal, asset_id, revision_id, source_attachment_generation, job_id)
			SELECT asset_id, @run::uuid, library_id, row_number() OVER (), asset_id, current_revision_id, 0, asset_id FROM carlina.assets`, `
			INSERT INTO carlina.analysis_submissions (submission_id, run_id, batch_id, request_key, request_digest, receipt, publication_generation)
			VALUES (@run::uuid, @run::uuid, @run::uuid, 'one', repeat('a', 64), '{}', 1)`, `
			INSERT INTO carlina.analysis_component_results (item_id, run_id, batch_id, submission_id, component, result, publication_generation)
			SELECT asset_id, @run::uuid, @run::uuid, @run::uuid, component, jsonb_build_object('source', 'model', 'status', 'ok', 'data', data), 1
			FROM carlina.assets, (
				SELECT 'tags', jsonb_build_object('status', 'ok', 'assertions', jsonb_build_array(jsonb_build_object('node_id', node_id)))
				FROM carlina.taxonomy_stable_nodes WHERE node_key = 'subject.food'
				UNION ALL VALUES ('caption', '{"status": "ok", "text": "Lunch"}'::jsonb),
					('ocr', '{"status": "ok", "assessment": "readable", "text": "Fish market", "languages": []}'),
					('landmarks', '{"status": "ok", "candidates": [{"name": "Old lighthouse"}, {"name": "New bridge"}]}')
			) AS seen (component, data)`, `
			INSERT INTO carlina.analysis_asset_component_heads (asset_id, revision_id, library_id, component, item_id, generation)
			SELECT asset_id, current_revision_id, library_id, component, item_id, 1
			FROM carlina.analysis_component_results JOIN carlina.assets ON asset_id = item_id`, `
			INSERT INTO carlina.analysis_review_revisions (review_revision_id, asset_id, revision_id, library_id, generation, user_id, session_id,
				request_key, request_digest, snapshot)
			SELECT @run::uuid, asset_id, current_revision_id, library_id, 1, @person::uuid, @session::uuid, 'one', repeat('a', 64),
				'{"caption_override": "Our soup", "blocked_landmark_names": ["new bridge"]}'
			FROM carlina.assets WHERE asset_id = @corrected::uuid`, `
			INSERT INTO carlina.analysis_review_states (asset_id, library_id, generation, head_id)
			SELECT asset_id, library_id, 1, @run::uuid FROM carlina.assets WHERE asset_id = @corrected::uuid`,
		} {
			if _, err := tx.Exec(t.Context(), statement, pgx.NamedArgs{
				"run": "00000000-0000-4000-8000-000000000001", "person": session.UserID, "session": session.SessionID, "corrected": photos[1],
			}); err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gallery.ReplaceOriginal(t, photos[2], testsupport.Original{Name: "replaced.jpg", SHA256: strings.Repeat("b", 64)})
	if err := applyMigrationsThrough(t.Context(), pool, number-1); err != nil {
		t.Fatal(err)
	}
	// Programs of the time have kept the table of tags, and have jobs of their own.
	if _, err := pool.Exec(t.Context(), `
		WITH job AS (INSERT INTO carlina.jobs (queue, kind) VALUES ('test', 'test.other'))
		INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now`); err != nil {
		t.Fatal(err)
	}

	query := func(statement string, arguments ...any) string {
		t.Helper()
		var found string
		if err := pool.QueryRow(t.Context(), statement, arguments...).Scan(&found); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
		return found
	}
	if got, want := query(`
		SELECT string_agg(concat_ws(' ', number, detail, NULLIF(text, ''), (SELECT string_agg(origin, ' ') FROM carlina.photo_tags AS tag WHERE tag.asset_id = seen.asset_id AND detail = 'tags')),
			', ' ORDER BY number, detail)
		FROM carlina.photo_descriptions AS seen JOIN unnest($1::uuid[]) WITH ORDINALITY AS photo (asset_id, number) USING (asset_id)
		WHERE shown AND revision_id = (SELECT current_revision_id FROM carlina.assets AS asset WHERE asset.asset_id = seen.asset_id)`, photos),
		"1 caption Lunch, 1 landmarks Old lighthouse\nNew bridge, 1 tags ai, 1 text Fish market, 2 caption Lunch, 2 landmarks Old lighthouse\nNew bridge, 2 tags ai, 2 text Fish market"; got != want {
		t.Fatalf("before the migration, models have seen %q, want %q", got, want)
	}

	everything := func() map[string]string {
		t.Helper()
		rows, _ := pool.Query(t.Context(), `
			SELECT relname::text FROM pg_class
			WHERE relnamespace = 'carlina'::regnamespace AND relkind IN ('r', 'p', 'v', 'm') AND relname <> 'schema_migrations'`)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]string{}
		for _, name := range names {
			// The jobs of the runs, which have the IDs of the photos here, go too.
			found[name] = query(`
				SELECT coalesce(string_agg(entry::text, E'\n' ORDER BY entry::text), '') FROM `+pgx.Identifier{"carlina", name}.Sanitize()+` AS entry
				WHERE to_jsonb(entry) ->> 'job_id' IS NULL OR to_jsonb(entry) ->> 'job_id' <> ALL ($1::text[])`, photos)
		}
		return found
	}
	before := everything()
	if err := applyMigrationsThrough(t.Context(), pool, number); err != nil {
		t.Fatal(err)
	}
	after := everything()
	maps.DeleteFunc(before, func(name, _ string) bool { return strings.HasPrefix(name, "analysis_") })
	if got, want := slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)); !slices.Equal(got, want) {
		t.Errorf("there are %q, want %q", got, want)
	}
	for name, rows := range before {
		if after[name] != rows {
			t.Errorf("%s was\n%s\nand is\n%s", name, rows, after[name])
		}
	}
	if left := query(`SELECT count(*)::text FROM carlina.jobs WHERE job_id = ANY ($1::uuid[])`, photos); left != "0" {
		t.Errorf("%s jobs of the runs are left", left)
	}
}
