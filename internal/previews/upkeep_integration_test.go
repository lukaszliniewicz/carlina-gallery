//go:build integration

package previews

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func (f *fixture) topUp(t *testing.T) (complete bool, queued []string) {
	t.Helper()
	complete, err := f.previews.TopUp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.pool.Query(t.Context(), `
		SELECT payload ->> 'asset_id' FROM carlina.jobs
		WHERE kind = 'media.preview' AND state = 'queued' ORDER BY priority DESC, available_at`)
	if err != nil {
		t.Fatal(err)
	}
	if queued, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	return complete, queued
}

func TestTopUpTakesTheNewestPhotosFirst(t *testing.T) {
	f := newFixture(t)
	taken := func(date string) string {
		photo := f.photo(t)
		f.exec(t, `UPDATE carlina.asset_revisions SET captured_local = $2::text::timestamp WHERE revision_id = $1`, photo.RevisionID, date)
		return photo.AssetID
	}
	old, recent := taken("1999-05-01"), taken("2024-05-01")
	// Without a date in the photo, the day of the import counts.
	imported := f.photo(t).AssetID
	middle := taken("2010-05-01")
	trashed, complete, failed := f.photo(t), f.photo(t), f.photo(t)
	f.SetTrashed(t, trashed.AssetID, true)
	f.AddFolderPhoto(t, f.original())
	f.WithdrawFolder(t)
	f.request(t, complete, media.PreviewMedium, PriorityOpen)
	f.make(t)
	f.request(t, failed, media.PreviewMedium, PriorityOpen)
	if _, err := f.queue.Fail(t.Context(), f.claim(t).CurrentLease(), jobs.Failure{Code: "media.preview_encode"}); err != nil {
		t.Fatal(err)
	}

	done, queued := f.topUp(t)
	if want := []string{imported, recent, middle, old}; done || !slices.Equal(queued, want) {
		t.Fatalf("queue = %v, want %v, complete %t", queued, want, done)
	}
	if status, err := f.previews.Status(t.Context()); err != nil || status != (Status{PreviewEncoding: defaults().PreviewEncoding, Waiting: 4, Failed: 1, Photos: 7}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
	for range queued {
		f.make(t)
	}
	if done, queued := f.topUp(t); !done || len(queued) != 0 {
		t.Fatalf("queue = %v, complete %t", queued, done)
	}
	if status, err := f.previews.Status(t.Context()); err != nil || status != (Status{PreviewEncoding: defaults().PreviewEncoding, Failed: 1, Photos: 7}) {
		t.Fatalf("status = %+v, %v", status, err)
	}

	f.choose(t.Context(), t, Settings{LargeInAdvance: true, Round: 1})
	if _, queued := f.topUp(t); len(queued) != 5 {
		t.Fatalf("%d photos without a large preview, want 5", len(queued))
	}
	// A photo that is being made still waits for its picture.
	lease, work := f.load(t)
	if status, err := f.previews.Status(t.Context()); err != nil || status != (Status{PreviewEncoding: defaults().PreviewEncoding, LargeInAdvance: true, Waiting: 5, Failed: 1, Photos: 7}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := f.previews.Publish(t.Context(), lease, work, f.render(t, work)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.make(t)
	}
	f.choose(t.Context(), t, Settings{Round: 2})
	if _, queued := f.topUp(t); len(queued) != 5 {
		t.Fatalf("%d photos of the old round, want 5", len(queued))
	}
}

func TestRetryFailedRevivesEveryFailedPhoto(t *testing.T) {
	f := newFixture(t)
	first, second, trashed := f.photo(t), f.photo(t), f.photo(t)
	for _, photo := range []testsupport.Photo{first, second, trashed} {
		f.request(t, photo, media.PreviewMedium, PriorityOpen)
		if _, err := f.queue.Fail(t.Context(), f.claim(t).CurrentLease(), jobs.Failure{Code: "media.preview_encode"}); err != nil {
			t.Fatal(err)
		}
	}
	f.SetTrashed(t, trashed.AssetID, true)
	status := func(want Status) {
		t.Helper()
		want.PreviewEncoding = defaults().PreviewEncoding
		if got, err := f.previews.Status(t.Context()); err != nil || got != want {
			t.Fatalf("status = %+v, %v, want %+v", got, err, want)
		}
	}
	status(Status{Failed: 2, Photos: 2})
	actor := f.administrator(t)
	signedOut := actor
	signedOut.SessionID = "00000000-0000-4000-8000-000000000000"
	if err := f.previews.RetryFailed(t.Context(), signedOut); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("RetryFailed without a session = %v", err)
	}
	status(Status{Failed: 2, Photos: 2})
	if err := f.previews.RetryFailed(t.Context(), actor); err != nil {
		t.Fatal(err)
	}
	status(Status{Waiting: 2, Photos: 2})
	made := 0
	for range 3 {
		job := f.claim(t)
		if job.FailureCount != 0 || job.LastErrorCode != "" || job.Priority != PriorityRest {
			t.Fatalf("job = %+v", job)
		}
		work, err := f.previews.Load(t.Context(), job)
		if errors.Is(err, ErrGone) {
			_, err = f.previews.Cancel(t.Context(), job)
		} else if err == nil {
			made++
			_, err = f.previews.Publish(t.Context(), job.CurrentLease(), work, f.render(t, work))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if made != 2 {
		t.Fatalf("%d photos made, want 2", made)
	}
	status(Status{Photos: 2})
}

func TestTopUpKeepsTheQueueShort(t *testing.T) {
	f := newFixture(t)
	for range MaximumRequest + 10 {
		f.photo(t)
	}
	if done, queued := f.topUp(t); done || len(queued) != MaximumRequest {
		t.Fatalf("%d jobs, complete %t", len(queued), done)
	}
	if done, queued := f.topUp(t); done || len(queued) != MaximumRequest {
		t.Fatalf("%d jobs after the second call, complete %t", len(queued), done)
	}
	f.exec(t, `UPDATE carlina.jobs SET priority = $1 WHERE job_id IN (
		SELECT job_id FROM carlina.jobs WHERE kind = 'media.preview' LIMIT $2)`, PriorityOpen, MaximumRequest-topUpBelow+1)
	if _, queued := f.topUp(t); len(queued) != MaximumRequest+10 {
		t.Fatalf("%d jobs, want the rest of the library too", len(queued))
	}
}

func TestPhotosThatCannotBeFetchedDoNotHoldUpOthers(t *testing.T) {
	f := newFixture(t)
	for range MaximumRequest + 10 {
		f.photo(t)
	}
	f.topUp(t)
	// This is what a source that does not answer leaves behind.
	f.exec(t, `UPDATE carlina.jobs SET available_at = now() + interval '1 minute' WHERE kind = 'media.preview'`)
	if _, queued := f.topUp(t); len(queued) != MaximumRequest+10 {
		t.Fatalf("%d jobs, want the rest of the library too", len(queued))
	}
}

// A photo stays visible while its folder is out of reach, but nothing can be
// made from it. Thousands of them would keep everything else waiting.
func TestTopUpWaitsForAFolderThatIsOutOfReach(t *testing.T) {
	f := newFixture(t)
	photo := f.AddFolderPhoto(t, f.original())
	waiting := func() int {
		status, err := f.previews.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return status.Waiting
	}
	f.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = now(), unavailable_reason = 'folder_empty' WHERE kind = 'local_readonly'`)
	if _, queued := f.topUp(t); len(queued) != 0 || waiting() != 0 {
		t.Fatalf("queued %v and %d waiting while the folder is out of reach", queued, waiting())
	}
	f.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = NULL, unavailable_reason = NULL WHERE kind = 'local_readonly'`)
	if _, queued := f.topUp(t); !slices.Equal(queued, []string{photo.AssetID}) || waiting() != 1 {
		t.Fatalf("queued %v and %d waiting when it is back, want %s", queued, waiting(), photo.AssetID)
	}
}

func TestCleanUpDeletesFinishedJobsAfterAWeek(t *testing.T) {
	f := newFixture(t)
	finished, failed, forgotten, waiting := f.photo(t), f.photo(t), f.photo(t), f.photo(t)
	f.request(t, finished, media.PreviewMedium, PriorityOpen)
	f.make(t)
	for _, photo := range []testsupport.Photo{failed, forgotten} {
		f.request(t, photo, media.PreviewMedium, PriorityOpen)
		if _, err := f.queue.Fail(t.Context(), f.claim(t).CurrentLease(), jobs.Failure{Code: "media.preview_encode"}); err != nil {
			t.Fatal(err)
		}
	}
	f.request(t, waiting, media.PreviewMedium, PriorityOpen)
	if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		return Forget(t.Context(), tx, []string{forgotten.AssetID})
	}); err != nil {
		t.Fatal(err)
	}
	// Jobs of other kinds go too, with their attempts. Those of the revisions of
	// the four photos stay, because the revisions point to them.
	f.exec(t, `WITH job AS (
			INSERT INTO carlina.jobs (queue, kind, state, finished_at, idempotency_key)
			VALUES ('test', 'test.done', 'succeeded', now(), 'done') RETURNING job_id
		)
		INSERT INTO carlina.job_attempts (job_id, attempt_number, lease_token, worker_id, status, finished_at)
		SELECT job_id, 1, gen_random_uuid(), 'test', 'succeeded', now() FROM job`)
	others := func() int {
		t.Helper()
		return f.count(t, `SELECT count(*) FROM carlina.jobs WHERE kind <> 'media.preview'`)
	}
	before := others()
	left := func() int {
		t.Helper()
		if complete, err := f.previews.CleanUp(t.Context(), time.Now().Add(time.Minute), nil); err != nil || !complete {
			t.Fatal(complete, err)
		}
		return f.count(t, `SELECT count(*) FROM carlina.jobs WHERE kind = 'media.preview'`)
	}
	if got := left(); got != 4 {
		t.Fatalf("%d jobs on the same day, want 4", got)
	}
	f.exec(t, `UPDATE carlina.jobs SET updated_at = updated_at - interval '8 days'`)
	if got := left(); got != 2 {
		t.Fatalf("%d jobs after a week, want the failed and the waiting one", got)
	}
	if after := others(); after != before-1 {
		t.Fatalf("%d other jobs, want %d", after, before-1)
	}
}

// newFiles is the work on so many pictures.
func (f *fixture) newFiles(count int) Work {
	return Work{StoreID: f.StoreID, Encoding: defaults().PreviewEncoding, Sizes: make([]media.PreviewSize, count)}
}

func TestFilesThatCannotBeDeletedStayOnTheList(t *testing.T) {
	f := newFixture(t)
	if _, err := f.previews.Reserve(t.Context(), f.newFiles(3)); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE carlina.preview_files_to_delete SET delete_after = now()`)
	calls := 0
	_, err := f.previews.CleanUp(t.Context(), time.Now().Add(time.Minute), func(_ context.Context, storeKey, _ string) error {
		if calls++; storeKey != "photos" || calls == 2 {
			return errors.New("no access to /srv/private")
		}
		return nil
	})
	if err == nil || strings.Contains(err.Error(), "private") || calls != 3 {
		t.Fatalf("CleanUp after %d calls = %v", calls, err)
	}
	if got, all := f.listed(t, "1 hour"), f.count(t, `SELECT count(*) FROM carlina.preview_files_to_delete`); got != 1 || all != 1 {
		t.Fatalf("%d of %d files wait for an hour, want 1", got, all)
	}
}

func TestDeletingManyFilesTakesABreak(t *testing.T) {
	f := newFixture(t)
	if _, err := f.previews.Reserve(t.Context(), f.newFiles(6)); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE carlina.preview_files_to_delete SET delete_after = now()`)
	cleanUp := func(limit time.Duration) (complete bool, left int) {
		t.Helper()
		complete, err := f.previews.CleanUp(t.Context(), time.Now().Add(limit), func(context.Context, string, string) error {
			time.Sleep(limit / 2)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return complete, f.count(t, `SELECT count(*) FROM carlina.preview_files_to_delete`)
	}
	if complete, left := cleanUp(200 * time.Millisecond); complete || left == 0 || left == 6 {
		t.Fatalf("complete = %t with %d files left", complete, left)
	}
	f.exec(t, `DELETE FROM carlina.preview_files_to_delete WHERE object_key <> (SELECT min(object_key) FROM carlina.preview_files_to_delete)`)
	if complete, left := cleanUp(2 * time.Second); !complete || left != 0 {
		t.Fatalf("complete = %t with %d files left", complete, left)
	}
}
