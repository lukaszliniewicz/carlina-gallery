//go:build integration

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRevisionSourceInputPriorityInheritancePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 16, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal("open configured disposable PostgreSQL database failed")
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{
		LeaseDuration: time.Minute, RetryBase: 2 * time.Millisecond,
		RetryMax: 2 * time.Millisecond, ReapLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	suffix := "priority-" + strconv.FormatInt(time.Now().UnixNano(), 36)

	for _, test := range []struct {
		name     string
		consumer int16
		want     int16
	}{
		{name: "foreground new generation inherits 900", consumer: 900, want: 900},
		{name: "low priority new generation retains floor 70", consumer: 5, want: 70},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+strconv.Itoa(int(test.consumer)), false)
			consumer := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"-new-"+strconv.Itoa(int(test.consumer)), 2, test.consumer)
			assertRevisionInputPriorityDeferred(t, ctx, repository, consumer, fixture.RevisionID)
			head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
			fixture.trackJob(head.jobID)
			job := revisionInputPriorityJob(t, ctx, queue, head.jobID)
			if head.generation != 2 || job.Priority != test.want || job.Queue != "source" || job.Kind != "source.input" || job.State != jobs.StateQueued {
				t.Fatalf("new acquisition generation=%d priority=%d queue=%s kind=%s state=%s", head.generation, job.Priority, job.Queue, job.Kind, job.State)
			}
			assertRevisionInputPrioritySingleGeneration(t, ctx, pool, fixture, head)
		})
	}

	t.Run("queued shared head promotes monotonically and wins the real source claim", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"shared", false)
		background := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"background", 2, 5)
		assertRevisionInputPriorityDeferred(t, ctx, repository, background, fixture.RevisionID)
		head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
		fixture.trackJob(head.jobID)
		before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		backlogPayload, err := json.Marshal(map[string]string{"revision_id": fixture.RevisionID})
		if err != nil {
			t.Fatal(err)
		}
		backlog, err := queue.Enqueue(ctx, jobs.EnqueueRequest{
			Queue: "source", Kind: "source.input", Payload: backlogPayload, Priority: 100,
			IdempotencyKey: suffix + "-lower-source-backlog", MaxAttempts: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		fixture.trackJob(backlog.Job.ID)
		materialization, err := queue.Enqueue(ctx, jobs.EnqueueRequest{
			Queue: "source", Kind: "source.materialize", Payload: json.RawMessage(`{}`), Priority: 70,
			IdempotencyKey: suffix + "-unrelated-materialization", MaxAttempts: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		fixture.trackJob(materialization.Job.ID)
		foreground := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"foreground", 3, 900)
		assertRevisionInputPriorityDeferred(t, ctx, repository, foreground, fixture.RevisionID)
		after := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		assertRevisionInputOnlyPriorityChanged(t, before, after, 900)
		if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != head {
			t.Fatalf("promotion changed the acquisition head: before=%+v after=%+v", head, observed)
		}
		var promotedVersion string
		if err := pool.QueryRow(ctx, `SELECT xmin::text FROM carlina.jobs WHERE job_id=$1::uuid`, head.jobID).Scan(&promotedVersion); err != nil {
			t.Fatal(err)
		}
		lower := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"lower", 4, 20)
		assertRevisionInputPriorityDeferred(t, ctx, repository, lower, fixture.RevisionID)
		assertRevisionInputOnlyPriorityChanged(t, after, revisionInputPriorityJob(t, ctx, queue, head.jobID), 900)
		var lowerVersion string
		if err := pool.QueryRow(ctx, `SELECT xmin::text FROM carlina.jobs WHERE job_id=$1::uuid`, head.jobID).Scan(&lowerVersion); err != nil {
			t.Fatal(err)
		}
		if lowerVersion != promotedVersion {
			t.Fatalf("lower-priority consumer performed a no-op acquisition UPDATE: xmin %s -> %s", promotedVersion, lowerVersion)
		}
		if got := revisionInputPriorityJob(t, ctx, queue, backlog.Job.ID); !reflect.DeepEqual(got, backlog.Job) {
			t.Fatalf("non-head source.input changed: before=%+v after=%+v", backlog.Job, got)
		}
		if got := revisionInputPriorityJob(t, ctx, queue, materialization.Job.ID); !reflect.DeepEqual(got, materialization.Job) {
			t.Fatalf("unrelated source.materialize changed: before=%+v after=%+v", materialization.Job, got)
		}
		assertRevisionInputPrioritySingleGeneration(t, ctx, pool, fixture, head)
		claimed, found, err := queue.Claim(ctx, "source", suffix+"-real-source-claim")
		if err != nil || !found || claimed.ID != head.jobID || claimed.Priority != 900 {
			t.Fatalf("real source claim id=%s priority=%d found=%t error=%v, want promoted head %s", claimed.ID, claimed.Priority, found, err, head.jobID)
		}
	})

	t.Run("locked queued head defers without waiting and promotes after release", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"locked", false)
		background := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"locked-background", 2, 5)
		assertRevisionInputPriorityDeferred(t, ctx, repository, background, fixture.RevisionID)
		head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
		fixture.trackJob(head.jobID)
		before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		foreground := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"locked-foreground", 3, 900)
		barrier, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = barrier.Rollback(ctx) }()
		var lockedID string
		if err := barrier.QueryRow(ctx, `SELECT job_id::text FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, head.jobID).Scan(&lockedID); err != nil {
			t.Fatal(err)
		}
		bounded, boundedCancel := context.WithTimeout(ctx, time.Second)
		defer boundedCancel()
		assertRevisionInputPriorityDeferred(t, bounded, repository, foreground, fixture.RevisionID)
		assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), 70)
		if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != head {
			t.Fatalf("locked promotion changed acquisition head: before=%+v after=%+v", head, observed)
		}
		assertRevisionInputPrioritySingleGeneration(t, ctx, pool, fixture, head)
		if err := barrier.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		retry := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"unlocked-foreground", 4, 900)
		assertRevisionInputPriorityDeferred(t, ctx, repository, retry, fixture.RevisionID)
		assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), 900)
		assertRevisionInputPrioritySingleGeneration(t, ctx, pool, fixture, head)
	})

	for _, state := range []jobs.State{jobs.StateRunning, jobs.StateWaiting} {
		t.Run(string(state)+" acquisition retains priority and lease state", func(t *testing.T) {
			fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+string(state), false)
			background := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+string(state)+"-background", 2, 5)
			assertRevisionInputPriorityDeferred(t, ctx, repository, background, fixture.RevisionID)
			head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
			fixture.trackJob(head.jobID)
			producer := claimRevisionSourceInputJobByID(t, ctx, pool, queue, head.jobID, "source", "source.input", suffix+string(state)+"-producer")
			if state == jobs.StateWaiting {
				transaction, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = transaction.Rollback(ctx) }()
				if _, err := queue.WaitTx(ctx, transaction, producer, jobs.Failure{Code: "source.synthetic_wait", Message: "synthetic dependency wait", Retryable: true}); err != nil {
					t.Fatal(err)
				}
				if err := transaction.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
			foreground := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+string(state)+"-foreground", 3, 900)
			assertRevisionInputPriorityDeferred(t, ctx, repository, foreground, fixture.RevisionID)
			assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), 70)
			if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != head {
				t.Fatalf("active acquisition head changed: before=%+v after=%+v", head, observed)
			}
		})
	}

	t.Run("stale and foreign consumers cannot promote a shared head", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"authority", false)
		background := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"authority-background", 2, 5)
		assertRevisionInputPriorityDeferred(t, ctx, repository, background, fixture.RevisionID)
		head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
		fixture.trackJob(head.jobID)
		before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		live := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"stale", 3, 900)
		stale := live
		if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&stale.Token); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.AcquireRevisionSourceInput(ctx, stale, fixture.RevisionID); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("stale consumer error=%v, want lease lost", err)
		}
		foreignFixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"foreign", false)
		foreign := newRevisionInputPriorityConsumer(t, ctx, pool, queue, foreignFixture, suffix+"foreign-consumer", 2, 900)
		foreignBefore := revisionInputPriorityJob(t, ctx, queue, foreign.JobID)
		if _, err := repository.AcquireRevisionSourceInput(ctx, foreign, fixture.RevisionID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign consumer error=%v, want not found", err)
		}
		if got := revisionInputPriorityJob(t, ctx, queue, foreign.JobID); !reflect.DeepEqual(got, foreignBefore) {
			t.Fatalf("foreign consumer changed: before=%+v after=%+v", foreignBefore, got)
		}
		assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), 70)
		if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != head {
			t.Fatalf("unauthorized consumer changed acquisition head: before=%+v after=%+v", head, observed)
		}
	})

	t.Run("mismatched queued acquisition payload cannot inherit priority", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"payload", false)
		background := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"payload-background", 2, 5)
		assertRevisionInputPriorityDeferred(t, ctx, repository, background, fixture.RevisionID)
		head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
		fixture.trackJob(head.jobID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET payload=jsonb_build_object('revision_id',gen_random_uuid()::text) WHERE job_id=$1::uuid`, head.jobID); err != nil {
			t.Fatal(err)
		}
		before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		foreground := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"payload-foreground", 3, 900)
		assertRevisionInputPriorityDeferred(t, ctx, repository, foreground, fixture.RevisionID)
		assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), 70)
		assertRevisionInputPrioritySingleGeneration(t, ctx, pool, fixture, head)
	})

	t.Run("ready input keeps its existing hold and producer behavior", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"ready", true)
		head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
		before := revisionInputPriorityJob(t, ctx, queue, head.jobID)
		foreground := newRevisionInputPriorityConsumer(t, ctx, pool, queue, fixture, suffix+"ready-foreground", 2, 900)
		input, err := repository.AcquireRevisionSourceInput(ctx, foreground, fixture.RevisionID)
		if err != nil || input.Hold == nil || input.DeferredJob != nil {
			t.Fatalf("ready input hold=%+v deferred=%+v error=%v", input.Hold, input.DeferredJob, err)
		}
		fixture.trackHold(*input.Hold)
		if input.Hold.InputID != fixture.InputID || input.ObjectKey != fixture.InputObjectKey {
			t.Fatalf("ready input changed: %+v", input)
		}
		assertRevisionInputOnlyPriorityChanged(t, before, revisionInputPriorityJob(t, ctx, queue, head.jobID), before.Priority)
		if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != head {
			t.Fatalf("ready input head changed: before=%+v after=%+v", head, observed)
		}
	})
}

type revisionInputPriorityHead struct {
	jobID      string
	generation int64
	document   string
}

func readRevisionInputPriorityHead(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture revisionSourceInputFixture) revisionInputPriorityHead {
	t.Helper()
	var head revisionInputPriorityHead
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, to_jsonb(head)::text
		FROM carlina.source_revision_inputs AS head WHERE revision_id=$1::uuid AND library_id=$2::uuid`,
		fixture.RevisionID, fixture.LibraryID).Scan(&head.jobID, &head.generation, &head.document); err != nil {
		t.Fatal(err)
	}
	return head
}

func newRevisionInputPriorityConsumer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queue *jobs.Repository,
	fixture revisionSourceInputFixture, suffix string, generation int, priority int16,
) jobs.Lease {
	t.Helper()
	lease := newRevisionSourceInputDerivativeLease(t, ctx, pool, queue, fixture, suffix, generation)
	result, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=$4
		WHERE job_id=$1::uuid AND state='running' AND lease_owner=$2 AND lease_token=$3::uuid`,
		lease.JobID, lease.WorkerID, lease.Token, priority)
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("set current leased consumer priority: rows=%d error=%v", result.RowsAffected(), err)
	}
	return lease
}

func assertRevisionInputPriorityDeferred(t *testing.T, ctx context.Context, repository *Repository, consumer jobs.Lease, revisionID string) {
	t.Helper()
	input, err := repository.AcquireRevisionSourceInput(ctx, consumer, revisionID)
	if err != nil || input.DeferredJob == nil || input.Hold != nil {
		t.Fatalf("AcquireRevisionSourceInput() deferred=%+v hold=%+v error=%v", input.DeferredJob, input.Hold, err)
	}
	if input.DeferredJob.State != jobs.StateQueued || input.DeferredJob.AttemptCount != 1 || input.DeferredJob.FailureCount != 0 || input.DeferredJob.LastErrorCode != sourceInputPendingCode {
		t.Fatalf("consumer deferral changed retry budget/state: %+v", input.DeferredJob)
	}
	assertRevisionSourceInputDeferralDelay(t, *input.DeferredJob)
}

func revisionInputPriorityJob(t *testing.T, ctx context.Context, queue *jobs.Repository, jobID string) jobs.Job {
	t.Helper()
	job, err := queue.Get(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func assertRevisionInputOnlyPriorityChanged(t *testing.T, before, after jobs.Job, want int16) {
	t.Helper()
	if after.Priority != want {
		t.Fatalf("acquisition priority=%d, want %d", after.Priority, want)
	}
	after.Priority = before.Priority
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("priority inheritance changed other acquisition fields: before=%+v after=%+v", before, after)
	}
}

func assertRevisionInputPrioritySingleGeneration(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture revisionSourceInputFixture, want revisionInputPriorityHead) {
	t.Helper()
	if observed := readRevisionInputPriorityHead(t, ctx, pool, fixture); observed != want {
		t.Fatalf("acquisition head changed: before=%+v after=%+v", want, observed)
	}
	var heads, jobsForGeneration int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, fixture.RevisionID).Scan(&heads); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE idempotency_key=$1`,
		fmt.Sprintf("source.input:%s:%d", fixture.RevisionID, want.generation)).Scan(&jobsForGeneration); err != nil {
		t.Fatal(err)
	}
	if heads != 1 || jobsForGeneration != 1 {
		t.Fatalf("duplicate input handoff: heads=%d acquisition jobs=%d, want one each", heads, jobsForGeneration)
	}
}
