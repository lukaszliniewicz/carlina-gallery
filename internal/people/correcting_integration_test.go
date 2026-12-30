//go:build integration

package people

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A face with the wrong name goes to the right person in one step, and does not come back.
func TestGivingAFaceToSomebodyElse(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	g.name(t, "Anna", "a1", "a2", "a3", "a4")
	g.name(t, "Ola", "b1", "b2", "b3")
	before := g.groups(t)
	person := g.by(t, g.UserID)

	undo, err := g.Give(t.Context(), person, g.faces("a3", "a4"), Who{Person: &other})
	if err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "Anna: a1* a2* | Ola: a3* a4* b1* b2* b3*")
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	g.expect(t, before)

	// A name that somebody has means that person, and another one somebody new.
	if _, err := g.Give(t.Context(), person, g.faces("a4"), Who{Name: nameOf("ola")}); err != nil {
		t.Fatal(err)
	}
	if undo, err = g.Give(t.Context(), person, g.faces("a3", "b3"), Who{Name: nameOf("Ewa")}); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2* | Ewa: a3* b3* | Ola: a4* b1* b2*")
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2* a3* | Ola: a4* b1* b2* b3*")

	// Somebody without a face any more is gone, and comes back.
	if undo, err = g.Give(t.Context(), person, g.faces("a1", "a2", "a3"), Who{Person: &other}); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Ola: a1* a2* a3* a4* b1* b2* b3*")
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2* a3* | Ola: a4* b1* b2* b3*")

	viewer := g.AddMember(t, "viewer", "viewer")
	if _, err := g.Give(t.Context(), g.by(t, viewer), g.faces("a1"), Who{Person: &other}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer: %v", err)
	}
	stranger := testsupport.NewGallery(t, g.pool, "other").UserID
	if _, err := g.Give(t.Context(), g.by(t, stranger), g.faces("a1"), Who{Name: nameOf("Mine")}); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("somebody from another library: %v", err)
	}
	var wrong photolist.InputError
	for what, who := range map[string]Who{"nobody": {}, "two": {Name: nameOf("Ewa"), Person: &one}, "an empty name": {Name: nameOf(" ")}} {
		if _, err := g.Give(t.Context(), person, g.faces("a1"), who); !errors.As(err, &wrong) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := g.Give(t.Context(), person, nil, Who{Person: &one}); !errors.As(err, &wrong) {
		t.Errorf("no faces: %v", err)
	}
}

// Somebody can be in a photo without a face: it counts for the person, and never says how
// they look.
func TestAddingSomebodyToPhotos(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 5}, seen{name: "a3", degrees: 10})
	g.name(t, "Anna", "a1", "a2", "a3")
	anna := g.of(t, "a1")
	person := g.by(t, g.UserID)
	back, far, hers := g.emptyPhoto(t), g.emptyPhoto(t), g.photoOf(t, "a1")
	counts := func(id string, photos int, faces string) {
		t.Helper()
		if found, err := g.Person(t.Context(), g.UserID, id); err != nil || found.Photos != photos || found.Unsure != 0 {
			t.Errorf("the person has %+v, %v, want %d photos", found, err, photos)
		}
		if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE person_id = $1::uuid`, id); got != faces {
			t.Errorf("%s faces and marks, want %s", got, faces)
		}
		g.check(t)
	}

	// She is in one of the photos already.
	undo, err := g.AddTo(t.Context(), person, []string{back.AssetID, far.AssetID, hers.AssetID, back.AssetID}, Who{Person: &anna})
	if err != nil {
		t.Fatal(err)
	}
	counts(anna, 5, "5")
	if got := g.text(t, `SELECT count(*)::text FROM carlina.jobs WHERE kind = 'media.face_mark'`); got != "0" {
		t.Errorf("%s cut-outs were asked for", got)
	}
	found, err := g.Person(t.Context(), g.UserID, anna)
	if err != nil {
		t.Fatal(err)
	}
	for _, face := range found.Sample {
		if face.Photo == back.AssetID || face.Photo == far.AssetID {
			t.Error("somebody without a face stands for the person")
		}
	}
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	counts(anna, 3, "3")

	// Somebody new, who is only seen from behind.
	if _, err = g.AddTo(t.Context(), person, []string{back.AssetID}, Who{Name: nameOf("Ewa")}); err != nil {
		t.Fatal(err)
	}
	ewa := g.text(t, `SELECT person_id::text FROM carlina.people WHERE name = 'Ewa'`)
	counts(ewa, 1, "1")
	mark := g.text(t, `SELECT face_id::text FROM carlina.person_faces WHERE person_id = $1::uuid`, ewa)
	removed, err := g.DeleteMark(t.Context(), person, mark)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.people WHERE name = 'Ewa'`); got != "0" {
		t.Error("somebody without a photo is still there")
	}
	if err := g.Undo(t.Context(), person, removed); err != nil {
		t.Fatal(err)
	}
	counts(ewa, 1, "1")
	if got := g.text(t, `SELECT (x IS NULL AND by_hand)::text FROM carlina.faces WHERE face_id = $1::uuid`, mark); got != "true" {
		t.Error("the mark came back with a place")
	}

	// "This is not Ewa" leaves no stranger whom nobody has seen.
	if undo, err = g.Check(t.Context(), person, ewa, Faces{}, []string{back.AssetID}); err != nil {
		t.Fatal(err)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.people`); got != "1" {
		t.Errorf("there are %s people, want only the first one", got)
	}
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	counts(ewa, 1, "1")

	// A frame in the same photo is a mark of its own, and another search leaves both alone.
	if _, _, err := g.markName(t, g.UserID, back.AssetID, "Ola", box(0.05, 0.2, 0.2, 0.2)); err != nil {
		t.Fatal(err)
	}
	counts(ewa, 1, "1")
	g.searchAgain(t, back)
	counts(ewa, 1, "1")
}

// A photo lists each person once, also when a name was wrong or two people were one.
func TestSomebodyWithoutAFaceGetsAnotherName(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	one, other := g.two(t)
	g.name(t, "Anna", "a1", "a2", "a3", "a4")
	g.name(t, "Ola", "b1", "b2", "b3")
	person, photo := g.by(t, g.UserID), g.emptyPhoto(t)
	do := func(undo string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		g.sort(t)
		g.check(t)
		return undo
	}
	lists := func(want string) {
		t.Helper()
		details, err := photolist.New(g.pool).Details(t.Context(), g.UserID, photo.AssetID)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, face := range details.Faces {
			names = append(names, face.Person.Name)
		}
		slices.Sort(names)
		if got := strings.Join(names, " "); got != want {
			t.Errorf("the photo lists %q, want %q", got, want)
		}
	}
	markOf := func(id string) []string {
		t.Helper()
		return []string{g.text(t, `SELECT face_id::text FROM carlina.person_faces WHERE asset_id = $1::uuid AND person_id = $2::uuid`, photo.AssetID, id)}
	}
	add := func(id string) string {
		t.Helper()
		return do(g.AddTo(t.Context(), person, []string{photo.AssetID}, Who{Person: &id}))
	}

	// It was Ola, and then the two turn out to be one.
	add(one)
	given := do(g.Give(t.Context(), person, markOf(one), Who{Person: &other}))
	lists("Ola")
	joined := do(g.Unite(t.Context(), person, Union{People: []string{other}, Stays: one}))
	lists("Anna")
	do("", g.Undo(t.Context(), person, joined))
	lists("Ola")
	do("", g.Undo(t.Context(), person, given))
	lists("Anna")

	// Ola is in the photo already.
	add(other)
	lists("Anna Ola")
	given = do(g.Give(t.Context(), person, markOf(one), Who{Person: &other}))
	lists("Ola")
	markOf(other) // There is one, and only one.
	do("", g.Undo(t.Context(), person, given))
	lists("Anna Ola")
	joined = do(g.Unite(t.Context(), person, Union{People: []string{other}, Stays: one}))
	lists("Anna")
	do("", g.Undo(t.Context(), person, joined))
	lists("Anna Ola")

	// A mark does not come back to somebody who has become part of another person.
	given = do(g.Give(t.Context(), person, markOf(one), Who{Person: &other}))
	do(g.Unite(t.Context(), person, Union{People: []string{one}, Stays: other}))
	if err := g.Undo(t.Context(), person, given); !errors.Is(err, ErrChangedSince) {
		t.Errorf("a mark comes back to nobody: %v", err)
	}
	lists("Ola")
}

// The gallery finds a face later in a photo to which somebody has added the person.
func TestAFaceOfSomebodyWhoWasAddedBefore(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 2}, seen{name: "a3", degrees: 4}, seen{name: "a4", degrees: 6}, seen{name: "a5", degrees: 8})
	g.name(t, "Anna", "a1", "a2", "a3", "a4", "a5")
	anna := g.of(t, "a1")
	photo := g.emptyPhoto(t)
	if _, err := g.AddTo(t.Context(), g.by(t, g.UserID), []string{photo.AssetID}, Who{Person: &anna}); err != nil {
		t.Fatal(err)
	}
	g.find(t, photo, seen{name: "a6", degrees: 5})
	g.sort(t)
	if got := g.of(t, "a6"); got != anna {
		t.Error("the face went to somebody else, because the person was there already")
	}
	if found, err := g.Person(t.Context(), g.UserID, anna); err != nil || found.Photos != 6 {
		t.Errorf("the photo counts twice, or not at all: %+v, %v", found, err)
	}
	details, err := photolist.New(g.pool).Details(t.Context(), g.UserID, photo.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if len(details.Faces) != 1 || details.Faces[0].Area == nil {
		t.Errorf("the photo shows %+v", details.Faces)
	}
}

// A group in photos to which somebody has added the person can still be that person.
func TestAGroupInPhotosWithSomebodyAddedCanBeTheSame(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, true)
	one, other := g.two(t)
	g.name(t, "Anna", "a1", "a2", "a3", "a4")
	photos := []string{g.photoOf(t, "b1").AssetID, g.photoOf(t, "b2").AssetID}
	undo, err := g.AddTo(t.Context(), g.by(t, g.UserID), photos, Who{Person: &one})
	if err != nil {
		t.Fatal(err)
	}
	like := func() int {
		t.Helper()
		found, err := g.Alike(t.Context(), g.UserID, one)
		if err != nil {
			t.Fatal(err)
		}
		return len(found.People)
	}
	if like() != 1 {
		t.Error("the group is left out, because the person is in its photos")
	}
	joined, err := g.Unite(t.Context(), g.by(t, g.UserID), Union{People: []string{one, other}})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := g.Person(t.Context(), g.UserID, one); err != nil || found.Photos != 7 {
		t.Errorf("together they are in %d photos, %v", found.Photos, err)
	}
	for _, step := range []string{joined, undo} {
		if err := g.Undo(t.Context(), g.by(t, g.UserID), step); err != nil {
			t.Fatal(err)
		}
	}
	g.sort(t)
	if found, err := g.Person(t.Context(), g.UserID, one); err != nil || found.Photos != 4 || like() != 1 {
		t.Errorf("after taking it back, the person is in %d photos, %v", found.Photos, err)
	}
}

func TestWhoMayAddSomebodyToPhotos(t *testing.T) {
	g := newGallery(t)
	g.facesOn(t, false)
	photo := g.emptyPhoto(t)
	ewa := Who{Name: nameOf("Ewa")}
	add := func(userID string, who Who, photos ...string) error {
		t.Helper()
		_, err := g.AddTo(t.Context(), g.by(t, userID), photos, who)
		return err
	}
	if err := add(g.UserID, ewa, photo.AssetID); !errors.Is(err, ErrFacesOff) {
		t.Errorf("with the search off: %v", err)
	}
	g.facesOn(t, true)
	if err := add(g.AddMember(t, "viewer", "viewer"), ewa, photo.AssetID); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer: %v", err)
	}
	other := testsupport.NewGallery(t, g.pool, "other")
	theirs := other.AddPhoto(t, testsupport.Original{})
	if err := add(g.UserID, ewa, theirs.AssetID); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("a photo of somebody else: %v", err)
	}
	var wrong photolist.InputError
	if err := add(g.UserID, ewa); !errors.As(err, &wrong) {
		t.Errorf("no photos: %v", err)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.people`); got != "0" {
		t.Errorf("%s people were added", got)
	}
	// Nobody learns from the answer that there is a photo which they do not see.
	if err := add(g.UserID, ewa, photo.AssetID, theirs.AssetID); err != nil {
		t.Errorf("a photo of somebody else beside an own one: %v", err)
	}
	if got := g.text(t, `SELECT count(*)::text FROM carlina.person_faces WHERE asset_id = $1::uuid`, theirs.AssetID); got != "0" {
		t.Error("somebody was added to a photo of somebody else")
	}
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.library_memberships (library_id, user_id, role) VALUES ($1::uuid, $2::uuid, 'manager')`, other.LibraryID, g.UserID)
	if err := add(g.UserID, ewa, photo.AssetID, theirs.AssetID); !errors.As(err, &wrong) {
		t.Errorf("photos of two libraries: %v", err)
	}
}
