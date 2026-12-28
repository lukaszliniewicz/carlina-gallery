//go:build integration

package workers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// faceFixture is a gallery whose worker sees the same faces in every photo.
type faceFixture struct {
	*previewFixture
	faces *faces.Repository
	admin settings.Actor
	sees  []media.Face
	// broken is what the search ends with, if it is set.
	broken error
	// searched has the pictures that were searched: the words in their files.
	searched []string
}

func newFaceFixture(t *testing.T) *faceFixture {
	t.Helper()
	f := &faceFixture{previewFixture: newPreviewFixture(t)}
	f.faces = faces.New(f.pool, f.queue, f.previews)
	f.worker.options.Faces, f.worker.options.FaceFinder = f.faces, f
	testsupport.Exec(t, f.pool, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1`, f.UserID)
	session := f.SignIn(t, f.UserID)
	f.admin = settings.Actor{UserID: session.UserID, SessionID: session.SessionID, RequestID: "faces"}
	path := filepath.Join(t.TempDir(), "face.jpg")
	if err := os.WriteFile(path, []byte("a cut-out"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.sees = []media.Face{
		{Box: media.Box{X: 0.25, Y: 0.5, Width: 0.125, Height: 0.25}, Landmarks: [10]float64{0.3, 0.6, 0.35, 0.6, 0.32, 0.65, 0.3, 0.7, 0.35, 0.7},
			Score: 0.875, Pixels: 96, CutOut: media.Box{X: 0.125, Y: 0.25, Width: 0.25, Height: 0.5}, Path: path},
		{Box: media.Box{Width: 0.5, Height: 0.5}, Landmarks: [10]float64{-0.01, 0.1}, Score: 0.625, Pixels: 200, CutOut: media.Box{Width: 1, Height: 1}, Path: path},
	}
	return f
}

func (f *faceFixture) FindFaces(_ context.Context, picture media.Original, use func([]media.Face) error) error {
	contents, err := io.ReadAll(picture.Reader)
	if err != nil {
		return err
	}
	f.searched = append(f.searched, string(contents))
	if f.broken != nil {
		return f.broken
	}
	return use(f.sees)
}

func (f *faceFixture) switchOn(t *testing.T, enabled bool) {
	t.Helper()
	if err := f.faces.SetEnabled(t.Context(), f.admin, enabled); err != nil {
		t.Fatal(err)
	}
}

func (f *faceFixture) expect(t *testing.T, want faces.Status) {
	t.Helper()
	got, err := f.faces.Status(t.Context())
	if err != nil || got != want {
		t.Fatalf("status = %+v, %v, want %+v", got, err, want)
	}
}

func (f *faceFixture) number(t *testing.T, query string, arguments ...any) (number int) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), query, arguments...).Scan(&number); err != nil {
		t.Fatal(err)
	}
	return number
}

// cutOuts returns the files of the cut-outs in the store.
func (f *faceFixture) cutOuts(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.root, "faces", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func (f *faceFixture) runAll(t *testing.T) MediaSummary {
	t.Helper()
	summary, err := f.worker.RunOnce(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestNobodyLooksForFacesUntilAnAdministratorWantsIt(t *testing.T) {
	f := newFaceFixture(t)
	f.upload(t)
	f.unseenPhoto(t)
	f.runAll(t)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{})
	if rows := f.number(t, `SELECT count(*) FROM carlina.face_searches`); rows != 0 || len(f.searched) != 0 || len(f.cutOuts(t)) != 0 {
		t.Errorf("%d photos were searched, %d recorded", len(f.searched), rows)
	}
	if jobs := f.number(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.faces'`); jobs != 0 {
		t.Errorf("%d jobs for faces", jobs)
	}
	member := f.AddMember(t, "member", "viewer")
	session := f.SignIn(t, member)
	stranger := settings.Actor{UserID: session.UserID, SessionID: session.SessionID}
	for name, change := range map[string]func() error{
		"switch on":  func() error { return f.faces.SetEnabled(t.Context(), stranger, true) },
		"retry":      func() error { return f.faces.RetryFailed(t.Context(), stranger) },
		"delete all": func() error { return f.faces.DeleteAll(t.Context(), stranger) },
	} {
		if err := change(); !errors.Is(err, settings.ErrForbidden) {
			t.Errorf("%s by a member: %v", name, err)
		}
	}
}

func TestFacesOfANewPhotoAreFoundWhileItIsRead(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if set := f.set(t, photo); set.Small == nil || f.opened != 1 || len(f.searched) != 1 {
		t.Fatalf("previews = %+v, original opened %d times, searched %d times", set, f.opened, len(f.searched))
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})

	var face media.Face
	var landmarks []float64
	var id, detector string
	if err := f.pool.QueryRow(t.Context(), `
		SELECT face_id::text, x, y, width, height, landmarks, score, pixels, cutout_x, cutout_y, cutout_width, cutout_height, detector
		FROM carlina.faces JOIN carlina.face_searches USING (revision_id) WHERE revision_id = $1::uuid AND pixels = 96`, photo.RevisionID).Scan(
		&id, &face.Box.X, &face.Box.Y, &face.Box.Width, &face.Box.Height, &landmarks, &face.Score, &face.Pixels,
		&face.CutOut.X, &face.CutOut.Y, &face.CutOut.Width, &face.CutOut.Height, &detector); err != nil {
		t.Fatal(err)
	}
	want := f.sees[0]
	want.Path, want.Landmarks = "", [10]float64{}
	if face != want || detector != media.FaceDetector || len(landmarks) != 10 || landmarks[2] < 0.349 || landmarks[2] > 0.351 {
		t.Errorf("face = %+v with %v by %q", face, landmarks, detector)
	}
	key, err := storage.FaceObjectKey(id)
	if err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(key))); err != nil || string(contents) != "a cut-out" {
		t.Errorf("cut-out = %q, %v", contents, err)
	}

	// Its files stay, and nobody searches it again.
	f.passTime(t, "30 days")
	f.maintain(t)
	f.runAll(t)
	if files := f.cutOuts(t); len(files) != 2 || len(f.searched) != 1 {
		t.Errorf("%d cut-outs, searched %d times", len(files), len(f.searched))
	}
}

func TestAPhotoWithoutAFaceIsNotSearchedAgain(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.sees = nil
	f.upload(t)
	f.unseenPhoto(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Waiting: 1})
	for range 2 {
		f.maintain(t)
		f.runAll(t)
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 2})
	if len(f.searched) != 2 {
		t.Errorf("searched %d times, want once for each photo", len(f.searched))
	}
}

// The photos that the gallery has already come after new photos and previews.
func TestPhotosFromBeforeAreSearchedInTheBackground(t *testing.T) {
	f := newFaceFixture(t)
	original := f.original(t)
	original.Width, original.Height = 1536, 1024
	withPreview, without := f.AddPhoto(t, original), f.unseenPhoto(t)
	large := f.AddPreview(t, withPreview, "large") // This one is 768 pixels wide.
	testsupport.WritePreviewFile(t, f.root, large, "large")
	f.switchOn(t, true)
	f.expect(t, faces.Status{Enabled: true, Waiting: 2})
	f.maintain(t)
	f.photo(t)
	f.upload(t)
	var order []string
	for range 6 {
		if _, err := f.worker.RunOnce(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		var kind string
		if err := f.pool.QueryRow(t.Context(), `SELECT kind FROM carlina.jobs WHERE state = 'succeeded' ORDER BY finished_at DESC LIMIT 1`).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		order = append(order, kind)
	}
	if want := []string{"media.preview", "media.preview", "media.preview", "media.inspect", "media.faces", "media.faces"}; !slices.Equal(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
	found := f.searched[len(f.searched)-2:]
	slices.Sort(found)
	if found[0] != "large" || !strings.HasPrefix(found[1], "the original of") {
		t.Errorf("searched %q, want the large preview of one photo and the original of the other", found)
	}
	// The size of a face counts in pixels of the original.
	if pixels := f.number(t, `SELECT max(pixels) FROM carlina.faces WHERE revision_id = $1::uuid`, withPreview.RevisionID); pixels != 400 {
		t.Errorf("the face of 200 pixels in the preview has %d in the original", pixels)
	}
	if pixels := f.number(t, `SELECT max(pixels) FROM carlina.faces WHERE revision_id = $1::uuid`, without.RevisionID); pixels != 200 {
		t.Errorf("the face has %d pixels in the original", pixels)
	}
}

// A library that had nothing to do is looked at again only after ten minutes. That
// must not keep somebody waiting who has just switched the search on.
func TestTheNextPhotosFollowAsSoonAsTheFirstAreSearched(t *testing.T) {
	f := newFaceFixture(t)
	f.maintain(t)
	quiet := f.worker.upkeep.topUp
	keepUp := func() {
		t.Helper()
		if err := f.worker.MaintainPreviews(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	// Somebody opens a photo. That says nothing about the rest of the library.
	photo := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	keepUp()
	if !f.worker.upkeep.topUp.Equal(quiet) {
		t.Error("a preview for somebody who waits makes the worker look through the library")
	}

	f.switchOn(t, true)
	if _, err := f.faces.TopUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.unseenPhoto(t) // This one did not fit into the queue any more.
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	keepUp()
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 2, Faces: 4})
	if f.set(t, photo).Small == nil {
		t.Error("the preview is gone")
	}
}

func TestANewDetectorSearchesAgain(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.upload(t)
	f.runAll(t)
	testsupport.Exec(t, f.pool, `UPDATE carlina.face_searches SET detector = 'an older one'`)
	f.expect(t, faces.Status{Enabled: true, Waiting: 1, Faces: 2})
	f.sees = f.sees[:1]
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 1})
	f.passTime(t, "7 days")
	f.maintain(t)
	if files := f.cutOuts(t); len(files) != 1 {
		t.Errorf("%d cut-outs are left, want 1", len(files))
	}
}

func TestADetectorThatCrashesDoesNotStopTheImport(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	var log bytes.Buffer
	f.worker.options.Logger = slog.New(slog.NewTextHandler(&log, nil))
	f.broken = &media.RenderError{Code: "media.faces_failed", Message: "the search for faces failed", Retryable: true}
	photo := f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if set := f.set(t, photo); set.Small == nil || set.Medium == nil {
		t.Fatalf("previews = %+v", set)
	}
	f.expect(t, faces.Status{Enabled: true, Waiting: 1})
	f.maintain(t)
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.expect(t, faces.Status{Enabled: true, Failed: 1})
	if text := log.String(); strings.Count(text, "code=media.faces_failed") != 1 || strings.Contains(text, photo.AssetID) || strings.Contains(text, "photo.jpg") {
		t.Errorf("log = %s", text)
	}

	// It stays like that for as long as nobody tries again.
	testsupport.Exec(t, f.pool, `UPDATE carlina.jobs SET updated_at = updated_at - interval '30 days'`)
	f.maintain(t)
	f.run(t, MediaSummary{})
	f.broken = nil
	if err := f.faces.RetryFailed(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
}

func TestSwitchingOffStopsTheSearchAndKeepsTheFaces(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.upload(t)
	f.runAll(t)
	f.unseenPhoto(t)
	f.maintain(t)
	f.switchOn(t, false)
	f.runAll(t)
	f.upload(t)
	f.runAll(t)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Searched: 1, Faces: 2})
	if len(f.searched) != 1 || len(f.cutOuts(t)) != 2 {
		t.Errorf("searched %d times, %d cut-outs", len(f.searched), len(f.cutOuts(t)))
	}
	f.switchOn(t, true)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Waiting: 2, Faces: 2})
}

func TestDeletingAllFacesLeavesThePhotos(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.upload(t)
	f.runAll(t)
	f.broken = &media.RenderError{Code: "media.faces_failed", Message: "the search for faces failed"}
	f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.maintain(t)
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.broken = nil
	// The faces of an older version would be there for another week.
	f.in(t, func(tx pgx.Tx) error { return faces.Forget(t.Context(), tx, []string{photo.AssetID}) })
	f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	// Another worker has just written a file and will not get to keep it.
	reserved, err := f.faces.Reserve(t.Context(), f.StoreID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeCutOut(t.Context(), f.store, reserved[0], f.sees[0].Path); err != nil {
		t.Fatal(err)
	}
	if files := f.cutOuts(t); len(files) != 5 {
		t.Fatalf("%d cut-outs before the deletion, want 5", len(files))
	}

	if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	f.expect(t, faces.Status{})
	if rows := f.number(t, `SELECT (SELECT count(*) FROM carlina.faces) + (SELECT count(*) FROM carlina.face_searches)`); rows != 0 {
		t.Errorf("%d rows are left", rows)
	}
	f.maintain(t)
	if files := f.cutOuts(t); len(files) != 3 {
		t.Errorf("%d cut-outs right after the deletion, want 3", len(files))
	}
	f.passTime(t, "1 day")
	f.maintain(t)
	if files := f.cutOuts(t); len(files) != 0 {
		t.Errorf("%d cut-outs are left after a day", len(files))
	}
	if set := f.set(t, photo); set.Small == nil || len(f.files(t)) != 6 {
		t.Errorf("previews = %+v with %d files", set, len(f.files(t)))
	}
	if photos := f.number(t, `SELECT count(*) FROM carlina.assets WHERE state = 'active'`); photos != 3 {
		t.Errorf("%d photos are left", photos)
	}

	// All of them can be searched again, also the one that failed.
	f.switchOn(t, true)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 3, Faces: 6})
}

// The search is over when the administrator deletes everything.
func TestASearchThatEndsAfterTheDeletionKeepsNothing(t *testing.T) {
	f := newFaceFixture(t)
	f.unseenPhoto(t)
	f.switchOn(t, true)
	f.maintain(t)
	job, found, err := f.queue.ClaimKind(t.Context(), "media", faces.JobKind, "test")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	work, err := f.faces.Load(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.faces.Publish(t.Context(), job.CurrentLease(), work.Work, nil); !errors.Is(err, previews.ErrGone) {
		t.Fatalf("publish = %v, want ErrGone", err)
	}
	f.expect(t, faces.Status{})
}

func TestANewVersionHasItsOwnFaces(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
	replaced := f.ReplaceOriginal(t, photo.AssetID, f.original(t))
	f.expect(t, faces.Status{Enabled: true, Waiting: 1})
	f.sees = f.sees[:1]
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 1})
	if rows := f.number(t, `SELECT count(*) FROM carlina.face_searches WHERE revision_id <> $1::uuid`, replaced.RevisionID); rows != 0 {
		t.Errorf("%d searches of the version before are left", rows)
	}
	f.in(t, func(tx pgx.Tx) error { return faces.Forget(t.Context(), tx, []string{photo.AssetID}) })
	f.passTime(t, "7 days")
	f.maintain(t)
	if rows := f.number(t, `SELECT count(*) FROM carlina.faces`); rows != 0 || len(f.cutOuts(t)) != 0 {
		t.Errorf("%d faces and %d cut-outs are left of a photo that is gone", rows, len(f.cutOuts(t)))
	}
}
