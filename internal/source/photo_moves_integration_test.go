//go:build integration && linux

package source_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const rawHeader = "IIRO"

func (g *changing) changes() *photochanges.Service {
	service := photochanges.New(g.pool, photolist.New(g.pool), g.moves, nil, slog.New(slog.DiscardHandler))
	service.Files = g.sources
	return service
}

func (g *changing) actor(session identity.Session) photochanges.Actor {
	g.Helper()
	return photochanges.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: "test",
		CSRFHash: g.text(`SELECT csrf_hash FROM carlina.sessions WHERE session_id = $1::uuid`, session.ID)}
}

func (g *changing) changePhotos(ctx context.Context, session identity.Session, change string, photos ...string) (photochanges.Result, error) {
	g.Helper()
	parsed, err := photochanges.Parse([]byte(change))
	if err != nil {
		return photochanges.Result{}, err
	}
	return g.changes().Apply(ctx, g.actor(session), photolist.Which{Photos: photos}, parsed, func(photochanges.Progress) {})
}

// filed changes photos, and wants numbers of those that have changed, stay and went along.
func (g *changing) filed(change string, changed, along int, refused map[string]string, photos ...string) photochanges.Result {
	g.Helper()
	result, err := g.changePhotos(g.Context(), g.session, change, photos...)
	if err != nil {
		g.Fatalf("%s: %v", change, err)
	}
	reasons := map[string]string{}
	for _, refusal := range result.Refused {
		reasons[refusal.ID] = refusal.Reason
	}
	if result.Changed != changed || result.Along == nil || *result.Along != along || !maps.Equal(reasons, refused) || (result.ID != "") != (changed > 0) || result.Undo != nil {
		g.Fatalf("%s: %+v, want %d changed with %d files, and refused %v", change, result, changed, along, refused)
	}
	return result
}

func (g *changing) undoPhotos(change string) (photochanges.Result, error) {
	g.Helper()
	entry, err := changelist.New(g.pool).Find(g.Context(), changelog.Actor{UserID: g.session.User.ID}, change)
	if err != nil {
		return photochanges.Result{}, err
	}
	return g.changes().TakeBack(g.Context(), g.actor(g.session), entry, func(photochanges.Progress) {})
}

func (g *changing) takenBack(change string, changed int) {
	g.Helper()
	if result, err := g.undoPhotos(change); err != nil || result.Changed != changed || result.RefusedTotal != 0 {
		g.Fatalf("take back: %+v, %v, want %d", result, err, changed)
	}
}

func to(folder string) string { return fmt.Sprintf(`{"move":{"to":%q}}`, folder) }

func same(places ...string) map[string]string {
	all := map[string]string{}
	for _, place := range places {
		all[place] = place
	}
	return all
}

func TestPhotosMoveWithWhatBelongsToThem(t *testing.T) {
	inEveryFolder(t, map[string]string{"in/a.jpg": "a", "in/a.jpg.xmp": "a.jpg.xmp", "in/a.xmp": "a.xmp", "in/a.mov": "a.mov", "in/a.json": "a.json",
		"in/b.jpg": "b", "to/B.JPG": "other", "in/c.jpg": "c"}, func(t *testing.T, g *changing) {
		g.write("in/a.orf", rawHeader+"a")
		g.inAnotherLibrary(t, "Other", "/")
		g.work(t)
		files, photos := g.content(), g.filesOf(g.source)
		target, a := g.at("to"), photoOf(g, photos["in/a.jpg"])
		b, c, raw := photoOf(g, photos["in/b.jpg"]), photoOf(g, photos["in/c.jpg"]), photoOf(g, photos["in/a.orf"])

		moved := g.filed(to(target), 2, 4, map[string]string{b: "taken"}, a, b, c)
		places := same("in/b.jpg", "to/B.JPG")
		for _, name := range []string{"a.jpg", "a.orf", "c.jpg"} {
			places["in/"+name] = "to/" + name
		}
		g.samePhotos("moved", photos, places)
		want := maps.Clone(files)
		for _, name := range []string{"a.jpg", "a.orf", "a.jpg.xmp", "a.xmp", "a.mov", "c.jpg"} {
			want["to/"+name] = files["in/"+name]
			delete(want, "in/"+name)
		}
		if got := g.content(); !maps.Equal(got, want) {
			t.Fatalf("the folder has %v, want %v", got, want)
		}
		// Whoever chooses both has nothing that went along but the other files.
		if result := g.filed(to(target), 0, 0, map[string]string{}, a, raw); result.Unchanged != 2 {
			t.Errorf("photos that are there already: %+v", result)
		}
		numbered := g.filed(fmt.Sprintf(`{"move":{"to":%q,"number":true}}`, target), 1, 0, map[string]string{}, b)
		places["in/b.jpg"] = "to/b (2).jpg"
		g.samePhotos("with a number", photos, places)

		g.takenBack(numbered.ID, 1)
		g.takenBack(moved.ID, 2)
		g.samePhotos("back", photos, same("in/a.jpg", "in/a.orf", "in/b.jpg", "in/c.jpg", "to/B.JPG"))
		if got := g.content(); !maps.Equal(got, files) {
			t.Fatalf("the folder has %v, want %v", got, files)
		}
		if _, err := g.undoPhotos(moved.ID); !errors.Is(err, changelog.ErrChangedSince) {
			t.Errorf("take back twice: %v", err)
		}
		g.filed(to(target), 2, 3, map[string]string{}, a, raw)
	})
}

func TestAPhotoGetsAnotherName(t *testing.T) {
	inEveryFolder(t, map[string]string{"a.jpg": "a", "a.jpg.xmp": "a.jpg.xmp", "a.xmp": "a.xmp", "b.jpg": "b", "Ce\u0301.jpg": "c"}, func(t *testing.T, g *changing) {
		photos := g.filesOf(g.source)
		a, b, c := photoOf(g, photos["a.jpg"]), photoOf(g, photos["b.jpg"]), photoOf(g, photos["Ce\u0301.jpg"])
		beach := g.filed(`{"rename":{"name":"beach"}}`, 1, 2, map[string]string{}, a)
		g.wantFiles(map[string]string{"beach.jpg": "a", "beach.jpg.xmp": "a.jpg.xmp", "beach.xmp": "a.xmp", "b.jpg": "b", "Ce\u0301.jpg": "c"})
		places := map[string]string{"a.jpg": "beach.jpg", "b.jpg": "b.jpg", "Ce\u0301.jpg": "Ce\u0301.jpg"}
		g.samePhotos("renamed", photos, places)
		upper := g.filed(`{"rename":{"name":"Beach"}}`, 1, 2, map[string]string{}, a)
		g.filed(`{"rename":{"name":"Cé"}}`, 1, 0, map[string]string{}, c)
		places["a.jpg"], places["Ce\u0301.jpg"] = "Beach.jpg", "Cé.jpg"
		g.samePhotos("with other letters", photos, places)
		g.filed(`{"rename":{"name":"BEACH"}}`, 0, 0, map[string]string{b: "taken"}, b)
		if result := g.filed(`{"rename":{"name":"Beach"}}`, 0, 0, map[string]string{}, a); result.Unchanged != 1 {
			t.Errorf("the name that it has: %+v", result)
		}
		if _, err := g.undoPhotos(beach.ID); !errors.Is(err, changelog.ErrChangedSince) {
			t.Errorf("take back the change before the last one: %v", err)
		}
		g.takenBack(upper.ID, 1)
		g.takenBack(beach.ID, 1)
		places["a.jpg"] = "a.jpg"
		g.samePhotos("back", photos, places)

		for _, name := range []string{"", "a/b", "..", " a", "a\u0000"} {
			if _, err := g.changePhotos(t.Context(), g.session, fmt.Sprintf(`{"rename":{"name":%q}}`, name), a); !errors.As(err, new(photolist.InputError)) {
				t.Errorf("the name %q: %v", name, err)
			}
		}
		if _, err := g.changePhotos(t.Context(), g.session, `{"rename":{"name":"both"}}`, a, b); !errors.As(err, new(photolist.InputError)) {
			t.Errorf("one name for two photos: %v", err)
		}
	})
}

func TestPhotosThatStayWhereTheyAre(t *testing.T) {
	g := newChanging(t)
	for index, name := range []string{"in/a.jpg", "in/edited.jpg", "in/gone.jpg", "in/leaving.jpg", "to/x.jpg", "hidden/y.jpg", "cloud:z.jpg"} {
		g.save(t, name, name, index)
	}
	other := g.inAnotherLibrary(t, "Other", "/to")
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{Name: "Rules", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/hidden"}}}}, "test")
	if err == nil {
		_, err = g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	g.work(t)
	files := g.filesOf(g.source)
	photo := func(name string) string { return photoOf(g, files[name]) }
	before := g.content()

	g.save(t, "in/edited.jpg", "edited a moment ago", 99)
	before["in/edited.jpg"] = jpegHeader + "edited a moment ago"
	if err := os.Remove(filepath.Join(g.folder, "in/gone.jpg")); err != nil {
		t.Fatal(err)
	}
	delete(before, "in/gone.jpg")
	g.begin(photo("in/leaving.jpg"), sourcemutation.Trash)
	cloud := g.text(`SELECT asset_id::text FROM carlina.source_assets JOIN carlina.source_objects AS file USING (source_object_id) WHERE file.source_binding_id = $1::uuid`, g.nextcloud)

	g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 hour'`)
	g.filed(to(g.at("to")), 0, 0, map[string]string{photo("in/edited.jpg"): "changed", photo("in/gone.jpg"): "changed", photo("in/leaving.jpg"): "gone",
		cloud: "other_drive", g.library: "gone"}, photo("in/edited.jpg"), photo("in/gone.jpg"), photo("in/leaving.jpg"), cloud, g.library)
	if soon := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE next_scan_at <= clock_timestamp()`); soon != 1 {
		t.Errorf("%d sources are looked at because a file is not as expected, want 1", soon)
	}
	g.filed(to(g.at("hidden")), 0, 0, map[string]string{photo("in/a.jpg"): "left_out"}, photo("in/a.jpg"))
	g.filed(to(g.nextcloudFolder()), 0, 0, map[string]string{photo("in/a.jpg"): "other_drive"}, photo("in/a.jpg"))
	for name, test := range map[string]struct {
		session identity.Session
		want    string
	}{"somebody who looks": {g.person(t, "guest", "user", "viewer"), "not_allowed"}, "somebody else": {g.person(t, "stranger", "admin", ""), "gone"}} {
		result, err := g.changePhotos(t.Context(), test.session, `{"rename":{"name":"new"}}`, photo("in/a.jpg"))
		if err != nil || len(result.Refused) != 1 || result.Refused[0].Reason != test.want {
			t.Errorf("%s renames a photo: %+v, %v, want %s", name, result, err, test.want)
		}
	}
	theirs := g.text(`SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid`, other)
	for name, test := range map[string]struct {
		folder  string
		session identity.Session
		want    string
	}{
		"a folder that is gone":          {g.library, g.session, "gone"},
		"a folder that may only be read": {theirs, g.session, "forbidden"},
		"somebody who looks":             {g.at("to"), g.person(t, "guest2", "user", "viewer"), "forbidden"},
		"somebody else":                  {g.at("to"), g.person(t, "stranger2", "admin", ""), "gone"},
	} {
		_, err := g.changePhotos(t.Context(), test.session, to(test.folder), photo("in/a.jpg"))
		got := map[bool]string{errors.Is(err, photolist.ErrNotFound): "gone", errors.Is(err, albums.ErrNotAllowed): "forbidden"}[true]
		if got != test.want {
			t.Errorf("%s: %v, want %s", name, err, test.want)
		}
	}
	if got := g.content(); !maps.Equal(got, before) {
		t.Fatalf("the folder has %v, want %v", got, before)
	}
}

// Somebody who only adds photos moves their own, if all that belongs together is theirs.
func TestSomebodyMovesTheirOwnPhotos(t *testing.T) {
	g := newUploading(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.save(t, "to/b.jpg", "b", 1)
	g.write("in/pair.orf", rawHeader)
	g.work(t)
	g.mustUpload("/in", "mine.jpg", "mine", "mine")
	g.mustUpload("/in", "pair.jpg", "pair", "pair")
	g.work(t)
	before := g.filesOf(g.source)
	for name, want := range map[string]string{"in/a.jpg": "not_yours", "in/pair.jpg": "not_yours", "in/mine.jpg": ""} {
		photo := photoOf(g.changing, before[name])
		if details, err := photolist.New(g.pool).Details(t.Context(), g.person.User.ID, photo); err != nil || details.May.Files != (name != "in/a.jpg") {
			t.Errorf("%s: %+v, %v", name, details.May, err)
		}
		result, err := g.changePhotos(t.Context(), g.person, to(g.at("to")), photo)
		got := ""
		if len(result.Refused) > 0 {
			got = result.Refused[0].Reason
		}
		if err != nil || got != want || (result.Changed == 1) != (want == "") {
			t.Errorf("%s: %+v, %v, want %q", name, result, err, want)
		}
	}
	places := same("in/a.jpg", "to/b.jpg", "in/pair.orf", "in/pair.jpg")
	places["in/mine.jpg"] = "to/mine.jpg"
	g.samePhotos("one has moved", before, places)
}

func (g *changing) nextcloudFolder() string {
	return g.text(`SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, g.nextcloud)
}

// Either everything that belongs to a photo has moved, or nothing. The new name of one
// part is free at first, and then somebody takes it.
func TestAPhotoMovesAsAWhole(t *testing.T) {
	inEveryFolder(t, map[string]string{"in/a.jpg": "a", "in/a.jpg.xmp": "written", "in/a.xmp": "also written", "in/b.jpg": "b", "to/c.jpg": "c"}, func(t *testing.T, g *changing) {
		photos, files := g.filesOf(g.source), g.content()
		a, b := photoOf(g, photos["in/a.jpg"]), photoOf(g, photos["in/b.jpg"])
		g.before("INSERT INTO carlina.file_moves", func() { g.write("to/a.xmp", "somebody else") })
		g.filed(to(g.at("to")), 1, 0, map[string]string{a: "taken"}, a, b)
		files["to/a.xmp"], files["to/b.jpg"] = "somebody else", files["in/b.jpg"]
		delete(files, "in/b.jpg")
		if got := g.content(); !maps.Equal(got, files) {
			t.Fatalf("the folder has %v, want %v", got, files)
		}
		g.samePhotos("one has moved", photos, map[string]string{"in/a.jpg": "in/a.jpg", "in/b.jpg": "to/b.jpg", "to/c.jpg": "to/c.jpg"})
	})
}

// Whoever moves a photo dies after any of its files. The next scan finds out, and all
// files are in the new place or in the old one.
func TestAPhotoMoveThatStopsInTheMiddle(t *testing.T) {
	inEveryFolder(t, map[string]string{"in/a.jpg": "a", "in/a.jpg.xmp": "written", "in/a.xmp": "also written", "to/c.jpg": "c"}, func(t *testing.T, g *changing) {
		photos, files := g.filesOf(g.source), g.content()
		photo, target := photoOf(g, photos["in/a.jpg"]), g.at("to")
		parts := []string{"a.jpg", "a.jpg.xmp", "a.xmp"}
		for moved := range 4 {
			ctx, stop := context.WithCancel(t.Context())
			g.before("UPDATE carlina.file_moves SET done_at", func() {
				stop()
				for _, part := range parts[moved:] {
					g.rename("to/"+part, "in/"+part) // as if it had not come that far
				}
			})
			if result, err := g.changePhotos(ctx, g.session, to(target), photo); err == nil {
				t.Fatalf("it did not stop: %+v", result)
			}
			g.exec(t, `UPDATE carlina.file_moves SET until = clock_timestamp() - interval '1 second' WHERE done_at IS NULL`)
			g.scan(t)
			if moved < 3 {
				if got := g.content(); !maps.Equal(got, files) {
					t.Fatalf("after %d files the folder has %v, want %v", moved, got, files)
				}
				g.samePhotos(fmt.Sprintf("after %d files", moved), photos, same("in/a.jpg", "to/c.jpg"))
			}
		}
		g.samePhotos("after all files", photos, map[string]string{"in/a.jpg": "to/a.jpg", "to/c.jpg": "to/c.jpg"})
		log, err := changelist.New(g.pool).Files(t.Context(), changelog.Actor{UserID: g.session.User.ID}, "")
		if err != nil || len(log.Changes) != 1 || log.Changes[0].Photos != 1 || log.Changes[0].Names[target] != "to" {
			t.Fatalf("the log has %+v, %v", log, err)
		}
		g.takenBack(log.Changes[0].ID, 1)
		g.samePhotos("back", photos, same("in/a.jpg", "to/c.jpg"))
	})
}

// A drive that knows only names takes the next file with a name for the one that had it
// before. So somebody can save another photo in the old place at once.
func TestAnotherFileTakesTheOldPlace(t *testing.T) {
	for name, move := range map[string]func(g *changing, photo string){
		"of a folder": func(g *changing, _ string) { g.made(g.changeFolder(g.at("in"), "out", "")) },
		"of a photo": func(g *changing, photo string) {
			g.filed(to(g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "out", "test")).Folder), 1, 0, map[string]string{}, photo)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "in/a.jpg", "a", 0)
			g.onlyNames("in/a.jpg")
			g.work(t)
			before := g.filesOf(g.source)["in/a.jpg"]
			move(g, photoOf(g, before))
			g.save(t, "in/a.jpg", "another", 1)
			g.onlyNames("in/a.jpg")
			g.work(t)
			if now := g.filesOf(g.source); len(now) != 2 || now["out/a.jpg"] != before {
				t.Errorf("the photos are %v, and %s has moved", now, before)
			}
			g.wantPhotos(t, map[string]string{"out/a.jpg": "a", "in/a.jpg": "another"})
		})
	}
}

// A photo is where it is to go when the gallery looks, and has left when it writes that
// down. So the gallery looks again.
func TestAPhotoLeavesTheFolderMeanwhile(t *testing.T) {
	g := newChanging(t)
	g.fill(map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})
	g.work(t)
	photo, in, target := g.photo("to/b.jpg"), g.at("in"), g.at("to")
	g.before("same_files($1::uuid)) ORDER BY source_binding_id FOR UPDATE", func() {
		g.filed(to(in), 1, 0, map[string]string{}, photo)
	})
	g.filed(to(target), 1, 0, map[string]string{}, photo)
	g.wantFiles(map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})
}

func TestManyPhotosMove(t *testing.T) {
	g := newChanging(t)
	const pairs = 80
	var chosen []string
	for number := range pairs {
		g.save(t, fmt.Sprintf("in/%d/%03d.jpg", number%2, number), "photo", number)
		g.write(fmt.Sprintf("in/%d/%03d.orf", number%2, number), rawHeader)
	}
	g.save(t, "to/007.jpg", "in the way", 0)
	g.work(t)
	photos := g.filesOf(g.source)
	places := same("to/007.jpg")
	for place, file := range photos {
		if place == "to/007.jpg" {
			continue
		}
		chosen = append(chosen, photoOf(g, file))
		if places[place] = "to/" + filepath.Base(place); strings.HasPrefix(filepath.Base(place), "007.") {
			places[place] = "to/007 (2)" + filepath.Ext(place)
		}
	}
	slices.Sort(chosen)
	started := time.Now()
	moved := g.filed(fmt.Sprintf(`{"move":{"to":%q,"number":true}}`, g.at("to")), 2*pairs, 0, map[string]string{}, chosen...)
	t.Logf("%d files have moved in %v", 2*pairs, time.Since(started))
	g.samePhotos("moved", photos, places)

	// One has moved on since. The others go back, also into a folder that is gone.
	on := photoOf(g, photos["in/1/001.jpg"])
	g.filed(`{"rename":{"name":"mine"}}`, 1, 1, map[string]string{}, on)
	if _, err := g.trashFolder(g.at("in"), 0, 0); err != nil {
		t.Fatal(err)
	}
	started = time.Now()
	result, err := g.undoPhotos(moved.ID)
	if err != nil || result.Changed != 2*pairs-2 || result.RefusedTotal != 2 || result.Refused[0].Reason != "changed_since" {
		t.Fatalf("take back: %+v, %v", result, err)
	}
	t.Logf("%d files are back in %v", 2*pairs-2, time.Since(started))
	places = same(slices.Collect(maps.Keys(photos))...)
	places["in/1/001.jpg"], places["in/1/001.orf"] = "to/mine.jpg", "to/mine.orf"
	g.samePhotos("back", photos, places)
}

// filing gives a photo another folder, as in "to in", or changes it as the JSON says.
func filing(change string) func(context.Context, *changing, string) error {
	return func(ctx context.Context, g *changing, photo string) error {
		asked := change
		if folder, found := strings.CutPrefix(change, "to "); found {
			asked = to(g.at(folder))
		}
		result, err := g.changePhotos(ctx, g.session, asked, photo)
		if err == nil && result.Changed != 1 {
			err = fmt.Errorf("it stays: %+v", result)
		}
		return err
	}
}

func TestAPhotoMovesDuringAScan(t *testing.T) {
	moveDuringAScan(t, map[string]string{"in/a.jpg": "a", "in/a.xmp": "written", "to/c.jpg": "c"}, []moveStep{
		{"move", "to/a.jpg", filing("to to")},
		{"rename", "to/b.jpg", filing(`{"rename":{"name":"b"}}`)},
		{"with a capital letter", "to/B.jpg", filing(`{"rename":{"name":"B"}}`)},
		{"the old name", "to/a.jpg", filing(`{"rename":{"name":"a"}}`)},
		{"move back", "in/a.jpg", filing("to in")},
	}, func(g *changing) string { return photoOf(g, g.filesOf(g.source)["in/a.jpg"]) },
		func(place string) map[string]string {
			return map[string]string{"to/c.jpg": "to/c.jpg", "in/a.jpg": place}
		})
}

func TestTheLogForgetsTheNamesOfARemovedFolder(t *testing.T) {
	g := newChanging(t)
	g.fill(map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})
	g.work(t)
	target := g.at("to")
	g.filed(to(target), 1, 0, map[string]string{}, g.photo("in/a.jpg"))
	name := func() string {
		t.Helper()
		log, err := changelist.New(g.pool).Files(t.Context(), changelog.Actor{UserID: g.session.User.ID}, "")
		if err != nil || len(log.Changes) != 1 {
			t.Fatalf("the log has %+v, %v", log, err)
		}
		return log.Changes[0].Names[target]
	}
	if name() != "to" {
		t.Errorf("the folder has the name %q", name())
	}
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	if name() != "" {
		t.Errorf("a folder that is not in the library any more has the name %q", name())
	}
}
