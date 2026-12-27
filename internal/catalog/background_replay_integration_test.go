//go:build integration

package catalog

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBackgroundReplayRepairsTerminalHintAndFocalChangePostgreSQL(t *testing.T) {
	base, _, basePool := openSchema59Catalog(t)
	ctx, cancel := context.WithTimeout(base, 45*time.Second)
	defer cancel()
	processConfig := basePool.Config().Copy()
	pool, err := pgxpool.NewWithConfig(ctx, processConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := testsupport.Schema54Suffix("brp")
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix)
	actor := BackgroundPregenerationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "background.replay.repair." + suffix,
	}
	profile, err := repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID,
		BackgroundPregenerationInput{
			ExpectedGeneration: 1,
			Profile: BackgroundPregenerationProfile{
				Mode: "selected", Recipes: []string{"catalogue"}, Formats: []string{"jpeg"},
				RecentDays: 30, RecentLimit: 1, LightboxRecentLimit: 0,
				MaxOutstanding: 64, MaxSchedulePerPass: 16,
			},
		})
	if err != nil {
		t.Fatalf("select one catalogue JPEG variant: %v", err)
	}
	profileID := currentBackgroundProfileID(t, ctx, pool, fixture.LibraryID)
	coordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || coordinator.scannedCount != 0 {
		t.Fatalf("initial coordinator = %+v, found=%t; want a fresh root", coordinator, found)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, coordinator, "replay-repair-initial")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 1 {
		t.Fatalf("initial frontier created %d operations, want one", operations)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("initial frontier left %d active coordinators, want none", active)
	}
	initialFocalRevision := readBackgroundReplayCurrentFocalRevision(t, ctx, pool, fixture.LibraryID, asset.AssetID)
	initial := assertBackgroundReplayOperation(t, ctx, pool, fixture.LibraryID, asset, initialFocalRevision, jobs.StateQueued)
	initialJobID := initial.jobID

	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	replayCoordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || replayCoordinator.scannedCount != 0 {
		t.Fatalf("replay coordinator = %+v, found=%t; want a fresh root", replayCoordinator, found)
	}
	replayJob, err := claimCatalogJobByID(ctx, pool, repository.jobs, replayCoordinator.jobID,
		"media", BackgroundPregenerationJobKind, "replay-repair-observer", time.Minute)
	if err != nil {
		t.Fatalf("claim replay coordinator: %v", err)
	}

	barrier := &backgroundReplayOperationObservationBarrier{
		paused: make(chan struct{}), release: make(chan struct{}),
	}
	traceConfig := pool.Config().Copy()
	traceConfig.ConnConfig.Tracer = barrier
	tracePool, err := pgxpool.NewWithConfig(ctx, traceConfig)
	if err != nil {
		t.Fatalf("create traced replay process pool: %v", err)
	}
	t.Cleanup(tracePool.Close)
	processor, err := New(tracePool)
	if err != nil {
		t.Fatalf("create traced replay processor: %v", err)
	}

	processDone := make(chan backgroundReplayProcessResult, 1)
	processStarted := false
	processFinished := false
	defer func() {
		barrier.unpause()
		if processStarted && !processFinished {
			cancel()
			select {
			case result := <-processDone:
				processFinished = true
				if result.err != nil || result.state != jobs.StateSucceeded {
					t.Errorf("replay processor during cleanup = %q, %v", result.state, result.err)
				}
			case <-time.After(5 * time.Second):
				t.Error("replay processor did not stop within cleanup bound")
			}
		}
	}()
	barrier.arm()
	processStarted = true
	go func() {
		state, processErr := processor.ProcessBackgroundPregeneration(ctx, replayJob)
		processDone <- backgroundReplayProcessResult{state: state, err: processErr}
	}()

	select {
	case <-barrier.paused:
	case result := <-processDone:
		processFinished = true
		t.Fatalf("replay ended before nonlocking operation observation: %q, %v", result.state, result.err)
	case <-time.After(5 * time.Second):
		t.Fatal("replay did not reach a successful nonlocking operation observation")
	case <-ctx.Done():
		t.Fatalf("waiting for operation observation: %v", ctx.Err())
	}

	cancelCtx, cancelOperation := context.WithTimeout(ctx, 3*time.Second)
	cancelled, err := repository.jobs.RequestCancellation(cancelCtx, initialJobID)
	cancelOperation()
	if err != nil {
		t.Fatalf("cancel queued original operation job while observation is paused: %v", err)
	}
	if cancelled.State != jobs.StateCancelled {
		t.Fatalf("original operation cancellation state = %q, want cancelled", cancelled.State)
	}
	if state := backgroundReplayJobState(t, ctx, pool, initialJobID); state != string(jobs.StateCancelled) {
		t.Fatalf("original operation job state before replay resumes = %q, want cancelled", state)
	}

	wakeCtx, cancelWake := context.WithTimeout(ctx, 3*time.Second)
	wakeBackgroundProfile(t, wakeCtx, pool, repository, fixture.LibraryID)
	cancelWake()
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("wake during paused replay left %d active coordinators, want one coalesced coordinator", active)
	}

	barrier.unpause()
	select {
	case result := <-processDone:
		processFinished = true
		if result.err != nil || result.state != jobs.StateSucceeded {
			t.Fatalf("replay after terminal transition = %q, %v", result.state, result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("replay did not finish after releasing the metadata observation")
	case <-ctx.Done():
		t.Fatalf("waiting for replay completion: %v", ctx.Err())
	}
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 1 {
		t.Fatalf("replay observed before cancellation created %d operations, want one", operations)
	}
	if state := backgroundReplayJobState(t, ctx, pool, initialJobID); state != string(jobs.StateCancelled) {
		t.Fatalf("original operation job state after replay = %q, want cancelled", state)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("coalesced replay left %d active coordinators, want one catch-up root", active)
	}

	// The coalesced wake now schedules the repair itself, without waiting for
	// periodic reconciliation after the operation changed under observation.
	repairCoordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || repairCoordinator.scannedCount != 0 {
		t.Fatalf("terminal-repair coordinator = %+v, found=%t; want a fresh root", repairCoordinator, found)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 1 {
		t.Fatalf("catch-up left %d active coordinators before repair, want one", active)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, repairCoordinator, "replay-repair-terminal-catchup")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 2 {
		t.Fatalf("terminal catch-up left %d operations, want two", operations)
	}
	if state := backgroundReplayJobState(t, ctx, pool, initialJobID); state != string(jobs.StateCancelled) {
		t.Fatalf("original operation job state after repair = %q, want cancelled", state)
	}
	latest := assertBackgroundReplayOperation(t, ctx, pool, fixture.LibraryID, asset, initialFocalRevision, jobs.StateQueued)
	if latest.operationID == initial.operationID || latest.jobID == initialJobID || latest.generation <= initial.generation {
		t.Fatalf("terminal repair latest operation = %+v, want a newer operation and generation", latest)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("terminal repair left %d active coordinators, want none", active)
	}

	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	terminalReplay, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || terminalReplay.scannedCount != 0 {
		t.Fatalf("post-repair replay coordinator = %+v, found=%t; want a fresh root", terminalReplay, found)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, terminalReplay, "replay-repair-terminal-idempotency")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 2 {
		t.Fatalf("same-profile replay after terminal repair created %d operations, want two", operations)
	}
	terminalReplayLatest := assertBackgroundReplayOperation(t, ctx, pool, fixture.LibraryID, asset, initialFocalRevision, jobs.StateQueued)
	if terminalReplayLatest.operationID != latest.operationID {
		t.Fatalf("post-repair replay latest operation %s, want %s", terminalReplayLatest.operationID, latest.operationID)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("post-repair replay left %d active coordinators, want none", active)
	}

	updateTag, err := pool.Exec(ctx, `
		UPDATE carlina.assets
		SET focal_revision=focal_revision+1
		WHERE asset_id=$1::uuid AND library_id=$2::uuid
	`, asset.AssetID, fixture.LibraryID)
	if err != nil {
		t.Fatalf("advance synthetic asset focal revision: %v", err)
	}
	if updateTag.RowsAffected() != 1 {
		t.Fatalf("focal revision update affected %d rows, want one", updateTag.RowsAffected())
	}
	newFocalRevision := readBackgroundReplayCurrentFocalRevision(t, ctx, pool, fixture.LibraryID, asset.AssetID)
	if newFocalRevision <= initialFocalRevision {
		t.Fatalf("updated focal revision = %d, want greater than %d", newFocalRevision, initialFocalRevision)
	}

	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	focalCoordinator, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || focalCoordinator.scannedCount != 0 {
		t.Fatalf("focal-change coordinator = %+v, found=%t; want a fresh root", focalCoordinator, found)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, focalCoordinator, "replay-repair-focal-change")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 3 {
		t.Fatalf("focal-change replay left %d operations, want three", operations)
	}
	focalLatest := assertBackgroundReplayOperation(t, ctx, pool, fixture.LibraryID, asset, newFocalRevision, jobs.StateQueued)
	if focalLatest.operationID == terminalReplayLatest.operationID || focalLatest.generation <= terminalReplayLatest.generation {
		t.Fatalf("focal-change latest operation = %+v, want a new operation and generation", focalLatest)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("focal-change processing left %d active coordinators, want none", active)
	}

	wakeBackgroundProfile(t, ctx, pool, repository, fixture.LibraryID)
	focalReplay, found := queuedBackgroundCoordinator(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation)
	if !found || focalReplay.scannedCount != 0 {
		t.Fatalf("post-focal replay coordinator = %+v, found=%t; want a fresh root", focalReplay, found)
	}
	processBackgroundPlanCoordinator(t, ctx, pool, repository, repository,
		&backgroundVariantPlanQueryTrace{}, focalReplay, "replay-repair-focal-idempotency")
	if operations := countBackgroundOperations(t, ctx, pool, fixture.LibraryID); operations != 3 {
		t.Fatalf("same-profile replay after focal change created %d operations, want three", operations)
	}
	focalReplayLatest := assertBackgroundReplayOperation(t, ctx, pool, fixture.LibraryID, asset, newFocalRevision, jobs.StateQueued)
	if focalReplayLatest.operationID != focalLatest.operationID {
		t.Fatalf("post-focal replay latest operation %s, want %s", focalReplayLatest.operationID, focalLatest.operationID)
	}
	if active := countActiveBackgroundCoordinators(t, ctx, pool, fixture.LibraryID, profileID, profile.Generation); active != 0 {
		t.Fatalf("final replay left %d active coordinators, want none", active)
	}
}

type backgroundReplayProcessResult struct {
	state jobs.State
	err   error
}

type backgroundReplayOperationObservationContextKey struct{}

type backgroundReplayOperationObservationBarrier struct {
	paused   chan struct{}
	release  chan struct{}
	armed    atomic.Bool
	entered  sync.Once
	released sync.Once
}

func (barrier *backgroundReplayOperationObservationBarrier) arm() {
	barrier.armed.Store(true)
}

func (barrier *backgroundReplayOperationObservationBarrier) unpause() {
	barrier.released.Do(func() { close(barrier.release) })
}

func (barrier *backgroundReplayOperationObservationBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	query := strings.Join(strings.Fields(strings.ToLower(data.SQL)), " ")
	if !barrier.armed.Load() || !strings.HasPrefix(query, "select operation.operation_id::text") || strings.Contains(query, "for update") {
		return ctx
	}
	return context.WithValue(ctx, backgroundReplayOperationObservationContextKey{}, true)
}

func (barrier *backgroundReplayOperationObservationBarrier) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	marked, ok := ctx.Value(backgroundReplayOperationObservationContextKey{}).(bool)
	if !ok || !marked || !barrier.armed.Load() || data.Err != nil || data.CommandTag.RowsAffected() != 1 {
		return
	}
	barrier.entered.Do(func() {
		close(barrier.paused)
		select {
		case <-barrier.release:
		case <-ctx.Done():
		}
	})
}

type backgroundReplayOperationFacts struct {
	operationID, jobID, jobState                           string
	operationPolicyID, operationDefinitionDigest           string
	operationBindingID                                     string
	currentBindingID, currentPolicyID, currentDefinition   string
	planDigest, renderContract, sourceBlobID, sourceSHA256 string
	currentBlobID, currentSHA256                           string
	memberVariantID, memberRecipeKey, memberFormatKey      string
	memberServiceLevel, memberGeneratorContract            string
	currentPolicyVersion, operationPolicyVersion           int
	generation, memberGeneration                           int
	memberOrdinal, priority                                int16
	sourceFocalRevision, memberSourceFocalRevision         int64
	currentFocalRevision, operationBindingGeneration       int64
	currentBindingGeneration                               int64
	targetCount, memberCount, completedCount               int
}

func assertBackgroundReplayOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID string, asset schema54Asset, expectedFocalRevision int64, expectedJobState jobs.State,
) backgroundReplayOperationFacts {
	t.Helper()
	var facts backgroundReplayOperationFacts
	err := pool.QueryRow(ctx, `
		SELECT operation.operation_id::text, operation.job_id::text, job.state,
			operation.policy_id::text, operation.policy_version,
			operation.policy_definition_digest, operation.derivative_policy_binding_id::text,
			operation.derivative_policy_binding_generation, operation.plan_digest,
			operation.render_contract, operation.generation, operation.source_focal_revision,
			operation.source_blob_id::text, operation.source_sha256, operation.target_count,
			asset.focal_revision, revision.blob_id::text, revision.sha256,
			binding.binding_id::text, binding.generation, binding.policy_id::text,
			policy.version, binding.policy_definition_digest,
			(SELECT count(*) FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id),
			(SELECT count(*) FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.blob_id IS NOT NULL),
			member.variant_id::text, member.generation, member.ordinal, member.source_focal_revision,
			member.service_level, job.priority, recipe.recipe_key, format.format_key,
			variant.generator_contract
		FROM carlina.derivative_operations operation
		JOIN carlina.jobs job ON job.job_id=operation.job_id
		JOIN carlina.assets asset ON asset.asset_id=operation.asset_id AND asset.library_id=operation.library_id
		JOIN carlina.asset_revisions revision
		  ON revision.revision_id=operation.revision_id AND revision.asset_id=asset.asset_id
		 AND revision.library_id=asset.library_id AND asset.current_revision_id=revision.revision_id
		 AND asset.state='active' AND revision.state='ready'
		JOIN carlina.library_derivative_policy_executable_current binding
		  ON binding.library_id=operation.library_id
		 AND binding.binding_id=operation.derivative_policy_binding_id
		 AND binding.generation=operation.derivative_policy_binding_generation
		 AND binding.policy_id=operation.policy_id
		 AND binding.policy_definition_digest=operation.policy_definition_digest
		JOIN carlina.derivative_policies policy
		  ON policy.policy_id=binding.policy_id AND policy.version=3
		 AND policy.definition_digest=binding.policy_definition_digest
		JOIN carlina.derivative_policy_v3_definitions definition
		  ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest
		JOIN LATERAL (
			SELECT derivative.variant_id, derivative.generation, derivative.ordinal,
				derivative.source_focal_revision, derivative.service_level
			FROM carlina.derivatives derivative
			WHERE derivative.operation_id=operation.operation_id
			ORDER BY derivative.ordinal
			LIMIT 1
		) member ON TRUE
		JOIN carlina.derivative_variants variant ON variant.variant_id=member.variant_id
		JOIN carlina.derivative_recipes recipe
		  ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
		JOIN carlina.derivative_formats format ON format.format_id=variant.format_id
		WHERE operation.library_id=$1::uuid AND operation.revision_id=$2::uuid
		ORDER BY operation.generation DESC
		LIMIT 1
	`, libraryID, asset.RevisionID).Scan(
		&facts.operationID, &facts.jobID, &facts.jobState,
		&facts.operationPolicyID, &facts.operationPolicyVersion,
		&facts.operationDefinitionDigest, &facts.operationBindingID,
		&facts.operationBindingGeneration, &facts.planDigest, &facts.renderContract,
		&facts.generation, &facts.sourceFocalRevision, &facts.sourceBlobID, &facts.sourceSHA256,
		&facts.targetCount, &facts.currentFocalRevision, &facts.currentBlobID, &facts.currentSHA256,
		&facts.currentBindingID, &facts.currentBindingGeneration, &facts.currentPolicyID,
		&facts.currentPolicyVersion, &facts.currentDefinition,
		&facts.memberCount, &facts.completedCount, &facts.memberVariantID, &facts.memberGeneration,
		&facts.memberOrdinal, &facts.memberSourceFocalRevision, &facts.memberServiceLevel,
		&facts.priority, &facts.memberRecipeKey, &facts.memberFormatKey, &facts.memberGeneratorContract,
	)
	if err != nil {
		t.Fatalf("read latest exact background operation: %v", err)
	}
	if facts.jobState != string(expectedJobState) {
		t.Errorf("latest operation job state = %q, want %q", facts.jobState, expectedJobState)
	}
	if facts.operationPolicyID != facts.currentPolicyID || facts.operationPolicyVersion != facts.currentPolicyVersion ||
		facts.operationPolicyVersion != 3 || facts.operationDefinitionDigest != facts.currentDefinition ||
		facts.operationBindingID != facts.currentBindingID || facts.operationBindingGeneration != facts.currentBindingGeneration {
		t.Errorf("latest operation is not bound to the exact current v3 policy scope: %+v", facts)
	}
	if facts.sourceFocalRevision != expectedFocalRevision || facts.currentFocalRevision != expectedFocalRevision ||
		facts.memberSourceFocalRevision != facts.sourceFocalRevision {
		t.Errorf("latest operation focal revisions operation/member/current=%d/%d/%d, want %d",
			facts.sourceFocalRevision, facts.memberSourceFocalRevision, facts.currentFocalRevision, expectedFocalRevision)
	}
	if facts.sourceBlobID != asset.BlobID || facts.currentBlobID != asset.BlobID ||
		facts.sourceSHA256 != asset.SHA256 || facts.currentSHA256 != asset.SHA256 {
		t.Errorf("latest operation source identity does not match the current synthetic asset: %+v", facts)
	}
	if facts.targetCount != 1 || facts.memberCount != 1 || facts.completedCount != 0 ||
		facts.memberGeneration != facts.generation || facts.memberOrdinal != 0 ||
		facts.memberRecipeKey != "catalogue" || facts.memberFormatKey != "jpeg" ||
		facts.memberServiceLevel != "immediate_catalogue" || facts.priority != 700 ||
		facts.memberGeneratorContract != media.DerivativeGeneratorContract || facts.renderContract != media.DerivativeGeneratorContract {
		t.Errorf("latest operation does not contain the exact queued catalogue JPEG member: %+v", facts)
	}
	expectedPlanDigest, digestErr := canonicalDerivativeOperationDigest([]derivativeVariant{{
		ID: facts.memberVariantID, Priority: facts.priority, RecipeKey: facts.memberRecipeKey,
		FormatKey: facts.memberFormatKey, ServiceLevel: facts.memberServiceLevel,
	}})
	if digestErr != nil {
		t.Errorf("calculate exact one-member plan digest: %v", digestErr)
	} else if facts.planDigest != expectedPlanDigest {
		t.Errorf("latest operation plan digest = %s, want exact catalogue JPEG plan %s", facts.planDigest, expectedPlanDigest)
	}
	return facts
}

func backgroundReplayJobState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) string {
	t.Helper()
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state); err != nil {
		t.Fatalf("read background replay job state: %v", err)
	}
	return state
}

func readBackgroundReplayCurrentFocalRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, assetID string,
) int64 {
	t.Helper()
	var focalRevision int64
	if err := pool.QueryRow(ctx, `
		SELECT focal_revision FROM carlina.assets
		WHERE library_id=$1::uuid AND asset_id=$2::uuid
	`, libraryID, assetID).Scan(&focalRevision); err != nil {
		t.Fatalf("read current synthetic asset focal revision: %v", err)
	}
	return focalRevision
}
