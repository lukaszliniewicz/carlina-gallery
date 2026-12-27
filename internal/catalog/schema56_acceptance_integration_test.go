//go:build integration

package catalog

// These tests are deliberately separate from the small SQL-shape checks in
// derivative_preparation_integration_test.go.  They exercise the public
// control surface and the durable coordinator against a fresh PostgreSQL
// database.  They never use replication-role bypasses for the rows under
// test; replication-role setup remains limited to synthetic catalog fixtures
// in the older visibility suites.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestDerivativePreparationAuthorizationReplayAndTerminalPostgreSQL covers
// the externally observable control contract.  Owner and manager are both
// admitted; contributor, revoked, foreign and unknown identities are all
// denied without revealing whether a run exists.  It also proves that a
// replay cannot change the generation, and that a terminal run can be
// followed by a new run only through the next generation.
func TestDerivativePreparationAuthorizationReplayAndTerminalPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-control")
	fixture, policyID := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	_ = asset
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	owner := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.owner.start." + suffix}
	manager := insertSchema56Actor(t, ctx, pool, fixture.LibraryID, "manager", suffix+"-manager")
	contributor := insertSchema56Actor(t, ctx, pool, fixture.LibraryID, "contributor", suffix+"-contributor")
	revoked := insertSchema56Actor(t, ctx, pool, fixture.LibraryID, "manager", suffix+"-revoked")
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, revoked.UserID); err != nil {
		t.Fatal(err)
	}
	// Use a real active session without a membership.  Creating a second
	// Schema54Fixture would reactivate the singleton media runtime and make the
	// primary library's already-bound executable scope intentionally stale.
	foreign := insertSchema56UnattachedActor(t, ctx, pool, suffix+"-foreign")
	unknown := DerivativePreparationActor{UserID: foreign.UserID, SessionID: foreign.SessionID, CSRFHash: foreign.CSRFHash, RequestID: "schema56.unknown." + suffix}
	var unknownLibrary string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&unknownLibrary); err != nil {
		t.Fatal(err)
	}

	if _, err := repository.StartDerivativePreparation(ctx, contributor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-contributor"}); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("contributor start = %v, want opaque access denial", err)
	}
	if _, err := repository.DerivativePreparationStatus(ctx, revoked, fixture.LibraryID); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("revoked status = %v, want opaque access denial", err)
	}
	if _, err := repository.StartDerivativePreparation(ctx, foreign, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-foreign"}); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("foreign start = %v, want opaque access denial", err)
	}
	if _, err := repository.DerivativePreparationStatus(ctx, unknown, unknownLibrary); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("unknown status = %v, want opaque access denial", err)
	}

	started, err := repository.StartDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-start." + suffix})
	if err != nil {
		t.Fatalf("owner start: %v", err)
	}
	if started.Generation != 1 || started.Run == nil || started.Run.State != "queued" {
		t.Fatalf("owner start status = %+v", started)
	}
	replayed, err := repository.StartDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-start." + suffix})
	if err != nil || !replayed.Replayed || replayed.Generation != 1 {
		t.Fatalf("exact start replay = status=%+v err=%v", replayed, err)
	}
	if _, err := repository.StartDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema56-start." + suffix}); !errors.Is(err, ErrDerivativePreparationReplay) {
		t.Fatalf("divergent start replay = %v, want replay conflict", err)
	}
	if _, err := repository.StartDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-generation." + suffix}); !errors.Is(err, ErrDerivativePreparationGeneration) {
		t.Fatalf("stale generation start = %v, want generation conflict", err)
	}
	if status, err := repository.DerivativePreparationStatus(ctx, manager, fixture.LibraryID); err != nil || status.Generation != 1 || status.Run == nil {
		t.Fatalf("manager status = %+v err=%v", status, err)
	}

	cancelled, err := repository.CancelDerivativePreparation(ctx, manager, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema56-cancel." + suffix})
	if err != nil {
		t.Fatalf("manager queued cancel: %v", err)
	}
	if cancelled.Generation != 2 || cancelled.Run == nil || cancelled.Run.State != "cancelled" {
		t.Fatalf("queued cancel status = %+v", cancelled)
	}

	// The cancelled run is terminal.  A second Start must create a new run
	// with a new command generation; it must not reopen the old run.
	second, err := repository.StartDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 2, IdempotencyKey: "schema56-second." + suffix})
	if err != nil {
		t.Fatalf("second start after terminal run: %v", err)
	}
	if second.Generation != 3 || second.Run == nil || second.Run.State != "queued" {
		t.Fatalf("second start status = %+v", second)
	}
	if _, err := repository.CancelDerivativePreparation(ctx, owner, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 3, IdempotencyKey: "schema56-second-cancel." + suffix}); err != nil {
		t.Fatalf("second run cleanup: %v", err)
	}
	_ = policyID
}

// TestDerivativePreparationDeadRetrySealedWorksetPostgreSQL forces the
// coordinator job through its bounded retry budget using a millisecond retry
// schedule.  Retry is then accepted only for that dead, sealed run and keeps
// its immutable policy/runtime/frontier witnesses unchanged.
func TestDerivativePreparationDeadRetrySealedWorksetPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-retry")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.retry." + suffix}
	started, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-retry-start." + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start retry fixture = %+v err=%v", started, err)
	}
	var binding, plan, runtimeProfile string
	var bindingGeneration, runtimeGeneration int64
	if err := pool.QueryRow(ctx, `SELECT derivative_policy_binding_id::text,derivative_policy_binding_generation,plan_digest,runtime_profile_id::text,runtime_activation_generation FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&binding, &bindingGeneration, &plan, &runtimeProfile, &runtimeGeneration); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var dead jobs.Job
	for attempt := 0; attempt < 5; attempt++ {
		var found bool
		var claimErr error
		for wait := 0; wait < 20; wait++ {
			dead, found, claimErr = jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-retry-worker")
			if claimErr != nil {
				t.Fatal(claimErr)
			}
			if found {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !found {
			t.Fatalf("retry attempt %d did not reclaim coordinator", attempt+1)
		}
		failed, failErr := repository.FailDerivativePreparation(ctx, dead, jobs.Failure{Code: "schema56.acceptance", Message: "forced acceptance failure", Retryable: true})
		if failErr != nil {
			t.Fatalf("fail attempt %d: %v", attempt+1, failErr)
		}
		// The production retry backoff is intentionally non-zero.  This
		// acceptance fixture owns its disposable job rows, so make each next
		// lease immediately available while preserving the durable failure
		// count and attempt state that the test is asserting.
		if failed.State == jobs.StateQueued {
			if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, failed.ID); err != nil {
				t.Fatal(err)
			}
		}
		if attempt == 4 && failed.State != jobs.StateDead {
			t.Fatalf("final forced failure state=%q, want dead", failed.State)
		}
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "dead" {
		t.Fatalf("preparation state after retry budget = %q, want dead", state)
	}
	retried, err := repository.RetryDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema56-retry-command." + suffix})
	if err != nil {
		t.Fatalf("retry dead run: %v", err)
	}
	if retried.Generation != 2 || retried.Run == nil || retried.Run.State != "scheduling" && retried.Run.State != "queued" {
		t.Fatalf("retry status = %+v", retried)
	}
	var gotBinding, gotPlan, gotProfile string
	var gotBindingGeneration, gotRuntimeGeneration int64
	if err := pool.QueryRow(ctx, `SELECT derivative_policy_binding_id::text,derivative_policy_binding_generation,plan_digest,runtime_profile_id::text,runtime_activation_generation FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&gotBinding, &gotBindingGeneration, &gotPlan, &gotProfile, &gotRuntimeGeneration); err != nil {
		t.Fatal(err)
	}
	if gotBinding != binding || gotBindingGeneration != bindingGeneration || gotPlan != plan || gotProfile != runtimeProfile || gotRuntimeGeneration != runtimeGeneration {
		t.Fatalf("retry retargeted sealed scope: before=%s/%d/%s/%s/%d after=%s/%d/%s/%s/%d", binding, bindingGeneration, plan, runtimeProfile, runtimeGeneration, gotBinding, gotBindingGeneration, gotPlan, gotProfile, gotRuntimeGeneration)
	}
	if _, err := repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 2, IdempotencyKey: "schema56-retry-cancel." + suffix}); err != nil {
		t.Fatalf("retry cleanup: %v", err)
	}
}

// TestDerivativePreparationFiveLeaseExpiryStatusDeadRetryPostgreSQL exercises
// the reaper path separately from explicit FailTx.  Five short leases are
// allowed to expire; Status reconciles the final dead durable job into a dead
// preparation run, after which Retry advances the control generation without
// changing its sealed scope.
func TestDerivativePreparationFiveLeaseExpiryStatusDeadRetryPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-expired-retry")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.expired-retry." + suffix}
	if _, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56.expired-start." + suffix}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Millisecond, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 5; attempt++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-expired-worker")
		if claimErr != nil || !found {
			t.Fatalf("lease-expiry claim %d = job=%+v found=%t err=%v", attempt, job, found, claimErr)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, reapErr := jobRepository.ReapExpiredJobs(ctx); reapErr != nil {
				t.Fatal(reapErr)
			}
			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, job.ID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != string(jobs.StateRunning) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		status, statusErr := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
		if statusErr != nil {
			t.Fatalf("status after lease expiry %d: %v", attempt, statusErr)
		}
		if attempt < 5 {
			if status.Run == nil || status.Run.State == "dead" {
				t.Fatalf("run became dead before fifth lease expiry: attempt=%d status=%+v", attempt, status)
			}
		} else if status.Run == nil || status.Run.State != "dead" {
			t.Fatalf("status after fifth lease expiry = %+v, want dead", status)
		}
	}
	retried, err := repository.RetryDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema56.expired-retry." + suffix})
	if err != nil {
		t.Fatalf("retry after status-dead run: %v", err)
	}
	if retried.Generation != 2 || retried.Run == nil || (retried.Run.State != "queued" && retried.Run.State != "scheduling") {
		t.Fatalf("retry after lease expiry = %+v", retried)
	}
	if _, err := repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 2, IdempotencyKey: "schema56.expired-cancel." + suffix}); err != nil {
		t.Fatal(err)
	}
}

// TestDerivativePreparationDirectDMLGuardsPostgreSQL is intentionally a
// compact matrix: each write is attempted in its own transaction so a
// successful statement cannot be hidden by a later constraint failure.
func TestDerivativePreparationDirectDMLGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-dml")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	// Make the single fixture deterministically ineligible.  The coordinator
	// then closes in its first bounded freeze page, leaving no continuation job
	// behind to interfere with the next acceptance test's ClaimKind worker.
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='pending_metadata' WHERE revision_id=$1::uuid`, asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.dml." + suffix}
	started, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-dml-start." + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start DML fixture = %+v err=%v", started, err)
	}
	querySchema56RunID(t, ctx, pool, fixture.LibraryID)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	job, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-dml-worker")
	if err != nil || !found {
		t.Fatalf("claim DML coordinator = job=%+v found=%t err=%v", job, found, err)
	}
	// Keep the run queued with a valid live coordinator witness so the
	// negative writes below reach schema56's direct-DML guards rather than
	// merely failing because the fixture was incomplete.
	if _, err := repository.ProcessDerivativePreparation(ctx, job); err != nil {
		t.Fatal(err)
	}
	runID := querySchema56RunID(t, ctx, pool, fixture.LibraryID)
	for name, attempt := range map[string]struct {
		statement string
		args      []any
	}{
		"state_head_delete": {`DELETE FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, []any{fixture.LibraryID}},
		"run_delete":        {`DELETE FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid`, []any{runID}},
		"job_link_delete":   {`DELETE FROM carlina.library_derivative_preparation_jobs WHERE run_id=$1::uuid`, []any{runID}},
		"wrong_command":     {`INSERT INTO carlina.library_derivative_preparation_commands(library_id,run_id,command,command_sha256,expected_generation,resulting_generation,actor_user_id,actor_session_id,actor_csrf_hash,request_id,idempotency_key) VALUES($1::uuid,$2::uuid,'nonsense',repeat('a',64),0,1,$3::uuid,$4::uuid,$5,'schema56-forged','schema56-forged')`, []any{fixture.LibraryID, runID, fixture.Actor.UserID, fixture.Actor.SessionID, fixture.Actor.CSRFHash}},
		"run_scope":         {`UPDATE carlina.library_derivative_preparation_runs SET plan_digest=repeat('f',64) WHERE run_id=$1::uuid`, []any{runID}},
		"run_progress":      {`UPDATE carlina.library_derivative_preparation_runs SET examined_count=examined_count+1 WHERE run_id=$1::uuid`, []any{runID}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, attempt.statement, attempt.args...); err == nil {
				t.Fatalf("forged direct DML committed: %s", name)
			}
		})
	}
	// The first coordinator closes the empty freeze phase and queues the
	// scheduling continuation. Cancel that exact run so later package tests do
	// not claim this fixture's same-kind coordinator.
	if _, err := repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema56-dml-cleanup." + suffix}); err != nil {
		t.Fatalf("DML fixture cleanup: %v", err)
	}
}

// TestDerivativePreparationBoundedContinuationPostgreSQL proves the two
// independent bounded pages: freeze is capped at 250 candidates and schedule
// is capped at 50 frozen work items.  The assertions intentionally use rows
// and progress rather than timing, making the gate stable on a quiet or busy
// disposable database.
func TestDerivativePreparationBoundedContinuationPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-bounded")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	const assetCount = 301
	for index := 0; index < assetCount; index++ {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, fmt.Sprintf("%s-asset-%03d", suffix, index))
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.bounded." + suffix}
	if _, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-bounded-start." + suffix}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for processed := 0; processed < 32; processed++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-bounded-worker")
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if !found {
			break
		}
		if _, processErr := repository.ProcessDerivativePreparation(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	var state string
	var examined, frozen, processed, scheduled int64
	if err := pool.QueryRow(ctx, `SELECT state,examined_count,frozen_count,processed_count,scheduled_count FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&state, &examined, &frozen, &processed, &scheduled); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || examined != assetCount || frozen != assetCount || processed != assetCount || scheduled != assetCount {
		t.Fatalf("bounded preparation = state=%q examined=%d frozen=%d processed=%d scheduled=%d", state, examined, frozen, processed, scheduled)
	}
	var coordinatorJobs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_jobs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&coordinatorJobs); err != nil {
		t.Fatal(err)
	}
	// 250+51 freeze pages and 50+50+50+50+50+50+1 schedule pages.
	if coordinatorJobs != 9 {
		t.Fatalf("bounded coordinator job count=%d, want 9", coordinatorJobs)
	}
}

// TestDerivativePreparationRawFrontierContinuesPastFilteredPagePostgreSQL
// guards the distinction between the raw keyset frontier and the hydrated
// eligible workset.  The first raw page is full but every row is ineligible;
// the 251st raw row is eligible.  A coordinator that closes merely because
// its hydrated page is short silently loses the last row.
func TestDerivativePreparationRawFrontierContinuesPastFilteredPagePostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-filtered-frontier")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	const assetCount = 251
	for index := 0; index < assetCount; index++ {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, fmt.Sprintf("%s-asset-%03d", suffix, index))
	}
	// byte_length=0 is valid catalog metadata but fails the preparation
	// eligibility witness.  Keep these rows ready/current so they remain in
	// the raw production frontier rather than disappearing before pagination.
	if _, err := pool.Exec(ctx, `WITH first_page AS (
		SELECT r.revision_id
		FROM carlina.asset_revisions r
		JOIN carlina.assets a ON a.asset_id=r.asset_id AND a.library_id=r.library_id
		WHERE r.library_id=$1::uuid AND a.current_revision_id=r.revision_id
		ORDER BY r.created_at,r.revision_id
		LIMIT 250
	) UPDATE carlina.asset_revisions r SET byte_length=0 FROM first_page WHERE r.revision_id=first_page.revision_id`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.filtered-frontier." + suffix}
	if _, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56.filtered-frontier-start." + suffix}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for processed := 0; processed < 16; processed++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-filtered-frontier-worker")
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if !found {
			break
		}
		if _, processErr := repository.ProcessDerivativePreparation(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	var state string
	var examined, frozen, scheduled, ineligible int64
	if err := pool.QueryRow(ctx, `SELECT state,examined_count,frozen_count,scheduled_count,ineligible_count FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&state, &examined, &frozen, &scheduled, &ineligible); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || examined != assetCount || frozen != 1 || scheduled != 1 || ineligible != assetCount-1 {
		t.Fatalf("filtered raw frontier = state=%q examined=%d frozen=%d scheduled=%d ineligible=%d", state, examined, frozen, scheduled, ineligible)
	}
}

// TestDerivativePreparationSourceAuthorityRevalidationPostgreSQL freezes a
// source-backed row, changes the live source grant between coordinator pages,
// and proves that scheduling revalidates the exact source authority instead
// of issuing a derivative for the stale witness.  The two coordinator pages
// provide a deterministic interleaving point without sleeping on a timing
// race: freeze commits first, then the authority mutation commits, then the
// schedule continuation runs.
func TestDerivativePreparationSourceAuthorityRevalidationPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-source-recheck")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "schema56.source."+suffix)
	actor := insertSchema56SessionForUser(t, ctx, pool, fixture.LibraryID, fixture.SourceOwnerID, "schema56-source-actor."+suffix)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56-source-start." + suffix}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-source-freeze")
	if err != nil || !found {
		t.Fatalf("claim source freeze = job=%+v found=%t err=%v", root, found, err)
	}
	if _, err := repository.ProcessDerivativePreparation(ctx, root); err != nil {
		t.Fatal(err)
	}
	var frozenSourceCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_runs r ON r.run_id=w.run_id WHERE r.library_id=$1::uuid AND w.asset_id=$2::uuid`, fixture.LibraryID, fixture.SourceAssetID).Scan(&frozenSourceCount); err != nil {
		t.Fatal(err)
	}
	if frozenSourceCount != 1 {
		t.Fatalf("source freeze did not retain source-backed witness: count=%d", frozenSourceCount)
	}
	// The fixture setup deliberately supplies the source grant identifier; the
	// mutation is isolated to this disposable source-visibility fixture and
	// uses the same supported visibility transition used by catalog suites.
	mustCatalogVisibilityFixtureExec(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
	continuation, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-source-schedule")
	if err != nil || !found {
		t.Fatalf("claim source schedule = job=%+v found=%t err=%v", continuation, found, err)
	}
	if _, err := repository.ProcessDerivativePreparation(ctx, continuation); err != nil {
		t.Fatal(err)
	}
	var state, classification string
	var stale, scheduled int64
	if err := pool.QueryRow(ctx, `SELECT r.state,w.classification,r.stale_count,r.scheduled_count FROM carlina.library_derivative_preparation_runs r JOIN carlina.library_derivative_preparation_work_items w ON w.run_id=r.run_id WHERE r.library_id=$1::uuid AND w.asset_id=$2::uuid`, fixture.LibraryID, fixture.SourceAssetID).Scan(&state, &classification, &stale, &scheduled); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || classification != "stale" || stale < 1 || scheduled < 1 {
		t.Fatalf("source authority recheck = state=%q classification=%q stale=%d scheduled=%d", state, classification, stale, scheduled)
	}
}

// TestDerivativePreparationPolicyReactivationSupersedesPostgreSQL proves a
// scope change is a durable supersession, never an in-place retarget.  The
// run is started against binding generation two, then the same policy is
// reactivated to generation three before its first worker lease executes.
func TestDerivativePreparationPolicyReactivationSupersedesPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema56-policy-supersede")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.policy-supersede." + suffix}
	started, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema56.policy-supersede-start." + suffix})
	if err != nil || started.Run == nil {
		t.Fatalf("start policy supersession fixture = %+v err=%v", started, err)
	}
	runID := querySchema56RunID(t, ctx, pool, fixture.LibraryID)
	var originalBinding string
	var originalBindingGeneration int64
	if err := pool.QueryRow(ctx, `SELECT derivative_policy_binding_id::text,derivative_policy_binding_generation FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid`, runID).Scan(&originalBinding, &originalBindingGeneration); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.policy-reactivate." + suffix}, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 2, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema56.policy-reactivate." + suffix}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	job, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema56-policy-supersede-worker")
	if err != nil || !found {
		t.Fatalf("claim superseded coordinator = job=%+v found=%t err=%v", job, found, err)
	}
	if _, err := repository.ProcessDerivativePreparation(ctx, job); err != nil {
		t.Fatal(err)
	}
	var state, retainedBinding string
	var retainedGeneration int64
	var workCount int
	if err := pool.QueryRow(ctx, `SELECT r.state,r.derivative_policy_binding_id::text,r.derivative_policy_binding_generation,(SELECT count(*) FROM carlina.library_derivative_preparation_work_items w WHERE w.run_id=r.run_id) FROM carlina.library_derivative_preparation_runs r WHERE r.run_id=$1::uuid`, runID).Scan(&state, &retainedBinding, &retainedGeneration, &workCount); err != nil {
		t.Fatal(err)
	}
	if state != "superseded" || retainedBinding != originalBinding || retainedGeneration != originalBindingGeneration || workCount != 0 {
		t.Fatalf("policy reactivation retargeted run: state=%q binding=%s/%d want=%s/%d work=%d", state, retainedBinding, retainedGeneration, originalBinding, originalBindingGeneration, workCount)
	}
}

func openSchema56AcceptanceDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, MinConnections: 2, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func newSchema56PolicyFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) (testsupport.Schema54Fixture, string) {
	t.Helper()
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, suffix)
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema56.policy." + suffix}
	if _, err := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema56-policy." + suffix}); err != nil {
		t.Fatal(err)
	}
	return fixture, policyID
}

func insertSchema56Actor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, role, suffix string) DerivativePreparationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema56.actor." + suffix))
	csrf := hex.EncodeToString(digest[:])
	tokenDigest := sha256.Sum256([]byte("schema56.token." + suffix))
	token := hex.EncodeToString(tokenDigest[:])
	var userID, sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "schema56."+strings.ToLower(strings.ReplaceAll(suffix, "_", "-")), "Schema56 "+role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,$3,$2::uuid)`, libraryID, userID, role); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return DerivativePreparationActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema56." + role + "." + suffix}
}

func insertSchema56UnattachedActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) DerivativePreparationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema56.unattached." + suffix))
	csrf := hex.EncodeToString(digest[:])
	tokenDigest := sha256.Sum256([]byte("schema56.unattached.token." + suffix))
	token := hex.EncodeToString(tokenDigest[:])
	var userID, sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "schema56."+strings.ToLower(strings.ReplaceAll(suffix, "_", "-")), "Schema56 unattached").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return DerivativePreparationActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema56.foreign." + suffix}
}

func insertSchema56SessionForUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID, suffix string) DerivativePreparationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema56.session." + suffix))
	csrf := hex.EncodeToString(digest[:])
	tokenDigest := sha256.Sum256([]byte("schema56.session.token." + suffix))
	token := hex.EncodeToString(tokenDigest[:])
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return DerivativePreparationActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema56.source." + libraryID + "." + suffix}
}

func querySchema56RunID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) string {
	t.Helper()
	var runID string
	if err := pool.QueryRow(ctx, `SELECT latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, libraryID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	return runID
}
