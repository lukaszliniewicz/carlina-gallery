//go:build integration

package source_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestTheStatusOfASource(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		sourceID := g.server
		if where != "" {
			sourceID = g.nextcloud
		}
		if err := testsupport.SaveImportLimits(t.Context(), g.pool, 60, 1<<20); err != nil {
			t.Fatal(err)
		}
		want := func(when, want string) {
			t.Helper()
			status := g.status(t, sourceID)
			status.CheckedAt = nil
			status.ChangesAfterSeconds = nil
			document, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			if string(document) != want {
				t.Fatalf("%s: %s, want %s", when, document, want)
			}
		}
		want("before the first scan", `{"photos":0,"waiting":0,"failed":0}`)
		for index, name := range []string{"a.jpg", "trip/b.jpg", "trip/broken.jpg", "trip/large.jpg", "trip/note.txt", "movie.mp4"} {
			content := name
			if name == "trip/large.jpg" {
				content = strings.Repeat("x", 100)
			}
			g.save(t, where+name, content, index)
		}
		g.inspect = func(content string) error {
			if content == "trip/broken.jpg" {
				return &media.InspectionError{Code: "media.decode_failed"}
			}
			return nil
		}
		g.scan(t)
		const skipped = `"skipped":[{"reason":"too_large","count":1,"examples":["trip/large.jpg"]},{"reason":"unsupported","count":2,"examples":["movie.mp4","trip/note.txt"]}]`
		want("after the scan", `{"photos":0,"waiting":3,"failed":0,`+skipped+`}`)
		g.work(t)
		want("after the import", `{"photos":2,"waiting":0,"failed":1,`+skipped+`}`)
		if g.status(t, sourceID).CheckedAt == nil {
			t.Fatal("the source was never checked")
		}

		failed, err := g.sources.ListFailed(t.Context(), g.session, sourceID)
		if err != nil || len(failed) != 1 || failed[0].Name != "broken.jpg" || failed[0].Path != "trip/broken.jpg" || failed[0].Reason != "broken" || failed[0].FailedAt.IsZero() {
			t.Fatalf("the failed photos are %+v, %v", failed, err)
		}
		g.inspect = func(string) error { return nil }
		g.work(t)
		want("without a reason to try again", `{"photos":2,"waiting":0,"failed":1,`+skipped+`}`)
		if err := g.sources.RetryFailed(t.Context(), g.session, sourceID); err != nil {
			t.Fatal(err)
		}
		want("when somebody asks to try again", `{"photos":2,"waiting":1,"failed":0,`+skipped+`}`)
		g.later(t)
		g.work(t)
		want("after another try", `{"photos":3,"waiting":0,"failed":0,`+skipped+`}`)

		policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, sourceID, source.CreateSelectionPolicyInput{
			Definition: source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
				Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/trip"}}}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, sourceID, policy.Policy.ID, "test", nil); err != nil {
			t.Fatal(err)
		}
		want("without a folder", `{"photos":1,"waiting":0,"failed":0,"skipped":[{"reason":"unsupported","count":2,"examples":["movie.mp4","trip/note.txt"]}]}`)
	})
}

func TestTheNumbersFollowWhatHappens(t *testing.T) {
	g := newGallery(t)
	for age := range 5 {
		g.save(t, fmt.Sprintf("%d.jpg", age), "x", age)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- g.sources.RunScans(ctx, time.Millisecond, false, io.Discard) }()
	wait := func(photos, waiting int) {
		t.Helper()
		var status source.Status
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			sources, err := g.sources.ListBindings(t.Context(), g.session)
			if err != nil {
				t.Fatal(err)
			}
			status = sources[slices.IndexFunc(sources, func(binding source.Binding) bool { return binding.ID == g.server })].Status
			if status.Photos == photos && status.Waiting == waiting {
				return
			}
		}
		t.Fatalf("the status is %+v, want %d photos and %d waiting", status, photos, waiting)
	}
	wait(0, 5)
	g.fetch(t)
	g.read(t)
	g.save(t, "another.jpg", "x", 9)
	if err := g.sources.LookNow(t.Context(), g.session, g.server); err != nil {
		t.Fatal(err)
	}
	wait(5, 1)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Somebody tries the failed photos again while a worker counts them.
func TestACountDoesNotUndoARetry(t *testing.T) {
	g := newGallery(t)
	g.save(t, "broken.jpg", "x", 0)
	g.inspect = func(string) error { return &media.InspectionError{Code: "media.decode_failed"} }
	g.work(t)
	if status := g.status(t, g.server); status.Failed != 1 || status.Waiting != 0 {
		t.Fatalf("before the retry: %+v", status)
	}
	g.exec(t, `UPDATE carlina.source_bindings SET photos = 5`) // so there is something to write
	retry, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck
	var process int
	if err := retry.QueryRow(t.Context(), `
		SELECT pg_backend_pid() FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, g.server).Scan(&process); err != nil {
		t.Fatal(err)
	}
	counted := make(chan error, 1)
	go func() { counted <- g.sources.CountPhotos(t.Context()) }()
	for waits, deadline := false, time.Now().Add(20*time.Second); !waits; time.Sleep(5 * time.Millisecond) {
		if err := g.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, process).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the count does not wait for the retry")
		}
	}
	for _, statement := range []string{
		`UPDATE carlina.source_objects SET failed_etag = NULL, failure = NULL, failed_at = NULL WHERE name = 'broken.jpg'`,
		`UPDATE carlina.source_bindings SET waiting = 1, failed = 0 WHERE kind = 'local_readonly'`,
	} {
		if _, err := retry.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(retry.Commit(t.Context()), <-counted); err != nil {
		t.Fatal(err)
	}
	var waiting, failed int
	if err := g.pool.QueryRow(t.Context(), `
		SELECT waiting, failed FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, g.server).Scan(&waiting, &failed); err != nil {
		t.Fatal(err)
	}
	if waiting != 1 || failed != 0 {
		t.Fatalf("after the retry, %d photos are waiting and %d have failed", waiting, failed)
	}
}

// Whoever chooses the folder again still finds out why its photo could not come in.
func TestARetryLeavesOutWhatIsNotChosen(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "trip/b.jpg", "b", 1)
	g.inspect = func(string) error { return &media.InspectionError{Code: "media.decode_failed"} }
	g.work(t)
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/trip"}}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := g.sources.RetryFailed(t.Context(), g.session, g.server); err != nil {
		t.Fatal(err)
	}
	var failed string
	if err := g.pool.QueryRow(t.Context(), `
		SELECT string_agg(name, ' ') FROM carlina.source_objects WHERE failure IS NOT NULL`).Scan(&failed); err != nil || failed != "b.jpg" {
		t.Fatalf("the photos with a reason are %q, %v", failed, err)
	}
}

func TestASourceThatCannotBeCounted(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "cloud:b.jpg", "b", 0)
	g.scan(t)
	g.exec(t, `UPDATE carlina.source_folders SET skipped = '["unreadable"]' WHERE source_binding_id = '`+g.nextcloud+`'`)
	g.exec(t, `UPDATE carlina.source_bindings SET waiting = 0`)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var complaints strings.Builder
	done := make(chan error, 1)
	go func() { done <- g.sources.RunScans(ctx, time.Millisecond, false, &complaints) }()
	for waiting, deadline := 0, time.Now().Add(20*time.Second); waiting != 1; time.Sleep(10 * time.Millisecond) {
		if err := g.pool.QueryRow(t.Context(), `
			SELECT waiting FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, g.server).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the other source is not counted")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the scans ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	stop()
	if err := <-done; err != nil || strings.Count(complaints.String(), "counting photos failed") != 1 {
		t.Fatalf("the scans ended with %v and said %q", err, &complaints)
	}
}

// Names of files say something about people. Others see the numbers only.
func TestOnlyTheOwnerSeesNames(t *testing.T) {
	g := newGallery(t)
	g.save(t, "private/note.txt", "x", 0)
	g.save(t, "photo.jpg", "x", 0)
	g.cloud.Mkdir(cloudFolder + "/private")
	g.cloud.Fault = func(_, path string) error {
		if path == cloudFolder+"/private" {
			return nextcloud.ErrDAVForbidden
		}
		return nil
	}
	g.scan(t)
	if skipped := g.status(t, g.nextcloud).Skipped; len(skipped) != 1 || skipped[0].Reason != "not_permitted" || !slices.Equal(skipped[0].Examples, []string{"private"}) {
		t.Fatalf("left out in Nextcloud: %+v", skipped)
	}
	other := g.person(t, "manager", "admin", "owner")
	sources, err := g.sources.ListBindings(t.Context(), other)
	if err != nil || len(sources) != 1 || sources[0].Yours || sources[0].RootPath != "/" || sources[0].Status.Skipped != nil || sources[0].Status.Waiting != 1 {
		t.Fatalf("somebody else sees %+v, %v", sources, err)
	}
	// Adding the same folder once more leaves everything as it is.
	again := source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: "/"}
	if added, err := g.sources.CreateLocalBinding(t.Context(), other, again, "test"); err != nil || added.Created || added.Binding.Yours || added.Binding.Status.Skipped != nil {
		t.Fatalf("somebody else adds the folder and sees %+v, %v", added, err)
	}
	if added, err := g.sources.CreateLocalBinding(t.Context(), g.session, again, "test"); err != nil || added.Created || !added.Binding.Yours || len(added.Binding.Status.Skipped) != 1 {
		t.Fatalf("the owner adds the folder again and sees %+v, %v", added, err)
	}
	if sources, err := g.sources.ListBindings(t.Context(), g.session); err != nil || len(sources) != 2 || !sources[0].Yours || !sources[1].Yours {
		t.Fatalf("the owner sees %+v, %v", sources, err)
	}
	if _, err := g.sources.ListFailed(t.Context(), other, g.server); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("somebody else lists the failed photos: %v", err)
	}
	if err := g.sources.RetryFailed(t.Context(), g.person(t, "viewer", "user", "viewer"), g.server); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("a viewer tries failed photos again: %v", err)
	}
}

// A folder that cannot be read counts as one, whatever is in it.
func TestAFolderThatIsLeftOutHasItsOwnName(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may read everything")
	}
	g := newGallery(t)
	for _, name := range []string{"Holidays/private/a.jpg", "Holidays/private/b.jpg", "c.jpg"} {
		g.save(t, name, name, 0)
	}
	locked := filepath.Join(g.folder, "Holidays", "private")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	g.scan(t)
	if skipped := g.status(t, g.server).Skipped; len(skipped) != 1 || skipped[0].Reason != "not_permitted" || skipped[0].Count != 1 ||
		!slices.Equal(skipped[0].Examples, []string{"Holidays/private"}) {
		t.Fatalf("left out: %+v", skipped)
	}
}
