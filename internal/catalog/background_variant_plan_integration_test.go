//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBackgroundPregenerationReusesVariantPlanPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	suffix := testsupport.Schema54Suffix("bvp")
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, suffix)
	for index := range 52 {
		_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
			testsupport.Schema54Suffix(fmt.Sprintf("bvp-%02d", index)))
	}
	assertCursor := func(coordinator queuedBackgroundPlanCoordinator, offset int) {
		t.Helper()
		var exact bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM carlina.library_background_pregeneration_jobs coordinator
				JOIN (
					SELECT revision.created_at, revision.revision_id
					FROM carlina.asset_revisions revision
					JOIN carlina.assets asset ON asset.asset_id=revision.asset_id
					  AND asset.library_id=revision.library_id
					WHERE revision.library_id=$2::uuid AND revision.state='ready'
					  AND asset.current_revision_id=revision.revision_id AND asset.state='active'
					  AND revision.created_at>=clock_timestamp()-interval '30 days'
					ORDER BY revision.created_at DESC,revision.revision_id DESC
					OFFSET $3 LIMIT 1
				) expected ON expected.created_at=coordinator.cursor_created_at
				  AND expected.revision_id=coordinator.cursor_revision_id
				WHERE coordinator.coordinator_id=$1::uuid AND coordinator.library_id=$2::uuid
			)
		`, coordinator.coordinatorID, fixture.LibraryID, offset).Scan(&exact); err != nil {
			t.Fatal(err)
		}
		if !exact {
			t.Errorf("continuation cursor does not identify eligible revision at offset %d", offset)
		}
	}

	actor := BackgroundPregenerationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "schema59.background.variant-plan." + suffix,
	}
	profile, err := repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID,
		BackgroundPregenerationInput{
			ExpectedGeneration: 1,
			Profile: BackgroundPregenerationProfile{
				Mode: "selected", Recipes: []string{"catalogue", "lightbox"}, Formats: []string{"jpeg"},
				RecentDays: 30, RecentLimit: 52, LightboxRecentLimit: 1,
				MaxOutstanding: 64, MaxSchedulePerPass: 2,
			},
		})
	if err != nil {
		t.Fatalf("select catalogue/lightbox profile: %v", err)
	}
	if profile.Generation != 2 || profile.Mode != "selected" {
		t.Fatalf("selected profile = %+v, want selected generation 2", profile)
	}
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)

	trace := &backgroundVariantPlanQueryTrace{}
	traceConfig := pool.Config().Copy()
	traceConfig.ConnConfig.Tracer = trace
	tracePool, err := pgxpool.NewWithConfig(ctx, traceConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracePool.Close)
	tracedRepository, err := New(tracePool)
	if err != nil {
		t.Fatal(err)
	}

	firstCoordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("profile replacement did not enqueue its exact background coordinator")
	}
	firstCounts := processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
		firstCoordinator, "background-variant-plan-first")
	firstOperationCount := countBackgroundOperations(t, ctx, pool, fixture.LibraryID)

	// The initial pass and each continuation advance at most two newly scheduled
	// photos. Only the exact background coordinator for this fixture is claimed;
	// derivative jobs remain queued and no media worker is started here.
	passCount := 1
	firstContinuationScanned := 0
	for passCount < 30 {
		next, ok := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
		if !ok {
			break
		}
		if passCount == 1 {
			firstContinuationScanned = next.scannedCount
			assertCursor(next, 1)
		}
		_ = processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
			next, fmt.Sprintf("background-variant-plan-pass-%02d", passCount+1))
		passCount++
	}
	if _, stillQueued := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); stillQueued {
		t.Fatalf("background fixture did not finish its 52-candidate frontier within %d passes", passCount)
	}

	assertBackgroundVariantPlanEffects(t, ctx, pool, fixture.LibraryID)
	operationsBeforeReplay := countBackgroundOperations(t, ctx, pool, fixture.LibraryID)
	if operationsBeforeReplay != 53 {
		t.Fatalf("initial frontier created %d operations, want 53", operationsBeforeReplay)
	}

	// A same-profile wake measures a completed page whose 50 newest candidates
	// are already scheduled. Its continuation must carry the exact page cursor.
	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	replayCoordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found {
		t.Fatal("same-profile wake did not enqueue a background coordinator")
	}
	replayCounts := processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
		replayCoordinator, "background-variant-plan-replay-50")
	replayOperations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID)
	replayContinuation, continuationFound := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !continuationFound {
		t.Errorf("fully scheduled 50-candidate page did not leave its final two-candidate continuation")
	} else if replayContinuation.scannedCount != 50 {
		t.Errorf("fully scheduled page continuation scanned_count=%d, want 50", replayContinuation.scannedCount)
	}
	if continuationFound {
		assertCursor(replayContinuation, 49)
	}

	var finalCounts backgroundVariantPlanReadCounts
	if continuationFound {
		finalCounts = processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
			replayContinuation, "background-variant-plan-replay-final-two")
	}
	finalOperations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID)
	remaining := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)

	// The optional empty-selection probe uses the ordinary profile validation
	// path. Recommended catalogue output is JPEG, so catalogue/AVIF may be
	// rejected before a coordinator can be created; never bypass that guard.
	var emptyPlanCounts backgroundVariantPlanReadCounts
	emptyProfile, emptyProfileErr := repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID,
		BackgroundPregenerationInput{
			ExpectedGeneration: profile.Generation,
			Profile: BackgroundPregenerationProfile{
				Mode: "selected", Recipes: []string{"catalogue"}, Formats: []string{"avif"},
				RecentDays: 30, RecentLimit: 52, LightboxRecentLimit: 1,
				MaxOutstanding: 64, MaxSchedulePerPass: 2,
			},
		})
	emptyProfileRejected := errors.Is(emptyProfileErr, ErrBackgroundPregenerationInvalidInput)
	if emptyProfileErr != nil && !emptyProfileRejected {
		t.Errorf("optional catalogue/AVIF profile validation: %v", emptyProfileErr)
	} else if emptyProfileErr == nil {
		emptyProfileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
		coordinator, ok := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, emptyProfileID, emptyProfile.Generation)
		if !ok {
			t.Errorf("validated optional profile did not enqueue its coordinator")
		} else {
			emptyPlanCounts = processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
				coordinator, "background-variant-plan-empty-selection")
			for pass := 1; pass < 30; pass++ {
				next, pending := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, emptyProfileID, emptyProfile.Generation)
				if !pending {
					break
				}
				_ = processBackgroundPlanCoordinator(t, ctx, pool, repository, tracedRepository, trace,
					next, fmt.Sprintf("background-variant-plan-empty-pass-%02d", pass+1))
			}
			if countBackgroundOperations(t, ctx, pool, fixture.LibraryID) != operationsBeforeReplay {
				t.Errorf("optional empty selection changed the 53 scheduled operations")
			}
			if countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, emptyProfileID, emptyProfile.Generation) != 0 {
				t.Errorf("optional empty selection left an active coordinator")
			}
		}
	}

	t.Logf("planning reads (policy/variants): first=%d/%d replay-50=%d/%d final-2=%d/%d optional-empty=%d/%d rejected=%t",
		firstCounts.policyDefinitions, firstCounts.variantTables,
		replayCounts.policyDefinitions, replayCounts.variantTables,
		finalCounts.policyDefinitions, finalCounts.variantTables,
		emptyPlanCounts.policyDefinitions, emptyPlanCounts.variantTables, emptyProfileRejected)
	t.Logf("replay reads: replay-50 source-authority=%d operation-target=%d final-2 source-authority=%d operation-target=%d",
		replayCounts.sourceAuthorityChecks, replayCounts.operationTargets,
		finalCounts.sourceAuthorityChecks, finalCounts.operationTargets)
	if firstCounts.policyDefinitions != 1 || firstCounts.variantTables != 1 ||
		replayCounts.policyDefinitions != 1 || replayCounts.variantTables != 1 ||
		finalCounts.policyDefinitions != 1 || finalCounts.variantTables != 1 {
		t.Errorf("coordinator planning reads were not transaction-reused: first=%d/%d replay-50=%d/%d final-2=%d/%d",
			firstCounts.policyDefinitions, firstCounts.variantTables,
			replayCounts.policyDefinitions, replayCounts.variantTables,
			finalCounts.policyDefinitions, finalCounts.variantTables)
	}
	if firstContinuationScanned != 2 || firstOperationCount != 3 {
		t.Errorf("first pass advanced %d candidates and created %d operations, want 2/3",
			firstContinuationScanned, firstOperationCount)
	}
	if replayOperations != operationsBeforeReplay || finalOperations != operationsBeforeReplay {
		t.Errorf("already-scheduled page changed operation count: initial=%d replay-50=%d final-2=%d",
			operationsBeforeReplay, replayOperations, finalOperations)
	}
	if replayCounts.sourceAuthorityChecks != 50 || replayCounts.operationTargets != 0 {
		t.Errorf("50-candidate replay reads source-authority=%d operation-target=%d, want 50/0",
			replayCounts.sourceAuthorityChecks, replayCounts.operationTargets)
	}
	if finalCounts.sourceAuthorityChecks != 2 || finalCounts.operationTargets != 0 {
		t.Errorf("final two-candidate replay reads source-authority=%d operation-target=%d, want 2/0",
			finalCounts.sourceAuthorityChecks, finalCounts.operationTargets)
	}
	if remaining != 0 {
		t.Errorf("completed same-profile replay left %d active coordinators", remaining)
	}
	if emptyProfileRejected {
		t.Log("optional empty plan was rejected by normal profile validation")
	} else if emptyProfileErr == nil && (emptyPlanCounts.policyDefinitions != 1 || emptyPlanCounts.variantTables != 0) {
		t.Errorf("optional accepted empty plan reads=%d/%d, want one policy and no variant load",
			emptyPlanCounts.policyDefinitions, emptyPlanCounts.variantTables)
	}
}

type backgroundVariantPlanReadCounts struct {
	policyDefinitions     int64
	variantTables         int64
	sourceAuthorityChecks int64
	operationTargets      int64
}

type backgroundVariantPlanQueryTrace struct {
	policyDefinitions     atomic.Int64
	variantTables         atomic.Int64
	sourceAuthorityChecks atomic.Int64
	operationTargets      atomic.Int64
}

func (trace *backgroundVariantPlanQueryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := strings.Join(strings.Fields(strings.ToLower(data.SQL)), " ")
	if strings.Contains(sql, "definition_v2.prewarm_browsing") {
		trace.policyDefinitions.Add(1)
	}
	if strings.Contains(sql, "from carlina.derivative_variants variant") &&
		strings.Contains(sql, "order by recipe.sort_order") {
		trace.variantTables.Add(1)
	}
	if strings.HasPrefix(sql, "select true from carlina.assets as asset join carlina.asset_revisions as revision") {
		trace.sourceAuthorityChecks.Add(1)
	}
	if strings.HasPrefix(sql, "select revision.revision_id::text, revision.asset_id::text") &&
		strings.Contains(sql, "asset.focal_revision") &&
		strings.Contains(sql, "for share of revision, asset, library, policy") {
		trace.operationTargets.Add(1)
	}
	return ctx
}

func (*backgroundVariantPlanQueryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func (trace *backgroundVariantPlanQueryTrace) reset() {
	trace.policyDefinitions.Store(0)
	trace.variantTables.Store(0)
	trace.sourceAuthorityChecks.Store(0)
	trace.operationTargets.Store(0)
}

func (trace *backgroundVariantPlanQueryTrace) snapshot() backgroundVariantPlanReadCounts {
	return backgroundVariantPlanReadCounts{
		policyDefinitions:     trace.policyDefinitions.Load(),
		variantTables:         trace.variantTables.Load(),
		sourceAuthorityChecks: trace.sourceAuthorityChecks.Load(),
		operationTargets:      trace.operationTargets.Load(),
	}
}

type queuedBackgroundPlanCoordinator struct {
	coordinatorID string
	jobID         string
	scannedCount  int
}

func currentBackgroundProfileID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) string {
	t.Helper()
	var profileID string
	if err := pool.QueryRow(ctx, `
		SELECT profile_id::text FROM carlina.library_background_pregeneration_current
		WHERE library_id=$1::uuid
	`, libraryID).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	return profileID
}

func queuedBackgroundCoordinator(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, profileID string, generation int64,
) (queuedBackgroundPlanCoordinator, bool) {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT coordinator.coordinator_id::text,coordinator.job_id::text,coordinator.scanned_count
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.profile_id=$2::uuid
		  AND coordinator.profile_generation=$3 AND coordinator.state='queued'
		  AND job.queue='media' AND job.kind=$4 AND job.state='queued'
		ORDER BY coordinator.created_at,coordinator.coordinator_id
	`, libraryID, profileID, generation, BackgroundPregenerationJobKind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var pending []queuedBackgroundPlanCoordinator
	for rows.Next() {
		var coordinator queuedBackgroundPlanCoordinator
		if err := rows.Scan(&coordinator.coordinatorID, &coordinator.jobID, &coordinator.scannedCount); err != nil {
			t.Fatal(err)
		}
		pending = append(pending, coordinator)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(pending) > 1 {
		t.Fatalf("fixture profile has %d queued background coordinators, want at most one", len(pending))
	}
	if len(pending) == 0 {
		return queuedBackgroundPlanCoordinator{}, false
	}
	return pending[0], true
}

func countActiveBackgroundCoordinators(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, profileID string, generation int64,
) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.profile_id=$2::uuid
		  AND coordinator.profile_generation=$3
		  AND coordinator.state IN ('queued','running')
		  AND job.state IN ('queued','running','waiting')
	`, libraryID, profileID, generation).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func processBackgroundPlanCoordinator(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	claimRepository, processRepository *Repository, trace *backgroundVariantPlanQueryTrace,
	coordinator queuedBackgroundPlanCoordinator, workerID string,
) backgroundVariantPlanReadCounts {
	t.Helper()
	claimed, err := claimCatalogJobByID(ctx, pool, claimRepository.jobs, coordinator.jobID,
		"media", BackgroundPregenerationJobKind, workerID, time.Minute)
	if err != nil {
		t.Fatalf("claim exact background coordinator: %v", err)
	}
	trace.reset()
	state, err := processRepository.ProcessBackgroundPregeneration(ctx, claimed)
	counts := trace.snapshot()
	if err != nil || state != jobs.StateSucceeded {
		t.Fatalf("ProcessBackgroundPregeneration() = %q, %v", state, err)
	}
	return counts
}

func wakeBackgroundProfile(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := repository.WakeBackgroundPregeneration(ctx, tx, libraryID); err != nil {
		t.Fatalf("wake unchanged profile: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit unchanged profile wake: %v", err)
	}
}

func countBackgroundOperations(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.derivative_operations WHERE library_id=$1::uuid
	`, libraryID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertBackgroundVariantPlanEffects(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) {
	t.Helper()
	var newestAssetID, newestRevisionID string
	if err := pool.QueryRow(ctx, `
		SELECT revision.asset_id::text,revision.revision_id::text
		FROM carlina.asset_revisions revision
		JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		WHERE revision.library_id=$1::uuid AND revision.state='ready'
		  AND asset.state='active' AND asset.current_revision_id=revision.revision_id
		ORDER BY revision.created_at DESC,revision.revision_id DESC
		LIMIT 1
	`, libraryID).Scan(&newestAssetID, &newestRevisionID); err != nil {
		t.Fatal(err)
	}
	var operations, catalogueOperations, lightboxOperations, members, badClassifications int
	if err := pool.QueryRow(ctx, `
		SELECT count(DISTINCT operation.operation_id),
			count(DISTINCT operation.operation_id) FILTER (WHERE recipe.recipe_key='catalogue'),
			count(DISTINCT operation.operation_id) FILTER (WHERE recipe.recipe_key='lightbox'),
			count(DISTINCT derivative.derivative_id),
			count(*) FILTER (WHERE
				(recipe.recipe_key='catalogue' AND (derivative.service_level<>'immediate_catalogue' OR job.priority<>700)) OR
				(recipe.recipe_key='lightbox' AND (derivative.service_level<>'rich_background' OR job.priority<>300)) OR
				recipe.recipe_key NOT IN ('catalogue','lightbox'))
		FROM carlina.derivative_operations operation
		JOIN carlina.jobs job ON job.job_id=operation.job_id
		JOIN carlina.derivatives derivative ON derivative.operation_id=operation.operation_id
		JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id
		JOIN carlina.derivative_recipes recipe
		  ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
		WHERE operation.library_id=$1::uuid
	`, libraryID).Scan(&operations, &catalogueOperations, &lightboxOperations, &members, &badClassifications); err != nil {
		t.Fatal(err)
	}
	if operations != 53 || catalogueOperations != 52 || lightboxOperations != 1 || members != 53 || badClassifications != 0 {
		t.Errorf("background operations=%d catalogue=%d lightbox=%d members=%d bad classifications=%d; want 53/52/1/53/0",
			operations, catalogueOperations, lightboxOperations, members, badClassifications)
	}

	var nonCompactRevisionOrdinals int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT derivative.revision_id,count(*) AS members,min(derivative.ordinal) AS first_ordinal,
				max(derivative.ordinal) AS last_ordinal,count(DISTINCT derivative.ordinal) AS distinct_ordinals
			FROM carlina.derivatives derivative
		JOIN carlina.derivative_operations operation ON operation.operation_id=derivative.operation_id
			WHERE operation.library_id=$1::uuid
			GROUP BY derivative.revision_id
			HAVING min(derivative.ordinal)<>0 OR max(derivative.ordinal)<>count(*)-1
				OR count(DISTINCT derivative.ordinal)<>count(*)
		) invalid
	`, libraryID).Scan(&nonCompactRevisionOrdinals); err != nil {
		t.Fatal(err)
	}
	if nonCompactRevisionOrdinals != 0 {
		t.Errorf("%d revision plans have non-compact selected variant ordinals", nonCompactRevisionOrdinals)
	}
	var lightboxCount, lightboxOnNewest int
	if err := pool.QueryRow(ctx, `
		SELECT count(*),count(*) FILTER (WHERE derivative.asset_id=$2::uuid AND derivative.revision_id=$3::uuid)
		FROM carlina.derivative_operations operation
		JOIN carlina.derivatives derivative ON derivative.operation_id=operation.operation_id
		JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id
		JOIN carlina.derivative_recipes recipe
		  ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
		WHERE operation.library_id=$1::uuid AND recipe.recipe_key='lightbox'
	`, libraryID, newestAssetID, newestRevisionID).Scan(&lightboxCount, &lightboxOnNewest); err != nil {
		t.Fatal(err)
	}
	if lightboxCount != 1 || lightboxOnNewest != 1 {
		t.Errorf("lightbox operations=%d on newest current revision=%d, want 1/1", lightboxCount, lightboxOnNewest)
	}
}
