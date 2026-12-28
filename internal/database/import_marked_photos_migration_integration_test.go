//go:build integration

package database

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// Imports that are under way during the update say afterwards which source they
// are for. A choice of folders that applies has not failed.
func TestMigration132CarriesOnWithWhatIsUnderWay(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := applyMigrationsThrough(t.Context(), pool, 131); err != nil {
		t.Fatal(err)
	}
	// Only what the migration reads. Everything around it is left out.
	if _, err := pool.Exec(t.Context(), `
		DO $$ DECLARE source uuid := gen_random_uuid(); applies uuid := gen_random_uuid(); import uuid; BEGIN
			SET LOCAL session_replication_role = replica;
			INSERT INTO carlina.source_bindings (source_binding_id, library_id, kind, nextcloud_source_grant_id, root_reference, runtime_available, active_policy_id, created_by)
			VALUES (source, gen_random_uuid(), 'nextcloud_dav', source, '/Photos', true, applies, gen_random_uuid());
			INSERT INTO carlina.jobs (queue, kind, payload) VALUES ('source', 'source.materialize', '{"materialization_id": "x"}') RETURNING job_id INTO import;
			INSERT INTO carlina.source_materializations (source_object_id, source_binding_id, asset_id, library_id, requested_by, materialization_job_id,
				source_etag, source_byte_length, source_media_type, source_name, selection_policy_id, selection_generation, selection_digest)
			VALUES (gen_random_uuid(), source, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), import,
				'"1"', 1, 'image/jpeg', 'photo.jpg', applies, 1, repeat('1', 64));
			INSERT INTO carlina.source_selection_activation_work (source_binding_id, policy_id, previous_policy_id, expected_selection_generation,
				expected_authority_revision, actor_user_id, actor_session_id, request_id, state, job_id, completed_at, failure_code)
			SELECT source, policy, gen_random_uuid(), 1, 1, gen_random_uuid(), gen_random_uuid(), name, 'failed', gen_random_uuid(), now(), 'source.failed'
			FROM (VALUES ('applies', applies), ('never applied', gen_random_uuid())) AS choice(name, policy);
		END $$`); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(t.Context(), pool, 132); err != nil {
		t.Fatal(err)
	}
	var named bool
	var choices string
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT payload = jsonb_build_object('materialization_id', 'x', 'source_id', source_binding_id) FROM carlina.jobs WHERE kind = 'source.materialize'),
			(SELECT string_agg(concat_ws(': ', request_id, state, failure_code), ', ' ORDER BY request_id) FROM carlina.source_selection_activation_work)
		FROM carlina.source_bindings`).Scan(&named, &choices); err != nil {
		t.Fatal(err)
	}
	if want := "applies: completed, never applied: failed: source.failed"; !named || choices != want {
		t.Fatalf("the import names its source: %t; choices of folders are %q, want %q", named, choices, want)
	}
}
