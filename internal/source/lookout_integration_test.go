//go:build integration

package source_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// startLooking runs the scans as the worker does, until the end of the test or until
// somebody calls stop.
func (g *changing) startLooking() (stop func()) {
	ctx, cancel := context.WithCancel(g.Context())
	done := make(chan error, 1)
	var complaints strings.Builder
	go func() { done <- g.sources.RunScans(ctx, 2*time.Second, false, &complaints) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil || complaints.Len() > 0 {
			g.Errorf("the scans ended with %v and said %q", err, &complaints)
		}
	})
	g.Cleanup(stop)
	return stop
}

func (g *changing) known() string {
	return g.text(`
		SELECT COALESCE(string_agg(path, ' ' ORDER BY path), '') FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active' AND absent_since IS NULL`, g.server)
}

func (g *changing) lastScan() string {
	return g.text(`SELECT COALESCE(scan_finished_at::text, '') FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, g.server)
}

// soon waits until the gallery knows these files, and no others.
func (g *changing) soon(when, want string) {
	g.Helper()
	began := time.Now()
	known := g.known()
	for ; known != want; known = g.known() {
		if time.Since(began) > 15*time.Second {
			g.Fatalf("%s, the gallery still knows %q, want %q", when, known, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	g.Logf("%s: %v", when, time.Since(began).Round(10*time.Millisecond))
}

// settled waits for the end of the scans that something has led to.
func (g *changing) settled() string {
	g.Helper()
	for last, since := "", time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if now := g.lastScan(); now != last {
			last, since = now, time.Now()
		} else if time.Since(since) > 4*time.Second {
			return last
		}
	}
}

func (g *changing) wantUnnoticed(want string) {
	g.Helper()
	status, err := json.Marshal(g.status(g.T, g.server))
	var fields map[string]any
	if err = errors.Join(err, json.Unmarshal(status, &fields)); err != nil {
		g.Fatal(err)
	}
	if got, _ := json.Marshal(fields["changes_after_seconds"]); string(got) != want {
		g.Fatalf("a change goes unnoticed for %s seconds, want %s", got, want)
	}
}

func TestChangesFromOutsideAppearSoon(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	g.write("trip/b.jpg", "b")
	g.wantUnnoticed("null")
	g.startLooking()
	g.soon("at the start", "/a.jpg /trip/b.jpg")
	g.settled()
	g.wantUnnoticed("0")

	g.write("c.jpg", "c")
	g.soon("after a new file", "/a.jpg /c.jpg /trip/b.jpg")
	g.write("new/deep/d.jpg", "d")
	g.soon("after a new folder", "/a.jpg /c.jpg /new/deep/d.jpg /trip/b.jpg")
	g.write("new/deep/e.jpg", "e")
	g.soon("after a file in the new folder", "/a.jpg /c.jpg /new/deep/d.jpg /new/deep/e.jpg /trip/b.jpg")
	g.rename("c.jpg", "new/c.jpg")
	g.soon("after a move", "/a.jpg /new/c.jpg /new/deep/d.jpg /new/deep/e.jpg /trip/b.jpg")
	g.rename("new", "old")
	g.soon("after another name for a folder", "/a.jpg /old/c.jpg /old/deep/d.jpg /old/deep/e.jpg /trip/b.jpg")
	g.write("old/deep/f.jpg", "f")
	g.soon("after a file in that folder", "/a.jpg /old/c.jpg /old/deep/d.jpg /old/deep/e.jpg /old/deep/f.jpg /trip/b.jpg")
	if err := os.RemoveAll(filepath.Join(g.folder, "old")); err != nil {
		t.Fatal(err)
	}
	g.soon("after a deleted folder", "/a.jpg /trip/b.jpg")
	g.write("a.jpg", "edited")
	for deadline := time.Now().Add(15 * time.Second); g.text(`SELECT content_length::text FROM carlina.source_objects WHERE path = '/a.jpg'`) != "6"; {
		if time.Now().After(deadline) {
			t.Fatal("nobody notices that a file was edited")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// While the worker was away, nobody could say what happened.
func TestAWorkerBeginsWithALook(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	stop := g.startLooking()
	g.soon("at the start", "/a.jpg")
	g.settled()
	stop()
	g.write("b.jpg", "b")
	g.startLooking()
	g.soon("after another start", "/a.jpg /b.jpg")
}

func TestALongCopy(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	g.startLooking()
	g.soon("at the start", "/a.jpg")
	g.settled()

	slow, err := os.Create(filepath.Join(g.folder, "slow.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close() //nolint:errcheck
	scans, early, copied := map[string]bool{}, 0, 0
	for began := time.Now(); time.Since(began) < 14*time.Second; time.Sleep(100 * time.Millisecond) {
		if _, err := slow.WriteString("some more"); err != nil {
			t.Fatal(err)
		}
		copied++
		g.write("copy-"+strconv.Itoa(copied)+".jpg", "x") // In a folder that is watched, so that it never gets quiet.
		known := g.known()
		if strings.Contains(known, "slow.jpg") {
			t.Fatal("a file is known before it is complete")
		}
		early = max(early, strings.Count(known, "/copy-"))
		scans[g.lastScan()] = true
	}
	if early == 0 || early == copied {
		t.Fatalf("%d of %d photos were known before the end", early, copied)
	}
	// The first one is from before.
	if len(scans) > 5 {
		t.Fatalf("there were %d scans during the copy", len(scans)-1)
	}
	if err := slow.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); strings.Count(g.known(), ".jpg") != copied+2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after the copy, the gallery knows %s", g.known())
		}
	}
	if length := g.text(`SELECT content_length::text FROM carlina.source_objects WHERE path = '/slow.jpg'`); length != strconv.Itoa(9*copied) {
		t.Fatalf("the slow file has %s bytes, want %d", length, 9*copied)
	}
}

func TestWhatNeedsNoScan(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	g.write("private/b.jpg", "b")
	g.write("sold/e.jpg", "e")
	choose := func(rules ...source.SelectionRule) {
		t.Helper()
		policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
			Definition: source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive, Rules: rules}}, "test")
		if err == nil {
			_, err = g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", nil)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	choose(source.SelectionRule{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/private"})
	g.startLooking()
	g.soon("at the start", "/a.jpg /private/b.jpg /sold/e.jpg")
	g.settled()
	elsewhere := filepath.Join(t.TempDir(), "sold")
	if err := os.Rename(filepath.Join(g.folder, "sold"), elsewhere); err != nil {
		t.Fatal(err)
	}
	g.soon("without a folder", "/a.jpg /private/b.jpg")
	before := g.settled()

	if err := os.WriteFile(filepath.Join(elsewhere, "f.jpg"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.write("notes.txt", "x")
	g.write("c.jpg.part", "x")
	g.write("private/c.jpg", "x")
	g.write(".carlina-trash/d.jpg", "x")
	if after := g.settled(); after != before {
		t.Fatal("there was a scan for something that no scan can see")
	}
	choose()
	g.soon("after another choice", "/a.jpg /private/b.jpg /private/c.jpg")
	g.settled()
	g.write("private/d.jpg", "x")
	g.soon("after a file in a folder that is chosen now", "/a.jpg /private/b.jpg /private/c.jpg /private/d.jpg")
}

// Each source that somebody has removed would cost one of the few that a user may have.
func TestWatchesEndWithTheirSource(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	stop := g.startLooking()
	other := g.inAnotherLibrary(t, "others", "/")
	g.soon("at the start", "/a.jpg")
	g.settled()
	if watching := openInotify(t); watching != 2 {
		t.Fatalf("%d folders are watched, want 2", watching)
	}
	if err := g.sources.RevokeBinding(t.Context(), g.session, other, "test"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); openInotify(t) != 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the folder of a source that is gone is still watched")
		}
	}
	stop()
	if watching := openInotify(t); watching != 0 {
		t.Fatalf("%d folders are watched after the end", watching)
	}
}

func openInotify(t *testing.T) (number int) {
	t.Helper()
	open, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range open {
		if target, _ := os.Readlink("/proc/self/fd/" + file.Name()); strings.Contains(target, "inotify") {
			number++
		}
	}
	return number
}

func TestTooManyFoldersToWatch(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	g.write("trip/b.jpg", "b")
	source.WatchAtMost(t, 1)
	g.startLooking()
	g.soon("at the start", "/a.jpg /trip/b.jpg")
	g.settled()
	g.wantUnnoticed("10")
	g.write("c.jpg", "c")
	g.soon("without watches", "/a.jpg /c.jpg /trip/b.jpg")
}

// If the gallery may not read a folder, the one above says when that changes. Above the
// whole source there is none, so then only frequent scans can find it out.
func TestAFolderThatNobodyMayWatch(t *testing.T) {
	for folder, unnoticed := range map[string]string{"": "10", "trip": "0"} {
		g := newChanging(t)
		g.write("a.jpg", "a")
		g.write("trip/b.jpg", "b")
		source.ForbidWatching(t, filepath.Join(g.folder, folder))
		stop := g.startLooking()
		g.soon("at the start", "/a.jpg /trip/b.jpg")
		g.settled()
		g.wantUnnoticed(unnoticed)
		stop()
	}
}

func TestADriveThatComesBack(t *testing.T) {
	for _, place := range []bool{false, true} {
		g := newChanging(t)
		g.write("a.jpg", "a")
		g.write("trip/b.jpg", "b")
		stop := g.startLooking()
		g.soon("at the start", "/a.jpg /trip/b.jpg")
		g.settled()
		g.takeAway(place)
		for deadline := time.Now().Add(15 * time.Second); g.status(t, g.server).Unavailable == nil; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("nobody notices that the drive is gone")
			}
		}
		g.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = clock_timestamp() - interval '1 day', next_scan_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid`, g.server)
		if after := g.settled(); g.text(`
			SELECT (next_scan_at < clock_timestamp() + interval '1 minute')::text FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, g.server) != "true" {
			t.Fatalf("after %s, the next look is too late", after)
		}
		g.bringBack()
		g.write("trip/c.jpg", "c")
		g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE source_binding_id = $1::uuid`, g.server)
		g.soon("when the drive is back", "/a.jpg /trip/b.jpg /trip/c.jpg")
		g.settled()
		g.write("trip/d.jpg", "d")
		g.soon("after a file on that drive", "/a.jpg /trip/b.jpg /trip/c.jpg /trip/d.jpg")
		stop()
	}
}

// In a large library, a scan for each change would never leave the disk alone.
func TestARestBetweenScans(t *testing.T) {
	g := newChanging(t)
	g.write("a.jpg", "a")
	g.startLooking()
	g.soon("at the start", "/a.jpg")
	g.settled()
	g.moment.duringScan(g.server, 3, func() { time.Sleep(800 * time.Millisecond) })
	before := g.lastScan()
	g.write("b.jpg", "b")
	g.soon("after a file", "/a.jpg /b.jpg")
	for g.lastScan() == before {
		time.Sleep(10 * time.Millisecond)
	}
	began := time.Now()
	g.write("c.jpg", "c")
	g.soon("after another one", "/a.jpg /b.jpg /c.jpg")
	if waited := time.Since(began); waited < 5*time.Second {
		t.Fatalf("the next scan came %v after a scan of 0.8 seconds", waited)
	}
}
