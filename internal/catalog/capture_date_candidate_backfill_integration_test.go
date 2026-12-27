//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCandidateBackfillFreezesBeforePublishingAndReplaysPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-backfill." + suffix
	if _, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='historic_2020-01-02_03-04-05.jpg',source_modified_at='2020-01-02T03:04:05Z'::timestamptz WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}

	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	input := CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-backfill-start-" + suffix}
	started, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, input)
	if err != nil || started.Generation != 1 || started.Run == nil || started.Run.State != "queued" {
		t.Fatalf("StartCandidateBackfill() = %+v, %v", started, err)
	}
	replayed, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, input)
	if err != nil || !replayed.Replayed || replayed.Generation != 1 {
		t.Fatalf("exact replay = %+v, %v", replayed, err)
	}
	var runs, commands, startAudits int
	if err := pool.QueryRow(ctx, `SELECT count(*),(SELECT count(*) FROM carlina.capture_date_candidate_backfill_commands WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='capture_date_candidate_backfill.start') FROM carlina.capture_date_candidate_backfill_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&runs, &commands, &startAudits); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || commands != 1 || startAudits != 1 {
		t.Fatalf("start provenance runs=%d commands=%d audits=%d", runs, commands, startAudits)
	}

	for pass := 0; pass < 3; pass++ {
		currentJobID, claimErr := candidateBackfillCurrentJobID(ctx, pool, fixture.LibraryID)
		if errors.Is(claimErr, jobs.ErrNotFound) {
			break
		}
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		job, claimErr := claimCatalogJobByID(ctx, pool, jobRepository, currentJobID,
			"media", CandidateBackfillJobKind, "candidate-backfill-test-worker", time.Minute)
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if job.Kind != CandidateBackfillJobKind {
			t.Fatalf("claimed unexpected job %s", job.Kind)
		}
		if _, processErr := repository.ProcessCaptureDateCandidateBackfill(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	status, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.State != "completed" {
		t.Fatalf("completed status = %+v, %v", status, err)
	}
	if status.Run.Progress.Examined != 2 || status.Run.Progress.Frozen != 1 || status.Run.Progress.Processed != 1 || status.Run.Progress.Changed != 1 || status.Run.Progress.FilenameAppended != 1 || status.Run.Progress.SourceAppended != 1 || status.CursorEpoch != 1 {
		t.Fatalf("completion progress = %+v epoch=%d", status.Run.Progress, status.CursorEpoch)
	}
	var facts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_revision_date_facts WHERE revision_id=$1::uuid AND (source,rule_version) IN (('filename','filename-date-v1'),('source','source-modified-v1'))`, fixture.ManagedRevisionID).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if facts != 2 {
		t.Fatalf("candidate facts = %d, want 2", facts)
	}
}

func TestCandidateBackfillControlCASReplayAndAuthorizationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-control." + suffix
	if _, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	jobRepository, err := jobs.New(pool, jobs.Options{RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	// Two browser retries that reach PostgreSQL concurrently must yield one
	// command/run, not two quiet winners.  Both calls are allowed to return the
	// authoritative state, but exactly one is a replay.
	input := CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-concurrent-" + suffix}
	ready := make(chan struct{})
	start := make(chan struct{})
	type result struct {
		status CandidateBackfillStatus
		err    error
	}
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			ready <- struct{}{}
			<-start
			status, callErr := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, input)
			results <- result{status, callErr}
		}()
	}
	<-ready
	<-ready
	close(start)
	wait.Wait()
	close(results)
	replays := 0
	for got := range results {
		if got.err != nil {
			t.Fatalf("concurrent StartCandidateBackfill error = %v", got.err)
		}
		if got.status.Generation != 1 || got.status.Run == nil {
			t.Fatalf("concurrent StartCandidateBackfill status = %+v", got.status)
		}
		if got.status.Replayed {
			replays++
		}
	}
	if replays != 1 {
		t.Fatalf("concurrent exact replay count = %d, want 1", replays)
	}
	if _, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-stale-" + suffix}); !errors.Is(err, ErrCandidateBackfillGeneration) {
		t.Fatalf("distinct-key stale generation error = %v, want ErrCandidateBackfillGeneration", err)
	}
	var runs, commands, audits int
	if err := pool.QueryRow(ctx, `SELECT count(*),(SELECT count(*) FROM carlina.capture_date_candidate_backfill_commands WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='capture_date_candidate_backfill.start') FROM carlina.capture_date_candidate_backfill_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&runs, &commands, &audits); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || commands != 1 || audits != 1 {
		t.Fatalf("concurrent provenance runs=%d commands=%d audits=%d", runs, commands, audits)
	}

	wrongCSRF := actor
	wrongCSRF.CSRFHash = "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := repository.CandidateBackfillStatus(ctx, wrongCSRF, fixture.LibraryID); !errors.Is(err, ErrCandidateBackfillAccessDenied) {
		t.Fatalf("wrong CSRF status = %v", err)
	}
	wrongSession := actor
	wrongSession.SessionID = fixture.ManagedRevisionID
	if _, err := repository.CandidateBackfillStatus(ctx, wrongSession, fixture.LibraryID); !errors.Is(err, ErrCandidateBackfillAccessDenied) {
		t.Fatalf("unknown session status = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID); !errors.Is(err, ErrCandidateBackfillAccessDenied) {
		t.Fatalf("viewer status = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner',state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID); !errors.Is(err, ErrCandidateBackfillAccessDenied) {
		t.Fatalf("inactive membership status = %v", err)
	}
	// Do not leak this deliberately unprocessed run into the shared media queue:
	// later integration cases must never accidentally claim another library's
	// durable work just because they use the same disposable database.
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if cancelled, err := repository.CancelCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 1, IdempotencyKey: "candidate-control-cleanup-" + suffix}); err != nil || cancelled.Run == nil || cancelled.Run.State != "cancelled" {
		t.Fatalf("control test cleanup cancel = %+v, %v", cancelled, err)
	}
}

func TestCandidateBackfillSharedJobRepositoryLeasePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-lease." + suffix
	if _, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	longLeaseJobs, err := jobs.New(pool, jobs.Options{LeaseDuration: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, longLeaseJobs)
	if err != nil {
		t.Fatal(err)
	}
	started, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-lease-" + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start lease test = %+v, %v", started, err)
	}
	queue := "candidatelease" + suffix
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET queue=$1 WHERE job_id=(SELECT root_job_id FROM carlina.capture_date_candidate_backfill_runs WHERE library_id=$2::uuid ORDER BY created_at DESC LIMIT 1)`, queue, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	job, found, err := longLeaseJobs.ClaimKind(ctx, queue, CandidateBackfillJobKind, "candidate-lease-worker")
	if err != nil || !found {
		t.Fatalf("claim long lease candidate job found=%t err=%v", found, err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	heartbeated, err := repository.jobs.HeartbeatTx(ctx, transaction, job.CurrentLease(), json.RawMessage(`{"phase":"lease-test"}`))
	if err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var extended bool
	if err := pool.QueryRow(ctx, `SELECT lease_expires_at > clock_timestamp()+interval '90 seconds' FROM carlina.jobs WHERE job_id=$1::uuid`, heartbeated.ID).Scan(&extended); err != nil {
		t.Fatal(err)
	}
	if !extended {
		t.Fatal("catalog heartbeat did not retain the injected two-minute lease")
	}
	if _, err := repository.FailCaptureDateCandidateBackfill(ctx, heartbeated, jobs.Failure{Code: "candidate.lease.cleanup", Message: "lease composition test cleanup", Retryable: false}); err != nil {
		t.Fatal(err)
	}
	cancelled, err := repository.CancelCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 1, IdempotencyKey: "candidate-lease-cleanup-" + suffix})
	if err != nil || cancelled.Run == nil || cancelled.Run.State != "cancelled" {
		t.Fatalf("lease test cleanup cancel = %+v, %v", cancelled, err)
	}
}

func TestCandidateBackfillCancelDeadRetryAndSourceStalePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-lifecycle." + suffix
	if _, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey,
		"historic_2020-01-02_03-04-05.jpg")
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	jobRepository, err := jobs.New(pool, jobs.Options{RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	started, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-cancel-" + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start cancellable run = %+v, %v", started, err)
	}
	cancelled, err := repository.CancelCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 1, IdempotencyKey: "candidate-cancel-now-" + suffix})
	if err != nil || cancelled.Generation != 2 || cancelled.Run == nil || cancelled.Run.State != "cancelled" {
		t.Fatalf("immediate cancel = %+v, %v", cancelled, err)
	}

	started, err = repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 2, IdempotencyKey: "candidate-dead-" + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start dead run = %+v, %v", started, err)
	}
	deadReached := false
	for attempts := 0; attempts < int(candidateBackfillMaxAttempts)+2; attempts++ {
		currentJobID, claimErr := candidateBackfillCurrentJobID(ctx, pool, fixture.LibraryID)
		if claimErr != nil {
			t.Fatalf("load dead run current job = %v", claimErr)
		}
		job, claimErr := claimCatalogJobByID(ctx, pool, jobRepository, currentJobID,
			"media", CandidateBackfillJobKind, "candidate-dead-worker", time.Minute)
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		failed, failErr := repository.FailCaptureDateCandidateBackfill(ctx, job, jobs.Failure{Code: "candidate.backfill.test", Message: "forced test failure", Retryable: true})
		if failErr != nil {
			t.Fatal(failErr)
		}
		if failed.State == jobs.StateDead {
			deadReached = true
			break
		}
		if failed.State != jobs.StateQueued {
			t.Fatalf("retry failure state = %q", failed.State)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid AND state='queued'`, failed.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !deadReached {
		t.Fatal("candidate backfill retry budget did not reach dead state")
	}
	dead, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || dead.Run == nil || dead.Run.State != "dead" {
		t.Fatalf("dead status = %+v, %v", dead, err)
	}
	retried, err := repository.RetryCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 3, IdempotencyKey: "candidate-retry-" + suffix})
	if err != nil || retried.Generation != 4 || retried.Run == nil || retried.Run.State != "queued" {
		t.Fatalf("retry dead run = %+v, %v", retried, err)
	}

	// Freeze both fixture revisions, revoke the DAV grant between the durable
	// phases, and prove that the source item is counted stale rather than
	// publishing a candidate under lost authority.
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='historic_2020-01-02_03-04-05.jpg',source_modified_at='2020-01-02T03:04:05Z'::timestamptz WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}
	currentJobID, err := candidateBackfillCurrentJobID(ctx, pool, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	job, err := claimCatalogJobByID(ctx, pool, jobRepository, currentJobID,
		"media", CandidateBackfillJobKind, "candidate-stale-freeze", time.Minute)
	if err != nil {
		t.Fatalf("claim freeze job = %v", err)
	}
	if _, err := repository.ProcessCaptureDateCandidateBackfill(ctx, job); err != nil {
		t.Fatal(err)
	}
	var frozenSourceItems int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.capture_date_candidate_backfill_work_items AS work
		JOIN carlina.capture_date_candidate_backfill_runs AS run
		  ON run.run_id=work.run_id AND run.library_id=work.library_id
		WHERE run.library_id=$1::uuid AND run.state='publishing'
		  AND work.revision_id=$2::uuid`, fixture.LibraryID, fixture.SourceRevisionID).Scan(&frozenSourceItems); err != nil {
		t.Fatal(err)
	}
	if frozenSourceItems != 1 {
		t.Fatalf("source candidate freeze witness count=%d, want 1", frozenSourceItems)
	}
	revoked, err := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.RowsAffected() != 1 {
		t.Fatalf("revoke fixture source grant affected %d rows, want 1", revoked.RowsAffected())
	}
	var grantState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_grants WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID).Scan(&grantState); err != nil {
		t.Fatal(err)
	}
	if grantState != "revoked" {
		t.Fatalf("committed fixture source grant state=%q, want revoked", grantState)
	}
	currentJobID, err = candidateBackfillCurrentJobID(ctx, pool, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	job, err = claimCatalogJobByID(ctx, pool, jobRepository, currentJobID,
		"media", CandidateBackfillJobKind, "candidate-stale-publish", time.Minute)
	if err != nil {
		t.Fatalf("claim publish job = %v", err)
	}
	if _, err := repository.ProcessCaptureDateCandidateBackfill(ctx, job); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || completed.Run == nil || completed.Run.State != "completed" || completed.Run.Progress.Stale < 1 || completed.Run.Progress.Changed < 1 {
		t.Fatalf("source authority completion = %+v, %v", completed, err)
	}
	var sourceFacts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_revision_date_facts WHERE revision_id=$1::uuid AND source IN ('filename','source')`, fixture.SourceRevisionID).Scan(&sourceFacts); err != nil {
		t.Fatal(err)
	}
	if sourceFacts != 0 {
		t.Fatalf("revoked source candidate facts = %d, want 0", sourceFacts)
	}
	var commandID string
	if err := pool.QueryRow(ctx, `SELECT command_id::text FROM carlina.capture_date_candidate_backfill_commands WHERE library_id=$1::uuid ORDER BY created_at LIMIT 1`, fixture.LibraryID).Scan(&commandID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_commands SET request_id='tampered' WHERE command_id=$1::uuid`, commandID); err == nil {
		t.Fatal("candidate command history update unexpectedly succeeded")
	}
}

func TestCandidateBackfillPublishesActiveTimezoneResultsAndFencesCursorsPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-timezone." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	resolver, err := capturetime.NewProductionResolver()
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	timezoneRepository, err := capturetime.NewRepository(pool, resolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	zone := "America/New_York"
	timezoneActor := capturetime.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: "candidate-timezone"}
	pending, err := timezoneRepository.Update(ctx, timezoneActor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 0})
	if err != nil || pending.Pending == nil {
		t.Fatalf("activate candidate timezone policy = %+v, %v", pending, err)
	}
	policyJob, found, err := jobRepository.ClaimKind(ctx, "media", capturetime.ReprocessJobKind, "candidate-timezone-policy")
	if err != nil || !found {
		t.Fatalf("claim timezone policy found=%t err=%v", found, err)
	}
	if state, processErr := timezoneRepository.ProcessCaptureTimezoneReprocess(ctx, policyJob); processErr != nil || state != jobs.StateSucceeded {
		t.Fatalf("activate timezone policy state=%q err=%v", state, processErr)
	}

	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Limit: 1, CaptureFactProjectionV2: true})
	if err != nil || before.NextCursor == "" {
		t.Fatalf("pre-backfill timeline cursor = %+v, %v", before, err)
	}
	oldFolder := captureCorrectionFolderCursor(t, ctx, pool, fixture)
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='historic_2026-03-08_02-30-00.jpg',source_modified_at=NULL WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetCaptureTimezonePublisher(timezoneRepository)
	started, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-timezone-backfill-" + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start candidate timezone backfill = %+v, %v", started, err)
	}
	processCandidateBackfillUntilIdle(t, ctx, jobRepository, repository, "candidate-timezone-worker")
	status, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.State != "completed" || status.CursorEpoch < 1 {
		t.Fatalf("timezone candidate completion = %+v, %v", status, err)
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Limit: 1, Cursor: before.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("pre-backfill timeline cursor error = %v", err)
	}
	if _, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Limit: 10, Cursor: oldFolder}); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("pre-backfill folder cursor error = %v", err)
	}
	projected, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Limit: 10, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	item := timelineItem(projected, fixture.ManagedAssetID)
	if item == nil || item.CapturedAt != nil || item.CaptureProvenance != "filename_local_unresolved" || item.CapturedLocal != "2026-03-08T02:30:00" {
		t.Fatalf("nonexistent wall time entered UTC projection = %+v", item)
	}
	var statusValue string
	if err := pool.QueryRow(ctx, `SELECT status FROM carlina.capture_timezone_policy_results result JOIN carlina.capture_timezone_policy_states state ON state.active_policy_revision_id=result.policy_revision_id WHERE result.fact_revision_id=$1::uuid`, fixture.ManagedRevisionID).Scan(&statusValue); err != nil {
		t.Fatal(err)
	}
	if statusValue != "nonexistent" {
		t.Fatalf("derived timezone result = %q, want nonexistent", statusValue)
	}
}

// This qualification-only gate is intentionally opt-in: it inserts a
// representative 140k managed-revision library, records the actual bounded
// freeze plan, and proves that one worker phase freezes only 250 witnesses.
// It is excluded from normal integration runs because the fixture itself is
// substantial, not because the production path is allowed to be unbounded.
func TestCandidateBackfillFreezePlanAt140kPostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_CANDIDATE_BACKFILL_SCALE") != "1" {
		t.Skip("set CARLINA_CANDIDATE_BACKFILL_SCALE=1 for the 140k candidate-backfill qualification gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.candidate-scale." + suffix
	if _, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	// The common visibility fixture contains two ready revisions. Mark both
	// witness classes as already historical so the scale gate's first page is
	// exactly 250 of the 140k generated candidate rows, rather than spending two
	// slots proving that non-candidate fixture rows are merely examined.
	fixtureLocal := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	fixtureInstant := fixtureLocal.Add(time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,captured_local,precision) VALUES ($1::uuid,$2::uuid,$3::uuid,'filename','filename-date-v1','unresolved_local','filename_structured',$4,'second'),($5::uuid,$6::uuid,$3::uuid,'filename','filename-date-v1','unresolved_local','filename_structured',$4,'second')`, fixture.ManagedRevisionID, fixture.ManagedAssetID, fixture.LibraryID, fixtureLocal, fixture.SourceRevisionID, fixture.SourceAssetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,resolved_at,precision) VALUES ($1::uuid,$2::uuid,$3::uuid,'source','source-modified-v1','resolved','source_reported',$4,'second'),($5::uuid,$6::uuid,$3::uuid,'source','source-modified-v1','resolved','source_reported',$4,'second')`, fixture.ManagedRevisionID, fixture.ManagedAssetID, fixture.LibraryID, fixtureInstant, fixture.SourceRevisionID, fixture.SourceAssetID); err != nil {
		t.Fatal(err)
	}
	// Keep the shared two-row fixture outside the first raw frontier. The worker
	// must still examine every historical revision eventually, but this scale
	// gate needs its first 250-row phase to be exactly the generated candidates.
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET created_at=clock_timestamp()+interval '1 hour' WHERE revision_id IN ($1::uuid,$2::uuid)`, fixture.ManagedRevisionID, fixture.SourceRevisionID); err != nil {
		t.Fatal(err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `CREATE TEMP TABLE candidate_backfill_scale (asset_id uuid PRIMARY KEY, blob_id uuid NOT NULL, revision_id uuid NOT NULL, inspection_job_id uuid NOT NULL, ordinal integer NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO candidate_backfill_scale(asset_id,blob_id,revision_id,inspection_job_id,ordinal) SELECT gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),value FROM generate_series(1,140000) AS value`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT inspection_job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM candidate_backfill_scale`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.blobs(blob_id,library_id,store_id,purpose,object_key,sha256,byte_length,media_type) SELECT scale.blob_id,$1::uuid,library.original_store_id,'original','candidate-scale/' || scale.ordinal,lpad(md5('candidate-scale-' || scale.ordinal::text),64,'0'),128,'image/jpeg' FROM candidate_backfill_scale scale JOIN carlina.libraries library ON library.library_id=$1::uuid`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) SELECT asset_id,$1::uuid FROM candidate_backfill_scale`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT scale.revision_id,scale.asset_id,$1::uuid,scale.blob_id,1,'historic_2020-01-02_03-04-05.jpg','image/jpeg',128,lpad(md5('candidate-scale-revision-' || scale.ordinal::text),64,'0'),'ready',32,24,32,24,1,'candidate-scale-v1',clock_timestamp(),scale.inspection_job_id FROM candidate_backfill_scale scale`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `UPDATE carlina.assets asset SET current_revision_id=scale.revision_id FROM candidate_backfill_scale scale WHERE asset.asset_id=scale.asset_id`); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE carlina.asset_revisions, carlina.assets, carlina.blobs, carlina.asset_revision_date_facts`); err != nil {
		t.Fatal(err)
	}
	readPlan := func(query string, arguments ...any) string {
		t.Helper()
		rows, queryErr := pool.Query(ctx, query, arguments...)
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if scanErr := rows.Scan(&line); scanErr != nil {
				t.Fatal(scanErr)
			}
			plan.WriteString(line)
			plan.WriteByte('\n')
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			t.Fatal(rowsErr)
		}
		return plan.String()
	}
	assertFrontierPlan := func(label, plan string) {
		t.Helper()
		if strings.Contains(plan, "Seq Scan on asset_revisions") || strings.Contains(plan, "Parallel Seq Scan on asset_revisions") || strings.Contains(plan, "Bitmap") || strings.Contains(plan, "Sort") || !strings.Contains(plan, "asset_revisions_candidate_backfill_frontier") {
			t.Fatalf("candidate-backfill %s frontier is not index-bounded:\n%s", label, plan)
		}
	}
	assertEligibilityPlan := func(plan string) {
		t.Helper()
		for _, forbidden := range []string{"Seq Scan on asset_revisions", "Parallel Seq Scan on asset_revisions", "Seq Scan on assets", "Parallel Seq Scan on assets", "Seq Scan on blobs", "Parallel Seq Scan on blobs"} {
			if strings.Contains(plan, forbidden) {
				t.Fatalf("candidate-backfill eligibility escaped its 250 revision frontier (%s):\n%s", forbidden, plan)
			}
		}
	}

	var cutoffCreated time.Time
	var cutoffRevision string
	if err := pool.QueryRow(ctx, `SELECT created_at,revision_id::text FROM carlina.asset_revisions WHERE library_id=$1::uuid ORDER BY created_at DESC,asset_revisions.revision_id DESC LIMIT 1`, fixture.LibraryID).Scan(&cutoffCreated, &cutoffRevision); err != nil {
		t.Fatal(err)
	}
	cutoffPlan := readPlan(`EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) SELECT created_at,revision_id::text FROM carlina.asset_revisions WHERE library_id=$1::uuid ORDER BY created_at DESC,asset_revisions.revision_id DESC LIMIT 1`, fixture.LibraryID)
	assertFrontierPlan("start cutoff", cutoffPlan)
	t.Logf("candidate backfill 140k start cutoff plan:\n%s", cutoffPlan)

	frontierSQL := `SELECT revision_id::text,created_at FROM carlina.asset_revisions WHERE library_id=$1::uuid AND (created_at,revision_id) <= ($2::timestamptz,$3::uuid) ORDER BY created_at,asset_revisions.revision_id LIMIT $4`
	firstFrontierPlan := readPlan(`EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) `+frontierSQL, fixture.LibraryID, cutoffCreated, cutoffRevision, candidateBackfillBatch)
	assertFrontierPlan("first freeze", firstFrontierPlan)
	t.Logf("candidate backfill 140k first freeze frontier plan:\n%s", firstFrontierPlan)
	firstRows, err := pool.Query(ctx, frontierSQL, fixture.LibraryID, cutoffCreated, cutoffRevision, candidateBackfillBatch)
	if err != nil {
		t.Fatal(err)
	}
	firstIDs := make([]string, 0, candidateBackfillBatch)
	var firstLastCreated time.Time
	var firstLastRevision string
	for firstRows.Next() {
		var revision string
		var created time.Time
		if err := firstRows.Scan(&revision, &created); err != nil {
			firstRows.Close()
			t.Fatal(err)
		}
		firstIDs, firstLastCreated, firstLastRevision = append(firstIDs, revision), created, revision
	}
	if err := firstRows.Err(); err != nil {
		firstRows.Close()
		t.Fatal(err)
	}
	firstRows.Close()
	if len(firstIDs) != candidateBackfillBatch {
		t.Fatalf("first 140k raw frontier length=%d", len(firstIDs))
	}

	continuationSQL := `SELECT revision_id::text,created_at FROM carlina.asset_revisions WHERE library_id=$1::uuid AND (created_at,revision_id) > ($2::timestamptz,$3::uuid) AND (created_at,revision_id) <= ($4::timestamptz,$5::uuid) ORDER BY created_at,asset_revisions.revision_id LIMIT $6`
	continuationPlan := readPlan(`EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) `+continuationSQL, fixture.LibraryID, firstLastCreated, firstLastRevision, cutoffCreated, cutoffRevision, candidateBackfillBatch)
	assertFrontierPlan("continuation freeze", continuationPlan)
	t.Logf("candidate backfill 140k continuation freeze frontier plan:\n%s", continuationPlan)
	continuationRows, err := pool.Query(ctx, continuationSQL, fixture.LibraryID, firstLastCreated, firstLastRevision, cutoffCreated, cutoffRevision, candidateBackfillBatch)
	if err != nil {
		t.Fatal(err)
	}
	continuationIDs := make([]string, 0, candidateBackfillBatch)
	for continuationRows.Next() {
		var revision string
		var ignored time.Time
		if err := continuationRows.Scan(&revision, &ignored); err != nil {
			continuationRows.Close()
			t.Fatal(err)
		}
		continuationIDs = append(continuationIDs, revision)
	}
	if err := continuationRows.Err(); err != nil {
		continuationRows.Close()
		t.Fatal(err)
	}
	continuationRows.Close()
	if len(continuationIDs) != candidateBackfillBatch {
		t.Fatalf("continuation 140k raw frontier length=%d", len(continuationIDs))
	}

	eligibilitySQL := `WITH frontier AS (SELECT revision_id,ordinality FROM unnest($1::uuid[]) WITH ORDINALITY AS selected(revision_id,ordinality)) SELECT revision.revision_id::text,revision.asset_id::text,revision.source_filename,revision.source_modified_at,revision.created_at,filename_fact.revision_id IS NOT NULL,source_fact.revision_id IS NOT NULL FROM frontier JOIN carlina.asset_revisions revision ON revision.revision_id=frontier.revision_id AND revision.library_id=$2::uuid JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id LEFT JOIN carlina.asset_revision_date_facts filename_fact ON filename_fact.revision_id=revision.revision_id AND filename_fact.source='filename' AND filename_fact.rule_version='filename-date-v1' LEFT JOIN carlina.asset_revision_date_facts source_fact ON source_fact.revision_id=revision.revision_id AND source_fact.source='source' AND source_fact.rule_version='source-modified-v1' WHERE asset.state='active' AND asset.current_revision_id=revision.revision_id AND revision.state='ready' AND (filename_fact.revision_id IS NULL OR source_fact.revision_id IS NULL) AND ` + access.CurrentAssetSourceVisibilitySQL + ` ORDER BY frontier.ordinality`
	eligibilityPlan := readPlan(`EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) `+eligibilitySQL, firstIDs, fixture.LibraryID)
	assertEligibilityPlan(eligibilityPlan)
	t.Logf("candidate backfill 140k eligibility plan:\n%s", eligibilityPlan)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,captured_local,precision) SELECT revision_id,asset_id,library_id,'filename','filename-date-v1','unresolved_local','filename_structured',$2,'second' FROM carlina.asset_revisions WHERE revision_id=ANY($1::uuid[])`, continuationIDs, fixtureLocal); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,resolved_at,precision) SELECT revision_id,asset_id,library_id,'source','source-modified-v1','resolved','source_reported',$2,'second' FROM carlina.asset_revisions WHERE revision_id=ANY($1::uuid[])`, continuationIDs, fixtureInstant); err != nil {
		t.Fatal(err)
	}
	var zeroEligible int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (`+eligibilitySQL+`) AS eligible`, continuationIDs, fixture.LibraryID).Scan(&zeroEligible); err != nil {
		t.Fatal(err)
	}
	if zeroEligible != 0 {
		t.Fatalf("zero-eligible continuation returned %d rows", zeroEligible)
	}

	actor := insertCandidateBackfillActor(t, ctx, pool, fixture.UserID, suffix)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.StartCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: 0, IdempotencyKey: "candidate-scale-" + suffix}); err != nil {
		t.Fatal(err)
	}
	job, found, err := jobRepository.ClaimKind(ctx, "media", CandidateBackfillJobKind, "candidate-scale-freeze")
	if err != nil || !found || job.Kind != CandidateBackfillJobKind {
		t.Fatalf("claim scale freeze job=%+v found=%t err=%v", job, found, err)
	}
	if _, err := repository.ProcessCaptureDateCandidateBackfill(ctx, job); err != nil {
		t.Fatal(err)
	}
	status, err := repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.Progress.Examined != candidateBackfillBatch || status.Run.Progress.Frozen != candidateBackfillBatch || status.Run.Progress.Processed != 0 {
		t.Fatalf("bounded 140k freeze status=%+v err=%v", status, err)
	}
	// The real next worker phase must advance the durable raw-revision cursor
	// even when this entire 250-row page is already historical.  This keeps
	// sparse candidate sets bounded and prevents a worker from repeatedly
	// rereading a large ineligible region.
	job, found, err = jobRepository.ClaimKind(ctx, "media", CandidateBackfillJobKind, "candidate-scale-zero-eligible")
	if err != nil || !found || job.Kind != CandidateBackfillJobKind {
		t.Fatalf("claim scale zero-eligible freeze job=%+v found=%t err=%v", job, found, err)
	}
	if _, err := repository.ProcessCaptureDateCandidateBackfill(ctx, job); err != nil {
		t.Fatal(err)
	}
	status, err = repository.CandidateBackfillStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.Progress.Examined != 2*candidateBackfillBatch || status.Run.Progress.Frozen != candidateBackfillBatch || status.Run.Progress.Processed != 0 {
		t.Fatalf("zero-eligible continuation status=%+v err=%v", status, err)
	}
	cancelled, err := repository.CancelCandidateBackfill(ctx, actor, fixture.LibraryID, CandidateBackfillInput{ExpectedGeneration: status.Generation, IdempotencyKey: "candidate-scale-cleanup-" + suffix})
	if err != nil || cancelled.Run == nil || cancelled.Run.State != "cancelled" {
		t.Fatalf("cancel bounded 140k qualification run=%+v err=%v", cancelled, err)
	}
}

func insertCandidateBackfillActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, suffix string) CandidateBackfillActor {
	t.Helper()
	csrf := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	token := fmt.Sprintf("%x", sha256.Sum256([]byte("candidate-backfill-token-"+suffix)))
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return CandidateBackfillActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "candidate-backfill-test"}
}

func processCandidateBackfillUntilIdle(t *testing.T, ctx context.Context, jobRepository *jobs.Repository, repository *Repository, worker string) {
	t.Helper()
	for pass := 0; pass < 20; pass++ {
		job, found, err := jobRepository.ClaimKind(ctx, "media", CandidateBackfillJobKind, worker)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			return
		}
		if job.Kind != CandidateBackfillJobKind {
			t.Fatalf("unexpected media job %q", job.Kind)
		}
		if _, err := repository.ProcessCaptureDateCandidateBackfill(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("candidate backfill did not become idle")
}
