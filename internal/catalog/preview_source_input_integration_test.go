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
// a function that claims the preview job of a photo.
func previewInputFixture(t *testing.T) (*Repository, *jobs.Repository, *pgxpool.Pool, revisionSourceInputFixture, func(assetID string) jobs.Lease) {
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
		queued, err := queue.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: "media.preview", IdempotencyKey: "preview:" + assetID})
		if err != nil {
			t.Fatal(err)
		}
		fixture.trackJob(queued.Job.ID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at = now() WHERE job_id = $1`, queued.Job.ID); err != nil {
			t.Fatal(err)
		}
		return claimRevisionSourceInputJobByID(t, ctx, pool, queue, queued.Job.ID, "media", "media.preview", "previews")
	}
}

func TestPreviewJobSleepsUntilItsOriginalArrives(t *testing.T) {
	ctx := t.Context()
	repository, queue, pool, fixture, claim := previewInputFixture(t)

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
