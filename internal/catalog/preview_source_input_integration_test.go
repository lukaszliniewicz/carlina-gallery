//go:build integration

package catalog

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// previewInputFixture is a photo from a source whose original is not here, with
// a function that claims the job of a photo that needs it.
func previewInputFixture(t *testing.T, kind, key string) (*Repository, *jobs.Repository, *pgxpool.Pool, revisionSourceInputFixture, func(assetID string) jobs.Lease) {
	t.Helper()
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, "previews")
	return repository, queue, pool, fixture, func(assetID string) jobs.Lease {
		t.Helper()
		queued, err := queue.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: kind, IdempotencyKey: key + assetID})
		if err != nil {
			t.Fatal(err)
		}
		fixture.trackJob(queued.Job.ID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at = now() WHERE job_id = $1`, queued.Job.ID); err != nil {
			t.Fatal(err)
		}
		return claimRevisionSourceInputJobByID(t, ctx, pool, queue, queued.Job.ID, "media", kind, "previews")
	}
}

func TestAJobSleepsUntilItsOriginalArrives(t *testing.T) {
	t.Run("previews", func(t *testing.T) { sleepUntilTheOriginalArrives(t, "media.preview", "preview:") })
	t.Run("faces", func(t *testing.T) { sleepUntilTheOriginalArrives(t, "media.faces", "faces:") })
}

func sleepUntilTheOriginalArrives(t *testing.T, kind, key string) {
	t.Helper()
	ctx := t.Context()
	repository, queue, pool, fixture, claim := previewInputFixture(t, kind, key)

	other := claim("00000000-0000-4000-8000-000000000000")
	if _, err := repository.AcquireRevisionSourceInput(ctx, other, fixture.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the job of another photo got the original: %v", err)
	}

	lease := claim(fixture.AssetID)
	input, err := repository.AcquireRevisionSourceInput(ctx, lease, fixture.RevisionID)
	if err != nil || input.DeferredJob == nil || input.DeferredJob.FailureCount != 0 {
		t.Fatalf("AcquireRevisionSourceInput = %+v, %v", input, err)
	}
	if wait := time.Until(input.DeferredJob.AvailableAt); wait < 30*time.Second {
		t.Fatalf("the job asks again after %s", wait)
	}

	producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, "previews")
	if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); err != nil {
		t.Fatal(err)
	}
	if job, err := queue.Get(ctx, lease.JobID); err != nil || time.Until(job.AvailableAt) > time.Second {
		t.Fatalf("the job was not woken: %+v, %v", job, err)
	}
	input, err = repository.AcquireRevisionSourceInput(ctx, claim(fixture.AssetID), fixture.RevisionID)
	if err != nil || input.Hold == nil {
		t.Fatalf("AcquireRevisionSourceInput after the original arrived = %+v, %v", input, err)
	}
	fixture.trackHold(*input.Hold)
}

func TestFailedFetchOfAnOriginalIsTriedAgainLater(t *testing.T) {
	ctx := t.Context()
	repository, queue, pool, fixture, claim := previewInputFixture(t, "media.preview", "preview:")
	input, err := repository.AcquireRevisionSourceInput(ctx, claim(fixture.AssetID), fixture.RevisionID)
	if err != nil || input.DeferredJob == nil {
		t.Fatalf("AcquireRevisionSourceInput = %+v, %v", input, err)
	}
	fetch := readRevisionInputPriorityHead(t, ctx, pool, fixture).jobID
	fixture.trackJob(fetch)
	producer := claimRevisionSourceInputJobByID(t, ctx, pool, queue, fetch, "source", "source.input", "previews")
	if job, err := queue.Fail(ctx, producer, jobs.Failure{Code: "source.remote_unavailable"}); err != nil || job.State != jobs.StateDead {
		t.Fatalf("job = %+v, %v", job, err)
	}

	lease := claim(fixture.AssetID)
	if _, err := repository.AcquireRevisionSourceInput(ctx, lease, fixture.RevisionID); !errors.Is(err, ErrSourceInputUnavailable) {
		t.Fatalf("AcquireRevisionSourceInput right after the failure = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET finished_at = finished_at - interval '6 minutes' WHERE job_id = $1`, fetch); err != nil {
		t.Fatal(err)
	}
	input, err = repository.AcquireRevisionSourceInput(ctx, lease, fixture.RevisionID)
	if err != nil || input.DeferredJob == nil {
		t.Fatalf("AcquireRevisionSourceInput some minutes later = %+v, %v", input, err)
	}
	next := readRevisionInputPriorityHead(t, ctx, pool, fixture).jobID
	fixture.trackJob(next)
	if job, err := queue.Get(ctx, next); err != nil || next == fetch || job.State != jobs.StateQueued {
		t.Fatalf("new fetch = %+v, %v", job, err)
	}
}
