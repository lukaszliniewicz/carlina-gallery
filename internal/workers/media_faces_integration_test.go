//go:build integration

package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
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
	formats  []imageformat.Format
	// described has the model and the cut-outs of every request for vectors.
	described []string
	// unable is the model that fails.
	unable string
	// cutAgain has the faces that were cut out a second time.
	cutAgain []media.Face
	// markRefined has the places and flags with which marked faces were refined.
	markRefined       []media.Box
	markLookForPoints []bool
	markNoPoints      bool
	markBroken        error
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
		{Box: media.Box{Width: 0.5, Height: 0.5}, Landmarks: [10]float64{-0.01, 0.1}, Score: 0.8125, Pixels: 200, CutOut: media.Box{Width: 1, Height: 1}, Path: path},
	}
	return f
}

func (f *faceFixture) FindFaces(_ context.Context, picture media.Original, use func([]media.Face) error) error {
	contents, err := io.ReadAll(picture.Reader)
	if err != nil {
		return err
	}
	f.searched, f.formats = append(f.searched, string(contents)), append(f.formats, picture.Format)
	if f.broken != nil {
		return f.broken
	}
	return use(f.sees)
}

func (f *faceFixture) CutOutAgain(_ context.Context, _ media.Original, lost []media.Face, use func([]media.Face) error) error {
	f.cutAgain = append(f.cutAgain, lost...)
	made := slices.Clone(lost)
	for index := range made {
		made[index].Path = f.sees[0].Path
	}
	return use(made)
}

func (f *faceFixture) RefineMarked(_ context.Context, _ media.Original, area media.Box, lookForPoints bool, use func(media.MarkedFace) error) error {
	f.markRefined = append(f.markRefined, area)
	f.markLookForPoints = append(f.markLookForPoints, lookForPoints)
	if f.markBroken != nil {
		return f.markBroken
	}
	face := media.Face{Box: area, CutOut: media.Box{Width: 1, Height: 1}, Path: f.sees[0].Path}
	found := false
	if lookForPoints && !f.markNoPoints {
		face.Landmarks, face.Pixels, found = f.sees[0].Landmarks, f.sees[0].Pixels, true
	}
	return use(media.MarkedFace{Face: face, Found: found})
}

func (f *faceFixture) DescribeFaces(_ context.Context, model string, cutOuts []media.CutOut) ([][]float32, error) {
	var vectors [][]float32
	request := model + ":"
	for _, face := range cutOuts {
		request += " " + string(face.JPEG)
		vectors = append(vectors, []float32{float32(face.Area.Width), float32(face.Landmarks[0]), 0})
	}
	f.described = append(f.described, request)
	if model == f.unable {
		return nil, &media.RenderError{Code: "media.faces_failed", Message: "the program for faces failed", Retryable: true}
	}
	return vectors, nil
}

// vectors counts the faces that each model knows.
func (f *faceFixture) vectors(t *testing.T) map[string]int {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT model, count(*) FROM carlina.face_vectors GROUP BY model`)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	var model string
	var count int
	if _, err := pgx.ForEachRow(rows, []any{&model, &count}, func() error { counts[model] = count; return nil }); err != nil {
		t.Fatal(err)
	}
	return counts
}

// stillToSearch is what the People page tells a member.
func (f *faceFixture) stillToSearch(t *testing.T, userID string, want int) {
	t.Helper()
	if photos, err := f.faces.Unsearched(t.Context(), userID); err != nil || photos != want {
		t.Fatalf("%d photos are still to be searched, %v, want %d", photos, err, want)
	}
}

func (f *faceFixture) switchOn(t *testing.T, enabled bool) {
	t.Helper()
	if err := f.faces.Choose(t.Context(), f.admin, faces.Choice{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
}

// expect leaves out how many photos there are, which has a test of its own.
func (f *faceFixture) expect(t *testing.T, want faces.Status) {
	t.Helper()
	got, err := f.faces.Status(t.Context())
	got.Photos = 0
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
		"switch on":  func() error { return f.faces.Choose(t.Context(), stranger, faces.Choice{Enabled: new(true)}) },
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
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Waiting: 1, Faces: 2}) // Their vectors come next.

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

// A photo that was searched still waits for the vectors of its faces, so these two
// numbers do not add up to all photos.
func TestAPhotoCountsOnceWhileItsFacesWaitForVectors(t *testing.T) {
	f := newFaceFixture(t)
	count := func(photos, searched, waiting int) {
		t.Helper()
		if got, err := f.faces.Status(t.Context()); err != nil || got.Photos != photos || got.Searched != searched || got.Waiting != waiting {
			t.Fatalf("status = %+v, %v, want %d photos, %d searched and %d waiting", got, err, photos, searched, waiting)
		}
	}
	f.switchOn(t, true)
	f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	count(1, 1, 1)
	trashed := f.unseenPhoto(t)
	count(2, 1, 2)
	f.SetTrashed(t, trashed.AssetID, true)
	count(1, 1, 1)
	f.maintain(t)
	f.runAll(t)
	count(1, 1, 0)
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

// The photos that the gallery has already come after new photos, and faces after previews.
func TestPhotosFromBeforeAreSearchedInTheBackground(t *testing.T) {
	f := newFaceFixture(t)
	original := f.original(t)
	original.Width, original.Height = 1536, 1024
	withPreview, without := f.AddPhoto(t, original), f.unseenPhoto(t)
	large := f.AddPreview(t, withPreview, "large") // This one is 768 pixels wide.
	testsupport.WritePreviewFile(t, f.root, large, "large")
	f.switchOn(t, true)
	// And it is a JPEG XL.
	testsupport.Exec(t, f.pool, `UPDATE carlina.previews SET format = 'jxl' WHERE preview_id = $1::uuid`, large)
	path := filepath.Join(f.root, "previews", large[:2], large)
	if err := os.Rename(path+".jpg", path+".jxl"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, faces.Status{Enabled: true, Waiting: 2})
	f.maintain(t)
	f.photo(t)
	f.upload(t)
	var order []string
	for range 9 {
		if _, err := f.worker.RunOnce(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		var kind string
		if err := f.pool.QueryRow(t.Context(), `SELECT kind FROM carlina.jobs WHERE state = 'succeeded' ORDER BY finished_at DESC LIMIT 1`).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		order = append(order, kind)
	}
	// The first one is open on a screen. The others are for the photos from before.
	want := []string{"media.preview", "media.inspect", "media.preview", "media.preview", "media.faces", "media.people", "media.faces", "media.people", "media.faces"}
	if !slices.Equal(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
	found := f.searched[len(f.searched)-2:]
	slices.Sort(found)
	if found[0] != "large" || !strings.HasPrefix(found[1], "the original of") {
		t.Errorf("searched %q, want the large preview of one photo and the original of the other", found)
	}
	if !slices.Contains(f.formats, imageformat.FormatJXL) {
		t.Errorf("the large preview was read as something else than JPEG XL: %v", f.formats)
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
	f.stillToSearch(t, f.UserID, 1)
	f.maintain(t)
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.expect(t, faces.Status{Enabled: true, Failed: 1})
	f.stillToSearch(t, f.UserID, 0)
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
	f.stillToSearch(t, f.UserID, 0)
}

func TestAMemberHearsOfPhotosStillToSearch(t *testing.T) {
	f := newFaceFixture(t)
	viewer, stranger := f.AddMember(t, "viewer", "viewer"), f.AddMember(t, "stranger", "viewer")
	testsupport.Exec(t, f.pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, stranger)
	f.unseenPhoto(t)
	f.stillToSearch(t, viewer, 0)
	f.switchOn(t, true)
	trashed := f.unseenPhoto(t)
	f.stillToSearch(t, viewer, 2)
	f.stillToSearch(t, stranger, 0)
	f.SetTrashed(t, trashed.AssetID, true)
	f.stillToSearch(t, viewer, 1)
	f.maintain(t)
	f.runAll(t)
	f.stillToSearch(t, viewer, 0)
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
	if rows := f.number(t, `SELECT (SELECT count(*) FROM carlina.faces) + (SELECT count(*) FROM carlina.face_searches) +
		(SELECT count(*) FROM carlina.face_vectors) + (SELECT count(*) FROM carlina.people) + (SELECT count(*) FROM carlina.person_faces)`); rows != 0 {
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
	if err := f.faces.Publish(t.Context(), job.CurrentLease(), work.Work, nil); !errors.Is(err, previews.ErrGone) {
		t.Fatalf("publish = %v, want ErrGone", err)
	}
	f.expect(t, faces.Status{})

	// The next search can be through before this one ends.
	f.switchOn(t, true)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
	if err := f.faces.Publish(t.Context(), job.CurrentLease(), work.Work, nil); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Errorf("publish after the next search = %v, want ErrCancellationRequested", err)
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
}

// A search that fails for good after that does not keep its photo from the next one.
func TestASearchThatFailsAfterTheDeletionIsForgotten(t *testing.T) {
	f := newFaceFixture(t)
	f.unseenPhoto(t)
	f.switchOn(t, true)
	f.maintain(t)
	job, found, err := f.queue.ClaimKind(t.Context(), "media", faces.JobKind, "test")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	ended, err := f.queue.Fail(t.Context(), job.CurrentLease(), jobs.Failure{Code: "media.faces_failed", Message: "the search for faces failed"})
	if err != nil || ended.State != jobs.StateCancelled {
		t.Fatalf("the search ended as %s, %v", ended.State, err)
	}
	f.switchOn(t, true)
	f.expect(t, faces.Status{Enabled: true, Waiting: 1})
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
}

// The faces of a new photo and of one from before get their vectors from the same
// kind of job. Nobody has to look through the library for a new photo.
func TestEveryFaceGetsAVector(t *testing.T) {
	f := newFaceFixture(t)
	f.sees[1].Score = 0.625 // This is not certain to be a face, and does not count.
	f.switchOn(t, true)
	f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 1})
	if want := []string{media.SFace + ": a cut-out a cut-out"}; !slices.Equal(f.described, want) {
		t.Errorf("described %q, want %q", f.described, want)
	}
	// Which vector belongs to which face shows in its numbers.
	if right := f.number(t, `
		SELECT count(*) FROM carlina.face_vectors AS vector JOIN carlina.faces AS face USING (face_id)
		WHERE vector.model = $1 AND vector.embedding <-> ARRAY[face.cutout_width, face.landmarks[1], 0]::real[]::halfvec < 0.001`, media.SFace); right != 2 {
		t.Errorf("%d faces have their own vector, want 2", right)
	}

	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 2, Faces: 2})
	if got := f.vectors(t); got[media.SFace] != 4 {
		t.Errorf("vectors = %v", got)
	}
	f.maintain(t)
	f.run(t, MediaSummary{})
}

// Without its vectors, a face can still be seen. The search is not repeated.
func TestAModelThatFailsKeepsTheFaces(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.unable = media.SFace
	f.maintain(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1}) // The previews.
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Failed: 1, Faces: 2})
	f.unable = ""
	if err := f.faces.RetryFailed(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
	if len(f.searched) != 1 {
		t.Errorf("searched %d times, want once", len(f.searched))
	}
}

// A new search would find the same faces under other IDs, and nobody would know any
// more whose they are.
func TestALostCutOutIsMadeAgain(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	files, before := f.cutOuts(t), f.belongings(t)
	testsupport.Exec(t, f.pool, `DELETE FROM carlina.face_vectors`)
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Faces: 2})
	if got := f.vectors(t); got[media.SFace] != 2 || len(f.searched) != 1 || len(f.cutAgain) != 1 {
		t.Errorf("vectors = %v after %d searches, %d faces cut out again", got, len(f.searched), len(f.cutAgain))
	}
	if now := f.cutOuts(t); !slices.Equal(now, files) || f.belongings(t) != before {
		t.Errorf("cut-outs = %q, want %q", now, files)
	}
	if lost := f.cutAgain[0]; !slices.ContainsFunc(f.sees, func(face media.Face) bool { return face.CutOut == lost.CutOut && face.Pixels == lost.Pixels }) {
		t.Errorf("cut out again: %+v", lost)
	}
}

// Somebody opens a picture whose file is gone, long after the job for the photo.
func TestALostCutOutIsMadeAgainForWhoeverOpensIt(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	files, before := f.cutOuts(t), f.belongings(t)
	lost := strings.TrimSuffix(filepath.Base(files[0]), ".jpg")
	lose := func() {
		t.Helper()
		if err := os.Remove(files[0]); err != nil {
			t.Fatal(err)
		}
		for range 2 { // Two people open it.
			if err := f.faces.Lost(t.Context(), lost); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.switchOn(t, false)
	lose()
	f.runAll(t)
	if got := f.vectors(t); got[media.SFace] != 2 || len(f.cutOuts(t)) != 1 {
		t.Errorf("with the search off, there are vectors %v and %d cut-outs", got, len(f.cutOuts(t)))
	}
	f.switchOn(t, true)
	if err := f.faces.Lost(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	f.runAll(t)
	if now := f.cutOuts(t); !slices.Equal(now, files) || f.belongings(t) != before {
		t.Errorf("cut-outs = %q, want %q", now, files)
	}
	if got := f.vectors(t); got[media.SFace] != 2 || len(f.searched) != 1 || len(f.cutAgain) != 1 {
		t.Errorf("vectors = %v after %d searches, %d faces cut out again", got, len(f.searched), len(f.cutAgain))
	}
	lose()
	f.runAll(t)
	if now := f.cutOuts(t); !slices.Equal(now, files) || len(f.cutAgain) != 2 {
		t.Errorf("the second time, cut-outs = %q, want %q", now, files)
	}
}

// belongings says which person each place in a photo belongs to.
func (f *faceFixture) belongings(t *testing.T) (text string) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(string_agg(concat_ws(' ', face.x, member.person_id, member.confirmed, member.origin_id IS NOT NULL), ', ' ORDER BY face.x), '')
		FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id)`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

func TestAJobSortsNewFaces(t *testing.T) {
	f := newFaceFixture(t)
	f.sees[1].Score = 0.625
	f.sees = append(f.sees, media.Face{Box: media.Box{X: 0.75, Width: 0.125, Height: 0.125}, Landmarks: [10]float64{1, 0}, Score: 0.9, Pixels: 200,
		CutOut: media.Box{Width: 0.0625, Height: 0.5}, Path: f.sees[0].Path})
	f.switchOn(t, true)
	for range 3 {
		f.upload(t)
	}
	f.runAll(t)
	if jobs := f.number(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.people' AND state = 'succeeded' AND idempotency_key IS NULL`); jobs == 0 {
		t.Error("no job has sorted")
	}
	// The third face is the same one in all photos. The first one is not like itself
	// for the model of this test, and the second one is not certain.
	if groups := f.number(t, `SELECT count(*) FROM carlina.people WHERE waiting_since IS NULL`); groups != 4 {
		t.Errorf("%d groups, want 4", groups)
	}
	if largest := f.number(t, `SELECT max(number) FROM (SELECT count(*) AS number FROM carlina.person_faces GROUP BY person_id) AS counted`); largest != 3 {
		t.Errorf("the largest group has %d faces, want 3", largest)
	}

	// A job that has failed for good does not keep the next faces waiting.
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.jobs (queue, kind, idempotency_key, payload, state, finished_at)
		VALUES ('media', 'media.people', 'people:' || $1::text, jsonb_build_object('library_id', $1::text), 'dead', now())`, f.LibraryID)
	f.upload(t)
	f.runAll(t)
	if waiting := f.number(t, `SELECT count(*) FROM carlina.people WHERE waiting_since IS NOT NULL`); waiting != 0 {
		t.Errorf("%d faces are still waiting", waiting)
	}
}

// Even if nothing new comes, whoever waits is looked at in the end. What somebody has
// decided needs that also while the search is switched off.
func TestAFailedJobForPeopleStartsAgain(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.upload(t)
	f.runAll(t)
	f.switchOn(t, false)
	testsupport.Exec(t, f.pool, `UPDATE carlina.people SET waiting_since = now()`)
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.jobs (queue, kind, idempotency_key, payload, state, finished_at)
		VALUES ('media', 'media.people', 'people:' || $1::text, jsonb_build_object('library_id', $1::text), 'dead', now())`, f.LibraryID)
	for _, wanted := range []int{2, 0} { // the first time, it has only just failed
		f.maintain(t)
		f.runAll(t)
		if waiting := f.number(t, `SELECT count(*) FROM carlina.people WHERE waiting_since IS NOT NULL`); waiting != wanted {
			t.Errorf("%d faces are waiting, want %d", waiting, wanted)
		}
		testsupport.Exec(t, f.pool, `UPDATE carlina.jobs SET finished_at = finished_at - interval '11 minutes' WHERE state = 'dead'`)
	}
}

// What somebody has said about a face holds for whatever is found in its place: by a
// better detector, or in a file that another program has written again.
func TestAFaceInTheSamePlaceIsTheSamePerson(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.AddPhoto(t, f.originalOf(t, 600, 400))
	f.maintain(t)
	f.runAll(t)
	testsupport.Exec(t, f.pool, `UPDATE carlina.person_faces SET confirmed = TRUE`)
	testsupport.Exec(t, f.pool, `UPDATE carlina.people SET name = 'Anna', cover_id = (SELECT face_id FROM carlina.person_faces AS face WHERE face.person_id = people.person_id)`)
	testsupport.Exec(t, f.pool, `
		WITH other AS (INSERT INTO carlina.people (library_id) SELECT library_id FROM carlina.libraries RETURNING person_id)
		INSERT INTO carlina.faces_taken_away (face_id, person_id) SELECT face_id, other.person_id FROM carlina.person_faces, other`)
	before := f.belongings(t)
	known := func() string {
		return strings.Join([]string{f.belongings(t), "covers", strconv.Itoa(f.number(t, `SELECT count(*) FROM carlina.people JOIN carlina.person_faces ON face_id = cover_id`)),
			"taken away", strconv.Itoa(f.number(t, `SELECT count(*) FROM carlina.faces_taken_away`))}, " ")
	}
	want := before + " covers 2 taken away 2"

	testsupport.Exec(t, f.pool, `UPDATE carlina.face_searches SET detector = 'an older one'`)
	f.sees[0].Box.X, f.sees[0].Score, f.sees[1].Score = 0.251, 0.8, 0.7
	f.maintain(t)
	f.runAll(t)
	want = strings.Replace(want, "0.25 ", "0.251 ", 1)
	if got := known(); got != want {
		t.Errorf("after another detector: %s, want %s", got, want)
	}

	f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 600, 400))
	f.maintain(t)
	f.runAll(t)
	if got := known(); got != want {
		t.Errorf("after a new file of the same size: %s, want %s", got, want)
	}

	// In a photo that somebody has cut, the places are others.
	f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 400, 400))
	f.maintain(t)
	f.runAll(t)
	if confirmed := f.number(t, `SELECT count(*) FROM carlina.person_faces WHERE confirmed`); confirmed != 0 {
		t.Errorf("%d faces of a photo that was cut are confirmed", confirmed)
	}
	if names := f.number(t, `SELECT count(*) FROM carlina.people WHERE name <> ''`); names != 0 {
		t.Errorf("%d people without a face are left", names)
	}
}

func (f *faceFixture) originalOf(t *testing.T, width, height int) testsupport.Original {
	t.Helper()
	original := f.original(t)
	original.Width, original.Height = width, height
	return original
}

// What the server with the file of the other model does.
const (
	notThere int32 = iota
	stopsHalfway
	sendsAll
)

// modelServer has the file of the other model.
func (f *faceFixture) modelServer(t *testing.T) (service *faces.Service, does *atomic.Int32) {
	t.Helper()
	contents, does := []byte("numbers about faces"), new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch does.Load() {
		case notThere:
			http.NotFound(writer, request)
		case stopsHalfway:
			writer.Header().Set("Content-Length", strconv.Itoa(len(contents)))
			_, _ = writer.Write(contents[:7])
			_ = http.NewResponseController(writer).Flush()
			<-request.Context().Done()
		default:
			http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(contents))
		}
	}))
	t.Cleanup(server.Close)
	hash := sha256.Sum256(contents)
	service = faces.NewService(f.faces, filepath.Join(t.TempDir(), "models"))
	service.Files.Address, service.Files.Client = server.URL+"/", server.Client()
	service.Files.Files = []modelfiles.File{{Name: "model", Bytes: int64(len(contents)), SHA256: hex.EncodeToString(hash[:])}}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.Run(ctx, slog.New(slog.DiscardHandler))
	}()
	t.Cleanup(func() { stop(); <-done })
	return service, does
}

// waitForBytes returns when that much of the file is there.
func waitForBytes(t *testing.T, service *faces.Service, want int64) {
	t.Helper()
	var here int64
	for range 1000 {
		if _, here = service.Files.Sizes(); here == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d bytes of the file are there, want %d", here, want)
}

func (f *faceFixture) choose(t *testing.T, service *faces.Service, model string) {
	t.Helper()
	if err := service.Choose(t.Context(), f.admin, faces.Choice{Model: &model}); err != nil {
		t.Fatal(err)
	}
}

// waitForModel returns when the chosen model is that far.
func (f *faceFixture) waitForModel(t *testing.T, service *faces.Service, name, state string, problem modelfiles.Problem) {
	t.Helper()
	var model faces.Model
	var err error
	for range 1000 {
		if model, err = service.Model(t.Context()); err == nil && model.Name == name && model.State == state && model.Problem == problem {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("model = %+v, %v, want %s %s", model, err, name, state)
}

func TestAnotherModelLearnsWhileThePresentOneStaysInUse(t *testing.T) {
	f := newFaceFixture(t)
	service, server := f.modelServer(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	testsupport.Exec(t, f.pool, `UPDATE carlina.people SET name = 'Anna' WHERE person_id = (SELECT min(person_id::text)::uuid FROM carlina.people)`)
	before := f.belongings(t)

	// Its file does not come. That does not concern the present one.
	f.choose(t, service, faces.BuffaloL)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateFetching, modelfiles.NoConnection)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	if got := f.vectors(t); got[media.SFace] != 4 || got[media.BuffaloL] != 0 {
		t.Errorf("vectors = %v, want only those of the present model", got)
	}

	// Now it is there, but does not work. Then it is not put to use.
	server.Store(sendsAll)
	f.unable = media.BuffaloL
	f.choose(t, service, faces.BuffaloL) // Somebody tries again.
	f.waitForModel(t, service, faces.BuffaloL, faces.StateLearning, "")
	f.expect(t, faces.Status{Enabled: true, Searched: 2, Waiting: 2, Faces: 4})
	for range 6 {
		f.maintain(t)
		f.runAll(t)
		time.Sleep(5 * time.Millisecond)
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 2, Failed: 2, Faces: 4})
	f.waitForModel(t, service, faces.BuffaloL, faces.StateLearning, "")

	f.unable = ""
	if err := f.faces.RetryFailed(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.RunOnce(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	if got := f.vectors(t); got[media.SFace] != 4 || got[media.BuffaloL] != 2 {
		t.Errorf("vectors = %v after half of the photos", got)
	}
	f.runAll(t)
	// Whoever changes their mind right before it takes over keeps the present one.
	present, other := faces.SFace, faces.BuffaloL
	if err := f.faces.Choose(t.Context(), f.admin, faces.Choice{Model: &present}); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	if got := f.vectors(t); got[media.SFace] != 4 {
		t.Errorf("vectors = %v, although the other model is not wanted any more", got)
	}
	if err := f.faces.Choose(t.Context(), f.admin, faces.Choice{Model: &other}); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	f.runAll(t)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateInUse, "")
	f.expect(t, faces.Status{Enabled: true, Searched: 2, Faces: 4})
	if got := f.vectors(t); len(got) != 1 || got[media.BuffaloL] != 4 || len(f.searched) != 2 {
		t.Errorf("vectors = %v after %d searches", got, len(f.searched))
	}
	if waiting := f.number(t, `SELECT count(*) FROM carlina.people WHERE waiting_since IS NOT NULL`); waiting != 0 || !strings.Contains(f.belongings(t), strings.Split(before, ", ")[1]) {
		t.Errorf("%d faces are waiting, and they belong to %s, before to %s", waiting, f.belongings(t), before)
	}

	// The choice outlasts the other switch, and a job that had begun with the old model adds
	// nothing.
	f.switchOn(t, false)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	job, found, err := f.queue.ClaimKind(t.Context(), "media", faces.JobKind, "test")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	work, err := f.faces.Load(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.searchPhoto(t.Context(), job, work); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.describeFaces(t.Context(), job, work.Work, media.SFace); err != nil {
		t.Fatal(err)
	}
	if got := f.vectors(t); got[media.SFace] != 0 {
		t.Errorf("vectors = %v", got)
	}
}

func TestTheWayBackToTheModelOfTheGallery(t *testing.T) {
	f := newFaceFixture(t)
	service, server := f.modelServer(t)
	server.Store(sendsAll)
	// Nobody has named anybody yet, so nobody misses the first model.
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	before := f.belongings(t)
	f.choose(t, service, faces.BuffaloL)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateInUse, "")
	f.maintain(t)
	f.runAll(t)
	if got := f.vectors(t); len(got) != 1 || got[media.BuffaloL] != 2 {
		t.Errorf("vectors = %v, want only those of the chosen model", got)
	}
	if waiting, exemplars := f.number(t, `SELECT count(*) FROM carlina.people WHERE waiting_since IS NOT NULL`), f.number(t, `SELECT count(*) FROM carlina.exemplars WHERE model = $1`, media.BuffaloL); f.belongings(t) != before || waiting != 0 || exemplars == 0 {
		t.Errorf("faces belong to %s, before to %s, with %d waiting and %d that stand for somebody", f.belongings(t), before, waiting, exemplars)
	}
	testsupport.Exec(t, f.pool, `UPDATE carlina.people SET name = 'Anna' WHERE person_id = (SELECT min(person_id::text)::uuid FROM carlina.people)`)

	f.choose(t, service, faces.SFace)
	f.waitForModel(t, service, faces.SFace, faces.StateLearning, "")
	if service.Files.Check() != nil {
		t.Error("the file is gone, although its model is still in use")
	}
	// Whoever changes their mind has lost nothing.
	f.choose(t, service, faces.BuffaloL)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateInUse, "")
	f.choose(t, service, faces.SFace)
	// The model says that it is learning before there is any work for it, so one look may come too early.
	for range 100 {
		f.maintain(t)
		f.runAll(t)
		if model, err := service.Model(t.Context()); err != nil || model.State == faces.StateInUse {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.waitForModel(t, service, faces.SFace, faces.StateInUse, "")
	if got := f.vectors(t); len(got) != 1 || got[media.SFace] != 2 {
		t.Errorf("vectors = %v, want only those of the model of the gallery", got)
	}
	// The next look finds that the file has no use any more.
	f.choose(t, service, faces.SFace)
	waitForBytes(t, service, 0)

	// Without any faces, the chosen model is the only one.
	f.choose(t, service, faces.BuffaloL)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateLearning, "")
	if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	f.waitForModel(t, service, faces.BuffaloL, faces.StateInUse, "")
	f.expect(t, faces.Status{})
}

func TestTheWayBackNeedsNoFile(t *testing.T) {
	f := newFaceFixture(t)
	service, server := f.modelServer(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)

	// Whoever stops the download halfway does not keep half of it.
	server.Store(stopsHalfway)
	f.choose(t, service, faces.BuffaloL)
	waitForBytes(t, service, 7)
	f.choose(t, service, faces.SFace)
	waitForBytes(t, service, 0)
	f.waitForModel(t, service, faces.SFace, faces.StateInUse, "")

	server.Store(sendsAll)
	f.choose(t, service, faces.BuffaloL)
	f.waitForModel(t, service, faces.BuffaloL, faces.StateInUse, "")
	f.maintain(t)
	f.runAll(t)
	testsupport.Exec(t, f.pool, `UPDATE carlina.people SET name = 'Anna' WHERE person_id = (SELECT min(person_id::text)::uuid FROM carlina.people)`)

	// The file is lost, and does not come again.
	server.Store(notThere)
	if err := service.Files.Remove(); err != nil {
		t.Fatal(err)
	}
	f.choose(t, service, faces.SFace)
	for range 1000 {
		if f.number(t, `SELECT count(*) FROM carlina.settings WHERE topic = 'faces' AND value->'models' ? 'sface'`) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for range 2 {
		f.maintain(t)
		f.runAll(t)
	}
	f.waitForModel(t, service, faces.SFace, faces.StateInUse, "")
	if got := f.vectors(t); len(got) != 1 || got[media.SFace] != 2 {
		t.Errorf("vectors = %v, want only those of the model of the gallery", got)
	}
}

// After an update of the gallery, the model that comes with it may have another
// name. The vectors of the one before go face by face.
func TestAnUpdatedModelReplacesItsVectors(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	f.unseenPhoto(t)
	f.maintain(t)
	f.runAll(t)
	testsupport.Exec(t, f.pool, `UPDATE carlina.face_vectors SET model = 'an older one'`)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Waiting: 1, Faces: 2})
	f.maintain(t)
	f.runAll(t)
	if got := f.vectors(t); len(got) != 1 || got[media.SFace] != 2 || len(f.searched) != 1 {
		t.Errorf("vectors = %v after %d searches", got, len(f.searched))
	}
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
	if rows := f.number(t, `SELECT (SELECT count(*) FROM carlina.faces) + (SELECT count(*) FROM carlina.face_vectors) + (SELECT count(*) FROM carlina.people)`); rows != 0 || len(f.cutOuts(t)) != 0 {
		t.Errorf("%d faces and %d cut-outs are left of a photo that is gone", rows, len(f.cutOuts(t)))
	}
}
