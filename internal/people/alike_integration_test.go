//go:build integration

package people

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// four are three groups that are only a little alike, and somebody else.
func (g *gallery) four(t *testing.T) (one, other, third, fourth string) {
	t.Helper()
	g.arrive(t, seen{name: "a1"}, seen{name: "a2", degrees: 2}, seen{name: "a3", degrees: 4},
		seen{name: "b1", degrees: 76}, seen{name: "b2", degrees: 78}, seen{name: "b3", degrees: 80},
		seen{name: "c1", degrees: 152}, seen{name: "c2", degrees: 154}, seen{name: "c3", degrees: 156},
		seen{name: "d1", looks: 1}, seen{name: "d2", looks: 1, degrees: 2}, seen{name: "d3", looks: 1, degrees: 4}, seen{name: "d4", looks: 1, degrees: 6})
	g.expect(t, "a1 a2 a3 | b1 b2 b3 | c1 c2 c3 | d1 d2 d3 d4")
	return g.of(t, "a1"), g.of(t, "b1"), g.of(t, "c1"), g.of(t, "d1")
}

func TestAnyNumberOfGroupsBecomeOnePerson(t *testing.T) {
	g := newGallery(t)
	one, other, third, fourth := g.four(t)
	unite := func(actor changelog.Actor, union Union) (string, error) {
		t.Helper()
		undo, err := g.Unite(t.Context(), actor, union)
		if err == nil {
			g.sort(t)
		}
		return undo, err
	}
	person := g.by(t, g.UserID)
	// b1 is not in the first group, and c2 and d1 are certainly who they are.
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.faces_taken_away (face_id, person_id) VALUES ($1::uuid, $3::uuid), ($2::uuid, $3::uuid)`, g.ids["b1"], g.ids["c2"], one)
	testsupport.Exec(t, g.pool, `UPDATE carlina.person_faces SET confirmed = TRUE WHERE face_id IN ($1::uuid, $2::uuid)`, g.ids["c2"], g.ids["d1"])
	// Two of them are different from a fifth one, and that stays so.
	fifth := g.AddPerson(t, "Eve")
	g.AddFace(t, g.AddPhoto(t, testsupport.Original{}), fifth, 0)
	testsupport.Exec(t, g.pool, `
		INSERT INTO carlina.people_pairs (one, other, likeness, different) SELECT least(id, $3::uuid), greatest(id, $3::uuid), 0.3, TRUE FROM unnest(ARRAY[$1::uuid, $2::uuid]) AS id`, one, other, fifth)

	undo, err := unite(person, Union{People: []string{one, strings.ToUpper(other), third, fourth, one}, Name: " Anna "})
	if err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Anna: a1 a2 a3 b2 b3 c1 c2* c3 d1* d2 d3 d4 | Eve:  | b1")
	for _, id := range []string{one, other, third, fourth} {
		if found, err := g.Person(t.Context(), g.UserID, id); err != nil || found.ID != fourth { // the largest
			t.Errorf("%s leads to %s, %v", id, found.ID, err)
		}
	}
	if different := g.text(t, `SELECT count(*)::text FROM carlina.people_pairs WHERE different AND $1::uuid IN (one, other) AND $2::uuid IN (one, other)`, fourth, fifth); different != "1" {
		t.Errorf("%s answers about the fifth one are left", different)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), undo); err != nil {
		t.Fatal(err)
	}
	g.sort(t)
	g.expect(t, "Eve:  | a1 a2 a3 | b1 b2 b3 | c1 c2* c3 | d1* d2 d3 d4")
}

func TestWhoStaysOfSeveral(t *testing.T) {
	g := newGallery(t)
	one, other, third, fourth := g.four(t)
	g.name(t, "Anna", "a1", "a2", "a3")
	g.name(t, "Ola", "b1", "b2", "b3")
	person := g.by(t, g.UserID)
	program := changelog.Actor{UserID: g.UserID, ProgramID: g.ConnectProgram(t, g.UserID, "Claude").SessionID}
	for _, test := range []struct {
		title string
		actor changelog.Actor
		union Union
		err   error
	}{
		{"two names", person, Union{People: []string{one, other, third}}, ErrNamesDiffer},
		{"the name of somebody else", person, Union{People: []string{third, fourth}, Name: "anna"}, ErrNameTaken},
		{"nobody", person, Union{People: []string{one, "x"}}, photolist.ErrNotFound},
		{"somebody alone", person, Union{People: []string{one}, Stays: one}, photolist.InputError("name between 2 and 100 people")},
	} {
		if _, err := g.Unite(t.Context(), test.actor, test.union); !errors.Is(err, test.err) {
			t.Errorf("%s: %v, want %v", test.title, err, test.err)
		}
	}
	undo, err := g.Unite(t.Context(), person, Union{People: []string{one, third}, Stays: other})
	if err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Ola: a1* a2* a3* b1* b2* b3* c1 c2 c3 | d1 d2 d3 d4")
	if err := g.Undo(t.Context(), person, undo); err != nil {
		t.Fatal(err)
	}
	// A name that two people had before the step is not taken.
	if _, err := g.Unite(t.Context(), person, Union{People: []string{one, other}, Name: "Ola"}); err != nil {
		t.Fatal(err)
	}
	g.expect(t, "Ola: a1* a2* a3* b1* b2* b3* | c1 c2 c3 | d1 d2 d3 d4")

	// What somebody has said stops a program, and not a person.
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.people_pairs (one, other, likeness, different) VALUES (least($1::uuid, $2::uuid), greatest($1::uuid, $2::uuid), 0.3, TRUE)`, third, fourth)
	if _, err := g.Unite(t.Context(), program, Union{People: []string{third, fourth}}); !errors.Is(err, ErrSaidDifferent) {
		t.Errorf("a program puts people together who are different: %v", err)
	}
	if _, err := g.Ask(t.Context(), program, Union{People: []string{third, fourth}}, "the same album"); !errors.Is(err, ErrSaidDifferent) {
		t.Errorf("a program asks about people who are different: %v", err)
	}
	if _, err := g.Unite(t.Context(), person, Union{People: []string{third, fourth}}); err != nil {
		t.Error(err)
	}
}

func TestAQuestionWithAReason(t *testing.T) {
	g := newGallery(t)
	one, other, third, fourth := g.four(t)
	g.name(t, "Anna", "a1", "a2", "a3")
	g.name(t, "Ania", "b1", "b2", "b3")
	person := g.by(t, g.UserID)
	questions := func() string {
		t.Helper()
		everybody, err := g.Everybody(t.Context(), g.UserID)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for _, doubt := range everybody.Doubts {
			list = append(list, doubt.Reason)
		}
		return strings.Join(list, ", ")
	}
	g.ask(t, third, fourth)
	var wrong photolist.InputError
	for _, reason := range []string{" ", strings.Repeat("a", 501)} {
		if _, err := g.Ask(t.Context(), person, Union{People: []string{one, other}}, reason); !errors.As(err, &wrong) {
			t.Errorf("a reason of %d letters: %v", len(reason), err)
		}
	}
	undo, err := g.Ask(t.Context(), person, Union{People: []string{one, other}}, "Both are at\n the same wedding.")
	if err != nil {
		t.Fatal(err)
	}
	if got := questions(); got != "Both are at the same wedding., " {
		t.Errorf("the page asks %q", got)
	}
	question := g.text(t, `SELECT pair_id::text FROM carlina.people_pairs WHERE reason <> ''`)
	if _, err := g.Answer(t.Context(), person, question, true); !errors.Is(err, ErrNamesDiffer) {
		t.Errorf("yes to a question about two names: %v", err)
	}
	if err := g.Undo(t.Context(), person, undo); err != nil || questions() != "" {
		t.Errorf("after taking it back, the page asks %q, %v", questions(), err)
	}

	// The question of the gallery gets a reason, and loses it again.
	if undo, err = g.Ask(t.Context(), person, Union{People: []string{third, fourth}}, "The same garden"); err != nil || questions() != "The same garden" {
		t.Errorf("the page asks %q, %v", questions(), err)
	}
	if err := g.Undo(t.Context(), person, undo); err != nil || g.questions(t) != "1" || questions() != "" {
		t.Errorf("after taking it back, the page asks %q, %v", questions(), err)
	}
}

func TestWhoMayBeTheSamePerson(t *testing.T) {
	g := newGallery(t)
	one, other, third, fourth := g.four(t)
	names := map[string]string{one: "one", other: "other", third: "third", fourth: "fourth"}
	alike := func(userID, id string) string {
		t.Helper()
		found, err := g.Alike(t.Context(), userID, id)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for _, person := range found.People {
			list = append(list, fmt.Sprintf("%s %.1f %s %d", names[person.ID], person.Likeness, person.First, len(person.Sample)))
		}
		return strings.ReplaceAll(strings.Join(list, ", "), "-0.0", "0.0")
	}
	testsupport.Exec(t, g.pool, `UPDATE carlina.asset_revisions SET captured_local = '2004-05-06 12:00' WHERE asset_id IN (SELECT asset_id FROM carlina.person_faces WHERE person_id = $1::uuid)`, other)
	if got := alike(g.UserID, one); got != "other 0.2 2004-05-06 3, fourth 0.0  4, third -0.9  3" {
		t.Errorf("like the first one are %s", got)
	}
	// Somebody with a name is nobody else with a name, and those who are different are not the same.
	g.name(t, "Anna", "a1", "a2", "a3")
	g.name(t, "Ola", "b1", "b2", "b3")
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.people_pairs (one, other, likeness, different) VALUES (least($1::uuid, $2::uuid), greatest($1::uuid, $2::uuid), 0.3, TRUE)`, one, third)
	if got := alike(g.UserID, one); got != "fourth 0.0  4" {
		t.Errorf("like Anna are %s", got)
	}
	// Two who are beside each other in a photo are not the same either.
	g.photo(t, seen{name: "a5", degrees: 1}, seen{name: "d5", looks: 1, degrees: 1})
	g.sort(t)
	if got := alike(g.UserID, one); got != "" {
		t.Errorf("beside Anna are %s", got)
	}
	if _, err := g.Alike(t.Context(), testsupport.NewGallery(t, g.pool, "another").UserID, one); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("a stranger gets %v", err)
	}
}
