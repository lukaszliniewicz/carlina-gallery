//go:build integration

package catalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBackgroundWakeCoalescesWithRunningContinuationPostgreSQL(t *testing.T) {
	base, _, pool := openSchema59Catalog(t)
	ctx, cancel := context.WithTimeout(base, 45*time.Second)
	defer cancel()
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wco")
	for index := range 3 {
		_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
			testsupport.Schema54Suffix(fmt.Sprintf("wco-%d", index)))
	}
	profile, err := repository.ReplaceBackgroundPregenerationProfile(ctx,
		BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
			RequestID: "background.wake.coalescing"}, fixture.LibraryID, BackgroundPregenerationInput{
			ExpectedGeneration: 1,
			Profile: BackgroundPregenerationProfile{
				Mode: "selected", Recipes: []string{"catalogue"}, Formats: []string{"jpeg"},
				RecentDays: 30, RecentLimit: 52, LightboxRecentLimit: 0,
				MaxOutstanding: 64, MaxSchedulePerPass: 2,
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	initial, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("initial coordinator missing")
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, initial.jobID,
		"media", BackgroundPregenerationJobKind, "wake-coalescing", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	barrier := &backgroundWakeCoordinatorBarrier{paused: make(chan struct{}), release: make(chan struct{})}
	config := pool.Config().Copy()
	config.ConnConfig.Tracer = barrier
	processPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(processPool.Close)
	processor, err := New(processPool)
	if err != nil {
		t.Fatal(err)
	}
	var processState jobs.State
	var processErr error
	processDone := make(chan struct{})
	go func() {
		processState, processErr = processor.ProcessBackgroundPregeneration(ctx, claimed)
		close(processDone)
	}()
	t.Cleanup(func() {
		barrier.unpause()
		cancel()
		select {
		case <-processDone:
		case <-time.After(5 * time.Second):
			t.Error("background processor did not stop within cleanup bound")
		}
	})
	select {
	case <-barrier.paused:
	case <-processDone:
		t.Fatalf("processor ended before locking coordinator: %q, %v", processState, processErr)
	case <-ctx.Done():
		t.Fatal("processor did not reach coordinator barrier")
	}

	// The processor holds its coordinator row lock until released below. A wake
	// must coalesce without waiting for that lock or creating a parallel root.
	wakeCtx, wakeCancel := context.WithTimeout(ctx, 5*time.Second)
	wakeBackgroundProfile(t, wakeCtx, pool, repository, fixture.LibraryID)
	wakeCancel()
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("wake while coordinator locked left %d active coordinators, want one", active)
	}
	barrier.unpause()
	select {
	case <-processDone:
	case <-ctx.Done():
		t.Fatal("processor did not finish after barrier release")
	}
	if processErr != nil || processState != jobs.StateSucceeded {
		t.Fatalf("process coordinator = %q, %v", processState, processErr)
	}
	continuation, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || continuation.scannedCount != 2 {
		t.Fatalf("continuation = %+v, found=%t; want cursor after two photos", continuation, found)
	}
	assertBackgroundWakeCursor(t, ctx, pool, continuation.coordinatorID, true)
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("completion plus coalesced wake left %d active coordinators, want one", active)
	}
	// This newer arrival is outside the queued continuation's older-than cursor.
	// Its wake must coalesce and leave one fresh root after that frontier.
	_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
		testsupport.Schema54Suffix("wco-later"))
	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, continuation, "wake-coalescing-continuation")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 3 {
		t.Fatalf("completed frontier has %d operations, want three", operations)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("completed frontier left %d active coordinators, want one catch-up root", active)
	}

	// Catch-up must recover the arrival without periodic reconciliation or
	// duplicating the three operations already issued by the completed frontier.
	root, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || root.scannedCount != 0 {
		t.Fatalf("catch-up root = %+v, found=%t; want fresh frontier", root, found)
	}
	assertBackgroundWakeCursor(t, ctx, pool, root.coordinatorID, false)
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, root, "wake-coalescing-reconciled")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 4 {
		t.Fatalf("reconciled frontier has %d operations, want four without duplicates", operations)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("reconciled frontier left %d active coordinators", active)
	}
}

func assertBackgroundWakeCursor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinatorID string, present bool) {
	t.Helper()
	var matches bool
	if err := pool.QueryRow(ctx, `
		SELECT (cursor_created_at IS NOT NULL)=$2 AND (cursor_revision_id IS NOT NULL)=$2
		FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid
	`, coordinatorID, present).Scan(&matches); err != nil {
		t.Fatal(err)
	}
	if !matches {
		t.Fatalf("coordinator cursor presence does not match %t", present)
	}
}

type backgroundWakeCoordinatorBarrier struct {
	paused   chan struct{}
	release  chan struct{}
	entered  atomic.Bool
	released sync.Once
}

func (barrier *backgroundWakeCoordinatorBarrier) unpause() {
	barrier.released.Do(func() { close(barrier.release) })
}

func (barrier *backgroundWakeCoordinatorBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	query := strings.Join(strings.Fields(strings.ToLower(data.SQL)), " ")
	if strings.HasPrefix(query, "select profile.mode, profile.recent_days") && barrier.entered.CompareAndSwap(false, true) {
		close(barrier.paused)
		select {
		case <-barrier.release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*backgroundWakeCoordinatorBarrier) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}
