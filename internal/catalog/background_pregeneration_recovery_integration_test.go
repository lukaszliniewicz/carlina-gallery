//go:build integration

package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestReapExpiredBackgroundPregenerationPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	base := fmt.Sprintf("bpr-%x", time.Now().UnixNano())

	t.Run("nonexpired lease remains untouched", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, base+"-live")
		coordinatorID, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
		claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-live", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		count, err := repository.ReapExpiredBackgroundPregeneration(ctx, 10)
		if err != nil || count != 0 {
			t.Fatalf("reap nonexpired background job = %d, %v", count, err)
		}
		job, err := repository.jobs.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		var coordinatorState string
		if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinatorID).Scan(&coordinatorState); err != nil {
			t.Fatal(err)
		}
		if job.State != jobs.StateRunning || job.LeaseToken != claimed.LeaseToken || coordinatorState != "queued" {
			t.Fatalf("nonexpired job/coordinator=%q/%q, want same running lease and queued coordinator", job.State, coordinatorState)
		}
		if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
			t.Fatalf("finish nonexpired fixture = %q, %v", state, err)
		}
	})

	t.Run("expired continuation preserves cursor and accepts only a new lease", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, base+"-cursor")
		for index := range 3 {
			insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
				testsupport.Schema54Suffix(fmt.Sprintf("bpr-%x-%d", time.Now().UnixNano(), index)))
		}
		initialCoordinatorID, initialJobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
		initial, err := claimCatalogJobByID(ctx, pool, repository.jobs, initialJobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-first-pass", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if state, processErr := repository.ProcessBackgroundPregeneration(ctx, initial); processErr != nil || state != jobs.StateSucceeded {
			t.Fatalf("process initial background page = %q, %v", state, processErr)
		}

		var coordinatorID, jobID string
		var beforeCursorAt sql.NullTime
		var beforeCursorID sql.NullString
		var beforeScanned int
		var beforeWakeGeneration int64
		if err = pool.QueryRow(ctx, `
			SELECT coordinator_id::text,job_id::text,cursor_created_at,cursor_revision_id::text,scanned_count,wake_generation
			FROM carlina.library_background_pregeneration_jobs
			WHERE library_id=$1::uuid AND coordinator_id<>$2::uuid AND state='queued'
			ORDER BY created_at DESC LIMIT 1
		`, fixture.LibraryID, initialCoordinatorID).Scan(&coordinatorID, &jobID, &beforeCursorAt, &beforeCursorID, &beforeScanned, &beforeWakeGeneration); err != nil {
			t.Fatal(err)
		}
		if !beforeCursorAt.Valid || !beforeCursorID.Valid || beforeScanned == 0 {
			t.Fatalf("continuation cursor=(%v,%v,%d), want a saved nonempty cursor", beforeCursorAt, beforeCursorID, beforeScanned)
		}
		oldLease, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-expired-continuation", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		expireBackgroundRecoveryJob(t, ctx, pool, jobID)

		count, err := repository.ReapExpiredBackgroundPregeneration(ctx, 10)
		if err != nil || count != 1 {
			t.Fatalf("reap expired continuation = %d, %v", count, err)
		}
		var afterCursorAt sql.NullTime
		var afterCursorID sql.NullString
		var afterScanned int
		var afterWakeGeneration int64
		if err = pool.QueryRow(ctx, `
			SELECT cursor_created_at,cursor_revision_id::text,scanned_count,wake_generation
			FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid
		`, coordinatorID).Scan(&afterCursorAt, &afterCursorID, &afterScanned, &afterWakeGeneration); err != nil {
			t.Fatal(err)
		}
		if afterCursorAt != beforeCursorAt || afterCursorID != beforeCursorID || afterScanned != beforeScanned {
			t.Fatalf("recovered cursor=(%v,%v,%d), want unchanged (%v,%v,%d)", afterCursorAt, afterCursorID, afterScanned, beforeCursorAt, beforeCursorID, beforeScanned)
		}
		if afterWakeGeneration != beforeWakeGeneration {
			t.Fatalf("recovered wake generation=%d, want unchanged %d", afterWakeGeneration, beforeWakeGeneration)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
		if _, err = repository.jobs.Complete(ctx, oldLease.CurrentLease(), jobs.Completion{}); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("complete with expired lease error = %v, want ErrLeaseLost", err)
		}
		current, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-new-lease", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if state, processErr := repository.ProcessBackgroundPregeneration(ctx, current); processErr != nil || state != jobs.StateSucceeded {
			t.Fatalf("process recovered continuation = %q, %v", state, processErr)
		}
		// The current Follow and refine default admits one three-JPEG initial
		// operation per photo. Rich work waits for published initial outputs;
		// recovery must not restore the older eager initial+lightbox behavior.
		var operationCount, memberCount, nonInitialJPEGCount int
		if err = pool.QueryRow(ctx, `
			SELECT count(DISTINCT operation.operation_id),count(member.derivative_id),
				count(*) FILTER (WHERE member.service_level<>'immediate_catalogue' OR format.format_key<>'jpeg')
			FROM carlina.derivative_operations operation
			JOIN carlina.derivatives member ON member.operation_id=operation.operation_id
			JOIN carlina.derivative_variants variant ON variant.variant_id=member.variant_id
			JOIN carlina.derivative_formats format ON format.format_id=variant.format_id
			WHERE operation.library_id=$1::uuid
		`, fixture.LibraryID).Scan(&operationCount, &memberCount, &nonInitialJPEGCount); err != nil {
			t.Fatal(err)
		}
		if operationCount != 3 || memberCount != 9 || nonInitialJPEGCount != 0 {
			t.Fatalf("resumed continuation operations/members/non-initial-JPEG=%d/%d/%d, want 3/9/0", operationCount, memberCount, nonInitialJPEGCount)
		}
	})

	for _, test := range []struct {
		name      string
		suffix    string
		cancel    bool
		exhaust   bool
		invalid   bool
		wantState jobs.State
	}{
		{name: "cancelled lease", suffix: "cancel", cancel: true, wantState: jobs.StateCancelled},
		{name: "attempt exhaustion", suffix: "exhaust", exhaust: true, wantState: jobs.StateDead},
		{name: "invalid coordinator payload", suffix: "invalid", invalid: true, wantState: jobs.StateDead},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, base+"-"+test.suffix)
			coordinatorID, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
			if _, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
				"media", BackgroundPregenerationJobKind, "background-recovery-terminal", time.Minute); err != nil {
				t.Fatal(err)
			}
			expireBackgroundRecoveryJob(t, ctx, pool, jobID)
			if test.invalid {
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET payload='{"coordinator_id":"invalid"}'::jsonb WHERE job_id=$1::uuid`, jobID); err != nil {
					t.Fatal(err)
				}
			}
			if test.cancel {
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET cancel_requested_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
					t.Fatal(err)
				}
			}
			if test.exhaust {
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET failure_count=max_attempts-1 WHERE job_id=$1::uuid`, jobID); err != nil {
					t.Fatal(err)
				}
			}
			count, err := repository.ReapExpiredBackgroundPregeneration(ctx, 10)
			if err != nil || count != 1 {
				t.Fatalf("reap terminal background job = %d, %v", count, err)
			}
			job, err := repository.jobs.Get(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			var coordinatorState string
			if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinatorID).Scan(&coordinatorState); err != nil {
				t.Fatal(err)
			}
			if job.State != test.wantState || coordinatorState != "cancelled" {
				t.Fatalf("terminal job/coordinator=%q/%q, want %q/cancelled", job.State, coordinatorState, test.wantState)
			}
			if test.invalid && job.LastErrorCode != backgroundPregenerationRecoveryInvalidPayload {
				t.Fatalf("invalid payload failure code=%q, want safe static code", job.LastErrorCode)
			}
			var live int
			if err = pool.QueryRow(ctx, `
				SELECT count(*) FROM carlina.library_background_pregeneration_jobs coordinator
				JOIN carlina.jobs job ON job.job_id=coordinator.job_id
				WHERE coordinator.library_id=$1::uuid AND coordinator.state IN ('queued','running')
				  AND job.state IN ('queued','running','waiting')
			`, fixture.LibraryID).Scan(&live); err != nil {
				t.Fatal(err)
			}
			var replacementID string
			if err = pool.QueryRow(ctx, `
				SELECT coordinator.job_id::text FROM carlina.library_background_pregeneration_jobs coordinator
				JOIN carlina.jobs job ON job.job_id=coordinator.job_id
				WHERE coordinator.library_id=$1::uuid AND coordinator.state='queued' AND job.state='queued'
				ORDER BY coordinator.created_at DESC LIMIT 1
			`, fixture.LibraryID).Scan(&replacementID); err != nil {
				t.Fatal(err)
			}
			if live != 1 || replacementID == jobID {
				t.Fatalf("live replacements=%d replacementIDMatchesOld=%t, want exactly one new current job", live, replacementID == jobID)
			}
		})
	}

	t.Run("concurrent reapers recover one exact lease", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, base+"-race")
		_, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
		if _, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-race", time.Minute); err != nil {
			t.Fatal(err)
		}
		expireBackgroundRecoveryJob(t, ctx, pool, jobID)

		blocker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = blocker.Rollback(ctx) }()
		if _, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
			"media.derivative_background_pregeneration:"+fixture.LibraryID, derivativeSchedulingSeed); err != nil {
			t.Fatal(err)
		}

		var blockerPID int32
		if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{}, 2)
		results := make(chan struct {
			count int
			err   error
		}, 2)
		var workers sync.WaitGroup
		for range 2 {
			workers.Add(1)
			go func() {
				defer workers.Done()
				started <- struct{}{}
				count, reapErr := repository.ReapExpiredBackgroundPregeneration(ctx, 1)
				results <- struct {
					count int
					err   error
				}{count: count, err: reapErr}
			}()
		}
		for range 2 {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatalf("reaper start wait: %v", ctx.Err())
			}
		}
		waitForBackgroundRecoveryAdvisoryWaiters(t, ctx, pool, blockerPID, 2)
		if err = blocker.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		workers.Wait()
		close(results)
		totalRecovered := 0
		for result := range results {
			if result.err != nil {
				t.Fatalf("concurrent background reaper: %v", result.err)
			}
			totalRecovered += result.count
		}
		if totalRecovered != 1 {
			t.Fatalf("concurrent reapers recovered %d jobs, want exactly one", totalRecovered)
		}
	})

	t.Run("superseded scope cannot publish after recovery", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, base+"-stale")
		_, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
		actor := BackgroundPregenerationActor{
			UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
			RequestID: "background-recovery-superseded-off",
		}
		if _, err := repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{
			ExpectedGeneration: 1,
			Profile: BackgroundPregenerationProfile{
				Mode: "off", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100,
				MaxOutstanding: 64, MaxSchedulePerPass: 2,
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-stale", time.Minute); err != nil {
			t.Fatal(err)
		}
		expireBackgroundRecoveryJob(t, ctx, pool, jobID)
		if count, err := repository.ReapExpiredBackgroundPregeneration(ctx, 10); err != nil || count != 1 {
			t.Fatalf("reap superseded coordinator = %d, %v", count, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
		current, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
			"media", BackgroundPregenerationJobKind, "background-recovery-stale-new-lease", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if state, processErr := repository.ProcessBackgroundPregeneration(ctx, current); processErr != nil || state != jobs.StateSucceeded {
			t.Fatalf("process superseded recovered job = %q, %v", state, processErr)
		}
		var coordinatorState string
		var operations int
		if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE job_id=$1::uuid`, jobID).Scan(&coordinatorState); err != nil {
			t.Fatal(err)
		}
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&operations); err != nil {
			t.Fatal(err)
		}
		if coordinatorState != "stale" || operations != 0 {
			t.Fatalf("superseded coordinator state=%q operations=%d, want stale and no publication", coordinatorState, operations)
		}
	})
}

func wakeBackgroundRecoveryCoordinator(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) (string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.WakeBackgroundPregeneration(ctx, tx, libraryID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var coordinatorID, jobID string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator_id::text,job_id::text
		FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND state='queued'
		ORDER BY created_at DESC LIMIT 1
	`, libraryID).Scan(&coordinatorID, &jobID); err != nil {
		t.Fatal(err)
	}
	return coordinatorID, jobID
}

func expireBackgroundRecoveryJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	result, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if result.RowsAffected() != 1 {
		t.Fatalf("expire background job affected %d rows, want one", result.RowsAffected())
	}
}

func waitForBackgroundRecoveryAdvisoryWaiters(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int32, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d reapers to contend on the library lock", want)
}
