//go:build integration && linux

package source_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// at gives the ID of the folder at a place.
func (g *changing) at(place string) string {
	g.Helper()
	return g.text(`SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path = $2`, g.source, g.path(place))
}

func (g *changing) made(change source.FolderChange, err error) source.FolderChange {
	g.Helper()
	if err != nil || change.Folder == "" || change.Change == "" {
		g.Fatalf("change a folder: %+v, %v", change, err)
	}
	return change
}

func (g *changing) changeFolder(folder, name, above string) (source.FolderChange, error) {
	return g.sources.ChangeFolder(g.Context(), g.session, folder, name, above, "test")
}

func (g *changing) trashFolder(folder string, photos, others int) (source.TrashedFolder, error) {
	return g.sources.TrashFolder(g.Context(), g.session, folder, source.Confirmed{Photos: &photos, OtherFiles: &others}, "test")
}

func (g *changing) undo(change string) error {
	g.Helper()
	entry, err := changelist.New(g.pool).Find(g.Context(), changelog.Actor{UserID: g.session.User.ID}, change)
	if err != nil {
		return err
	}
	return g.sources.TakeBackFolder(g.Context(), g.session, entry, "test")
}

// whenMoved lets something happen when the next move is over on the disk, and nobody has
// stored that yet.
func (g *changing) whenMoved(happens func()) {
	const lock = "same_files($1::uuid)) ORDER BY source_binding_id FOR UPDATE" // once to begin, and once to end
	g.before(lock, func() { g.before(lock, happens) })
}

// reason is what people get to see of a refusal.
func reason(err error) string {
	var refused *source.FolderRefused
	var problem *source.CannotChange
	switch {
	case err == nil:
		return "done"
	case errors.As(err, &refused):
		return refused.Reason
	case errors.As(err, &problem):
		return "folder_" + problem.Reason
	case errors.Is(err, changelog.ErrChangedSince):
		return "changed_since"
	case errors.Is(err, source.ErrForbidden):
		return "forbidden"
	case errors.Is(err, source.ErrNotFound):
		return "gone"
	case errors.Is(err, source.ErrInvalidInput):
		return "invalid"
	}
	return err.Error()
}

func (g *changing) wantReason(what string, err error, want string) {
	g.Helper()
	if got := reason(err); got != want {
		g.Errorf("%s: %s, want %s", what, got, want)
	}
}

func (g *changing) imports() int {
	return number(g.T, g.gallery, `SELECT count(*) FROM carlina.jobs WHERE kind = 'source.materialize'`)
}

// filesOf are the files that a source has, by their places as in content, with their IDs.
func (g *changing) filesOf(sourceID string) map[string]string {
	g.Helper()
	files := map[string]string{}
	for line := range strings.Lines(g.text(`
		SELECT COALESCE(string_agg(ltrim(CASE WHEN external_id LIKE 'fileid:%' THEN substr(path, length($2) + 1) ELSE path END, '/') || '=' || source_object_id, E'\n'), '')
		FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active' AND absent_since IS NULL`, sourceID, cloudFolder)) {
		place, id, _ := strings.Cut(strings.TrimSpace(line), "=")
		files[place] = id
	}
	return files
}

// samePhotos compares the files with those from before, by their new places, first at
// once and then after a scan. None of them is imported again.
func (g *changing) samePhotos(when string, before map[string]string, places map[string]string) {
	g.Helper()
	imports := g.imports()
	g.wantPlaces(when+", at once", before, places)
	g.work(g.T)
	g.wantPlaces(when+", after a scan", before, places)
	if left := number(g.T, g.gallery, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active' AND folder_id IS NULL`, g.source); left != 0 {
		g.Errorf("%s: %d photos are in no folder", when, left)
	}
	if now := g.imports(); now != imports {
		g.Errorf("%s: %d photos were imported again", when, now-imports)
	}
}

// wantPlaces is the part of samePhotos that looks at this moment only.
func (g *changing) wantPlaces(when string, before map[string]string, places map[string]string) {
	g.Helper()
	want := map[string]string{}
	for old, now := range places {
		want[now] = before[old]
	}
	if got := g.filesOf(g.source); !maps.Equal(got, want) {
		g.Fatalf("%s: the photos are %v, want %v", when, got, want)
	}
	// The page of a folder shows the photos that have its ID. A folder that no scan has seen
	// yet has none.
	if elsewhere := g.text(`
		SELECT COALESCE(string_agg(file.path || ' in ' || folder.path, ', '), '')
		FROM carlina.source_objects AS file JOIN carlina.source_folders AS folder USING (folder_id)
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active'
		  AND file.path <> rtrim(folder.path, '/') || '/' || file.name`, g.source); elsewhere != "" {
		g.Fatalf("%s: a photo is %s", when, elsewhere)
	}
}

// fill saves files with some content. Those that are JPEGs get their header.
func (g *changing) fill(files map[string]string) {
	g.Helper()
	for index, name := range slices.Sorted(maps.Keys(files)) {
		if strings.HasSuffix(name, ".jpg") {
			g.save(g.T, name, files[name], index)
		} else {
			g.write(name, files[name])
		}
	}
}

// inEveryFolder runs a test on a disk that knows its files, on one that knows only names,
// and in Nextcloud.
func inEveryFolder(t *testing.T, files map[string]string, test func(t *testing.T, g *changing)) {
	for _, kind := range []string{"a disk", "only names", "Nextcloud"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := newChanging(t)
			if kind == "Nextcloud" {
				g.source = g.nextcloud
			}
			g.fill(files)
			if kind == "only names" {
				g.onlyNames(slices.Collect(maps.Keys(files))...)
			}
			g.work(t)
			test(t, g)
		})
	}
}

func TestAFolderIsMadeAndGoesAgain(t *testing.T) {
	g := newChanging(t)
	g.save(t, "2024/a.jpg", "a", 0)
	g.work(t)
	top := g.at("")
	make := func(name string) (source.FolderChange, error) {
		return g.sources.MakeFolder(t.Context(), g.session, top, name, "test")
	}
	beach := g.made(make("Beach"))
	if info, err := os.Stat(filepath.Join(g.folder, "Beach")); err != nil || !info.IsDir() {
		t.Fatalf("the folder is not there: %v", err)
	}
	g.scan(t)
	if g.at("Beach") != beach.Folder {
		t.Error("a scan takes the new folder for another one")
	}
	for name, want := range map[string]string{"Beach": "name_taken", "beach": "name_taken", "2024": "name_taken", "": "invalid", "a/b": "invalid", "..": "invalid",
		".carlina-trash": "invalid", "a\nb": "invalid", " a": "invalid", strings.Repeat("a", 300): "invalid", "x.part": "invalid"} {
		_, err := make(name)
		g.wantReason("make "+name, err, want)
	}

	// Somebody puts something there, and takes it away again.
	note := filepath.Join(g.folder, "Beach", "notes.txt")
	if err := os.WriteFile(note, []byte("sunny"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.wantReason("take back a folder with something in it", g.undo(beach.Change), "changed_since")
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	g.wantReason("take back an empty folder", g.undo(beach.Change), "done")
	if _, err := os.Stat(filepath.Join(g.folder, "Beach")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
	g.wantReason("take it back twice", g.undo(beach.Change), "changed_since")

	// Nobody else may do that.
	for name, test := range map[string]struct {
		session identity.Session
		want    string
	}{
		"somebody who only adds photos": {g.person(t, "helper", "user", "contributor"), "forbidden"},
		"somebody who only looks":       {g.person(t, "guest", "user", "viewer"), "forbidden"},
		"somebody else":                 {g.person(t, "stranger", "admin", ""), "gone"},
	} {
		_, err := g.sources.MakeFolder(t.Context(), test.session, top, "Theirs", "test")
		g.wantReason(name, err, test.want)
		_, err = g.sources.ChangeFolder(t.Context(), test.session, g.at("2024"), "Theirs", "", "test")
		g.wantReason(name, err, test.want)
		_, err = g.sources.TrashFolder(t.Context(), test.session, g.at("2024"), source.Confirmed{}, "test")
		g.wantReason(name, err, test.want)
	}
	g.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE`)
	_, err := make("Late")
	g.wantReason("a folder that may only be read", err, "forbidden")
	g.wantFiles(map[string]string{"2024/a.jpg": "a"})
}

func TestPhotosGoWithTheirFolder(t *testing.T) {
	inEveryFolder(t, map[string]string{"2024/Italy/a.jpg": "a", "2024/Italy/deep/b.jpg": "b", "2024/c.jpg": "c", "d.jpg": "d", "2024/Italy/notes.txt": "n"}, func(t *testing.T, g *changing) {
		// One more library has everything, and one the year.
		all, year := g.inAnotherLibrary(t, "All", "/"), g.inAnotherLibrary(t, "Year", "/2024")
		g.work(t)
		photos, inAll, inYear, italy := g.filesOf(g.source), g.filesOf(all), g.filesOf(year), g.at("2024/Italy")

		renamed := g.made(g.changeFolder(italy, "Rome", ""))
		places := map[string]string{"2024/Italy/a.jpg": "2024/Rome/a.jpg", "2024/Italy/deep/b.jpg": "2024/Rome/deep/b.jpg", "2024/c.jpg": "2024/c.jpg", "d.jpg": "d.jpg"}
		g.wantFiles(map[string]string{"2024/Rome/a.jpg": "a", "2024/Rome/deep/b.jpg": "b", "2024/c.jpg": "c", "d.jpg": "d", "2024/Rome/notes.txt": "n"})
		g.samePhotos("renamed", photos, places)
		if g.at("2024/Rome") != italy {
			t.Error("the folder is another one")
		}
		if now := g.filesOf(all); now["2024/Rome/a.jpg"] != inAll["2024/Italy/a.jpg"] || now["2024/Rome/deep/b.jpg"] != inAll["2024/Italy/deep/b.jpg"] {
			t.Errorf("another library with the folder has %v, before %v", now, inAll)
		}
		if now := g.filesOf(year); now["2024/Rome/a.jpg"] != inYear["2024/Italy/a.jpg"] {
			t.Errorf("a library with the folder above has %v, before %v", now, inYear)
		}

		moved := g.made(g.changeFolder(italy, "Roma", g.at("")))
		places["2024/Italy/a.jpg"], places["2024/Italy/deep/b.jpg"] = "Roma/a.jpg", "Roma/deep/b.jpg"
		g.samePhotos("moved", photos, places)
		if now := g.filesOf(all); now["Roma/a.jpg"] != inAll["2024/Italy/a.jpg"] {
			t.Errorf("another library with the folder has %v, before %v", now, inAll)
		}
		if now := g.filesOf(year); len(now) != 1 {
			t.Errorf("a library that the folder has left has %v", now)
		}
		if change, err := g.changeFolder(italy, "Roma", ""); err != nil || change.Change != "" {
			t.Errorf("a name that it has already: %+v, %v", change, err)
		}

		g.wantReason("take back the first change", g.undo(renamed.Change), "changed_since")
		g.wantReason("take back the last change", g.undo(moved.Change), "done")
		g.work(t) // so that a library which it had left finds it, also by its name alone
		g.wantReason("take back the first change now", g.undo(renamed.Change), "done")
		g.samePhotos("taken back", photos, map[string]string{"2024/Italy/a.jpg": "2024/Italy/a.jpg", "2024/Italy/deep/b.jpg": "2024/Italy/deep/b.jpg", "2024/c.jpg": "2024/c.jpg", "d.jpg": "d.jpg"})
		if now := g.filesOf(all); !maps.Equal(now, inAll) {
			t.Errorf("another library has %v, before %v", now, inAll)
		}
		if now := g.filesOf(year); !maps.Equal(now, inYear) {
			t.Errorf("a library to which the folder has come back has %v, before %v", now, inYear)
		}
	})
}

func TestAFolderThatStaysWhereItIs(t *testing.T) {
	g := newUploading(t)
	for _, name := range []string{"2024/Italy/a.jpg", "2024/Rome/b.jpg", "2024/Spain/hidden/c.jpg", "2025/d.jpg", "Club/e.jpg"} {
		g.save(t, name, name, 0)
	}
	g.inAnotherLibrary(t, "Club", "/Club")
	other := g.inAnotherLibrary(t, "Other", "/2025")
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{Name: "Rules", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/2024/Spain/hidden"}}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.exec(t, `UPDATE carlina.source_bindings SET may_change = TRUE WHERE source_binding_id = $1::uuid`, other)
	theirs := g.text(`SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, other)
	files, photos := g.content(), g.filesOf(g.source)

	italy := g.at("2024/Italy")
	for name, test := range map[string]struct{ folder, name, above, want string }{
		"a name that is taken":                     {italy, "Rome", "", "name_taken"},
		"a name that is almost taken":              {italy, "rOme", "", "name_taken"},
		"no name":                                  {italy, "..", "", "invalid"},
		"the chosen folder":                        {g.at(""), "Photos", "", "chosen_folder"},
		"the folder of another library":            {g.at("Club"), "Friends", "", "used_elsewhere"},
		"a folder into itself":                     {g.at("2024"), "", italy, "inside_itself"},
		"a folder into one of another library":     {italy, "", theirs, "other_drive"},
		"a folder with something that is left out": {g.at("2024/Spain"), "Portugal", "", "left_out"},
		"a folder that is gone":                    {g.server, "New", "", "gone"},
		"into a folder that is gone":               {italy, "", g.server, "gone"},
	} {
		_, err := g.changeFolder(test.folder, test.name, test.above)
		g.wantReason(name, err, test.want)
	}
	for name, folder := range map[string]string{"chosen_folder": g.at(""), "used_elsewhere": g.at("Club")} {
		_, err := g.trashFolder(folder, len(photos), 0)
		if name == "used_elsewhere" {
			_, err = g.trashFolder(folder, 1, 0)
		}
		g.wantReason("delete it", err, name)
	}

	// A photo of the folder is on its way to the trash.
	g.begin(g.photo("2024/Italy/a.jpg"), sourcemutation.Trash)
	_, err = g.changeFolder(italy, "Italia", "")
	g.wantReason("rename a folder with a photo on its way", err, "busy")
	_, err = g.changeFolder(g.at("2024"), "2023", "")
	g.wantReason("rename a folder above it", err, "busy")
	g.moveAll()
	g.move(g.text(`SELECT asset_id::text FROM carlina.source_assets JOIN carlina.source_objects USING (source_object_id) WHERE mutation_state = 'trashed'`), sourcemutation.Restore)

	// A file arrives in it.
	g.named = func() error {
		_, err := g.changeFolder(italy, "Italia", "")
		g.wantReason("rename a folder into which a file comes", err, "busy")
		return nil
	}
	g.mustUpload("/2024/Italy", "new.jpg", "new", "new")
	files["2024/Italy/new.jpg"], g.named = jpegHeader+"new", nil
	if got := g.content(); !maps.Equal(got, files) {
		t.Errorf("the folder has %v, want %v", got, files)
	}
	g.work(t)
	g.made(g.changeFolder(italy, "Italia", ""))
}

// Somebody moves a folder while somebody else sends a file. The upload ends without a
// file in the old place, in the new one or in the trash.
func TestAFolderMovesDuringAnUpload(t *testing.T) {
	for _, what := range []string{"moves", "goes to the trash"} {
		t.Run(what, func(t *testing.T) {
			g := newUploading(t)
			g.save(t, "in/a.jpg", "a", 0)
			g.work(t)
			folder := g.at("in")
			// More than what the gallery looks at before it writes anything.
			content := strings.Repeat("late", 2000)
			request := g.request("/in", "late.jpg", "late", content)
			request.MaximumBytes = request.ContentLength
			if _, err := g.uploads.Create(t.Context(), g.person, request,
				io.MultiReader(strings.NewReader(jpegHeader+content), readerFunc(func() {
					if what == "moves" {
						g.made(g.changeFolder(folder, "out", ""))
					} else if _, err := g.trashFolder(folder, 1, 1); err != nil {
						t.Error(err) // the other file is the part of the upload
					}
				}))); !errors.Is(err, upload.ErrConflict) {
				t.Errorf("the upload = %v", err)
			}
			want := map[string]string{"out/a.jpg": "a"}
			if what != "moves" {
				want = map[string]string{trash + "in/a.jpg": "a"}
			}
			g.wantFiles(want)
		})
	}
}

func TestAFolderGoesToTheTrashAndBack(t *testing.T) {
	inEveryFolder(t, map[string]string{"in/a.jpg": "a", "in/deep/b.jpg": "b", "in/deep/list.txt": "l", "in/.hidden": "h", "c.jpg": "c"}, func(t *testing.T, g *changing) {
		other := g.inAnotherLibrary(t, "Other", "/")
		g.work(t)
		folder, photos, theirs := g.at("in"), g.filesOf(g.source), g.filesOf(other)
		all := g.content()

		// Nobody hears about a file for the first time when it is gone.
		for name, confirmed := range map[string]func() error{
			"nothing": func() error {
				_, err := g.sources.TrashFolder(t.Context(), g.session, folder, source.Confirmed{}, "test")
				return err
			},
			"less photos": func() error { _, err := g.trashFolder(folder, 1, 2); return err },
			"less files":  func() error { _, err := g.trashFolder(folder, 2, 0); return err },
		} {
			var refused *source.FolderRefused
			if err := confirmed(); !errors.As(err, &refused) || refused.Reason != source.FolderNotConfirmed || refused.Contents != (source.FolderContents{Photos: 2, OtherFiles: 2, Folders: 1}) {
				t.Errorf("somebody has confirmed %s: %v, %+v", name, err, refused)
			}
		}
		// Somebody saves something in there at the last moment.
		g.before("INSERT INTO carlina.file_moves", func() { g.write("in/late.txt", "late") })
		var refused *source.FolderRefused
		if _, err := g.trashFolder(folder, 2, 2); !errors.As(err, &refused) || refused.Contents.OtherFiles != 3 {
			t.Errorf("a folder with one more file: %v, %+v", err, refused)
		}
		g.remove("in/late.txt")
		g.samePhotos("still here", photos, map[string]string{"in/a.jpg": "in/a.jpg", "in/deep/b.jpg": "in/deep/b.jpg", "c.jpg": "c.jpg"})
		if got := g.content(); !maps.Equal(got, all) {
			t.Fatalf("the folder has %v, want %v", got, all)
		}

		trashed, err := g.trashFolder(folder, 2, 2)
		if err != nil || trashed.Photos != 2 || trashed.OtherFiles != 2 {
			t.Fatalf("delete a folder: %+v, %v", trashed, err)
		}
		g.wantState(photoOf(g, photos["in/a.jpg"]), "trashed completed")
		g.wantFiles(map[string]string{trash + "in/a.jpg": "a", trash + "in/deep/b.jpg": "b", trash + "in/deep/list.txt": "l", trash + "in/.hidden": "h", "c.jpg": "c"})
		g.samePhotos("in the trash", photos, map[string]string{"c.jpg": "c.jpg"})
		if now := g.filesOf(other); len(now) != 1 {
			t.Errorf("another library still has %v", now)
		}
		_, err = g.changeFolder(folder, "out", "")
		g.wantReason("rename a folder in the trash", err, "gone")

		// Its name is free again, until it comes back.
		again := g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "in", "test"))
		g.wantReason("take back with another folder in the place", g.undo(trashed.Change), "changed_since")
		g.wantReason("take back the other folder", g.undo(again.Change), "done")
		imports := g.imports()
		g.wantReason("take back", g.undo(trashed.Change), "done")
		g.samePhotos("back", photos, map[string]string{"in/a.jpg": "in/a.jpg", "in/deep/b.jpg": "in/deep/b.jpg", "c.jpg": "c.jpg"})
		if got := g.content(); !maps.Equal(got, all) {
			t.Errorf("the folder has %v, want %v", got, all)
		}
		if g.at("in") != folder {
			t.Error("the folder is another one")
		}
		if now := g.filesOf(other); !maps.Equal(now, theirs) {
			t.Errorf("another library has %v, before %v", now, theirs)
		}
		if now := g.imports(); now != imports {
			t.Errorf("%d photos were imported again", now-imports)
		}
		g.wantReason("take back twice", g.undo(trashed.Change), "changed_since")
	})
}

func photoOf(g *changing, file string) string {
	return g.text(`SELECT asset_id::text FROM carlina.source_assets WHERE source_object_id = $1::uuid`, file)
}

func TestUndoneWhenOtherThingsHaveChanged(t *testing.T) {
	inEveryFolder(t, map[string]string{"2024/Italy/a.jpg": "a", "2024/Italy/b.jpg": "b", "Trips/c.jpg": "c"}, func(t *testing.T, g *changing) {
		photos := g.filesOf(g.source)
		italy, trips := g.at("2024/Italy"), g.at("Trips")

		// The folder where it was is gone by now.
		moved := g.made(g.changeFolder(italy, "", trips))
		year, err := g.trashFolder(g.at("2024"), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.wantReason("take back a move from a folder that is gone", g.undo(moved.Change), "done")
		want := map[string]string{"2024/Italy/a.jpg": "2024/Italy/a.jpg", "2024/Italy/b.jpg": "2024/Italy/b.jpg", "Trips/c.jpg": "Trips/c.jpg"}
		g.samePhotos("back in a folder that was gone", photos, want)
		g.wantReason("take back the folder that was made again", g.undo(year.Change), "changed_since")

		// The folder above has another name and another place.
		trashed, err := g.trashFolder(italy, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.made(g.changeFolder(g.at("2024"), "Last year", trips))
		g.wantReason("take back into a folder that has moved", g.undo(trashed.Change), "done")
		want["2024/Italy/a.jpg"], want["2024/Italy/b.jpg"] = "Trips/Last year/Italy/a.jpg", "Trips/Last year/Italy/b.jpg"
		g.samePhotos("back in a folder that has moved", photos, want)

		// One of the photos has come back alone.
		if trashed, err = g.trashFolder(italy, 2, 0); err != nil {
			t.Fatal(err)
		}
		g.move(photoOf(g, photos["2024/Italy/a.jpg"]), sourcemutation.Restore)
		g.wantReason("take back a folder without one of its photos", g.undo(trashed.Change), "changed_since")
		delete(want, "2024/Italy/b.jpg")
		g.samePhotos("one is back", photos, want)

		// Somebody else has a change of their own.
		own := g.made(g.changeFolder(trips, "Travels", ""))
		if _, err := changelist.New(g.pool).Find(t.Context(), changelog.Actor{UserID: g.person(t, "friend", "admin", "owner").User.ID}, own.Change); err == nil {
			t.Error("somebody else can take the change back")
		}
		log, err := changelist.New(g.pool).Files(t.Context(), changelog.Actor{UserID: g.session.User.ID}, "")
		if err != nil {
			t.Fatal(err)
		}
		var entries []string
		for _, change := range log.Changes {
			if change.Program != nil || change.Person == nil || change.Person.ID != g.session.User.ID || change.About != changelog.Folder {
				t.Errorf("an entry of the log: %+v", change)
			}
			entries = append(entries, string(change.Change)+" "+change.Undo)
		}
		if want := []string{
			`{"to": "Travels", "name": "Trips", "what": "renamed"} possible`,
			`{"name": "Italy", "what": "trashed"} possible`,
			`{"to": "Trips", "name": "2024", "what": "moved", "new_name": "Last year"} possible`,
			`{"name": "Italy", "what": "trashed"} done`,
			`{"name": "2024", "what": "trashed"} possible`,
			`{"to": "Trips", "name": "Italy", "what": "moved"} done`,
		}; !slices.Equal(entries, want) {
			t.Errorf("the log has\n%s\nwant\n%s", strings.Join(entries, "\n"), strings.Join(want, "\n"))
		}
		if page, err := changelist.New(g.pool).Page(t.Context(), changelog.Actor{UserID: g.session.User.ID}, ""); err != nil || len(page.Changes) != 0 {
			t.Errorf("the log of programs has %+v, %v", page, err)
		}
	})
}

func TestAFileInThePlaceOfAFolder(t *testing.T) {
	inEveryFolder(t, map[string]string{"2024/Italy/a.jpg": "a", "Trips/c.jpg": "c"}, func(t *testing.T, g *changing) {
		moved := g.made(g.changeFolder(g.at("2024/Italy"), "", g.at("Trips")))
		if _, err := g.trashFolder(g.at("2024"), 0, 0); err != nil {
			t.Fatal(err)
		}
		g.write("2024", "a file")
		g.wantReason("take back a move from a place where a file is", g.undo(moved.Change), "changed_since")
		if folders := number(t, g.gallery, `SELECT count(*) FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path = $2`,
			g.source, g.path("2024")); folders != 0 {
			t.Error("the gallery takes the file for a folder")
		}
		g.wantFiles(map[string]string{"2024": "a file", "Trips/Italy/a.jpg": "a", "Trips/c.jpg": "c"})
	})
}

// Two people begin at the same moment, and one has to wait for the other. Whoever comes
// second knows what the first one has done.
func TestAFolderMovesWhileSomebodyWaits(t *testing.T) {
	g := newUploading(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.save(t, "in/b.jpg", "b", 1)
	g.work(t)
	folder := g.at("in")
	begin := func(second func() error) <-chan error {
		done := make(chan error, 1)
		go func() { done <- second() }()
		for tries := 0; number(t, g.gallery, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; tries++ {
			if tries == 200 {
				t.Error("nobody waits")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return done
	}

	var renamed <-chan error
	g.before("SET state = 'publishing'", func() {
		renamed = begin(func() error { _, err := g.changeFolder(folder, "out", ""); return err })
	})
	g.mustUpload("/in", "new.jpg", "new", "new")
	g.wantReason("rename a folder into which a file comes", <-renamed, "busy")
	g.wantFiles(map[string]string{"in/a.jpg": "a", "in/b.jpg": "b", "in/new.jpg": "new"})
	g.work(t)

	var trashed <-chan error
	photo := g.photo("in/a.jpg")
	g.before("INSERT INTO carlina.file_moves", func() {
		trashed = begin(func() error { return g.tryToBegin(photo, sourcemutation.Trash) })
	})
	g.made(g.changeFolder(folder, "out", ""))
	if err := <-trashed; err == nil {
		t.Error("a photo goes to the trash while its folder moves")
	}
	g.wantFiles(map[string]string{"out/a.jpg": "a", "out/b.jpg": "b", "out/new.jpg": "new"})
	g.work(t)
	g.move(photo, sourcemutation.Trash)
	g.wantFiles(map[string]string{trash + "out/a.jpg": "a", "out/b.jpg": "b", "out/new.jpg": "new"})

	// Nobody can take one photo out of a folder on its way to the trash.
	photo = g.photo("out/b.jpg")
	g.whenMoved(func() {
		if err := pgx.BeginFunc(t.Context(), g.pool, func(tx pgx.Tx) error {
			taken, err := g.moves.TakeBack(t.Context(), tx, photo)
			if taken {
				t.Error("a photo stays without its folder")
			}
			return err
		}); err != nil {
			t.Error(err)
		}
	})
	if _, err := g.trashFolder(folder, 2, 0); err != nil {
		t.Fatal(err)
	}
	g.wantState(photo, "trashed completed")
}

// moveStep moves the folder or photo with an ID. place says where the photos are then.
type moveStep struct {
	name, place string
	do          func(ctx context.Context, g *changing, id string) error
}

// folderSteps change a folder in every way.
var folderSteps = []moveStep{
	{"rename", "out/", func(ctx context.Context, g *changing, folder string) error {
		_, err := g.sources.ChangeFolder(ctx, g.session, folder, "out", "", "test")
		return err
	}},
	{"rename back", "in/", func(ctx context.Context, g *changing, folder string) error {
		_, err := g.sources.ChangeFolder(ctx, g.session, folder, "in", "", "test")
		return err
	}},
	{"trash", "", func(ctx context.Context, g *changing, folder string) error {
		photos, others := 2, 0
		_, err := g.sources.TrashFolder(ctx, g.session, folder, source.Confirmed{Photos: &photos, OtherFiles: &others}, "test")
		return err
	}},
	{"restore", "in/", func(ctx context.Context, g *changing, _ string) error {
		entry, err := changelist.New(g.pool).Find(ctx, changelog.Actor{UserID: g.session.User.ID},
			g.text(`SELECT change_id::text FROM carlina.change_log ORDER BY at DESC LIMIT 1`))
		if err != nil {
			return err
		}
		return g.sources.TakeBackFolder(ctx, g.session, entry, "test")
	}},
}

var inOneFolder = map[string]string{"in/a.jpg": "a", "in/deep/b.jpg": "b", "c.jpg": "c"}

func placesIn(place string) map[string]string {
	places := map[string]string{"c.jpg": "c.jpg"}
	if place != "" {
		places["in/a.jpg"], places["in/deep/b.jpg"] = place+"a.jpg", place+"deep/b.jpg"
	}
	return places
}

// Whoever moves a folder dies before the rename, or before anybody knows about it. The
// next scan finds out.
func TestAFolderMoveThatStopsInTheMiddle(t *testing.T) {
	inEveryFolder(t, inOneFolder, func(t *testing.T, g *changing) {
		photos, folder, place := g.filesOf(g.source), g.at("in"), "in/"
		for _, step := range folderSteps {
			for _, moved := range []bool{false, true} {
				before := g.content()
				ctx, stop := context.WithCancel(t.Context())
				g.before("UPDATE carlina.file_moves SET done_at", func() {
					stop()
					if !moved {
						// As if it had not come that far.
						g.putBack()
					}
				})
				if err := step.do(ctx, g, folder); err == nil {
					t.Fatalf("%s did not stop", step.name)
				}
				// Whoever hangs can still go on, so the scan waits.
				g.scan(t)
				if open := number(t, g.gallery, `SELECT count(*) FROM carlina.file_moves WHERE done_at IS NULL`); open != 1 {
					t.Fatalf("%d moves are open", open)
				}
				g.exec(t, `UPDATE carlina.file_moves SET until = clock_timestamp() - interval '1 second' WHERE done_at IS NULL`)
				g.scan(t)
				if moved {
					place = step.place
				} else if after := g.content(); !maps.Equal(after, before) {
					t.Fatalf("%s: the folder has %v, before %v", step.name, after, before)
				}
				g.samePhotos(fmt.Sprintf("%s, moved=%t", step.name, moved), photos, placesIn(place))
			}
		}
		if id := g.at("in"); id != folder {
			t.Error("the folder is another one")
		}
	})
}

// putBack takes back the last move by hand.
func (g *changing) putBack() {
	g.Helper()
	paths := strings.Split(g.text(`SELECT to_paths[1] || '|' || from_paths[1] FROM carlina.file_moves WHERE done_at IS NULL`), "|")
	g.rename(paths[0], paths[1])
}

// Somebody hangs for so long that a scan finds out about the move, and then goes on.
func TestAFolderMoveThatTakesTooLong(t *testing.T) {
	inEveryFolder(t, inOneFolder, func(t *testing.T, g *changing) {
		photos, folder := g.filesOf(g.source), g.at("in")
		for _, step := range folderSteps {
			g.whenMoved(func() {
				g.exec(t, `UPDATE carlina.file_moves SET until = clock_timestamp() - interval '1 second' WHERE done_at IS NULL`)
				g.scan(t)
			})
			if err := step.do(t.Context(), g, folder); err != nil {
				t.Logf("the answer to %s: %v", step.name, err)
			}
			g.samePhotos(step.name, photos, placesIn(step.place))
		}
		if entries := number(t, g.gallery, `SELECT count(*) FROM carlina.change_log`); entries != 3 {
			t.Errorf("the log has %d entries, want 3", entries)
		}
	})
}

// Somebody dies while a folder moves. A scan of the folder beside it cannot open that one,
// and leaves the move to a scan that can.
func TestAMoveInTheFolderBeside(t *testing.T) {
	g := newChanging(t)
	g.fill(map[string]string{"one/in/a.jpg": "a", "two/b.jpg": "b"})
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	one := g.gallery.inAnotherLibrary(t, "One", "/one")
	g.gallery.inAnotherLibrary(t, "Two", "/two")
	if _, err := g.sources.SetMayChange(t.Context(), g.session, one, true, "test"); err != nil {
		t.Fatal(err)
	}
	g.source = one
	g.work(t)
	photos, folder := g.filesOf(one), g.at("one/in")
	stopped := func(name string) {
		t.Helper()
		ctx, stop := context.WithCancel(t.Context())
		g.before("UPDATE carlina.file_moves SET done_at", stop)
		if _, err := g.sources.ChangeFolder(ctx, g.session, folder, name, "", "test"); err == nil {
			t.Fatal("it did not stop")
		}
		g.overdue()
	}

	stopped("out")
	g.scan(t)
	g.wantOpenMoves("after a scan of both", 0)
	g.samePhotos("moved", photos, map[string]string{"one/in/a.jpg": "one/out/a.jpg"})

	stopped("in")
	if err := g.sources.RevokeBinding(t.Context(), g.session, one, "test"); err != nil {
		t.Fatal(err)
	}
	g.scan(t)
	g.wantOpenMoves("after a scan of the folder beside", 1)
	g.gallery.inAnotherLibrary(t, "All", "/")
	g.scan(t)
	g.wantOpenMoves("after a scan of the folder around it", 0)
}

func TestAFolderMovesDuringAScan(t *testing.T) {
	moveDuringAScan(t, inOneFolder, folderSteps, func(g *changing) string { return g.at("in") }, placesIn)
}

// A folder is just getting another name when a scan lists what is there, so it is in neither
// place. Another folder that is gone had the new name before.
func TestAFolderTakesTheNameOfOneThatIsGone(t *testing.T) {
	g := newChanging(t)
	g.fill(map[string]string{"in/a.jpg": "a", "old/b.jpg": "b", "c.jpg": "c"})
	g.work(t)
	photos, folder := g.filesOf(g.source), g.at("in")
	if err := os.RemoveAll(filepath.Join(g.folder, "old")); err != nil {
		t.Fatal(err)
	}
	away := filepath.Join(t.TempDir(), "in")
	place := filepath.Join(g.folder, "in")
	reached := false
	g.moment.source = g.source
	g.before("FROM carlina.source_folders WHERE parent_id = $1::uuid AND NOT in_trash", func() {
		if err := os.Rename(place, away); err != nil {
			t.Error(err)
		}
		// After this statement, the scan looks at the disk. Then it begins to write.
		g.duringScan(g.source, 2, func() {
			if err := os.Rename(away, place); err != nil {
				t.Error(err)
			}
			g.made(g.changeFolder(folder, "old", ""))
			g.duringScan(g.source, 1, func() {
				reached = true
				if there := number(t, g.gallery, `
					SELECT count(*) FROM carlina.source_folders WHERE folder_id = $1::uuid AND path = '/old' AND absent_since IS NULL`, folder); there != 1 {
					t.Error("the scan misses the folder that has moved")
				}
			})
		})
	})
	g.scan(t)
	if !reached {
		t.Fatal("the scan did not come that far")
	}
	g.samePhotos("after the scan", photos, map[string]string{"in/a.jpg": "old/a.jpg", "c.jpg": "c.jpg"})
}

// moveDuringAScan moves something while a scan is at any moment. The move is over before
// the scan goes on, or it takes until after the scan. Then the scan before that can also
// have missed everything, as on a drive that was away for a moment. After all steps,
// everything is where it was.
func moveDuringAScan(t *testing.T, files map[string]string, steps []moveStep, find func(*changing) string, placesIn func(string) map[string]string) {
	source.WriteLessPerTransaction(t, 1)
	for _, name := range []string{"fast", "slow", "slow, and missed before"} {
		slow, missed := name != "fast", name == "slow, and missed before"
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inEveryFolder(t, files, func(t *testing.T, g *changing) {
				photos, id, imports, reached := g.filesOf(g.source), find(g), g.imports(), true
				for number := 1; reached; number++ {
					for _, step := range steps {
						// The scan looks at everything again, also into the trash.
						g.exec(t, `UPDATE carlina.source_folders SET listed_etag = NULL`)
						g.exec(t, `UPDATE carlina.source_bindings SET trash_checked_at = NULL`)
						if missed {
							g.exec(t, `UPDATE carlina.source_folders SET absent_since = 'epoch' WHERE parent_id IS NOT NULL AND NOT in_trash`)
							g.exec(t, `UPDATE carlina.source_objects SET absent_since = 'epoch' WHERE state = 'active' AND mutation_state = 'active'`)
						}
						reached = false
						recorded, scanned, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						g.duringScan(g.source, number, func() {
							reached = true
							if !slow {
								done <- step.do(t.Context(), g, id)
								return
							}
							g.whenMoved(func() { close(recorded); <-scanned })
							go func() { done <- step.do(t.Context(), g, id) }()
							select {
							case <-recorded:
							case err := <-done:
								done <- fmt.Errorf("it did not move: %w", err)
							}
						})
						g.scan(t)
						close(scanned)
						g.before("", nil)
						if !reached {
							done <- step.do(t.Context(), g, id)
						}
						if err := <-done; err != nil {
							t.Fatalf("%s at moment %d: %v", step.name, number, err)
						}
						g.wantPlaces(fmt.Sprintf("%s at moment %d", step.name, number), photos, placesIn(step.place))
					}
					if found := find(g); found != id {
						t.Fatalf("after moment %d, it is another one", number)
					}
					if number == 1 && !reached {
						t.Fatal("the scan has done nothing")
					}
				}
				g.samePhotos("at the end", photos, placesIn(steps[len(steps)-1].place))
				if now := g.imports(); now != imports {
					t.Errorf("%d photos were imported again", now-imports)
				}
			})
		})
	}
}

// A drive that is not there gets no folder, and loses none.
func TestAFolderOnADriveThatIsAway(t *testing.T) {
	g := newChanging(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.work(t)
	top, folder := g.at(""), g.at("in")
	for _, place := range []bool{true, false} {
		g.takeAway(place)
		_, err := g.sources.MakeFolder(t.Context(), g.session, top, "new", "test")
		g.wantReason("make a folder", err, "folder_away")
		_, err = g.changeFolder(folder, "out", "")
		g.wantReason("rename a folder", err, "folder_away")
		_, err = g.trashFolder(folder, 1, 0)
		g.wantReason("delete a folder", err, "folder_away")
		g.bringBack()
	}
	g.wantFiles(map[string]string{"in/a.jpg": "a"})
	if err := os.Chmod(g.folder, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := g.changeFolder(folder, "out", "")
	g.wantReason("a folder of somebody else", err, "folder_not_permitted")
	if err := os.Chmod(g.folder, 0o700); err != nil {
		t.Fatal(err)
	}
	g.samePhotos("after all that", g.filesOf(g.source), map[string]string{"in/a.jpg": "in/a.jpg"})
}

func TestWhoSeesWhichFolders(t *testing.T) {
	g := newChanging(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.save(t, "old/b.jpg", "b", 1)
	g.work(t)
	g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "Empty", "test"))
	if _, err := g.trashFolder(g.at("old"), 1, 0); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE WHERE source_binding_id = $1::uuid`, g.nextcloud) // an empty folder that people see otherwise
	lists := photolist.New(g.pool)
	all, own := photolist.FolderRights{MayChange: true, MayReceive: true}, photolist.FolderRights{MayReceive: true}
	owner, contributor, viewer := g.session, g.person(t, "helper", "user", "contributor"), g.person(t, "guest", "user", "viewer")
	want := func(name string, session identity.Session, rights photolist.FolderRights, files bool, folders ...string) {
		t.Helper()
		tops, err := lists.Folders(t.Context(), session.User.ID)
		if err != nil || len(tops) != 1 || tops[0].FolderRights != rights {
			t.Fatalf("%s sees the sources %+v, %v, want rights %+v", name, tops, err, rights)
		}
		folder, err := lists.Folder(t.Context(), session.User.ID, tops[0].ID)
		var names []string
		for _, inside := range folder.Folders {
			names = append(names, inside.Name)
		}
		if err != nil || folder.FolderRights != rights || !slices.Equal(names, folders) {
			t.Errorf("%s sees %v, %+v, %v, want %v, %+v", name, names, folder.FolderRights, err, folders, rights)
		}
		details, err := lists.Details(t.Context(), session.User.ID, g.photo("in/a.jpg"))
		if err != nil || details.May.Files != files {
			t.Errorf("%s may move the photo: %+v, %v, want %t", name, details.May, err, files)
		}
	}
	want("the owner", owner, all, true, "Empty", "in")
	want("somebody who adds photos", contributor, own, false, "Empty", "in")
	want("somebody who looks", viewer, photolist.FolderRights{}, false, "in")
	g.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE`)
	want("the owner of a folder that may only be read", owner, photolist.FolderRights{}, false, "in")
}

// A folder of the server that is there as a whole has the path "/", as a whole Nextcloud has.
func TestAWholeFolderOfTheServerHasItsName(t *testing.T) {
	g := newChanging(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.work(t)
	lists := photolist.New(g.pool)
	lists.ServerFolder = func(rootID string) string { return "called " + rootID }
	const name = "called photos"
	person, photo := g.session.User.ID, g.photo("in/a.jpg")
	tops, err := lists.Folders(t.Context(), person)
	if err != nil || len(tops) != 2 || tops[0].Name != name || tops[0].Kind != "server" { // and an empty one in Nextcloud
		t.Fatalf("the sources are %+v, %v", tops, err)
	}
	inside, err := lists.Folder(t.Context(), person, g.at("in"))
	if err != nil || inside.Name != "in" || len(inside.Path) != 1 || inside.Path[0].Name != name {
		t.Errorf("the folder in it is %+v, %v", inside, err)
	}
	if details, err := lists.Details(t.Context(), person, photo); err != nil || details.File.Source != name || details.File.Folder.Path != "in" {
		t.Errorf("the photo is in %+v, %v", details.File, err)
	}
	found, err := lists.Suggestions(t.Context(), person, "called", "folder", photolist.Selection{})
	if err != nil || len(found) != 1 || found[0].Label != name {
		t.Errorf("a search for it finds %+v, %v", found, err)
	}
	id, err := albums.NewRepository(g.pool).Create(t.Context(), albums.Actor{UserID: person, SessionID: g.session.ID},
		albums.New{Name: "All of it", Library: g.library, Selection: []byte(`{"folder": "` + tops[0].ID + `", "subfolders": true}`)})
	if err != nil {
		t.Fatal(err)
	}
	if album, err := lists.Album(t.Context(), person, id); err != nil || len(album.Fills) != 1 || album.Fills[0].Label != name {
		t.Errorf("the album with all of it is filled by %+v, %v", album.Fills, err)
	}
}

// A photo that cannot be fetched is tried again after its folder has moved, and then given
// up as before.
func TestAPhotoFailsAgainInItsNewFolder(t *testing.T) {
	g := newChanging(t)
	g.source = g.nextcloud
	g.fill(map[string]string{"in/bad.jpg": "bad", "in/good.jpg": "good"})
	tries := 0
	g.cloud.Fault = func(request, path string) error {
		if request == "open" && strings.HasSuffix(path, "/bad.jpg") {
			tries++
			return nextcloud.ErrDAVForbidden
		}
		return nil
	}
	g.work(t)
	g.wantFailures(t, map[string]string{"bad.jpg": "not_permitted"})
	g.made(g.changeFolder(g.at("in"), "out", ""))
	g.scan(t)
	for range 3 {
		g.later(t)
		g.fetch(t)
	}
	g.wantFailures(t, map[string]string{"bad.jpg": "not_permitted"})
	if tries != 2 {
		t.Errorf("the gallery has asked for the photo %d times, want 2", tries)
	}
}
