//go:build integration

package sourcemutation_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// folder is what Nextcloud lists for the folder of the photo. Every folder in it
// is empty.
type folder struct {
	files     []nextcloud.DAVEntry
	listChild func()
}

func (folder *folder) ListDAVDirectory(_ context.Context, _, _ string, _ []byte, path string) ([]nextcloud.DAVEntry, error) {
	if path != "/Photos" {
		folder.listChild()
		return []nextcloud.DAVEntry{directory(path)}, nil
	}
	return append([]nextcloud.DAVEntry{{Path: "/Photos", Name: "Photos", FileID: "1", ETag: `"folder"`, IsCollection: true}}, folder.files...), nil
}

func (*folder) OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVNotFound
}

func directory(path string) nextcloud.DAVEntry {
	return nextcloud.DAVEntry{Path: path, Name: strings.TrimPrefix(path, "/Photos/"), FileID: path, ETag: `"folder"`, IsCollection: true}
}

func file(id, path, name string, length int64) nextcloud.DAVEntry {
	return nextcloud.DAVEntry{Path: path, Name: name, FileID: id, ETag: `"` + name + `"`, MediaType: "image/jpeg", ContentLength: &length, Permissions: "RGDNVW"}
}

type scannedPhoto struct {
	sourcemutation.TrashedPhoto
	folder      *folder
	coordinator *source.Coordinator
}

func openScannedPhoto(t *testing.T) scannedPhoto {
	t.Helper()
	photo := scannedPhoto{TrashedPhoto: sourcemutation.OpenTrashedPhoto(t), folder: &folder{}}
	repository, err := source.NewRepository(photo.Pool)
	if err != nil {
		t.Fatal(err)
	}
	photo.coordinator, err = source.NewIntegrationCoordinator(repository, photo, photo.folder)
	if err != nil {
		t.Fatal(err)
	}
	return photo
}

func (photo scannedPhoto) LoadNextcloudCredential(ctx context.Context, _ identity.Session, connectorID string) (identity.ConnectorCredential, error) {
	return photo.LoadNextcloudCredentialForWorker(ctx, connectorID)
}

func (photo scannedPhoto) LoadNextcloudCredentialForWorker(ctx context.Context, connectorID string) (identity.ConnectorCredential, error) {
	account := identity.ConnectorAccount{ID: connectorID, Provider: "nextcloud", State: "active"}
	err := photo.Pool.QueryRow(ctx, `
		SELECT external_subject, updated_at FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid`, connectorID).
		Scan(&account.ExternalSubject, &account.UpdatedAt)
	return identity.ConnectorCredential{Account: account, LoginName: "login", AppPassword: []byte("scan-app-password")}, err
}

func (photo scannedPhoto) scan(t *testing.T, files ...nextcloud.DAVEntry) {
	t.Helper()
	photo.folder.files = files
	session := identity.Session{ID: photo.Session, User: identity.User{ID: photo.UserID}}
	scan, err := photo.coordinator.ReconcileBatch(t.Context(), session, photo.GrantID, "scan-again")
	if err != nil || scan.State != "completed" {
		t.Fatalf("scan the folder = %+v, %v", scan, err)
	}
	// The next scan waits for the photos of this one.
	if _, err := photo.Pool.Exec(t.Context(), `
		UPDATE carlina.source_preparations SET state = 'cancelled', completed_at = clock_timestamp() WHERE state = 'queued'`); err != nil {
		t.Fatal(err)
	}
}

func (photo scannedPhoto) assert(t *testing.T, when, want string) {
	t.Helper()
	var got string
	if err := photo.Pool.QueryRow(t.Context(), `
		SELECT concat_ws(' ', asset.state, object.state, object.mutation_state, object.path, object.content_length,
			(SELECT transition FROM carlina.asset_lifecycle_events AS event
			 WHERE event.asset_id = asset.asset_id ORDER BY generation DESC LIMIT 1))
		FROM carlina.assets AS asset, carlina.source_objects AS object
		WHERE asset.asset_id = $1::uuid AND object.source_object_id = $2::uuid`, photo.AssetID, photo.ObjectID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

// A photo whose restore was given up is not in the trash of Nextcloud. Somebody
// may have moved it to another place, where a scan finds it by its file ID.
func TestAScanBringsBackAPhotoWhoseRestoreFailed(t *testing.T) {
	photo := openScannedPhoto(t)
	const trashed = "trashed active trashed /Photos/a.jpg 11 "
	found := file("remote-file-17", "/Photos/lake.jpg", "lake.jpg", 12)

	// Nobody asked for the photo yet, so it stays in the trash of the gallery.
	photo.scan(t, found)
	photo.assert(t, "before the restore", trashed+"completed")

	photo.GiveUpRestore(t.Context(), t)
	photo.scan(t)
	photo.assert(t, "a scan without the file", trashed+"rolled_back")
	photo.scan(t, found)
	photo.assert(t, "a scan with the file", "active active active /Photos/lake.jpg 12 found")
	photo.scan(t, found)
	photo.assert(t, "the next scan", "active active active /Photos/lake.jpg 12 found")
	photo.scan(t)
	photo.assert(t, "a scan after the file was deleted", "active missing active /Photos/lake.jpg 12 found")
}

// Only a scan that finds the file brings a photo back.
func TestAPhotoDoesNotLeaveTheTrashByItself(t *testing.T) {
	photo := openScannedPhoto(t)
	photo.GiveUpRestore(t.Context(), t)
	for name, statement := range map[string]string{
		"photo": `UPDATE carlina.assets SET state = 'active', trashed_at = NULL, lifecycle_generation = lifecycle_generation + 1 WHERE state = 'trashed'`,
		"file":  `UPDATE carlina.source_objects SET mutation_state = 'active', mutation_generation = mutation_generation + 1 WHERE mutation_state = 'trashed'`,
	} {
		if _, err := photo.Pool.Exec(t.Context(), statement); err == nil {
			t.Errorf("the %s left the trash without a trace", name)
		}
	}
}

// Somebody can save another photo under the name of one in the trash.
func TestAScanFindsANewFileInThePlaceOfATrashedOne(t *testing.T) {
	photo := openScannedPhoto(t)
	photo.scan(t, file("remote-file-18", "/Photos/a.jpg", "a.jpg", 13))
	photo.assert(t, "the photo in the trash", "trashed active trashed /Photos/a.jpg 11 completed")
}

// Moving a photo to or from the trash concerns that photo only. A scan that is
// under way goes on.
func TestARestoreDuringAScanDoesNotStopIt(t *testing.T) {
	photo := openScannedPhoto(t)
	photo.folder.listChild = photo.AskForRestore
	photo.scan(t, directory("/Photos/2024"))
}
