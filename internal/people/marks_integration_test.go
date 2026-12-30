//go:build integration

package people

import (
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func (g *gallery) facesOn(t *testing.T, enabled bool) {
	t.Helper()
	testsupport.Exec(t, g.pool, `
		INSERT INTO carlina.settings (topic, value) VALUES ('faces', jsonb_build_object('enabled', $1::boolean))
		ON CONFLICT (topic) DO UPDATE SET value = excluded.value`, enabled)
}

func (g *gallery) emptyPhoto(t *testing.T) testsupport.Photo {
	t.Helper()
	return g.AddPhoto(t, testsupport.Original{Width: 3000, Height: 2000})
}

func box(x, y, width, height float32) photolist.Area {
	return photolist.Area{X: x, Y: y, Width: width, Height: height}
}

func nameOf(name string) *string { return &name }

func (g *gallery) markName(t *testing.T, user, photoID, name string, area photolist.Area) (photolist.PhotoFace, string, error) {
	t.Helper()
	return g.Mark(t.Context(), g.by(t, user), photoID, MarkInput{Area: area, Who: Who{Name: nameOf(name)}})
}

func undoStep(t *testing.T, g *gallery, undo string) {
	t.Helper()
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Fatal(err)
	}
}

// A find that is there already is taken, with its cut-out, points and vectors.
func TestMarkingAFaceThatIsAlreadyThere(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.photo(t, seen{name: "pad", score: 0.7}, seen{name: "u", score: 0.7})
	faceID := g.ids["u"]
	face, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if face.Face.ID != faceID || face.ByHand || face.Person.Name != "Anna" || face.Face.Picture == "" ||
		face.Area == nil || *face.Area != (photolist.Area{X: 0.1, Y: 0.25, Width: 0.1, Height: 0.1}) {
		t.Fatalf("marked face = %+v", face)
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE face_id = $1::uuid`, faceID); rows != "1" {
		t.Errorf("%s faces were added", rows)
	}
	if score := g.text(t, `SELECT score::text FROM carlina.faces WHERE face_id = $1::uuid`, faceID); score != "0.7" {
		t.Errorf("the score became %s", score)
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); rows != "1" {
		t.Errorf("the vectors are gone: %s", rows)
	}
	if jobs := g.text(t, `SELECT count(*)::text FROM carlina.jobs WHERE kind = 'media.face_mark'`); jobs != "0" {
		t.Errorf("%s mark jobs for a face that was there", jobs)
	}
	if confirmed := g.text(t, `SELECT confirmed::text FROM carlina.person_faces WHERE face_id = $1::uuid`, faceID); confirmed != "true" {
		t.Errorf("the face is confirmed = %s", confirmed)
	}
	undoStep(t, g, undo)
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE face_id = $1::uuid`, faceID); rows != "1" {
		t.Errorf("taking the mark back removed the find: %s", rows)
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE face_id = $1::uuid`, faceID); rows != "0" {
		t.Errorf("taking the mark back left a person: %s", rows)
	}
}

// A face of a group without a name gives it up; a face of somebody with a name
// stays there and is refused, even when the name is the same one.
func TestMarkingAFaceThatBelongsToSomebody(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.photo(t, seen{name: "pad", score: 0.7}, seen{name: "a1"})
	group := g.of(t, "a1")
	faceID := g.ids["a1"]
	face, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if face.Face.ID != faceID || face.ByHand || face.Person.Name != "Anna" {
		t.Errorf("face = %+v", face)
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.people WHERE person_id = $1::uuid`, group); rows != "0" {
		t.Errorf("the empty group is still there")
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces_taken_away WHERE face_id = $1::uuid AND person_id = $2::uuid`, faceID, group); rows != "0" {
		t.Errorf("the face was not taken from the group")
	}
	undoStep(t, g, undo)
	if got := g.of(t, "a1"); got != group {
		t.Errorf("the face belongs to %s after undo, want %s", got, group)
	}

	ben := g.name(t, "Ben", "a1")
	for _, name := range []string{"Ben", "Anna"} {
		if _, _, err := g.markName(t, g.UserID, photo.AssetID, name, box(0.05, 0.2, 0.2, 0.2)); !errors.Is(err, ErrSomebodyThere) {
			t.Errorf("marking a named face as %q: %v", name, err)
		}
	}
	if got := g.of(t, "a1"); got != ben {
		t.Errorf("the face belongs to %s, want %s", got, ben)
	}
	// Undo of a mark that takes a face from a group does the same when that face
	// came with the gallery before.
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE face_id = $1::uuid`, faceID); rows != "1" {
		t.Errorf("there are %s faces", rows)
	}
}

// A face that is not there is kept with its place, without what a detector
// gives, and counts at once.
func TestMarkingAFaceThatIsNotThere(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	face, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if !face.ByHand || face.Face.Picture != "" || face.Person.Name != "Anna" || face.Area == nil || *face.Area != box(0.05, 0.2, 0.2, 0.2) {
		t.Fatalf("face = %+v", face)
	}
	if got := g.text(t, `
		SELECT concat_ws(' ', face.score IS NULL, face.landmarks IS NULL, face.pixels IS NULL, face.store_id IS NULL,
			face.sha256 IS NULL, face.skip_points, member.confirmed, member.likeness, member.again, member.origin_id IS NOT NULL)
		FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id) WHERE face.face_id = $1::uuid`, face.Face.ID); got != "t t t t t f t 0 f t" {
		t.Errorf("the mark is %q", got)
	}
	if jobs := g.text(t, `SELECT count(*)::text FROM carlina.jobs WHERE kind = 'media.face_mark'`); jobs != "1" {
		t.Errorf("%s mark jobs", jobs)
	}
	if person, err := g.Person(t.Context(), g.UserID, face.Person.ID); err != nil || person.Photos != 1 || len(person.Sample) != 1 || person.Sample[0].Picture != "" {
		t.Errorf("person = %+v, %v", person, err)
	}

	// A second mark of the same person in the same photo does not count twice.
	second, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.55, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if second.Person.ID != face.Person.ID {
		t.Fatalf("the second mark went to %s, want %s", second.Person.ID, face.Person.ID)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid AND NOT again`, face.Person.ID); got != "1" {
		t.Errorf("%s faces count for the photo", got)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid AND again`, face.Person.ID); got != "1" {
		t.Errorf("%s extra faces in the photo", got)
	}

	undoStep(t, g, undo)
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE face_id = $1::uuid`, face.Face.ID); rows != "0" {
		t.Errorf("taking the mark back left %s faces", rows)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid`, face.Person.ID); got != "1" {
		t.Errorf("%s faces left with the person", got)
	}
}

// Marked faces can be taken away, with the same face ID when they come back.
func TestTakingAMarkAwayAndUndoingIt(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	face, createUndo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	// Let the mark have what the job makes, to see that undo makes it again.
	testsupport.Exec(t, g.pool, `
		UPDATE carlina.faces SET landmarks = array_fill(0.5::real, ARRAY[10]), pixels = 300, store_id = $2::uuid,
			cutout_x = 0, cutout_y = 0, cutout_width = 1, cutout_height = 1, byte_length = 4, sha256 = repeat('a', 64)
		WHERE face_id = $1::uuid`, face.Face.ID, g.StoreID)
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.face_vectors (face_id, model, embedding) VALUES ($1::uuid, 'sface-2021dec-1', array_fill(0.5::real, ARRAY[8])::halfvec)`, face.Face.ID)

	undoDelete, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), face.Face.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE face_id = $1::uuid`, face.Face.ID); rows != "0" {
		t.Errorf("the mark is still there")
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undoDelete); err != nil {
		t.Fatal(err)
	}
	if got := g.text(t, `
		SELECT concat_ws(' ', face.by_hand, face.score IS NULL, face.landmarks IS NULL, face.pixels IS NULL,
			face.store_id IS NULL, member.confirmed, person.name)
		FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
		JOIN carlina.people AS person USING (person_id) WHERE face.face_id = $1::uuid`, face.Face.ID); got != "t t t t t t Anna" {
		t.Errorf("the mark after undo is %q", got)
	}
	if jobs := g.text(t, `SELECT count(*)::text FROM carlina.jobs WHERE kind = 'media.face_mark' AND payload ->> 'face_id' = $1 AND state = 'queued' AND finished_at IS NULL`, face.Face.ID); jobs != "1" {
		t.Errorf("%s queued mark jobs after undo", jobs)
	}

	// A face the gallery found cannot be taken away as a mark.
	galleryPhoto := g.photo(t, seen{name: "g1"})
	if _, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), g.ids["g1"]); !errors.Is(err, ErrFoundByGallery) {
		t.Errorf("deleting a gallery find: %v", err)
	}
	// Undo of the new mark is refused after somebody has changed the person.
	if _, err := g.Change(t.Context(), g.by(t, g.UserID), face.Person.ID, Change{Name: nameOf("Annette")}); err != nil {
		t.Fatal(err)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), createUndo); !errors.Is(err, ErrChangedSince) {
		t.Errorf("taking back a mark after a later change: %v", err)
	}
	// A later change also refuses taking back the delete of a mark.
	other := g.emptyPhoto(t)
	second, _, err := g.markName(t, g.UserID, other.AssetID, "Annette", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	remove, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), second.Face.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the person alive with another face so that a later name change affects them.
	third, _, err := g.markName(t, g.UserID, galleryPhoto.AssetID, "Annette", box(0.7, 0.7, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	_ = third
	if _, err := g.Change(t.Context(), g.by(t, g.UserID), second.Person.ID, Change{Name: nameOf("Anna")}); err != nil {
		t.Fatal(err)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), remove); !errors.Is(err, ErrChangedSince) {
		t.Errorf("taking back a deleted mark after a later change: %v", err)
	}
}

// Saying that a marked face is not the person leaves it as a mark without a name.
func TestAMarkedFaceThatIsNotThePersonStays(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Check(t.Context(), g.by(t, g.UserID), face.Person.ID, Faces{AreNot: []string{face.Face.ID}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := g.text(t, `
		SELECT concat_ws(' ', face.by_hand, member.confirmed, person.name = '')
		FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
		JOIN carlina.people AS person USING (person_id) WHERE face.face_id = $1::uuid`, face.Face.ID); got != "t f t" {
		t.Errorf("the mark after saying it is not Anna is %q", got)
	}
	if _, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), face.Face.ID); err != nil {
		t.Errorf("a mark without a name cannot be deleted: %v", err)
	}
}

// Two people who mark the same place at once: one marks it, the other is told
// that somebody with that name is there.
func TestTwoPeopleMarkTheSamePlace(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	second := g.AddMember(t, "second", "contributor")
	users := []string{g.UserID, second}
	results := make([]error, len(users))
	start := make(chan struct{})
	var group sync.WaitGroup
	for index, user := range users {
		group.Go(func() {
			<-start
			_, _, results[index] = g.markName(t, user, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
		})
	}
	close(start)
	group.Wait()
	failed := 0
	for _, err := range results {
		switch {
		case err == nil:
		case errors.Is(err, ErrSomebodyThere):
			failed++
		default:
			t.Errorf("marking at the same time: %v", err)
		}
	}
	if failed != 1 {
		t.Errorf("results = %v, want one SomebodyThere", results)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.faces WHERE by_hand`); got != "1" {
		t.Errorf("%s marks", got)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.people`); got != "1" {
		t.Errorf("%s people", got)
	}
}

// Who may mark, and where.
func TestWhoMayMarkAFace(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, false)
	photo := g.emptyPhoto(t)
	if _, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2)); !errors.Is(err, ErrFacesOff) {
		t.Errorf("marking with the search off: %v", err)
	}
	g.facesOn(t, true)
	mark, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	g.facesOn(t, false)
	if _, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), mark.Face.ID); !errors.Is(err, ErrFacesOff) {
		t.Errorf("deleting a mark with the search off: %v", err)
	}
	g.facesOn(t, true)
	viewer := g.AddMember(t, "viewer", "viewer")
	if _, _, err := g.markName(t, viewer, photo.AssetID, "Ben", box(0.55, 0.2, 0.2, 0.2)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer marking: %v", err)
	}
	if _, err := g.DeleteMark(t.Context(), g.by(t, viewer), mark.Face.ID); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer deleting a mark: %v", err)
	}

	other := testsupport.NewGallery(t, g.pool, "other")
	otherPhoto := other.AddPhoto(t, testsupport.Original{Width: 3000, Height: 2000})
	if _, _, err := g.markName(t, g.UserID, otherPhoto.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2)); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("marking in somebody else's library: %v", err)
	}
	otherPerson := other.AddPerson(t, "Elsewhere")
	otherFace := other.AddFace(t, otherPhoto, otherPerson, 0.25)
	if _, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), otherFace); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("deleting a mark in somebody else's library: %v", err)
	}
	// A photo of another library is invisible even when its owner asks through
	// this library's people.
	if _, _, err := g.markName(t, other.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2)); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("marking another library's photo: %v", err)
	}
}

// A name means the person who has it already, in either case, and a hidden
// person stays hidden.
func TestMarkingByNameFindsThePersonAndKeepsHidden(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	somewhere := g.photo(t, seen{name: "existing"})
	anna := g.name(t, "Anna", "existing")
	testsupport.Exec(t, g.pool, `UPDATE carlina.people SET hidden = TRUE WHERE person_id = $1::uuid`, anna)
	photo := g.emptyPhoto(t)
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "  anna ", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if face.Person.ID != anna || !face.Person.Hidden {
		t.Errorf("the mark went to %+v, want hidden %s", face.Person, anna)
	}
	if got := g.text(t, `SELECT hidden::text FROM carlina.people WHERE person_id = $1::uuid`, anna); got != "true" {
		t.Errorf("the person is hidden = %s", got)
	}
	if got := g.text(t, `SELECT name FROM carlina.people WHERE person_id = $1::uuid`, anna); got != "Anna" {
		t.Errorf("the name changed to %q", got)
	}
	byID, _, err := g.Mark(t.Context(), g.by(t, g.UserID), photo.AssetID, MarkInput{
		Area: box(0.6, 0.2, 0.2, 0.2), Who: Who{Person: &anna},
	})
	if err != nil || byID.Person.ID != anna || !byID.ByHand {
		t.Errorf("marking by person = %+v, %v", byID, err)
	}
	_ = somewhere
}

// The frame: sizes, edges and numbers that are refused.
func TestTheFrameOfAMark(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	valid := []struct {
		area photolist.Area
		want photolist.Area
	}{
		{box(0.1, 0.1, 0.01, 0.015), box(0.1, 0.1, 0.01, 0.015)}, // 30 by 30 pixels, the smallest of 2000.
		{box(0.95, 0.1, 0.0505, 0.1), box(0.95, 0.1, 0.05, 0.1)},
		{box(-0.0005, 0.1, 0.1, 0.1), box(0, 0.1, 0.0995, 0.1)},
		{box(0.1, 0.1, 0.5, 0.8), box(0.1, 0.1, 0.5, 0.8)},
	}
	for index, test := range valid {
		face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", test.area)
		if err != nil {
			t.Errorf("%d: %v", index, err)
			continue
		}
		for field, pair := range map[string]struct{ got, want float32 }{
			"x": {face.Area.X, test.want.X}, "y": {face.Area.Y, test.want.Y},
			"width": {face.Area.Width, test.want.Width}, "height": {face.Area.Height, test.want.Height},
		} {
			if math.Abs(float64(pair.got-pair.want)) > 1e-5 {
				t.Errorf("%d: %s = %v, want %v", index, field, pair.got, pair.want)
			}
		}
	}
	refused := []photolist.Area{
		box(0.1, 0.1, 0.003, 0.01), // 9 pixels of the shorter side
		box(0.1, 0.1, 0.8, 0.1),    // 2400 pixels of 3000, wider than the shorter side
		box(-0.01, 0.1, 0.1, 0.1),  // outside
		box(0.95, 0.1, 0.1, 0.1),   // outside
		box(0.1, 0.1, 0, 0.1),      // zero
		box(0.1, 0.1, -0.1, 0.1),   // negative
		box(float32(math.NaN()), 0.1, 0.1, 0.1),
		box(0.1, float32(math.Inf(1)), 0.1, 0.1),
	}
	for _, area := range refused {
		var wrong photolist.InputError
		if _, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", area); !errors.As(err, &wrong) {
			t.Errorf("area %+v: %v, want InputError", area, err)
		}
	}
}

// The same place: a frame around the head, a face in its corner and a neighbour.
func TestTheSamePlaceOfAMark(t *testing.T) {
	if !media.MarkMatches(media.Box{X: 0.3, Y: 0.3, Width: 0.4, Height: 0.4}, media.Box{X: 0.4, Y: 0.4, Width: 0.2, Height: 0.2}) {
		t.Error("a frame twice as wide and high as the find around the same centre does not match")
	}
	if media.MarkMatches(media.Box{X: 0.2, Y: 0.2, Width: 0.6, Height: 0.6}, media.Box{X: 0.21, Y: 0.21, Width: 0.05, Height: 0.05}) {
		t.Error("a tiny face in the corner of a big frame matches")
	}
	if media.MarkMatches(media.Box{X: 0.3, Y: 0.3, Width: 0.2, Height: 0.2}, media.Box{X: 0.5, Y: 0.3, Width: 0.2, Height: 0.2}) {
		t.Error("the neighbour in a row of people matches")
	}

	g := newGallery(t)
	g.facesOn(t, true)
	// A row of two faces: a frame around the first does not take the neighbour.
	photo := g.AddPhoto(t, testsupport.Original{Width: 3000, Height: 2000})
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector) SELECT $1::uuid, asset_id, library_id, 'test' FROM carlina.assets WHERE asset_id = $2::uuid`, photo.RevisionID, photo.AssetID)
	testsupport.Exec(t, g.pool, `
		INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
			cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
		SELECT gen_random_uuid(), $1::uuid, x, 0.25, 0.1, 0.1, array_fill(0.5::real, ARRAY[10]), 0.7, 300, $2::uuid, 0, 0, 1, 1, 1, repeat('a', 64)
		FROM (VALUES (0.1), (0.3)) AS given (x)`, photo.RevisionID, g.StoreID)
	// A frame twice as wide and high around the first face takes it.
	taken, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if taken.ByHand || math.Abs(float64(taken.Area.X-0.1)) > 1e-6 {
		t.Errorf("the first face was not taken: %+v", taken)
	}
	// Another frame around the second takes the neighbour, not the first, and a
	// frame around the third place makes a new mark.
	second, _, err := g.markName(t, g.UserID, photo.AssetID, "Ben", box(0.25, 0.2, 0.2, 0.2))
	if err != nil || second.ByHand || math.Abs(float64(second.Area.X-0.25)) > 1e-6 && math.Abs(float64(second.Area.X-0.3)) > 1e-6 {
		t.Errorf("second = %+v, %v", second, err)
	}
	third, _, err := g.markName(t, g.UserID, photo.AssetID, "Cy", box(0.6, 0.2, 0.2, 0.2))
	if err != nil || !third.ByHand {
		t.Errorf("third = %+v, %v", third, err)
	}
}

// On a tie the certain face is taken, not the uncertain one under it.
func TestAMarkTakesTheCertainFaceOnATie(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector) SELECT $1::uuid, asset_id, library_id, 'test' FROM carlina.assets WHERE asset_id = $2::uuid`, photo.RevisionID, photo.AssetID)
	for _, score := range []float64{0.7, 0.9} {
		testsupport.Exec(t, g.pool, `
			INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
				cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
			VALUES (gen_random_uuid(), $1::uuid, 0.1, 0.25, 0.1, 0.1, array_fill(0.5::real, ARRAY[10]), $2, 300, $3::uuid, 0, 0, 1, 1, 1, repeat('a', 64))`,
			photo.RevisionID, score, g.StoreID)
	}
	// The certain face belongs to somebody with a name.
	var certain string
	if err := g.pool.QueryRow(t.Context(), `SELECT face_id::text FROM carlina.faces WHERE revision_id = $1::uuid ORDER BY score DESC LIMIT 1`, photo.RevisionID).Scan(&certain); err != nil {
		t.Fatal(err)
	}
	person := g.AddPerson(t, "Anna")
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id) SELECT $1::uuid, $2::uuid, asset_id, origin_id FROM carlina.listed_photos WHERE asset_id = $3::uuid`, certain, person, photo.AssetID)
	if _, _, err := g.markName(t, g.UserID, photo.AssetID, "Ben", box(0.05, 0.2, 0.2, 0.2)); !errors.Is(err, ErrSomebodyThere) {
		t.Errorf("a tie with a certain named face: %v", err)
	}
}

// A mark belongs to the photo in the list, like every other face.
func TestAMarkFollowsTheTrashAndTheReturn(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if got := g.text(t, `SELECT origin_id IS NOT NULL::text FROM carlina.person_faces WHERE face_id = $1::uuid`, face.Face.ID); got != "true" {
		t.Errorf("the mark has no origin before the trash")
	}
	g.SetTrashed(t, photo.AssetID, true)
	if got := g.text(t, `SELECT origin_id IS NULL::text FROM carlina.person_faces WHERE face_id = $1::uuid`, face.Face.ID); got != "true" {
		t.Errorf("the mark kept an origin in the trash")
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE face_id = $1::uuid`, face.Face.ID); got != "1" {
		t.Errorf("the mark was removed with the photo")
	}
	g.SetTrashed(t, photo.AssetID, false)
	if got := g.text(t, `SELECT origin_id IS NOT NULL::text FROM carlina.person_faces WHERE face_id = $1::uuid`, face.Face.ID); got != "true" {
		t.Errorf("the mark did not get its origin back")
	}
	if person, err := g.Person(t.Context(), g.UserID, face.Person.ID); err != nil || person.Photos != 1 {
		t.Errorf("after the return person = %+v, %v", person, err)
	}
}

// A photo has at most a hundred marks, and exactly one of name and person is given.
func TestMarkingRefusesMoreThanHundredAndTwoPeople(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	person := g.AddPerson(t, "Anna")
	testsupport.Exec(t, g.pool, `
		WITH made AS (
			INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, by_hand, skip_points)
			SELECT gen_random_uuid(), $1::uuid, 0.01 + 0.09 * i, 0.01 + 0.09 * j, 0.02, 0.02, TRUE, FALSE
			FROM generate_series(0, 9) AS i, generate_series(0, 9) AS j
			RETURNING face_id
		)
		INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, likeness)
		SELECT made.face_id, $2::uuid, photo.asset_id, photo.origin_id, TRUE, 0
		FROM made, carlina.listed_photos AS photo WHERE photo.asset_id = $3::uuid AND photo.trashed_at IS NULL`,
		photo.RevisionID, person, photo.AssetID)
	var wrong photolist.InputError
	if _, _, err := g.markName(t, g.UserID, photo.AssetID, "Ben", box(0.95, 0.95, 0.02, 0.02)); !errors.As(err, &wrong) {
		t.Errorf("the hundred and first mark: %v", err)
	}
	empty := ""
	if _, _, err := g.Mark(t.Context(), g.by(t, g.UserID), photo.AssetID, MarkInput{Area: box(0.95, 0.95, 0.02, 0.02), Who: Who{Name: &empty}}); !errors.As(err, &wrong) {
		t.Errorf("an empty name: %v", err)
	}
	second := g.emptyPhoto(t)
	if _, _, err := g.Mark(t.Context(), g.by(t, g.UserID), second.AssetID, MarkInput{Area: box(0.05, 0.2, 0.2, 0.2)}); !errors.As(err, &wrong) {
		t.Errorf("neither name nor person: %v", err)
	}
	other := g.AddPerson(t, "Ben")
	if _, _, err := g.Mark(t.Context(), g.by(t, g.UserID), second.AssetID, MarkInput{Area: box(0.05, 0.2, 0.2, 0.2), Who: Who{Name: nameOf("Cy"), Person: &other}}); !errors.As(err, &wrong) {
		t.Errorf("both name and person: %v", err)
	}
}

// A marked face and a find of the same person in one photo count once.
func TestAMarkAndAFindOfTheSamePersonInOnePhoto(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.photo(t, seen{name: "a1"})
	anna := g.name(t, "Anna", "a1")
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.5, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	if face.Person.ID != anna {
		t.Fatalf("the mark belongs to %s, want %s", face.Person.ID, anna)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid`, anna); got != "2" {
		t.Errorf("%s faces of the person", got)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid AND NOT again`, anna); got != "1" {
		t.Errorf("%s counted photos", got)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid AND again`, anna); got != "1" {
		t.Errorf("%s extra faces", got)
	}
	if person, err := g.Person(t.Context(), g.UserID, anna); err != nil || person.Photos != 1 {
		t.Errorf("person = %+v, %v", person, err)
	}
}

// The gallery has found the face by itself since, so it does not go with the mark.
func TestAMarkIsNotTakenBackOnceTheFaceIsFound(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	_, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0, 0.25, 0.1, 0.1))
	if err != nil {
		t.Fatal(err)
	}
	g.searchAgain(t, photo, seen{name: "a1"})
	g.expect(t, "Anna: a1*")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); !errors.Is(err, ErrChangedSince) {
		t.Errorf("take back the mark: %v", err)
	}
	g.expect(t, "Anna: a1*")
}

// In the new version, somebody else may be where the mark was.
func TestADeletedMarkDoesNotComeBackInAnotherVersion(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	photo := g.emptyPhoto(t)
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	undo, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), face.Face.ID)
	if err != nil {
		t.Fatal(err)
	}
	g.ReplaceOriginal(t, photo.AssetID, testsupport.Original{Width: 2000, Height: 3000})
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); !errors.Is(err, ErrChangedSince) {
		t.Errorf("bring the mark back: %v", err)
	}
	g.expect(t, "")
}

// Whichever of two faces of a person counts for the photo, it does so again when the
// other one is taken back.
func TestTakingBackASecondFaceOfAPersonInAPhoto(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	var photo testsupport.Photo
	for tries := 0; g.ids["u"] >= g.ids["a"]; tries++ {
		if tries == 50 {
			t.Fatal("the second face never comes first")
		}
		photo = g.photo(t, seen{name: "a"}, seen{name: "u", score: 0.7})
	}
	anna := g.name(t, "Anna", "a")
	face, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil || face.Face.ID != g.ids["u"] {
		t.Fatalf("marked %+v, %v", face, err)
	}
	g.check(t)
	undoStep(t, g, undo)
	g.check(t)
	if person, err := g.Person(t.Context(), g.UserID, anna); err != nil || person.Photos != 1 {
		t.Errorf("Anna = %+v, %v", person, err)
	}
}

// Anna is in another photo too, so she stays visible.
// A mark that comes back shows the person again, also if nothing else does any more.
func TestAMarkComesBackWhenItsPhotoIsInSight(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	g.photo(t, seen{name: "a"})
	g.name(t, "Anna", "a")
	photo := g.emptyPhoto(t)
	remove := func(faceID string) string {
		t.Helper()
		undo, err := g.DeleteMark(t.Context(), g.by(t, g.UserID), faceID)
		if err != nil {
			t.Fatal(err)
		}
		return undo
	}
	hide := func(which string) {
		t.Helper()
		if _, err := g.pool.Exec(t.Context(), `UPDATE carlina.listed_photos SET origin_id = gen_random_uuid() WHERE `+which, photo.AssetID); err != nil {
			t.Fatal(err)
		}
	}
	face, _, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0.05, 0.2, 0.2, 0.2))
	if err != nil {
		t.Fatal(err)
	}
	undo := remove(face.Face.ID)
	hide(`asset_id <> $1::uuid`)
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Errorf("with the photo in sight: %v", err)
	}
	if _, err := photos.Repair(t.Context(), g.pool); err != nil {
		t.Fatal(err)
	}
	undo = remove(face.Face.ID)
	hide(`asset_id = $1::uuid`)
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("with the photo out of sight: %v", err)
	}
	if _, err := photos.Repair(t.Context(), g.pool); err != nil { // Every test has to leave the list right.
		t.Fatal(err)
	}
}

func TestAFaceInAPhotoThatIsOutOfSightIsNotTakenBack(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	g.photo(t, seen{name: "a"})
	g.name(t, "Anna", "a")
	photo := g.AddFolderPhoto(t, testsupport.Original{Width: 3000, Height: 2000})
	g.find(t, photo, seen{name: "u", score: 0.7})
	_, undo, err := g.markName(t, g.UserID, photo.AssetID, "Anna", box(0, 0.25, 0.1, 0.1))
	if err != nil {
		t.Fatal(err)
	}
	g.WithdrawFolder(t)
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); !errors.Is(err, ErrChangedSince) {
		t.Errorf("take it back without seeing the photo: %v", err)
	}
	g.expect(t, "Anna: a* u*")
}
