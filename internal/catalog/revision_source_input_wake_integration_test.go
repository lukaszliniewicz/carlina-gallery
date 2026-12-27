//go:build integration

package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRevisionSourceInputReadyWakePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open configured disposable PostgreSQL database failed")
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
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	for _, kind := range []string{"inspection", "preview"} {
		t.Run(kind+" is eligible immediately with all other job fields preserved", func(t *testing.T) {
			fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+kind)
			consumer := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, fixture, suffix+kind, kind)
			// A preview waits a minute instead of two seconds.
			if input, err := repository.AcquireRevisionSourceInput(ctx, consumer, fixture.RevisionID); err != nil || input.DeferredJob == nil {
				t.Fatalf("AcquireRevisionSourceInput() = %+v, %v; want a deferred job", input, err)
			}
			producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, suffix+kind)
			before := snapshotRevisionInputWakeJob(t, ctx, pool, queue, consumer.JobID)
			if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); err != nil {
				t.Fatal(err)
			}
			after := revisionInputPriorityJob(t, ctx, queue, consumer.JobID)
			assertRevisionInputWakeOnlyAvailabilityChanged(t, ctx, pool, before, after)
			claimed, err := claimCatalogJobByID(ctx, pool, queue, consumer.JobID, "media", before.Kind, suffix+"-ready", time.Minute)
			if err != nil {
				t.Fatalf("claim awakened consumer immediately: %v", err)
			}
			ready, err := repository.AcquireRevisionSourceInput(ctx, claimed.CurrentLease(), fixture.RevisionID)
			if err != nil || ready.Hold == nil || ready.DeferredJob != nil || ready.Hold.InputID != reservation.InputID {
				t.Fatalf("awakened consumer did not acquire the published input: %+v, %v", ready, err)
			}
			fixture.trackHold(*ready.Hold)
		})
	}

	t.Run("only exact mapped input delays wake", func(t *testing.T) {
		fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+"scope")
		legacy := newRevisionSourceInputDerivativeLease(t, ctx, pool, queue, fixture, suffix+"legacy", 2)
		assertRevisionInputPriorityDeferred(t, ctx, repository, legacy, fixture.RevisionID)
		inspection := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, fixture, suffix+"scope", "inspection")
		assertRevisionInputPriorityDeferred(t, ctx, repository, inspection, fixture.RevisionID)
		other := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+"other")
		otherConsumer := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, other, suffix+"other", "inspection")
		assertRevisionInputPriorityDeferred(t, ctx, repository, otherConsumer, other.RevisionID)
		// Same-revision payloads without an exact mapping must not be discovered
		// by searching the queue or its JSON payloads.
		payload, err := json.Marshal(map[string]string{"revision_id": fixture.RevisionID})
		if err != nil {
			t.Fatal(err)
		}
		unmappedJob, err := queue.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: "media.inspect", Payload: payload, IdempotencyKey: suffix + "unmapped"})
		if err != nil {
			t.Fatal(err)
		}
		fixture.trackJob(unmappedJob.Job.ID)
		unmapped := claimRevisionSourceInputJobByID(t, ctx, pool, queue, unmappedJob.Job.ID, "media", "media.inspect", suffix+"unmapped")
		if _, err := queue.DeferFor(ctx, unmapped, jobs.Failure{Code: sourceInputPendingCode, Retryable: true}, time.Minute); err != nil {
			t.Fatal(err)
		}
		before := []jobs.Job{snapshotRevisionInputWakeJob(t, ctx, pool, queue, legacy.JobID), snapshotRevisionInputWakeJob(t, ctx, pool, queue, otherConsumer.JobID), snapshotRevisionInputWakeJob(t, ctx, pool, queue, unmapped.JobID)}
		producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, suffix+"scope")
		if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); err != nil {
			t.Fatal(err)
		}
		for _, job := range before {
			if after := revisionInputPriorityJob(t, ctx, queue, job.ID); !reflect.DeepEqual(job, after) {
				t.Fatalf("unrelated or legacy job changed: before=%+v after=%+v", job, after)
			}
		}
	})

	for _, state := range []string{"other_error", "cancelled", "running_cancel_requested", "succeeded", "wrong_queue", "wrong_kind", "unavailable", "capacity"} {
		t.Run(state, func(t *testing.T) {
			fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+state)
			consumer := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, fixture, suffix+state, "inspection")
			assertRevisionInputPriorityDeferred(t, ctx, repository, consumer, fixture.RevisionID)
			producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, suffix+state)
			if state == "running_cancel_requested" || state == "succeeded" {
				makeRevisionSourceInputJobAvailable(t, ctx, pool, consumer.JobID)
				consumer = claimRevisionSourceInputJobByID(t, ctx, pool, queue, consumer.JobID, "media", "media.inspect", suffix+state)
			}
			switch state {
			case "other_error", "unavailable", "capacity":
				code := "media.other_delay"
				if state == "unavailable" {
					code = "media.source_input_unavailable"
				} else if state == "capacity" {
					code = "media.source_input_capacity"
				}
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET last_error_code=$2 WHERE job_id=$1::uuid`, consumer.JobID, code); err != nil {
					t.Fatal(err)
				}
			case "cancelled", "running_cancel_requested":
				if _, err := queue.RequestCancellation(ctx, consumer.JobID); err != nil {
					t.Fatal(err)
				}
			case "succeeded":
				if _, err := queue.Complete(ctx, consumer, jobs.Completion{}); err != nil {
					t.Fatal(err)
				}
			case "wrong_queue":
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET queue='source' WHERE job_id=$1::uuid`, consumer.JobID); err != nil {
					t.Fatal(err)
				}
			case "wrong_kind":
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET kind='media.other' WHERE job_id=$1::uuid`, consumer.JobID); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotRevisionInputWakeJob(t, ctx, pool, queue, consumer.JobID)
			if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); err != nil {
				t.Fatal(err)
			}
			after := revisionInputPriorityJob(t, ctx, queue, consumer.JobID)
			if state == "unavailable" || state == "capacity" {
				assertRevisionInputWakeOnlyAvailabilityChanged(t, ctx, pool, before, after)
			} else if !reflect.DeepEqual(before, after) {
				t.Fatalf("ineligible consumer changed: before=%+v after=%+v", before, after)
			}
		})
	}

	t.Run("locked consumer skips promptly and retains timed fallback", func(t *testing.T) {
		fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+"locked")
		consumer := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, fixture, suffix+"locked", "inspection")
		assertRevisionInputPriorityDeferred(t, ctx, repository, consumer, fixture.RevisionID)
		producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, suffix+"locked")
		before := revisionInputPriorityJob(t, ctx, queue, consumer.JobID)
		barrier, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = barrier.Rollback(ctx) }()
		if _, err := barrier.Exec(ctx, `SELECT job_id FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, consumer.JobID); err != nil {
			t.Fatal(err)
		}
		bounded, boundedCancel := context.WithTimeout(ctx, 2*time.Second)
		defer boundedCancel()
		if err := repository.PublishReacquiredSourceInput(bounded, producer, request, reservation); err != nil {
			t.Fatalf("publication blocked behind a consumer row: %v", err)
		}
		if after := revisionInputPriorityJob(t, ctx, queue, consumer.JobID); !reflect.DeepEqual(before, after) {
			t.Fatalf("skipped consumer changed: before=%+v after=%+v", before, after)
		}
		if err := barrier.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		// No availability SQL edit: wait for the original two-second fallback.
		fallback := claimRevisionSourceInputJobByID(t, ctx, pool, queue, consumer.JobID, "media", "media.inspect", suffix+"fallback")
		ready, err := repository.AcquireRevisionSourceInput(ctx, fallback, fixture.RevisionID)
		if err != nil || ready.Hold == nil || ready.DeferredJob != nil {
			t.Fatalf("timed fallback failed after skipped wake: %+v, %v", ready, err)
		}
		fixture.trackHold(*ready.Hold)
	})

	t.Run("stale producer selection hash and head never wake", func(t *testing.T) {
		fixture := newRevisionInputWakeFixture(t, ctx, pool, repository, suffix+"stale")
		consumer := newRevisionInputWakeConsumer(t, ctx, pool, repository, queue, fixture, suffix+"stale", "inspection")
		assertRevisionInputPriorityDeferred(t, ctx, repository, consumer, fixture.RevisionID)
		producer, request, reservation := prepareRevisionInputWakePublication(t, ctx, pool, repository, queue, fixture, suffix+"stale")
		before := snapshotRevisionInputWakeJob(t, ctx, pool, queue, consumer.JobID)
		staleProducer := producer
		staleProducer.Token = "123e4567-e89b-42d3-a456-426614174099"
		selection := request
		selection.SelectionGeneration++
		hash := request
		hash.SHA256 = strings.Repeat("f", 64)
		for _, attempt := range []struct {
			lease   jobs.Lease
			request SourceInputRequest
		}{{staleProducer, request}, {producer, selection}, {producer, hash}} {
			if err := repository.PublishReacquiredSourceInput(ctx, attempt.lease, attempt.request, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
				t.Fatalf("stale publication error=%v, want ErrSourceAuthorityLost", err)
			}
			if after := revisionInputPriorityJob(t, ctx, queue, consumer.JobID); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected publication changed the consumer")
			}
		}
		other := newRevisionSourceInputProducerLease(t, ctx, pool, queue, fixture, suffix+"newhead")
		if _, err := pool.Exec(ctx, `UPDATE carlina.source_revision_inputs SET acquisition_job_id=$2::uuid, acquisition_generation=acquisition_generation+1 WHERE revision_id=$1::uuid`, fixture.RevisionID, other.JobID); err != nil {
			t.Fatal(err)
		}
		if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("stale head publication error=%v, want ErrSourceAuthorityLost", err)
		}
		if after := revisionInputPriorityJob(t, ctx, queue, consumer.JobID); !reflect.DeepEqual(before, after) {
			t.Fatal("stale head publication changed the consumer")
		}
	})
}

func newRevisionInputWakeFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, suffix string) revisionSourceInputFixture {
	t.Helper()
	fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix, false)
	digest := sha256.Sum256(bytes.Repeat([]byte("r"), int(fixture.Bytes)))
	fixture.SHA256 = hex.EncodeToString(digest[:])
	var err error
	fixture.WitnessKey, err = storage.SourceWitnessKey(fixture.LibraryID, fixture.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.blobs SET sha256=$2, object_key=$3 WHERE blob_id=$1::uuid`, fixture.SourceBlobID, fixture.SHA256, fixture.WitnessKey); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET sha256=$2 WHERE revision_id=$1::uuid`, fixture.RevisionID, fixture.SHA256); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func newRevisionInputWakeConsumer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, queue *jobs.Repository, fixture revisionSourceInputFixture, suffix, kind string) jobs.Lease {
	t.Helper()
	if kind == "inspection" {
		return newRevisionSourceInputInspectionLease(t, ctx, pool, queue, fixture, suffix)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions
		SET state='ready', inspection_version='fixture-v1', inspected_at=clock_timestamp(),
			source_width=32, source_height=24, width=32, height=24, orientation=1
		WHERE revision_id=$1::uuid`, fixture.RevisionID); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
		_, err := previews.Request(ctx, transaction, []string{fixture.AssetID}, false, previews.PriorityNew)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var jobID string
	if err := pool.QueryRow(ctx, `SELECT job_id::text FROM carlina.jobs WHERE idempotency_key='preview:' || $1`, fixture.AssetID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	fixture.trackJob(jobID)
	return claimRevisionSourceInputJobByID(t, ctx, pool, queue, jobID, "media", previews.JobKind, suffix+"preview")
}

func prepareRevisionInputWakePublication(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, queue *jobs.Repository, fixture revisionSourceInputFixture, suffix string) (jobs.Lease, SourceInputRequest, SourceInputReservation) {
	t.Helper()
	head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
	fixture.trackJob(head.jobID)
	producer := claimRevisionSourceInputJobByID(t, ctx, pool, queue, head.jobID, "source", "source.input", suffix+"producer")
	reservation, err := repository.ReserveSourceInput(ctx, producer, fixture.BackendKey, fixture.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(fixture.BackendKey, filepath.Join(t.TempDir(), "source-input-objects"))
	if err != nil {
		t.Fatal(err)
	}
	staged, err := store.StageSourceInput(ctx, reservation.InputID, bytes.NewReader(bytes.Repeat([]byte("r"), int(fixture.Bytes))), fixture.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitSourceInput(ctx, reservation.InputID, staged); err != nil {
		t.Fatal(err)
	}
	request := revisionSourceInputRequestFromDB(t, ctx, pool, fixture)
	request.Publication = &revisionSourceInputPublication{}
	return producer, request, reservation
}

func assertRevisionInputWakeOnlyAvailabilityChanged(t *testing.T, ctx context.Context, pool *pgxpool.Pool, before, after jobs.Job) {
	t.Helper()
	var databaseNow time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		t.Fatal(err)
	}
	if !after.AvailableAt.Before(before.AvailableAt) || after.AvailableAt.After(databaseNow) || !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("input wake did not advance availability immediately: before=%s after=%s database_now=%s", before.AvailableAt, after.AvailableAt, databaseNow)
	}
	after.AvailableAt, after.UpdatedAt = before.AvailableAt, before.UpdatedAt
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("input wake changed other scheduling fields: before=%+v after=%+v", before, after)
	}
}

func snapshotRevisionInputWakeJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queue *jobs.Repository, jobID string) jobs.Job {
	t.Helper()
	// Real acquisition above first proves the two-second deferral. Give these
	// fixture rows a longer deadline so slow setup cannot elapse it and mask an
	// incorrect wake. The locked-row case separately exercises the real timer.
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp()+interval '1 minute' WHERE job_id=$1::uuid AND state='queued'`, jobID); err != nil {
		t.Fatal(err)
	}
	return revisionInputPriorityJob(t, ctx, queue, jobID)
}
