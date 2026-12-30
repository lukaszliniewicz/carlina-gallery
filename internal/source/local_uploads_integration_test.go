//go:build integration && linux

package source_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// uploading is a gallery to which somebody uploads photos into its folder on this
// server. The fields change what happens at the moments of an upload.
type uploading struct {
	*changing
	source.FolderUploads
	uploads *upload.Repository
	person  identity.Session
	// written comes after the file was recorded and before it has its name.
	written func(part string) error
	// named comes after that, and recorded instead of the record of the photo.
	named, recorded func() error
	// known comes when the gallery has the photo and before the upload knows it.
	known func()
	// removed comes when the part of an earlier request is gone.
	removed func()
}

type noStore struct{}

func (noStore) BackendKey() string { return "none" }
func (noStore) Ingest(context.Context, catalog.UploadRequest, io.Reader) (catalog.IngestResult, error) {
	return catalog.IngestResult{}, errors.New("this test keeps no photos in the gallery")
}

func newUploading(t *testing.T) *uploading {
	t.Helper()
	g := &uploading{changing: newChanging(t)}
	g.FolderUploads, g.person = g.sources, g.gallery.person(t, "helper", "user", "contributor")
	spool, err := upload.NewSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	if g.uploads, err = upload.NewWithOptions(g.pool, noStore{}, upload.Options{
		Nextcloud: g.sources, Folders: g, Spool: spool, ChunkThreshold: 5 << 20}); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *uploading) WriteUpload(ctx context.Context, target source.UploadTarget, part string, content io.Reader,
	ready func(string, int64, string) error,
) error {
	err := g.FolderUploads.WriteUpload(ctx, target, part, content, func(etag string, bytes int64, digest string) error {
		if err := ready(etag, bytes, digest); err != nil || g.written == nil {
			return err
		}
		return g.written(path.Join(path.Dir(target.FinalPath), part))
	})
	if err == nil && g.named != nil {
		err = g.named()
	}
	return err
}

func (g *uploading) RecordFolderUpload(ctx context.Context, session identity.Session, target source.UploadTarget, etag, requestID string,
) (source.UploadReconcileResult, error) {
	if g.recorded != nil {
		if err := g.recorded(); err != nil {
			return source.UploadReconcileResult{}, err
		}
	}
	result, err := g.FolderUploads.RecordFolderUpload(ctx, session, target, etag, requestID)
	if err == nil && g.known != nil {
		g.known()
	}
	return result, err
}

func (g *uploading) RemovePart(ctx context.Context, sourceID, file, part string) error {
	err := g.FolderUploads.RemovePart(ctx, sourceID, file, part)
	if err == nil && g.removed != nil {
		g.removed()
	}
	return err
}

func (g *uploading) request(folder, name, key, content string) upload.CreateRequest {
	g.Helper()
	id := g.text(`SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path = $2 AND absent_since IS NULL`,
		g.server, folder)
	destination, child, err := g.uploads.Locate(g.Context(), g.session, g.library, id)
	if err != nil {
		g.Fatal(err)
	}
	return upload.CreateRequest{DestinationID: destination, RelativeChild: child, Filename: name, DeclaredMedia: "image/jpeg",
		IdempotencyKey: key, ContentLength: int64(len(jpegHeader + content)), MaximumBytes: 1000}
}

func (g *uploading) upload(folder, name, key, content string) (upload.Status, error) {
	g.Helper()
	return g.uploads.Create(g.Context(), g.person, g.request(folder, name, key, content), strings.NewReader(jpegHeader+content))
}

func (g *uploading) mustUpload(folder, name, key, content string) upload.Status {
	g.Helper()
	status, err := g.upload(folder, name, key, content)
	if err != nil || status.State != upload.StateReconciling {
		g.Fatalf("upload %s = %+v, %v", name, status, err)
	}
	return status
}

// canSignIn switches the account of the person on or off who has added the folder.
func (g *uploading) canSignIn(on bool) {
	g.Helper()
	g.exec(g.T, `
		UPDATE carlina.users SET state = CASE WHEN $2 THEN 'active' ELSE 'disabled' END, disabled_at = CASE WHEN NOT $2 THEN clock_timestamp() END
		WHERE user_id = $1::uuid`, g.session.User.ID, on)
}

func TestUploadsIntoAFolder(t *testing.T) {
	g := newUploading(t)
	// Some disks and programs write é as two characters.
	summer := norm.NFD.String("Été")
	g.save(t, summer+"/a.jpg", "a", 0)
	g.work(t)

	guest := g.gallery.person(t, "guest", "user", "viewer")
	for _, test := range []struct {
		session identity.Session
		want    string
	}{{g.session, "nextcloud Photos, server Photos"}, {g.person, "server Photos"}, {guest, ""}} {
		destinations, err := g.uploads.ListDestinations(t.Context(), test.session)
		var got []string
		for _, one := range destinations {
			got = append(got, one.Kind+" "+one.Name)
		}
		if strings.Join(got, ", ") != test.want || err != nil {
			t.Errorf("somebody can upload to %q, %v, want %q", got, err, test.want)
		}
	}
	if _, err := g.uploads.Create(t.Context(), guest, g.request("/", "no.jpg", "no", "no"), strings.NewReader(jpegHeader+"no")); !errors.Is(err, upload.ErrForbidden) {
		t.Errorf("a guest uploads: %v", err)
	}
	// A scan would never find it.
	if _, err := g.upload("/", "photo", "no name", "photo"); !errors.Is(err, upload.ErrInvalidInput) {
		t.Errorf("a name that does not say what it is: %v", err)
	}
	// While the person who has added the folder cannot sign in, it stays as it is.
	g.canSignIn(false)
	if destinations, err := g.uploads.ListDestinations(t.Context(), g.person); len(destinations) != 0 || err != nil {
		t.Errorf("a folder of somebody who cannot sign in takes uploads: %+v, %v", destinations, err)
	}
	g.canSignIn(true)

	status := g.mustUpload("/"+summer, "é.jpg", "first", "first")
	files := map[string]string{summer + "/a.jpg": "a", summer + "/é.jpg": "first"}
	g.wantFiles(files)
	g.work(t)
	g.wantPhotos(t, files)
	finished, err := g.uploads.Get(t.Context(), g.person, status.UploadID)
	if err != nil || finished.State != upload.StateReady || finished.AssetID != g.photo(summer+"/é.jpg") {
		t.Errorf("the finished upload is %+v, %v", finished, err)
	}

	// The answer got lost, and the browser sends the file again.
	if again, err := g.upload("/"+summer, "é.jpg", "first", "first"); err != nil || again.AssetID != finished.AssetID {
		t.Errorf("the same upload again = %+v, %v", again, err)
	}
	if _, err := g.upload("/"+summer, "é.jpg", "first", "other"); !errors.Is(err, upload.ErrConflict) {
		t.Errorf("something else with the same key: %v", err)
	}
	if _, err := g.upload("/"+summer, "é.jpg", "second", "second"); !errors.Is(err, upload.ErrConflict) {
		t.Errorf("a name that is taken: %v", err)
	}
	g.wantFiles(files)
	// To a disk that tells them apart, these are other names.
	g.mustUpload("/"+summer, "É.jpg", "third", "third")
	g.mustUpload("/", "é.jpg", "fourth", "fourth")
	files[summer+"/É.jpg"], files["é.jpg"] = "third", "fourth"

	for name, content := range map[string]string{"too big": strings.Repeat("big", 1000), "no photo": ""} {
		request := g.request("/", "bad.jpg", name, content)
		request.ContentLength = 100
		reader := strings.NewReader(jpegHeader + content)
		if name == "no photo" {
			reader = strings.NewReader("no photo")
		}
		if _, err := g.uploads.Create(t.Context(), g.person, request, reader); !errors.Is(err, upload.ErrTooLarge) && !errors.Is(err, upload.ErrInvalidContent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	g.wantFiles(files)
	g.work(t)
	g.wantPhotos(t, files)
}

// A scan and the imports can be faster than an upload that is just coming to its end. It
// says all the same what has become of the photo.
func TestAPhotoThatIsReadyBeforeItsUpload(t *testing.T) {
	g := newUploading(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	work := func() { g.work(t) }
	for name, set := range map[string]func(){
		"found.jpg":    func() { g.recorded = func() error { work(); return nil } },
		"imported.jpg": func() { g.known = work },
	} {
		for prefix, want := range map[string]string{"": upload.StateReady, "broken-": upload.StateFailed} {
			g.inspect = func(string) error {
				if prefix != "" {
					return &media.InspectionError{Code: "media.decode_failed"}
				}
				return nil
			}
			set()
			status, err := g.upload("/", prefix+name, prefix+name, prefix+name)
			g.recorded, g.known = nil, nil
			if err != nil {
				t.Fatal(err)
			}
			// A photo that could not be read before the upload was recorded is tried again.
			g.work(t)
			if status, err = g.uploads.Get(t.Context(), g.person, status.UploadID); err != nil || status.State != want {
				t.Errorf("%s: the upload is %+v, %v, want it to be %s", prefix+name, status, err, want)
			}
		}
	}
}

// Whoever looks at the photo has its job when the upload comes to its end, and writes
// down afterwards what has become of the photo.
func TestAnUploadWaitsForTheEndOfTheInspection(t *testing.T) {
	g := newUploading(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	ended := make(chan error, 1)
	g.known = func() {
		g.fetch(t)
		inspection, err := g.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if found, err := inspection.Exec(t.Context(), `
			SELECT FROM carlina.jobs WHERE job_id = (SELECT inspection_job_id FROM carlina.asset_revisions WHERE state = 'pending_metadata') FOR UPDATE`); err != nil || found.RowsAffected() != 1 {
			t.Fatalf("%d photos wait, %v", found.RowsAffected(), err)
		}
		go func() {
			for waits := false; !waits; time.Sleep(5 * time.Millisecond) {
				if err := g.pool.QueryRow(t.Context(), `
					SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
					ended <- errors.Join(err, inspection.Rollback(t.Context()))
					return
				}
			}
			_, err := inspection.Exec(t.Context(), `
				UPDATE carlina.asset_revisions SET state = 'failed', inspection_version = $1, inspection_error_code = 'media.decode_failed', inspected_at = clock_timestamp()
				WHERE state = 'pending_metadata'`, media.InspectionVersion)
			if err != nil {
				ended <- errors.Join(err, inspection.Rollback(t.Context()))
				return
			}
			ended <- inspection.Commit(t.Context())
		}()
	}
	status, err := g.upload("/", "b.jpg", "b", "b")
	if err := errors.Join(err, <-ended); err != nil || status.State != upload.StateFailed {
		t.Errorf("the upload is %+v, %v", status, err)
	}
}

// Somebody takes a right away while the browser sends a file again.
func TestAnUploadGoesOnOnlyWithTheRight(t *testing.T) {
	g := newUploading(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	g.written = func(string) error { return errors.New("the gallery stops") }
	if _, err := g.upload("/", "b.jpg", "b", "b"); !errors.Is(err, upload.ErrFailed) {
		t.Fatal(err)
	}
	g.written = nil
	const token = `SELECT spool_token FROM carlina.upload_intents WHERE filename = 'b.jpg'`
	before := g.text(token)
	for name, change := range map[string][2]string{
		"to change the folder": {`UPDATE carlina.source_bindings SET may_change = FALSE`, `UPDATE carlina.source_bindings SET may_change = TRUE`},
		"to add photos": {`UPDATE carlina.library_memberships SET role = 'viewer' WHERE role = 'contributor'`,
			`UPDATE carlina.library_memberships SET role = 'contributor' WHERE role = 'viewer'`},
	} {
		g.removed = func() { g.exec(t, change[0]) }
		if _, err := g.upload("/", "b.jpg", "b", "b"); !errors.Is(err, upload.ErrForbidden) {
			t.Errorf("without the right %s: %v", name, err)
		}
		if after := g.text(token); after != before {
			t.Errorf("without the right %s, the request has taken the upload over", name)
		}
		g.exec(t, change[1])
	}
	g.removed = nil
	g.mustUpload("/", "b.jpg", "b", "b")
	g.wantFiles(map[string]string{"a.jpg": "a", "b.jpg": "b"})
}

// Somebody loses the library when their file is in its folder already. The gallery still
// writes down what has become of it, but does not tell them.
func TestAnUploadOfSomebodyWhoHasLeft(t *testing.T) {
	g := newUploading(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	g.known = func() {
		g.exec(t, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = clock_timestamp() WHERE user_id = $1::uuid`, g.person.User.ID)
	}
	if status, err := g.upload("/", "b.jpg", "b", "b"); !errors.Is(err, upload.ErrNotFound) || status != (upload.Status{}) {
		t.Errorf("the answer is %+v, %v", status, err)
	}
	if known := g.text(`SELECT (materialization_id IS NOT NULL)::text FROM carlina.upload_intents WHERE filename = 'b.jpg'`); known != "true" {
		t.Error("the gallery does not know what has become of the file")
	}
}

// Whatever moment an upload stops at and a scan comes by, there is one file and one
// photo after the browser has sent it again.
func TestAnUploadThatStopsInTheMiddle(t *testing.T) {
	g := newUploading(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	files := map[string]string{"a.jpg": "a"}
	stopped := errors.New("the gallery stops")
	crash := func(part string) error {
		// Nobody is there any more to delete the part.
		file := filepath.Join(g.folder, part)
		if err := os.Link(file, file+"-kept"); err != nil {
			t.Fatal(err)
		}
		return stopped
	}
	for moment, stop := range map[string]func(){
		"written.jpg":  func() { g.written = crash },
		"named.jpg":    func() { g.named = func() error { return stopped } },
		"recorded.jpg": func() { g.recorded = func() error { return stopped } },
	} {
		stop()
		if _, err := g.upload("/", moment, moment, moment); !errors.Is(err, upload.ErrFailed) {
			t.Fatalf("%s: %v", moment, err)
		}
		g.written, g.named, g.recorded = nil, nil, nil
		if moment == "written.jpg" {
			left, _ := filepath.Glob(filepath.Join(g.folder, ".*-kept"))
			if len(left) != 1 || os.Rename(left[0], strings.TrimSuffix(left[0], "-kept")) != nil {
				t.Fatalf("the part is not there: %v", left)
			}
		}
		g.work(t)
		g.mustUploadAgain(moment)
		files[moment] = moment
		g.wantFiles(files)
		g.work(t)
		g.wantPhotos(t, files)
	}

	if _, err := g.uploads.Create(t.Context(), g.person, g.request("/", "half.jpg", "half", "all of it"),
		io.MultiReader(strings.NewReader(jpegHeader), &failingReader{stopped})); !errors.Is(err, upload.ErrInterrupted) {
		t.Errorf("the browser stops: %v", err)
	}
	g.wantFiles(files)

	// Nobody sends the last one again.
	g.written = crash
	if _, err := g.upload("/", "never.jpg", "never", "never"); err == nil {
		t.Fatal("the upload did not stop")
	}
	g.written = nil
	left, _ := filepath.Glob(filepath.Join(g.folder, ".*-kept"))
	if len(left) != 1 || os.Rename(left[0], strings.TrimSuffix(left[0], "-kept")) != nil {
		t.Fatalf("the part is not there: %v", left)
	}
	// Or somebody does, but the drive is away. The part is still known after that.
	g.takeAway(false)
	var problem *source.CannotChange
	if _, err := g.upload("/", "never.jpg", "never", "never"); !errors.As(err, &problem) {
		t.Errorf("an upload goes on without its drive: %v", err)
	}
	g.bringBack()
	// Many others have left something in a folder that is not there any more.
	if err := os.Mkdir(filepath.Join(g.folder, "gone"), 0o700); err != nil {
		t.Fatal(err)
	}
	gone := g.inAnotherLibrary(t, "Gone", "/gone")
	if err := os.Remove(filepath.Join(g.folder, "gone")); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `
		INSERT INTO carlina.upload_intents (upload_id, actor_user_id, actor_session_id, library_id, membership_revision, destination_kind, destination_id,
			source_binding_id, relative_child, filename, declared_media_type, idempotency_key, initial_request_id, spool_token, remote_final_path,
			remote_outcome, state, failure_code, completed_at, updated_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(number::text, 12, '0'))::uuid, actor_user_id, actor_session_id, source.library_id, membership_revision,
			destination_kind, destination_id, source.source_binding_id, relative_child, filename, declared_media_type, 'gone-' || number,
			initial_request_id, lpad(number::text, 43, '0'), remote_final_path, 'pending', 'failed', 'expired', clock_timestamp(), clock_timestamp() + interval '1 hour'
		FROM carlina.upload_intents, generate_series(1, 1000) AS number, carlina.source_bindings AS source
		WHERE idempotency_key = 'never' AND source.source_binding_id = $1::uuid`, gone)
	for _, hours := range []int{0, 25} {
		g.exec(t, `UPDATE carlina.upload_intents SET updated_at = clock_timestamp() - make_interval(hours => $1) WHERE failure_code IS NULL`, hours)
		if _, err := g.uploads.Expire(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := len(source.ContentOf(t, g.folder)); (got == len(files)) != (hours == 25) {
			t.Errorf("after %d hours there are %d files, and %d photos", hours, got, len(files))
		}
	}
	g.wantFiles(files)
	g.mustUpload("/", "never.jpg", "never", "never")
}

func (g *uploading) mustUploadAgain(name string) {
	g.Helper()
	if _, err := g.upload("/", name, name, name); err != nil {
		g.Fatalf("send %s again: %v", name, err)
	}
}

type failingReader struct{ err error }

func (reader *failingReader) Read([]byte) (int, error) { return 0, reader.err }

// readerFunc does something when somebody reads it, and is empty.
type readerFunc func()

func (read readerFunc) Read([]byte) (int, error) { read(); return 0, io.EOF }

func TestWhatHappensDuringAnUpload(t *testing.T) {
	g := newUploading(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.work(t)
	files := map[string]string{"in/a.jpg": "a"}

	// The browser sends the same file twice at once. Whoever comes last wins.
	if _, err := g.uploads.Create(t.Context(), g.person, g.request("/in", "twice.jpg", "twice", "twice"),
		io.MultiReader(strings.NewReader(jpegHeader+"twice"), readerFunc(func() {
			if number(t, g.gallery, `SELECT count(*) FROM carlina.upload_intents WHERE materialization_id IS NOT NULL`) == 0 {
				g.mustUpload("/in", "twice.jpg", "twice", "twice")
			}
		}))); err == nil {
		t.Error("both uploads have ended well")
	}
	files["in/twice.jpg"] = "twice"
	g.wantFiles(files)

	// An administrator ends the changes.
	g.written = func(string) error { t.Error("the file was accepted"); return nil }
	if _, err := g.uploads.Create(t.Context(), g.person, g.request("/in", "late.jpg", "late", "late"),
		io.MultiReader(strings.NewReader(jpegHeader+"late"), readerFunc(func() {
			g.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE`)
		}))); !errors.Is(err, upload.ErrForbidden) {
		t.Errorf("a folder that may not change any more: %v", err)
	}
	if _, err := g.upload("/in", "later.jpg", "later", "later"); !errors.Is(err, upload.ErrForbidden) {
		t.Errorf("a folder that may not change: %v", err)
	}
	g.allow()
	// Or the account of the person who has added the folder.
	if _, err := g.uploads.Create(t.Context(), g.person, g.request("/in", "orphan.jpg", "orphan", "orphan"),
		io.MultiReader(strings.NewReader(jpegHeader+"orphan"), readerFunc(func() { g.canSignIn(false) }))); !errors.Is(err, upload.ErrForbidden) {
		t.Errorf("a folder of somebody who cannot sign in any more: %v", err)
	}
	g.canSignIn(true)
	g.wantFiles(files)

	// Somebody takes away the right to write, and gives it back.
	g.written = nil
	if err := os.Chmod(filepath.Join(g.folder, "in"), 0o500); err != nil {
		t.Fatal(err)
	}
	var problem *source.CannotChange
	if _, err := g.upload("/in", "late.jpg", "late", "late"); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderNotPermitted {
		t.Errorf("a folder of somebody else: %v", err)
	}
	if err := os.Chmod(filepath.Join(g.folder, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	g.mustUpload("/in", "late.jpg", "late", "late")
	files["in/late.jpg"] = "late"
	g.wantFiles(files)
	g.work(t)

	// Somebody else has the source when the upload comes to its end, and gives the file
	// another name.
	renamed := make(chan error, 1)
	g.recorded = func() error {
		other, err := g.pool.Begin(t.Context())
		if err != nil {
			return err
		}
		if _, err := other.Exec(t.Context(), `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, g.server); err != nil {
			return errors.Join(err, other.Rollback(t.Context()))
		}
		go func() {
			waits := false
			for range 500 {
				if err := g.pool.QueryRow(t.Context(), `
					SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil || waits {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			err := os.Rename(filepath.Join(g.folder, "in/before.jpg"), filepath.Join(g.folder, "in/after.jpg"))
			if !waits {
				err = errors.Join(err, errors.New("the upload does not wait"))
			}
			renamed <- errors.Join(err, other.Commit(t.Context()))
		}()
		return nil
	}
	if _, err := g.upload("/in", "before.jpg", "before", "before"); !errors.Is(err, upload.ErrConflict) {
		t.Errorf("a file that has got another name: %v", err)
	}
	g.recorded = nil
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	files["in/after.jpg"] = "before"
	g.work(t)
	g.wantPhotos(t, files)

	// Somebody moves the folder. The file goes with it, and a scan finds both.
	g.written = func(string) error { g.rename("in", "out"); return nil }
	if _, err := g.upload("/in", "moved.jpg", "moved", "moved"); !errors.Is(err, upload.ErrConflict) {
		t.Errorf("a folder that somebody moves: %v", err)
	}
	g.written = nil
	if _, err := g.upload("/in", "gone.jpg", "gone", "gone"); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderAway {
		t.Errorf("a folder that is not there any more: %v", err)
	}
	files = map[string]string{"out/a.jpg": "a", "out/twice.jpg": "twice", "out/late.jpg": "late", "out/after.jpg": "before", "out/moved.jpg": "moved"}
	g.wantFiles(files)
	g.work(t)
	g.wantPhotos(t, files)

	// The empty place of a drive that is not there gets nothing.
	if err := errors.Join(os.Rename(g.folder, g.folder+"-elsewhere"), os.Mkdir(g.folder, 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.upload("/", "nowhere.jpg", "nowhere", "nowhere"); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderAway {
		t.Errorf("a drive that is not there: %v", err)
	}
	g.wantFiles(map[string]string{})
}
