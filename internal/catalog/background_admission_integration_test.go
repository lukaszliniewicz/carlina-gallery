//go:build integration

package catalog

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBackgroundAdmissionReservedInitialAndDeferredPagesPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("admission-pages"))
	cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)

	// Another producer has already admitted 32 rich operations. Each has three
	// members: counting members rather than operations would exhaust all slots.
	for index := range 32 {
		asset := admissionAsset(t, ctx, pool, fixture, "prefilled", index-200)
		admissionSchedulePhase(t, ctx, pool, repository, asset, false)
		admissionCompleteRevision(t, ctx, pool, repository, asset.RevisionID)
		admissionSchedulePhase(t, ctx, pool, repository, asset, true)
	}
	older := admissionAsset(t, ctx, pool, fixture, "older-initial", -100)
	var newer []schema54Asset
	for index := range 50 {
		asset := admissionAsset(t, ctx, pool, fixture, "newer-final", index)
		admissionSchedulePhase(t, ctx, pool, repository, asset, false)
		admissionCompleteRevision(t, ctx, pool, repository, asset.RevisionID)
		newer = append(newer, asset)
	}
	profile := admissionProfile(t, ctx, repository, fixture, 64, 51)
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	admissionAssertLive(t, ctx, pool, fixture.LibraryID, 32, 32, 64)
	var beforeWake int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_background_pregeneration_wakes WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&beforeWake); err != nil {
		t.Fatal(err)
	}
	first := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	refinementProcessJob(t, ctx, pool, repository, first.jobID)
	second := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if second.scannedCount != 50 {
		t.Fatalf("rich saturation stopped bounded scan at %d, want 50", second.scannedCount)
	}
	var currentWake, capturedWake int64
	if err := pool.QueryRow(ctx, `SELECT wake.generation,coordinator.wake_generation FROM carlina.library_background_pregeneration_wakes wake JOIN carlina.library_background_pregeneration_jobs coordinator ON coordinator.library_id=wake.library_id WHERE coordinator.coordinator_id=$1::uuid`, second.coordinatorID).Scan(&currentWake, &capturedWake); err != nil {
		t.Fatal(err)
	}
	if currentWake != beforeWake+1 || capturedWake != beforeWake {
		t.Fatalf("deferred page wake=%d captured=%d, want %d/%d", currentWake, capturedWake, beforeWake+1, beforeWake)
	}
	refinementProcessJob(t, ctx, pool, repository, second.jobID)
	admissionAssertLive(t, ctx, pool, fixture.LibraryID, 33, 32, 64)
	admissionAssertRevisionOperations(t, ctx, pool, older.RevisionID, 1, 0)
	for _, asset := range newer {
		admissionAssertRevisionOperations(t, ctx, pool, asset.RevisionID, 1, 0)
	}
	root := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if root.scannedCount != 0 {
		t.Fatalf("deferred demand did not produce root catch-up: scanned=%d", root.scannedCount)
	}
	assertBackgroundWakeCursor(t, ctx, pool, root.coordinatorID, false)
	admissionAssertFiveSecondRetry(t, ctx, pool, root.jobID)
	// The terminal page contains only the missing initial photo: it cannot
	// rediscover the earlier page's deferral. Its saved wake must suffice.
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_background_pregeneration_wakes WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&currentWake); err != nil || currentWake != beforeWake+1 {
		t.Fatalf("terminal page lost or repeated earlier deferred wake: %d, %v", currentWake, err)
	}

	// Real fenced publication/completion releases the delayed catch-up. No new
	// external wake or reconciliation is allowed during the rest of this test.
	admissionCompleteRevision(t, ctx, pool, repository, older.RevisionID)
	admissionAssertClaimable(t, ctx, pool, root.jobID)
	admissionCompleteLive(t, ctx, pool, repository, fixture.LibraryID)
	passes := 0
	for ; passes < 40; passes++ {
		next, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
		if !found {
			break
		}
		refinementProcessJob(t, ctx, pool, repository, next.jobID)
		admissionAssertWithinCaps(t, ctx, pool, fixture.LibraryID, 64, 32)
		admissionCompleteLive(t, ctx, pool, repository, fixture.LibraryID)
	}
	if passes == 40 {
		t.Fatal("deferred catch-up did not coalesce and terminate within 40 passes")
	}
	for _, asset := range append(newer, older) {
		admissionAssertRevisionOperations(t, ctx, pool, asset.RevisionID, 2, 1)
	}
	// The old backlog is retained and completed, never cancelled or replaced.
	var cancelled int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.state<>'succeeded'`, fixture.LibraryID).Scan(&cancelled); err != nil || cancelled != 0 {
		t.Fatalf("retained operation non-successes=%d, %v", cancelled, err)
	}
}

func TestBackgroundAdmissionTinyLimitsPostgreSQL(t *testing.T) {
	for _, limit := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			ctx, _, pool := openSchema59Catalog(t)
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("admission-tiny"))
			cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
			older := admissionAsset(t, ctx, pool, fixture, "tiny-older", -1)
			newer := admissionAsset(t, ctx, pool, fixture, "tiny-newer", 0)
			admissionSchedulePhase(t, ctx, pool, repository, newer, false)
			admissionCompleteRevision(t, ctx, pool, repository, newer.RevisionID)
			profile := admissionProfile(t, ctx, repository, fixture, limit, 2)
			profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
			first := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
			refinementProcessJob(t, ctx, pool, repository, first.jobID)
			wantTotal := min(limit, 2)
			admissionAssertLive(t, ctx, pool, fixture.LibraryID, wantTotal, 1, limit)
			if limit > 1 {
				admissionAssertRevisionOperations(t, ctx, pool, older.RevisionID, 1, 0)
			}
			if limit == 1 {
				next := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
				admissionAssertFiveSecondRetry(t, ctx, pool, next.jobID)
				if next.scannedCount != 1 {
					t.Fatalf("full-cap cursor=%d, want last fully processed photo", next.scannedCount)
				}
			}
			admissionCompleteLive(t, ctx, pool, repository, fixture.LibraryID)
			// Completion alone need not wake a fully exhausted cursor; one
			// ordinary wake starts the refinement walk. Subsequent deferrals
			// must make progress without any additional external wakes.
			wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
			for pass := range 8 {
				next, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
				if !found {
					break
				}
				refinementProcessJob(t, ctx, pool, repository, next.jobID)
				admissionAssertWithinCaps(t, ctx, pool, fixture.LibraryID, limit, 1)
				admissionCompleteLive(t, ctx, pool, repository, fixture.LibraryID)
				if pass == 7 {
					t.Fatal("tiny-limit frontier did not terminate within eight passes")
				}
			}
			admissionAssertRevisionOperations(t, ctx, pool, older.RevisionID, 2, 1)
			admissionAssertRevisionOperations(t, ctx, pool, newer.RevisionID, 2, 1)
		})
	}
}

func TestBackgroundAdmissionPreexistingRichAndDeferredDriftPostgreSQL(t *testing.T) {
	for _, drift := range []string{"profile", "policy"} {
		t.Run(drift, func(t *testing.T) {
			ctx, _, pool := openSchema59Catalog(t)
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("admission-drift"))
			cleanupWakeCatchupJobs(t, pool, repository, fixture.LibraryID)
			for index := range 3 {
				asset := admissionAsset(t, ctx, pool, fixture, "over-rich", index-10)
				admissionSchedulePhase(t, ctx, pool, repository, asset, false)
				admissionCompleteRevision(t, ctx, pool, repository, asset.RevisionID)
				admissionSchedulePhase(t, ctx, pool, repository, asset, true)
			}
			older := admissionAsset(t, ctx, pool, fixture, "over-initial", 0)
			newer := admissionAsset(t, ctx, pool, fixture, "over-final", 1)
			admissionSchedulePhase(t, ctx, pool, repository, newer, false)
			admissionCompleteRevision(t, ctx, pool, repository, newer.RevisionID)
			profile := admissionProfile(t, ctx, repository, fixture, 4, 2)
			profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
			first := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
			refinementProcessJob(t, ctx, pool, repository, first.jobID)
			admissionAssertLive(t, ctx, pool, fixture.LibraryID, 4, 3, 4)
			admissionAssertRevisionOperations(t, ctx, pool, older.RevisionID, 1, 0)
			admissionAssertRevisionOperations(t, ctx, pool, newer.RevisionID, 1, 0)
			captured := admissionNext(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
			admissionAssertFiveSecondRetry(t, ctx, pool, captured.jobID)
			// Drain retained operations normally; their completion immediately
			// releases the capacity waiter without cancelling preexisting excess.
			admissionCompleteLive(t, ctx, pool, repository, fixture.LibraryID)
			admissionAssertClaimable(t, ctx, pool, captured.jobID)
			before := countBackgroundOperations(t, ctx, pool, fixture.LibraryID)
			if drift == "profile" {
				refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) { profile.Mode = "off" })
			} else {
				refinementActivate(t, ctx, pool, fixture, derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGOnDemand, Quality: derivativepolicy.QualityBalanced})
			}
			refinementProcessJob(t, ctx, pool, repository, captured.jobID)
			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, captured.coordinatorID).Scan(&state); err != nil || state != "stale" {
				t.Fatalf("deferred captured coordinator state=%q, %v", state, err)
			}
			if got := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); got != before {
				t.Fatalf("stale deferred coordinator created work: before=%d after=%d", before, got)
			}
		})
	}
}

func admissionAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture testsupport.Schema54Fixture, label string, ordinal int) schema54Asset {
	t.Helper()
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix(label))
	// Deterministic newest-first order, wholly inside the ordinary recent window.
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET created_at=date_trunc('day',clock_timestamp())-interval '1 day'+($2::integer * interval '1 second') WHERE revision_id=$1::uuid`, asset.RevisionID, ordinal); err != nil {
		t.Fatal(err)
	}
	return asset
}

func admissionProfile(t *testing.T, ctx context.Context, repository *Repository, fixture testsupport.Schema54Fixture, limit, recent int) BackgroundPregenerationProfile {
	t.Helper()
	refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) {
		profile.Mode = "policy_refinement"
		profile.LightboxRecentLimit = 0
		profile.MaxOutstanding = limit
		profile.RecentLimit = recent
	})
	profile, err := repository.BackgroundPregenerationProfile(ctx, refinementActor(fixture), fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

// Seed another producer's exact operation through the current planner/scheduler;
// this deliberately does not use coordinator admission or fabricate readiness.
func admissionSchedulePhase(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, asset schema54Asset, rich bool) {
	t.Helper()
	target := readyInspectionTarget(t, ctx, pool, asset)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(tx)
	scope, _, _, err := loadAutomaticDerivativePolicy(ctx, tx, target.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var focalRevision int64
	if err = tx.QueryRow(ctx, `SELECT focal_revision FROM carlina.assets WHERE asset_id=$1::uuid`, target.AssetID).Scan(&focalRevision); err != nil {
		t.Fatal(err)
	}
	variants, err := repository.backgroundRefinementVariants(ctx, tx, target, focalRevision, scope, &backgroundVariantPlan{}, false)
	if err != nil {
		t.Fatal(err)
	}
	wantService := string(derivativepolicy.ServiceImmediateCatalogue)
	if rich {
		wantService = string(derivativepolicy.ServiceRichBackground)
	}
	if len(variants) != 3 {
		t.Fatalf("seed phase has %d variants, want three", len(variants))
	}
	for _, variant := range variants {
		if variant.ServiceLevel != wantService {
			t.Fatalf("seed phase service=%s, want %s", variant.ServiceLevel, wantService)
		}
	}
	result, err := repository.scheduleAutomaticDerivativeOperation(ctx, tx, target, scope, variants)
	if err != nil || !result.Created {
		t.Fatalf("seed current operation created=%t, %v", result.Created, err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func admissionCompleteRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, revisionID string) {
	t.Helper()
	job, target := refinementClaimOperation(t, ctx, pool, repository, revisionID)
	for _, item := range target.Items {
		refinementPublish(t, ctx, repository, job, target, item)
	}
	refinementComplete(t, ctx, repository, job, target)
}

func admissionCompleteLive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT operation.revision_id::text FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.state='queued' ORDER BY operation.created_at`, libraryID)
	if err != nil {
		t.Fatal(err)
	}
	var revisions []string
	for rows.Next() {
		var revisionID string
		if err = rows.Scan(&revisionID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		revisions = append(revisions, revisionID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, revisionID := range revisions {
		admissionCompleteRevision(t, ctx, pool, repository, revisionID)
	}
}

func admissionNext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, profileID string, generation int64) queuedBackgroundPlanCoordinator {
	t.Helper()
	next, found := queuedBackgroundCoordinator(t, ctx, pool, libraryID, profileID, generation)
	if !found {
		t.Fatal("expected one coalesced background coordinator")
	}
	return next
}

func admissionAssertWithinCaps(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string, totalCap, richCap int) {
	t.Helper()
	total, rich := admissionLiveCounts(t, ctx, pool, libraryID)
	if total > totalCap || rich > richCap {
		t.Fatalf("live operations total/rich=%d/%d exceed %d/%d", total, rich, totalCap, richCap)
	}
}

func admissionAssertLive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string, wantTotal, wantRich, totalCap int) {
	t.Helper()
	total, rich := admissionLiveCounts(t, ctx, pool, libraryID)
	if total != wantTotal || rich != wantRich || total > totalCap {
		t.Fatalf("live operations total/rich=%d/%d, want %d/%d within global cap %d", total, rich, wantTotal, wantRich, totalCap)
	}
}

func admissionLiveCounts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) (int, int) {
	t.Helper()
	var total, rich, badPriority int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS(SELECT 1 FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.service_level='rich_background')), count(*) FILTER (WHERE job.priority<>CASE WHEN EXISTS(SELECT 1 FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.service_level='rich_background') THEN 100 ELSE 700 END) FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.state IN ('queued','waiting','running')`, libraryID).Scan(&total, &rich, &badPriority); err != nil {
		t.Fatal(err)
	}
	if badPriority != 0 {
		t.Fatalf("initial/rich operation priority violations=%d", badPriority)
	}
	return total, rich
}

func admissionAssertRevisionOperations(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string, wantTotal, wantRich int) {
	t.Helper()
	var total, rich int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS(SELECT 1 FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.service_level='rich_background')) FROM carlina.derivative_operations operation WHERE operation.revision_id=$1::uuid`, revisionID).Scan(&total, &rich); err != nil || total != wantTotal || rich != wantRich {
		t.Fatalf("revision operation total/rich=%d/%d, want %d/%d: %v", total, rich, wantTotal, wantRich, err)
	}
}

func admissionAssertFiveSecondRetry(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	var seconds float64
	// Assert the actual delay independently of the implementation constant.
	if err := pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM (available_at-created_at))::double precision FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&seconds); err != nil || seconds < 4 || seconds > 6 {
		t.Fatalf("capacity-only retry delay=%fs, want approximately five seconds: %v", seconds, err)
	}
}

func admissionAssertClaimable(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	var claimable bool
	if err := pool.QueryRow(ctx, `SELECT state='queued' AND available_at<=clock_timestamp() FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&claimable); err != nil || !claimable {
		t.Fatalf("operation completion did not immediately release capacity waiter: %v", err)
	}
}
