//go:build integration

package people

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// gallery is a library in which the tests say what each face looks like.
type gallery struct {
	*testsupport.Gallery
	*Repository
	names map[string]string // of the faces, by their IDs
	ids   map[string]string
}

// seen is a face in a photo. Two faces with the same looks are as alike as the cosine
// of the angle between them, and with different looks not at all.
type seen struct {
	name    string
	looks   int
	degrees float64
	// score and pixels are those of a clear face if they are missing.
	score  float64
	pixels int
}

func newGallery(t *testing.T) *gallery {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &gallery{Gallery: testsupport.NewGallery(t, pool, "people"), Repository: New(pool), names: map[string]string{}, ids: map[string]string{}}
}

func (g *gallery) in(t *testing.T, change func(pgx.Tx) error) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), g.pool, change); err != nil {
		t.Fatal(err)
	}
}

// by is somebody in a browser.
func (g *gallery) by(t *testing.T, userID string) changelog.Actor {
	t.Helper()
	return changelog.Actor{UserID: userID, SessionID: testsupport.SignedIn(t, g.pool, userID)}
}

// photo adds a photo with faces, which nobody has sorted yet.
func (g *gallery) photo(t *testing.T, faces ...seen) testsupport.Photo {
	t.Helper()
	photo := g.AddPhoto(t, testsupport.Original{Width: 3000, Height: 2000})
	g.find(t, photo, faces...)
	return photo
}

func (g *gallery) find(t *testing.T, photo testsupport.Photo, faces ...seen) {
	t.Helper()
	g.in(t, func(tx pgx.Tx) error {
		if err := g.save(t, tx, photo, faces...); err != nil {
			return err
		}
		for _, face := range faces {
			if err := g.describe(t.Context(), tx, face); err != nil {
				return err
			}
		}
		return nil
	})
}

// save keeps faces that have no vectors yet.
func (g *gallery) save(t *testing.T, tx pgx.Tx, photo testsupport.Photo, faces ...seen) error {
	t.Helper()
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector)
		SELECT $1::uuid, asset_id, library_id, 'test' FROM carlina.assets WHERE asset_id = $2::uuid`, photo.RevisionID, photo.AssetID); err != nil {
		return err
	}
	for index, face := range faces {
		if face.score == 0 {
			face.score = 0.9
		}
		if face.pixels == 0 {
			face.pixels = 300
		}
		var id string
		if err := tx.QueryRow(t.Context(), `
			INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
				cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
			SELECT gen_random_uuid(), $1::uuid, $2::real, 0.25, 0.1, 0.1, array_fill(0.5::real, ARRAY[10]), $3, $4, $5::uuid, 0, 0, 1, 1, 1, repeat('a', 64)
			RETURNING face_id::text`, photo.RevisionID, 0.1*float64(index), face.score, face.pixels, g.StoreID).Scan(&id); err != nil {
			return err
		}
		g.names[id], g.ids[face.name] = face.name, id
	}
	return nil
}

// describe gives faces of one photo their vectors.
func (g *gallery) describe(ctx context.Context, tx pgx.Tx, faces ...seen) error {
	ids := make([]string, len(faces))
	for index, face := range faces {
		vector := make([]float32, 8)
		angle := face.degrees * math.Pi / 180
		vector[2*face.looks], vector[2*face.looks+1] = float32(math.Cos(angle)), float32(math.Sin(angle))
		ids[index] = g.ids[face.name]
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.face_vectors (face_id, model, embedding) VALUES ($1::uuid, $2, $3::real[]::halfvec)`, ids[index], media.SFace, vector); err != nil {
			return err
		}
	}
	return Arrived(ctx, tx, media.SFace, g.LibraryID, ids)
}

// searchAgain finds other faces in the places of those that a photo has, as a better
// detector does. They have no vectors yet.
func (g *gallery) searchAgain(t *testing.T, photo testsupport.Photo, faces ...seen) {
	t.Helper()
	g.in(t, func(tx pgx.Tx) error {
		memory, err := Remember(t.Context(), tx, []string{photo.AssetID})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `DELETE FROM carlina.faces WHERE revision_id = $1::uuid AND NOT by_hand`, photo.RevisionID); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `DELETE FROM carlina.face_searches WHERE asset_id = $1::uuid`, photo.AssetID); err != nil {
			return err
		}
		if err := g.save(t, tx, photo, faces...); err != nil {
			return err
		}
		return memory.GiveBack(t.Context(), tx, photo.RevisionID)
	})
}

// sort does what the job does.
func (g *gallery) sort(t *testing.T) {
	t.Helper()
	for done := false; !done; {
		g.in(t, func(tx pgx.Tx) (err error) {
			done, err = SortSome(t.Context(), tx, media.SFace, g.LibraryID)
			return err
		})
	}
}

// arrive adds one photo after the other, each with one face, and sorts it at once.
func (g *gallery) arrive(t *testing.T, faces ...seen) {
	t.Helper()
	for _, face := range faces {
		g.photo(t, face)
		g.sort(t)
	}
}

func (g *gallery) text(t *testing.T, query string, arguments ...any) (text string) {
	t.Helper()
	if err := g.pool.QueryRow(t.Context(), query, arguments...).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

// of returns the ID of the person to whom a face belongs.
func (g *gallery) of(t *testing.T, name string) string {
	t.Helper()
	return g.text(t, `SELECT person_id::text FROM carlina.person_faces WHERE face_id = $1::uuid`, g.ids[name])
}

func (g *gallery) faces(names ...string) []string {
	ids := make([]string, len(names))
	for index, name := range names {
		ids[index] = g.ids[name]
	}
	return ids
}

// groups lists who has which faces, such as "a b c | d", with the name of a person in
// front if there is one. Confirmed faces have a star.
func (g *gallery) groups(t *testing.T) string {
	t.Helper()
	rows, err := g.pool.Query(t.Context(), `
		SELECT person.name, array_agg(face.face_id::text), array_agg(face.confirmed)
		FROM carlina.people AS person JOIN carlina.person_faces AS face USING (person_id) GROUP BY person_id`)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	var ids []string
	var confirmed []bool
	groups := []string{}
	if _, err := pgx.ForEachRow(rows, []any{&name, &ids, &confirmed}, func() error {
		faces := make([]string, len(ids))
		for index, id := range ids {
			if faces[index] = g.names[id]; confirmed[index] {
				faces[index] += "*"
			}
		}
		slices.Sort(faces)
		group := strings.Join(faces, " ")
		if name != "" {
			group = name + ": " + group
		}
		groups = append(groups, group)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(groups)
	return strings.Join(groups, " | ")
}

func (g *gallery) expect(t *testing.T, want string) {
	t.Helper()
	if got := g.groups(t); got != want {
		t.Fatalf("groups are\n  %s, want\n  %s", got, want)
	}
	g.check(t)
}

// check finds what must never be, whatever has happened before.
func (g *gallery) check(t *testing.T) {
	t.Helper()
	for what, query := range map[string]string{
		"people without a face": `
			SELECT count(*) FROM carlina.people AS person WHERE NOT EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.person_id = person.person_id)`,
		"certain faces of nobody": `
			SELECT count(*) FROM carlina.faces AS face WHERE score >= 0.75 AND NOT EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.face_id = face.face_id)`,
		"exemplars of somebody else": `
			SELECT count(*) FROM carlina.exemplars AS exemplar JOIN carlina.person_faces AS face USING (face_id) WHERE exemplar.person_id <> face.person_id`,
		"faces that are said to be unseen, or the other way round": `
			SELECT count(*) FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id) WHERE member.unseen <> (face.x IS NULL)`,
		"faces with somebody from whom they were taken": `
			SELECT count(*) FROM carlina.person_faces JOIN carlina.faces_taken_away USING (face_id, person_id)`,
		"IDs that lead to somebody else than their person": `
			SELECT count(*) FROM carlina.people_joined JOIN carlina.people ON people.person_id = gone_id`,
		"photos that are counted wrongly": `
			SELECT count(*) FROM (SELECT FROM carlina.person_faces GROUP BY person_id, asset_id HAVING count(*) FILTER (WHERE NOT again) <> 1) AS wrong`,
		"faces with a wrong origin": `
			SELECT count(*) FROM carlina.person_faces AS face LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = face.asset_id AND photo.trashed_at IS NULL
			WHERE photo.origin_id IS DISTINCT FROM face.origin_id`,
	} {
		if wrong := g.text(t, `SELECT (`+query+`)::text`); wrong != "0" {
			t.Errorf("%s %s", wrong, what)
		}
	}
}

func TestFacesOfOnePersonBecomeAGroup(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1", degrees: 0}, seen{name: "b1", looks: 1}, seen{name: "a2", degrees: 48})
	g.expect(t, "a1 | a2 | b1") // 0.67 for two faces is not enough.
	g.arrive(t, seen{name: "a3", degrees: 24})
	g.expect(t, "a1 a2 a3 | b1")
	number := g.of(t, "a1")
	g.arrive(t, seen{name: "a4", degrees: 30}, seen{name: "b2", looks: 1, degrees: 10})
	g.expect(t, "a1 a2 a3 a4 | b1 b2") // Two pictures of the same moment are.
	if now := g.of(t, "a4"); now != number {
		t.Error("the group has got another number")
	}
}

// Small faces are too much alike, and uncertain finds are often no faces.
func TestPoorFacesMakeNoGroups(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1", pixels: 60}, seen{name: "a2", pixels: 60}, seen{name: "a3", pixels: 60}, seen{name: "a4", score: 0.7},
		seen{name: "side1", score: 0.8}, seen{name: "side2", score: 0.8}, seen{name: "side3", score: 0.8})
	g.expect(t, "a1 | a2 | a3 | side1 | side2 | side3")
	g.arrive(t, seen{name: "b1"}, seen{name: "b2"}, seen{name: "b3"})
	g.expect(t, "a1 | a2 | a3 | b1 b2 b3 | side1 | side2 | side3")
	// They join others, but not if they are really tiny.
	g.arrive(t, seen{name: "a5", pixels: 60}, seen{name: "a6", pixels: 40}, seen{name: "side4", score: 0.8})
	g.expect(t, "a1 | a2 | a3 | a5 b1 b2 b3 side4 | a6 | side1 | side2 | side3")
	if exemplars := g.text(t, `SELECT count(*)::text FROM carlina.exemplars`); exemplars != "3" {
		t.Errorf("%s faces stand for the group, want the three clear ones", exemplars)
	}
}

func TestTwoFacesInAPhotoAreNotTheSamePerson(t *testing.T) {
	g := newGallery(t)
	g.photo(t, seen{name: "a1"}, seen{name: "twin1", degrees: 8})
	g.photo(t, seen{name: "a2"}, seen{name: "twin2", degrees: 8})
	g.photo(t, seen{name: "a3"}, seen{name: "twin3", degrees: 8})
	g.sort(t)
	for _, group := range strings.Split(g.groups(t), " | ") {
		if strings.Contains(group, "1") && strings.Count(group, "1") > 1 || strings.Count(group, "2") > 1 || strings.Count(group, "3") > 1 {
			t.Errorf("two faces of a photo are together: %s", group)
		}
	}
	g.check(t)
}

// Such a face goes to one of them, and the two stay apart.
func TestAFaceBetweenTwoPeopleDoesNotJoinThem(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 5}, seen{name: "a3", degrees: 10},
		seen{name: "b1", degrees: 80}, seen{name: "b2", degrees: 85}, seen{name: "b3", degrees: 90}, seen{name: "between", degrees: 42})
	g.expect(t, "a1 a2 a3 between | b1 b2 b3")
}

// apart adds two groups of one person that have too little in common, and bridge two faces
// that are like both.
func (g *gallery) apart(t *testing.T) (one, other string) {
	t.Helper()
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 5}, seen{name: "a3", degrees: 10},
		seen{name: "b1", degrees: 75}, seen{name: "b2", degrees: 80}, seen{name: "b3", degrees: 85})
	g.expect(t, "a1 a2 a3 | b1 b2 b3")
	return g.of(t, "a1"), g.of(t, "b1")
}

func (g *gallery) bridge(t *testing.T) {
	t.Helper()
	g.arrive(t, seen{name: "c1", degrees: 40}, seen{name: "c2", degrees: 45})
}

func TestTwoGroupsOfOnePersonBecomeOne(t *testing.T) {
	g := newGallery(t)
	one, other := g.apart(t)
	g.arrive(t, seen{name: "c1", degrees: 40})
	g.expect(t, "a1 a2 a3 c1 | b1 b2 b3")
	if questions := g.questions(t); questions != "1" {
		t.Fatalf("%s questions about two groups that may be one person", questions)
	}
	g.arrive(t, seen{name: "c2", degrees: 45})
	g.expect(t, "a1 a2 a3 b1 b2 b3 c1 c2")
	if questions := g.questions(t); questions != "0" {
		t.Errorf("%s questions are left", questions)
	}
	if exemplars := g.text(t, `SELECT count(*)::text FROM carlina.exemplars WHERE person_id = $1::uuid`, one); exemplars != "8" {
		t.Errorf("%s faces stand for the group, want all eight", exemplars)
	}
	// Somebody may have the page of the other group open.
	if group, err := g.Person(t.Context(), g.UserID, other); err != nil || group.ID != one {
		t.Errorf("the number of the other group leads to %q, %v", group.ID, err)
	}

	// This was no decision of somebody, so all of them can go to a person with a name.
	g.arrive(t, seen{name: "d1", looks: 1}, seen{name: "d2", looks: 1, degrees: 5}, seen{name: "d3", looks: 1, degrees: 10})
	anna := g.name(t, "Anna", "d1", "d2", "d3")
	g.in(t, func(tx pgx.Tx) error {
		sorter := sorter{Tx: tx, limits: ofModel[media.SFace], model: media.SFace, library: g.LibraryID}
		return sorter.unite(t.Context(), one, anna)
	})
	g.expect(t, "Anna: a1 a2 a3 b1 b2 b3 c1 c2 d1* d2* d3*")
	for _, gone := range []string{one, other} {
		if group, err := g.Person(t.Context(), g.UserID, gone); err != nil || group.ID != anna {
			t.Errorf("%s leads to %q, %v", gone, group.ID, err)
		}
	}
}

func TestAGroupBecomesPartOfSomebodyWithAName(t *testing.T) {
	g := newGallery(t)
	_, other := g.apart(t)
	g.name(t, "Anna", "b1", "b2", "b3")
	g.sort(t)
	g.bridge(t)
	// The group is larger, but Anna has the name.
	g.expect(t, "Anna: a1 a2 a3 b1* b2* b3* c1 c2")
	if g.of(t, "a1") != other {
		t.Error("Anna has got another number")
	}
}

// Somebody else with a name can be further from the face that brings two people together, and
// still be as much like the group.
func TestAGroupBetweenTwoPeopleWithNamesIsAQuestion(t *testing.T) {
	g := newGallery(t)
	in := func(change func(sorter) error) {
		t.Helper()
		g.in(t, func(tx pgx.Tx) error {
			return change(sorter{Tx: tx, limits: ofModel[media.SFace], model: media.SFace, library: g.LibraryID})
		})
	}
	people := map[string]string{}
	for name, face := range map[string]seen{"a": {}, "b": {degrees: 50}, "c": {looks: 1}, "d": {degrees: -50}} {
		for index, number := range []string{"1", "2", "3"} {
			g.photo(t, seen{name: name + number, looks: face.looks, degrees: face.degrees + 3*float64(index)})
		}
		people[name] = g.of(t, name+"1")
		for _, single := range []string{g.of(t, name+"2"), g.of(t, name+"3")} {
			in(func(sorter sorter) error { return sorter.join(t.Context(), single, people[name], 1) })
		}
	}
	group, anna, cora, ben := people["a"], g.name(t, "Anna", "b1", "b2", "b3"), g.name(t, "Cora", "c1", "c2", "c3"), g.name(t, "Ben", "d1", "d2", "d3")
	in(func(sorter sorter) error {
		return chooseExemplars(t.Context(), sorter, media.SFace, []string{group, anna, cora, ben})
	})
	compare := func(closest ...candidate) {
		t.Helper()
		in(func(sorter sorter) error { return sorter.compare(t.Context(), closest, nil) })
	}
	closest := []candidate{{ID: group, Faces: 3}, {ID: anna, Named: true}, {ID: cora, Named: true}, {ID: ben, Named: true}}
	compare(closest...)
	g.expect(t, "Anna: b1* b2* b3* | Ben: d1* d2* d3* | Cora: c1* c2* c3* | a1 a2 a3")
	if questions := g.questions(t); questions != "1" {
		t.Errorf("%s questions, want one", questions)
	}
	compare(closest[:3]...)
	g.expect(t, "Anna: a1 a2 a3 b1* b2* b3* | Ben: d1* d2* d3* | Cora: c1* c2* c3*")
}

// When a group has lost all faces but one, that one can go to somebody. A page with the
// number of a group that was joined with it before still leads there.
func TestANumberFromBeforeOutlastsAGroupOfOneFace(t *testing.T) {
	g := newGallery(t)
	one, other := g.apart(t)
	g.bridge(t)
	g.arrive(t, seen{name: "d1", looks: 1}, seen{name: "d2", looks: 1, degrees: 5}, seen{name: "d3", looks: 1, degrees: 10})
	anna := g.name(t, "Anna", "d1", "d2", "d3")
	g.in(t, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `DELETE FROM carlina.person_faces WHERE person_id = $1::uuid AND face_id <> $2::uuid`, one, g.ids["a1"]); err != nil {
			return err
		}
		sorter := sorter{Tx: tx, limits: ofModel[media.SFace], model: media.SFace, library: g.LibraryID}
		return sorter.join(t.Context(), one, anna, 0.6)
	})
	if person, err := g.Person(t.Context(), g.UserID, other); err != nil || person.ID != anna {
		t.Errorf("the number of the other group leads to %q, %v", person.ID, err)
	}
}

func TestTheGalleryJoinsNobodyAgainstADecision(t *testing.T) {
	const apart = "a1 a2 a3 c1 c2 | b1 b2 b3"
	for name, test := range map[string]struct {
		decide    func(t *testing.T, g *gallery, one, other string) error
		want      string
		questions string
	}{
		"both have a name": {func(t *testing.T, g *gallery, one, other string) error {
			g.name(t, "Anna", "a1")
			g.name(t, "Ben", "b1")
			return nil
		}, "Anna: a1* a2 a3 c1 c2 | Ben: b1* b2 b3", "0"},
		"somebody has said that they are different": {func(t *testing.T, g *gallery, one, other string) error {
			_, err := g.Answer(t.Context(), g.by(t, g.UserID), g.ask(t, one, other), false)
			return err
		}, apart, "0"},
		"both have a confirmed face": {func(t *testing.T, g *gallery, one, other string) error {
			if _, err := g.Check(t.Context(), g.by(t, g.UserID), one, Faces{Are: g.faces("a1")}, nil); err != nil {
				return err
			}
			_, err := g.Check(t.Context(), g.by(t, g.UserID), other, Faces{Are: g.faces("b1")}, nil)
			return err
		}, "a1* a2 a3 c1 c2 | b1* b2 b3", "1"},
		"one of them is hidden": {func(t *testing.T, g *gallery, one, other string) error {
			hidden := true
			_, err := g.Change(t.Context(), g.by(t, g.UserID), other, Change{Hidden: &hidden})
			return err
		}, apart, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			one, other := g.apart(t)
			if err := test.decide(t, g, one, other); err != nil {
				t.Fatal(err)
			}
			g.sort(t)
			g.bridge(t)
			g.expect(t, test.want)
			if questions := g.questions(t); questions != test.questions {
				t.Errorf("%s questions, want %s", questions, test.questions)
			}
		})
	}
}

// Somebody joins two people, and takes it back after the gallery has added a group.
func TestAStepIsTakenBackAfterTheGalleryHasJoinedGroups(t *testing.T) {
	g := newGallery(t)
	g.apart(t)
	g.arrive(t, seen{name: "d1", looks: 1}, seen{name: "d2", looks: 1, degrees: 5}, seen{name: "d3", looks: 1, degrees: 10})
	g.arrive(t, seen{name: "c1", degrees: 40}, seen{name: "c2", degrees: 45})
	g.expect(t, "a1 a2 a3 b1 b2 b3 c1 c2 | d1 d2 d3")
	joined := func() string {
		return g.text(t, `SELECT COALESCE(string_agg(concat_ws(' ', gone_id, person_id, by_gallery), E'\n' ORDER BY gone_id), '') FROM carlina.people_joined`)
	}
	before := joined()
	undo, err := g.Join(t.Context(), g.by(t, g.UserID), g.of(t, "a1"), g.of(t, "d1"), Faces{})
	if err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "a1 a2 a3 b1 b2 b3 c1 c2 d1 d2 d3")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "a1 a2 a3 b1 b2 b3 c1 c2 | d1 d2 d3")
	if after := joined(); after != before {
		t.Errorf("joined groups are\n%s\nwant\n%s", after, before)
	}
}

// The order in which photos arrive says little about the people in them.
func TestFacesThatCameTooEarlyFollow(t *testing.T) {
	g := newGallery(t)
	// The first one is like the third and the fourth, but not like the second.
	g.arrive(t, seen{name: "a1", degrees: 0}, seen{name: "a2", degrees: 64}, seen{name: "a3", degrees: 56}, seen{name: "a4", degrees: 50})
	g.expect(t, "a1 | a2 a3 a4")
	g.arrive(t, seen{name: "a5", degrees: 30})
	g.expect(t, "a1 a2 a3 a4 a5")
}

func (g *gallery) name(t *testing.T, name string, faces ...string) string {
	t.Helper()
	id := g.of(t, faces[0])
	if _, err := g.Change(t.Context(), g.by(t, g.UserID), id, Change{Name: &name, Faces: Faces{Are: g.faces(faces...)}}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestANewFaceJoinsAPerson(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 10}, seen{name: "a3", degrees: 20}, seen{name: "a4", degrees: 30},
		seen{name: "b1", degrees: 95}, seen{name: "b2", degrees: 100}, seen{name: "b3", degrees: 105})
	g.expect(t, "a1 a2 a3 a4 | b1 b2 b3")
	anna := g.name(t, "Anna", "a1", "a2", "a3")
	g.sort(t)
	g.arrive(t, seen{name: "a5", degrees: 40})
	g.expect(t, "Anna: a1* a2* a3* a4 a5 | b1 b2 b3")
	if g.of(t, "a5") != anna {
		t.Error("the person has got another number")
	}
	// Nobody has said anything about a4 and a5, so they do not speak for Anna.
	if exemplars := g.text(t, `SELECT count(*)::text FROM carlina.exemplars WHERE person_id = $1::uuid`, anna); exemplars != "3" {
		t.Errorf("Anna has %s exemplars, want the three confirmed ones", exemplars)
	}
	// This one is like two people and stays alone.
	g.name(t, "Ben", "b1", "b2", "b3")
	g.sort(t)
	g.arrive(t, seen{name: "between", degrees: 55})
	g.expect(t, "Anna: a1* a2* a3* a4 a5 | Ben: b1* b2* b3* | between")
}

// Somebody who has just got a name also gets the faces that came one by one before.
func TestANameBringsFacesFromBefore(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 24}, seen{name: "a3", degrees: 48}, seen{name: "single", degrees: 62, pixels: 60})
	g.expect(t, "a1 a2 a3 | single")
	g.name(t, "Anna", "a1", "a2", "a3")
	g.sort(t)
	g.expect(t, "Anna: a1* a2* a3* | single")
	g.arrive(t, seen{name: "a4", degrees: 40})
	if _, err := g.Check(t.Context(), g.by(t, g.UserID), g.of(t, "a4"), Faces{Are: g.faces("a4")}, nil); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "Anna: a1* a2* a3* a4* single")
}

// While a new version of a photo has no vectors yet, the other faces do not take its place.
func TestOnlyConfirmedFacesStandForSomebodyWhoHasSeveral(t *testing.T) {
	g := newGallery(t)
	first, second := seen{name: "a1"}, seen{name: "a4", degrees: 15}
	photo, unconfirmed := g.photo(t, first), g.photo(t, second)
	g.photo(t, seen{name: "a2", degrees: 5})
	g.photo(t, seen{name: "a3", degrees: 10})
	g.sort(t)
	anna := g.name(t, "Anna", "a1", "a2", "a3")
	g.sort(t)
	exemplars := func() string {
		return g.text(t, `
			SELECT concat_ws(' ', count(*) FILTER (WHERE exemplar.confirmed), 'and', count(*) FILTER (WHERE NOT exemplar.confirmed))
			FROM carlina.exemplars AS exemplar WHERE person_id = $1::uuid`, anna)
	}
	g.searchAgain(t, photo, first)
	g.arrive(t, seen{name: "a5", degrees: 7})
	g.expect(t, "Anna: a1* a2* a3* a4 a5")
	if got := exemplars(); got != "2 and 0" {
		t.Errorf("after a new photo, Anna has %s exemplars", got)
	}
	g.searchAgain(t, unconfirmed, second)
	g.in(t, func(tx pgx.Tx) error { return g.describe(t.Context(), tx, second) })
	if got := exemplars(); got != "2 and 0" {
		t.Errorf("after another search in an old photo, Anna has %s exemplars", got)
	}
	g.in(t, func(tx pgx.Tx) error { return g.describe(t.Context(), tx, first) })
	if got := exemplars(); got != "3 and 0" {
		t.Errorf("in the end, Anna has %s exemplars", got)
	}
}

func TestSomebodyHasAHundredExemplarsAtMost(t *testing.T) {
	g := newGallery(t)
	twice := []seen{{name: "a1"}, {name: "a2", looks: 1}}
	photo := g.photo(t, twice...)
	g.sort(t)
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), g.of(t, "a2"), g.of(t, "a1"), Faces{}); err != nil {
		t.Fatal(err)
	}
	other := g.photo(t)
	testsupport.Exec(t, g.pool, `
		WITH face AS (
			INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id, cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
			SELECT gen_random_uuid(), $1::uuid, 0, 0, 0.1, 0.1, array_fill(0.5::real, ARRAY[10]), 0.9, 300, $2::uuid, 0, 0, 1, 1, 1, repeat('a', 64) FROM generate_series(1, 99)
			RETURNING face_id
		), member AS (
			INSERT INTO carlina.person_faces (face_id, person_id, asset_id, confirmed) SELECT face_id, $3::uuid, $4::uuid, TRUE FROM face RETURNING face_id
		)
		INSERT INTO carlina.exemplars (face_id, person_id, library_id, confirmed, model, embedding)
		SELECT face_id, $3::uuid, $5::uuid, TRUE, $6, '[1,0,0,0,0,0,0,0]' FROM member`, other.RevisionID, g.StoreID, g.of(t, "a1"), other.AssetID, g.LibraryID, media.SFace)
	testsupport.Exec(t, g.pool, `UPDATE carlina.person_faces SET confirmed = TRUE WHERE asset_id = $1::uuid`, photo.AssetID)
	g.searchAgain(t, photo, twice...)
	g.in(t, func(tx pgx.Tx) error { return g.describe(t.Context(), tx, twice...) })
	if number := g.text(t, `SELECT count(*)::text FROM carlina.exemplars`); number != "100" {
		t.Errorf("there are %s exemplars", number)
	}
}

// The vector of a new version of a photo arrives while somebody gives the face to another
// person.
func TestAFaceArrivesWhileSomebodyMovesIt(t *testing.T) {
	g := newGallery(t)
	first := seen{name: "a1"}
	photo := g.photo(t, first)
	g.arrive(t, seen{name: "b1", looks: 1})
	g.searchAgain(t, photo, first)

	moving, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer moving.Rollback(t.Context()) //nolint:errcheck
	if err := lock(t.Context(), moving, g.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := moving.Exec(t.Context(), `UPDATE carlina.person_faces SET person_id = $2::uuid WHERE face_id = $1::uuid`, g.ids["a1"], g.of(t, "b1")); err != nil {
		t.Fatal(err)
	}
	arrived := make(chan error, 1)
	go func() {
		arrived <- pgx.BeginFunc(t.Context(), g.pool, func(tx pgx.Tx) error { return g.describe(t.Context(), tx, first) })
	}()
	for waiting := false; !waiting && len(arrived) == 0; time.Sleep(10 * time.Millisecond) {
		if err := g.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := moving.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-arrived; err != nil {
		t.Fatal(err)
	}
	if wrong := g.text(t, `
		SELECT count(*)::text FROM carlina.exemplars AS exemplar JOIN carlina.person_faces AS face USING (face_id) WHERE exemplar.person_id <> face.person_id`); wrong != "0" {
		t.Error("the face stands for the person that it was taken from")
	}
}

// Two processes look at the same time for jobs that have failed long ago. The first one
// calls the job again, and it fails once more before the second one gets to it.
func TestAJobThatHasJustFailedRests(t *testing.T) {
	g := newGallery(t)
	g.photo(t, seen{name: "a1"})
	const fail = `UPDATE carlina.jobs SET state = 'dead', finished_at = statement_timestamp() - $1::interval, failure_count = 5 WHERE kind = 'media.people'`
	testsupport.Exec(t, g.pool, fail, "11 minutes")

	first, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(t.Context()) //nolint:errcheck
	if err := Resume(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		second <- pgx.BeginFunc(t.Context(), g.pool, func(tx pgx.Tx) error { return Resume(t.Context(), tx) })
	}()
	for waiting := false; !waiting && len(second) == 0; time.Sleep(10 * time.Millisecond) {
		if err := g.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if state := queryIn(t, first, `SELECT state || ' ' || failure_count FROM carlina.jobs WHERE kind = 'media.people'`); state != "queued 0" {
		t.Errorf("the job is %s after the first call", state)
	}
	if _, err := first.Exec(t.Context(), fail, "0"); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if state := g.text(t, `SELECT state || ' ' || failure_count FROM carlina.jobs WHERE kind = 'media.people'`); state != "dead 5" {
		t.Errorf("the job is %s, and has not rested", state)
	}
}

func queryIn(t *testing.T, tx pgx.Tx, query string) (text string) {
	t.Helper()
	if err := tx.QueryRow(t.Context(), query).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

func TestAnotherModelComparesTheSamePeople(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 10}, seen{name: "a3", degrees: 20}, seen{name: "b1", looks: 1})
	exec := func(statement string) { testsupport.Exec(t, g.pool, statement) }
	exec(`INSERT INTO carlina.face_vectors (face_id, model, embedding) SELECT face_id, 'another', '[1,0]' FROM carlina.face_vectors`)
	g.in(t, func(tx pgx.Tx) error { return UseModel(t.Context(), tx, "another") })
	g.expect(t, "a1 a2 a3 | b1")
	if dimensions := g.text(t, `SELECT string_agg(DISTINCT vector_dims(embedding)::text, ' ') FROM carlina.exemplars`); dimensions != "2" {
		t.Errorf("the exemplars have %s numbers, want those of the new model", dimensions)
	}
	// Nobody knows yet how alike two faces are for this model.
	g.in(t, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `UPDATE carlina.people SET waiting_since = now()`); err != nil {
			return err
		}
		for range 2 {
			if _, err := SortSome(t.Context(), tx, "another", g.LibraryID); err != nil {
				return err
			}
		}
		return nil
	})
	g.expect(t, "a1 a2 a3 | b1")
}

func TestTheTrashAndTheNumbers(t *testing.T) {
	g := newGallery(t)
	photo := g.photo(t, seen{name: "a1"})
	g.sort(t)
	origin := func() string {
		return g.text(t, `SELECT COALESCE(origin_id::text, 'none') FROM carlina.person_faces WHERE face_id = $1::uuid`, g.ids["a1"])
	}
	if got := origin(); got != g.LibraryID {
		t.Errorf("origin %s, want the library", got)
	}
	g.SetTrashed(t, photo.AssetID, true)
	if got := origin(); got != "none" {
		t.Errorf("origin %s in the trash", got)
	}
	g.SetTrashed(t, photo.AssetID, false)
	if got := origin(); got != g.LibraryID {
		t.Errorf("origin %s after the trash", got)
	}
	g.check(t)
}

func inBackground(ctx context.Context, pool *pgxpool.Pool, library string, stop <-chan struct{}) error {
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		if _, err := database.Retry(ctx, func() (done bool, err error) {
			err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				done, err = SortSome(ctx, tx, media.SFace, library)
				return err
			})
			return done, err
		}); err != nil {
			return err
		}
	}
}

// Another model sees that faces are one person where the one before could not tell. What
// is together stays together.
func TestAnotherModelLooksAtTheFacesThatAreAlone(t *testing.T) {
	g := newGallery(t)
	for _, name := range []string{"a1", "a2", "a3"} {
		g.photo(t, seen{name: name})
	}
	for index, name := range []string{"b1", "b2", "b3"} {
		g.photo(t, seen{name: name, looks: 1 + index}) // For the first model, these are three people.
	}
	g.sort(t)
	g.expect(t, "a1 a2 a3 | b1 | b2 | b3")

	g.in(t, func(tx pgx.Tx) error {
		for name, id := range g.ids {
			vector := make([]float32, 8)
			vector[map[byte]int{'a': 0, 'b': 2}[name[0]]] = 1
			if _, err := tx.Exec(t.Context(), `
				INSERT INTO carlina.face_vectors (face_id, model, embedding) VALUES ($1::uuid, $2, $3::real[]::halfvec)`, id, media.BuffaloL, vector); err != nil {
				return err
			}
		}
		return UseModel(t.Context(), tx, media.BuffaloL)
	})
	for done := false; !done; {
		g.in(t, func(tx pgx.Tx) (err error) {
			done, err = SortSome(t.Context(), tx, media.BuffaloL, g.LibraryID)
			return err
		})
	}
	g.expect(t, "a1 a2 a3 | b1 b2 b3")
}
