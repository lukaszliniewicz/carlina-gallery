//go:build integration

package source_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestPhotosComeInNewestFirst(t *testing.T) {
	g := newGallery(t)
	want := make(map[string]string)
	for age := range 100 {
		name := fmt.Sprintf("%d/photo%02d.jpg", age%3, age)
		g.save(t, name, name, age)
		want[name] = name
	}
	g.scan(t)
	if _, err := g.sources.TopUpImports(t.Context()); err != nil {
		t.Fatal(err)
	}
	queued := func() []string {
		rows, err := g.pool.Query(t.Context(), `
			SELECT file.name FROM carlina.jobs AS job
			JOIN carlina.source_materializations AS import ON import.materialization_job_id = job.job_id
			JOIN carlina.source_objects AS file ON file.source_object_id = import.source_object_id
			ORDER BY job.priority DESC, job.available_at, job.created_at`)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	names := queued()
	if len(names) != 60 || names[0] != "photo99.jpg" || !slices.IsSortedFunc(names, func(a, b string) int { return strings.Compare(b, a) }) {
		t.Fatalf("%d photos are queued, in the order %v", len(names), names)
	}
	if _, err := g.sources.TopUpImports(t.Context()); err != nil || len(queued()) != 60 {
		t.Fatalf("%d photos are queued after another look, %v", len(queued()), err)
	}
	g.work(t)
	g.wantPhotos(t, want)
	if left := number(t, g, `SELECT count(*) FROM carlina.jobs WHERE state NOT IN ('succeeded', 'cancelled')`); left != 0 {
		t.Fatalf("%d jobs are left", left)
	}
}

func TestAnEditedPhotoKeepsItsPictureUntilTheNewOneIsReady(t *testing.T) {
	for _, name := range []string{"photo.jpg", "cloud:photo.jpg"} {
		t.Run(strings.TrimSuffix(name, ":photo.jpg"), func(t *testing.T) {
			g := newGallery(t)
			g.save(t, name, "first", 0)
			g.work(t)
			g.wantPhotos(t, map[string]string{name: "first"})

			g.save(t, name, "second", 1)
			g.scan(t)
			g.wantPhotos(t, map[string]string{name: "first"})
			g.fetch(t)
			g.wantPhotos(t, map[string]string{name: "first"})
			g.read(t)
			g.wantPhotos(t, map[string]string{name: "second"})

			// The new content is broken, so the old picture stays.
			g.inspect = func(string) error { return &media.InspectionError{Code: "media.decode_failed"} }
			g.save(t, name, "third", 2)
			g.work(t)
			g.wantPhotos(t, map[string]string{name: "second"})
			g.wantFailures(t, map[string]string{"photo.jpg": "broken"})
			if photos := number(t, g, `SELECT count(*) FROM carlina.assets`); photos != 1 {
				t.Fatalf("one file made %d photos", photos)
			}
		})
	}
}

// Somebody edits a photo and undoes that. It keeps the place that a person gave
// it all the time, and has the keywords that are in the file at the moment.
func TestAnEditIsUndone(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "lake #Lake", 0)
	g.work(t)
	var photo string
	person := photochanges.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, RequestID: "place"}
	if err := g.pool.QueryRow(t.Context(), `SELECT csrf_hash, asset_id::text FROM carlina.sessions, carlina.assets WHERE session_id = $1::uuid`,
		person.SessionID).Scan(&person.CSRFHash, &photo); err != nil {
		t.Fatal(err)
	}
	change, err := photochanges.Parse([]byte(`{"location":{"latitude":48.5,"longitude":9.25}}`))
	if err != nil {
		t.Fatal(err)
	}
	service := photochanges.New(g.pool, photolist.New(g.pool), nil, nil, slog.New(slog.DiscardHandler))
	if result, err := service.Apply(t.Context(), person, photolist.Which{Photos: []string{photo}}, change, func(photochanges.Progress) {}); err != nil || result.Changed != 1 {
		t.Fatalf("%+v, %v", result, err)
	}
	for age, step := range []struct {
		content  string
		keywords int
	}{{"lake #Lake", 1}, {"lake in black and white", 0}, {"lake #Lake", 1}} {
		g.save(t, "photo.jpg", step.content, age)
		g.work(t)
		g.wantPhotos(t, map[string]string{"photo.jpg": step.content})
		if shown := number(t, g, `
			SELECT count(*) FROM carlina.assets AS photo
			JOIN carlina.asset_locations AS place ON place.revision_id = photo.current_revision_id
			WHERE ST_Y(place.point) = 48.5`); shown != 1 {
			t.Errorf("%q has lost its place", step.content)
		}
		if tags := number(t, g, `SELECT count(*) FROM carlina.photo_tags`); tags != step.keywords {
			t.Errorf("%q has %d keywords, want %d", step.content, tags, step.keywords)
		}
	}
}

// The edit is fetched, and undone before anybody has read it.
func TestAnEditIsUndoneBeforeItIsRead(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "first", 0)
	g.work(t)
	g.save(t, "photo.jpg", "edited", 1)
	g.scan(t)
	g.fetch(t)
	g.save(t, "photo.jpg", "first", 2)
	g.scan(t)
	g.later(t)
	g.fetch(t)
	g.read(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "first"})
	g.work(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "first"})
	g.wantFailures(t, map[string]string{})
}

func TestTheSameContentMakesNoNewVersion(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "content", 0)
	g.save(t, "cloud:photo.jpg", "content", 0)
	g.work(t)
	reads := number(t, g, `SELECT count(*) FROM carlina.jobs WHERE queue = 'media'`)
	g.save(t, "photo.jpg", "content", 5)
	g.save(t, "cloud:photo.jpg", "content", 5)
	g.work(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "content", "cloud:photo.jpg": "content"})
	if versions := number(t, g, `SELECT count(*) FROM carlina.asset_revisions`); versions != 2 {
		t.Fatalf("there are %d versions of two photos", versions)
	}
	if after := number(t, g, `SELECT count(*) FROM carlina.jobs WHERE queue = 'media'`); after != reads {
		t.Fatalf("photos with the same content were read again: %d jobs instead of %d", after, reads)
	}
	if waiting := number(t, g, `SELECT count(*) FROM carlina.source_objects WHERE handled_version IS DISTINCT FROM version`); waiting != 0 {
		t.Fatalf("%d photos still wait", waiting)
	}
}

// Somebody has copied a photo and given the copy another ending. The content is the
// same, and each of the two photos has its own type all the same.
func TestACopyWithAnotherEndingComesInAsWell(t *testing.T) {
	g := newGallery(t)
	want := map[string]string{"photo.nef": "image/x-carlina-nef", "copy.raw": "image/x-carlina-raw"}
	for name := range want {
		if err := os.WriteFile(filepath.Join(g.folder, name), []byte("MM\x00*a photo from a Nikon"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g.save(t, "photo.jpg", "another one", 0)
	g.scan(t)
	for range 3 {
		g.later(t)
		g.fetch(t)
		g.read(t)
	}
	g.wantFailures(t, map[string]string{})
	if photos := g.photos(t); len(photos) != 3 || photos["photo.nef"] != photos["copy.raw"] {
		t.Fatalf("the gallery shows %v, want all three photos", photos)
	}
	store, err := storage.NewLocalStore("library-test.originals", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalog(g.pool, []storage.ObjectStore{store}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, mediaType := range want {
		var photo string
		if err := g.pool.QueryRow(t.Context(), `
			SELECT mapped.asset_id::text FROM carlina.source_assets AS mapped
			JOIN carlina.source_objects AS file USING (source_object_id) WHERE file.name = $1`, name).Scan(&photo); err != nil {
			t.Fatal(err)
		}
		original, _, err := browser.AuthorizeSourceOriginal(t.Context(), g.session.User.ID, photo, catalog.ByteRange{})
		if err != nil || original.Delivery.MediaType != mediaType || original.Delivery.Filename != name {
			t.Errorf("the original of %s is %+v, %v, want the type %s", name, original.Delivery, err, mediaType)
		}
	}
}

// A photo that cannot be read is given up after some attempts, without holding
// up the others. It gets another chance when it changes or somebody asks.
func TestABrokenPhotoIsGivenUp(t *testing.T) {
	g := newGallery(t)
	attempts := 0
	g.inspect = func(content string) error {
		if content == "broken" {
			attempts++
			return errors.New("the program that reads photos crashed")
		}
		return nil
	}
	g.save(t, "broken.jpg", "broken", 10)
	g.save(t, "good.jpg", "good", 0)
	if err := os.WriteFile(filepath.Join(g.folder, "text.jpg"), []byte("this is no photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"good.jpg": "good"})
	g.wantFailures(t, map[string]string{"broken.jpg": "broken", "text.jpg": "broken"})
	if attempts != 5 {
		t.Fatalf("tried %d times, want 5", attempts)
	}
	g.work(t)
	if attempts != 5 {
		t.Fatalf("tried again %d times without a reason", attempts-5)
	}

	if err := g.sources.RetryFailed(t.Context(), g.session, g.server); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	if attempts != 10 {
		t.Fatalf("tried %d times after somebody asked, want 5", attempts-5)
	}
	g.save(t, "broken.jpg", "repaired", 11)
	g.work(t)
	g.wantPhotos(t, map[string]string{"good.jpg": "good", "broken.jpg": "repaired"})
	g.wantFailures(t, map[string]string{"text.jpg": "broken"})
}

// Nextcloud restarts while photos come in. The other source goes on.
func TestAnOutageUsesUpNoAttempts(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:photo.jpg", "cloud", 0)
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	unreachable := errors.New("503 Service Unavailable")
	g.cloud.Fault = func(string, string) error { return unreachable }
	for range 20 {
		g.later(t)
		g.fetch(t)
	}
	g.read(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "server"})
	g.wantFailures(t, map[string]string{})
	if failures := number(t, g, `SELECT sum(failure_count) FROM carlina.jobs`); failures != 0 {
		t.Fatalf("the outage used up %d attempts", failures)
	}
	g.cloud.Fault = nil
	g.work(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "server", "cloud:photo.jpg": "cloud"})
}

func TestASourceThatDoesNotAnswerIsLeftAlone(t *testing.T) {
	g := newGallery(t)
	for number := range 20 {
		g.save(t, fmt.Sprintf("cloud:photo%02d.jpg", number), "cloud", number)
	}
	g.scan(t)
	g.cloud.Fault = func(string, string) error { return errors.New("no route to host") }
	g.cloud.Requests()
	g.fetch(t)
	if requests := g.cloud.Requests(); len(requests) > 4 {
		t.Fatalf("a server that is away was asked %d times: %v", len(requests), requests)
	}
}

// Nextcloud answers, but not for this file.
func TestAFileThatCannotBeReadIsGivenUp(t *testing.T) {
	for _, test := range []struct {
		fault  error
		reason string
		tries  int
	}{
		{errors.New("500 Internal Server Error"), "unreadable", 5},
		{nextcloud.ErrDAVForbidden, "not_permitted", 1},
		{nextcloud.ErrDAVNotFound, "not_found", 1},
		{nextcloud.ErrDAVPrecondition, "changed", 1},
	} {
		t.Run(test.reason, func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "cloud:bad.jpg", "bad", 1)
			g.save(t, "cloud:good.jpg", "good", 0)
			tries := 0
			g.cloud.Fault = func(request, path string) error {
				if request == "open" && strings.HasSuffix(path, "/bad.jpg") {
					tries++
					return test.fault
				}
				return nil
			}
			g.work(t)
			g.wantPhotos(t, map[string]string{"cloud:good.jpg": "good"})
			g.wantFailures(t, map[string]string{"bad.jpg": test.reason})
			if tries != test.tries {
				t.Fatalf("asked for the file %d times, want %d", tries, test.tries)
			}
		})
	}
}

// The gallery cannot ask for exactly this version of a file with a weak ETag.
func TestAFileWithAWeakETagIsGivenUp(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:photo.jpg", "cloud", 0)
	g.scan(t)
	g.exec(t, `UPDATE carlina.source_objects SET etag = 'W/"one"' WHERE name = 'photo.jpg'`)
	g.fetch(t)
	g.wantFailures(t, map[string]string{"photo.jpg": "unreadable"})
	g.later(t)
	if added, err := g.sources.TopUpImports(t.Context()); err != nil || added {
		t.Fatalf("the file is tried again: %t, %v", added, err)
	}
}

// Nextcloud gives a file another ETag, and a scan notices while the file is
// fetched with the old one.
func TestAnotherETagWhileAFileIsFetched(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:photo.jpg", "cloud", 0)
	g.scan(t)
	tries := 0
	g.cloud.Fault = func(request, _ string) error {
		if request != "open" {
			return nil
		}
		if tries++; tries > 1 {
			return nil
		}
		g.exec(t, `UPDATE carlina.source_objects SET etag = '"another"' WHERE name = 'photo.jpg'`)
		return nextcloud.ErrDAVPrecondition
	}
	g.fetch(t)
	g.wantFailures(t, map[string]string{})
	g.save(t, "cloud:photo.jpg", "cloud", 0)
	g.work(t)
	g.wantPhotos(t, map[string]string{"cloud:photo.jpg": "cloud"})
}

// A drive is unplugged between the scan and the import.
func TestAFolderThatIsAwayGivesUpNoPhoto(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	away := g.folder + "-away"
	if err := os.Rename(g.folder, away); err != nil {
		t.Fatal(err)
	}
	g.fetch(t)
	if err := os.Mkdir(g.folder, 0o700); err != nil {
		t.Fatal(err)
	}
	g.later(t)
	g.fetch(t)
	g.wantFailures(t, map[string]string{})
	if err := os.Remove(g.folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(away, g.folder); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "server"})
}

// The computer loses its power while a photo is fetched.
func TestAWorkerThatWasKilledUsesUpNoAttempts(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	if _, err := g.sources.TopUpImports(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if _, found, err := g.queue.Claim(t.Context(), "source", "killed"); err != nil || !found {
			t.Fatalf("claim the import: found=%t, %v", found, err)
		}
		g.exec(t, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE state = 'running'`)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"photo.jpg": "server"})
}

// Five times, the worker was gone while it read a photo.
func TestAPhotoThatStopsTheWorkerIsGivenUp(t *testing.T) {
	g := newGallery(t)
	photos, err := catalog.NewWithJobs(g.pool, g.queue)
	if err != nil {
		t.Fatal(err)
	}
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	g.fetch(t)
	for range 5 {
		g.later(t)
		if _, found, err := g.queue.Claim(t.Context(), "media", "killed"); err != nil || !found {
			t.Fatalf("claim the inspection: found=%t, %v", found, err)
		}
		g.exec(t, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE state = 'running'`)
		if _, err := photos.ReapExpiredInspections(t.Context(), 10); err != nil {
			t.Fatal(err)
		}
	}
	g.wantFailures(t, map[string]string{"photo.jpg": "interrupted"})
}

// Five times, the temporary copy of a photo was lost. The photo is not to blame.
func TestAPhotoWhoseCopyIsLostIsNotCalledBroken(t *testing.T) {
	g := newGallery(t)
	photos, err := catalog.NewWithJobs(g.pool, g.queue)
	if err != nil {
		t.Fatal(err)
	}
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	g.fetch(t)
	for range 5 {
		g.later(t)
		job, found, err := g.queue.Claim(t.Context(), "media", "unlucky")
		if err != nil || !found {
			t.Fatalf("claim the inspection: found=%t, %v", found, err)
		}
		if _, err := photos.FailInspection(t.Context(), job.CurrentLease(), media.InspectionVersion,
			jobs.Failure{Code: catalog.SourceInputLost, Message: "lost", Retryable: true}); err != nil {
			t.Fatal(err)
		}
	}
	g.wantFailures(t, map[string]string{"photo.jpg": "interrupted"})
}

// Whether a photo may come in is decided when it does.
func TestAPhotoThatIsNoLongerWantedDoesNotComeIn(t *testing.T) {
	g := newGallery(t)
	g.save(t, "holiday/photo.jpg", "holiday", 0)
	g.save(t, "private/photo.jpg", "private", 0)
	g.scan(t)
	if _, err := g.sources.TopUpImports(t.Context()); err != nil {
		t.Fatal(err)
	}
	choose := func(rules ...source.SelectionRule) {
		t.Helper()
		policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
			Definition: source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude,
				CaseMode: source.SelectionCaseSensitive, Rules: rules}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", nil); err != nil {
			t.Fatal(err)
		}
	}
	choose(source.SelectionRule{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/private"})
	g.work(t)
	g.wantPhotos(t, map[string]string{"holiday/photo.jpg": "holiday"})
	g.wantFailures(t, map[string]string{})
	choose()
	g.work(t)
	g.wantPhotos(t, map[string]string{"holiday/photo.jpg": "holiday", "private/photo.jpg": "private"})
}

func TestAPhotoThatIsTooLargeIsNotFetched(t *testing.T) {
	g := newGallery(t)
	limit := func(largest int64) {
		t.Helper()
		if err := testsupport.SaveImportLimits(t.Context(), g.pool, largest, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	g.save(t, "cloud:large.jpg", strings.Repeat("x", 100), 1)
	g.save(t, "cloud:small.jpg", "small", 0)
	limit(20)
	g.cloud.Requests()
	g.work(t)
	g.work(t)
	g.wantPhotos(t, map[string]string{"cloud:small.jpg": "small"})
	g.wantFailures(t, map[string]string{})
	if slices.Contains(g.cloud.Requests(), "open "+cloudFolder+"/large.jpg") {
		t.Fatal("a photo over the limit was fetched")
	}
	limit(1 << 20)
	g.fetch(t)
	g.read(t)
	g.wantPhotos(t, map[string]string{"cloud:small.jpg": "small", "cloud:large.jpg": strings.Repeat("x", 100)})
}

// Previews that are wanted later need the original again, whose temporary copy
// is gone by then.
func TestAnOriginalIsFetchedAgainForPreviews(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "server", 0)
	g.save(t, "cloud:photo.jpg", "cloud", 0)
	g.scan(t)
	g.fetch(t)
	want := map[string]string{"photo.jpg": "server", "cloud:photo.jpg": "cloud"}
	for _, state := range []string{"before it was read", "afterwards"} {
		// The database forgets the copies when it is restored from a backup.
		g.exec(t, `DELETE FROM carlina.source_input_holds`)
		g.exec(t, `DELETE FROM carlina.source_input_reservations`)
		g.exec(t, `DELETE FROM carlina.previews`)
		g.exec(t, `UPDATE carlina.jobs SET idempotency_key = NULL WHERE kind = 'media.preview'`)
		if _, err := previewsOf(g).TopUp(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			g.read(t)
			g.later(t)
			g.fetch(t)
			g.later(t)
		}
		if got := g.photos(t); len(got) != len(want) {
			t.Fatalf("%s: the gallery shows %v", state, got)
		}
		g.wantPhotos(t, want)
	}
}

// A photo of somebody who may no longer add photos stays, but nothing new comes.
func TestNothingComesInWithoutPermission(t *testing.T) {
	for name, change := range map[string]string{
		"disconnected": `UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()`,
		"no password":  `UPDATE carlina.connector_accounts SET state = 'reauthorization_required'`,
		"other server": `UPDATE carlina.settings SET value = value || '{"url": "https://other.example.com"}' WHERE topic = 'nextcloud'`,
		"only looks":   `UPDATE carlina.library_memberships SET role = 'viewer'`,
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "cloud:photo.jpg", "cloud", 0)
			g.scan(t)
			if _, err := g.sources.TopUpImports(t.Context()); err != nil {
				t.Fatal(err)
			}
			g.exec(t, change)
			g.cloud.Requests()
			for range 3 {
				g.later(t)
				g.fetch(t)
			}
			g.read(t)
			g.wantPhotos(t, map[string]string{})
			if requests := g.cloud.Requests(); len(requests) != 0 {
				t.Fatalf("the server was still asked: %v", requests)
			}
			if jobs := number(t, g, `SELECT count(*) FROM carlina.jobs WHERE kind = 'source.materialize' AND state <> 'cancelled'`); jobs != 0 {
				t.Fatalf("%d imports are left", jobs)
			}
		})
	}
}

// Photos were fetched while their owner could still add some.
func TestFetchedPhotosDoNotComeInWithoutPermission(t *testing.T) {
	for _, name := range []string{"photo.jpg", "cloud:photo.jpg"} {
		t.Run(strings.TrimSuffix(name, ":photo.jpg"), func(t *testing.T) {
			g := newGallery(t)
			g.save(t, name, "first", 0)
			g.scan(t)
			g.fetch(t)
			g.exec(t, `UPDATE carlina.library_memberships SET role = 'viewer'`)
			g.read(t)
			g.wantPhotos(t, map[string]string{})
			g.exec(t, `UPDATE carlina.library_memberships SET role = 'owner'`)
			g.work(t)
			g.wantPhotos(t, map[string]string{name: "first"})
			g.wantFailures(t, map[string]string{})
		})
	}
}

// The owner loses the permission after a look at the sources, and before photos are
// added to the queue.
func TestNoImportsAreAddedForAViewer(t *testing.T) {
	g := newGallery(t)
	g.save(t, "photo.jpg", "server", 0)
	g.scan(t)
	change, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer change.Rollback(context.Background()) //nolint:errcheck
	if _, err := change.Exec(t.Context(), `SELECT FROM carlina.source_bindings FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := g.sources.TopUpImports(t.Context())
		done <- err
	}()
	for number(t, g, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := change.Exec(t.Context(), `UPDATE carlina.library_memberships SET role = 'viewer'`); err != nil {
		t.Fatal(err)
	}
	if err := change.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if photos := number(t, g, `SELECT count(*) FROM carlina.assets`); photos != 0 {
		t.Fatalf("%d photos were added", photos)
	}
}

// Scans hold a connection each, and imports need one now and then. None of them
// may wait for a second one that only the others could give back.
func TestAFewConnectionsAreEnough(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 3, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	g := newGalleryIn(t, pool)
	want := make(map[string]string)
	for age := range 10 {
		for _, name := range []string{fmt.Sprintf("%d/photo.jpg", age), fmt.Sprintf("cloud:%d/photo.jpg", age)} {
			g.save(t, name, name, age)
			want[name] = name
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- g.sources.RunScans(ctx, time.Millisecond, false, io.Discard) }()
	for deadline := time.Now().Add(time.Minute); len(g.photos(t)) < len(want); {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d photos came in", len(g.photos(t)), len(want))
		}
		g.later(t)
		g.fetch(t)
		g.read(t)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.wantPhotos(t, want)
}
