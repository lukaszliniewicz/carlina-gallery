//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A newly ready revision sorts above the saved newest-first cursor. Its wake
// must survive coalescing with that cursor, without a periodic reconciler.
func TestBackgroundWakeCatchesArrivalAboveCursorPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wcatch")
	cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
	for index := range 3 {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
			testsupport.Schema54Suffix(fmt.Sprintf("wcatch-%d", index)))
	}
	profile, err := repository.ReplaceBackgroundPregenerationProfile(ctx,
		BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
			RequestID: "background.wake.catchup"}, fixture.LibraryID, BackgroundPregenerationInput{
			ExpectedGeneration: 1,
			Profile: BackgroundPregenerationProfile{
				Mode: "selected", Recipes: []string{"micro", "dense", "catalogue"}, Formats: []string{"jpeg"},
				RecentDays: 30, RecentLimit: 52, LightboxRecentLimit: 0,
				MaxOutstanding: 64, MaxSchedulePerPass: 2,
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	first, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("initial coordinator missing")
	}
	_, rewriteErr := pool.Exec(ctx, `UPDATE carlina.library_background_pregeneration_jobs SET wake_generation=wake_generation+1 WHERE coordinator_id=$1::uuid`, first.coordinatorID)
	var postgresErr *pgconn.PgError
	if !errors.As(rewriteErr, &postgresErr) || postgresErr.Code != "55000" {
		t.Fatalf("rewrite captured wake generation = %v, want immutable-fact rejection", rewriteErr)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, first, "wake-catchup-first")
	continuation, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || continuation.scannedCount != 2 {
		t.Fatalf("continuation = %+v, found=%t; want saved cursor after two photos", continuation, found)
	}
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
		testsupport.Schema54Suffix("wcatch-later"))
	for range 3 {
		wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, continuation, "wake-catchup-continuation")
	root, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || root.scannedCount != 0 {
		t.Fatalf("catch-up root = %+v, found=%t; want one fresh frontier without reconciliation", root, found)
	}
	assertBackgroundWakeCursor(t, ctx, pool, root.coordinatorID, false)
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, root, "wake-catchup-root")
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("catch-up left %d active coordinators, want no extra rescan", active)
	}
	var revisions, variants int
	if err = pool.QueryRow(ctx, `SELECT count(DISTINCT revision_id),count(*) FROM carlina.derivatives WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&revisions, &variants); err != nil {
		t.Fatal(err)
	}
	if revisions != 4 || variants != 12 {
		t.Fatalf("scheduled revisions/variants = %d/%d, want 4/12", revisions, variants)
	}
}

func TestBackgroundWakeCapacityContinuationCatchesArrivalPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wcapacity")
	cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
	for index := range 2 {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
			testsupport.Schema54Suffix(fmt.Sprintf("wcapacity-%d", index)))
	}
	profile := replaceWakeCatchupProfile(t, ctx, repository, fixture, 1)
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	root, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("initial capacity root missing")
	}
	var rootWake int64
	if err := pool.QueryRow(ctx, `SELECT wake_generation FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, root.coordinatorID).Scan(&rootWake); err != nil {
		t.Fatal(err)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, root, "wake-capacity-first")
	continuation, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || continuation.scannedCount != 1 {
		t.Fatalf("capacity continuation = %+v, found=%t; want cursor after one photo", continuation, found)
	}
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("wcapacity-arrival"))
	for range 3 {
		wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	}
	releaseWakeCapacityWaiter(t, ctx, pool, repository, fixture.LibraryID)
	// No capacity has been freed: this pass must preserve both cursor and root
	// wake generation, despite the three more recent availability events.
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, continuation, "wake-capacity-still-blocked")
	blocked, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || blocked.scannedCount != continuation.scannedCount {
		t.Fatalf("blocked continuation = %+v, found=%t; want unchanged scan count", blocked, found)
	}
	var inherited bool
	if err := pool.QueryRow(ctx, `SELECT wake_generation=$2 AND cursor_created_at=(SELECT cursor_created_at FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$3::uuid) AND cursor_revision_id=(SELECT cursor_revision_id FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$3::uuid) FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, blocked.coordinatorID, rootWake, continuation.coordinatorID).Scan(&inherited); err != nil {
		t.Fatal(err)
	}
	if !inherited {
		t.Fatal("capacity continuation changed cursor or captured root wake")
	}
	sawCatchup := false
	for pass := range 10 {
		rows, err := pool.Query(ctx, `SELECT operation.operation_id::text FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.state='queued'`, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		var operations []string
		for rows.Next() {
			var operationID string
			if err = rows.Scan(&operationID); err != nil {
				t.Fatal(err)
			}
			operations = append(operations, operationID)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, operationID := range operations {
			completeWakeCapacityOperation(t, ctx, pool, repository, fixture, operationID)
		}
		releaseWakeCapacityWaiter(t, ctx, pool, repository, fixture.LibraryID)
		processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, blocked, fmt.Sprintf("wake-capacity-drain-%d", pass))
		blocked, found = queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
		if !found {
			break
		}
		if blocked.scannedCount == 0 {
			sawCatchup = true
			assertBackgroundWakeCursor(t, ctx, pool, blocked.coordinatorID, false)
		}
	}
	if found || !sawCatchup {
		t.Fatalf("capacity drain active=%t saw fresh catch-up=%t, want false/true", found, sawCatchup)
	}
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 3 {
		t.Fatalf("capacity drain scheduled %d operations, want three without duplicates", operations)
	}
}

func completeWakeCapacityOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, fixture testsupport.Schema54Fixture, operationID string) {
	t.Helper()
	// Synthetic completed artifacts free the scheduling slot; media rendering
	// and publication are covered separately and are not qualified by this test.
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(operationID)))
	var blobID, jobID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'derivative',$3,$4,1,'image/jpeg') RETURNING blob_id::text`, fixture.LibraryID, fixture.DerivativeStoreID, "wake-capacity/"+operationID, digest).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.derivatives SET blob_id=$2::uuid,output_width=1,output_height=1,encoder='wake-test',encoder_version='wake-test-v1',color_profile_sha256=repeat('e',64),completed_at=clock_timestamp() WHERE operation_id=$1::uuid`, operationID, blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT job_id::text FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, operationID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID, "media", "media.derivative_operation", "wake-capacity-completion", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.jobs.Complete(ctx, claimed.CurrentLease(), jobs.Completion{}); err != nil {
		t.Fatal(err)
	}
}

func releaseWakeCapacityWaiter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = repository.releaseBackgroundPregenerationCapacityWaiter(ctx, tx, libraryID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundWakePlainWalkDoesNotRescanPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wplain")
	cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
	insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("wplain-photo"))
	profile := replaceWakeCatchupProfile(t, ctx, repository, fixture, 64)
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	root, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("plain root missing")
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, root, "wake-plain")
	var coordinators int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_background_pregeneration_jobs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&coordinators); err != nil {
		t.Fatal(err)
	}
	if coordinators != 1 || countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation) != 0 {
		t.Fatalf("plain walk created %d coordinators or left an active rescan", coordinators)
	}
}

// Both sides of the terminal serialization point are forced with SQL tracers
// and verified PostgreSQL lock waits, including a pre-migration root without a
// counter row. No timer/reconciler is involved in making successors runnable.
func TestBackgroundWakeTerminalSerializationPostgreSQL(t *testing.T) {
	for _, test := range []struct {
		name      string
		legacy    bool
		wakeFirst bool
	}{
		{name: "wake before terminal lock", wakeFirst: true},
		{name: "wake waits for terminal successor"},
		{name: "legacy first wake before terminal insert", legacy: true, wakeFirst: true},
		{name: "legacy first wake waits for terminal insert", legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, _, pool := openSchema59Catalog(t)
			ctx, cancel := context.WithTimeout(base, 30*time.Second)
			defer cancel()
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wterminal")
			cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
			profile := replaceWakeCatchupProfile(t, ctx, repository, fixture, 64)
			profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
			coordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
			if !found {
				t.Fatal("initial root missing")
			}
			if test.legacy {
				// Finish the ordinary root, then synthesize precisely the schema-80
				// coordinator defaults (captured zero, absent availability row).
				processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, coordinator, "wake-legacy-initial")
				if _, err := pool.Exec(ctx, `DELETE FROM carlina.library_background_pregeneration_wakes WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
					t.Fatal(err)
				}
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx) //nolint:errcheck
				var scope derivativePolicyScope
				if err = tx.QueryRow(ctx, `SELECT derivative_policy_binding_id::text,derivative_policy_binding_generation,derivative_policy_definition_digest FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinator.coordinatorID).Scan(&scope.BindingID, &scope.Generation, &scope.DefinitionDigest); err != nil {
					t.Fatal(err)
				}
				if err = repository.enqueueBackgroundContinuation(ctx, tx, fixture.LibraryID, profileID, profile.Generation, 0, scope, scope.DefinitionDigest, sql.NullTime{}, sql.NullString{}, 0, time.Time{}); err != nil {
					t.Fatal(err)
				}
				if err = tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				coordinator, found = queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
				if !found {
					t.Fatal("legacy root missing")
				}
			} else if !test.wakeFirst {
				// Force a terminal successor before the second concurrent wake.
				wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
			}
			barrier := &backgroundWakeTerminalBarrier{beforeInsert: test.wakeFirst, paused: make(chan uint32, 1), release: make(chan struct{})}
			config := pool.Config().Copy()
			config.ConnConfig.Tracer = barrier
			processPool, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer processPool.Close()
			processor, err := New(processPool)
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, coordinator.jobID, "media", BackgroundPregenerationJobKind, "wake-terminal", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			processDone := make(chan error, 1)
			go func() {
				state, processErr := processor.ProcessBackgroundPregeneration(ctx, claimed)
				if processErr == nil && state != jobs.StateSucceeded {
					processErr = fmt.Errorf("terminal state %q", state)
				}
				processDone <- processErr
			}()
			defer barrier.unpause()
			var processPID uint32
			select {
			case processPID = <-barrier.paused:
			case err = <-processDone:
				t.Fatalf("process ended before terminal barrier: %v", err)
			case <-ctx.Done():
				t.Fatal("terminal barrier not reached")
			}
			wakeTx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer wakeTx.Rollback(ctx) //nolint:errcheck
			var wakePID uint32
			if err = wakeTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&wakePID); err != nil {
				t.Fatal(err)
			}
			if test.wakeFirst {
				// Publish an event but hold its counter update uncommitted. The
				// processor must wait, including when the INSERT created row one.
				if err = repository.WakeBackgroundPregeneration(ctx, wakeTx, fixture.LibraryID); err != nil {
					t.Fatal(err)
				}
				barrier.unpause()
				waitBackgroundWakeBlocked(t, ctx, pool, processPID)
				if err = wakeTx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				wakeDone := make(chan error, 1)
				go func() {
					wakeErr := repository.WakeBackgroundPregeneration(ctx, wakeTx, fixture.LibraryID)
					if wakeErr == nil {
						wakeErr = wakeTx.Commit(ctx)
					}
					wakeDone <- wakeErr
				}()
				waitBackgroundWakeBlocked(t, ctx, pool, wakePID)
				barrier.unpause()
				select {
				case err = <-wakeDone:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("wake did not finish after terminal release")
				}
			}
			select {
			case err = <-processDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("terminal process did not finish")
			}
			root, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
			if !found || root.scannedCount != 0 {
				t.Fatalf("terminal/wake result = %+v, found=%t; want exactly one fresh root", root, found)
			}
			assertBackgroundWakeCursor(t, ctx, pool, root.coordinatorID, false)
			// The wake waiting for an already-created successor bumps its counter
			// once more; allow that one additional catch-up, then require quiescence.
			for pass := range 3 {
				processBackgroundPlanCoordinator(t, ctx, pool, repository, repository, &backgroundVariantPlanQueryTrace{}, root, fmt.Sprintf("wake-terminal-drain-%d", pass))
				root, found = queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
				if !found {
					break
				}
			}
			if found {
				t.Fatal("terminal wake chain did not quiesce within three passes")
			}
		})
	}
}

func replaceWakeCatchupProfile(t *testing.T, ctx context.Context, repository *Repository, fixture testsupport.Schema54Fixture, maxOutstanding int) BackgroundPregenerationProfile {
	t.Helper()
	profile, err := repository.ReplaceBackgroundPregenerationProfile(ctx,
		BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "background.wake.catchup.profile"}, fixture.LibraryID,
		BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: BackgroundPregenerationProfile{
			Mode: "selected", Recipes: []string{"catalogue"}, Formats: []string{"jpeg"}, RecentDays: 30, RecentLimit: 52,
			MaxOutstanding: maxOutstanding, MaxSchedulePerPass: 2,
		}})
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func cleanupWakeCatchupJobs(t *testing.T, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rows, err := pool.Query(ctx, `SELECT job_id::text FROM carlina.jobs WHERE state IN ('queued','waiting','running') AND job_id IN (SELECT job_id FROM carlina.library_background_pregeneration_jobs WHERE library_id=$1::uuid UNION SELECT job_id FROM carlina.derivative_operations WHERE library_id=$1::uuid)`, libraryID)
		if err != nil {
			t.Errorf("read fixture jobs for cleanup: %v", err)
			return
		}
		var jobIDs []string
		for rows.Next() {
			var jobID string
			if err = rows.Scan(&jobID); err != nil {
				break
			}
			jobIDs = append(jobIDs, jobID)
		}
		rows.Close()
		if err != nil || rows.Err() != nil {
			t.Errorf("read fixture job identities: %v / %v", err, rows.Err())
			return
		}
		for _, jobID := range jobIDs {
			if _, err = repository.jobs.RequestCancellation(ctx, jobID); err != nil {
				t.Errorf("cancel fixture job: %v", err)
			}
		}
	})
}

func waitBackgroundWakeBlocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pid uint32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1))>0`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("expected counter lock wait was not observed")
		}
	}
}

type backgroundWakeTerminalBarrier struct {
	beforeInsert bool
	paused       chan uint32
	release      chan struct{}
	entered      atomic.Bool
	released     sync.Once
}

func (barrier *backgroundWakeTerminalBarrier) unpause() {
	barrier.released.Do(func() { close(barrier.release) })
}

func (barrier *backgroundWakeTerminalBarrier) pause(ctx context.Context, conn *pgx.Conn) {
	if barrier.entered.CompareAndSwap(false, true) {
		barrier.paused <- conn.PgConn().PID()
		select {
		case <-barrier.release:
		case <-ctx.Done():
		}
	}
}

type backgroundWakeTerminalTraceKey struct{}

func (barrier *backgroundWakeTerminalBarrier) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	query := strings.Join(strings.Fields(strings.ToLower(data.SQL)), " ")
	if barrier.beforeInsert && strings.HasPrefix(query, "insert into carlina.library_background_pregeneration_wakes") {
		barrier.pause(ctx, conn)
	}
	return context.WithValue(ctx, backgroundWakeTerminalTraceKey{}, strings.HasPrefix(query, "select generation from carlina.library_background_pregeneration_wakes"))
}

func (barrier *backgroundWakeTerminalBarrier) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	if !barrier.beforeInsert && ctx.Value(backgroundWakeTerminalTraceKey{}) == true {
		barrier.pause(ctx, conn)
	}
}
