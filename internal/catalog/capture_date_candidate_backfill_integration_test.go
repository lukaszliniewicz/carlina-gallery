//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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

	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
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
