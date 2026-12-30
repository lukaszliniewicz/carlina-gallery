//go:build integration && linux

package source_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// Most tests about folders and photos that move run in Nextcloud, too, see inEveryFolder.
// These here are about what can happen only there.

// errLost is what one sees of a request if nobody answers in time.
var errLost = &url.Error{Op: "Move", URL: "https://cloud.example.com/remote.php/dav/files/person/Photos/in/a.xmp", Err: context.DeadlineExceeded}

// inNextcloud is a gallery whose tests are about its folder in Nextcloud.
func inNextcloud(t *testing.T, files map[string]string) *changing {
	t.Helper()
	g := newChanging(t)
	g.source = g.nextcloud
	g.exec(t, `UPDATE carlina.connector_accounts SET capabilities = '{"files": {"undelete": true}}'`)
	g.fill(files)
	g.work(t)
	return g
}

// overdue lets the time pass in which something can still become of a move.
func (g *changing) overdue() {
	g.Helper()
	g.exec(g.T, `UPDATE carlina.file_moves SET until = clock_timestamp() - interval '1 second' WHERE done_at IS NULL`)
}

func (g *changing) wantOpenMoves(when string, want int) {
	g.Helper()
	if open := number(g.T, g.gallery, `SELECT count(*) FROM carlina.file_moves WHERE done_at IS NULL`); open != want {
		g.Fatalf("%s, %d moves are open, want %d", when, open, want)
	}
}

// Nobody hears what has become of a request. Nextcloud has done it, does it only after
// the gallery has looked and found everything in its old place, or never.
func TestARequestWithoutAnAnswer(t *testing.T) {
	for _, when := range []string{"done at once", "done after a look", "done after a scan has ended the move", "never done"} {
		t.Run(when, func(t *testing.T) {
			g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "in/deep/b.jpg": "b", "c.jpg": "c", "to/x.jpg": "x"})
			photos, folder, place := g.filesOf(g.source), g.at("in"), "in/"
			places := func(place string) map[string]string {
				places := placesIn(place)
				places["to/x.jpg"] = "to/x.jpg"
				return places
			}
			steps := folderSteps
			if when == "done after a scan has ended the move" {
				steps = folderSteps[:2] // For the gallery, somebody else has done it then.
			}
			for _, step := range steps {
				var late func() error
				g.cloud.Answer = func(_, _ string, do func() error) error {
					if when == "done at once" {
						_ = do()
					}
					late = do
					return errLost
				}
				err := step.do(t.Context(), g, folder)
				g.cloud.Answer = nil
				if when == "done at once" {
					g.wantReason(step.name, err, "done")
					g.wantOpenMoves(step.name, 0)
					g.samePhotos(step.name, photos, places(step.place))
					continue
				}
				g.wantReason(step.name, err, "folder_no_answer")
				g.wantOpenMoves(step.name, 1)
				if soon := number(t, g.gallery, `SELECT count(*) FROM carlina.file_moves WHERE done_at IS NULL AND until < clock_timestamp() + interval '14 minutes'`); soon != 0 {
					t.Errorf("%s: a scan ends the move while Nextcloud can still be busy with it", step.name)
				}
				if when == "done after a look" {
					if err := late(); err != nil {
						t.Fatal(err)
					}
				}
				waiting := place
				if step.name == "trash" {
					waiting = "" // They are on their way, and people do not see them.
				}
				g.samePhotos(step.name+", and nobody knows yet", photos, places(waiting))
				if waiting != "" {
					if err := g.tryToBegin(photoOf(g, photos["in/a.jpg"]), sourcemutation.Trash); err == nil {
						t.Errorf("%s: a photo goes to the trash meanwhile", step.name)
					}
				}
				g.wantOpenMoves("after a scan", 1)
				g.overdue()
				g.scan(t)
				g.wantOpenMoves("when the time is over", 0)
				if when == "done after a look" {
					place = step.place
				} else if g.samePhotos(step.name+" has not happened", photos, places(place)); when == "never done" {
					err = step.do(t.Context(), g, folder)
					g.wantReason(step.name+" again", err, "done")
					place = step.place
				} else {
					if err := late(); err != nil {
						t.Fatal(err)
					}
					g.work(t)
					place = step.place
				}
				g.samePhotos(step.name, photos, places(place))
			}
			if when == "done after a scan has ended the move" {
				return
			}
			if entries := number(t, g.gallery, `SELECT count(*) FROM carlina.change_log`); entries != 3 {
				t.Errorf("the log has %d entries, want 3", entries)
			}
		})
	}
}

// Two photos move, the first with a file of another program. For that file there is no
// answer. So the gallery asks for nothing more, and the photo that nobody knows about
// stays closed.
func TestAPhotoWithoutAnAnswer(t *testing.T) {
	for name, happens := range map[string]bool{"done after a look": true, "never done": false} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"in/a.jpg": "a", "in/a.xmp": "written", "in/b.jpg": "b", "to/c.jpg": "c"}
			g := inNextcloud(t, files)
			photos, target := g.filesOf(g.source), g.at("to")
			a, b := photoOf(g, photos["in/a.jpg"]), photoOf(g, photos["in/b.jpg"])
			var late func() error
			g.cloud.Answer = func(_, name string, do func() error) error {
				if path.Base(name) != "a.xmp" {
					return do()
				}
				late = do
				return errLost
			}
			g.cloud.Requests()
			g.filed(to(target), 0, 0, map[string]string{a: "no_answer", b: "unreachable"}, a, b)
			g.cloud.Answer = nil
			if moves := slices.DeleteFunc(g.cloud.Requests(), func(request string) bool { return !strings.HasPrefix(request, "move") }); len(moves) != 2 {
				t.Errorf("after the first request without an answer it goes on: %v", moves)
			}
			if happens {
				if err := late(); err != nil {
					t.Fatal(err)
				}
			}
			g.samePhotos("nobody knows yet", photos, same("in/a.jpg", "in/b.jpg", "to/c.jpg"))
			if err := g.tryToBegin(a, sourcemutation.Trash); err == nil {
				t.Error("the photo goes to the trash meanwhile")
			}
			g.overdue()
			if !happens {
				// The way back has no answer either.
				g.cloud.Answer = func(_, _ string, _ func() error) error { return errLost }
				var complaints strings.Builder
				if err := g.sources.RunScans(t.Context(), time.Millisecond, true, &complaints); err != nil || complaints.Len() == 0 || strings.Contains(complaints.String(), "Photos") {
					t.Errorf("the log has %q, %v", &complaints, err)
				}
				g.cloud.Answer = nil
				g.wantOpenMoves("after a scan without an answer", 1)
				g.overdue()
			}
			g.scan(t)
			g.wantOpenMoves("when the time is over", 0)
			if !happens {
				g.samePhotos("it goes back", photos, same("in/a.jpg", "in/b.jpg", "to/c.jpg"))
				g.wantFiles(files)
				g.filed(to(target), 2, 1, map[string]string{}, a, b)
				return
			}
			g.samePhotos("it has arrived", photos, map[string]string{"in/a.jpg": "to/a.jpg", "in/b.jpg": "in/b.jpg", "to/c.jpg": "to/c.jpg"})
			log, err := changelist.New(g.pool).Files(t.Context(), changelog.Actor{UserID: g.session.User.ID}, "")
			if err != nil || len(log.Changes) != 1 || log.Changes[0].Photos != 1 {
				t.Fatalf("the log has %+v, %v", log, err)
			}
			g.takenBack(log.Changes[0].ID, 1)
			g.wantFiles(files)
		})
	}
}

// Nextcloud refuses something, or cannot be reached. Everything is as before then, and
// people get to know why.
func TestNextcloudRefuses(t *testing.T) {
	status := func(code int) error { return &nextcloud.DAVRemoteError{Operation: "MOVE", StatusCode: code} }
	for _, test := range []struct {
		name   string
		answer error
		want   string
	}{
		{"403", nextcloud.ErrDAVForbidden, "refused"},
		{"423", status(http.StatusLocked), "locked"},
		{"507", nextcloud.ErrDAVInsufficientStorage, "no_room"},
		{"500 for a name", status(http.StatusInternalServerError), "refused"},
		{"409", status(http.StatusConflict), "changed"},
		{"429", status(http.StatusTooManyRequests), "unreachable"},
		{"a server that is off", &url.Error{Op: "Move", Err: &net.OpError{Op: "dial", Err: context.DeadlineExceeded}}, "unreachable"},
		{"401", nextcloud.ErrUnauthorized, "password_refused"},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := map[string]string{"in/a.jpg": "a", "in/a.xmp": "written", "to/b.jpg": "b"}
			g := inNextcloud(t, files)
			photos, folder := g.filesOf(g.source), g.at("in")
			g.cloud.Answer = func(request, name string, do func() error) error {
				if path.Base(name) == "a.jpg" {
					return do() // so that something has to go back
				}
				return test.answer
			}
			_, err := g.changeFolder(folder, "out", "")
			g.wantReason("rename a folder", err, "folder_"+test.want)
			if test.want != "password_refused" {
				_, err = g.sources.MakeFolder(t.Context(), g.session, g.at(""), "new", "test")
				g.wantReason("make a folder", err, "folder_"+test.want)
				_, err = g.trashFolder(folder, 1, 1)
				g.wantReason("delete a folder", err, "folder_"+test.want)
				reason := test.want
				if reason == "unreachable" {
					reason = "no_answer" // The photo has moved, and only its other file has not.
				}
				g.filed(to(g.at("to")), 0, 0, map[string]string{photoOf(g, photos["in/a.jpg"]): reason}, photoOf(g, photos["in/a.jpg"]))
			} else if state := g.text(`SELECT state FROM carlina.connector_accounts`); state == "active" {
				t.Error("nobody is asked for another password")
			}
			g.cloud.Answer = nil
			if test.want == "unreachable" {
				// Whoever does not answer cannot bring a file back either.
				g.wantOpenMoves("with a file in another folder", 1)
				g.overdue()
				g.scan(t)
			}
			g.wantOpenMoves("after a refusal", 0)
			g.wantFiles(files)
			if entries := number(t, g.gallery, `SELECT count(*) FROM carlina.change_log`); entries != 0 {
				t.Errorf("the log has %d entries", entries)
			}
			if test.want != "password_refused" {
				g.samePhotos("after a refusal", photos, same("in/a.jpg", "to/b.jpg"))
			}
		})
	}
}

// Nextcloud goes into maintenance mode while it moves a folder. It has the same answer then
// whether it has moved the folder or not.
func TestNextcloudGoesIntoMaintenanceMode(t *testing.T) {
	for name, place := range map[string]string{"after the move": "out/a.jpg", "before it": "in/a.jpg"} {
		t.Run(name, func(t *testing.T) {
			g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
			photos := g.filesOf(g.source)
			var closed error
			g.cloud.Fault = func(string, string) error { return closed }
			g.cloud.Answer = func(_, _ string, do func() error) error {
				if name == "after the move" {
					_ = do()
				}
				closed = &nextcloud.DAVRemoteError{StatusCode: http.StatusServiceUnavailable}
				return closed
			}
			_, err := g.changeFolder(g.at("in"), "out", "")
			g.wantReason("rename a folder", err, "folder_no_answer")
			g.wantOpenMoves("in maintenance mode", 1)
			g.cloud.Answer, g.cloud.Fault = nil, nil
			g.overdue()
			g.scan(t)
			g.wantOpenMoves("after a scan", 0)
			g.samePhotos("after a scan", photos, map[string]string{"in/a.jpg": place, "b.jpg": "b.jpg"})
		})
	}
}

// Nextcloud has not moved a photo, and before the gallery looks, somebody else gives it
// another name, and the new place to another photo.
func TestAnotherPhotoInTheNewPlace(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "in/b.jpg": "b", "to/c.jpg": "c"})
	photo := g.photo("in/a.jpg")
	g.cloud.Answer = func(_, _ string, _ func() error) error { return errLost }
	g.filed(to(g.at("to")), 0, 0, map[string]string{photo: "no_answer"}, photo)
	g.cloud.Answer = nil
	g.rename("in/a.jpg", "in/old.jpg")
	g.save(t, "to/a.jpg", "another", 7)
	g.overdue()
	g.work(t)
	g.wantOpenMoves("after a scan", 0)
	if g.photo("in/old.jpg") != photo || g.photo("to/a.jpg") == photo {
		t.Error("the photo has become the other one")
	}
	if entries := number(t, g.gallery, `SELECT count(*) FROM carlina.change_log`); entries != 0 {
		t.Errorf("the log has %d entries about a photo that has not moved", entries)
	}
}

// Somebody saves the address of another Nextcloud while something moves. Then nobody knows
// what the answer of the first one is about.
func TestAnotherNextcloudMeanwhile(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "in/b.jpg": "b", "to/c.jpg": "c"})
	photos, folder, target := g.filesOf(g.source), g.at("in"), g.at("to")
	a := photoOf(g, photos["in/a.jpg"])
	address := func(url string) {
		g.exec(t, `UPDATE carlina.settings SET value = value || jsonb_build_object('url', $1::text) WHERE topic = 'nextcloud'`, url)
	}
	for name, change := range map[string]func(){
		"a folder": func() {
			_, err := g.changeFolder(folder, "out", "")
			g.wantReason("rename a folder", err, "folder_no_answer")
		},
		"a photo": func() { g.filed(to(target), 0, 0, map[string]string{a: "no_answer"}, a) },
	} {
		g.cloud.Answer = func(_, _ string, do func() error) error {
			address("https://other.example.com")
			return do()
		}
		change()
		g.cloud.Answer = nil
		g.wantOpenMoves(name, 1)
		address("https://cloud.example.com")
		g.overdue()
		g.scan(t)
		g.wantOpenMoves(name+", after a scan", 0)
	}
	g.samePhotos("both have arrived", photos, map[string]string{"in/a.jpg": "to/a.jpg", "in/b.jpg": "out/b.jpg", "to/c.jpg": "to/c.jpg"})
}

// Something changes at the last moment, when the gallery has looked at everything and
// written down what it is going to do.
func TestChangedJustBeforeTheMove(t *testing.T) {
	files := map[string]string{"in/a.jpg": "a", "in/a.xmp": "written", "to/b.jpg": "b"}
	begun := "INSERT INTO carlina.file_moves"
	t.Run("a file", func(t *testing.T) {
		g := inNextcloud(t, files)
		photo := g.photo("in/a.jpg")
		g.before(begun, func() { g.save(t, "in/a.jpg", "newer", 9) })
		g.filed(to(g.at("to")), 0, 0, map[string]string{photo: "changed"}, photo)
		g.wantFiles(map[string]string{"in/a.jpg": "newer", "in/a.xmp": "written", "to/b.jpg": "b"})
		g.work(t)
		g.wantOpenMoves("after a scan", 0)
		if g.photo("in/a.jpg") != photo {
			t.Error("the photo is another one")
		}
	})
	t.Run("a file that nobody could tell from another one", func(t *testing.T) {
		g := inNextcloud(t, files)
		photo := g.photo("in/a.jpg")
		g.cloud.NoETag = func(name string) bool { return name == g.path("in/a.xmp") }
		g.filed(to(g.at("to")), 0, 0, map[string]string{photo: "changed"}, photo)
		g.wantFiles(files)
	})
	for name, change := range map[string]func(g *changing) error{
		"a folder that moves":             func(g *changing) error { _, err := g.changeFolder(g.at("in"), "out", ""); return err },
		"a folder that goes to the trash": func(g *changing) error { _, err := g.trashFolder(g.at("in"), 1, 1); return err },
	} {
		t.Run(name, func(t *testing.T) {
			g := inNextcloud(t, files)
			photos := g.filesOf(g.source)
			g.before(begun, func() {
				g.rename("in", "old")
				g.write("in/another.txt", "of another folder")
			})
			g.wantReason(name, change(g), "folder_changed")
			g.wantFiles(map[string]string{"old/a.jpg": "a", "old/a.xmp": "written", "to/b.jpg": "b", "in/another.txt": "of another folder"})
			g.work(t)
			g.samePhotos("the folder has another name", photos, map[string]string{"in/a.jpg": "old/a.jpg", "to/b.jpg": "to/b.jpg"})
		})
	}
	t.Run("the trash is switched off", func(t *testing.T) {
		g := inNextcloud(t, files)
		g.before(begun, func() { g.cloud.NoTrash = true })
		_, err := g.trashFolder(g.at("in"), 1, 1)
		g.wantReason("delete a folder for good", err, "folder_no_trash")
		g.wantFiles(files)
		g.wantOpenMoves("without a trash", 0)
	})
}

// The gallery could not bring back what is in external storage, or belongs to somebody else.
func TestAFolderWithExternalStorageStays(t *testing.T) {
	files := map[string]string{"in/a.jpg": "a", "in/deep/b.jpg": "b", "c.jpg": "c"}
	g := inNextcloud(t, files)
	g.cloud.Mount(g.path("in/deep"))
	g.work(t)
	g.cloud.Requests()
	for folder, photos := range map[string]int{"in": 2, "in/deep": 1} {
		_, err := g.trashFolder(g.at(folder), photos, 0)
		g.wantReason("delete "+folder, err, "folder_no_trash")
	}
	made := g.made(g.sources.MakeFolder(t.Context(), g.session, g.at("in/deep"), "new", "test"))
	g.wantReason("take back a folder in there", g.undo(made.Change), "folder_no_trash")
	if requests := g.cloud.Requests(); slices.ContainsFunc(requests, func(request string) bool { return strings.HasPrefix(request, "delete") }) {
		t.Errorf("the requests are %v", requests)
	}
	g.made(g.changeFolder(g.at("in"), "out", ""))
	g.wantFiles(map[string]string{"out/a.jpg": "a", "out/deep/b.jpg": "b", "c.jpg": "c"})
}

// Nextcloud decides where something from the trash goes first. If the gallery dies then,
// the folder is neither in the trash nor where it was wanted.
func TestAFolderStopsOnItsWayOutOfTheTrash(t *testing.T) {
	g := inNextcloud(t, map[string]string{"2024/in/a.jpg": "a", "b.jpg": "b"})
	photos := g.filesOf(g.source)
	trashed, err := g.trashFolder(g.at("2024/in"), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.made(g.changeFolder(g.at("2024"), "2025", ""))
	ctx, stop := context.WithCancel(t.Context())
	g.cloud.Answer = func(request, _ string, do func() error) error {
		if request == "move" {
			stop()
			return ctx.Err()
		}
		return do()
	}
	entry, err := changelist.New(g.pool).Find(t.Context(), changelog.Actor{UserID: g.session.User.ID}, trashed.Change)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.sources.TakeBackFolder(ctx, g.session, entry, "test"); err == nil {
		t.Fatal("it did not stop")
	}
	g.cloud.Answer = nil
	g.wantOpenMoves("on its way", 1)
	if entry, err := g.cloud.StatDAVEntry(t.Context(), "", "", nil, "/in"); err != nil || !entry.IsCollection {
		t.Fatalf("the folder is not at the top of the account: %+v, %v", entry, err)
	}
	g.overdue()
	g.scan(t)
	g.wantOpenMoves("after a scan", 0)
	g.samePhotos("in the trash again", photos, same("b.jpg"))
	g.wantState(photoOf(g, photos["2024/in/a.jpg"]), "trashed rolled_back source.changed")
	g.wantReason("take back once more", g.undo(trashed.Change), "done")
	g.samePhotos("back", photos, map[string]string{"2024/in/a.jpg": "2025/in/a.jpg", "b.jpg": "b.jpg"})
}

// The folder has left the trash, and then Nextcloud does not answer any more. The gallery
// must not think that it is still in there.
func TestNextcloudFallsSilentAfterARestore(t *testing.T) {
	g := inNextcloud(t, map[string]string{"2024/in/a.jpg": "a", "b.jpg": "b"})
	photos := g.filesOf(g.source)
	trashed, err := g.trashFolder(g.at("2024/in"), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.made(g.changeFolder(g.at("2024"), "2025", ""))
	silent := false
	g.cloud.Answer = func(_, _ string, do func() error) error { silent = true; return do() }
	g.cloud.Fault = func(string, string) error {
		if silent {
			return &url.Error{Op: "Search", Err: &net.OpError{Op: "dial", Err: context.DeadlineExceeded}}
		}
		return nil
	}
	g.wantReason("take back", g.undo(trashed.Change), "folder_no_answer")
	g.cloud.Answer, g.cloud.Fault = nil, nil
	g.wantOpenMoves("nobody knows where the folder is", 1)
	g.overdue()
	g.scan(t)
	g.wantOpenMoves("after a scan", 0)
	g.wantReason("take back once more", g.undo(trashed.Change), "done")
	g.samePhotos("back", photos, map[string]string{"2024/in/a.jpg": "2025/in/a.jpg", "b.jpg": "b.jpg"})
}

// The photos of a folder are not in the trash themselves, only their folder is.
func TestPhotosInAFolderInTheTrash(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "in/deep/b.jpg": "b", "in/deep/c.jpg": "c", "d.jpg": "d"})
	photos := g.filesOf(g.source)
	a, b, c := photoOf(g, photos["in/a.jpg"]), photoOf(g, photos["in/deep/b.jpg"]), photoOf(g, photos["in/deep/c.jpg"])
	trashed, err := g.trashFolder(g.at("in"), 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A scan has not come to its folders before, and must not look for them now.
	g.exec(t, `UPDATE carlina.source_folders SET listed_etag = '"earlier"' WHERE in_trash`)
	g.cloud.Requests()
	g.checkTrash()
	if requests := g.cloud.Requests(); slices.ContainsFunc(requests, func(request string) bool { return strings.HasPrefix(request, "list //") }) {
		t.Errorf("a scan has asked for %v", requests)
	}
	g.wantEmptied(a, false)
	g.wantEmptied(b, false)
	if details, err := photolist.New(g.pool).Details(t.Context(), g.session.User.ID, b); err != nil || details.File.Folder == nil || details.File.Folder.Path != "in/deep" {
		t.Errorf("a photo in the trash was in %+v, %v", details.File.Folder, err)
	}

	// One comes back alone. Its folder is made again.
	g.move(b, sourcemutation.Restore)
	g.wantState(b, "active completed")
	g.samePhotos("one is back", photos, map[string]string{"in/deep/b.jpg": "in/deep/b.jpg", "d.jpg": "d.jpg"})
	g.wantFiles(map[string]string{"in/deep/b.jpg": "b", "d.jpg": "d", trash + "in/a.jpg": "a", trash + "in/deep/c.jpg": "c"})
	g.wantReason("take back the folder without it", g.undo(trashed.Change), "changed_since")
	g.checkTrash()
	g.wantEmptied(a, false)

	// Another one has its place now.
	g.save(t, "in/a.jpg", "another", 7)
	g.work(t)
	// The answer to each request of the next one is lost.
	g.cloud.Answer = func(_, _ string, do func() error) error { _ = do(); return errLost }
	g.move(a, sourcemutation.Restore)
	g.cloud.Answer = nil
	g.wantState(a, "active completed")
	g.wantFiles(map[string]string{"in/deep/b.jpg": "b", "d.jpg": "d", "in/a.jpg": "another", "in/a (2).jpg": "a", trash + "in/deep/c.jpg": "c"})

	// Nextcloud does not say that something in there is a folder.
	g.cloud.Unreadable = func(name string) bool { return path.Base(name) == "deep" }
	g.checkTrash()
	g.wantEmptied(c, false)
	g.cloud.Unreadable = nil

	g.cloud.EmptyTrash()
	g.checkTrash()
	g.wantEmptied(c, true)
	if folders := number(t, g.gallery, `SELECT count(*) FROM carlina.source_folders WHERE in_trash`); folders != 0 {
		t.Errorf("the gallery still knows %d folders in the trash", folders)
	}
}

// A folder without photos is forgotten as well when it is not in the trash any more.
func TestAFolderWithoutPhotosLeavesTheTrash(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/notes.txt": "written", "b.jpg": "b"})
	if _, err := g.trashFolder(g.at("in"), 0, 1); err != nil {
		t.Fatal(err)
	}
	g.wantFoldersInTrash("in the trash", 1)
	g.checkTrash()
	g.wantFoldersInTrash("still there", 1)
	g.cloud.EmptyTrash()
	g.checkTrash()
	g.wantFoldersInTrash("deleted for good", 0)
}

func (g *changing) wantFoldersInTrash(when string, want int) {
	g.Helper()
	if folders := number(g.T, g.gallery, `SELECT count(*) FROM carlina.source_folders WHERE in_trash`); folders != want {
		g.Fatalf("%s: the gallery knows %d folders in the trash, want %d", when, folders, want)
	}
}

// A folder is not in the trash when a scan looks, and in there again before the scan writes
// down what it has seen.
func TestAFolderIsBackInTheTrashAfterTheLook(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
	trashed, err := g.trashFolder(g.at("in"), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	again := false
	g.cloud.Fault = func(request, _ string) error {
		if request != "trash" {
			return nil
		}
		g.cloud.Fault = nil
		g.wantReason("take back", g.undo(trashed.Change), "done")
		g.before("SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE", func() {
			again = true
			if trashed, err = g.trashFolder(g.at("in"), 1, 0); err != nil {
				t.Error(err)
			}
		})
		return nil
	}
	g.checkTrash()
	if !again {
		t.Fatal("the folder did not go to the trash again")
	}
	g.wantFoldersInTrash("after the look", 1)
	g.wantReason("take back once more", g.undo(trashed.Change), "done")
	g.wantFiles(map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
}

// Nextcloud takes a photo out of the trash first, and somebody puts another file in that
// place before it goes on.
func TestAnotherFileOnTheWayOutOfTheTrash(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
	photo := g.photo("in/a.jpg")
	if _, err := g.trashFolder(g.at("in"), 1, 0); err != nil {
		t.Fatal(err)
	}
	exchanged := false
	g.cloud.Fault = func(request, name string) error {
		if request == "stat" && name == "/a.jpg" && !exchanged {
			exchanged = true
			g.cloud.Move("/a.jpg", "/mine.jpg")
			g.cloud.Put("/a.jpg", []byte("of somebody else"), time.Now())
		}
		return nil
	}
	g.move(photo, sourcemutation.Restore)
	g.cloud.Fault = nil
	g.wantState(photo, "active completed")
	g.wantFiles(map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
	if all := g.cloud.ContentOf("", ""); !exchanged || all["a.jpg"] != "of somebody else" {
		t.Errorf("the other file has moved: %v", all)
	}
}

// Nobody hears whether Nextcloud has taken a photo out of the trash. It can still do that
// later, so the photo keeps the place where it is to go. A refusal is certain.
func TestARestoreWithoutAnAnswer(t *testing.T) {
	files := map[string]string{"in/a.jpg": "a", "b.jpg": "b"}
	begin := func(t *testing.T, answer func(do func() error) error) (g *changing, photo string, attempt func()) {
		g = inNextcloud(t, files)
		photo = g.photo("in/a.jpg")
		if _, err := g.trashFolder(g.at("in"), 1, 0); err != nil {
			t.Fatal(err)
		}
		g.cloud.Answer = func(request, _ string, do func() error) error {
			if request == "restore" {
				return answer(do)
			}
			return do()
		}
		g.begin(photo, sourcemutation.Restore)
		return g, photo, func() {
			t.Helper()
			g.later(t)
			if _, err := g.worker.RunOnce(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	place := `SELECT COALESCE(moving_to, '') FROM carlina.source_objects JOIN carlina.source_assets USING (source_object_id) WHERE asset_id = $1::uuid`
	for name, happens := range map[string]bool{"done after some looks": true, "never done": false} {
		t.Run(name, func(t *testing.T) {
			var late func() error
			g, photo, attempt := begin(t, func(do func() error) error { late = do; return errLost })
			for range 7 { // More often than a job may fail.
				attempt()
				if to := g.text(place, photo); to != g.path("in/a.jpg") {
					t.Fatalf("the place of the photo is %q", to)
				}
			}
			g.wantState(photo, "restore_pending requested")
			if happens {
				if err := late(); err != nil {
					t.Fatal(err)
				}
			}
			g.cloud.Answer = nil
			attempt()
			g.wantState(photo, "active completed")
			g.wantFiles(files)
		})
	}
	t.Run("refused", func(t *testing.T) {
		g, photo, attempt := begin(t, func(func() error) error { return nextcloud.ErrDAVForbidden })
		attempt()
		g.wantState(photo, "trashed rolled_back source.refused")
		if to := g.text(place, photo); to != "" {
			t.Errorf("the photo keeps the place %q", to)
		}
	})
	t.Run("only its folder has no answer", func(t *testing.T) {
		g, photo, attempt := begin(t, func(do func() error) error { return do() })
		g.cloud.Answer = func(string, string, func() error) error { return errLost }
		attempt()
		g.wantState(photo, "trashed rolled_back source.unreachable")
	})
}

// The gallery makes or removes a folder, and then Nextcloud does not say what has become of
// it. A scan finds out.
func TestAFolderThatNobodySees(t *testing.T) {
	soon := `SELECT (next_scan_at <= clock_timestamp())::text FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`
	wantScan := func(g *changing, what string, err error) {
		g.Helper()
		g.wantReason(what, err, "folder_no_answer")
		if due := g.text(soon, g.source); due != "true" {
			g.Errorf("%s: a scan is due: %s", what, due)
		}
	}
	t.Run("a new one", func(t *testing.T) {
		g := inNextcloud(t, map[string]string{"a.jpg": "a"})
		g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 hour'`)
		made := false
		g.cloud.Answer = func(_, _ string, do func() error) error { made = true; return do() }
		g.cloud.Fault = func(string, string) error {
			if made {
				return errLost
			}
			return nil
		}
		_, err := g.sources.MakeFolder(t.Context(), g.session, g.at(""), "new", "test")
		wantScan(g, "make a folder", err)
		g.cloud.Answer, g.cloud.Fault = nil, nil
		g.work(t)
		g.at("new")
	})
	t.Run("one with a file from the last moment", func(t *testing.T) {
		g := inNextcloud(t, map[string]string{"a.jpg": "a"})
		made := g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "new", "test"))
		g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 hour'`)
		g.cloud.Answer = func(request, _ string, do func() error) error {
			if request == "restore" {
				return nextcloud.ErrDAVForbidden
			}
			g.write("new/late.txt", "late")
			return do()
		}
		wantScan(g, "take back the folder", g.undo(made.Change))
		g.cloud.Answer = nil
		g.wantFiles(map[string]string{"a.jpg": "a", trash + "new/late.txt": "late"})
	})
}

// Somebody disconnects their account while nobody knows what becomes of a photo, and then
// somebody else connects it. For the gallery the files are the same, so nothing else happens
// to the photo, and a scan of the other person finds out where it is.
func TestTheAccountBelongsToSomebodyElseMeanwhile(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})
	photo := g.photo("in/a.jpg")
	g.cloud.Answer = func(_, _ string, _ func() error) error { return errLost }
	g.filed(to(g.at("to")), 0, 0, map[string]string{photo: "no_answer"}, photo)
	g.cloud.Answer = nil
	if err := g.people.RevokeNextcloudConnector(t.Context(), g.session, g.account, "test"); err != nil {
		t.Fatal(err)
	}
	friend := g.person(t, "friend", "admin", "owner")
	account, err := source.SignInForTest(t, g.pool, g.people, friend)
	if err != nil {
		t.Fatal(err)
	}
	if account == g.account {
		t.Fatal("the account is still that of the first person")
	}
	added, err := g.sources.CreateGrant(t.Context(), friend, source.CreateGrantInput{ConnectorAccountID: account, LibraryID: g.library, RootPath: cloudFolder}, "test")
	if err != nil {
		t.Fatal(err)
	}
	moving := `SELECT carlina.is_moving($1::uuid, $2)::text`
	for _, place := range []string{"in/a.jpg", "to/a.jpg"} {
		if is := g.text(moving, added.Grant.ID, g.path(place)); is != "true" {
			t.Errorf("for the other person, %s is moving: %s", place, is)
		}
	}
	g.overdue()
	g.scan(t)
	g.wantOpenMoves("after a scan of the other person", 0)
}

// What is in the trash of Nextcloud is deleted for good only there.
func TestNothingInNextcloudIsDeletedForGood(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "b.jpg": "b"})
	photo := g.photo("in/a.jpg")
	if _, err := g.trashFolder(g.at("in"), 1, 0); err != nil {
		t.Fatal(err)
	}
	g.longInTrash(photo)
	if err := g.purge(photo); !errors.Is(err, managedpurge.ErrNotEligible) {
		t.Errorf("delete a photo for good: %v", err)
	}
	// The database does not allow it either.
	if _, err := g.pool.Exec(t.Context(), `
		SELECT carlina.check_purge_of_file(photo.asset_id, photo.library_id, photo.current_revision_id, 'trashed', photo.lifecycle_generation,
			rule.generation, hold.generation, $2::uuid, $3::uuid)
		FROM carlina.assets AS photo JOIN carlina.retention_library_policy_states AS rule USING (library_id)
		JOIN carlina.asset_retention_hold_states AS hold USING (asset_id) WHERE photo.asset_id = $1::uuid`,
		photo, g.session.User.ID, g.session.ID); err == nil {
		t.Error("the database lets somebody delete it for good")
	}
	g.wantFiles(map[string]string{"b.jpg": "b", trash + "in/a.jpg": "a"})
}

// A photo that went to the trash alone comes back into its folder, also if that has another
// name by now.
func TestAPhotoWhoseFolderHasAnotherName(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/deep/a.jpg": "a", "in/deep/b.jpg": "b"})
	photos := g.filesOf(g.source)
	photo := photoOf(g, photos["in/deep/a.jpg"])
	g.move(photo, sourcemutation.Trash)
	g.wantState(photo, "trashed completed")
	g.made(g.changeFolder(g.at("in"), "out", ""))
	g.move(photo, sourcemutation.Restore)
	g.wantState(photo, "active completed")
	g.wantFiles(map[string]string{"in/deep/a.jpg": "a", "out/deep/b.jpg": "b"})
	g.samePhotos("back", photos, map[string]string{"in/deep/a.jpg": "in/deep/a.jpg", "in/deep/b.jpg": "out/deep/b.jpg"})
}

// What is in Nextcloud belongs to one person. Nobody else changes it from here, whatever
// they may do in the library, and the pages do not offer it to them.
func TestWhoMayChangeFilesInNextcloud(t *testing.T) {
	g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})
	photo, folder, target := g.photo("in/a.jpg"), g.at("in"), g.at("to")
	lists := photolist.New(g.pool)
	check := func(name string, session identity.Session, rights photolist.FolderRights, folders, photos, renames string) {
		t.Helper()
		found, err := lists.Folder(t.Context(), session.User.ID, folder)
		if err != nil || found.FolderRights != rights {
			t.Errorf("%s has the rights %+v, %v, want %+v", name, found.FolderRights, err, rights)
		}
		details, err := lists.Details(t.Context(), session.User.ID, photo)
		if err != nil || details.May.Files != (renames == "") {
			t.Errorf("%s may move the photo: %+v, %v", name, details.May, err)
		}
		if folders == "done" {
			return
		}
		_, err = g.sources.MakeFolder(t.Context(), session, folder, "new", "test")
		g.wantReason(name+" makes a folder", err, folders)
		_, err = g.sources.ChangeFolder(t.Context(), session, folder, "new", "", "test")
		g.wantReason(name+" renames a folder", err, folders)
		_, err = g.sources.TrashFolder(t.Context(), session, folder, source.Confirmed{}, "test")
		g.wantReason(name+" deletes a folder", err, folders)
		result, err := g.changePhotos(t.Context(), session, `{"rename":{"name":"new"}}`, photo)
		if got := ""; err != nil || len(result.Refused) > 0 {
			if len(result.Refused) > 0 {
				got = result.Refused[0].Reason
			}
			if err != nil || got != renames {
				t.Errorf("%s renames a photo: %q, %v, want %q", name, got, err, renames)
			}
		}
		if _, err := g.changePhotos(t.Context(), session, to(target), photo); (err == nil) != (photos == "") {
			t.Errorf("%s moves a photo: %v", name, err)
		}
	}
	all := photolist.FolderRights{MayChange: true, MayReceive: true}
	check("the person themselves", g.session, all, "done", "", "")
	check("another owner of the library", g.person(t, "friend", "admin", "owner"), photolist.FolderRights{}, "forbidden", "not allowed", "other_nextcloud")
	check("somebody who adds photos", g.person(t, "helper", "user", "contributor"), photolist.FolderRights{}, "forbidden", "not allowed", "other_nextcloud")
	check("somebody who looks", g.person(t, "guest", "user", "viewer"), photolist.FolderRights{}, "forbidden", "not allowed", "not_allowed")
	g.wantFiles(map[string]string{"in/a.jpg": "a", "to/b.jpg": "b"})

	// Whoever only adds photos can move their own, but no folders.
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'contributor' WHERE library_id = $1::uuid AND user_id = $2::uuid`, g.library, g.session.User.ID)
	check("the person as a contributor", g.session, photolist.FolderRights{MayReceive: true}, "forbidden", "", "")
	g.wantFiles(map[string]string{"to/new.jpg": "a", "to/b.jpg": "b"})

	// Nextcloud says which files they may not move.
	g.exec(t, `UPDATE carlina.source_objects SET permissions = 'SRG'`)
	if details, err := lists.Details(t.Context(), g.session.User.ID, photo); err != nil || details.May.Files {
		t.Errorf("a file that may only be read: %+v, %v", details.May, err)
	}
	g.filed(`{"rename":{"name":"a"}}`, 0, 0, map[string]string{photo: "read_only"}, photo)

	if manages, err := g.sources.ManagesFiles(t.Context()); err != nil || !manages {
		t.Errorf("the pages know nothing of it: %t, %v", manages, err)
	}
	if err := g.purge(photo); err == nil {
		t.Error("the gallery deletes a file in Nextcloud for good")
	}
}

// Many photos take one request each, one after another, and a few more for all of them.
func TestManyPhotosMoveInNextcloud(t *testing.T) {
	const count = 60
	files := map[string]string{"to/x.jpg": "x"}
	for number := range count {
		files[fmt.Sprintf("in/%03d.jpg", number)] = "photo"
	}
	g := inNextcloud(t, files)
	photos := g.filesOf(g.source)
	var chosen []string
	places := same("to/x.jpg")
	for place, file := range photos {
		if name, inside := strings.CutPrefix(place, "in/"); inside {
			chosen, places[place] = append(chosen, photoOf(g, file)), "to/"+name
		}
	}
	var together atomic.Int32
	g.cloud.Requests()
	g.cloud.Answer = func(_, _ string, do func() error) error {
		if together.Add(1) > 1 {
			t.Error("two requests at once")
		}
		defer together.Add(-1)
		time.Sleep(time.Millisecond)
		return do()
	}
	started := time.Now()
	moved := g.filed(to(g.at("to")), count, 0, map[string]string{}, chosen...)
	requests := map[string]int{}
	for _, request := range g.cloud.Requests() {
		kind, _, _ := strings.Cut(request, " ")
		requests[kind]++
	}
	t.Logf("%d photos have moved in %v with %v", count, time.Since(started), requests)
	if want := map[string]int{"move": count, "list": 2, "stat": 2}; !maps.Equal(requests, want) {
		t.Errorf("the requests are %v, want %v", requests, want)
	}
	g.samePhotos("moved", photos, places)
	g.takenBack(moved.ID, count)
	g.samePhotos("back", photos, same(slices.Collect(maps.Keys(photos))...))

	// Once Nextcloud does not answer, the gallery leaves it alone.
	g.cloud.Requests()
	g.cloud.Answer = func(_, _ string, _ func() error) error { return errLost }
	result, err := g.changePhotos(t.Context(), g.session, to(g.at("to")), chosen...)
	reasons := map[string]int{}
	for _, refused := range result.Refused {
		reasons[refused.Reason]++
	}
	if want := map[string]int{"no_answer": 1, "unreachable": count - 1}; err != nil || !maps.Equal(reasons, want) {
		t.Errorf("without an answer: %v, %v, want %v", reasons, err, want)
	}
	if asked := g.cloud.Requests(); len(asked) > 10 {
		t.Errorf("it goes on asking: %v", asked)
	}
}

// Somebody saves something in a folder while it goes to the trash. So it comes back, unless
// its place is taken by then or Nextcloud has stopped answering.
func TestAFileComesIntoAFolderOnItsWayToTheTrash(t *testing.T) {
	for _, when := range []string{"and it goes back", "and its place is taken", "and the answer is lost"} {
		t.Run(when, func(t *testing.T) {
			g := inNextcloud(t, map[string]string{"in/a.jpg": "a", "c.jpg": "c"})
			photos := g.filesOf(g.source)
			want := map[string]string{trash + "in/a.jpg": "a", trash + "in/late.txt": "late", "c.jpg": "c"}
			g.cloud.Answer = func(request, _ string, do func() error) error {
				if request != "delete" {
					return do()
				}
				g.write("in/late.txt", "late")
				err := do()
				switch when {
				case "and its place is taken":
					g.write("in/other.txt", "of another folder")
					want["in/other.txt"] = "of another folder"
				case "and the answer is lost":
					err = errLost
				}
				return err
			}
			_, err := g.trashFolder(g.at("in"), 1, 0)
			g.cloud.Answer = nil
			g.wantOpenMoves("afterwards", 0)
			if when == "and it goes back" {
				var refused *source.FolderRefused
				if !errors.As(err, &refused) || refused.Reason != source.FolderNotConfirmed || refused.Contents != (source.FolderContents{Photos: 1, OtherFiles: 1}) {
					t.Errorf("a folder with one more file: %v, %+v", err, refused)
				}
				g.wantFiles(map[string]string{"in/a.jpg": "a", "in/late.txt": "late", "c.jpg": "c"})
				g.samePhotos("back", photos, same("in/a.jpg", "c.jpg"))
				return
			}
			g.wantReason("a folder that cannot go back", err, "in_trash")
			g.wantFiles(want)
			g.samePhotos("in the trash", photos, same("c.jpg"))

			// The log has it, so there is a way back.
			g.cloud.Remove(g.path("in/other.txt"))
			g.cloud.Remove(g.path("in"))
			g.wantReason("take back", g.undo(g.text(`SELECT change_id::text FROM carlina.change_log`)), "done")
			g.samePhotos("taken back", photos, same("in/a.jpg", "c.jpg"))
		})
	}
}
