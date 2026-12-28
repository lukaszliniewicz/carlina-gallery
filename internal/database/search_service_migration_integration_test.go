//go:build integration

package database

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestMigration192RemovesTheSearchService(t *testing.T) {
	for name, test := range map[string]struct{ search, next, wantSearch, wantNext string }{
		"it answers searches":              {"service", "", "", ""},
		"another model is about to follow": {"service", "other", "other", ""},
		"it is about to follow":            {"other", "service", "other", ""},
		"it is only connected":             {"other", "", "other", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			if err := applyMigrationsThrough(t.Context(), pool, 191); err != nil {
				t.Fatal(err)
			}
			gallery := testsupport.NewGallery(t, pool, "previews")
			gallery.AddPhoto(t, testsupport.Original{ObjectKey: "original", Bytes: 1, Width: 3, Height: 2})
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, capabilities, state)
				VALUES ('service', 'openclip', 'Service', repeat('1', 64), '{}', 'active'), ('other', 'llama_cpp', 'Other', repeat('2', 64), '{}', 'active')`)
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.embedding_spaces (provider_id, space_key, version, display_name, model_id, model_revision, dimension, native_dimension,
					adapter_contract, preprocessing_digest, input_recipe_key, input_format_key, definition_digest, state)
				SELECT provider_id, 'space', 1, provider_key, 'model', '1', 128, 128, 'test-v1', repeat('3', 64), 'catalogue', 'jpeg', md5(provider_key) || md5(provider_key), 'active'
				FROM carlina.embedding_provider_profiles`)
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding)
				SELECT revision_id, space_id, (ARRAY[1]::real[] || array_fill(0::real, ARRAY[127]))::halfvec FROM carlina.asset_revisions, carlina.embedding_spaces`)
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.consents (library_id, provider_id, provider_config_digest, given_by)
				SELECT $1::uuid, provider_id, config_digest, $2::uuid FROM carlina.embedding_provider_profiles`, gallery.LibraryID, gallery.UserID)
			testsupport.Exec(t, pool, `INSERT INTO carlina.library_search (library_id, enabled, changed_by) VALUES ($1::uuid, TRUE, $2::uuid)`, gallery.LibraryID, gallery.UserID)
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.settings (topic, value) VALUES ('ai', '{"providers": [{"key": "service", "kind": "openclip"}, {"key": "other", "kind": "llama_cpp"}]}')`)
			testsupport.Exec(t, pool, `INSERT INTO carlina.ai_provider_credentials (provider_key) VALUES ('service'), ('other')`)
			testsupport.Exec(t, pool, `
				UPDATE carlina.installation SET search_space_id = (SELECT space_id FROM carlina.embedding_spaces WHERE display_name = $1),
					next_search_space_id = (SELECT space_id FROM carlina.embedding_spaces WHERE display_name = $2)`, test.search, test.next)

			if err := applyMigrationsThrough(t.Context(), pool, 192); err != nil {
				t.Fatal(err)
			}
			var search, next, left string
			if err := pool.QueryRow(t.Context(), `
				SELECT COALESCE((SELECT display_name FROM carlina.embedding_spaces WHERE space_id = search_space_id), ''),
					COALESCE((SELECT display_name FROM carlina.embedding_spaces WHERE space_id = next_search_space_id), ''),
					concat_ws(' ', (SELECT string_agg(provider_key, ',') FROM carlina.embedding_provider_profiles),
						(SELECT string_agg(display_name, ',') FROM carlina.photo_vectors JOIN carlina.embedding_spaces USING (space_id)),
						(SELECT count(*) FROM carlina.consents), (SELECT string_agg(provider_key, ',') FROM carlina.ai_provider_credentials),
						(SELECT value ->> 'providers' || version FROM carlina.settings WHERE topic = 'ai'), (SELECT enabled FROM carlina.library_search))
				FROM carlina.installation`).Scan(&search, &next, &left); err != nil {
				t.Fatal(err)
			}
			if search != test.wantSearch || next != test.wantNext {
				t.Errorf("searches go to %q and then to %q", search, next)
			}
			if want := `other other 1 other [{"key": "other", "kind": "llama_cpp"}]2 t`; left != want {
				t.Errorf("left are %s, want %s", left, want)
			}
		})
	}
}
