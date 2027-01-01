//go:build integration

package previews

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type fixture struct {
	*testsupport.Gallery
	pool     *pgxpool.Pool
	queue    *jobs.Repository
	previews *Repository
	photos   int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 24, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Hour, RetryMax: time.Hour, ReapLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{Gallery: testsupport.NewGallery(t, pool, "photos"), pool: pool, queue: queue, previews: New(pool, queue)}
}

func (f *fixture) original() testsupport.Original {
	f.photos++
	return testsupport.Original{
		ObjectKey: fmt.Sprintf("originals/%d.jpg", f.photos), SHA256: fmt.Sprintf("%064x", f.photos), Bytes: 128, Width: 6000, Height: 4000,
	}
}

func (f *fixture) photo(t *testing.T) testsupport.Photo {
	t.Helper()
	return f.AddPhoto(t, f.original())
}

// request asks for one photo in its own transaction.
func (f *fixture) request(t *testing.T, photo testsupport.Photo, upTo media.PreviewSize, priority int16) State {
	t.Helper()
	return f.ask(t, func(tx pgx.Tx) (map[string]State, error) {
		return Request(t.Context(), tx, []string{photo.AssetID}, upTo, priority)
	})[photo.AssetID]
}

// administrator makes the owner of the gallery an administrator who is signed in.
func (f *fixture) administrator(t *testing.T) settings.Actor {
	t.Helper()
	f.exec(t, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1`, f.UserID)
	session := f.SignIn(t, f.UserID)
	return settings.Actor{UserID: session.UserID, SessionID: session.SessionID, RequestID: session.RequestID}
}

func (f *fixture) makeAgain(t *testing.T, photo testsupport.Photo) State {
	t.Helper()
	return f.ask(t, func(tx pgx.Tx) (map[string]State, error) {
		return MakeAgain(t.Context(), tx, []string{photo.AssetID})
	})[photo.AssetID]
}

func (f *fixture) ask(t *testing.T, ask func(pgx.Tx) (map[string]State, error)) (states map[string]State) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) (err error) {
		states, err = ask(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return states
}

func (f *fixture) claim(t *testing.T) jobs.Job {
	t.Helper()
	job, found, err := f.queue.ClaimKind(t.Context(), "media", JobKind, "test")
	if err != nil || !found {
		t.Fatalf("claim preview job: found=%t, %v", found, err)
	}
	return job
}

// load claims the next job and returns what it has to do.
func (f *fixture) load(t *testing.T) (jobs.Lease, Work) {
	t.Helper()
	job := f.claim(t)
	work, err := f.previews.Load(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	return job.CurrentLease(), work
}

// render stands for the worker: it returns pictures without writing files.
func (f *fixture) render(t *testing.T, work Work) []Picture {
	t.Helper()
	ids, err := f.previews.Reserve(t.Context(), work)
	if err != nil {
		t.Fatal(err)
	}
	pictures := make([]Picture, len(ids))
	for index, size := range work.Sizes {
		pictures[index] = Picture{ID: ids[index], Size: size, Width: 540, Height: 360, Bytes: 1000, SHA256: strings.Repeat("a", 64)}
	}
	return pictures
}

// make does everything that the queue holds for the next photo.
func (f *fixture) make(t *testing.T) jobs.Job {
	t.Helper()
	lease, work := f.load(t)
	job, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work))
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// shown returns the ID of every picture that a page would show.
func (f *fixture) shown(t *testing.T, photo testsupport.Photo) map[media.PreviewSize]string {
	t.Helper()
	shown := map[media.PreviewSize]string{}
	if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		sets, err := ForRevisions(t.Context(), tx, []string{photo.RevisionID})
		for size, preview := range map[media.PreviewSize]*Preview{
			media.PreviewSmall: sets[photo.RevisionID].Small, media.PreviewMedium: sets[photo.RevisionID].Medium, media.PreviewLarge: sets[photo.RevisionID].Large,
			media.PreviewFull: sets[photo.RevisionID].Full,
		} {
			if preview != nil {
				shown[size] = preview.ID
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return shown
}

func (f *fixture) count(t *testing.T, query string, arguments ...any) (count int) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), query, arguments...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// listed counts the files that are to be deleted after some days.
func (f *fixture) listed(t *testing.T, after string) int {
	t.Helper()
	return f.count(t, `
		SELECT count(*) FROM carlina.preview_files_to_delete
		WHERE delete_after BETWEEN now() + $1::interval - interval '1 minute' AND now() + $1::interval`, after)
}

func (f *fixture) exec(t *testing.T, statement string, arguments ...any) {
	t.Helper()
	testsupport.Exec(t, f.pool, statement, arguments...)
}

func sizes(shown map[media.PreviewSize]string) []media.PreviewSize {
	return slices.Sorted(maps.Keys(shown))
}

var (
	smallAndMedium = []media.PreviewSize{media.PreviewMedium, media.PreviewSmall}
	allSizes       = []media.PreviewSize{media.PreviewLarge, media.PreviewMedium, media.PreviewSmall}
)

func TestFileKeyIsTheKeyOfTheStore(t *testing.T) {
	f := newFixture(t)
	const id = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	for _, format := range []media.PreviewFormat{media.PreviewJPEG, media.PreviewJXL} {
		want, err := storage.PreviewObjectKey(id, format.Ending())
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := f.pool.QueryRow(t.Context(), `SELECT `+fileKey+` FROM (SELECT $1::uuid AS preview_id, $2::text AS format) AS preview`, id, format).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("key in SQL = %q, want %q", got, want)
		}
	}
}

func TestManyRequestsMakeOneJob(t *testing.T) {
	f := newFixture(t)
	photos := []testsupport.Photo{f.photo(t), f.photo(t), f.photo(t)}
	var group sync.WaitGroup
	for attempt := range 20 {
		group.Go(func() {
			ids := []string{photos[0].AssetID, photos[1].AssetID, photos[2].AssetID}
			if attempt%2 == 0 {
				slices.Reverse(ids)
			}
			upTo := media.PreviewMedium
			if attempt == 7 {
				upTo = media.PreviewLarge
			}
			err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				states, err := Request(t.Context(), tx, ids, upTo, PriorityNew+int16(attempt))
				if err == nil && len(states) != len(ids) {
					err = fmt.Errorf("%d states", len(states))
				}
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if got := f.count(t, `
		SELECT count(*) FROM carlina.jobs
		WHERE kind = 'media.preview' AND priority = $1 AND payload ->> 'large' = 'true'`, PriorityNew+19); got != 3 {
		t.Fatalf("%d jobs with the highest priority and the large preview, want 3", got)
	}
	if got := f.count(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.preview'`); got != 3 {
		t.Fatalf("%d jobs for 3 photos", got)
	}
}

func TestRequestKeepsTheOrderOfThePage(t *testing.T) {
	f := newFixture(t)
	first, second, third := f.photo(t), f.photo(t), f.photo(t)
	want := []string{third.AssetID, first.AssetID, second.AssetID}
	f.ask(t, func(tx pgx.Tx) (map[string]State, error) {
		return Request(t.Context(), tx, want, media.PreviewMedium, PriorityOpen)
	})
	for _, assetID := range want {
		if _, work := f.load(t); work.AssetID != assetID {
			t.Fatalf("photo %s came too early", work.AssetID)
		}
	}
}

// Somebody who scrolls through a new gallery asks for many photos in a few seconds,
// and looks at the last ones.
func TestWhatIsOnTheScreenComesFirst(t *testing.T) {
	f := newFixture(t)
	passed, below, seen := f.photo(t), f.photo(t), f.photo(t)
	f.request(t, passed, media.PreviewMedium, PriorityOpen)
	f.request(t, below, media.PreviewMedium, PriorityOpen)
	f.request(t, seen, media.PreviewMedium, PriorityOpen)
	written := func() (last time.Time) {
		t.Helper()
		if err := f.pool.QueryRow(t.Context(), `SELECT max(updated_at) FROM carlina.jobs`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		return last
	}
	before := written()
	f.request(t, passed, media.PreviewMedium, PriorityOpen)
	if !written().Equal(before) {
		t.Error("a page that asks again at once writes again")
	}
	// Some seconds later, somebody has gone back up.
	f.exec(t, `UPDATE carlina.jobs SET available_at = available_at + interval '4 seconds'`)
	f.request(t, passed, media.PreviewMedium, PriorityOpen)
	for _, photo := range []testsupport.Photo{passed, seen, below} {
		if _, work := f.load(t); work.AssetID != photo.AssetID {
			t.Fatalf("photo %s came too early", work.AssetID)
		}
	}
}

func TestRequestLeavesOutPhotosWithoutPreviews(t *testing.T) {
	f := newFixture(t)
	trashed, unread, withdrawn := f.photo(t), f.photo(t), f.AddFolderPhoto(t, f.original())
	f.SetTrashed(t, trashed.AssetID, true)
	f.exec(t, `UPDATE carlina.asset_revisions SET state = 'pending_metadata' WHERE revision_id = $1`, unread.RevisionID)
	f.WithdrawFolder(t)
	for name, photo := range map[string]testsupport.Photo{"trashed": trashed, "unread": unread, "withdrawn": withdrawn} {
		if state := f.request(t, photo, media.PreviewMedium, PriorityOpen); state != "" {
			t.Errorf("%s photo is %q", name, state)
		}
	}
	if got := f.count(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.preview'`); got != 0 {
		t.Fatalf("%d jobs", got)
	}
}

func TestPreviewsAreMadeOnceAndReplacedOnlyWhenReady(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	if state := f.request(t, photo, media.PreviewMedium, PriorityNew); state != Waiting {
		t.Fatalf("state = %q", state)
	}
	if job := f.make(t); job.State != jobs.StateSucceeded {
		t.Fatalf("job = %q", job.State)
	}
	before := f.shown(t, photo)
	if !slices.Equal(sizes(before), smallAndMedium) {
		t.Fatalf("shown = %v", before)
	}
	if got := f.count(t, `SELECT count(*) FROM carlina.preview_files_to_delete`); got != 0 {
		t.Fatalf("%d files to delete, want 0", got)
	}

	// Nothing is missing, so the next job has nothing to do.
	f.request(t, photo, media.PreviewMedium, PriorityOpen)
	lease, work := f.load(t)
	if len(work.Sizes) != 0 {
		t.Fatalf("made again: %v", work.Sizes)
	}
	if _, err := f.previews.Publish(t.Context(), lease, work, nil); err != nil {
		t.Fatal(err)
	}

	f.makeAgain(t, photo)
	lease, work = f.load(t)
	pictures := f.render(t, work)
	if !maps.Equal(f.shown(t, photo), before) {
		t.Fatal("the old pictures went away before the new ones were ready")
	}
	if _, err := f.previews.Publish(t.Context(), lease, work, pictures); err != nil {
		t.Fatal(err)
	}
	after := f.shown(t, photo)
	if after[media.PreviewSmall] != pictures[0].ID || after[media.PreviewMedium] != pictures[1].ID {
		t.Fatalf("shown = %v, want %v", after, pictures)
	}
	if got := f.listed(t, "7 days"); got != 2 {
		t.Fatalf("%d replaced files to delete in a week, want 2", got)
	}
}

func TestLargePreviewAddedWhileTheJobRuns(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	f.request(t, photo, media.PreviewMedium, PriorityNew)
	lease, work := f.load(t)
	if state := f.request(t, photo, media.PreviewLarge, PriorityOpen); state != Making {
		t.Fatalf("state = %q", state)
	}
	job, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work))
	if err != nil || job.State != jobs.StateQueued || job.Priority != PriorityOpen || job.FailureCount != 0 {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if got := sizes(f.shown(t, photo)); !slices.Equal(got, smallAndMedium) {
		t.Fatalf("shown = %v", got)
	}
	lease, work = f.load(t)
	if !slices.Equal(work.Sizes, []media.PreviewSize{media.PreviewLarge}) {
		t.Fatalf("still to make: %v", work.Sizes)
	}
	if job, err = f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil || job.State != jobs.StateSucceeded {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if got := sizes(f.shown(t, photo)); !slices.Equal(got, allSizes) {
		t.Fatalf("shown = %v", got)
	}
}

// Somebody looks closely at a RAW photo. What they get for that stays for a month, and does
// not count for anything that the settings say.
func TestAPictureInFullSizeIsForACloseLook(t *testing.T) {
	f := newFixture(t)
	actor := f.administrator(t)
	if err := f.previews.Save(t.Context(), actor, media.PreviewEncoding{Format: media.PreviewJXL, Quality: media.QualityBalanced}, false); err != nil {
		t.Fatal(err)
	}
	photo := f.photo(t)
	f.request(t, photo, media.PreviewLarge, PriorityOpen)
	f.make(t)
	f.request(t, photo, media.PreviewFull, PriorityOpen)
	lease, work := f.load(t)
	if !slices.Equal(work.Sizes, []media.PreviewSize{media.PreviewFull}) {
		t.Fatalf("the job makes %v", work.Sizes)
	}
	if _, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil {
		t.Fatal(err)
	}
	full := f.shown(t, photo)[media.PreviewFull]
	file, err := f.previews.Authorize(t.Context(), f.UserID, full)
	if err != nil || file.Format != media.PreviewJPEG || !strings.HasSuffix(file.ObjectKey, full+".jpg") {
		t.Fatalf("file = %+v, %v", file, err)
	}
	if status, err := f.previews.Status(t.Context()); err != nil || status.Others != 0 || status.Waiting != 0 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := f.previews.Choices(t.Context(), 1, false, true); err != nil {
		t.Fatal(err)
	}
	if err := f.previews.Remake(t.Context(), actor); err != nil {
		t.Fatal(err)
	}
	f.topUp(t)
	if lease, work = f.load(t); slices.Contains(work.Sizes, media.PreviewFull) || len(work.Sizes) != 3 {
		t.Fatalf("a new round makes %v", work.Sizes)
	}
	if _, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil {
		t.Fatal(err)
	}
	f.makeAgain(t, photo)
	if _, work = f.load(t); len(work.Sizes) != 4 {
		t.Fatalf("made again: %v", work.Sizes)
	}

	nothing := func(context.Context, string, string) error { return errors.New("no file is due yet") }
	for _, age := range []string{"29 days", "31 days"} {
		f.exec(t, `UPDATE carlina.previews SET created_at = now() - $1::interval`, age)
		if _, err := f.previews.CleanUp(t.Context(), time.Now().Add(time.Minute), nothing); err != nil {
			t.Fatal(err)
		}
		if got := f.count(t, `SELECT count(*) FROM carlina.previews WHERE size = 'full'`); (got == 1) != (age == "29 days") {
			t.Errorf("after %s, %d pictures in full size are there", age, got)
		}
	}
	if got := f.shown(t, photo); len(got) != 3 {
		t.Errorf("shown = %v", got)
	}
}

// The new version may be too large to make its previews while it is read.
func TestANewVersionWithoutPicturesKeepsTheLargePreview(t *testing.T) {
	for upTo, want := range map[media.PreviewSize][]media.PreviewSize{media.PreviewFull: allSizes, media.PreviewLarge: allSizes, media.PreviewMedium: smallAndMedium} {
		f := newFixture(t)
		photo := f.photo(t)
		f.request(t, photo, upTo, PriorityOpen)
		f.make(t)
		f.ReplaceOriginal(t, photo.AssetID, f.original())
		if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			return PublishNew(t.Context(), tx, photo.AssetID, Finished{})
		}); err != nil {
			t.Fatal(err)
		}
		if _, work := f.load(t); !slices.Equal(slices.Sorted(slices.Values(work.Sizes)), want) {
			t.Errorf("after previews up to %s, the job makes %v", upTo, work.Sizes)
		}
	}
}

func TestMakeAgainWhileTheJobRuns(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	f.request(t, photo, media.PreviewMedium, PriorityNew)
	lease, work := f.load(t)
	f.makeAgain(t, photo)
	if job, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil || job.State != jobs.StateQueued {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if job := f.make(t); job.State != jobs.StateSucceeded {
		t.Fatalf("the photo is made again and again: %+v", job)
	}
}

func TestNothingIsPublishedForAPhotoThatChanged(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *fixture, testsupport.Photo){
		"trash": func(t *testing.T, f *fixture, photo testsupport.Photo) {
			f.SetTrashed(t, photo.AssetID, true)
		},
		"new revision": func(t *testing.T, f *fixture, photo testsupport.Photo) {
			f.ReplaceOriginal(t, photo.AssetID, f.original())
		},
		"lost source": func(t *testing.T, f *fixture, _ testsupport.Photo) { f.WithdrawFolder(t) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			photo := f.photo(t)
			if name == "lost source" {
				photo = f.AddFolderPhoto(t, f.original())
			}
			f.request(t, photo, media.PreviewMedium, PriorityOpen)
			job := f.claim(t)
			work, err := f.previews.Load(t.Context(), job)
			if err != nil {
				t.Fatal(err)
			}
			pictures := f.render(t, work)
			change(t, f, photo)
			if _, err := f.previews.Publish(t.Context(), job.CurrentLease(), work, pictures); !errors.Is(err, ErrGone) {
				t.Fatalf("Publish = %v, want ErrGone", err)
			}
			if name != "new revision" {
				if _, err := f.previews.Load(t.Context(), job); !errors.Is(err, ErrGone) {
					t.Fatalf("Load = %v, want ErrGone", err)
				}
			}
			if cancelled, err := f.previews.Cancel(t.Context(), job); err != nil || cancelled.State != jobs.StateCancelled {
				t.Fatalf("Cancel = %+v, %v", cancelled, err)
			}
			if got := f.shown(t, photo); len(got) != 0 {
				t.Fatalf("shown = %v", got)
			}
			// The two files that were written are deleted tomorrow.
			if got := f.listed(t, "1 day"); got != 2 {
				t.Fatalf("%d files to delete, want 2", got)
			}
		})
	}
}

func TestNewRevisionReplacesThePreviewsOfTheOldOne(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	f.request(t, photo, media.PreviewLarge, PriorityOpen)
	f.make(t)
	current := f.ReplaceOriginal(t, photo.AssetID, f.original())
	f.request(t, current, media.PreviewMedium, PriorityNew)
	f.make(t)
	if got := sizes(f.shown(t, current)); !slices.Equal(got, smallAndMedium) {
		t.Fatalf("shown = %v", got)
	}
	if got := f.shown(t, photo); len(got) != 0 {
		t.Fatalf("old revision still has %v", got)
	}
	if got := f.listed(t, "7 days"); got != 3 {
		t.Fatalf("%d files to delete, want 3", got)
	}
}

func TestFailedPhotoWaitsForASecondChance(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	fail := func() {
		t.Helper()
		if job, err := f.queue.Fail(t.Context(), f.claim(t).CurrentLease(), jobs.Failure{Code: "media.preview_encode"}); err != nil || job.State != jobs.StateDead {
			t.Fatalf("job = %+v, %v", job, err)
		}
	}
	f.request(t, photo, media.PreviewMedium, PriorityNew)
	fail()
	if state := f.request(t, photo, media.PreviewLarge, PriorityOpen); state != Failed {
		t.Fatalf("state = %q", state)
	}
	if got := f.count(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.preview' AND state = 'dead' AND last_error_code = 'media.preview_encode'`); got != 1 {
		t.Fatalf("%d failed jobs, want 1", got)
	}
	if state := f.makeAgain(t, photo); state != Waiting {
		t.Fatalf("state after trying again = %q", state)
	}
	fail()

	// A new original deserves a new attempt without asking.
	current := f.ReplaceOriginal(t, photo.AssetID, f.original())
	if state := f.request(t, current, media.PreviewMedium, PriorityNew); state != Waiting {
		t.Fatalf("state of the new revision = %q", state)
	}
	if job := f.make(t); job.State != jobs.StateSucceeded || job.FailureCount != 0 || job.LastErrorCode != "" {
		t.Fatalf("job = %+v", job)
	}
}

func TestRequestEndsTheWaitForARetry(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	f.request(t, photo, media.PreviewMedium, PriorityRest)
	if job, err := f.queue.Fail(t.Context(), f.claim(t).CurrentLease(), jobs.Failure{Code: "media.preview_encode", Retryable: true}); err != nil || job.State != jobs.StateQueued {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if _, found, err := f.queue.ClaimKind(t.Context(), "media", JobKind, "test"); err != nil || found {
		t.Fatalf("the job did not wait: %v", err)
	}
	f.request(t, photo, media.PreviewMedium, PriorityOpen)
	if job := f.claim(t); job.FailureCount != 1 || job.Priority != PriorityOpen {
		t.Fatalf("job = %+v", job)
	}
}

func TestMissingFileIsMadeAgain(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	f.request(t, photo, media.PreviewLarge, PriorityNew)
	f.make(t)
	before := f.shown(t, photo)
	for range 2 {
		if err := f.previews.MissingFile(t.Context(), before[media.PreviewLarge]); err != nil {
			t.Fatal(err)
		}
	}
	if got := sizes(f.shown(t, photo)); !slices.Equal(got, smallAndMedium) {
		t.Fatalf("shown = %v", got)
	}
	if job := f.make(t); job.Priority != PriorityOpen {
		t.Fatalf("priority = %d", job.Priority)
	}
	after := f.shown(t, photo)
	if after[media.PreviewLarge] == "" || after[media.PreviewLarge] == before[media.PreviewLarge] || after[media.PreviewSmall] != before[media.PreviewSmall] {
		t.Fatalf("shown = %v, before %v", after, before)
	}
}

func TestForgetPutsAllFilesOnTheList(t *testing.T) {
	f := newFixture(t)
	purged, kept := f.photo(t), f.photo(t)
	for _, photo := range []testsupport.Photo{purged, kept} {
		f.request(t, photo, media.PreviewLarge, PriorityNew)
		f.make(t)
	}
	if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := Forget(t.Context(), tx, []string{purged.AssetID}); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE carlina.assets SET current_revision_id = NULL WHERE asset_id = $1`, purged.AssetID)
		testsupport.Relist(t, tx, purged.AssetID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.shown(t, purged); len(got) != 0 {
		t.Fatalf("shown = %v", got)
	}
	if got := sizes(f.shown(t, kept)); !slices.Equal(got, allSizes) {
		t.Fatalf("another photo lost its previews: %v", got)
	}
	if got := f.listed(t, "7 days"); got != 3 {
		t.Fatalf("%d files to delete, want 3", got)
	}
}

func TestAuthorizePreview(t *testing.T) {
	f := newFixture(t)
	managed, folder := f.photo(t), f.AddFolderPhoto(t, f.original())
	for _, photo := range []testsupport.Photo{managed, folder} {
		f.request(t, photo, media.PreviewMedium, PriorityNew)
		f.make(t)
	}
	id, folderID := f.shown(t, managed)[media.PreviewSmall], f.shown(t, folder)[media.PreviewSmall]
	viewer := f.AddMember(t, "viewer", "viewer")
	other := testsupport.NewGallery(t, f.pool, "other").UserID

	file, err := f.previews.Authorize(t.Context(), viewer, id)
	key, _ := storage.PreviewObjectKey(id, ".jpg")
	if err != nil || file != (File{ID: id, Format: media.PreviewJPEG, Width: 540, Height: 360, BackendKey: "photos", ObjectKey: key, SHA256: strings.Repeat("a", 64), Bytes: 1000}) {
		t.Fatalf("Authorize = %+v, %v", file, err)
	}
	if _, err := f.previews.Authorize(t.Context(), viewer, folderID); err != nil {
		t.Fatal(err)
	}
	refused := func(name, userID, previewID string) {
		t.Helper()
		if file, err := f.previews.Authorize(t.Context(), userID, previewID); !errors.Is(err, ErrNotFound) || file != (File{}) {
			t.Errorf("%s: Authorize = %+v, %v", name, file, err)
		}
	}
	refused("somebody else", other, id)
	refused("not an ID", viewer, "x' OR true")
	f.WithdrawFolder(t)
	refused("withdrawn source", viewer, folderID)
	f.exec(t, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1`, viewer)
	refused("former member", viewer, id)
	f.SetTrashed(t, managed.AssetID, true)
	if _, err := f.previews.Authorize(t.Context(), f.UserID, id); err != nil {
		t.Fatalf("the trash shows its photos too: %v", err)
	}
	refused("former member, trash", viewer, id)
	f.SetTrashed(t, managed.AssetID, false)
	f.ReplaceOriginal(t, managed.AssetID, f.original())
	refused("older revision", f.UserID, id)
}

func (f *fixture) choose(ctx context.Context, t *testing.T, chosen Settings) {
	t.Helper()
	chosen.PreviewEncoding = defaults().PreviewEncoding
	f.exec(t, `
		INSERT INTO carlina.settings (topic, value) VALUES ('previews', $1)
		ON CONFLICT (topic) DO UPDATE SET value = excluded.value`, chosen)
	if got, err := f.previews.Settings(ctx); err != nil || got != chosen {
		t.Fatalf("settings = %+v, %v", got, err)
	}
}

func TestSettingsHideNothing(t *testing.T) {
	f := newFixture(t)
	photo := f.photo(t)
	if chosen, err := f.previews.Settings(t.Context()); err != nil || chosen != defaults() {
		t.Fatalf("settings = %+v, %v", chosen, err)
	}
	f.choose(t.Context(), t, Settings{LargeInAdvance: true, Round: 1})
	f.request(t, photo, media.PreviewMedium, PriorityNew)
	f.make(t)
	before := f.shown(t, photo)
	if !slices.Equal(sizes(before), allSizes) {
		t.Fatalf("shown = %v", before)
	}
	f.choose(t.Context(), t, Settings{Round: 2})
	if after := f.shown(t, photo); !maps.Equal(after, before) {
		t.Fatalf("shown = %v, want %v", after, before)
	}
	if _, err := f.previews.Authorize(t.Context(), f.UserID, before[media.PreviewLarge]); err != nil {
		t.Fatal(err)
	}
	f.request(t, photo, media.PreviewMedium, PriorityRest)
	if _, work := f.load(t); len(work.Sizes) != 3 {
		t.Fatalf("pictures of the old round to make again: %v", work.Sizes)
	}
}

// Somebody can take a new round back while some pictures are made already.
func TestANewRoundIsAfterAllThatHaveBegun(t *testing.T) {
	f := newFixture(t)
	actor, photo := f.administrator(t), f.photo(t)
	remake := func() {
		t.Helper()
		if err := f.previews.Remake(t.Context(), actor); err != nil {
			t.Fatal(err)
		}
	}
	remake()
	f.request(t, photo, media.PreviewMedium, PriorityRest)
	f.make(t)
	f.exec(t, `UPDATE carlina.settings SET value = value || '{"round":1}' WHERE topic = $1`, settingsTopic)
	remake()
	if done, queued := f.topUp(t); done && len(queued) == 0 {
		t.Error("the pictures of the round that was taken back stay")
	}
}

func TestAdministratorChangesOneSettingAtATime(t *testing.T) {
	f := newFixture(t)
	actor, balanced := f.administrator(t), defaults().PreviewEncoding
	for _, step := range []struct {
		change func() error
		want   Settings
	}{
		{func() error { return f.previews.Remake(t.Context(), actor) }, Settings{PreviewEncoding: balanced, Round: 2}},
		{func() error { return f.previews.Save(t.Context(), actor, balanced, true) }, Settings{PreviewEncoding: balanced, LargeInAdvance: true, Round: 2}},
		{func() error { return f.previews.Remake(t.Context(), actor) }, Settings{PreviewEncoding: balanced, LargeInAdvance: true, Round: 3}},
	} {
		if err := step.change(); err != nil {
			t.Fatal(err)
		}
		if got, err := f.previews.Settings(t.Context()); err != nil || got != step.want {
			t.Fatalf("settings = %+v, %v, want %+v", got, err, step.want)
		}
	}
	// Two changes at the same time both count.
	var changes sync.WaitGroup
	for number := range 10 {
		changes.Go(func() {
			if err := f.previews.Remake(t.Context(), actor); err != nil {
				t.Error(err)
			}
			if err := f.previews.Save(t.Context(), actor, balanced, number%2 == 0); err != nil {
				t.Error(err)
			}
		})
	}
	changes.Wait()
	if got, err := f.previews.Settings(t.Context()); err != nil || got.Round != 13 {
		t.Fatalf("after ten rounds at once: %+v, %v", got, err)
	}
	if err := f.previews.Remake(t.Context(), settings.Actor{UserID: f.UserID}); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("without a session: %v", err)
	}
}

// encodings returns how the pictures of a photo were written.
func (f *fixture) encodings(t *testing.T, photo testsupport.Photo) map[media.PreviewSize]media.PreviewEncoding {
	t.Helper()
	have, err := readMade(t.Context(), f.pool, photo.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	encodings := map[media.PreviewSize]media.PreviewEncoding{}
	for size, picture := range have {
		encodings[size] = picture.encoding
	}
	return encodings
}

func TestPicturesWithANumberOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	own := media.PreviewEncoding{Format: media.PreviewJXL, Quality: "q72"}
	if err := f.previews.Save(t.Context(), f.administrator(t), own, true); err != nil {
		t.Fatal(err)
	}
	photo := f.photo(t)
	f.request(t, photo, media.PreviewLarge, PriorityNew)
	f.make(t)
	balanced := media.PreviewEncoding{Format: media.PreviewJXL, Quality: media.QualityBalanced}
	want := map[media.PreviewSize]media.PreviewEncoding{media.PreviewSmall: balanced, media.PreviewMedium: balanced, media.PreviewLarge: own}
	if got := f.encodings(t, photo); !maps.Equal(got, want) {
		t.Errorf("encodings = %v, want %v", got, want)
	}
	if status, err := f.previews.Status(t.Context()); err != nil || status.Others != 0 || status.Waiting != 0 || status.Quality != "q72" {
		t.Errorf("status = %+v, %v", status, err)
	}
	// The one that applies is among the choices, and all others are there on request.
	for numbers, want := range map[bool]struct {
		qualities int
		last      media.PreviewQuality
	}{false: {len(media.Qualities) + 1, "q72"}, true: {len(media.Qualities) + 46, "q95"}} {
		choices, err := f.previews.Choices(t.Context(), 1, false, numbers)
		if err != nil || len(choices.Choices) != 2*2*want.qualities {
			t.Fatalf("numbers %t: %d choices, %v", numbers, len(choices.Choices), err)
		}
		if last := choices.Choices[len(choices.Choices)-1]; last.Quality != want.last || last.EncoderQuality != want.last.OwnNumber() || last.Bytes == 0 {
			t.Errorf("numbers %t: the last choice is %+v", numbers, last)
		}
	}
	for _, unknown := range []string{"q49", "q100", "72"} {
		if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.previews SET quality = $1`, unknown); err == nil {
			t.Errorf("the database takes %q", unknown)
		}
	}
}

func TestAnotherFormatIsForNewPicturesUntilTheOthersAreMadeAgain(t *testing.T) {
	f := newFixture(t)
	actor := f.administrator(t)
	compactJXL := media.PreviewEncoding{Format: media.PreviewJXL, Quality: media.QualityCompact}
	balancedJXL := media.PreviewEncoding{Format: media.PreviewJXL, Quality: media.QualityBalanced}
	before, recent := f.photo(t), f.photo(t)
	for _, photo := range []testsupport.Photo{before, recent} {
		upTo := media.PreviewMedium
		if photo == recent {
			upTo = media.PreviewLarge
		}
		f.request(t, photo, upTo, PriorityNew)
		f.make(t)
	}
	status := func(chosen media.PreviewEncoding, waiting, others int) {
		t.Helper()
		if got, err := f.previews.Status(t.Context()); err != nil || got != (Status{PreviewEncoding: chosen, Waiting: waiting, Others: others, Photos: f.photos}) {
			t.Fatalf("status = %+v, %v, want %v with %d waiting and %d others", got, err, chosen, waiting, others)
		}
	}
	save := func(chosen media.PreviewEncoding) {
		t.Helper()
		if err := f.previews.Save(t.Context(), actor, chosen, false); err != nil {
			t.Fatal(err)
		}
	}
	remake := func() {
		t.Helper()
		if err := f.previews.Remake(t.Context(), actor); err != nil {
			t.Fatal(err)
		}
	}
	status(defaults().PreviewEncoding, 0, 0)
	// What a gallery had before it could choose.
	f.exec(t, `UPDATE carlina.previews SET quality = 'libjpeg-85' WHERE revision_id = $1`, before.RevisionID)
	status(defaults().PreviewEncoding, 0, 1)

	save(compactJXL)
	status(compactJXL, 0, 2)
	if done, queued := f.topUp(t); !done || len(queued) != 0 {
		t.Fatalf("a new choice puts %v on the list", queued)
	}
	added := f.photo(t)
	f.request(t, added, media.PreviewLarge, PriorityNew)
	f.make(t)
	written := map[media.PreviewSize]media.PreviewEncoding{media.PreviewSmall: balancedJXL, media.PreviewMedium: balancedJXL, media.PreviewLarge: compactJXL}
	if got := f.encodings(t, added); !maps.Equal(got, written) {
		t.Fatalf("a new photo has %v, want %v", got, written)
	}
	status(compactJXL, 0, 2)

	remake()
	status(compactJXL, 2, 0)
	shown := f.shown(t, before)
	if _, queued := f.topUp(t); len(queued) != 2 || slices.Contains(queued, added.AssetID) {
		t.Fatalf("queue = %v, want the two others", queued)
	}
	if !maps.Equal(f.shown(t, before), shown) {
		t.Fatal("a picture went away before its replacement was there")
	}
	f.make(t)
	f.make(t)
	if got := f.encodings(t, recent); !maps.Equal(got, written) {
		t.Fatalf("a photo that was made again has %v, want %v", got, written)
	}
	if got := f.count(t, `SELECT count(*) FROM carlina.preview_files_to_delete WHERE object_key LIKE '%.jpg'`); got != 5 {
		t.Fatalf("%d JPEGs to delete, want 5", got)
	}
	status(compactJXL, 0, 0)
	if done, _ := f.topUp(t); !done {
		t.Fatal("something is still made again")
	}

	// The smaller sizes of compact and balanced are the same.
	save(balancedJXL)
	status(balancedJXL, 0, 2)
	remake()
	f.topUp(t)
	lease, work := f.load(t)
	if !slices.Equal(work.Sizes, []media.PreviewSize{media.PreviewLarge}) {
		t.Fatalf("made again: %v, want the large one", work.Sizes)
	}
	// With another choice, that ends for the photos that were not made yet.
	save(compactJXL)
	if job, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil || job.State != jobs.StateSucceeded {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if _, work = f.load(t); len(work.Sizes) != 0 {
		t.Fatalf("made again: %v, want nothing", work.Sizes)
	}
	status(compactJXL, 0, 1)

	remake()
	status(compactJXL, 1, 0)
	// Nothing of another kind is left out, so the next time means everything.
	remake()
	status(compactJXL, 3, 0)
}
