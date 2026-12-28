//go:build integration

package source

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// folderPhoto is a photo in the Nextcloud folder of one member of a library, and
// another member who looks at it.
type folderPhoto struct {
	createGrantBindingLockFixture
	pool        *pgxpool.Pool
	coordinator *Coordinator
	browser     *catalog.BrowserCatalog
	file        discoveredObject
	assetID     string
	viewerID    string
}

func openFolderPhoto(t *testing.T) *folderPhoto {
	t.Helper()
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	size, modifiedAt := int64(128), time.Date(2024, time.May, 6, 7, 8, 9, 0, time.UTC)
	photo := &folderPhoto{
		createGrantBindingLockFixture: newCreateGrantBindingLockFixture(t, ctx, pool), pool: pool,
		file: discoveredObject{ExternalID: "fileid:7", IdentityKind: "fileid", Path: "/Existing/photo.jpg", Name: "photo.jpg",
			MediaType: "image/jpeg", ETag: `"first"`, ContentLength: &size, ModifiedAt: &modifiedAt},
	}
	photo.coordinator = &Coordinator{repository: photo.sources}
	store, err := storage.NewLocalStore("folder-photo", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if photo.browser, err = catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store}); err != nil {
		t.Fatal(err)
	}
	photo.scan(t, photo.file)
	if err := pool.QueryRow(ctx, `
		WITH viewer AS (
			INSERT INTO carlina.users (username, display_name) VALUES ('folder-photo-viewer', 'Viewer') RETURNING user_id
		), member AS (
			INSERT INTO carlina.library_memberships (library_id, user_id, role) SELECT $1::uuid, user_id, 'viewer' FROM viewer
		)
		SELECT user_id::text FROM viewer`, photo.libraryID).Scan(&photo.viewerID); err != nil {
		t.Fatal(err)
	}
	photo.assetID = importWithoutFile(t, pool, photo.storeID, photo.file.Path)
	return photo
}

// scan applies one listing of the folder. The next one does not wait for the
// photos of this one.
func (photo *folderPhoto) scan(t *testing.T, files ...discoveredObject) {
	t.Helper()
	step, err := photo.sources.acquireStep(t.Context(), photo.session, photo.bindingID, "folder-photo-scan")
	if err != nil {
		t.Fatal(err)
	}
	listing := append([]discoveredObject{{ExternalID: "fileid:1", IdentityKind: "fileid", Path: "/Existing", Name: "Existing",
		ETag: `"folder"`, IsCollection: true}}, files...)
	scan, err := photo.sources.applyStep(t.Context(), step, listing, 0, testDAVBinding{})
	if err != nil || scan.State != "completed" {
		t.Fatalf("scan the folder = %+v, %v", scan, err)
	}
	if _, err := photo.pool.Exec(t.Context(), `
		UPDATE carlina.source_preparations SET state = 'cancelled', completed_at = clock_timestamp() WHERE state = 'queued'`); err != nil {
		t.Fatal(err)
	}
}

// importWithoutFile makes a photo from a scanned file as an import does, without
// reading the file.
func importWithoutFile(t *testing.T, pool *pgxpool.Pool, storeID, path string) (assetID string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `
		WITH file AS (
			UPDATE carlina.source_objects SET handled_version = version
			WHERE path = $2 RETURNING *, lpad(md5(path), 64, 'a') AS sha256
		), asset AS (
			INSERT INTO carlina.assets (asset_id, library_id, current_revision_id)
			SELECT gen_random_uuid(), library_id, gen_random_uuid() FROM file RETURNING *
		), attached AS (
			INSERT INTO carlina.source_assets (
				source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, asset_id)
			SELECT source_object_id, source_binding_id, source_grant_id, connector_account_id, asset.library_id, asset_id FROM file, asset
		), original AS (
			INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
			SELECT library_id, $1::uuid, 'source', 'sources/' || library_id || '/' || sha256, sha256, content_length, media_type
			FROM file RETURNING *
		), job AS (
			INSERT INTO carlina.jobs (queue, kind, state, finished_at)
			VALUES ('media', 'media.inspect', 'succeeded', clock_timestamp()) RETURNING job_id
		), revision AS (
			INSERT INTO carlina.asset_revisions (
				revision_id, asset_id, library_id, blob_id, revision_number, source_filename, source_modified_at, media_type, byte_length, sha256,
				state, width, height, source_width, source_height, orientation, inspection_version, inspected_at, inspection_job_id)
			SELECT asset.current_revision_id, asset.asset_id, asset.library_id, original.blob_id, 1, file.name, file.modified_at,
				file.media_type, file.content_length, original.sha256, 'ready', 1, 1, 1, 1, 1, 'test', clock_timestamp(), job_id
			FROM file, asset, original, job
		)
		SELECT asset_id::text FROM asset`, storeID, path).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	return assetID
}

// assertVisible asks every place that decides whether somebody may see a photo.
func (photo *folderPhoto) assertVisible(t *testing.T, viewer, permitted bool) {
	t.Helper()
	page, err := photo.browser.Timeline(t.Context(), photo.viewerID, catalog.TimelineOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if (len(page.Items) == 1) != viewer {
		t.Errorf("the timeline shows %d photos, want visible=%t", len(page.Items), viewer)
	}
	var inDatabase bool
	if err := photo.pool.QueryRow(t.Context(), `SELECT carlina.asset_source_permitted($1::uuid)`, photo.assetID).Scan(&inDatabase); err != nil {
		t.Fatal(err)
	}
	if inDatabase != permitted {
		t.Errorf("the database permits the photo=%t, want %t", inDatabase, permitted)
	}
	if err := pgx.BeginFunc(t.Context(), photo.pool, func(tx pgx.Tx) error {
		return access.LockCurrentAssetSourceAuthority(t.Context(), tx, photo.assetID, photo.libraryID, "nextcloud_dav")
	}); (err == nil) != permitted {
		t.Errorf("work on the photo = %v, want permitted=%t", err, permitted)
	}
}

func TestEveryWayOfLosingAccessHidesThePhoto(t *testing.T) {
	const request = "folder-photo-access"
	for name, test := range map[string]struct {
		lose func(context.Context, *folderPhoto) error
		// onlyViewer: the others in the library keep the photo.
		onlyViewer bool
	}{
		"the viewer leaves the library": {onlyViewer: true, lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.RevokeMembership(ctx, photo.adminID, photo.libraryID, photo.viewerID, request)
		}},
		"the viewer is disabled": {onlyViewer: true, lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.DisableUser(ctx, photo.adminID, photo.viewerID, request)
		}},
		"the owner of the folder leaves the library": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.RevokeMembership(ctx, photo.adminID, photo.libraryID, photo.targetUserID, request)
		}},
		"the owner of the folder is disabled": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.DisableUser(ctx, photo.adminID, photo.targetUserID, request)
		}},
		"the account is disconnected": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.RevokeNextcloudConnector(ctx, photo.session, photo.connectorID, request)
		}},
		"the folder is disconnected": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.coordinator.RevokeGrant(ctx, photo.session, photo.bindingID, request)
		}},
		"the folder is not selected any more": {lose: func(ctx context.Context, photo *folderPhoto) error {
			if _, err := photo.identities.SetMembership(ctx, photo.adminID, photo.libraryID, photo.targetUserID, identity.SetMembershipInput{
				Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse,
			}, request); err != nil {
				return err
			}
			created, err := photo.coordinator.CreateSelectionPolicy(ctx, photo.session, photo.bindingID, CreateSelectionPolicyInput{
				Definition: SelectionDefinition{Name: "Nothing", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive},
			}, request)
			if err != nil {
				return err
			}
			_, err = photo.coordinator.ActivateSelectionPolicy(ctx, photo.session, photo.bindingID, created.Policy.ID, request)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			photo := openFolderPhoto(t)
			photo.assertVisible(t, true, true)
			// An outage before does not keep anything open.
			step, err := photo.sources.acquireStep(t.Context(), photo.session, photo.bindingID, request)
			if err != nil {
				t.Fatal(err)
			}
			if err := photo.coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrDAVForbidden), testDAVBinding{}); err != nil {
				t.Fatal(err)
			}
			photo.assertVisible(t, true, true)
			if err := test.lose(t.Context(), photo); err != nil {
				t.Fatal(err)
			}
			photo.assertVisible(t, false, test.onlyViewer)
		})
	}
}

func TestAPhotoDependsOnTheContentOfItsFileOnly(t *testing.T) {
	photo := openFolderPhoto(t)

	renamed := photo.file
	renamed.Path, renamed.Name, renamed.ETag = "/Existing/Holiday.jpg", "Holiday.jpg", `"renamed"`
	photo.scan(t, renamed)
	photo.assertVisible(t, true, true)
	var name string
	if err := photo.pool.QueryRow(t.Context(), `
		SELECT revision.source_filename FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		WHERE asset.asset_id = $1::uuid`, photo.assetID).Scan(&name); err != nil || name != "Holiday.jpg" {
		t.Fatalf("the renamed photo is called %q, %v", name, err)
	}

	edited, later := renamed, photo.file.ModifiedAt.Add(time.Hour)
	edited.ModifiedAt = &later
	photo.scan(t, edited)
	photo.assertVisible(t, false, false)
	photo.scan(t, renamed)
	photo.assertVisible(t, true, true)

	photo.scan(t)
	photo.assertVisible(t, false, false)
	photo.scan(t, photo.file)
	photo.assertVisible(t, true, true)
}

// The scan needs a new password. The photos do not.
func TestARefusedPasswordHidesNothing(t *testing.T) {
	photo := openFolderPhoto(t)
	step, err := photo.sources.acquireStep(t.Context(), photo.session, photo.bindingID, "folder-photo-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := photo.coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrUnauthorized), testDAVBinding{}); err != nil {
		t.Fatal(err)
	}
	photo.assertVisible(t, true, true)
	// Whoever is only a viewer now keeps showing the folder, as before.
	if _, err := photo.identities.SetMembership(t.Context(), photo.adminID, photo.libraryID, photo.targetUserID, identity.SetMembershipInput{
		Role: identity.MembershipRoleViewer, LocationPrecision: places.PrecisionCoarse,
	}, "folder-photo-password"); err != nil {
		t.Fatal(err)
	}
	photo.assertVisible(t, true, true)
}

// Every name that Nextcloud allows can be scanned, shown and opened as a folder.
func TestPhotosAndFoldersWithOddNames(t *testing.T) {
	photo := openFolderPhoto(t)
	const folder, name = "/Existing/ Cafe\u0301\t\\ ", "line\nbreak .jpg "
	lists := func(files ...discoveredObject) Scan {
		t.Helper()
		step, err := photo.sources.acquireStep(t.Context(), photo.session, photo.bindingID, "odd-names")
		if err != nil {
			t.Fatal(err)
		}
		if step.Directory != files[0].Path {
			t.Fatalf("the scan wants %q, not %q", step.Directory, files[0].Path)
		}
		scan, err := photo.sources.applyStep(t.Context(), step, files, 0, testDAVBinding{})
		if err != nil {
			t.Fatal(err)
		}
		return scan
	}
	inside := discoveredObject{ExternalID: "fileid:8", IdentityKind: "fileid", Path: folder, Name: strings.TrimPrefix(folder, "/Existing/"), IsCollection: true}
	lists(discoveredObject{ExternalID: "fileid:1", IdentityKind: "fileid", Path: "/Existing", Name: "Existing", IsCollection: true}, inside)
	moved := photo.file
	moved.Path, moved.Name = folder+"/"+name, name
	if scan := lists(inside, moved); scan.State != "completed" {
		t.Fatalf("scan = %+v", scan)
	}
	photo.assertVisible(t, true, true)
	place := strings.TrimPrefix(folder, "/Existing")
	for path, want := range map[string]string{"/": inside.Name, place: name} {
		page, err := photo.browser.Folders(t.Context(), photo.viewerID, catalog.FolderOptions{SourceID: photo.bindingID, Path: path})
		if err != nil || len(page.Entries) != 1 || page.Entries[0].Name != want {
			t.Errorf("folder %q = %+v, %v, want %q", path, page.Entries, err, want)
		}
	}
}
