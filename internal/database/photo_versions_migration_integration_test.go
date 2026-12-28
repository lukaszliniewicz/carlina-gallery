//go:build integration

package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The update may not show a photo that was hidden because its file has another
// content by now, and may not fetch the others again.
func TestMigration124KnowsWhatPhotosWereMadeFrom(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 123); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "photo-versions")
	// An account was disconnected and its folder was not.
	if _, err := pool.Exec(ctx, `
		WITH account AS (
			INSERT INTO carlina.connector_accounts (user_id, provider, server_url, external_subject, login_name, state, revoked_at)
			VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.com', 'person', 'person', 'revoked', clock_timestamp())
			RETURNING connector_account_id
		)
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		SELECT connector_account_id, $2::uuid, '/Photos' FROM account`, gallery.UserID, gallery.LibraryID); err != nil {
		t.Fatal(err)
	}
	// Columns of that time, which photos of today do without.
	if _, err := pool.Exec(ctx, `
		ALTER TABLE carlina.source_bindings
			ALTER COLUMN root_fingerprint SET DEFAULT repeat('a', 64),
			ALTER COLUMN local_root_directory_fingerprint SET DEFAULT repeat('b', 64)`); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for number, test := range []struct {
		change  string
		visible bool
	}{
		{change: "", visible: true},
		{change: `UPDATE carlina.source_objects AS file SET name = 'renamed.jpg'`, visible: true},
		{change: `UPDATE carlina.source_objects AS file SET content_length = 2`, visible: false},
		{change: `UPDATE carlina.source_objects AS file SET modified_at = clock_timestamp()`, visible: false},
	} {
		photo := gallery.AddFolderPhoto(t, testsupport.Original{
			SHA256: strings.Repeat(string(rune('a'+number)), 64), Bytes: 1, Width: 1, Height: 1})
		want[photo.AssetID] = test.visible
		if test.change == "" {
			continue
		}
		if _, err := pool.Exec(ctx, test.change+`
			FROM carlina.source_assets AS attached
			WHERE attached.source_object_id = file.source_object_id AND attached.asset_id = $1::uuid`, photo.AssetID); err != nil {
			t.Fatal(err)
		}
	}
	// The same content was imported again under another name.
	if _, err := pool.Exec(ctx, `
		ALTER TABLE carlina.source_materializations DROP CONSTRAINT source_materializations_materialization_job_id_key;
		INSERT INTO carlina.source_materializations (source_object_id, asset_id, library_id, requested_by, materialization_job_id,
			source_etag, source_byte_length, source_media_type, source_name, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, state, failure_code, completed_at)
		SELECT source_object_id, asset_id, library_id, requested_by, materialization_job_id,
			source_etag, source_byte_length, source_media_type, 'renamed.jpg', source_binding_id, selection_policy_id,
			selection_generation, selection_digest, 'failed', 'test', clock_timestamp()
		FROM carlina.source_materializations`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_bindings WHERE kind = 'nextcloud_dav'`).Scan(&state); err != nil || state != "revoked" {
		t.Fatalf("the folder of a disconnected account is %q, %v", state, err)
	}
	for assetID, visible := range want {
		var got, imported bool
		if err := pool.QueryRow(ctx, `
			SELECT carlina.asset_source_permitted($1::uuid), EXISTS (
				SELECT FROM carlina.source_materializations
				WHERE asset_id = $1::uuid AND state = 'cached' AND source_version IS NOT NULL)`, assetID).Scan(&got, &imported); err != nil {
			t.Fatal(err)
		}
		if got != visible || !imported {
			t.Errorf("photo visible=%t imported=%t, want visible=%t and its import kept", got, imported, visible)
		}
	}
}
