//go:build integration

package workers

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func (f *faceFixture) searchEmptyPhoto(t *testing.T) testsupport.Photo {
	t.Helper()
	seen := f.sees
	f.sees = nil
	photo := f.AddPhoto(t, f.originalOf(t, 600, 400))
	f.maintain(t)
	f.runAll(t)
	f.sees = seen
	return photo
}

func (f *faceFixture) mark(t *testing.T, photo testsupport.Photo, name string, area photolist.Area) (photolist.PhotoFace, string) {
	t.Helper()
	face, undo, err := people.New(f.pool).Mark(t.Context(), changelog.Actor{UserID: f.UserID, SessionID: testsupport.SignedIn(t, f.pool, f.UserID)}, photo.AssetID, people.MarkInput{Area: area, Who: people.Who{Name: &name}})
	if err != nil {
		t.Fatal(err)
	}
	return face, undo
}

func (f *faceFixture) text(t *testing.T, query string, arguments ...any) (text string) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), query, arguments...).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

func checkMarkFile(t *testing.T, f *faceFixture, faceID string) {
	t.Helper()
	key, err := storage.FaceObjectKey(faceID)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(key))); err != nil || info.Size() == 0 {
		t.Errorf("the cut-out of the mark is missing: %v", err)
	}
}

func TestAMarkedFaceGetsItsCutOutPointsAndVector(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	if !mark.ByHand || mark.Face.Picture != "" {
		t.Fatalf("the mark is already %+v", mark)
	}
	f.runAll(t)
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face WHERE face_id = $1::uuid AND by_hand AND score IS NULL
		  AND landmarks IS NOT NULL AND pixels IS NOT NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL`,
		mark.Face.ID); got != 1 {
		t.Errorf("the mark was not made: %d; jobs: %s", got, f.text(t, `SELECT string_agg(kind || ':' || state || ':' || COALESCE(last_error_code,''), ' | ') FROM carlina.jobs`))
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, mark.Face.ID); got != 1 {
		t.Errorf("%d vectors for the mark", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.exemplars WHERE face_id = $1::uuid`, mark.Face.ID); got != 1 {
		t.Errorf("%d exemplars for the mark", got)
	}
	checkMarkFile(t, f, mark.Face.ID)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, ByHand: 1})
	if len(f.markRefined) != 1 || !f.markLookForPoints[0] ||
		math.Abs(f.markRefined[0].X-0.7) > 1e-6 || math.Abs(f.markRefined[0].Width-0.1) > 1e-6 {
		t.Errorf("refined %v with %v", f.markRefined, f.markLookForPoints)
	}
}

func TestAMarkedFaceWithoutPointsStaysWithoutAVector(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	f.markNoPoints = true
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	f.runAll(t)
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face WHERE face_id = $1::uuid AND by_hand AND score IS NULL
		  AND landmarks IS NULL AND pixels IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL`,
		mark.Face.ID); got != 1 {
		t.Errorf("the cut-out of the mark was not made: %d", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, mark.Face.ID); got != 0 {
		t.Errorf("%d vectors for a mark without points", got)
	}
	checkMarkFile(t, f, mark.Face.ID)
	complete, err := f.faces.TopUp(t.Context())
	if err != nil || !complete {
		t.Errorf("the backlog is not empty with a mark without points: %t, %v", complete, err)
	}
	if got := f.number(t, `
		SELECT count(*) FROM carlina.jobs WHERE kind = 'media.faces' AND payload ->> 'asset_id' = $1
		  AND state IN ('queued', 'waiting', 'running')`, photo.AssetID); got != 0 {
		t.Errorf("%d face jobs wait for a mark without points", got)
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 1, ByHand: 1})

	// Its cut-out comes back if the file is lost.
	if err := os.Remove(f.cutOuts(t)[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.faces.Lost(t.Context(), mark.Face.ID); err != nil {
		t.Fatal(err)
	}
	f.runAll(t)
	checkMarkFile(t, f, mark.Face.ID)
}

func TestAMarkSurvivesAnotherSearchAndNewVersions(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	seen := f.sees
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	f.runAll(t)
	faceID := mark.Face.ID
	personID := mark.Person.ID

	// Another detector searches the same version again and finds no face there.
	f.sees = nil
	testsupport.Exec(t, f.pool, `UPDATE carlina.face_searches SET detector = 'an older one'`)
	f.maintain(t)
	f.runAll(t)
	f.sees = seen
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid AND by_hand AND landmarks IS NOT NULL
		  AND store_id IS NOT NULL AND skip_points = FALSE`, faceID); got != 1 {
		t.Errorf("another detector lost the mark: %d", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); got != 1 {
		t.Errorf("another detector lost the vector of the mark: %d", got)
	}
	// The same detector searches again, because the search has been forgotten.
	f.sees = nil
	testsupport.Exec(t, f.pool, `DELETE FROM carlina.face_searches WHERE asset_id = $1::uuid`, photo.AssetID)
	f.maintain(t)
	f.runAll(t)
	f.sees = seen
	if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid AND by_hand`, faceID); got != 1 {
		t.Errorf("a search again lost the mark")
	}

	// A new version of the same size: the mark moves, forgets what was derived
	// and gets it again.
	replaced := f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 600, 400))
	f.maintain(t)
	f.runAll(t)
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
		WHERE face.face_id = $1::uuid AND face.by_hand AND face.revision_id = $2::uuid
		  AND face.landmarks IS NOT NULL AND face.store_id IS NOT NULL AND member.person_id = $3::uuid AND face.skip_points = FALSE`,
		faceID, replaced.RevisionID, personID); got != 1 {
		t.Errorf("the mark did not come back on the new version: %d", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); got != 1 {
		t.Errorf("%d vectors after the new version", got)
	}
	if len(f.markLookForPoints) < 2 || !f.markLookForPoints[len(f.markLookForPoints)-1] {
		t.Errorf("points were not looked for in the version of the same size: %v", f.markLookForPoints)
	}

	// A new version of another size: the mark stays with its person and place,
	// its job makes only the cut-out and looks for no points, and no vector is made.
	smaller := f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 400, 400))
	f.maintain(t)
	f.runAll(t)
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
		WHERE face.face_id = $1::uuid AND face.by_hand AND face.revision_id = $2::uuid
		  AND face.skip_points AND face.landmarks IS NULL AND face.pixels IS NULL AND face.store_id IS NOT NULL
		  AND member.person_id = $3::uuid`,
		faceID, smaller.RevisionID, personID); got != 1 {
		t.Errorf("the mark on a photo of another size is %d", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); got != 0 {
		t.Errorf("%d vectors for a mark whose photo changed size", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.exemplars WHERE face_id = $1::uuid`, faceID); got != 0 {
		t.Errorf("%d exemplars for a mark whose photo changed size", got)
	}
	if len(f.markLookForPoints) < 3 || f.markLookForPoints[len(f.markLookForPoints)-1] {
		t.Errorf("points were looked for in the version of another size: %v", f.markLookForPoints)
	}
	checkMarkFile(t, f, faceID)
}

func TestANewSearchThatFindsAFaceAtAMarkTakesOverThePerson(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	area := photolist.Area{
		X: float32(f.sees[0].Box.X), Y: float32(f.sees[0].Box.Y),
		Width: float32(f.sees[0].Box.Width), Height: float32(f.sees[0].Box.Height),
	}
	mark, _ := f.mark(t, photo, "Anna", area)
	f.runAll(t)
	f.sees = []media.Face{f.sees[0]}
	testsupport.Exec(t, f.pool, `UPDATE carlina.face_searches SET detector = 'an older one'`)
	f.maintain(t)
	f.runAll(t)
	if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid`, mark.Face.ID); got != 0 {
		t.Errorf("the mark is still there")
	}
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
		WHERE face.revision_id = $1::uuid AND NOT face.by_hand AND member.person_id = $2::uuid AND member.confirmed`,
		photo.RevisionID, mark.Person.ID); got != 1 {
		t.Errorf("%d finds took over the person, want 1", got)
	}
}

func TestALateMarkJobChangesNothing(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *faceFixture, photo testsupport.Photo, mark photolist.PhotoFace, jobID string){
		"the mark is gone": func(t *testing.T, f *faceFixture, photo testsupport.Photo, mark photolist.PhotoFace, _ string) {
			if _, err := people.New(f.pool).DeleteMark(t.Context(), changelog.Actor{UserID: f.UserID, SessionID: testsupport.SignedIn(t, f.pool, f.UserID)}, mark.Face.ID); err != nil {
				t.Fatal(err)
			}
		},
		"faces are off": func(t *testing.T, f *faceFixture, _ testsupport.Photo, _ photolist.PhotoFace, _ string) {
			f.switchOn(t, false)
		},
		"the photo is another version": func(t *testing.T, f *faceFixture, photo testsupport.Photo, _ photolist.PhotoFace, _ string) {
			f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 600, 400))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFaceFixture(t)
			f.switchOn(t, true)
			photo := f.searchEmptyPhoto(t)
			mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
			job, found, err := f.queue.ClaimKind(t.Context(), "media", media.FaceMarkJobKind, "test")
			if err != nil || !found {
				t.Fatalf("claim = %t, %v", found, err)
			}
			work, err := f.faces.LoadMark(t.Context(), job)
			if err != nil {
				t.Fatal(err)
			}
			change(t, f, photo, mark, job.ID)
			err = f.faces.PublishMark(t.Context(), job.CurrentLease(), work.Work, work.FaceID,
				media.MarkedFace{Face: media.Face{CutOut: media.Box{Width: 1, Height: 1}, Landmarks: f.sees[0].Landmarks, Pixels: 96}, Found: true},
				4, "0000000000000000000000000000000000000000000000000000000000000000", map[string][]float32{media.SFace: {1, 0, 0, 0, 0, 0, 0, 0}})
			if !errors.Is(err, previews.ErrGone) {
				t.Errorf("the late job = %v, want ErrGone", err)
			}
			if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid AND store_id IS NOT NULL`, mark.Face.ID); got != 0 {
				t.Errorf("the late job changed the mark")
			}
			if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, mark.Face.ID); got != 0 {
				t.Errorf("the late job made %d vectors", got)
			}
		})
	}
}

func TestDeletingAllFacesCountsAndDeletesMarks(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, ByHand: 1})
	if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	f.expect(t, faces.Status{})
	if got := f.number(t, `SELECT (SELECT count(*) FROM carlina.faces) + (SELECT count(*) FROM carlina.face_vectors) + (SELECT count(*) FROM carlina.person_faces) + (SELECT count(*) FROM carlina.people)`); got != 0 {
		t.Errorf("%d rows are left after deleting all faces", got)
	}
	key, _ := storage.FaceObjectKey(mark.Face.ID)
	f.passTime(t, "1 day")
	f.maintain(t)
	if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(key))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mark's file is still there after %v", err)
	}
}

func TestForgettingAPhotoTakesItsMarkAndFile(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	f.runAll(t)
	f.in(t, func(tx pgx.Tx) error { return faces.Forget(t.Context(), tx, []string{photo.AssetID}) })
	if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid`, mark.Face.ID); got != 0 {
		t.Errorf("the mark survived the purge")
	}
	key, _ := storage.FaceObjectKey(mark.Face.ID)
	if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(key))); err != nil {
		t.Errorf("the file was not listed for deletion yet: %v", err)
	}
	f.passTime(t, "7 days")
	f.maintain(t)
	if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(key))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is still there after %v", err)
	}
}

func TestAMarkOnAPhotoNobodySearchedYetSurvivesTheSearch(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.AddPhoto(t, f.originalOf(t, 600, 400))
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	f.runAll(t)
	if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid AND by_hand AND landmarks IS NOT NULL AND store_id IS NOT NULL`, mark.Face.ID); got != 1 {
		t.Fatalf("the mark on an unsearched photo was not made: %d", got)
	}
	f.maintain(t)
	f.runAll(t)
	if got := f.number(t, `SELECT count(*) FROM carlina.face_searches WHERE asset_id = $1::uuid`, photo.AssetID); got != 1 {
		t.Errorf("%d searches", got)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE face_id = $1::uuid AND by_hand AND landmarks IS NOT NULL`, mark.Face.ID); got != 1 {
		t.Errorf("the search lost the mark: %d", got)
	}
}

// The cut-out of a mark is made again when its file is lost. If the worker stops after
// it has written the file, that is deleted a day later, and until then the mark can be
// taken away like any other.
func TestAMarkWhoseCutOutIsMadeAgainOnlyByHalf(t *testing.T) {
	for name, then := range map[string]func(*testing.T, *faceFixture, string){
		"it is taken away": func(t *testing.T, f *faceFixture, faceID string) {
			if _, err := people.New(f.pool).DeleteMark(t.Context(), changelog.Actor{UserID: f.UserID, SessionID: testsupport.SignedIn(t, f.pool, f.UserID)}, faceID); err != nil {
				t.Fatal(err)
			}
			f.passTime(t, "1 day")
			f.maintain(t)
			if files := f.cutOuts(t); len(files) != 0 {
				t.Errorf("cut-outs = %q", files)
			}
		},
		"everything about faces is deleted": func(t *testing.T, f *faceFixture, _ string) {
			if err := f.faces.DeleteAll(t.Context(), f.admin); err != nil {
				t.Fatal(err)
			}
		},
		"a day passes": func(t *testing.T, f *faceFixture, faceID string) {
			f.passTime(t, "1 day")
			f.maintain(t)
			if files := f.cutOuts(t); len(files) != 0 {
				t.Errorf("cut-outs = %q", files)
			}
			if got := f.number(t, `SELECT count(*) FROM carlina.faces WHERE store_id IS NOT NULL`); got != 0 {
				t.Error("the mark has a cut-out without a file")
			}
			testsupport.Exec(t, f.pool, `UPDATE carlina.jobs SET available_at = now() WHERE state = 'queued'`)
			f.runAll(t)
			checkMarkFile(t, f, faceID)
			if got := f.number(t, `SELECT count(*) FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); got != 1 {
				t.Errorf("%d vectors", got)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFaceFixture(t)
			f.switchOn(t, true)
			mark, _ := f.mark(t, f.searchEmptyPhoto(t), "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
			f.runAll(t)
			if err := f.faces.Lost(t.Context(), mark.Face.ID); err != nil {
				t.Fatal(err)
			}
			job, found, err := f.queue.ClaimKind(t.Context(), "media", media.FaceMarkJobKind, "test")
			if err != nil || !found {
				t.Fatalf("claim = %t, %v", found, err)
			}
			work, err := f.faces.LoadMark(t.Context(), job)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.faces.PrepareMarkCutout(t.Context(), job.CurrentLease(), work.Work, work.FaceID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.worker.endPreviewJob(t.Context(), job, work.Work, previewOutage(codeWorkerStopped, "the worker stops")); err != nil {
				t.Fatal(err)
			}
			then(t, f, mark.Face.ID)
		})
	}
}

// Another search moves the mark to a new version of the photo while the worker still has
// the one before.
func TestAMarkThatMovesWhileItIsMadeIsMadeForTheNewVersion(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	mark, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	job, found, err := f.queue.ClaimKind(t.Context(), "media", media.FaceMarkJobKind, "test")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	work, err := f.faces.LoadMark(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	replaced := f.ReplaceOriginal(t, photo.AssetID, f.originalOf(t, 600, 400))
	seen := f.sees
	f.sees = nil
	f.maintain(t)
	f.runAll(t)
	f.sees = seen
	late := f.faces.PrepareMarkCutout(t.Context(), job.CurrentLease(), work.Work, work.FaceID)
	if !errors.Is(late, previews.ErrGone) {
		t.Fatalf("the old version = %v, want ErrGone", late)
	}
	if ended, err := f.worker.endPreviewJob(t.Context(), job, work.Work, late); err != nil || ended.State != jobs.StateQueued {
		t.Fatalf("the job ends as %q, %v", ended.State, err)
	}
	f.runAll(t)
	checkMarkFile(t, f, mark.Face.ID)
	if got := f.number(t, `
		SELECT count(*) FROM carlina.faces AS face JOIN carlina.face_vectors USING (face_id)
		WHERE face_id = $1::uuid AND revision_id = $2::uuid AND store_id IS NOT NULL`, mark.Face.ID, replaced.RevisionID); got != 1 {
		t.Error("the mark was not made for the new version")
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.jobs WHERE finished_at IS NULL`); got != 0 {
		t.Errorf("%d jobs are left", got)
	}
}

func TestAMarkThatFailsIsCountedAndGetsAnotherChance(t *testing.T) {
	f := newFaceFixture(t)
	f.switchOn(t, true)
	photo := f.searchEmptyPhoto(t)
	f.markBroken = &media.RenderError{Code: "media.faces_failed", Message: "the program for faces failed"}
	first, _ := f.mark(t, photo, "Anna", photolist.Area{X: 0.7, Y: 0.7, Width: 0.1, Height: 0.1})
	second, _ := f.mark(t, photo, "Ben", photolist.Area{X: 0.1, Y: 0.1, Width: 0.1, Height: 0.1})
	if summary := f.runAll(t); summary.Dead != 2 {
		t.Fatalf("worker = %+v", summary)
	}
	f.expect(t, faces.Status{Enabled: true, Searched: 1, Failed: 1, ByHand: 2})
	f.markBroken = nil
	if err := f.faces.RetryFailed(t.Context(), f.admin); err != nil {
		t.Fatal(err)
	}
	if got := f.number(t, `SELECT count(*) FROM carlina.jobs WHERE state = 'queued' AND priority = $1`, media.FaceMarkJobPriority); got != 2 {
		t.Errorf("%d marks wait in their old place, want 2", got)
	}
	f.runAll(t)
	f.expect(t, faces.Status{Enabled: true, Searched: 1, ByHand: 2})
	checkMarkFile(t, f, first.Face.ID)
	checkMarkFile(t, f, second.Face.ID)
}
