//go:build integration

package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func newProcessingScopeSource(t *testing.T, f *analysisFixture) (*source.Coordinator, identity.Session) {
	t.Helper()
	repository, err := source.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := source.NewCoordinatorWithOptions(repository, nil, nil, source.CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	session := identity.Session{ID: f.fx.Actor.SessionID, User: identity.User{ID: f.fx.Actor.UserID}}
	return coordinator, session
}

func updateProcessingFixturePath(t *testing.T, f *analysisFixture, assetID, sourcePath string) {
	t.Helper()
	result, err := f.pool.Exec(f.ctx, `UPDATE carlina.source_objects so SET path=$2
 FROM carlina.source_assets attachment
	 WHERE attachment.asset_id=$1::uuid AND attachment.source_object_id=so.source_object_id`, assetID, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.RowsAffected() != 1 {
		t.Fatalf("source path fixture update affected %d rows", result.RowsAffected())
	}
}

func assertProcessingFixtureAsset(t *testing.T, f *analysisFixture, assetID string, attached bool, generation int64) {
	t.Helper()
	if !ValidUUID(f.fx.LibraryID) {
		t.Fatal("fixture library ID is invalid")
	}
	var currentGeneration int64
	var libraryMatches, active, revisionReady, blobReady, hasAttachment, sourceNameMatches bool
	err := f.pool.QueryRow(f.ctx, `SELECT asset.source_attachment_generation, asset.library_id=$2::uuid,
		asset.state='active', revision.state='ready', COALESCE(blob.state='available' AND blob.purpose='original',FALSE),
		EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=asset.asset_id AND attached.library_id=asset.library_id),
		COALESCE(revision.source_filename=object.name,FALSE)
		FROM carlina.assets asset
		LEFT JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
		LEFT JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		LEFT JOIN carlina.source_assets attachment ON attachment.asset_id=asset.asset_id AND attachment.library_id=asset.library_id
		LEFT JOIN carlina.source_objects object ON object.source_object_id=attachment.source_object_id
		WHERE asset.asset_id=$1::uuid`, assetID, f.fx.LibraryID).Scan(&currentGeneration, &libraryMatches, &active, &revisionReady, &blobReady, &hasAttachment, &sourceNameMatches)
	if err != nil {
		t.Fatal("read processing eligibility fixture baseline")
	}
	if currentGeneration != generation || !libraryMatches || !active || !revisionReady || !blobReady || hasAttachment != attached || attached && !sourceNameMatches {
		t.Fatalf("invalid eligibility fixture baseline: attached=%v generation=%d library=%v active=%v revision_ready=%v blob_ready=%v has_attachment=%v source_name_matches=%v", attached, currentGeneration, libraryMatches, active, revisionReady, blobReady, hasAttachment, sourceNameMatches)
	}
}

func createProcessingTestRun(t *testing.T, f *analysisFixture, actor Actor, key, assetID string) Run {
	t.Helper()
	run, err := f.repo.CreateRun(f.ctx, actor, CreateRunInput{RequestKey: key, AssetIDs: []string{assetID}, Model: "synthetic-processing-scope", Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func inputRequestFor(batch Batch) InputRequest {
	item := batch.Items[0]
	return InputRequest{RunID: batch.RunID, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256}
}

func waitForProcessingBlockers(t *testing.T, f *analysisFixture, blockerPID, minimum int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	lastWaiting := 0
	for time.Now().Before(deadline) {
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&lastWaiting); err != nil {
			t.Fatal(err)
		}
		if lastWaiting >= minimum {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("only %d sessions reached the source binding lock; wanted at least %d", lastWaiting, minimum)
}

func waitForProcessingSourceReader(t *testing.T, f *analysisFixture) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			AND position('active_policy_id::text,selection_generation,authority_revision' IN query)>0`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("publication never reached the source-binding SHARE lock")
}

func TestAnalysisProcessingScopeAcceptanceAgainstPostgreSQL(t *testing.T) {
	f, direct := directTestFixture(t, 4)
	bindingID := f.localBinding(t, true)
	coordinator, session := newProcessingScopeSource(t, f)

	orderedAssets := append([]string(nil), f.assets...)
	sort.Strings(orderedAssets)
	outsideID, includedID, globExcludedID, generalExcludedID := orderedAssets[0], orderedAssets[1], orderedAssets[2], orderedAssets[3]
	updateProcessingFixturePath(t, f, outsideID, "/Outside/empty.jpg")
	updateProcessingFixturePath(t, f, includedID, "/Trips/keep.jpg")
	updateProcessingFixturePath(t, f, globExcludedID, "/Trips/skip.RAW")
	updateProcessingFixturePath(t, f, generalExcludedID, "/Private/secret.jpg")
	f.addAssetNamed(t, "processing-managed", 4, "managed-only.jpg")
	managedID := f.assets[len(f.assets)-1]
	assertProcessingFixtureAsset(t, f, includedID, true, 1)
	assertProcessingFixtureAsset(t, f, managedID, false, 0)

	general, err := coordinator.CreateSelectionPolicy(f.ctx, session, bindingID, source.CreateSelectionPolicyInput{Definition: source.SelectionDefinition{
		Name: "General excludes private path", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
		Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/Private"}},
	}}, "analysis-processing-general-create")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = coordinator.ActivateSelectionPolicy(f.ctx, session, bindingID, general.Policy.ID, "analysis-processing-general-activate"); err != nil {
		t.Fatal(err)
	}
	defaultScope, err := coordinator.GetProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis)
	if err != nil || defaultScope.SelectionGeneration != 0 || defaultScope.ActivePolicy != nil {
		t.Fatalf("default visual-analysis scope=%+v err=%v", defaultScope, err)
	}

	noManaged, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{managedID, includedID}, SourceBindingIDs: []string{bindingID}})
	if err != nil || len(noManaged.EligibleAssetIDs) != 1 || noManaged.EligibleAssetIDs[0] != includedID {
		t.Fatalf("managed-default eligibility=%+v err=%v", noManaged, err)
	}
	withManaged, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{managedID, includedID}, SourceBindingIDs: []string{bindingID}, AllowManaged: true})
	if err != nil || len(withManaged.EligibleAssetIDs) != 2 || withManaged.EligibleAssetIDs[0] != managedID || withManaged.EligibleAssetIDs[1] != includedID {
		t.Fatalf("explicit managed eligibility/order=%+v err=%v", withManaged, err)
	}
	emptyScope, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{includedID}})
	if err != nil || len(emptyScope.EligibleAssetIDs) != 0 {
		t.Fatalf("empty source/managed selection=%+v err=%v", emptyScope, err)
	}

	staleActor := f.sourceGrant(t, bindingID)
	f.actor = staleActor
	claimRun := createProcessingTestRun(t, f, staleActor, "scope-stale-claim", includedID)
	inputRun := createProcessingTestRun(t, f, staleActor, "scope-stale-input", includedID)
	inputBatch := f.claim(t, inputRun, "scope-stale-input-claim")
	submitRun := createProcessingTestRun(t, f, staleActor, "scope-stale-submit", includedID)
	submitBatch := f.claim(t, submitRun, "scope-stale-submit-claim")
	if _, err = f.repo.AuthorizeInput(f.ctx, staleActor, inputRequestFor(submitBatch)); err != nil {
		t.Fatalf("pre-inference input authorization=%v", err)
	}

	purposePolicy, err := coordinator.CreateProcessingSelectionPolicy(f.ctx, session, bindingID, source.ProcessingVisualAnalysis, source.CreateSelectionPolicyInput{Definition: source.SelectionDefinition{
		Name: "Visual analysis trips", DefaultAction: source.SelectionExclude, CaseMode: source.SelectionCaseFolded,
		Rules: []source.SelectionRule{
			{Action: source.SelectionInclude, Matcher: source.SelectionMatchPrefix, Pattern: "/trips"},
			{Action: source.SelectionExclude, Matcher: source.SelectionMatchGlob, Pattern: "/**/*.raw"},
			{Action: source.SelectionInclude, Matcher: source.SelectionMatchPrefix, Pattern: "/private"},
		},
	}}, "analysis-processing-visual-create")
	if err != nil {
		t.Fatal(err)
	}

	// The direct callback runs after image-ticket acquisition. Its scope change
	// must be observed by the second AuthorizeInput immediately before egress.
	directPublished, err := direct.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "scope-published-before-drift", AssetIDs: []string{includedID}, ProviderKey: "direct-test-vertex", Picture: media.PreviewMedium, ApproveExternal: true, SourceBindingIDs: []string{bindingID}, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	direct.generate = func(ctx context.Context, _ *providers.Registry, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		if request.AuthorizeEgress == nil {
			return providers.VisionResponse{}, errors.New("missing direct egress callback")
		}
		if err := request.AuthorizeEgress(ctx); err != nil {
			return providers.VisionResponse{}, err
		}
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"published before scope change"}}`)}, nil
	}
	if err = direct.directWorkerRun(f.ctx, "scope-published-worker", directPublished.Run.ID); err != nil {
		t.Fatal(err)
	}

	directCallbackRun, err := direct.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "scope-egress-callback", AssetIDs: []string{includedID}, ProviderKey: "direct-test-vertex", Picture: media.PreviewMedium, ApproveExternal: true, SourceBindingIDs: []string{bindingID}, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	var callbackError error
	callbackReached := false
	direct.generate = func(ctx context.Context, _ *providers.Registry, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		callbackReached = true
		_, activationErr := coordinator.ActivateProcessingSelection(ctx, session, bindingID, source.ProcessingVisualAnalysis, source.ActivateProcessingSelectionInput{PolicyID: purposePolicy.Policy.ID}, "analysis-processing-visual-activate-egress")
		if activationErr != nil {
			return providers.VisionResponse{}, activationErr
		}
		if request.AuthorizeEgress == nil {
			return providers.VisionResponse{}, errors.New("missing direct egress callback")
		}
		callbackError = request.AuthorizeEgress(ctx)
		if callbackError != nil {
			return providers.VisionResponse{}, callbackError
		}
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"must not egress"}}`)}, nil
	}
	_ = direct.directWorkerRun(f.ctx, "scope-egress-worker", directCallbackRun.Run.ID)
	if !callbackReached || !errors.Is(callbackError, ErrAccessDenied) {
		t.Fatalf("direct egress callback reached=%v error=%v", callbackReached, callbackError)
	}
	activeScope, err := coordinator.GetProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis)
	if err != nil || activeScope.SelectionGeneration != 1 || activeScope.ActivePolicy == nil || activeScope.ActivePolicy.ID != purposePolicy.Policy.ID {
		t.Fatalf("active visual-analysis scope=%+v err=%v", activeScope, err)
	}

	// A current grant filters bounded pages while preserving a cursor after an
	// excluded first candidate, so the eligible second candidate is not lost.
	f.actor = f.sourceGrant(t, bindingID)
	page1, err := f.repo.ListAssets(f.ctx, f.actor, AssetListInput{Limit: 1})
	if err != nil || len(page1.Assets) != 0 || page1.NextCursor == "" {
		t.Fatalf("excluded first page=%+v err=%v", page1, err)
	}
	page2, err := f.repo.ListAssets(f.ctx, f.actor, AssetListInput{Limit: 1, Cursor: page1.NextCursor})
	if err != nil || len(page2.Assets) != 1 || page2.Assets[0].AssetID != includedID || page2.NextCursor == "" {
		t.Fatalf("eligible second page=%+v err=%v", page2, err)
	}
	page3, err := f.repo.ListAssets(f.ctx, f.actor, AssetListInput{Limit: 1, Cursor: page2.NextCursor})
	if err != nil || len(page3.Assets) != 0 || page3.NextCursor != "" {
		t.Fatalf("excluded final page=%+v err=%v", page3, err)
	}

	eligible, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{outsideID, globExcludedID, generalExcludedID, managedID, includedID}, SourceBindingIDs: []string{bindingID}, AllowManaged: true})
	if err != nil || len(eligible.EligibleAssetIDs) != 2 || eligible.EligibleAssetIDs[0] != managedID || eligible.EligibleAssetIDs[1] != includedID {
		t.Fatalf("purpose/general/managed eligibility=%+v err=%v", eligible, err)
	}
	withoutManaged, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{managedID, includedID}, SourceBindingIDs: []string{bindingID}})
	if err != nil || len(withoutManaged.EligibleAssetIDs) != 1 || withoutManaged.EligibleAssetIDs[0] != includedID {
		t.Fatalf("managed input without explicit opt-in=%+v err=%v", withoutManaged, err)
	}
	if _, err = f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: "scope-excluded-explicit", AssetIDs: []string{outsideID}, Model: "synthetic", Components: []Component{Caption}}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("explicit excluded asset creation=%v", err)
	}

	// Reset and restoring the same purpose policy must not revive generation-0
	// worker grants. The fresh grant below sees the restored current generation.
	if _, err = coordinator.ActivateProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis, source.ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 1}, "analysis-processing-visual-reset"); err != nil {
		t.Fatal(err)
	}
	if _, err = coordinator.ActivateProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis, source.ActivateProcessingSelectionInput{PolicyID: purposePolicy.Policy.ID, ExpectedGeneration: 2}, "analysis-processing-visual-restore"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.repo.Claim(f.ctx, staleActor, ClaimInput{RunID: claimRun.ID, RequestKey: "scope-stale-claim-after-aba", WorkerID: "stale-worker"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale claim after reset/restore=%v", err)
	}
	if _, err = f.repo.AuthorizeInput(f.ctx, staleActor, inputRequestFor(inputBatch)); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale input ticket after reset/restore=%v", err)
	}
	if _, err = f.repo.Submit(f.ctx, staleActor, submissionFor(submitBatch, "scope-stale-submit-after-inference", "must not publish")); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale post-inference submission=%v", err)
	}
	var resultCount int
	if err = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, submitRun.ID).Scan(&resultCount); err != nil || resultCount != 0 {
		t.Fatalf("stale publication count=%d err=%v", resultCount, err)
	}

	// Human reads of a previously published direct result continue under current
	// general authority even though the worker grant is stale.
	humanResults, err := direct.Results(f.ctx, f.human(), ResultsInput{RunID: directPublished.Run.ID, Limit: 20})
	if err != nil || len(humanResults.Items) != 1 {
		t.Fatalf("published result human read=%+v err=%v", humanResults, err)
	}
	freshActor := f.sourceGrant(t, bindingID)
	if _, err = f.repo.CreateRun(f.ctx, freshActor, CreateRunInput{RequestKey: "scope-fresh-grant", AssetIDs: []string{includedID}, Model: "synthetic", Components: []Component{Caption}}); err != nil {
		t.Fatalf("fresh current-scope grant creation=%v", err)
	}
	freshEligibility, err := direct.EligibleAssets(f.ctx, f.human(), ProcessingEligibilityInput{LibraryID: f.fx.LibraryID, AssetIDs: []string{outsideID, includedID, globExcludedID}, SourceBindingIDs: []string{bindingID}})
	if err != nil || len(freshEligibility.EligibleAssetIDs) != 1 || freshEligibility.EligibleAssetIDs[0] != includedID {
		t.Fatalf("fresh eligibility after restore=%+v err=%v", freshEligibility, err)
	}

	// Force an activation ahead of a waiting publication. Both operations must
	// finish without a binding lock upgrade/deadlock; publication is fenced.
	f.actor = freshActor
	contentionRun := createProcessingTestRun(t, f, freshActor, "scope-activation-publication", includedID)
	contentionBatch := f.claim(t, contentionRun, "scope-activation-publication-claim")
	blocker, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(f.ctx) //nolint:errcheck
	var blockerPID int
	if err = blocker.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	if _, err = blocker.Exec(f.ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID); err != nil {
		t.Fatal(err)
	}
	activationDone := make(chan error, 1)
	go func() {
		_, activationErr := coordinator.ActivateProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis, source.ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 3}, "analysis-processing-contention-reset")
		activationDone <- activationErr
	}()
	waitForProcessingBlockers(t, f, blockerPID, 1)
	submissionDone := make(chan error, 1)
	go func() {
		_, submissionErr := f.repo.Submit(f.ctx, freshActor, submissionFor(contentionBatch, "scope-contention-submit", "serialized"))
		submissionDone <- submissionErr
	}()
	waitForProcessingSourceReader(t, f)
	if err = blocker.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-activationDone:
		if err != nil {
			t.Fatalf("contention activation=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("contention activation did not finish")
	}
	var publicationErr error
	select {
	case err = <-submissionDone:
		publicationErr = err
	case <-time.After(10 * time.Second):
		t.Fatal("contention publication did not finish")
	}
	if !errors.Is(publicationErr, ErrAccessDenied) {
		t.Fatalf("contention publication=%v, want ErrAccessDenied", publicationErr)
	}
	contentionScope, err := coordinator.GetProcessingSelection(f.ctx, session, bindingID, source.ProcessingVisualAnalysis)
	if err != nil || contentionScope.SelectionGeneration != 4 || contentionScope.ActivePolicy != nil {
		t.Fatalf("contention activation scope=%+v err=%v", contentionScope, err)
	}
	if err = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, contentionRun.ID).Scan(&resultCount); err != nil {
		t.Fatal(err)
	}
	if resultCount != 0 {
		t.Fatalf("publication crossed purpose activation; published components=%d", resultCount)
	}
}
