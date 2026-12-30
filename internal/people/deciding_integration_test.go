//go:build integration

package people

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// two adds four faces of one person and three of another one. The last ones are close
// enough for a question.
func (g *gallery) two(t *testing.T) (one, other string) {
	t.Helper()
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 5}, seen{name: "a3", degrees: 10}, seen{name: "a4", degrees: 15},
		seen{name: "b1", degrees: 74}, seen{name: "b2", degrees: 76}, seen{name: "b3", degrees: 78})
	g.expect(t, "a1 a2 a3 a4 | b1 b2 b3")
	return g.of(t, "a1"), g.of(t, "b1")
}

// photoOf returns the photo with a face.
func (g *gallery) photoOf(t *testing.T, name string) testsupport.Photo {
	t.Helper()
	var photo testsupport.Photo
	if err := g.pool.QueryRow(t.Context(), `
		SELECT asset_id::text, revision_id::text FROM carlina.person_faces JOIN carlina.faces USING (face_id) WHERE face_id = $1::uuid`, g.ids[name]).Scan(&photo.AssetID, &photo.RevisionID); err != nil {
		t.Fatal(err)
	}
	return photo
}

func (g *gallery) questions(t *testing.T) string {
	t.Helper()
	return g.text(t, `SELECT count(*)::text FROM carlina.people_pairs WHERE NOT different`)
}

// ask puts a question as if the gallery had it.
func (g *gallery) ask(t *testing.T, one, other string) string {
	t.Helper()
	return g.text(t, `
		INSERT INTO carlina.people_pairs (one, other, likeness) VALUES (least($1::uuid, $2::uuid), greatest($1::uuid, $2::uuid), 0.5)
		RETURNING pair_id::text`, one, other)
}

func (g *gallery) question(t *testing.T) string {
	t.Helper()
	return g.text(t, `SELECT pair_id::text FROM carlina.people_pairs WHERE NOT different`)
}

func TestWhatSomebodyTakesAwayNeverComesBack(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 5}, seen{name: "a3", degrees: 10}, seen{name: "a4", degrees: 15}, seen{name: "x", degrees: 7})
	anna := g.name(t, "Anna", "a1", "a2", "a3", "a4")
	if _, err := g.Check(t.Context(), g.by(t, g.UserID), anna, Faces{AreNot: g.faces("x")}, nil); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "Anna: a1* a2* a3* a4* | x")
	g.arrive(t, seen{name: "a5", degrees: 8})
	g.expect(t, "Anna: a1* a2* a3* a4* a5 | x")

	// It holds for whoever Anna becomes part of, and for a group with this face.
	g.arrive(t, seen{name: "o1", looks: 1}, seen{name: "o2", looks: 1, degrees: 5}, seen{name: "o3", looks: 1, degrees: 10})
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), anna, g.of(t, "o1"), Faces{}); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "Anna: a1* a2* a3* a4* a5 o1 o2 o3 | x")
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), g.of(t, "x"), g.of(t, "a1"), Faces{}); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2* a3* a4* a5 o1 o2 o3 | x")

	// Only somebody who has looked at the face can bring it back.
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), g.of(t, "x"), g.of(t, "a1"), Faces{Are: g.faces("x")}); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2* a3* a4* a5 o1 o2 o3 x*")
}

// Somebody takes x from the first group, and the gallery gives it to the second one.
// Then it turns out that the two are the same person.
func TestAFaceLeavesWhenItsPeopleTurnOutToBeTheSame(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	g.photo(t, seen{name: "x", degrees: 68})
	g.sort(t)
	g.expect(t, "a1 a2 a3 a4 | b1 b2 b3 x")
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.faces_taken_away (face_id, person_id) VALUES ($1::uuid, $2::uuid)`, g.ids["x"], one)
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{}); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "a1 a2 a3 a4 b1 b2 b3 | x")
}

func TestAQuestionIsAskedOnce(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	if questions := g.questions(t); questions != "0" {
		t.Fatalf("%s questions about people who are not alike", questions)
	}
	g.arrive(t, seen{name: "b4", degrees: 60})
	if questions := g.questions(t); questions != "1" {
		t.Fatalf("%s questions, want 1", questions)
	}
	if _, err := g.Answer(t.Context(), g.by(t, g.UserID), g.question(t), false); err != nil {
		t.Fatal(err)
	}
	g.arrive(t, seen{name: "b5", degrees: 58}, seen{name: "b6", degrees: 50})
	if questions := g.questions(t); questions != "0" {
		t.Errorf("%s questions after the answer", questions)
	}

	// The answer holds for a third group with which one of them is put together.
	g.arrive(t, seen{name: "c1", looks: 1}, seen{name: "c2", looks: 1}, seen{name: "c3", looks: 1})
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), one, g.of(t, "c1"), Faces{}); err != nil {
		t.Fatal(err)
	}
	if known := g.text(t, `SELECT count(*)::text FROM carlina.people_pairs WHERE different AND $1::uuid IN (one, other) AND $2::uuid IN (one, other)`,
		g.of(t, "a1"), other); known != "1" {
		t.Errorf("the answer is lost")
	}
	g.sort(t)
	g.arrive(t, seen{name: "b7", degrees: 45})
	if questions := g.questions(t); questions != "0" {
		t.Errorf("%s questions about people who are known to be different", questions)
	}
}

func TestWhoStaysAfterAQuestion(t *testing.T) {
	for _, name := range []string{"", "Ben"} {
		g := newGallery(t)
		one, other := g.two(t)
		stays := one // It has more faces.
		if name != "" {
			stays = g.name(t, name, "b1", "b2", "b3")
		}
		if _, err := g.Answer(t.Context(), g.by(t, g.UserID), g.ask(t, one, other), true); err != nil {
			t.Fatal(err)
		}
		if g.of(t, "a1") != stays || g.of(t, "b1") != stays {
			t.Errorf("named %q: %s and %s have become %s and %s, want %s", name, one, other, g.of(t, "a1"), g.of(t, "b1"), stays)
		}
		g.sort(t)
		g.check(t)
	}
}

func TestNamesAreNotTakenTwice(t *testing.T) {
	g := newGallery(t)
	_, ben := g.two(t)
	g.name(t, "Änne", "a1")
	for name, want := range map[string]error{"änne": ErrNameTaken, " ÄNNE ": ErrNameTaken, "Anne": nil, "": nil} {
		if _, err := g.Change(t.Context(), g.by(t, g.UserID), ben, Change{Name: &name}); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", name, err, want)
		}
	}
	for _, name := range []string{strings.Repeat("a", 121), "a\x07b"} {
		var wrong photolist.InputError
		if _, err := g.Change(t.Context(), g.by(t, g.UserID), ben, Change{Name: &name}); !errors.As(err, &wrong) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestWhoMayChangePeople(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	g.name(t, "Anna", "a1")
	viewer, contributor := g.AddMember(t, "viewer", "viewer"), g.AddMember(t, "contributor", "contributor")
	stranger := testsupport.NewGallery(t, g.pool, "another").UserID
	hide := true
	for user, want := range map[string][2]error{
		viewer: {ErrNotAllowed, photolist.ErrNotFound}, contributor: {}, stranger: {photolist.ErrNotFound, photolist.ErrNotFound},
	} {
		for index, id := range []string{one, other} {
			undo, err := g.Change(t.Context(), g.by(t, user), id, Change{Hidden: &hide})
			if !errors.Is(err, want[index]) {
				t.Errorf("%s: %v, want %v", id, err, want[index])
			}
			if err == nil {
				if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); !errors.Is(err, photolist.ErrNotFound) {
					t.Errorf("somebody else takes it back: %v", err)
				}
				if err := g.Undo(t.Context(), g.by(t, user), undo); err != nil {
					t.Error(err)
				}
			}
		}
	}

	// Nobody learns of a person all of whose photos they do not see, not even by a name
	// that is taken.
	if _, err := g.pool.Exec(t.Context(), `UPDATE carlina.person_faces SET origin_id = gen_random_uuid() WHERE person_id = $1::uuid`, one); err != nil {
		t.Fatal(err)
	}
	name := "Anna"
	if _, err := g.Change(t.Context(), g.by(t, contributor), one, Change{Hidden: &hide}); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("change of somebody who cannot be seen: %v", err)
	}
	if _, err := g.Join(t.Context(), g.by(t, contributor), other, one, Faces{}); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("join with somebody who cannot be seen: %v", err)
	}
	if _, err := g.Check(t.Context(), g.by(t, contributor), other, Faces{AreNot: g.faces("a2")}, nil); err != nil {
		t.Error(err)
	}
	if known := g.text(t, `SELECT count(*)::text FROM carlina.faces_taken_away`); known != "0" {
		t.Error("somebody has said something about a face that they do not see")
	}
	if _, err := g.Change(t.Context(), g.by(t, contributor), other, Change{Name: &name}); err != nil {
		t.Errorf("a name that somebody has who cannot be seen: %v", err)
	}
	if _, err := photos.Repair(t.Context(), g.pool); err != nil { // Every test has to leave the list right.
		t.Fatal(err)
	}
}

// An album or an address can have the ID of somebody who is part of another person now.
func TestAnIDLeadsToWhereItsFacesAre(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	g.arrive(t, seen{name: "c1", looks: 1}, seen{name: "c2", looks: 1}, seen{name: "c3", looks: 1})
	third := g.of(t, "c1")
	viewer, stranger := g.AddMember(t, "viewer", "viewer"), testsupport.NewGallery(t, g.pool, "another").UserID
	const nobody = ""
	leads := func(when, userID string, want ...string) {
		t.Helper()
		for index, id := range []string{one, other, third} {
			person, err := g.Person(t.Context(), userID, id)
			if person.ID != want[index] || (want[index] == nobody) != errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("%s, the ID %d leads to %q, %v, want %q", when, index, person.ID, err, want[index])
			}
			faces, err := g.Unsure(t.Context(), userID, id, 48)
			if len(faces) != person.Unsure || (want[index] == nobody) != errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("%s, the ID %d has %d faces, %v, want %d", when, index, len(faces), err, person.Unsure)
			}
		}
	}
	do := func(undo string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		g.check(t)
		return undo
	}
	takeBack := func(undo string) {
		t.Helper()
		do("", g.Undo(t.Context(), g.by(t, g.UserID), undo))
	}

	var wrong photolist.InputError
	if _, err := g.Join(t.Context(), g.by(t, g.UserID), one, strings.ToUpper(one), Faces{}); !errors.As(err, &wrong) {
		t.Errorf("join somebody with themselves: %v", err)
	}
	first := do(g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{}))
	leads("after a join", g.UserID, other, other, third)
	second := do(g.Join(t.Context(), g.by(t, g.UserID), other, third, Faces{}))
	leads("after two", g.UserID, third, third, third)
	leads("without the right to see groups", viewer, nobody, nobody, nobody)
	name := "Carla"
	named := do(g.Change(t.Context(), g.by(t, g.UserID), third, Change{Name: &name}))
	leads("with a name", viewer, third, third, third)
	leads("in another library", stranger, nobody, nobody, nobody)
	takeBack(named)
	takeBack(second)
	leads("after taking back the second", g.UserID, other, other, third)
	g.sort(t)

	gone := do(g.Check(t.Context(), g.by(t, g.UserID), other, Faces{AreNot: g.faces("a1", "a2", "a3", "a4", "b1", "b2", "b3")}, nil))
	leads("without a face", g.UserID, nobody, nobody, third)
	takeBack(gone)
	leads("with the faces again", g.UserID, other, other, third)
	takeBack(first)
	leads("after taking back everything", g.UserID, one, other, third)

	// a4 is not other, so it cannot stay with one either.
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.faces_taken_away (face_id, person_id) VALUES ($1::uuid, $2::uuid)`, g.ids["a4"], other)
	do(g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{}))
	g.expect(t, "a1 a2 a3 b1 b2 b3 | a4 | c1 c2 c3")
	leads("after a join without one of the faces", g.UserID, other, other, third)
}

// Somebody has said that x and another face are the same person, and the other photo
// is gone since. The gallery does not put x with others then, because the IDs would end.
func TestAFaceOfJoinedPeopleDoesNotMoveByItself(t *testing.T) {
	g := newGallery(t)
	g.arrive(t, seen{name: "x", degrees: 55})
	g.AddJoined(t, g.of(t, "x"))
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 1}, seen{name: "a3", degrees: 2})
	g.expect(t, "a1 a2 a3 | x")
}

// everything is all that a step can change.
func (g *gallery) everything(t *testing.T) string {
	t.Helper()
	return g.text(t, `SELECT concat_ws(E'\n',
		(SELECT string_agg(concat_ws(' ', person_id, name, hidden, cover_id), E'\n' ORDER BY person_id) FROM carlina.people),
		(SELECT string_agg(concat_ws(' ', face_id, person_id, confirmed, likeness, again), E'\n' ORDER BY face_id) FROM carlina.person_faces),
		(SELECT string_agg(concat_ws(' ', 'not', face_id, person_id), E'\n' ORDER BY face_id, person_id) FROM carlina.faces_taken_away),
		(SELECT string_agg(concat_ws(' ', pair_id, one, other, likeness, different), E'\n' ORDER BY pair_id) FROM carlina.people_pairs),
		(SELECT string_agg(concat_ws(' ', gone_id, 'is', person_id), E'\n' ORDER BY gone_id) FROM carlina.people_joined))`)
}

func TestEveryStepCanBeTakenBack(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	both := g.photo(t, seen{name: "a5", degrees: 12}, seen{name: "b4", degrees: 60})
	single := g.photo(t, seen{name: "a6", degrees: 3})
	g.sort(t)
	question := g.ask(t, one, other)
	g.arrive(t, seen{name: "c1", looks: 1}, seen{name: "c2", looks: 1}, seen{name: "c3", looks: 1})
	third := g.of(t, "c1")
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.people_pairs (one, other, likeness, different) VALUES (least($1::uuid, $2::uuid), greatest($1::uuid, $2::uuid), 0, TRUE)`, one, third)
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.faces_taken_away VALUES ($1::uuid, $2::uuid), ($3::uuid, $4::uuid), ($1::uuid, $4::uuid)`, g.ids["a4"], other, g.ids["b3"], third)

	ctx, user := t.Context(), g.UserID
	name, hide, cover := "Anna", true, single.AssetID
	steps := []struct {
		name string
		do   func() (string, error)
		want string
	}{
		{"name", func() (string, error) {
			return g.Change(ctx, g.by(t, user), one, Change{Name: &name, Faces: Faces{Are: g.faces("a1", "a2"), AreNot: g.faces("a3")}})
		}, "Anna: a1* a2* a4 a5 a6 | a3 | b1 b2 b3 b4 | c1 c2 c3"},
		{"hide and choose a cover", func() (string, error) { return g.Change(ctx, g.by(t, user), one, Change{Hidden: &hide, Cover: &cover}) }, ""},
		{"check", func() (string, error) {
			return g.Check(ctx, g.by(t, user), one, Faces{Are: g.faces("a1", "a2", "a3", "b1"), AreNot: g.faces("a4")}, []string{both.AssetID})
		}, "a1* a2* a3* a6 | a4 | a5 | b1 b2 b3 b4 | c1 c2 c3"},
		{"take all away", func() (string, error) {
			return g.Check(ctx, g.by(t, user), third, Faces{AreNot: g.faces("c1", "c2", "c3")}, nil)
		},
			"a1 a2 a3 a4 a5 a6 | b1 b2 b3 b4 | c1 | c2 | c3"},
		{"join", func() (string, error) {
			return g.Join(ctx, g.by(t, user), other, third, Faces{Are: g.faces("b1"), AreNot: g.faces("b2")})
		}, "a1 a2 a3 a4 a5 a6 | b1* b4 c1 c2 c3 | b2 | b3"},
		{"join two in one photo", func() (string, error) { return g.Join(ctx, g.by(t, user), one, other, Faces{}) }, "a1 a2 a3 a5 a6 b1 b2 b3 b4 | a4 | c1 c2 c3"},
		{"yes", func() (string, error) { return g.Answer(ctx, g.by(t, user), question, true) }, "a1 a2 a3 a5 a6 b1 b2 b3 b4 | a4 | c1 c2 c3"},
		{"no", func() (string, error) { return g.Answer(ctx, g.by(t, user), question, false) }, "a1 a2 a3 a4 a5 a6 | b1 b2 b3 b4 | c1 c2 c3"},
	}
	for _, step := range steps {
		before := g.everything(t)
		undo, err := step.do()
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if step.want != "" {
			g.expect(t, step.want)
		}
		if g.everything(t) == before {
			t.Errorf("%s has changed nothing", step.name)
		}
		if err := g.Undo(ctx, g.by(t, user), undo); err != nil {
			t.Fatalf("take back %s: %v", step.name, err)
		}
		if after := g.everything(t); after != before {
			t.Errorf("after taking back %s:\n%s\nwant\n%s", step.name, after, before)
		}
		g.check(t)
		if err := g.Undo(ctx, g.by(t, user), undo); !errors.Is(err, photolist.ErrNotFound) {
			t.Errorf("take back %s twice: %v", step.name, err)
		}

		// The gallery goes on in the meantime. What it does by itself is no reason to refuse.
		if undo, err = step.do(); err != nil {
			t.Fatal(err)
		}
		g.sort(t)
		if err := g.Undo(ctx, g.by(t, user), undo); err != nil {
			t.Fatalf("take back %s after the gallery has sorted: %v", step.name, err)
		}
		g.sort(t)
		g.expect(t, "a1 a2 a3 a4 a5 a6 | b1 b2 b3 b4 | c1 c2 c3")
	}
}

func TestAStepIsNotTakenBackAfterALaterOne(t *testing.T) {
	anna, ben := "Anna", "Ben"
	for name, test := range map[string]struct {
		first, second func(g *gallery, one, other string) (string, error)
		allowed       bool
	}{
		"another name": {
			func(g *gallery, one, _ string) (string, error) {
				return g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &anna})
			},
			func(g *gallery, one, _ string) (string, error) {
				return g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &ben})
			}, false},
		"the name has gone to somebody else": {
			func(g *gallery, one, _ string) (string, error) {
				if _, err := g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &anna}); err != nil {
					return "", err
				}
				return g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &ben})
			},
			func(g *gallery, _, other string) (string, error) {
				return g.Change(t.Context(), g.by(t, g.UserID), other, Change{Name: &anna})
			}, false},
		"the same face": {
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{Are: g.faces("a1")}, nil)
			},
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{AreNot: g.faces("a1")}, nil)
			}, false},
		"another face": {
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{Are: g.faces("a1")}, nil)
			},
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{Are: g.faces("a2")}, nil)
			}, true},
		"the face that has left has a name": {
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{AreNot: g.faces("a1")}, nil)
			},
			func(g *gallery, _, _ string) (string, error) {
				return g.Change(t.Context(), g.by(t, g.UserID), g.of(t, "a1"), Change{Name: &ben})
			}, false},
		"the person is part of another one": {
			func(g *gallery, one, _ string) (string, error) {
				return g.Check(t.Context(), g.by(t, g.UserID), one, Faces{AreNot: g.faces("a1")}, nil)
			},
			func(g *gallery, one, other string) (string, error) {
				return g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{})
			}, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			one, other := g.two(t)
			first, err := test.first(g, one, other)
			if err != nil {
				t.Fatal(err)
			}
			second, err := test.second(g, one, other)
			if err != nil {
				t.Fatal(err)
			}
			if test.allowed {
				if err := g.Undo(t.Context(), g.by(t, g.UserID), first); err != nil {
					t.Error(err)
				}
				return
			}
			before := g.everything(t)
			if err := g.Undo(t.Context(), g.by(t, g.UserID), first); !errors.Is(err, ErrChangedSince) || g.everything(t) != before {
				t.Errorf("first step: %v", err)
			}
			for _, undo := range []string{second, first} { // In the right order, both can be taken back.
				if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
					t.Error(err)
				}
			}
			g.check(t)
		})
	}
}

// Whoever has lost their only photo since does not come back without a face.
func TestAStepIsTakenBackAfterAPhotoHasGone(t *testing.T) {
	g := newGallery(t)
	one, _ := g.two(t)
	photo := g.photo(t, seen{name: "c1", looks: 1})
	g.sort(t)
	undo, err := g.Join(t.Context(), g.by(t, g.UserID), g.of(t, "c1"), one, Faces{})
	if err != nil {
		t.Fatal(err)
	}
	g.in(t, func(tx pgx.Tx) error {
		memory, err := Remember(t.Context(), tx, []string{photo.AssetID})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `DELETE FROM carlina.faces WHERE revision_id = $1::uuid`, photo.RevisionID); err != nil {
			return err
		}
		return memory.GiveBack(t.Context(), tx, "")
	})
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "a1 a2 a3 a4 | b1 b2 b3")
}

// Another search finds the same face again, under another number.
func TestAStepIsTakenBackAfterAnotherSearch(t *testing.T) {
	g := newGallery(t)
	one, _ := g.two(t)
	check := func(faces Faces) string {
		t.Helper()
		undo, err := g.Check(t.Context(), g.by(t, g.UserID), one, faces, nil)
		if err != nil {
			t.Fatal(err)
		}
		return undo
	}
	is, isNot := check(Faces{Are: g.faces("a1")}), check(Faces{AreNot: g.faces("a1")})
	g.expect(t, "a1 | a2 a3 a4 | b1 b2 b3")
	g.searchAgain(t, g.photoOf(t, "a1"), seen{name: "a1"})
	g.in(t, func(tx pgx.Tx) error { return g.describe(t.Context(), tx, seen{name: "a1"}) })
	g.sort(t)
	g.expect(t, "a1 | a2 a3 a4 | b1 b2 b3")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), is); !errors.Is(err, ErrChangedSince) {
		t.Errorf("the first of two steps: %v", err)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), isNot); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "a1* a2 a3 a4 | b1 b2 b3")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), is); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "a1 a2 a3 a4 | b1 b2 b3")
	if taken := g.text(t, `SELECT count(*)::text FROM carlina.faces_taken_away`); taken != "0" {
		t.Error("the face is still taken away from somebody")
	}
}

// Another search gives a face another ID. A name that has the old one in it stays.
func TestANameIsNotTakenForAFace(t *testing.T) {
	for _, form := range []string{"%s", `Anna "%s"`} {
		g := newGallery(t)
		one, _ := g.two(t)
		odd, plain := fmt.Sprintf(form, g.ids["a1"]), "Anna"
		if _, err := g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &odd, Faces: Faces{Are: g.faces("a1")}}); err != nil {
			t.Fatal(err)
		}
		undo, err := g.Change(t.Context(), g.by(t, g.UserID), one, Change{Name: &plain})
		if err != nil {
			t.Fatal(err)
		}
		g.searchAgain(t, g.photoOf(t, "a1"), seen{name: "a1"})
		if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
			t.Fatal(err)
		}
		if person, err := g.Person(t.Context(), g.UserID, one); err != nil || person.Name != odd {
			t.Errorf("the name is %q and not %q, %v", person.Name, odd, err)
		}
	}
}

func TestANameGoesBackToWhoHadIt(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	g.name(t, "Anna", "a1")
	before := g.everything(t)
	undo, err := g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{})
	if err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1* a2 a3 a4 b1 b2 b3")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil || g.everything(t) != before {
		t.Errorf("take back: %v, and there is\n%s\nwant\n%s", err, g.everything(t), before)
	}
}

// Whoever has chosen a face for a group has said something about it, so it stays.
func TestAGroupWithAChosenFaceStays(t *testing.T) {
	g := newGallery(t)
	photo := g.photo(t, seen{name: "a1"})
	g.sort(t)
	undo, err := g.Change(t.Context(), g.by(t, g.UserID), g.of(t, "a1"), Change{Cover: &photo.AssetID})
	if err != nil {
		t.Fatal(err)
	}
	g.arrive(t, seen{name: "a2"})
	g.expect(t, "a1 | a2")
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Fatal(err)
	}
	g.arrive(t, seen{name: "a3"})
	g.expect(t, "a1 a2 a3")
}

// Somebody can lose access to photos after they have said who is in them.
func TestNobodyTakesBackWhatTheyDoNotSeeAnyMore(t *testing.T) {
	g := newGallery(t)
	one, other := g.two(t)
	hide := true
	hidden, err := g.Change(t.Context(), g.by(t, g.UserID), other, Change{Hidden: &hide})
	if err != nil {
		t.Fatal(err)
	}
	taken, err := g.Check(t.Context(), g.by(t, g.UserID), one, Faces{AreNot: g.faces("a4")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := g.everything(t)
	if _, err := g.pool.Exec(t.Context(), `UPDATE carlina.listed_photos SET origin_id = gen_random_uuid() WHERE asset_id <> $1::uuid`, g.photoOf(t, "a4").AssetID); err != nil {
		t.Fatal(err)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), hidden); !errors.Is(err, photolist.ErrNotFound) || g.everything(t) != before {
		t.Errorf("about somebody whom they do not see: %v", err)
	}
	// This photo is still theirs, and with it they see the person again.
	if err := g.Undo(t.Context(), g.by(t, g.UserID), taken); err != nil {
		t.Errorf("about a photo that they see: %v", err)
	}
	if _, err := photos.Repair(t.Context(), g.pool); err != nil { // Every test has to leave the list right.
		t.Fatal(err)
	}
}

// Two people open the same page. One takes a face away, and the other one says a
// moment later that all of them are Anna.
func TestTwoPeopleCheckTheSameFaces(t *testing.T) {
	g := newGallery(t)
	one, _ := g.two(t)
	contributor := g.AddMember(t, "contributor", "contributor")
	if _, err := g.Check(t.Context(), g.by(t, g.UserID), one, Faces{AreNot: g.faces("a4")}, nil); err != nil {
		t.Fatal(err)
	}
	undo, err := g.Check(t.Context(), g.by(t, contributor), one, Faces{Are: g.faces("a1", "a2", "a3", "a4")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "a1* a2* a3* | a4 | b1 b2 b3")
	if err := g.Undo(t.Context(), g.by(t, contributor), undo); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "a1 a2 a3 | a4 | b1 b2 b3")
}

// Some people do all sorts of things at once, while new photos arrive and the job
// sorts them. Every step works, or says why not, and nothing is wrong at the end.
func TestManyWorkAtTheSameTime(t *testing.T) {
	g := newGallery(t)
	g.two(t)
	g.sort(t)
	users := []string{g.UserID, g.AddMember(t, "second", "contributor"), g.AddMember(t, "third", "contributor")}
	stop, sorted := make(chan struct{}), make(chan error, 1)
	go func() { sorted <- inBackground(t.Context(), g.pool, g.LibraryID, stop) }()

	var ids []string
	rows, _ := g.pool.Query(t.Context(), `SELECT face_id::text FROM carlina.person_faces ORDER BY face_id`)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	problems := make(chan error, 1000)
	for number, user := range users {
		who := g.by(t, user)
		group.Go(func() {
			for round := range 25 {
				face, second := ids[(round*3+number)%len(ids)], ids[(round*5+2*number+1)%len(ids)]
				var person, other string
				if err := g.pool.QueryRow(t.Context(), `
					SELECT (SELECT person_id::text FROM carlina.person_faces WHERE face_id = $1::uuid), (SELECT person_id::text FROM carlina.person_faces WHERE face_id = $2::uuid)`,
					face, second).Scan(&person, &other); err != nil {
					problems <- err
					return
				}
				var undo string
				var err error
				switch name := fmt.Sprintf("Person %d of %d", round, number); round % 5 {
				case 0:
					undo, err = g.Change(t.Context(), who, person, Change{Name: &name, Faces: Faces{Are: []string{face}}})
				case 1, 2:
					undo, err = g.Join(t.Context(), who, person, other, Faces{})
				case 3:
					undo, err = g.Check(t.Context(), who, person, Faces{AreNot: []string{face}}, nil)
				default:
					undo, err = g.Check(t.Context(), who, person, Faces{Are: []string{face, second}}, nil)
				}
				var same photolist.InputError
				if err != nil && !errors.Is(err, photolist.ErrNotFound) && !errors.As(err, &same) {
					problems <- err
				}
				if err == nil && round%2 == 0 {
					if err := g.Undo(t.Context(), who, undo); err != nil && !errors.Is(err, ErrChangedSince) {
						problems <- err
					}
				}
			}
		})
	}
	for number := range 20 {
		photo := g.photo(t, seen{name: fmt.Sprintf("n%d", number), degrees: float64(number * 5)}, seen{name: fmt.Sprintf("m%d", number), looks: 1})
		g.SetTrashed(t, photo.AssetID, number%3 == 0)
	}
	group.Wait()
	close(stop)
	if err := <-sorted; err != nil {
		t.Error(err)
	}
	close(problems)
	for err := range problems {
		t.Error(err)
	}
	g.sort(t)
	g.check(t)
}

// A face is on its way to a group while somebody gives that group to another one. It
// must not be lost, nor bring the group back.
func TestAFaceArrivesWhileGroupsAreJoined(t *testing.T) {
	for number := range 10 {
		g := newGallery(t)
		one, other := g.two(t)
		g.photo(t, seen{name: "new", degrees: 7})
		start, joined := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			_, err := g.Join(t.Context(), g.by(t, g.UserID), one, other, Faces{})
			joined <- err
		}()
		close(start)
		g.sort(t)
		if err := <-joined; err != nil {
			t.Fatal(err)
		}
		g.sort(t)
		groups := g.groups(t)
		if groups != "a1 a2 a3 a4 b1 b2 b3 new" && groups != "a1 a2 a3 a4 b1 b2 b3 | new" {
			t.Errorf("round %d: %s", number, groups)
		}
		if g.of(t, "a1") != other {
			t.Error("the wrong one has stayed")
		}
		g.check(t)
	}
}
