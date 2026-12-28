//go:build integration

package sourcemutation_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// folder is what Nextcloud lists for the folder of the photo.
type folder struct {
	files   []nextcloud.DAVEntry
	changes int
	// listing, if set, is called once while the folder is listed. The answer is from
	// before that.
	listing func()
	// trash is what is in the trash, and trashErr why nobody can tell.
	trash    []nextcloud.DAVTrashEntry
	trashErr error
}

func (folder *folder) ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error) {
	return folder.trash, folder.trashErr
}

func (folder *folder) StatDAVDirectory(context.Context, string, string, []byte, string) (nextcloud.DAVEntry, error) {
	return nextcloud.DAVEntry{Path: "/Photos", Name: "Photos", FileID: "1", ETag: fmt.Sprintf(`"%d"`, folder.changes), IsCollection: true}, nil
}

func (folder *folder) ListDAVDirectory(ctx context.Context, _, _ string, _ []byte, _ string) ([]nextcloud.DAVEntry, error) {
	self, err := folder.StatDAVDirectory(ctx, "", "", nil, "")
	answer := append([]nextcloud.DAVEntry{self}, folder.files...)
	if listing := folder.listing; listing != nil {
		folder.listing = nil
		listing()
	}
	return answer, err
}

func (*folder) OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVNotFound
}

func file(id, path, name string, length int64) nextcloud.DAVEntry {
	return nextcloud.DAVEntry{Path: path, Name: name, FileID: id, ETag: `"` + name + `"`, MediaType: "image/jpeg", ContentLength: &length, Permissions: "RGDNVW"}
}

var inTrash = nextcloud.DAVTrashEntry{Href: "/a.jpg.d1", FileID: "remote-file-17", Filename: "a.jpg", OriginalLocation: "Photos/a.jpg"}

type scannedPhoto struct {
	sourcemutation.TrashedPhoto
	folder      *folder
	coordinator *source.Coordinator
}

func openScannedPhoto(t *testing.T) scannedPhoto {
	t.Helper()
	photo := scannedPhoto{TrashedPhoto: sourcemutation.OpenTrashedPhoto(t), folder: &folder{trash: []nextcloud.DAVTrashEntry{inTrash}}}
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
	photo.folder.changes++
	photo.scanAgain(t)
}

// scanAgain finds the folder as it was, so there is no need to list it.
func (photo scannedPhoto) scanAgain(t *testing.T) {
	t.Helper()
	if _, err := photo.Pool.Exec(t.Context(), `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	var complaints strings.Builder
	if err := photo.coordinator.RunScans(t.Context(), time.Millisecond, true, &complaints); err != nil || complaints.Len() > 0 {
		t.Fatalf("scan the folder: %v %s", err, &complaints)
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

// Somebody takes the file out of the trash in Nextcloud itself.
func TestAPhotoThatIsRestoredInNextcloudIsBack(t *testing.T) {
	photo := openScannedPhoto(t)
	photo.scan(t)
	photo.assert(t, "a scan without the file", "trashed active trashed /Photos/a.jpg 11 completed")
	found := file("remote-file-17", "/Photos/a.jpg", "a.jpg", 11)
	photo.scan(t, found)
	photo.assert(t, "a scan with the file", "active active active /Photos/a.jpg 11 found")
	if _, err := photo.Pool.Exec(t.Context(), `UPDATE carlina.source_objects SET handled_version = version`); err != nil {
		t.Fatal(err)
	}
	photo.TrashAgain()
	photo.scan(t)
	photo.assert(t, "in the trash again", "trashed active trashed /Photos/a.jpg 11 completed")
	photo.Restore(photo.coordinator)
	photo.assert(t, "the restore", "active active active /Photos/a.jpg 11 completed")
}

// Nextcloud empties its trash after some time. Only an answer that leaves no doubt
// counts, and it takes nothing away: the photo is offered again if it is there.
func TestNobodyRestoresWhatNextcloudNoLongerKeeps(t *testing.T) {
	photo := openScannedPhoto(t)
	const gone = photolist.NotInTrash
	other := nextcloud.DAVTrashEntry{Href: "/b.jpg.d1", FileID: "remote-file-18", Filename: "b.jpg", OriginalLocation: "Photos/b.jpg"}
	for _, step := range []struct {
		name  string
		trash []nextcloud.DAVTrashEntry
		err   error
		want  string
	}{
		{"it is there", []nextcloud.DAVTrashEntry{other, inTrash}, nil, ""},
		{"Nextcloud has no trash", nil, nextcloud.ErrDAVNotFound, ""},
		{"Nextcloud does not answer", nil, errors.New("not reachable"), ""},
		{"an entry cannot be read", []nextcloud.DAVTrashEntry{{Unreadable: true}}, nil, ""},
		{"its entry cannot be read", []nextcloud.DAVTrashEntry{{Unreadable: true, FileID: "remote-file-17"}}, nil, ""},
		{"it is gone", []nextcloud.DAVTrashEntry{other}, nil, gone},
		{"Nextcloud does not answer again", nil, errors.New("not reachable"), gone},
		{"it is there after all", []nextcloud.DAVTrashEntry{inTrash}, nil, ""},
		{"the trash is empty", nil, nil, gone},
	} {
		photo.folder.trash, photo.folder.trashErr = step.trash, step.err
		if _, err := photo.Pool.Exec(t.Context(), `UPDATE carlina.source_bindings SET trash_checked_at = NULL`); err != nil {
			t.Fatal(err)
		}
		photo.scan(t)
		photo.AssertRestorable(t, step.name, step.want)
	}
	photo.folder.trash = []nextcloud.DAVTrashEntry{inTrash}
	photo.scan(t)
	photo.AssertRestorable(t, "the same day", gone)
	photo.scan(t, file("remote-file-17", "/Photos/a.jpg", "a.jpg", 11))
	photo.assert(t, "a scan with the file", "active active active /Photos/a.jpg 11 found")
}

// The photo comes into the trash while Nextcloud says what is in it.
func TestAnAnswerFromBeforeDoesNotMakeAPhotoGone(t *testing.T) {
	photo := openScannedPhoto(t)
	if _, err := photo.Pool.Exec(t.Context(), `UPDATE carlina.source_objects SET updated_at = clock_timestamp() + interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	photo.folder.trash = nil
	photo.scan(t)
	photo.AssertRestorable(t, "the photo is newer than the answer", "")
}

// A photo whose restore was given up is not in the trash of Nextcloud. Somebody
// may have moved it to another place, where a scan finds it by its file ID.
func TestAScanBringsBackAPhotoWhoseRestoreFailed(t *testing.T) {
	photo := openScannedPhoto(t)
	const trashed = "trashed active trashed /Photos/a.jpg 11 "
	found := file("remote-file-17", "/Photos/lake.jpg", "lake.jpg", 12)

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

// Somebody can move a photo out of its folder as soon as it is restored, and a scan
// can find another one in its place, before the gallery writes the restore down.
func TestARestoreDoesNotHideANewerFileForGood(t *testing.T) {
	photo := openScannedPhoto(t)
	newer := func(when, want string) {
		var state string
		if err := photo.Pool.QueryRow(t.Context(), `
			SELECT state FROM carlina.source_objects WHERE external_id = 'fileid:remote-file-18'`).Scan(&state); err != nil || state != want {
			t.Fatalf("%s: the newer file is %s, %v, want %s", when, state, err, want)
		}
	}
	photo.scan(t, file("remote-file-18", "/Photos/a.jpg", "a.jpg", 13))
	newer("before the restore", "active")
	photo.Restore(photo.coordinator)
	photo.assert(t, "the restore", "active active active /Photos/a.jpg 11 completed")
	newer("after the restore", "missing")
	photo.scanAgain(t)
	newer("after the next scan", "active")
}

// The restore is done while a scan reads the folder, so the photo is not in what the
// scan has read. It stays, because the next scan finds it.
func TestAScanFromBeforeARestoreDoesNotHideThePhoto(t *testing.T) {
	photo := openScannedPhoto(t)
	const restored = "active active active /Photos/a.jpg 11 completed"
	photo.folder.listing = func() {
		photo.Restore(photo.coordinator)
		photo.assert(t, "the restore", restored)
		photo.folder.files = []nextcloud.DAVEntry{file("remote-file-17", "/Photos/a.jpg", "a.jpg", 11)}
		photo.folder.changes++
	}
	photo.scan(t)
	photo.assert(t, "a scan from before the restore", restored)
	photo.scanAgain(t)
	photo.assert(t, "the next scan", restored)
	photo.scan(t)
	photo.assert(t, "a scan after the file was deleted", "active missing active /Photos/a.jpg 11 completed")
}

// The photo is given up while a scan reads the folder. What it reads can be from
// before the photo went to the trash, so only the next listing counts.
func TestAListingFromBeforeProvesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		left bool
		want string
	}{
		"the file is there":  {false, "active active active /Photos/lake.jpg 12 found"},
		"the file was there": {true, "trashed active trashed /Photos/a.jpg 11 rolled_back"},
	} {
		t.Run(name, func(t *testing.T) {
			photo := openScannedPhoto(t)
			found := file("remote-file-17", "/Photos/lake.jpg", "lake.jpg", 12)
			photo.scan(t)
			photo.folder.listing = func() {
				photo.GiveUpRestore(t.Context(), t)
				if test.left {
					photo.folder.files = nil
				}
			}
			photo.scan(t, found)
			photo.assert(t, "the scan", test.want)
			photo.scanAgain(t)
			photo.assert(t, "the next scan", test.want)
		})
	}
}
