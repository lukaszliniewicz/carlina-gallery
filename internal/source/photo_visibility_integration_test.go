//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// folderPhoto is a photo in the Nextcloud folder of one member of a library, and
// another member who looks at it.
type folderPhoto struct {
	createGrantBindingLockFixture
	pool        *pgxpool.Pool
	coordinator *Coordinator
	browser     *catalog.BrowserCatalog
	cloud       *FakeNextcloud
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
	photo := &folderPhoto{
		createGrantBindingLockFixture: newCreateGrantBindingLockFixture(t, ctx, pool), pool: pool, cloud: NewFakeNextcloud("/Existing"),
	}
	photo.cloud.Put("/Existing/photo.jpg", []byte("a photo"), time.Date(2024, time.May, 6, 7, 8, 9, 0, time.UTC))
	photo.coordinator, err = newCoordinatorWithBinder(photo.sources, anyPassword{pool}, testDAVBinder{client: photo.cloud}, CoordinatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore("folder-photo", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if photo.browser, err = catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil); err != nil {
		t.Fatal(err)
	}
	ScanNow(t, photo.coordinator)
	if err := pool.QueryRow(ctx, `
		WITH viewer AS (
			INSERT INTO carlina.users (username, display_name) VALUES ('folder-photo-viewer', 'Viewer') RETURNING user_id
		), member AS (
			INSERT INTO carlina.library_memberships (library_id, user_id, role) SELECT $1::uuid, user_id, 'viewer' FROM viewer
		)
		SELECT user_id::text FROM viewer`, photo.libraryID).Scan(&photo.viewerID); err != nil {
		t.Fatal(err)
	}
	photo.assetID = importWithoutFile(t, pool, photo.storeID, "/Existing/photo.jpg")
	return photo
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
	testsupport.Relist(t, pool, assetID)
	return assetID
}

// assertVisible asks every place that decides whether somebody may see a photo.
func (photo *folderPhoto) assertVisible(t *testing.T, viewer, permitted bool) {
	t.Helper()
	page, err := photolist.New(photo.pool).Page(t.Context(), photo.viewerID, photolist.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if (len(page.Photos) == 1) != viewer {
		t.Errorf("the list shows %d photos, want visible=%t", len(page.Photos), viewer)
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
			return photo.identities.RevokeMembership(ctx, identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, photo.viewerID, request)
		}},
		"the viewer is disabled": {onlyViewer: true, lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.DisableUser(ctx, photo.adminID, photo.viewerID, request)
		}},
		"the owner of the folder leaves the library": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.RevokeMembership(ctx, identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, photo.targetUserID, request)
		}},
		"the account is disconnected": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.identities.RevokeNextcloudConnector(ctx, photo.session, photo.connectorID, request)
		}},
		"the folder is disconnected": {lose: func(ctx context.Context, photo *folderPhoto) error {
			return photo.coordinator.RevokeGrant(ctx, photo.session, photo.bindingID, request)
		}},
		"the folder is not selected any more": {lose: func(ctx context.Context, photo *folderPhoto) error {
			if _, err := photo.identities.SetMembership(ctx, identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, photo.targetUserID, identity.SetMembershipInput{
				Role: identity.MembershipRoleManager, LocationPrecision: identity.LocationCoarse,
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
			photo.cloud.Fault = func(string, string) error { return nextcloud.ErrDAVForbidden }
			ScanNow(t, photo.coordinator)
			photo.assertVisible(t, true, true)
			if err := test.lose(t.Context(), photo); err != nil {
				t.Fatal(err)
			}
			photo.assertVisible(t, false, test.onlyViewer)
		})
	}
}

func TestAPhotoFollowsItsFile(t *testing.T) {
	photo := openFolderPhoto(t)
	photo.cloud.Move("/Existing/photo.jpg", "/Existing/Holiday.jpg")
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)
	var name string
	if err := photo.pool.QueryRow(t.Context(), `
		SELECT revision.source_filename FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		WHERE asset.asset_id = $1::uuid`, photo.assetID).Scan(&name); err != nil || name != "Holiday.jpg" {
		t.Fatalf("the renamed photo is called %q, %v", name, err)
	}

	photo.cloud.Put("/Existing/Holiday.jpg", []byte("an edited photo"), time.Now())
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)

	restore := photo.cloud.Remove("/Existing/Holiday.jpg")
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, false, false)
	restore()
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)
}

// Switching an account off keeps the person out and takes nothing away from the
// others. Scans wait, and go on without another step when it is on again.
func TestASwitchedOffAccountKeepsItsPhotos(t *testing.T) {
	photo := openFolderPhoto(t)
	const request = "folder-photo-off"
	setRole := func(userID, role string) {
		t.Helper()
		if _, err := photo.identities.SetMembership(t.Context(), identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, userID,
			identity.SetMembershipInput{Role: role}, request); err != nil {
			t.Fatal(err)
		}
	}
	setRole(photo.targetUserID, identity.MembershipRoleOwner)
	setRole(photo.adminID, identity.MembershipRoleManager)
	if err := photo.identities.DisableUser(t.Context(), photo.adminID, photo.targetUserID, request); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("the only owner of the library can be switched off: %v", err)
	}
	setRole(photo.adminID, identity.MembershipRoleOwner)
	if err := photo.identities.DisableUser(t.Context(), photo.adminID, photo.targetUserID, request); err != nil {
		t.Fatal(err)
	}
	photo.assertVisible(t, true, true)
	photo.cloud.Put("/Existing/new.jpg", []byte("a new photo"), time.Now())
	photo.cloud.Requests()
	files := func() (count int, paused bool) {
		t.Helper()
		if err := photo.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.source_objects`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		binding, err := queryBinding(t.Context(), photo.pool, photo.bindingID)
		if err != nil {
			t.Fatal(err)
		}
		return count, binding.Status.Paused
	}
	ScanNow(t, photo.coordinator)
	if count, paused := files(); count != 1 || !paused {
		t.Errorf("while the account is off, %d files are known, paused=%t", count, paused)
	}
	if asked := photo.cloud.Requests(); len(asked) != 0 {
		t.Errorf("while the account is off, Nextcloud was asked for %q", asked)
	}
	// Its owner is not somebody whom the library can be left to.
	if err := photo.identities.RevokeMembership(t.Context(), identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, photo.adminID, request); !errors.Is(err, identity.ErrConflict) {
		t.Errorf("the library was left to somebody who cannot sign in: %v", err)
	}

	admin := identity.Session{User: identity.User{ID: photo.adminID}}
	if err := photo.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, repeat('a', 64), repeat('b', 64), auth_revision, clock_timestamp() + interval '1 hour', clock_timestamp() + interval '2 hours'
		FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id::text`, photo.adminID).Scan(&admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := photo.identities.EnableUser(t.Context(), admin, photo.targetUserID, request); err != nil {
		t.Fatal(err)
	}
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)
	if count, paused := files(); count != 2 || paused {
		t.Errorf("after the account is on again, %d files are known, paused=%t", count, paused)
	}
}

// The scan needs a new password. The photos do not.
func TestARefusedPasswordHidesNothing(t *testing.T) {
	photo := openFolderPhoto(t)
	photo.cloud.Fault = func(string, string) error { return nextcloud.ErrUnauthorized }
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)
	// Whoever is only a viewer now keeps showing the folder, as before.
	if _, err := photo.identities.SetMembership(t.Context(), identity.Session{User: identity.User{ID: photo.adminID}}, photo.libraryID, photo.targetUserID, identity.SetMembershipInput{
		Role: identity.MembershipRoleViewer, LocationPrecision: identity.LocationCoarse,
	}, "folder-photo-password"); err != nil {
		t.Fatal(err)
	}
	photo.assertVisible(t, true, true)
}

// Whoever meets the refusal first, nobody asks with the same password again. An
// answer that only forbids something says nothing about the password.
func TestNobodyAsksAgainWithARejectedPassword(t *testing.T) {
	photo := openFolderPhoto(t)
	browse := func() error {
		_, err := photo.coordinator.BrowseNextcloudDirectory(t.Context(), photo.session, photo.connectorID, "/Existing")
		return err
	}
	state := func() (state string) {
		t.Helper()
		if err := photo.pool.QueryRow(t.Context(), `
			SELECT state FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid`, photo.connectorID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	photo.cloud.Fault = func(string, string) error { return nextcloud.ErrDAVForbidden }
	if err := browse(); !errors.Is(err, ErrRemote) || state() != "active" {
		t.Fatalf("after 403, browse = %v and the account is %s", err, state())
	}
	photo.cloud.Fault = func(string, string) error { return nextcloud.ErrUnauthorized }
	if err := browse(); !errors.Is(err, ErrRemote) || state() != "reauthorization_required" {
		t.Fatalf("after 401, browse = %v and the account is %s", err, state())
	}
	photo.cloud.Requests()
	if err := browse(); !errors.Is(err, ErrNotFound) {
		t.Errorf("the second browse = %v", err)
	}
	ScanNow(t, photo.coordinator)
	if asked := photo.cloud.Requests(); len(asked) != 0 {
		t.Errorf("Nextcloud was asked again for %q", asked)
	}
}

// Every name that Nextcloud allows can be scanned, shown and opened as a folder.
func TestPhotosAndFoldersWithOddNames(t *testing.T) {
	photo := openFolderPhoto(t)
	const inside, name = " Cafe\u0301\t\\ ", "line\nbreak .jpg "
	const folder = "/Existing/" + inside
	photo.cloud.Mkdir(folder)
	photo.cloud.Move("/Existing/photo.jpg", folder+"/"+name)
	ScanNow(t, photo.coordinator)
	photo.assertVisible(t, true, true)
	folders := photolist.New(photo.pool)
	sources, err := folders.Folders(t.Context(), photo.viewerID)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources = %+v, %v", sources, err)
	}
	top, err := folders.Folder(t.Context(), photo.viewerID, sources[0].ID)
	if err != nil || top.Name != "Existing" || len(top.Folders) != 1 || top.Folders[0].Name != inside {
		t.Fatalf("chosen folder = %+v, %v, want %q in it", top, err, inside)
	}
	selection, err := photolist.ParseSelection(`{"folder":"` + top.Folders[0].ID + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	page, err := folders.Page(t.Context(), photo.viewerID, photolist.Query{Selection: selection, Limit: 10})
	if err != nil || len(page.Photos) != 1 || page.Photos[0].Name != name {
		t.Errorf("photos = %+v, %v, want %q", page.Photos, err, name)
	}
}
