//go:build integration

package tags

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// do changes the present tags of the library.
func (f fixture) do(t *testing.T, actor Actor, input TaxonomyInput) error {
	t.Helper()
	_, err := f.repository.applyToLatest(t.Context(), actor, f.libraryID, func([]TaxonomyNode) (TaxonomyInput, bool) { return input, true })
	return err
}

func (f fixture) must(t *testing.T, input TaxonomyInput) {
	t.Helper()
	if err := f.do(t, f.actor, input); err != nil {
		t.Fatalf("%+v: %v", input, err)
	}
}

func (f fixture) add(t *testing.T, below, label string) string {
	t.Helper()
	f.must(t, TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: below, Label: label})
	for id, node := range f.now(t) {
		if node.Label == label && node.ParentID == below && !node.Deprecated {
			return id
		}
	}
	t.Fatalf("there is no %s", label)
	return ""
}

// now are the tags at the moment, without their slugs, which nobody sees.
func (f fixture) now(t *testing.T) map[string]TaxonomyNode {
	t.Helper()
	status, err := f.repository.TaxonomyStatus(t.Context(), f.actor, f.libraryID)
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]TaxonomyNode{}
	for _, node := range status.Nodes {
		node.Slug = ""
		nodes[node.ID] = node
	}
	return nodes
}

// shown are the names of the tags of the photo.
func (f fixture) shown(t *testing.T) (names string) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(string_agg(DISTINCT tag.name, ', ' ORDER BY tag.name), '')
		FROM carlina.photo_tags AS given JOIN `+phototags.NamesSQL+` AS tag USING (tag_id) WHERE given.asset_id = $1::uuid`, f.photo.AssetID).Scan(&names); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestATagBecomesAPartOfAnother(t *testing.T) {
	f := newFixture(t)
	subject, media := f.node(t, "subject"), f.node(t, "media")
	boat, ship, hidden := f.add(t, subject, "Boat"), f.add(t, subject, "Ship"), f.add(t, subject, "Hidden")
	sail, old, twin := f.add(t, boat, "Sail"), f.add(t, boat, "Old"), f.add(t, ship, "Twin")
	f.must(t, TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: old})
	f.must(t, TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: hidden})
	f.tag(t, boat, sail)
	photograph := ""
	for id, node := range f.now(t) {
		if node.ParentID == media {
			photograph = id
		}
	}
	other := f.add(t, boat, "Twin")
	for name, test := range map[string]struct {
		tag, into, want string
	}{
		"into itself":            {boat, boat, "cannot be below itself"},
		"into one below it":      {boat, sail, "cannot be below itself"},
		"a group":                {subject, ship, "this is a group"},
		"into a group":           {boat, f.node(t, "scene"), `"Place and time" is a group`},
		"into a hidden one":      {boat, hidden, `"Hidden" is hidden`},
		"into another kind":      {boat, photograph, "only one tag of one"},
		"with the same below":    {boat, ship, `both have a tag "Twin" below them`},
		"into one of nobody":     {boat, f.photo.AssetID, "invalid"},
		"something that is none": {f.photo.AssetID, ship, "invalid"},
	} {
		if err := f.do(t, f.actor, TaxonomyInput{Operation: TaxonomyMerge, NodeID: test.tag, ParentNodeID: test.into}); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want %q", name, err, test.want)
		}
	}

	f.must(t, TaxonomyInput{Operation: TaxonomyMerge, NodeID: other, ParentNodeID: twin})
	before, err := f.repository.TaxonomyStatus(t.Context(), f.actor, f.libraryID)
	if err != nil {
		t.Fatal(err)
	}
	f.must(t, TaxonomyInput{Operation: TaxonomyMerge, NodeID: boat, ParentNodeID: ship})
	nodes := f.now(t)
	if tag := nodes[boat]; tag.ParentID != ship || !tag.Deprecated || !tag.Merged || nodes[sail].ParentID != ship || nodes[old].ParentID != ship || nodes[other].ParentID != twin {
		t.Errorf("after the merge: %+v", nodes)
	}
	if shown := f.shown(t); shown != "Sail, Ship" {
		t.Errorf("the photo has %s", shown)
	}
	for _, operation := range []TaxonomyInput{
		{Operation: TaxonomyRename, NodeID: boat, Label: "Raft"}, {Operation: TaxonomyDescribe, NodeID: boat, Description: "small"},
		{Operation: TaxonomyMove, NodeID: boat, ParentNodeID: subject},
	} {
		if err := f.do(t, f.actor, operation); !errors.Is(err, ErrInvalidInput) || err.Error() != `this tag is a part of "Ship"` {
			t.Errorf("%s: %v", operation.Operation, err)
		}
	}

	// The name follows the other tag, also through a second merge.
	vessel := f.add(t, subject, "Vessel")
	f.must(t, TaxonomyInput{Operation: TaxonomyMerge, NodeID: ship, ParentNodeID: vessel})
	f.must(t, TaxonomyInput{Operation: TaxonomyRename, NodeID: vessel, Label: "Craft"})
	if shown := f.shown(t); shown != "Craft, Sail" {
		t.Errorf("after the second merge the photo has %s", shown)
	}
	// It is a tag of its own again, below the one that it was a part of.
	f.must(t, TaxonomyInput{Operation: TaxonomyReactivate, NodeID: boat})
	if tag := f.now(t)[boat]; tag.Merged || tag.Deprecated || tag.ParentID != vessel || f.shown(t) != "Boat, Sail" {
		t.Errorf("on its own: %+v, and the photo has %s", tag, f.shown(t))
	}
	f.add(t, vessel, "Raft")
	f.must(t, TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: boat})
	f.add(t, vessel, "Boat")
	if err := f.do(t, f.actor, TaxonomyInput{Operation: TaxonomyReactivate, NodeID: boat}); !errors.Is(err, ErrInvalidInput) || err.Error() != `there is a tag "Boat" there already` {
		t.Errorf("the same name twice: %v", err)
	}

	// An earlier list comes back as it was.
	f.must(t, TaxonomyInput{Operation: TaxonomyRestore, RestoreVersionID: before.VersionID})
	nodes = f.now(t)
	for _, node := range before.Nodes {
		if node.Slug = ""; nodes[node.ID] != node {
			t.Errorf("%+v came back as %+v", node, nodes[node.ID])
		}
	}
	if shown := f.shown(t); shown != "Boat, Sail" {
		t.Errorf("as before, the photo has %s", shown)
	}
	testsupport.CheckPhotoTags(t, f.pool)
}

func TestADescriptionIsOneShortLine(t *testing.T) {
	f := newFixture(t)
	animal := f.node(t, "animal")
	for text, want := range map[string]string{" only pets ": "only pets", "Zwierze\u0328ta": "Zwierzęta", strings.Repeat("ż", 200): strings.Repeat("ż", 200), "": ""} {
		f.must(t, TaxonomyInput{Operation: TaxonomyDescribe, NodeID: animal, Description: text})
		if got := f.now(t)[animal].Description; got != want {
			t.Errorf("%q became %q", text, got)
		}
	}
	for _, text := range []string{"one\ntwo", strings.Repeat("ż", 201), "\xff"} {
		if err := f.do(t, f.actor, TaxonomyInput{Operation: TaxonomyDescribe, NodeID: animal, Description: text}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%q: %v", text, err)
		}
	}
	if err := f.do(t, f.actor, TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: animal, Description: "gone"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a description where none belongs: %v", err)
	}
}

func TestWhatAProgramDoesWithTagsGoesBack(t *testing.T) {
	f := newFixture(t)
	program, log := Actor(f.gallery.ConnectProgram(t, f.actor.UserID, "Claude")), changelist.New(f.pool)
	subject, scene := f.node(t, "subject"), f.node(t, "scene")
	boat, ship, yacht := f.add(t, subject, "Boat"), f.add(t, subject, "Ship"), f.add(t, subject, "Yacht")
	sail := f.add(t, boat, "Sail")
	gone := f.add(t, subject, "Gone")
	f.must(t, TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: gone})
	f.tag(t, boat)
	latest := func() changelog.Entry {
		t.Helper()
		page, err := log.Page(t.Context(), changelog.Actor{UserID: f.actor.UserID}, "")
		if err != nil || len(page.Changes) == 0 {
			t.Fatalf("the log has %+v, %v", page, err)
		}
		entry, err := log.Find(t.Context(), changelog.Actor{UserID: f.actor.UserID}, page.Changes[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		var says map[string]string
		if err := json.Unmarshal(page.Changes[0].Change, &says); err != nil {
			t.Fatal(err)
		}
		sorted, _ := json.Marshal(says)
		entry.Change = string(sorted)
		return entry
	}
	for _, test := range []struct {
		change TaxonomyInput
		says   string
		// since is what somebody does afterwards that is in the way.
		since TaxonomyInput
	}{
		{TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Raft"}, `{"how":"rename","name":"Boat","to":"Raft","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Canoe"}},
		{TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Raft"}, `{"how":"rename","name":"Boat","to":"Raft","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: subject, Label: "Boat"}},
		{TaxonomyInput{Operation: TaxonomyDescribe, NodeID: boat, Description: "small ones"}, `{"how":"describe","name":"Boat","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyDescribe, NodeID: boat, Description: "big ones"}},
		{TaxonomyInput{Operation: TaxonomyMove, NodeID: boat, ParentNodeID: scene}, `{"how":"move","name":"Boat","to":"Place and time","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyMove, NodeID: boat, ParentNodeID: ship}},
		{TaxonomyInput{Operation: TaxonomyMove, NodeID: boat, ParentNodeID: ship}, `{"how":"move","name":"Boat","to":"Ship","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyMerge, NodeID: ship, ParentNodeID: yacht}},
		{TaxonomyInput{Operation: TaxonomyDeprecate, NodeID: boat}, `{"how":"deprecate","name":"Boat","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyReactivate, NodeID: boat}},
		{TaxonomyInput{Operation: TaxonomyReactivate, NodeID: gone}, `{"how":"reactivate","name":"Gone","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: gone, Label: "Below"}},
		{TaxonomyInput{Operation: TaxonomyMerge, NodeID: boat, ParentNodeID: ship}, `{"how":"merge","name":"Boat","to":"Ship","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyMove, NodeID: sail, ParentNodeID: subject}},
		{TaxonomyInput{Operation: TaxonomyMerge, NodeID: boat, ParentNodeID: ship}, `{"how":"merge","name":"Boat","to":"Ship","what":"changed"}`,
			TaxonomyInput{Operation: TaxonomyReactivate, NodeID: boat}},
	} {
		start, err := f.repository.TaxonomyStatus(t.Context(), f.actor, f.libraryID)
		if err != nil {
			t.Fatal(err)
		}
		before, shown := f.now(t), f.shown(t)
		if err := f.do(t, program, test.change); err != nil {
			t.Fatalf("%+v: %v", test.change, err)
		}
		entry := latest()
		if entry.About != changelog.Tag || entry.Change != test.says {
			t.Errorf("the log says %s of %s, want %s", entry.Change, entry.About, test.says)
		}
		if err := f.repository.TakeBack(t.Context(), f.actor, entry); err != nil || !maps.Equal(f.now(t), before) || f.shown(t) != shown {
			t.Errorf("%s was taken back: %v\nbefore %+v\nnow %+v", entry.Change, err, before, f.now(t))
		}
		if _, err := log.Find(t.Context(), changelog.Actor{UserID: f.actor.UserID}, entry.ID); !errors.Is(err, changelog.ErrChangedSince) {
			t.Errorf("%s can be taken back twice: %v", entry.Change, err)
		}

		if err := f.do(t, program, test.change); err != nil {
			t.Fatalf("%+v: %v", test.change, err)
		}
		entry = latest()
		f.must(t, test.since)
		now := f.now(t)
		if err := f.repository.TakeBack(t.Context(), f.actor, entry); !errors.Is(err, changelog.ErrChangedSince) || !maps.Equal(f.now(t), now) {
			t.Errorf("%s although %+v came later: %v", entry.Change, test.since, err)
		}
		f.must(t, TaxonomyInput{Operation: TaxonomyRestore, RestoreVersionID: start.VersionID})
	}

	// Two requests to take a change back, and between them somebody makes it again.
	rename := TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Raft"}
	if err := f.do(t, program, rename); err != nil {
		t.Fatal(err)
	}
	twice := latest()
	if err := f.repository.TakeBack(t.Context(), f.actor, twice); err != nil {
		t.Fatal(err)
	}
	f.must(t, rename)
	if err := f.repository.TakeBack(t.Context(), f.actor, twice); !errors.Is(err, changelog.ErrChangedSince) || f.now(t)[boat].Label != "Raft" {
		t.Errorf("a second request: %v", err)
	}
	f.must(t, TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Boat"})

	// A new tag is hidden, because photos can have it by now.
	if err := f.do(t, program, TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: subject, Label: "Kite", Description: "in the air"}); err != nil {
		t.Fatal(err)
	}
	entry := latest()
	if entry.Change != `{"name":"Kite","what":"created"}` {
		t.Errorf("the log says %s", entry.Change)
	}
	if err := f.repository.TakeBack(t.Context(), program, entry); err != nil {
		t.Errorf("a new tag: %v", err)
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(f.now(t))), func(node TaxonomyNode) bool {
		return node.Label == "Kite" && node.Deprecated && node.Description == "in the air"
	}) {
		t.Errorf("the new tag is not hidden: %+v", f.now(t))
	}

	// Whoever gives it another name wants to keep it.
	if err := f.do(t, program, TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: subject, Label: "Swan"}); err != nil {
		t.Fatal(err)
	}
	entry = latest()
	for id, node := range f.now(t) {
		if node.Label == "Swan" {
			f.must(t, TaxonomyInput{Operation: TaxonomyRename, NodeID: id, Label: "Goose"})
		}
	}
	kept := f.now(t)
	if err := f.repository.TakeBack(t.Context(), f.actor, entry); !errors.Is(err, changelog.ErrChangedSince) || !maps.Equal(f.now(t), kept) {
		t.Errorf("a new tag with another name was taken back: %v", err)
	}

	// Of two who add the same tag, one has made it.
	for _, first := range []bool{true, false} {
		if id, made, err := f.repository.Create(t.Context(), f.actor, f.libraryID, "subject", "Heron"); err != nil || made != first || f.now(t)[id].Label != "Heron" {
			t.Errorf("a tag for the first time (%t): %q, %t, %v", first, id, made, err)
		}
	}

	if err := f.do(t, program, TaxonomyInput{Operation: TaxonomyRename, NodeID: boat, Label: "Raft"}); err != nil {
		t.Fatal(err)
	}
	entry = latest()
	testsupport.Exec(t, f.pool, `UPDATE carlina.library_memberships SET role = 'contributor' WHERE user_id = $1::uuid`, f.actor.UserID)
	if err := f.repository.TakeBack(t.Context(), f.actor, entry); !errors.Is(err, ErrAccessDenied) {
		t.Errorf("by somebody who may not change tags any more: %v", err)
	}
}
