//go:build integration

package database

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Vectors take hours to compute, and cost money with some models. The update has
// to keep them, and search goes on with the model that most libraries use.
func TestMigration136KeepsTheVectors(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := applyMigrationsThrough(t.Context(), pool, 135); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "previews")
	photo := gallery.AddPhoto(t, testsupport.Original{ObjectKey: "original", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Bytes: 1, Width: 3, Height: 2})
	// The triggers of the time ask for a job with a lease behind every row.
	if _, err := pool.Exec(t.Context(), `
		DO $$ DECLARE used uuid; other uuid; run uuid; BEGIN
			SET LOCAL session_replication_role = replica;
			INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, capabilities, state)
			VALUES ('used', 'openclip', 'Used', repeat('1', 64), '{}', 'active'), ('other', 'openclip', 'Other', repeat('2', 64), '{}', 'active');
			INSERT INTO carlina.embedding_spaces (provider_id, space_key, version, display_name, model_id, model_revision, dimension, native_dimension,
				adapter_contract, preprocessing_digest, input_recipe_key, input_format_key, definition_digest, state)
			SELECT provider_id, 'space', 1, provider_key, 'model', '1', 128, 128, 'test-v1', repeat('3', 64), 'catalogue', 'jpeg', md5(provider_key) || md5(provider_key), 'active'
			FROM carlina.embedding_provider_profiles;
			SELECT space_id INTO used FROM carlina.embedding_spaces WHERE display_name = 'used';
			SELECT space_id INTO other FROM carlina.embedding_spaces WHERE display_name = 'other';
			INSERT INTO carlina.embedding_runs (library_id, space_id, dimension, generation, state, created_by, enumeration_complete, targets_snapshotted_at,
				total_items, succeeded_items, processing_scope_version, allow_managed, disclosure_approved, processing_provider_config_digest, finished_at)
			SELECT library_id, used, 128, 1, 'ready', created_by, true, now(), 1, 1, 1, true, true, repeat('1', 64), now()
			FROM carlina.library_memberships RETURNING run_id INTO run;
			INSERT INTO carlina.library_embedding_bindings (library_id, run_id, space_id, activated_by)
			SELECT library_id, run_id, space_id, created_by FROM carlina.embedding_runs WHERE run_id = run;
			INSERT INTO carlina.embedding_facts (library_id, space_id, asset_id, revision_id, dimension, embedding, input_sha256, origin_run_id, origin_job_id,
				origin_lease_token, origin_actor_id, origin_processing_scope, provider_config_digest)
			SELECT revision.library_id, space.space_id, revision.asset_id, revision.revision_id, 128,
				(ARRAY[0.6, 0.8]::real[] || array_fill(0::real, ARRAY[126]))::vector, repeat('a', 64), run, run, run, run, '{}', repeat('1', 64)
			FROM carlina.asset_revisions AS revision, carlina.embedding_spaces AS space;
			INSERT INTO carlina.jobs (queue, kind) VALUES ('embedding', 'embedding.asset');
		END $$`); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(t.Context(), pool, 136); err != nil {
		t.Fatal(err)
	}
	var model string
	var unused, enabled, same bool
	var vectors, jobs int
	if err := pool.QueryRow(t.Context(), `
		SELECT space.display_name, (SELECT unused_since IS NOT NULL FROM carlina.embedding_spaces WHERE display_name = 'other'),
			(SELECT enabled AND changed_by = $2::uuid FROM carlina.library_search WHERE library_id = $3::uuid),
			(SELECT count(*) FROM carlina.photo_vectors WHERE revision_id = $1::uuid),
			(SELECT bool_and(embedding <-> (ARRAY[0.6, 0.8]::real[] || array_fill(0::real, ARRAY[126]))::halfvec < 0.001) FROM carlina.photo_vectors),
			(SELECT count(*) FROM carlina.jobs WHERE queue = 'embedding')
		FROM carlina.installation JOIN carlina.embedding_spaces AS space ON space.space_id = search_space_id`,
		photo.RevisionID, gallery.UserID, gallery.LibraryID).Scan(&model, &unused, &enabled, &vectors, &same, &jobs); err != nil {
		t.Fatal(err)
	}
	if model != "used" || !unused || !enabled || vectors != 2 || !same || jobs != 0 {
		t.Fatalf("model %q, other unused %t, library on %t, %d vectors, unchanged %t, %d jobs", model, unused, enabled, vectors, same, jobs)
	}
}
