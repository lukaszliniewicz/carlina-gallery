//go:build integration

package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestNextcloudSourceReconciliationAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var existing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&existing); err != nil {
		t.Fatal(err)
	}
	if existing != 0 {
		t.Fatalf("source integration database is not isolated: found %d users", existing)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var storeID, derivativeStoreID, libraryID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		"source.original."+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	derivativeStoreKey := "source.cache." + suffix
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		derivativeStoreKey).Scan(&derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"source."+suffix, "Source integration", storeID, derivativeStoreID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("source-integration", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	credentialKeyService, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := credentialKeyService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal(err)
	}
	adminPassword := []byte("source integration admin password")
	admin, err := identities.BootstrapAdmin(ctx, identity.BootstrapInput{
		Username: "admin." + suffix, DisplayName: "Source Admin", Password: adminPassword,
	}, "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	contributorPassword := []byte("source integration contributor password")
	contributor, err := identities.CreateLocalUser(ctx, admin.ID, identity.CreateLocalUserInput{
		Username: "source." + suffix, DisplayName: "Source Contributor", Password: contributorPassword,
	}, "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleContributor, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	directory, err := identities.ListLibraryDirectory(ctx, admin.ID)
	if err != nil || len(directory) != 1 || len(directory[0].Members) != 2 {
		t.Fatalf("ListLibraryDirectory() = %+v, %v", directory, err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, admin.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionExact,
	}, "source-integration"); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("demote last owner error = %v", err)
	}
	issued, err := identities.AuthenticateLocal(ctx, "source."+suffix, contributorPassword,
		"source integration", "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	session, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	remoteURL := "https://cloud.example.test"
	originTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	remoteRevisionID, err := testsupport.EnsureNextcloudOriginActive(ctx, originTransaction, remoteURL)
	if err != nil {
		_ = originTransaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := originTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	remoteFence, err := nextcloudorigin.ResolvePinned(ctx, pool, remoteRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	flow, browserSecret, err := identities.CreateNextcloudFlow(ctx, &session, remoteFence, remoteURL,
		remoteURL+"/login/v2/flow/source", remoteURL+"/login/v2/poll",
		[]byte("source-integration-poll-token-long-enough"), "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, browserSecret)
	if err != nil {
		t.Fatal(err)
	}
	appPassword := []byte("source integration app password")
	connector, _, err := identities.CompleteNextcloudFlow(ctx, remoteFence, poll, identity.NextcloudAccountInput{
		ServerURL: remoteURL, UserID: "nc-source-" + suffix, LoginName: "source-login-" + suffix,
		DisplayName: "Source Nextcloud", Capabilities: map[string]any{"version": map[string]any{"major": 34}},
	}, appPassword, "source integration", "source-integration")
	clearBytes(appPassword)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	dav := &integrationDAV{generation: 1}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: dav},
		CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	browsed, err := coordinator.BrowseNextcloudDirectory(ctx, session, connector.ID, "/Photos/")
	if err != nil || browsed.Path != "/Photos" || browsed.NextCursor != "" || browsed.PreviousCursor != "" || len(browsed.Directories) != 10 ||
		browsed.Directories[0] != (NextcloudDirectory{Name: "Folder1", Path: "/Photos/Folder1"}) ||
		browsed.Directories[len(browsed.Directories)-1] != (NextcloudDirectory{Name: "Nested", Path: "/Photos/Nested"}) {
		t.Fatalf("BrowseNextcloudDirectory() = %+v, %v", browsed, err)
	}
	created, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connector.ID, LibraryID: libraryID, RootPath: "/Photos/",
	}, "source-integration")
	if err != nil || !created.Created || created.Grant.RootPath != "/Photos" {
		t.Fatalf("CreateGrant() = %+v, %v", created, err)
	}
	replay, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connector.ID, LibraryID: libraryID, RootPath: "/Photos",
	}, "source-integration")
	if err != nil || replay.Created || replay.Grant.ID != created.Grant.ID {
		t.Fatalf("CreateGrant(replay) = %+v, %v", replay, err)
	}
	if activity, activityErr := coordinator.GetIntakeActivity(ctx, session); activityErr != nil || activity.State != IntakeActivityDiscovery {
		t.Fatalf("GetIntakeActivity(new binding) = %+v, %v", activity, activityErr)
	}
	if _, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connector.ID, LibraryID: libraryID, RootPath: "/Photos/Nested",
	}, "source-integration"); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlapping CreateGrant() = %v", err)
	}
	if _, err := coordinator.GetSelection(ctx, session, created.Grant.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("GetSelection(as contributor) = %v", err)
	}
	{
		adminIssued, authErr := identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword,
			"source integration", "source-integration")
		if authErr != nil {
			t.Fatal(authErr)
		}
		adminSession, resolveErr := identities.ResolveSession(ctx, adminIssued.Token)
		if resolveErr != nil {
			t.Fatal(resolveErr)
		}
		// The DAV connector and its root are visible only to their connector
		// owner, even when another active library member can see a local binding
		// in the same library.
		ownerBindings, listErr := coordinator.ListBindings(ctx, session)
		if listErr != nil || len(ownerBindings) != 1 || ownerBindings[0].ID != created.Grant.ID ||
			ownerBindings[0].Kind != "nextcloud_dav" {
			t.Fatalf("ListBindings(connector owner) = %+v, %v", ownerBindings, listErr)
		}
		adminBindings, listErr := coordinator.ListBindings(ctx, adminSession)
		if listErr != nil || len(adminBindings) != 0 {
			t.Fatalf("cross-user ListBindings(active DAV privacy) = %+v, %v", adminBindings, listErr)
		}
		if _, selectionErr := coordinator.GetSelection(ctx, adminSession, created.Grant.ID); !errors.Is(selectionErr, ErrForbidden) {
			t.Fatalf("GetSelection(cross connector owner) = %v", selectionErr)
		}
		if _, browseErr := coordinator.BrowseNextcloudDirectory(ctx, adminSession, connector.ID, "/Photos"); !errors.Is(browseErr, ErrNotFound) {
			t.Fatalf("BrowseNextcloudDirectory(cross connector owner) = %v", browseErr)
		}
		if activity, activityErr := coordinator.GetIntakeActivity(ctx, adminSession); activityErr != nil || activity.State != IntakeActivityLimited {
			t.Fatalf("GetIntakeActivity(cross connector owner) = %+v, %v", activity, activityErr)
		}
	}
	exerciseDAVRevocationCancellation(t, ctx, pool, coordinator, session, connector.ID, storeID,
		derivativeStoreID, created.Grant.ID, suffix)
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	initialSelection, err := coordinator.GetSelection(ctx, session, created.Grant.ID)
	if err != nil || initialSelection.SelectionGeneration != 1 || initialSelection.ActivePolicy.Version != 1 ||
		len(initialSelection.Policies) != 1 ||
		initialSelection.ActivePolicy.Name != "All folders" || initialSelection.SourceBindingID != created.Grant.ID {
		t.Fatalf("GetSelection(initial manager) = %+v, %v", initialSelection, err)
	}
	definition := SelectionDefinition{
		Name: "Ignore examples", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/exact.jpg"},
			{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/prefix"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/glob/*.tmp"},
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `^/regex/.+\.jpg$`},
		},
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, session, created.Grant.ID,
		CreateSelectionPolicyInput{Definition: definition}, "source-selection-create")
	if err != nil || !policy.Created || policy.Policy.Version != 2 || len(policy.Policy.Rules) != len(definition.Rules) {
		t.Fatalf("CreateSelectionPolicy() = %+v, %v", policy, err)
	}
	replayDefinition := definition
	replayDefinition.Name = "Ignore examples renamed"
	replayPolicy, err := coordinator.CreateSelectionPolicy(ctx, session, created.Grant.ID,
		CreateSelectionPolicyInput{Definition: replayDefinition}, "source-selection-create-replay")
	if err != nil || replayPolicy.Created || replayPolicy.Policy.ID != policy.Policy.ID ||
		replayPolicy.Policy.Name != definition.Name {
		t.Fatalf("CreateSelectionPolicy(idempotent) = %+v, %v", replayPolicy, err)
	}
	if candidates, selectionErr := coordinator.GetSelection(ctx, session, created.Grant.ID); selectionErr != nil ||
		candidates.ActivePolicy.ID != initialSelection.ActivePolicy.ID || len(candidates.Policies) != 2 ||
		candidates.Policies[1].ID != policy.Policy.ID {
		t.Fatalf("GetSelection(candidate versions) = %+v, %v", candidates, selectionErr)
	}
	var auditsBeforePreview, policiesBeforePreview, activationsBeforePreview int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.audit_events WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_selection_policies WHERE source_binding_id = $2::uuid),
			(SELECT count(*) FROM carlina.source_selection_activations WHERE source_binding_id = $2::uuid)
	`, libraryID, created.Grant.ID).Scan(&auditsBeforePreview, &policiesBeforePreview, &activationsBeforePreview); err != nil {
		t.Fatal(err)
	}
	preview, err := coordinator.PreviewSelection(ctx, session, created.Grant.ID, PreviewSelectionInput{
		Definition: &definition,
		Samples:    []string{"/exact.jpg", "/prefix/child.jpg", "/glob/a.tmp", "/regex/a.jpg", "/visible.jpg"},
	})
	if err != nil || len(preview.CallerDecisions) != 5 || preview.Evaluation.Evaluated != 0 ||
		preview.CallerDecisions[0].Included || preview.CallerDecisions[0].WinningRule == nil ||
		preview.CallerDecisions[0].WinningRule.Matcher != SelectionMatchExact ||
		preview.CallerDecisions[1].WinningRule == nil || preview.CallerDecisions[1].WinningRule.Matcher != SelectionMatchPrefix ||
		preview.CallerDecisions[2].WinningRule == nil || preview.CallerDecisions[2].WinningRule.Matcher != SelectionMatchGlob ||
		preview.CallerDecisions[3].WinningRule == nil || preview.CallerDecisions[3].WinningRule.Matcher != SelectionMatchRegex ||
		!preview.CallerDecisions[4].Included {
		t.Fatalf("PreviewSelection(candidate) = %+v, %v", preview, err)
	}
	var auditsAfterPreview, policiesAfterPreview, activationsAfterPreview int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.audit_events WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_selection_policies WHERE source_binding_id = $2::uuid),
			(SELECT count(*) FROM carlina.source_selection_activations WHERE source_binding_id = $2::uuid)
	`, libraryID, created.Grant.ID).Scan(&auditsAfterPreview, &policiesAfterPreview, &activationsAfterPreview); err != nil {
		t.Fatal(err)
	}
	if auditsAfterPreview != auditsBeforePreview || policiesAfterPreview != policiesBeforePreview ||
		activationsAfterPreview != activationsBeforePreview {
		t.Fatalf("PreviewSelection made writes: audits %d/%d policies %d/%d activations %d/%d",
			auditsBeforePreview, auditsAfterPreview, policiesBeforePreview, policiesAfterPreview,
			activationsBeforePreview, activationsAfterPreview)
	}
	supersededScan, err := coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-intake-superseded-scan")
	if err != nil || supersededScan.State != "running" {
		t.Fatalf("ReconcileBatch(intake superseded predecessor) = %+v, %v", supersededScan, err)
	}
	activation, err := coordinator.ActivateSelectionPolicy(ctx, session, created.Grant.ID, policy.Policy.ID,
		"source-selection-activate")
	if err != nil || !activation.Activated || activation.State.SelectionGeneration != 2 ||
		activation.PreviousPolicyID != initialSelection.ActivePolicy.ID || activation.State.ActivePolicy.ID != policy.Policy.ID {
		t.Fatalf("ActivateSelectionPolicy() = %+v, %v", activation, err)
	}
	activationReplay, err := coordinator.ActivateSelectionPolicy(ctx, session, created.Grant.ID, policy.Policy.ID,
		"source-selection-activate-replay")
	if err != nil || activationReplay.Activated || activationReplay.State.SelectionGeneration != 2 {
		t.Fatalf("ActivateSelectionPolicy(idempotent) = %+v, %v", activationReplay, err)
	}
	if activity, activityErr := coordinator.GetIntakeActivity(ctx, session); activityErr != nil || activity.State != IntakeActivityDiscovery {
		t.Fatalf("GetIntakeActivity(selection successor pending) = %+v, %v", activity, activityErr)
	}
	var intakeSupersededState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_scans WHERE scan_id=$1::uuid`, supersededScan.ID).Scan(&intakeSupersededState); err != nil || intakeSupersededState != "cancelled" {
		t.Fatalf("superseded intake scan state=%q error=%v, want cancelled", intakeSupersededState, err)
	}
	var supersededPreparations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_preparations WHERE scan_id=$1::uuid`, supersededScan.ID).Scan(&supersededPreparations); err != nil || supersededPreparations != 0 {
		t.Fatalf("partial DAV scan preparations=%d error=%v, want zero", supersededPreparations, err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleOwner, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	if ownerSelection, err := coordinator.GetSelection(ctx, session, created.Grant.ID); err != nil ||
		ownerSelection.SelectionGeneration != 2 || ownerSelection.ActivePolicy.ID != policy.Policy.ID {
		t.Fatalf("GetSelection(as connector owner) = %+v, %v", ownerSelection, err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	created.Grant.Revision++ // activation fences the scheduled reconcile generation and grant revision.
	firstBatch, err := coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || firstBatch.State != "running" || firstBatch.DirectoriesProcessed != 8 || firstBatch.PendingDirectories != 3 {
		t.Fatalf("ReconcileBatch(first checkpoint) = %+v, %v", firstBatch, err)
	}
	scan, err := coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.ID != firstBatch.ID || scan.State != "completed" || scan.DirectoriesProcessed != 11 || scan.ObjectsSeen != 23 || scan.IgnoredSeen != 1 {
		t.Fatalf("ReconcileBatch(first completion) = %+v, %v", scan, err)
	}
	if activity, activityErr := coordinator.GetIntakeActivity(ctx, session); activityErr != nil || activity.State != IntakeActivityInspecting {
		t.Fatalf("GetIntakeActivity(discovery complete) = %+v, %v", activity, activityErr)
	}
	adminIssued, err := identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword,
		"source integration", "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, err := identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	davPreparation, err := coordinator.StartPreparation(ctx, session, created.Grant.ID,
		StartPreparationInput{ScanID: scan.ID}, "source-preparation-dav-privacy")
	if err != nil || davPreparation.Created || davPreparation.Preparation.State != "queued" {
		t.Fatalf("StartPreparation(DAV privacy) = %+v, %v", davPreparation, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, davPreparation.Preparation.ID, 1)
	if _, err := coordinator.GetPreparation(ctx, adminSession, created.Grant.ID, davPreparation.Preparation.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPreparation(cross connector owner) = %v, want ErrNotFound", err)
	}
	if _, err := coordinator.CancelPreparation(ctx, adminSession, created.Grant.ID, davPreparation.Preparation.ID,
		"source-preparation-dav-privacy-cross-cancel"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CancelPreparation(cross connector owner) = %v, want ErrForbidden", err)
	}
	if unchanged, statusErr := coordinator.GetPreparation(ctx, session, created.Grant.ID, davPreparation.Preparation.ID); statusErr != nil || unchanged.State != "queued" {
		t.Fatalf("cross-user cancellation mutated DAV preparation = %+v, %v", unchanged, statusErr)
	}
	if _, err := coordinator.CancelPreparation(ctx, session, created.Grant.ID, davPreparation.Preparation.ID,
		"source-preparation-dav-privacy-owner-cancel"); err != nil {
		t.Fatalf("CancelPreparation(DAV privacy cleanup) = %v", err)
	}
	var firstScanBindingID, firstScanPolicyID, firstScanDigest string
	var firstScanGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT source_binding_id::text, selection_policy_id::text, selection_generation, selection_digest
		FROM carlina.source_scans WHERE scan_id = $1::uuid`, scan.ID).Scan(
		&firstScanBindingID, &firstScanPolicyID, &firstScanGeneration, &firstScanDigest); err != nil ||
		firstScanBindingID != created.Grant.ID || firstScanPolicyID != policy.Policy.ID ||
		firstScanGeneration != 2 || firstScanDigest != policy.Policy.Digest {
		t.Fatalf("source scan selection snapshot = binding=%q policy=%q generation=%d digest=%q error=%v",
			firstScanBindingID, firstScanPolicyID, firstScanGeneration, firstScanDigest, err)
	}
	var discoveredBindingID string
	if err := pool.QueryRow(ctx, `
		SELECT source_binding_id::text
		FROM carlina.source_objects
		WHERE source_grant_id = $1::uuid
		ORDER BY source_object_id
		LIMIT 1`, created.Grant.ID).Scan(&discoveredBindingID); err != nil || discoveredBindingID != created.Grant.ID {
		t.Fatalf("DAV discovered object binding = %q, %v; want %q", discoveredBindingID, err, created.Grant.ID)
	}
	inventoryDefinition := SelectionDefinition{
		Name: "Inventory preview", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/carlina.jxl"},
			{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/Nested"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/Folder*"},
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `^/readme\.txt$`},
		},
	}
	inventoryPreview, err := coordinator.PreviewSelection(ctx, session, created.Grant.ID,
		PreviewSelectionInput{Definition: &inventoryDefinition})
	if err != nil || inventoryPreview.Evaluation.Truncated || inventoryPreview.Evaluation.Evaluated != 13 ||
		inventoryPreview.Evaluation.Included != 1 || inventoryPreview.Evaluation.Excluded != 12 ||
		inventoryPreview.Evaluation.Changed != 12 || inventoryPreview.Evaluation.Hidden != 12 ||
		inventoryPreview.Evaluation.Reactivated != 0 || len(inventoryPreview.InventorySamples) != 13 {
		t.Fatalf("PreviewSelection(inventory) = %+v, %v", inventoryPreview, err)
	}
	type scheduleCall struct {
		result ReconcileScheduleResult
		err    error
	}
	scheduleStart := make(chan struct{})
	scheduleCalls := make(chan scheduleCall, 2)
	for range 2 {
		go func() {
			<-scheduleStart
			result, scheduleErr := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
			scheduleCalls <- scheduleCall{result: result, err: scheduleErr}
		}()
	}
	close(scheduleStart)
	scheduled := ReconcileScheduleResult{}
	for range 2 {
		call := <-scheduleCalls
		if call.err != nil {
			t.Fatalf("concurrent ScheduleReconciliations() error = %v", call.err)
		}
		scheduled.Eligible += call.result.Eligible
		scheduled.Created += call.result.Created
	}
	if scheduled.Eligible != 1 || scheduled.Created != 1 {
		t.Fatalf("concurrent ScheduleReconciliations() total = %+v", scheduled)
	}
	scheduledReplay, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || scheduledReplay.Eligible != 0 || scheduledReplay.Created != 0 {
		t.Fatalf("ScheduleReconciliations(replay) = %+v, %v", scheduledReplay, err)
	}
	scheduledGrants, err := coordinator.ListGrants(ctx, session)
	if err != nil || len(scheduledGrants) != 1 || scheduledGrants[0].ReconcileGeneration != 2 ||
		scheduledGrants[0].ReconcileJobState != string(jobs.StateQueued) ||
		!scheduledGrants[0].NextReconcileAt.After(time.Now()) {
		t.Fatalf("ListGrants(scheduled) = %+v, %v", scheduledGrants, err)
	}
	var priorScheduledJobID string
	if err := pool.QueryRow(ctx, `SELECT reconcile_job_id::text FROM carlina.source_grants WHERE source_grant_id=$1::uuid`, created.Grant.ID).Scan(&priorScheduledJobID); err != nil {
		t.Fatal(err)
	}
	objects, err := coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 2 {
		t.Fatalf("ListObjects(first) = %+v, %v", objects, err)
	}
	firstID := objectIDByExternal(t, objects, "fileid:101")
	original, err := coordinator.OpenOriginal(ctx, session, created.Grant.ID, firstID, OriginalRequest{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	originalBytes, readErr := io.ReadAll(original.Body)
	closeErr := original.Body.Close()
	if readErr != nil || closeErr != nil || original.StatusCode != http.StatusOK || original.ContentLength != 10 ||
		!bytes.Equal(originalBytes, integrationOriginalBytes) {
		t.Fatalf("OpenOriginal(full) = %+v, bytes=%v, read=%v, close=%v", original, originalBytes, readErr, closeErr)
	}
	partial, err := coordinator.OpenOriginal(ctx, session, created.Grant.ID, firstID, OriginalRequest{
		Method: http.MethodGet, Range: "bytes=2-5", IfRange: `"101-v1"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	partialBytes, readErr := io.ReadAll(partial.Body)
	_ = partial.Body.Close()
	if readErr != nil || partial.StatusCode != http.StatusPartialContent || partial.ContentRange != "bytes 2-5/10" ||
		!bytes.Equal(partialBytes, integrationOriginalBytes[2:6]) {
		t.Fatalf("OpenOriginal(range) = %+v, bytes=%v, read=%v", partial, partialBytes, readErr)
	}
	if _, err := coordinator.OpenOriginal(ctx, session, created.Grant.ID, firstID, OriginalRequest{
		Method: http.MethodGet, Range: "bytes=99-",
	}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("OpenOriginal(invalid range) = %v", err)
	}

	davSnapshot := integrationDAVModifiedAt
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects SET modified_at = $2, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, firstID, davSnapshot); err != nil {
		t.Fatal(err)
	}
	materialization, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-integration")
	if err != nil || !materialization.Created || materialization.Requeued ||
		materialization.Materialization.State != "requested" ||
		materialization.Materialization.SourceObjectID != firstID ||
		materialization.Materialization.Bytes != int64(len(integrationOriginalBytes)) ||
		materialization.Materialization.MediaType != "image/jxl" {
		t.Fatalf("RequestMaterialization() = %+v, %v", materialization, err)
	}
	replayMaterialization, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-integration")
	if err != nil || replayMaterialization.Created || replayMaterialization.Requeued ||
		replayMaterialization.Materialization.ID != materialization.Materialization.ID ||
		replayMaterialization.Materialization.JobID != materialization.Materialization.JobID {
		t.Fatalf("RequestMaterialization(replay) = %+v, %v", replayMaterialization, err)
	}
	materializations, err := coordinator.ListMaterializations(ctx, session, created.Grant.ID, firstID, 20)
	if err != nil || len(materializations) != 1 || materializations[0].ID != materialization.Materialization.ID {
		t.Fatalf("ListMaterializations(requested) = %+v, %v", materializations, err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", "source-integration-worker")
	if err != nil || !found || claimed.ID != materialization.Materialization.JobID {
		t.Fatalf("Claim(source materialization) = %+v, %t, %v", claimed, found, err)
	}
	mismatchedDAVSnapshot := davSnapshot.Add(time.Second)
	dav.setMaterializationModifiedAt(&mismatchedDAVSnapshot)
	if _, err := coordinator.OpenMaterialization(ctx, claimed.CurrentLease(), materialization.Materialization.ID); !errors.Is(err, ErrChanged) {
		t.Fatalf("OpenMaterialization(mismatched DAV modified time) = %v, want ErrChanged", err)
	}
	dav.setMaterializationModifiedAt(nil)
	if _, err := coordinator.OpenMaterialization(ctx, claimed.CurrentLease(), materialization.Materialization.ID); !errors.Is(err, ErrChanged) {
		t.Fatalf("OpenMaterialization(missing DAV modified time) = %v, want ErrChanged", err)
	}
	dav.setMaterializationModifiedAt(&davSnapshot)
	materializationOriginal, err := coordinator.OpenMaterialization(ctx, claimed.CurrentLease(),
		materialization.Materialization.ID)
	if err != nil || materializationOriginal.SourceObjectID != firstID ||
		materializationOriginal.BackendKey != derivativeStoreKey {
		t.Fatalf("OpenMaterialization() = %+v, %v", materializationOriginal, err)
	}
	var expectedDAVModifiedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT modified_at FROM carlina.source_objects WHERE source_object_id = $1::uuid`, firstID).
		Scan(&expectedDAVModifiedAt); err != nil || expectedDAVModifiedAt == nil || materializationOriginal.SourceModifiedAt == nil ||
		!materializationOriginal.SourceModifiedAt.Equal(*expectedDAVModifiedAt) || !materializationOriginal.SourceModifiedAt.Equal(davSnapshot) {
		t.Fatalf("DAV materialization source modified snapshot = %v, want %v, error=%v",
			materializationOriginal.SourceModifiedAt, expectedDAVModifiedAt, err)
	}
	cacheStore, err := storage.NewLocalStore(derivativeStoreKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	cacheResult, err := cacheSourceForTest(ctx, catalogRepository, cacheStore, claimed.CurrentLease(), catalog.SourceCacheRequest{
		MaterializationID: materializationOriginal.MaterializationID,
		SourceObjectID:    materializationOriginal.SourceObjectID,
		AssetID:           materializationOriginal.AssetID,
		LibraryID:         materializationOriginal.LibraryID,
		BackendKey:        materializationOriginal.BackendKey,
		ETag:              materializationOriginal.ETag,
		Bytes:             materializationOriginal.Bytes,
		MediaType:         materializationOriginal.MediaType,
		Filename:          materializationOriginal.Name,
		SourceModifiedAt:  materializationOriginal.SourceModifiedAt,
		Publication:       materializationOriginal.Publication,
	}, materializationOriginal.Body)
	expectedDigest := fmt.Sprintf("%x", sha256.Sum256(integrationOriginalBytes))
	if err != nil || cacheResult.AssetID != materialization.Materialization.AssetID ||
		cacheResult.SHA256 != expectedDigest || cacheResult.Bytes != int64(len(integrationOriginalBytes)) {
		t.Fatalf("Cache(source materialization) = %+v, %v", cacheResult, err)
	}
	var cachedDAVModifiedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, cacheResult.RevisionID).
		Scan(&cachedDAVModifiedAt); err != nil || cachedDAVModifiedAt == nil || !cachedDAVModifiedAt.Equal(*expectedDAVModifiedAt) {
		t.Fatalf("DAV revision source modified snapshot = %v, want %v, error=%v", cachedDAVModifiedAt, expectedDAVModifiedAt, err)
	}
	readCache, err := cacheStore.Open(ctx, cacheResult.ObjectKey, 0, cacheResult.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	cachedBytes, readErr := io.ReadAll(readCache.Reader)
	closeErr = readCache.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(cachedBytes, integrationOriginalBytes) {
		t.Fatalf("cached source bytes = %v, read=%v, close=%v", cachedBytes, readErr, closeErr)
	}
	materializations, err = coordinator.ListMaterializations(ctx, session, created.Grant.ID, firstID, 20)
	if err != nil || len(materializations) != 1 || materializations[0].State != "cached" ||
		materializations[0].BlobID != cacheResult.BlobID ||
		materializations[0].RevisionID != cacheResult.RevisionID ||
		materializations[0].InspectionJobID != cacheResult.InspectionJobID ||
		materializations[0].InspectionState != string(jobs.StateQueued) {
		t.Fatalf("ListMaterializations(cached) = %+v, %v", materializations, err)
	}
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 2 {
		t.Fatalf("ListObjects(with materialization) = %+v, %v", objects, err)
	}
	materializedObject := objects[0]
	if materializedObject.ID != firstID {
		for _, object := range objects {
			if object.ID == firstID {
				materializedObject = object
				break
			}
		}
	}
	if materializedObject.Materialization == nil || materializedObject.Materialization.State != "cached" ||
		materializedObject.Materialization.RevisionID != cacheResult.RevisionID ||
		materializedObject.Materialization.InspectionState != string(jobs.StateQueued) {
		t.Fatalf("source object materialization summary = %+v", materializedObject.Materialization)
	}
	completedSourceJob, err := jobRepository.Get(ctx, claimed.ID)
	if err != nil || completedSourceJob.State != jobs.StateSucceeded {
		t.Fatalf("completed source job = %+v, %v", completedSourceJob, err)
	}
	inspectionJob, err := jobRepository.Get(ctx, cacheResult.InspectionJobID)
	if err != nil || inspectionJob.State != jobs.StateQueued || inspectionJob.Kind != "media.inspect" {
		t.Fatalf("source inspection job = %+v, %v", inspectionJob, err)
	}
	var blobPurpose, revisionState, currentRevisionID string
	if err := pool.QueryRow(ctx, `
		SELECT b.purpose, r.state, a.current_revision_id::text
		FROM carlina.blobs AS b
		JOIN carlina.asset_revisions AS r ON r.blob_id = b.blob_id
		JOIN carlina.assets AS a ON a.asset_id = r.asset_id
		WHERE b.blob_id = $1::uuid AND r.revision_id = $2::uuid`,
		cacheResult.BlobID, cacheResult.RevisionID).Scan(&blobPurpose, &revisionState, &currentRevisionID); err != nil ||
		blobPurpose != "cache" || revisionState != "pending_metadata" || currentRevisionID != cacheResult.RevisionID {
		t.Fatalf("materialized catalog state = purpose=%q revision=%q current=%q error=%v",
			blobPurpose, revisionState, currentRevisionID, err)
	}

	assertDAVAccessLossAndRecovery(t, ctx, pool, coordinator, session, dav, created.Grant.ID, firstID, cacheResult.AssetID)

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"101-terminal-test"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, firstID); err != nil {
		t.Fatal(err)
	}
	terminalRequest, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-integration")
	if err != nil || !terminalRequest.Created || terminalRequest.Materialization.AssetID != cacheResult.AssetID ||
		terminalRequest.Materialization.ID == materialization.Materialization.ID {
		t.Fatalf("RequestMaterialization(new version) = %+v, %v", terminalRequest, err)
	}
	terminalJob, found, err := jobRepository.Claim(ctx, "source", "source-integration-worker")
	if err != nil || !found || terminalJob.ID != terminalRequest.Materialization.JobID {
		t.Fatalf("Claim(terminal source materialization) = %+v, %t, %v", terminalJob, found, err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleViewer, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.OpenMaterialization(ctx, terminalJob.CurrentLease(),
		terminalRequest.Materialization.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenMaterialization(after viewer downgrade) = %v", err)
	}
	if _, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-integration"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RequestMaterialization(as viewer) = %v", err)
	}
	if _, err := coordinator.GetSelection(ctx, session, created.Grant.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("GetSelection(as viewer) = %v", err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, contributor.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse,
	}, "source-integration"); err != nil {
		t.Fatal(err)
	}
	failedJob, err := coordinator.FailMaterialization(ctx, terminalJob.CurrentLease(), jobs.Failure{
		Code: "source.test_terminal", Message: "integration terminal failure", Retryable: false,
	})
	if err != nil || failedJob.State != jobs.StateDead {
		t.Fatalf("FailMaterialization(terminal) = %+v, %v", failedJob, err)
	}
	requeued, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-integration")
	if err != nil || requeued.Created || !requeued.Requeued ||
		requeued.Materialization.ID != terminalRequest.Materialization.ID ||
		requeued.Materialization.JobID == terminalRequest.Materialization.JobID ||
		requeued.Materialization.RequestRevision != 2 || requeued.Materialization.State != "requested" {
		t.Fatalf("RequestMaterialization(requeue) = %+v, %v", requeued, err)
	}
	requeuedJob, found, err := jobRepository.Claim(ctx, "source", "source-integration-worker")
	if err != nil || !found || requeuedJob.ID != requeued.Materialization.JobID {
		t.Fatalf("Claim(requeued source materialization) = %+v, %t, %v", requeuedJob, found, err)
	}
	failedJob, err = coordinator.FailMaterialization(ctx, requeuedJob.CurrentLease(), jobs.Failure{
		Code: "source.test_terminal", Message: "integration terminal failure", Retryable: false,
	})
	if err != nil || failedJob.State != jobs.StateDead {
		t.Fatalf("FailMaterialization(requeued) = %+v, %v", failedJob, err)
	}
	materializations, err = coordinator.ListMaterializations(ctx, session, created.Grant.ID, firstID, 20)
	if err != nil || len(materializations) != 2 || materializations[0].State != "failed" ||
		materializations[0].RequestRevision != 2 || materializations[1].State != "cached" {
		t.Fatalf("ListMaterializations(after retry) = %+v, %v", materializations, err)
	}

	priorScheduledJob, err := jobRepository.Get(ctx, priorScheduledJobID)
	if err != nil || priorScheduledJob.State != jobs.StateCancelled || priorScheduledJob.CancelRequestedAt == nil {
		t.Fatalf("prior queued reconciliation after real denial = state=%s, error=%v", priorScheduledJob.State, err)
	}
	freshSchedule, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || freshSchedule.Eligible != 1 || freshSchedule.Created != 1 {
		t.Fatalf("ScheduleReconciliations(after denial recovery) = %+v, %v", freshSchedule, err)
	}
	freshScheduledGrants, err := coordinator.ListGrants(ctx, session)
	if err != nil || len(freshScheduledGrants) != 1 || freshScheduledGrants[0].ID != created.Grant.ID || freshScheduledGrants[0].ReconcileJobState != string(jobs.StateQueued) {
		t.Fatalf("ListGrants(fresh scheduled) = %+v, %v", freshScheduledGrants, err)
	}
	freshScheduledRevision := freshScheduledGrants[0].Revision
	freshScheduledGeneration := freshScheduledGrants[0].ReconcileGeneration
	reconcileJob, found, err := jobRepository.Claim(ctx, "source", "source-reconcile-integration-worker")
	if err != nil || !found || reconcileJob.Kind != "source.reconcile" {
		t.Fatalf("Claim(scheduled reconciliation) = %+v, %t, %v", reconcileJob, found, err)
	}
	var reconcileTarget ScheduledReconcile
	if err := json.Unmarshal(reconcileJob.Payload, &reconcileTarget); err != nil ||
		reconcileTarget.SourceBindingID != created.Grant.ID || reconcileTarget.AuthorityRevision != freshScheduledRevision ||
		reconcileTarget.GrantID != "" || reconcileTarget.GrantRevision != 0 ||
		reconcileTarget.Generation != freshScheduledGeneration || reconcileTarget.IntervalSeconds != 900 {
		t.Fatalf("scheduled reconciliation target = %+v, %v", reconcileTarget, err)
	}
	scheduledFirst, err := coordinator.ReconcileScheduledBatch(ctx, reconcileJob.CurrentLease(), reconcileTarget)
	if err != nil || scheduledFirst.State != "running" || scheduledFirst.DirectoriesProcessed != 8 {
		t.Fatalf("ReconcileScheduledBatch(first) = %+v, %v", scheduledFirst, err)
	}
	if _, err := jobRepository.RequestCancellation(ctx, reconcileJob.ID); err != nil {
		t.Fatal(err)
	}
	if cancelled, err := jobRepository.AcknowledgeCancellation(ctx, reconcileJob.CurrentLease()); err != nil ||
		cancelled.State != jobs.StateCancelled {
		t.Fatalf("AcknowledgeCancellation(scheduled reconciliation) = %+v, %v", cancelled, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_reconcile_at = clock_timestamp() - interval '1 minute'
		WHERE source_binding_id = $1::uuid`, created.Grant.ID); err != nil {
		t.Fatal(err)
	}
	recoverySchedule, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || recoverySchedule.Eligible != 1 || recoverySchedule.Created != 1 {
		t.Fatalf("ScheduleReconciliations(after cancellation) = %+v, %v", recoverySchedule, err)
	}
	recoveryJob, found, err := jobRepository.Claim(ctx, "source", "source-reconcile-recovery-worker")
	if err != nil || !found || recoveryJob.Kind != "source.reconcile" {
		t.Fatalf("Claim(recovery reconciliation) = %+v, %t, %v", recoveryJob, found, err)
	}
	var recoveryTarget ScheduledReconcile
	if err := json.Unmarshal(recoveryJob.Payload, &recoveryTarget); err != nil ||
		recoveryTarget.SourceBindingID != created.Grant.ID || recoveryTarget.AuthorityRevision != freshScheduledRevision ||
		recoveryTarget.GrantID != "" || recoveryTarget.GrantRevision != 0 || recoveryTarget.Generation != freshScheduledGeneration+1 {
		t.Fatalf("recovery reconciliation target = %+v, %v", recoveryTarget, err)
	}
	scheduledComplete, err := coordinator.ReconcileScheduledBatch(ctx, recoveryJob.CurrentLease(), recoveryTarget)
	if err != nil || scheduledComplete.State != "completed" || scheduledComplete.DirectoriesProcessed != 11 {
		t.Fatalf("ReconcileScheduledBatch(recovery) = %+v, %v", scheduledComplete, err)
	}
	if scheduledComplete.ID != scheduledFirst.ID {
		t.Fatalf("recovery reconciliation started scan %q, want resumed scan %q", scheduledComplete.ID, scheduledFirst.ID)
	}
	scheduledObserved, err := coordinator.ReconcileScheduledBatch(ctx, recoveryJob.CurrentLease(), recoveryTarget)
	if err != nil || scheduledObserved.ID != scheduledComplete.ID || scheduledObserved.State != "completed" {
		t.Fatalf("ReconcileScheduledBatch(replay) = %+v, %v", scheduledObserved, err)
	}
	if _, err := jobRepository.Complete(ctx, recoveryJob.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	var scheduledScanJobID, scheduledActorID string
	var scheduledActorSessionMissing bool
	var nextReconcileAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT scan.reconcile_job_id::text, audit.actor_user_id::text,
			audit.actor_session_id IS NULL, source_grant.next_reconcile_at
		FROM carlina.source_scans AS scan
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = scan.source_grant_id
		JOIN carlina.audit_events AS audit
		  ON audit.subject_type = 'source_scan' AND audit.subject_id = scan.scan_id::text
		WHERE scan.scan_id = $1::uuid AND audit.event_type = 'source.scan_completed'`,
		scheduledComplete.ID).Scan(&scheduledScanJobID, &scheduledActorID,
		&scheduledActorSessionMissing, &nextReconcileAt); err != nil ||
		scheduledScanJobID != recoveryJob.ID || scheduledActorID != contributor.ID ||
		!scheduledActorSessionMissing || !nextReconcileAt.After(time.Now()) {
		t.Fatalf("scheduled scan fence = job=%q actor=%q session_missing=%t next=%s error=%v",
			scheduledScanJobID, scheduledActorID, scheduledActorSessionMissing, nextReconcileAt, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, session, created.Grant.ID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"101-selection-running"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, firstID); err != nil {
		t.Fatal(err)
	}
	runningMaterialization, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-selection-running")
	if err != nil || !runningMaterialization.Created || runningMaterialization.Materialization.State != "requested" {
		t.Fatalf("RequestMaterialization(selection-running fence) = %+v, %v", runningMaterialization, err)
	}
	runningJob, found, err := jobRepository.Claim(ctx, "source", "source-selection-running-worker")
	if err != nil || !found || runningJob.ID != runningMaterialization.Materialization.JobID ||
		runningJob.State != jobs.StateRunning {
		t.Fatalf("Claim(selection-running materialization) = %+v, %t, %v", runningJob, found, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"101-selection-queued"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, firstID); err != nil {
		t.Fatal(err)
	}
	queuedMaterialization, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-selection-queued")
	if err != nil || !queuedMaterialization.Created || queuedMaterialization.Materialization.State != "requested" {
		t.Fatalf("RequestMaterialization(selection-queued fence) = %+v, %v", queuedMaterialization, err)
	}
	fencePolicy, err := coordinator.CreateSelectionPolicy(ctx, session, created.Grant.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{
			Name: "Selection fence", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/not-present"}},
		}}, "source-selection-fence")
	if err != nil || !fencePolicy.Created {
		t.Fatalf("CreateSelectionPolicy(selection fence) = %+v, %v", fencePolicy, err)
	}
	fenceActivation, err := coordinator.ActivateSelectionPolicy(ctx, session, created.Grant.ID, fencePolicy.Policy.ID,
		"source-selection-fence")
	if err != nil || !fenceActivation.Activated || fenceActivation.State.SelectionGeneration != 3 {
		t.Fatalf("ActivateSelectionPolicy(selection fence) = %+v, %v", fenceActivation, err)
	}
	runningAfterActivation, err := jobRepository.Get(ctx, runningJob.ID)
	if err != nil || runningAfterActivation.State != jobs.StateRunning || runningAfterActivation.CancelRequestedAt == nil {
		t.Fatalf("running materialization after selection activation = %+v, %v", runningAfterActivation, err)
	}
	queuedAfterActivation, err := jobRepository.Get(ctx, queuedMaterialization.Materialization.JobID)
	if err != nil || queuedAfterActivation.State != jobs.StateCancelled || queuedAfterActivation.CancelRequestedAt == nil {
		t.Fatalf("queued materialization after selection activation = %+v, %v", queuedAfterActivation, err)
	}
	var queuedState, queuedFailureCode, runningState string
	if err := pool.QueryRow(ctx, `
		SELECT state, COALESCE(failure_code, '')
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid`, queuedMaterialization.Materialization.ID).Scan(
		&queuedState, &queuedFailureCode); err != nil || queuedState != "failed" || queuedFailureCode != "source.cancelled" {
		t.Fatalf("queued materialization terminal state = state=%q failure=%q error=%v",
			queuedState, queuedFailureCode, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT state FROM carlina.source_materializations WHERE materialization_id = $1::uuid`,
		runningMaterialization.Materialization.ID).Scan(&runningState); err != nil || runningState != "requested" {
		t.Fatalf("running materialization before worker acknowledgement = state=%q error=%v", runningState, err)
	}
	var activationDue bool
	if err := pool.QueryRow(ctx, `
		SELECT next_reconcile_at <= clock_timestamp()
		FROM carlina.source_grants WHERE source_grant_id = $1::uuid`, created.Grant.ID).Scan(&activationDue); err != nil || !activationDue {
		t.Fatalf("selection activation did not make reconciliation immediately due: due=%t error=%v", activationDue, err)
	}
	replacementSchedule, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || replacementSchedule.Eligible != 1 || replacementSchedule.Created != 1 {
		t.Fatalf("ScheduleReconciliations(after selection activation) = %+v, %v", replacementSchedule, err)
	}
	var replacementJobID string
	if err := pool.QueryRow(ctx, `
		SELECT reconcile_job_id::text FROM carlina.source_grants WHERE source_grant_id = $1::uuid`,
		created.Grant.ID).Scan(&replacementJobID); err != nil {
		t.Fatal(err)
	}
	replacementJob, err := jobRepository.Get(ctx, replacementJobID)
	if err != nil || replacementJob.Kind != "source.reconcile" || replacementJob.State != jobs.StateQueued {
		t.Fatalf("replacement reconciliation after selection activation = %+v, %v", replacementJob, err)
	}
	if cancelled, err := jobRepository.RequestCancellation(ctx, replacementJob.ID); err != nil || cancelled.State != jobs.StateCancelled {
		t.Fatalf("RequestCancellation(replacement reconciliation) = %+v, %v", cancelled, err)
	}
	if failed, err := coordinator.FailMaterialization(ctx, runningJob.CurrentLease(), jobs.Failure{
		Code: "source.cancelled", Message: "selection activation cancelled source target", Retryable: false,
	}); err != nil || failed.State != jobs.StateCancelled {
		t.Fatalf("FailMaterialization(selection-running fence) = %+v, %v", failed, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT state, COALESCE(failure_code, '')
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid`, runningMaterialization.Materialization.ID).Scan(
		&runningState, &queuedFailureCode); err != nil || runningState != "failed" || queuedFailureCode != "source.cancelled" {
		t.Fatalf("running materialization terminal state = state=%q failure=%q error=%v",
			runningState, queuedFailureCode, err)
	}
	retriedAfterActivation, err := coordinator.RequestMaterialization(ctx, session, created.Grant.ID, firstID,
		"source-selection-retry-after-activation")
	if err != nil || retriedAfterActivation.Created || !retriedAfterActivation.Requeued ||
		retriedAfterActivation.Materialization.ID != queuedMaterialization.Materialization.ID ||
		retriedAfterActivation.Materialization.RequestRevision != queuedMaterialization.Materialization.RequestRevision+1 {
		t.Fatalf("RequestMaterialization(after selection activation) = %+v, %v", retriedAfterActivation, err)
	}
	retriedJob, found, err := jobRepository.Claim(ctx, "source", "source-selection-retry-worker")
	if err != nil || !found || retriedJob.ID != retriedAfterActivation.Materialization.JobID ||
		retriedJob.CancelRequestedAt != nil {
		t.Fatalf("Claim(selection-retried materialization) = %+v, %t, %v", retriedJob, found, err)
	}
	if target, err := repository.loadMaterializationTarget(ctx, retriedJob.CurrentLease(),
		retriedAfterActivation.Materialization.ID); err != nil || target.MaterializationID != retriedAfterActivation.Materialization.ID {
		t.Fatalf("loadMaterializationTarget(after selection retry) = %+v, %v", target, err)
	}
	var retryBindingID, retryPolicyID, retryDigest string
	var retryGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT source_binding_id::text, selection_policy_id::text, selection_generation, selection_digest
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid`, retriedAfterActivation.Materialization.ID).Scan(
		&retryBindingID, &retryPolicyID, &retryGeneration, &retryDigest); err != nil ||
		retryBindingID != created.Grant.ID || retryPolicyID != fencePolicy.Policy.ID ||
		retryGeneration != fenceActivation.State.SelectionGeneration || retryDigest != fencePolicy.Policy.Digest {
		t.Fatalf("retried materialization selection snapshot = binding=%q policy=%q generation=%d digest=%q error=%v",
			retryBindingID, retryPolicyID, retryGeneration, retryDigest, err)
	}
	if cancelled, err := coordinator.FailMaterialization(ctx, retriedJob.CurrentLease(), jobs.Failure{
		Code: "source.cancelled", Message: "explicit source materialization cancellation", Retryable: false,
	}); err != nil || cancelled.State != jobs.StateCancelled {
		t.Fatalf("FailMaterialization(explicit cancellation) = %+v, %v", cancelled, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT state, COALESCE(failure_code, '')
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid`, retriedAfterActivation.Materialization.ID).Scan(
		&runningState, &queuedFailureCode); err != nil || runningState != "failed" || queuedFailureCode != "source.cancelled" {
		t.Fatalf("explicitly cancelled materialization terminal state = state=%q failure=%q error=%v",
			runningState, queuedFailureCode, err)
	}

	dav.setGeneration(2)
	scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch(second) = %+v, %v", scan, err)
	}
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 1 || objects[0].Path != "/Photos/renamed.jxl" || objects[0].ID != firstID {
		t.Fatalf("ListObjects(after move/removal) = %+v, %v", objects, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, session, created.Grant.ID)
	dav.setGeneration(5)
	if _, err := coordinator.OpenOriginal(ctx, session, created.Grant.ID, firstID,
		OriginalRequest{Method: http.MethodGet}); !errors.Is(err, ErrChanged) {
		t.Fatalf("OpenOriginal(changed ETag) = %v", err)
	}
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 0 {
		t.Fatalf("stale original remained visible = %+v, %v", objects, err)
	}
	dav.setGeneration(2)
	scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch(after changed original) = %+v, %v", scan, err)
	}
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 1 || objects[0].ID != firstID {
		t.Fatalf("changed original recovery = %+v, %v", objects, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, session, created.Grant.ID)
	var supersededCredentialID string
	if err := pool.QueryRow(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'superseded', revoked_at = clock_timestamp()
		WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'
		RETURNING credential_id::text`,
		created.Grant.ConnectorAccountID).Scan(&supersededCredentialID); err != nil {
		t.Fatal(err)
	}
	if objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100); err != nil || len(objects) != 0 {
		t.Fatalf("ListObjects(after credential revocation) = %+v, %v", objects, err)
	}
	if _, err := coordinator.ListMaterializations(ctx, session, created.Grant.ID, firstID, 20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListMaterializations(after credential revocation) = %v", err)
	}
	replacementPurpose, err := credentialpurpose.NextcloudConnector(created.Grant.ConnectorAccountID)
	if err != nil {
		t.Fatal(err)
	}
	replacementPassword := []byte("source integration replacement app password")
	replacementEnvelope, err := keyring.Seal(replacementPurpose, replacementPassword)
	clearBytes(replacementPassword)
	if err != nil {
		t.Fatal(err)
	}
	defer replacementEnvelope.Wipe()
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials
			(connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version, state)
		VALUES ($1::uuid, 'app_password', $2, $3, $4, 1, 'active')`,
		created.Grant.ConnectorAccountID, replacementEnvelope.KeyID, replacementEnvelope.Nonce,
		replacementEnvelope.Ciphertext); err != nil {
		t.Fatal(err)
	}
	var supersededState string
	if err := pool.QueryRow(ctx, `
		SELECT state FROM carlina.connector_credentials WHERE credential_id = $1::uuid`,
		supersededCredentialID).Scan(&supersededState); err != nil || supersededState != "superseded" {
		t.Fatalf("superseded source credential state = %q, error=%v", supersededState, err)
	}
	staleObjectTarget, err := repository.resolveOriginal(ctx, session, created.Grant.ID, firstID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET path = '/Photos/concurrent.jxl', name = 'concurrent.jxl', etag = '"101-v2"', updated_at = now()
		WHERE source_object_id = $1::uuid`, firstID); err != nil {
		t.Fatal(err)
	}
	if err := repository.invalidateOriginal(ctx, staleObjectTarget, false, testDAVBinding{}); err != nil {
		t.Fatal(err)
	}
	var concurrentObjectState, concurrentObjectETag string
	if err := pool.QueryRow(ctx, `
		SELECT state, etag FROM carlina.source_objects WHERE source_object_id = $1::uuid`, firstID).Scan(
		&concurrentObjectState, &concurrentObjectETag); err != nil || concurrentObjectState != "active" ||
		concurrentObjectETag != `"101-v2"` {
		t.Fatalf("stale object invalidation overwrote concurrent scan: state=%q etag=%q error=%v",
			concurrentObjectState, concurrentObjectETag, err)
	}
	credential, err := identities.LoadNextcloudCredential(ctx, session, created.Grant.ConnectorAccountID)
	if err != nil {
		t.Fatal(err)
	}
	staleObjectTarget.ConnectorUpdatedAt = credential.Account.UpdatedAt
	clearBytes(credential.AppPassword)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_accounts SET updated_at = updated_at + interval '1 millisecond'
		WHERE connector_account_id = $1::uuid`, created.Grant.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if err := repository.invalidateOriginal(ctx, staleObjectTarget, true, testDAVBinding{}); err != nil {
		t.Fatal(err)
	}
	var concurrentConnectorState string
	if err := pool.QueryRow(ctx, `
		SELECT state FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid`,
		created.Grant.ConnectorAccountID).Scan(&concurrentConnectorState); err != nil || concurrentConnectorState != "active" {
		t.Fatalf("stale connector invalidation overwrote concurrent reauthorization: state=%q error=%v",
			concurrentConnectorState, err)
	}
	dav.setGeneration(2)
	if scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration"); err != nil ||
		scan.State != "completed" {
		t.Fatalf("ReconcileBatch(after concurrent invalidation) = %+v, %v", scan, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, session, created.Grant.ID)
	exerciseLocalActorProvenance(t, ctx, pool, identities, repository, jobRepository, admin, adminPassword, libraryID, suffix)
	dav.setGeneration(4)
	largeStarted := time.Now()
	scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.State != "completed" || scan.ObjectsSeen != 10001 {
		t.Fatalf("ReconcileBatch(10k flat directory) = %+v, %v", scan, err)
	}
	var frontierPolicyID string
	if err := pool.QueryRow(ctx, `SELECT active_policy_id::text FROM carlina.source_bindings
		WHERE source_binding_id=$1::uuid`, created.Grant.ID).Scan(&frontierPolicyID); err != nil {
		t.Fatal(err)
	}
	assertPreparationFrontierGenericPlan(t, ctx, pool, scan.ID, created.Grant.ID, frontierPolicyID)
	// The completed scan now schedules preparation automatically. Keep this
	// lifecycle fixture focused on the 10k selection activation below by
	// cancelling that queued preparation explicitly before changing policy.
	cancelLatestPreparation(t, ctx, coordinator, session, created.Grant.ID)
	var largeActive int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_grant_id = $1::uuid AND state = 'active' AND is_collection = false`,
		created.Grant.ID).Scan(&largeActive); err != nil || largeActive != 10000 {
		t.Fatalf("10k active source objects = %d, %v", largeActive, err)
	}
	if command, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET state = 'missing', missing_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid AND path = '/Photos' AND is_collection AND state = 'active'`,
		created.Grant.ID); err != nil || command.RowsAffected() != 1 {
		t.Fatalf("make 10k selection activation inventory exact = rows=%d error=%v", command.RowsAffected(), err)
	}
	if limits := CurrentSelectionLimits(); limits.MaxActivationBatchObjects != 500 || !limits.AsyncActivation || limits.MaxPreviewObjects != 10000 {
		t.Fatalf("CurrentSelectionLimits() = %+v, want resumable 500-object activation and 10000-object preview", limits)
	}
	tenKSelectionPolicy, err := coordinator.CreateSelectionPolicy(ctx, session, created.Grant.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{
			Name: "10k selection activation", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/activation-boundary"}},
		}}, "source-selection-10k-activation")
	if err != nil || !tenKSelectionPolicy.Created {
		t.Fatalf("CreateSelectionPolicy(10k selection activation) = %+v, %v", tenKSelectionPolicy, err)
	}
	assertSelectionActivationLatePageRollback(t, ctx, pool, coordinator, session, created.Grant.ID, tenKSelectionPolicy.Policy.ID)
	tenKSelectionActivation, err := coordinator.ActivateSelectionPolicy(ctx, session, created.Grant.ID, tenKSelectionPolicy.Policy.ID,
		"source-selection-10k-activation")
	if err != nil {
		t.Fatalf("queue 10k selection activation: %v", err)
	}
	tenKSelectionActivation = driveSelectionActivationWork(t, ctx, pool, coordinator, session, created.Grant.ID, tenKSelectionActivation)
	if !tenKSelectionActivation.Activated || tenKSelectionActivation.Evaluation.Evaluated != 10000 {
		t.Fatalf("ActivateSelectionPolicy(10k selection activation) = %+v, %v", tenKSelectionActivation, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, state, seen_scan_id
		) VALUES ($1::uuid, $1::uuid, $2::uuid, $3::uuid, 'activation-overflow', 'path',
			'/Photos/activation-overflow.jxl', 'activation-overflow.jxl', false, 'active', $4::uuid)
	`, created.Grant.ID, created.Grant.ConnectorAccountID, libraryID, scan.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("10,000-image reconciliation, selection activation and late-page rollback completed in %s", time.Since(largeStarted))
	var activeImagesBeforeAuthorizationLoss int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects
		WHERE source_grant_id=$1::uuid AND state='active' AND is_collection=false`, created.Grant.ID).
		Scan(&activeImagesBeforeAuthorizationLoss); err != nil || activeImagesBeforeAuthorizationLoss != 10001 {
		t.Fatalf("combined contention cohort = %d active images, want 10001, error=%v", activeImagesBeforeAuthorizationLoss, err)
	}
	dav.setGeneration(3)
	invalidationErr := requireDAVDenialUnderObjectLock(t, ctx, pool, firstID, func() error {
		_, err := coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
		return err
	})
	if !errors.Is(invalidationErr, ErrRemote) {
		diagnoseSourceInvalidation(t, pool, created.Grant.ID)
		t.Fatalf("unauthorized ReconcileBatch() = %v", invalidationErr)
	}
	assertDAVGrantState(t, ctx, pool, created.Grant.ID, "inaccessible")
	var connectorState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid`, connector.ID).Scan(&connectorState); err != nil || connectorState != "reauthorization_required" {
		t.Fatalf("connector after DAV authorization loss = %q, %v", connectorState, err)
	}
	var activeAfterAuthorizationLoss int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects WHERE source_grant_id=$1::uuid AND state='active' AND is_collection=false`, created.Grant.ID).Scan(&activeAfterAuthorizationLoss); err != nil || activeAfterAuthorizationLoss != activeImagesBeforeAuthorizationLoss {
		t.Fatalf("inventory after denial = %d, want %d, error=%v", activeAfterAuthorizationLoss, activeImagesBeforeAuthorizationLoss, err)
	}

	adminIssued, err = identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword,
		"source integration", "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, err = identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	adminGrants, err := coordinator.ListGrants(ctx, adminSession)
	if err != nil || len(adminGrants) != 0 {
		t.Fatalf("admin connector isolation grants = %+v, %v", adminGrants, err)
	}
	if _, err := coordinator.ListMaterializations(ctx, adminSession, created.Grant.ID, firstID, 20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user ListMaterializations() = %v", err)
	}
	if err := identities.RevokeMembership(ctx, admin.ID, libraryID, contributor.ID, "source-integration"); err != nil {
		t.Fatal(err)
	}
	assertDAVGrantState(t, ctx, pool, created.Grant.ID, "revoked")
	if _, err := coordinator.ListMaterializations(ctx, session, created.Grant.ID, firstID, 20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListMaterializations(after membership revocation) = %v", err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration"); !errors.Is(err, ErrForbidden) && !errors.Is(err, ErrConflict) {
		t.Fatalf("scan after membership revocation = %v", err)
	}
	var activeObjects int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_grant_id = $1::uuid AND state = 'active'`, created.Grant.ID).Scan(&activeObjects); err != nil {
		t.Fatal(err)
	}
	if activeObjects != 0 {
		t.Fatalf("active objects after membership revocation = %d", activeObjects)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_reconcile_at = clock_timestamp() - interval '1 minute'
		WHERE source_binding_id = $1::uuid`, created.Grant.ID); err != nil {
		t.Fatal(err)
	}
	afterRevocation, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || afterRevocation.Eligible != 0 || afterRevocation.Created != 0 {
		t.Fatalf("ScheduleReconciliations(after membership revocation) = %+v, %v", afterRevocation, err)
	}
	exerciseLocalSourceLifecycle(t, ctx, pool, identities, repository, jobRepository, admin, adminPassword, session, libraryID, suffix)
}

func exerciseDAVRevocationCancellation(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	coordinator *Coordinator, session identity.Session, connectorID, originalStoreID, derivativeStoreID,
	mainBindingID, suffix string,
) {
	t.Helper()
	var libraryID string
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"source.revoke."+suffix, "DAV revocation integration", originalStoreID, derivativeStoreID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, libraryID, session.User.ID); err != nil {
		t.Fatal(err)
	}
	revoked, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connectorID, LibraryID: libraryID, RootPath: "/Revocation",
	}, "source-dav-revoke-create")
	if err != nil || !revoked.Created {
		t.Fatalf("CreateGrant(DAV revocation) = %+v, %v", revoked, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET next_reconcile_at = CASE WHEN source_binding_id = $1::uuid
			THEN clock_timestamp() + interval '1 hour' ELSE clock_timestamp() - interval '1 minute' END
		WHERE source_binding_id IN ($1::uuid, $2::uuid)
	`, mainBindingID, revoked.Grant.ID); err != nil {
		t.Fatal(err)
	}
	scheduled, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10)
	if err != nil || scheduled.Eligible != 1 || scheduled.Created != 1 {
		t.Fatalf("ScheduleReconciliations(DAV revocation) = %+v, %v", scheduled, err)
	}
	var reconcileJobID, reconcileJobState string
	if err := pool.QueryRow(ctx, `
		SELECT binding.reconcile_job_id::text, job.state
		FROM carlina.source_bindings AS binding
		JOIN carlina.jobs AS job ON job.job_id = binding.reconcile_job_id
		WHERE binding.source_binding_id = $1::uuid
	`, revoked.Grant.ID).Scan(&reconcileJobID, &reconcileJobState); err != nil ||
		reconcileJobState != string(jobs.StateQueued) {
		t.Fatalf("queued DAV revocation job id=%q state=%q error=%v", reconcileJobID, reconcileJobState, err)
	}
	cacheOrder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cacheOrder.Rollback(ctx) //nolint:errcheck
	var lockedBindingID string
	if err := cacheOrder.QueryRow(ctx, `
		SELECT source_binding_id::text FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid FOR UPDATE
	`, revoked.Grant.ID).Scan(&lockedBindingID); err != nil || lockedBindingID != revoked.Grant.ID {
		t.Fatalf("lock DAV binding in cache order = %q, %v", lockedBindingID, err)
	}
	revocationDone := make(chan error, 1)
	go func() {
		revocationDone <- coordinator.RevokeGrant(ctx, session, revoked.Grant.ID, "source-dav-revoke")
	}()
	waitingOnBinding := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case revokeErr := <-revocationDone:
			t.Fatalf("DAV revocation returned before binding barrier released: %v", revokeErr)
		default:
		}
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
			)
		`).Scan(&waitingOnBinding); err != nil {
			t.Fatal(err)
		}
		if waitingOnBinding {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waitingOnBinding {
		t.Fatal("DAV revocation did not wait on the binding-first lock barrier")
	}
	if _, err := cacheOrder.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	var lockedGrantID string
	if err := cacheOrder.QueryRow(ctx, `
		SELECT source_grant_id::text FROM carlina.source_grants
		WHERE source_grant_id = $1::uuid FOR UPDATE
	`, revoked.Grant.ID).Scan(&lockedGrantID); err != nil || lockedGrantID != revoked.Grant.ID {
		t.Fatalf("lock DAV grant after binding = %q, %v", lockedGrantID, err)
	}
	if err := cacheOrder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-revocationDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DAV revocation did not complete after the binding barrier was released")
	}
	var grantState, bindingState, cancelledJobState string
	var cancellationRequested *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT source_grant.state, binding.state, job.state, job.cancel_requested_at
		FROM carlina.source_grants AS source_grant
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_grant.source_grant_id
		JOIN carlina.jobs AS job ON job.job_id = $2::uuid
		WHERE source_grant.source_grant_id = $1::uuid
	`, revoked.Grant.ID, reconcileJobID).Scan(
		&grantState, &bindingState, &cancelledJobState, &cancellationRequested,
	); err != nil || grantState != "revoked" || bindingState != "revoked" ||
		cancelledJobState != string(jobs.StateCancelled) || cancellationRequested == nil {
		t.Fatalf("DAV revoke fence grant=%s binding=%s job=%s cancelled=%v error=%v",
			grantState, bindingState, cancelledJobState, cancellationRequested, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_reconcile_at = clock_timestamp()
		WHERE source_binding_id = $1::uuid
	`, mainBindingID); err != nil {
		t.Fatal(err)
	}
}

func exerciseLocalActorProvenance(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	identities *identity.Repository, repository *Repository, jobRepository *jobs.Repository,
	admin identity.User, adminPassword []byte, libraryID, suffix string,
) {
	t.Helper()
	operatorPassword := []byte("source local operator password")
	defer clearBytes(operatorPassword)
	operator, err := identities.CreateLocalUser(ctx, admin.ID, identity.CreateLocalUserInput{
		Username: "source.operator." + suffix, DisplayName: "Source Local Operator", Password: operatorPassword,
	}, "source-local-operator-create")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, operator.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleContributor, LocationPrecision: places.PrecisionExact,
	}, "source-local-operator-membership"); err != nil {
		t.Fatal(err)
	}
	adminIssued, err := identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword,
		"source local operator admin", "source-local-operator-admin")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, err := identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	operatorIssued, err := identities.AuthenticateLocal(ctx, "source.operator."+suffix, operatorPassword,
		"source local operator", "source-local-operator-authenticate")
	if err != nil {
		t.Fatal(err)
	}
	operatorSession, err := identities.ResolveSession(ctx, operatorIssued.Token)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "operator.jpg"), localIntegrationOriginalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{
		ID: "operator", Label: "Operator test root", HostPath: root,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, OriginalMaxBytes: 1 << 20, LocalOriginalSpoolDirectory: spool,
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := coordinator.CreateLocalBinding(ctx, adminSession,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "operator", RootPath: "/"},
		"source-local-operator-binding")
	if err != nil || !created.Created {
		t.Fatalf("CreateLocalBinding(operator provenance) = %+v, %v", created, err)
	}
	scan, err := coordinator.ReconcileBatch(ctx, operatorSession, created.Binding.ID, "source-local-operator-manual")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch(operator manual) = %+v, %v", scan, err)
	}
	preparation, err := coordinator.GetLatestPreparation(ctx, adminSession, created.Binding.ID)
	if err != nil || preparation.State != "queued" {
		t.Fatalf("GetLatestPreparation(operator manual) = %+v, %v", preparation, err)
	}
	var requestedBy, auditUser, auditSession, auditRequest string
	if err := pool.QueryRow(ctx, `
		SELECT preparation.requested_by::text, audit.actor_user_id::text,
			audit.actor_session_id::text, audit.request_id
		FROM carlina.source_preparations AS preparation
		JOIN carlina.audit_events AS audit
		  ON audit.event_type = 'source.preparation.started'
		 AND audit.subject_type = 'source_preparation'
		 AND audit.subject_id = preparation.preparation_id::text
		WHERE preparation.preparation_id = $1::uuid`, preparation.ID).Scan(
		&requestedBy, &auditUser, &auditSession, &auditRequest); err != nil {
		t.Fatal(err)
	}
	if requestedBy != operator.ID || auditUser != operator.ID || auditSession != operatorSession.ID ||
		auditRequest != "source-local-operator-manual" {
		t.Fatalf("manual local preparation actor requested_by=%q audit_user=%q audit_session=%q request=%q; want operator %q/%q/%q/%q",
			requestedBy, auditUser, auditSession, auditRequest, operator.ID, operator.ID, operatorSession.ID,
			"source-local-operator-manual")
	}
	replay, err := coordinator.StartPreparation(ctx, operatorSession, created.Binding.ID,
		StartPreparationInput{ScanID: scan.ID}, "source-local-operator-replay")
	if err != nil || replay.Created || replay.Preparation.ID != preparation.ID {
		t.Fatalf("StartPreparation(local automatic replay) = %+v, %v", replay, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, replay.Preparation.ID, 1)
	jobID, payload := sourcePreparationJob(t, ctx, pool, preparation.ID)
	lease := claimExactPreparationJob(t, ctx, pool, jobID)
	if err := identities.RevokeMembership(ctx, admin.ID, libraryID, operator.ID, "source-local-operator-revoke"); err != nil {
		t.Fatal(err)
	}
	batch, err := repository.processPreparationBatch(ctx, lease, payload, maximumPreparationBatchSize)
	if err != nil || batch.State != "cancelled" {
		t.Fatalf("processPreparationBatch(revoked operator) = %+v, %v; want cancellation before materialization", batch, err)
	}
	var materializations int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_materializations
		WHERE source_binding_id = $1::uuid`, created.Binding.ID).Scan(&materializations); err != nil || materializations != 0 {
		t.Fatalf("revoked operator preparation materializations=%d error=%v, want zero", materializations, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, adminSession, created.Binding.ID)
	triggerName := "source_prepare_enqueue_failure_actor_" + suffix
	functionName := "source_prepare_enqueue_failure_actor_fn_" + suffix
	createFailureTrigger := fmt.Sprintf(`
		CREATE FUNCTION carlina.%s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.queue = 'source' AND NEW.kind = 'source.prepare' THEN
				RAISE EXCEPTION 'source preparation enqueue test failure';
			END IF;
			RETURN NEW;
		END
		$$;
		CREATE TRIGGER %s BEFORE INSERT ON carlina.jobs
		FOR EACH ROW EXECUTE FUNCTION carlina.%s();`, functionName, triggerName, functionName)
	if _, err := pool.Exec(ctx, createFailureTrigger); err != nil {
		t.Fatal(err)
	}
	dropFailureTrigger := fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON carlina.jobs; DROP FUNCTION IF EXISTS carlina.%s();`, triggerName, functionName)
	defer func() {
		if _, cleanupErr := pool.Exec(ctx, dropFailureTrigger); cleanupErr != nil {
			t.Errorf("drop source preparation enqueue failure trigger: %v", cleanupErr)
		}
	}()
	failedScan, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-operator-rollback")
	if err == nil {
		t.Fatal("ReconcileBatch unexpectedly succeeded while automatic source preparation enqueue was rejected")
	}
	var failedState string
	var failedCompletedAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT scan_id::text, state, completed_at
		FROM carlina.source_scans
		WHERE source_binding_id = $1::uuid
		ORDER BY created_at DESC, scan_id DESC
		LIMIT 1`, created.Binding.ID).Scan(&failedScan.ID, &failedState, &failedCompletedAt); err != nil {
		t.Fatal(err)
	}
	if failedState != "running" || failedCompletedAt != nil {
		t.Fatalf("automatic preparation enqueue failure committed scan completion: scan=%q state=%q completed_at=%v",
			failedScan.ID, failedState, failedCompletedAt)
	}
	var rolledBackObjects, rolledBackPreparations int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.source_objects WHERE seen_scan_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_preparations WHERE scan_id = $1::uuid)
	`, failedScan.ID).Scan(&rolledBackObjects, &rolledBackPreparations); err != nil {
		t.Fatal(err)
	}
	if rolledBackObjects != 0 || rolledBackPreparations != 0 {
		t.Fatalf("automatic preparation enqueue failure left partial scan writes: objects=%d preparations=%d",
			rolledBackObjects, rolledBackPreparations)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_scans
		SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE scan_id = $1::uuid`, failedScan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, dropFailureTrigger); err != nil {
		t.Fatal(err)
	}
	recoveredScan, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-operator-rollback-retry")
	if err != nil || recoveredScan.State != "completed" {
		t.Fatalf("ReconcileBatch(after enqueue rollback) = %+v, %v", recoveredScan, err)
	}
	recoveredPreparation, err := coordinator.GetLatestPreparation(ctx, adminSession, created.Binding.ID)
	if err != nil || recoveredPreparation.State != "queued" {
		t.Fatalf("GetLatestPreparation(after enqueue rollback) = %+v, %v", recoveredPreparation, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, recoveredPreparation.ID, 1)
	cancelLatestPreparation(t, ctx, coordinator, adminSession, created.Binding.ID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET next_reconcile_at = clock_timestamp() - interval '1 day'
		WHERE source_binding_id = $1::uuid`, created.Binding.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ScheduleReconciliations(ctx, 15*time.Minute, 10); err != nil {
		t.Fatal(err)
	}
	var reconcileJobID string
	if err := pool.QueryRow(ctx, `
		SELECT reconcile_job_id::text FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, created.Binding.ID).
		Scan(&reconcileJobID); err != nil {
		t.Fatal(err)
	}
	reconcileLease, target := claimExactLocalReconcileJob(t, ctx, pool, reconcileJobID)
	scheduledScan, err := coordinator.ReconcileScheduledBatch(ctx, reconcileLease, target)
	if err != nil || scheduledScan.State != "completed" {
		t.Fatalf("ReconcileScheduledBatch(operator provenance) = %+v, %v", scheduledScan, err)
	}
	if _, err := jobRepository.Complete(ctx, reconcileLease, jobs.Completion{Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	scheduledPreparation, err := coordinator.GetLatestPreparation(ctx, adminSession, created.Binding.ID)
	if err != nil || scheduledPreparation.State != "queued" {
		t.Fatalf("GetLatestPreparation(scheduled creator) = %+v, %v", scheduledPreparation, err)
	}
	var scheduledRequestedBy, scheduledAuditUser string
	var scheduledAuditSessionNull, scheduledAuditRequestNull bool
	if err := pool.QueryRow(ctx, `
		SELECT preparation.requested_by::text, audit.actor_user_id::text,
			audit.actor_session_id IS NULL, audit.request_id IS NULL
		FROM carlina.source_preparations AS preparation
		JOIN carlina.audit_events AS audit
		  ON audit.event_type = 'source.preparation.started'
		 AND audit.subject_type = 'source_preparation'
		 AND audit.subject_id = preparation.preparation_id::text
		WHERE preparation.preparation_id = $1::uuid`, scheduledPreparation.ID).Scan(
		&scheduledRequestedBy, &scheduledAuditUser, &scheduledAuditSessionNull, &scheduledAuditRequestNull); err != nil {
		t.Fatal(err)
	}
	if scheduledRequestedBy != admin.ID || scheduledAuditUser != admin.ID || !scheduledAuditSessionNull || !scheduledAuditRequestNull {
		t.Fatalf("scheduled local preparation actor requested_by=%q audit_user=%q session_null=%t request_null=%t; want creator %q/%q/null/null",
			scheduledRequestedBy, scheduledAuditUser, scheduledAuditSessionNull, scheduledAuditRequestNull, admin.ID, admin.ID)
	}
	cancelLatestPreparation(t, ctx, coordinator, adminSession, created.Binding.ID)
	t.Log("local automatic actor, replay, rollback, revocation, and scheduled provenance checks passed")
}

func claimExactLocalReconcileJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	jobID string,
) (jobs.Lease, ScheduledReconcile) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	const workerID = "source-local-operator-scheduled"
	var lease jobs.Lease
	var attempt int16
	var payload []byte
	if err := transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'running', attempt_count = attempt_count + 1, lease_owner = $2,
			lease_token = gen_random_uuid(), lease_expires_at = clock_timestamp() + interval '30 seconds',
			started_at = COALESCE(started_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND queue = 'source' AND kind = 'source.reconcile' AND state = 'queued'
		RETURNING job_id::text, lease_owner, lease_token::text, attempt_count, payload`, jobID, workerID).Scan(
		&lease.JobID, &lease.WorkerID, &lease.Token, &attempt, &payload); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.job_attempts (job_id, attempt_number, worker_id, lease_token)
		VALUES ($1::uuid, $2, $3, $4::uuid)`, lease.JobID, attempt, lease.WorkerID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var target ScheduledReconcile
	if err := json.Unmarshal(payload, &target); err != nil {
		t.Fatal(err)
	}
	return lease, target
}

func exerciseLocalSourceLifecycle(t *testing.T, ctx context.Context, pool *pgxpool.Pool, identities *identity.Repository,
	repository *Repository, jobRepository *jobs.Repository, admin identity.User, adminPassword []byte,
	revokedMemberSession identity.Session, libraryID, suffix string,
) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Log("local source lifecycle is Linux-only")
		return
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, admin.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleOwner, LocationPrecision: places.PrecisionExact,
	}, "source-local-integration"); err != nil {
		t.Fatal(err)
	}
	issued, err := identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword, "source local integration", "source-local-integration")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "include.jpg"), localIntegrationOriginalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "exclude.jpg"), localIntegrationExcludedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	duplicateRoot := t.TempDir()
	for index := 0; index < maximumDirectoriesPerBatch+8; index++ {
		if err := os.Mkdir(filepath.Join(duplicateRoot, fmt.Sprintf("directory-%03d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	revokeRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(revokeRoot, "revoke.jpg"), []byte("revoke queued work"), 0o600); err != nil {
		t.Fatal(err)
	}
	prepareRoot := t.TempDir()
	for _, name := range []string{"alpha.jpg", "bravo.jpg", "charlie.jpg"} {
		if err := os.WriteFile(filepath.Join(prepareRoot, name), localIntegrationOriginalBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	selectedRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(selectedRoot, "chosen"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{
		"outside.jpg":       []byte("must not be scanned"),
		"chosen/keep.jpg":   localIntegrationOriginalBytes,
		"chosen/hidden.jpg": localIntegrationExcludedBytes,
	} {
		if err := os.WriteFile(filepath.Join(selectedRoot, name), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{
		{ID: "photos", Label: "Local photos", HostPath: root},
		{ID: "duplicates", Label: "Duplicate test", HostPath: duplicateRoot},
		{ID: "revoke", Label: "Revocation test", HostPath: revokeRoot},
		{ID: "prepare", Label: "Preparation test", HostPath: prepareRoot},
		{ID: "selected", Label: "Selected descendant test", HostPath: selectedRoot},
	}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, OriginalMaxBytes: 1 << 20, LocalOriginalSpoolDirectory: spool,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The former contributor has a live session but no current authority for
	// this library. A real configured root and a nonexistent root/path must be
	// indistinguishable: source creation cannot be a host-path existence oracle.
	for _, input := range []CreateLocalBindingInput{
		{LibraryID: libraryID, RootID: "photos", RootPath: "/"},
		{LibraryID: libraryID, RootID: "absent-root", RootPath: "/absent-path"},
	} {
		if _, err := coordinator.CreateLocalBinding(ctx, revokedMemberSession, input, "source-local-preauthorization"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("CreateLocalBinding(unauthorized %+v) = %v, want ErrForbidden", input, err)
		}
	}
	created, err := coordinator.CreateLocalBinding(ctx, adminSession, CreateLocalBindingInput{LibraryID: libraryID, RootID: "photos", RootPath: "/"},
		"source-local-integration")
	if err != nil || !created.Created || created.Binding.Kind != "local_readonly" || !created.Binding.RuntimeAvailable {
		t.Fatalf("CreateLocalBinding() = %+v, %v", created, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET state='inaccessible' WHERE source_binding_id=$1::uuid`, created.Binding.ID); err == nil {
		t.Fatal("local binding accepted DAV-only inaccessible state")
	}
	createdBindings, err := coordinator.ListBindings(ctx, adminSession)
	if err != nil {
		t.Fatal(err)
	}
	localListed := false
	for _, binding := range createdBindings {
		if binding.Kind == "nextcloud_dav" {
			t.Fatalf("cross-user DAV binding leaked into local member listing: %+v", binding)
		}
		if binding.ID == created.Binding.ID && binding.RootReference == "photos" && binding.RootLabel == "Local photos" {
			localListed = true
		}
	}
	if !localListed {
		t.Fatalf("local binding missing from current member listing: %+v", createdBindings)
	}
	selected, err := coordinator.CreateLocalBinding(ctx, adminSession,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "selected", RootPath: "/chosen"}, "source-local-selected-descendant")
	if err != nil || !selected.Created {
		t.Fatalf("CreateLocalBinding(selected descendant) = %+v, %v", selected, err)
	}
	selectedScan, err := coordinator.ReconcileBatch(ctx, adminSession, selected.Binding.ID, "source-local-selected-descendant")
	if err != nil || selectedScan.State != "completed" || selectedScan.ObjectsSeen != 2 {
		t.Fatalf("ReconcileBatch(selected descendant) = %+v, %v", selectedScan, err)
	}
	selectedObjects, err := coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20)
	if err != nil || len(selectedObjects) != 2 || selectedObjects[0].Path != "/chosen/hidden.jpg" || selectedObjects[1].Path != "/chosen/keep.jpg" {
		t.Fatalf("ListObjects(selected descendant) = %+v, %v", selectedObjects, err)
	}
	selectedPolicy, err := coordinator.CreateSelectionPolicy(ctx, adminSession, selected.Binding.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Exclude selected child", DefaultAction: SelectionInclude,
			CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/hidden.jpg"}}}},
		"source-local-selected-descendant-policy")
	if err != nil || !selectedPolicy.Created {
		t.Fatalf("CreateSelectionPolicy(selected descendant) = %+v, %v", selectedPolicy, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, adminSession, selected.Binding.ID, selectedPolicy.Policy.ID,
		"source-local-selected-descendant-policy"); err != nil {
		t.Fatal(err)
	}
	selectedObjects, err = coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20)
	if err != nil || len(selectedObjects) != 1 || selectedObjects[0].Path != "/chosen/keep.jpg" {
		t.Fatalf("ListObjects(selected descendant selected-relative policy) = %+v, %v", selectedObjects, err)
	}
	// Directory provenance deliberately ignores mutable directory metadata. A
	// normal child arrival must leave the immutable selected descendant usable.
	if err := os.WriteFile(filepath.Join(selectedRoot, "chosen", "later.jpg"), localIntegrationOriginalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	selectedScan, err = coordinator.ReconcileBatch(ctx, adminSession, selected.Binding.ID, "source-local-selected-descendant-child")
	if err != nil || selectedScan.State != "completed" || selectedScan.ObjectsSeen != 3 {
		t.Fatalf("ReconcileBatch(selected descendant child arrival) = %+v, %v", selectedScan, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, adminSession, selected.Binding.ID)
	selectedObjects, err = coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20)
	if err != nil || len(selectedObjects) != 2 || selectedObjects[0].Path != "/chosen/keep.jpg" || selectedObjects[1].Path != "/chosen/later.jpg" {
		t.Fatalf("ListObjects(selected descendant after child arrival) = %+v, %v", selectedObjects, err)
	}

	// Swap the spelling only after the selected descriptor is verified and
	// retained. This must finish the original descriptor's step, never list or
	// persist replacement.jpg, then reject the replacement on the next step.
	swappedSelectedDirectory := false
	roots.afterSelectedDirectoryOpen = func() {
		if swappedSelectedDirectory {
			return
		}
		swappedSelectedDirectory = true
		if err := os.Rename(filepath.Join(selectedRoot, "chosen"), filepath.Join(selectedRoot, "chosen-previous")); err != nil {
			t.Fatalf("rename selected descendant during retained-descriptor step: %v", err)
		}
		if err := os.Mkdir(filepath.Join(selectedRoot, "chosen"), 0o700); err != nil {
			t.Fatalf("recreate selected descendant during retained-descriptor step: %v", err)
		}
		if err := os.WriteFile(filepath.Join(selectedRoot, "chosen", "replacement.jpg"), localIntegrationReplacementBytes, 0o600); err != nil {
			t.Fatalf("write selected descendant replacement during retained-descriptor step: %v", err)
		}
	}
	selectedScan, err = coordinator.ReconcileBatch(ctx, adminSession, selected.Binding.ID, "source-local-selected-descendant-retained-descriptor")
	roots.afterSelectedDirectoryOpen = nil
	if err != nil || !swappedSelectedDirectory || selectedScan.State != "completed" || selectedScan.ObjectsSeen != 3 {
		t.Fatalf("ReconcileBatch(selected descendant retained descriptor) = %+v, swapped=%t, %v", selectedScan, swappedSelectedDirectory, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, adminSession, selected.Binding.ID)
	selectedObjects, err = coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20)
	if err != nil || len(selectedObjects) != 2 || selectedObjects[0].Path != "/chosen/keep.jpg" || selectedObjects[1].Path != "/chosen/later.jpg" {
		t.Fatalf("ListObjects(selected descendant retained descriptor) = %+v, %v", selectedObjects, err)
	}
	for _, object := range selectedObjects {
		if object.Path == "/chosen/replacement.jpg" {
			t.Fatalf("retained selected descriptor persisted replacement object: %+v", object)
		}
	}
	if _, err := coordinator.ReconcileBatch(ctx, adminSession, selected.Binding.ID, "source-local-selected-descendant-replacement"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReconcileBatch(selected descendant replacement) = %v, want ErrNotFound", err)
	}
	var selectedAvailable bool
	if err := pool.QueryRow(ctx, `SELECT runtime_available FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, selected.Binding.ID).
		Scan(&selectedAvailable); err != nil || selectedAvailable {
		t.Fatalf("selected descendant replacement availability = %t, %v; want false", selectedAvailable, err)
	}
	if selectedObjects, err = coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20); err != nil || len(selectedObjects) != 0 {
		t.Fatalf("ListObjects(selected descendant replacement) = %+v, %v; want hidden", selectedObjects, err)
	}
	firstScan, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-integration")
	if err != nil || firstScan.State != "completed" || firstScan.ObjectsSeen != 3 {
		t.Fatalf("ReconcileBatch(local including empty directory) = %+v, %v", firstScan, err)
	}
	var localConnectorWitness *time.Time
	if err := pool.QueryRow(ctx, `SELECT connector_updated_at FROM carlina.source_scans WHERE scan_id=$1::uuid`, firstScan.ID).Scan(&localConnectorWitness); err != nil || localConnectorWitness != nil {
		t.Fatalf("local scan DAV witness=%v, %v", localConnectorWitness, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_scans (source_binding_id,authority_revision,selection_policy_id,selection_generation,selection_digest,pending_paths,processed_paths,started_by,connector_updated_at)
	 SELECT source_binding_id,authority_revision,selection_policy_id,selection_generation,selection_digest,ARRAY['/']::text[],ARRAY[]::text[],started_by,clock_timestamp()
	 FROM carlina.source_scans WHERE scan_id=$1::uuid`, firstScan.ID); err == nil {
		t.Fatal("local scan accepted a DAV connector witness")
	}

	localPreparation, err := coordinator.StartPreparation(ctx, adminSession, created.Binding.ID,
		StartPreparationInput{ScanID: firstScan.ID}, "source-local-auto-preparation-replay")
	if err != nil || localPreparation.Created || localPreparation.Preparation.State != "queued" ||
		localPreparation.Preparation.EligibleCount != 2 {
		t.Fatalf("StartPreparation(local auto replay) = %+v, %v", localPreparation, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, localPreparation.Preparation.ID, 1)
	objects, err := coordinator.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil || len(objects) != 2 {
		t.Fatalf("ListObjects(local initial) = %+v, %v", objects, err)
	}
	includeID, includeExternalID, excludeID := "", "", ""
	for _, object := range objects {
		if object.Path == "/include.jpg" {
			includeID, includeExternalID = object.ID, object.ExternalID
		}
		if object.Path == "/exclude.jpg" {
			excludeID = object.ID
		}
	}
	if includeID == "" || excludeID == "" {
		t.Fatalf("included local object missing from %+v", objects)
	}
	initialSelection, err := coordinator.GetSelection(ctx, adminSession, created.Binding.ID)
	if err != nil || initialSelection.ActivePolicy.ID == "" {
		t.Fatalf("GetSelection(local initial) = %+v, %v", initialSelection, err)
	}
	excludePolicy, err := coordinator.CreateSelectionPolicy(ctx, adminSession, created.Binding.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Exclude local", DefaultAction: SelectionInclude,
			CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/exclude.jpg"}}}},
		"source-local-selection-exclude")
	if err != nil || !excludePolicy.Created {
		t.Fatalf("CreateSelectionPolicy(local exclude) = %+v, %v", excludePolicy, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, adminSession, created.Binding.ID, excludePolicy.Policy.ID,
		"source-local-selection-exclude"); err != nil {
		t.Fatal(err)
	}
	objects, err = coordinator.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil || len(objects) != 1 || objects[0].Path != "/include.jpg" {
		t.Fatalf("ListObjects(local excluded) = %+v, %v", objects, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, adminSession, created.Binding.ID, initialSelection.ActivePolicy.ID,
		"source-local-selection-reinclude"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "include.jpg"), filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-rename"); err != nil {
		t.Fatal(err)
	}
	objects, err = coordinator.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil || len(objects) != 2 {
		t.Fatalf("ListObjects(local renamed) = %+v, %v", objects, err)
	}
	for _, object := range objects {
		if object.Path == "/renamed.jpg" {
			if object.ExternalID != includeExternalID || object.ID != includeID {
				t.Fatalf("local rename identity = %+v, want id=%q external=%q", object, includeID, includeExternalID)
			}
		}
	}

	cancelLatestPreparation(t, ctx, coordinator, adminSession, created.Binding.ID)

	if err := roots.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-root-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReconcileBatch(local closed root) = %v, want ErrNotFound", err)
	}
	var unavailableBeforeRestart bool
	if err := pool.QueryRow(ctx, `SELECT runtime_available FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
		created.Binding.ID).Scan(&unavailableBeforeRestart); err != nil || unavailableBeforeRestart {
		t.Fatalf("closed-root failure availability = %t, %v; want false", unavailableBeforeRestart, err)
	}
	restartedRoots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer restartedRoots.Close() //nolint:errcheck
	// Force this restart verification to span more than one durable batch.  A
	// later directory is turned into an unsafe symlink after the first batch,
	// proving that neither the previously cached objects nor the partially
	// rediscovered objects become visible before the complete scan commits.
	for index := 0; index < maximumDirectoriesPerBatch+1; index++ {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("verify-%02d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.SyncLocalRootRuntime(ctx, restartedRoots); err != nil {
		t.Fatal(err)
	}
	var availableAfterRestart bool
	if err := pool.QueryRow(ctx, `SELECT runtime_available FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
		created.Binding.ID).Scan(&availableAfterRestart); err != nil || !availableAfterRestart {
		t.Fatalf("matching restart availability = %t, %v; want true", availableAfterRestart, err)
	}
	restarted, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: restartedRoots, OriginalMaxBytes: 1 << 20, LocalOriginalSpoolDirectory: spool,
	})
	if err != nil {
		t.Fatal(err)
	}
	if hidden, listErr := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListObjects(local re-enabled before reconciliation) = %+v, %v; want invisible", hidden, listErr)
	}
	if _, err := restarted.OpenOriginal(ctx, adminSession, created.Binding.ID, includeID, OriginalRequest{Method: http.MethodGet}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenOriginal(local re-enabled before reconciliation) = %v, want ErrNotFound", err)
	}
	partialScan, err := restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-restart-partial")
	if err != nil || partialScan.State != "running" || partialScan.PendingDirectories == 0 {
		t.Fatalf("ReconcileBatch(local restart partial) = %+v, %v", partialScan, err)
	}
	if hidden, listErr := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListObjects(local partial verification) = %+v, %v; want invisible", hidden, listErr)
	}
	var pendingPaths []string
	if err := pool.QueryRow(ctx, `SELECT pending_paths FROM carlina.source_scans WHERE scan_id = $1::uuid`, partialScan.ID).
		Scan(&pendingPaths); err != nil || len(pendingPaths) == 0 {
		t.Fatalf("restart verification pending paths = %+v, %v", pendingPaths, err)
	}
	faultPath := filepath.Join(root, strings.TrimPrefix(pendingPaths[0], "/"))
	if err := os.Remove(faultPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, faultPath); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-restart-terminal"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ReconcileBatch(local restart terminal fault) = %v, want ErrConflict", err)
	}
	if hidden, listErr := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListObjects(local failed verification) = %+v, %v; want invisible", hidden, listErr)
	}
	if err := os.Remove(faultPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(faultPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := repository.SyncLocalRootRuntime(ctx, restartedRoots); err != nil {
		t.Fatal(err)
	}
	if hidden, listErr := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListObjects(local restart re-enabled before clean scan) = %+v, %v; want invisible", hidden, listErr)
	}
	var restartedScan Scan
	for attempt := 0; attempt < 4; attempt++ {
		restartedScan, err = restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-restart-reconcile")
		if err != nil || restartedScan.State == "completed" {
			break
		}
	}
	if err != nil || restartedScan.State != "completed" {
		t.Fatalf("ReconcileBatch(local matching restart) = %+v, %v", restartedScan, err)
	}
	if visible, listErr := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(visible) != 2 {
		t.Fatalf("ListObjects(local re-enabled after reconciliation) = %+v, %v; want visible", visible, listErr)
	}
	original, err := restarted.OpenOriginal(ctx, adminSession, created.Binding.ID, includeID, OriginalRequest{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	originalBytes, readErr := io.ReadAll(original.Body)
	closeErr := original.Body.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(originalBytes, localIntegrationOriginalBytes) {
		t.Fatalf("OpenOriginal(local restarted) bytes=%q read=%v close=%v", originalBytes, readErr, closeErr)
	}
	localSnapshot := time.Date(2024, time.March, 1, 0, 0, 1, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects SET modified_at = $2, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, includeID, localSnapshot); err != nil {
		t.Fatal(err)
	}
	materialization, err := restarted.RequestMaterialization(ctx, adminSession, created.Binding.ID, includeID, "source-local-materialize")
	if err != nil || !materialization.Created {
		t.Fatalf("RequestMaterialization(local) = %+v, %v", materialization, err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", "source-local-integration-worker")
	if err != nil || !found || claimed.ID != materialization.Materialization.JobID {
		t.Fatalf("Claim(local materialization) = %+v, %t, %v", claimed, found, err)
	}
	materialized, err := restarted.OpenMaterialization(ctx, claimed.CurrentLease(), materialization.Materialization.ID)
	if err != nil {
		t.Fatal(err)
	}
	var expectedLocalModifiedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT modified_at FROM carlina.source_objects WHERE source_object_id = $1::uuid`, includeID).
		Scan(&expectedLocalModifiedAt); err != nil || expectedLocalModifiedAt == nil || materialized.SourceModifiedAt == nil ||
		!materialized.SourceModifiedAt.Equal(*expectedLocalModifiedAt) || !materialized.SourceModifiedAt.Equal(localSnapshot) {
		t.Fatalf("local materialization source modified snapshot = %v, want %v, error=%v",
			materialized.SourceModifiedAt, expectedLocalModifiedAt, err)
	}
	localOriginalETag := materialized.ETag
	localCacheStore, err := storage.NewLocalStore(materialized.BackendKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	localCatalog, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	cacheA, err := cacheSourceForTest(ctx, localCatalog, localCacheStore, claimed.CurrentLease(), catalog.SourceCacheRequest{
		MaterializationID: materialized.MaterializationID, SourceObjectID: materialized.SourceObjectID,
		AssetID: materialized.AssetID, LibraryID: materialized.LibraryID, BackendKey: materialized.BackendKey,
		ETag: materialized.ETag, Bytes: materialized.Bytes, MediaType: materialized.MediaType, Filename: materialized.Name,
		SourceModifiedAt: materialized.SourceModifiedAt,
	}, materialized.Body)
	if err != nil || cacheA.AssetID != materialization.Materialization.AssetID || cacheA.RevisionID == "" {
		t.Fatalf("Cache(local A materialization) = %+v, %v", cacheA, err)
	}
	var cachedLocalModifiedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, cacheA.RevisionID).
		Scan(&cachedLocalModifiedAt); err != nil || cachedLocalModifiedAt == nil || !cachedLocalModifiedAt.Equal(*expectedLocalModifiedAt) {
		t.Fatalf("local revision source modified snapshot = %v, want %v, error=%v", cachedLocalModifiedAt, expectedLocalModifiedAt, err)
	}
	markSourceIntegrationRevisionReady(t, ctx, pool, cacheA.RevisionID)
	localBrowser, err := catalog.NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{localCacheStore}, catalog.BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertSourceIntegrationCachedOriginal(t, ctx, localBrowser, adminSession.User.ID, cacheA.AssetID,
		localIntegrationOriginalBytes, true)

	// Keep a queued job to prove a root-loss fence also cancels work while the
	// already cached A revision is hidden from central delivery.
	pendingMaterialization, err := restarted.RequestMaterialization(ctx, adminSession, created.Binding.ID, excludeID,
		"source-local-runtime-fence")
	if err != nil || !pendingMaterialization.Created {
		t.Fatalf("RequestMaterialization(local pending fence) = %+v, %v", pendingMaterialization, err)
	}
	mismatchedRoot := t.TempDir()
	mismatchedManifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{
		{ID: "photos", Label: "Replaced local photos", HostPath: mismatchedRoot},
		{ID: "duplicates", Label: "Duplicate test", HostPath: duplicateRoot},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mismatchedManifestPath := filepath.Join(t.TempDir(), "mismatched-roots.json")
	if err := os.WriteFile(mismatchedManifestPath, mismatchedManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	mismatchedRoots, err := LoadLocalRootsWithOptions(mismatchedManifestPath, LocalRootOptions{MaximumFileBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer mismatchedRoots.Close() //nolint:errcheck
	if err := repository.SyncLocalRootRuntime(ctx, mismatchedRoots); err != nil {
		t.Fatal(err)
	}
	var mismatchedAvailable bool
	var mismatchCancellationRequested *time.Time
	var mismatchJobState, mismatchMaterializationState string
	if err := pool.QueryRow(ctx, `
		SELECT binding.runtime_available, job.state, job.cancel_requested_at, materialization.state
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_materializations AS materialization ON materialization.source_binding_id = binding.source_binding_id
		JOIN carlina.jobs AS job ON job.job_id = materialization.materialization_job_id
		WHERE binding.source_binding_id = $1::uuid AND materialization.materialization_id = $2::uuid`,
		created.Binding.ID, pendingMaterialization.Materialization.ID).Scan(
		&mismatchedAvailable, &mismatchJobState, &mismatchCancellationRequested, &mismatchMaterializationState,
	); err != nil || mismatchedAvailable || mismatchJobState != string(jobs.StateCancelled) ||
		mismatchCancellationRequested == nil || mismatchMaterializationState != "failed" {
		t.Fatalf("local fingerprint mismatch fence available=%t job=%s cancelled=%v materialization=%s error=%v",
			mismatchedAvailable, mismatchJobState, mismatchCancellationRequested, mismatchMaterializationState, err)
	}
	assertSourceIntegrationCachedOriginal(t, ctx, localBrowser, adminSession.User.ID, cacheA.AssetID, nil, false)
	// Same-path in-place mutation keeps local external identity and its stable
	// source asset, but produces a new opaque content pin. A must stay hidden
	// after the safe rescan until B receives its own cached revision.
	if err := os.WriteFile(filepath.Join(root, "renamed.jpg"), localIntegrationMutatedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repository.SyncLocalRootRuntime(ctx, restartedRoots); err != nil {
		t.Fatal(err)
	}
	var reenabledAfterMismatch bool
	if err := pool.QueryRow(ctx, `SELECT runtime_available FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
		created.Binding.ID).Scan(&reenabledAfterMismatch); err != nil || !reenabledAfterMismatch {
		t.Fatalf("matching root re-enable availability = %t, %v; want true", reenabledAfterMismatch, err)
	}
	var mutationScan Scan
	for attempt := 0; attempt < 4; attempt++ {
		mutationScan, err = restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-mutation-reconcile")
		if err != nil || mutationScan.State == "completed" {
			break
		}
	}
	if err != nil || mutationScan.State != "completed" {
		t.Fatalf("ReconcileBatch(local mutation) = %+v, %v", mutationScan, err)
	}
	cancelLatestPreparation(t, ctx, restarted, adminSession, created.Binding.ID)
	var retainedLocalSnapshot *time.Time
	if err := pool.QueryRow(ctx, `SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, cacheA.RevisionID).
		Scan(&retainedLocalSnapshot); err != nil || retainedLocalSnapshot == nil || !retainedLocalSnapshot.Equal(localSnapshot) {
		t.Fatalf("local A snapshot after source rescan = %v, want %v, error=%v", retainedLocalSnapshot, localSnapshot, err)
	}
	objects, err = restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	var mutated Object
	for _, object := range objects {
		if object.ID == includeID {
			mutated = object
			break
		}
	}
	if mutated.ID != includeID || mutated.ExternalID != includeExternalID || mutated.ETag == localOriginalETag {
		t.Fatalf("local in-place mutation identity/pin = %+v, want stable object/external and new pin", mutated)
	}
	assertSourceIntegrationCachedOriginal(t, ctx, localBrowser, adminSession.User.ID, cacheA.AssetID, nil, false)
	materializationB, err := restarted.RequestMaterialization(ctx, adminSession, created.Binding.ID, includeID, "source-local-materialize-b")
	if err != nil || !materializationB.Created || materializationB.Materialization.AssetID != cacheA.AssetID {
		t.Fatalf("RequestMaterialization(local B) = %+v, %v", materializationB, err)
	}
	claimedB, found, err := jobRepository.Claim(ctx, "source", "source-local-integration-worker-b")
	if err != nil || !found || claimedB.ID != materializationB.Materialization.JobID {
		t.Fatalf("Claim(local B materialization) = %+v, %t, %v", claimedB, found, err)
	}
	materializedB, err := restarted.OpenMaterialization(ctx, claimedB.CurrentLease(), materializationB.Materialization.ID)
	if err != nil {
		t.Fatal(err)
	}
	cacheB, err := cacheSourceForTest(ctx, localCatalog, localCacheStore, claimedB.CurrentLease(), catalog.SourceCacheRequest{
		MaterializationID: materializedB.MaterializationID, SourceObjectID: materializedB.SourceObjectID,
		AssetID: materializedB.AssetID, LibraryID: materializedB.LibraryID, BackendKey: materializedB.BackendKey,
		ETag: materializedB.ETag, Bytes: materializedB.Bytes, MediaType: materializedB.MediaType, Filename: materializedB.Name,
		SourceModifiedAt: materializedB.SourceModifiedAt,
	}, materializedB.Body)
	if err != nil || cacheB.AssetID != cacheA.AssetID || cacheB.RevisionID == cacheA.RevisionID {
		t.Fatalf("Cache(local B materialization) = %+v, %v", cacheB, err)
	}
	markSourceIntegrationRevisionReady(t, ctx, pool, cacheB.RevisionID)
	assertSourceIntegrationCachedOriginal(t, ctx, localBrowser, adminSession.User.ID, cacheB.AssetID,
		localIntegrationMutatedBytes, true)
	var currentRevisionID string
	if err := pool.QueryRow(ctx, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, cacheA.AssetID).
		Scan(&currentRevisionID); err != nil || currentRevisionID != cacheB.RevisionID {
		t.Fatalf("local B current revision = %q, %v; want %q", currentRevisionID, err, cacheB.RevisionID)
	}

	// An atomic same-path replacement gets a new descriptor identity. The root
	// directory step must hide B before the full scan completes, otherwise the
	// active-(binding,path) uniqueness would reject C or leak B's cached bytes.
	replacement := filepath.Join(root, "replacement.jpg")
	if err := os.WriteFile(replacement, localIntegrationReplacementBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	replacementPartial, err := restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-replacement-partial")
	if err != nil || replacementPartial.State != "running" {
		t.Fatalf("ReconcileBatch(local replacement partial) = %+v, %v", replacementPartial, err)
	}
	objects, err = restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range objects {
		if object.Path == "/renamed.jpg" {
			t.Fatalf("same-path replacement left an active object in partial scan: %+v", object)
		}
	}
	assertSourceIntegrationCachedOriginal(t, ctx, localBrowser, adminSession.User.ID, cacheB.AssetID, nil, false)
	var replacementScan Scan
	for attempt := 0; attempt < 4; attempt++ {
		replacementScan, err = restarted.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-replacement-complete")
		if err != nil || replacementScan.State == "completed" {
			break
		}
	}
	if err != nil || replacementScan.State != "completed" {
		t.Fatalf("ReconcileBatch(local replacement complete) = %+v, %v", replacementScan, err)
	}
	objects, err = restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	var replaced Object
	for _, object := range objects {
		if object.Path == "/renamed.jpg" {
			replaced = object
		}
	}
	if replaced.ID == "" || replaced.ID == includeID || replaced.ExternalID == includeExternalID {
		t.Fatalf("same-path replacement identity = %+v, want a new local object", replaced)
	}

	duplicated, err := restarted.CreateLocalBinding(ctx, adminSession,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "duplicates", RootPath: "/"}, "source-local-duplicates")
	if err != nil || !duplicated.Created {
		t.Fatalf("CreateLocalBinding(duplicate test) = %+v, %v", duplicated, err)
	}
	duplicateInitial, err := restarted.ReconcileBatch(ctx, adminSession, duplicated.Binding.ID, "source-local-duplicates-initial")
	if err != nil || duplicateInitial.State != "running" {
		t.Fatalf("ReconcileBatch(duplicate initial partial) = %+v, %v", duplicateInitial, err)
	}
	var duplicateProcessed, duplicatePending []string
	if err := pool.QueryRow(ctx, `
		SELECT processed_paths, pending_paths FROM carlina.source_scans WHERE scan_id = $1::uuid
	`, duplicateInitial.ID).Scan(&duplicateProcessed, &duplicatePending); err != nil ||
		len(duplicateProcessed) < 2 || len(duplicatePending) == 0 {
		t.Fatalf("duplicate initial scan paths processed=%+v pending=%+v error=%v",
			duplicateProcessed, duplicatePending, err)
	}
	earlyDirectory := filepath.Join(duplicateRoot, strings.TrimPrefix(duplicateProcessed[1], "/"))
	lateDirectory := filepath.Join(duplicateRoot, strings.TrimPrefix(duplicatePending[len(duplicatePending)-1], "/"))
	firstDuplicate := filepath.Join(lateDirectory, "photo.jpg")
	if err := os.WriteFile(firstDuplicate, []byte("duplicate identity"), 0o600); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		duplicateInitial, err = restarted.ReconcileBatch(ctx, adminSession, duplicated.Binding.ID,
			"source-local-duplicates-initial-complete")
		if err != nil || duplicateInitial.State == "completed" {
			break
		}
	}
	if err != nil || duplicateInitial.State != "completed" {
		t.Fatalf("ReconcileBatch(duplicate initial complete) = %+v, %v", duplicateInitial, err)
	}
	cancelLatestPreparation(t, ctx, restarted, adminSession, duplicated.Binding.ID)
	duplicateObjects, err := restarted.ListObjects(ctx, adminSession, duplicated.Binding.ID, 20)
	if err != nil || len(duplicateObjects) != 1 {
		t.Fatalf("ListObjects(duplicate initial) = %+v, %v", duplicateObjects, err)
	}
	if err := os.Link(firstDuplicate, filepath.Join(earlyDirectory, "alias.jpg")); err != nil {
		t.Fatal(err)
	}
	duplicatePartial, err := restarted.ReconcileBatch(ctx, adminSession, duplicated.Binding.ID, "source-local-duplicates-partial")
	if err != nil || duplicatePartial.State != "running" {
		t.Fatalf("ReconcileBatch(duplicate alias partial) = %+v, %v", duplicatePartial, err)
	}
	if duplicateObjects, err = restarted.ListObjects(ctx, adminSession, duplicated.Binding.ID, 20); err != nil || len(duplicateObjects) != 0 {
		t.Fatalf("ListObjects(duplicate alias partial) = %+v, %v; want hidden", duplicateObjects, err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		_, err = restarted.ReconcileBatch(ctx, adminSession, duplicated.Binding.ID, "source-local-duplicates-terminal")
		if err != nil {
			break
		}
	}
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("ReconcileBatch(cross-directory duplicate identity) = %v, want ErrConflict", err)
	}
	var duplicateAvailable bool
	if err := pool.QueryRow(ctx, `SELECT runtime_available FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
		duplicated.Binding.ID).Scan(&duplicateAvailable); err != nil || duplicateAvailable {
		t.Fatalf("duplicate binding runtime availability = %t, %v; want false", duplicateAvailable, err)
	}

	revoked, err := restarted.CreateLocalBinding(ctx, adminSession,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "revoke", RootPath: "/"}, "source-local-revoke-create")
	if err != nil || !revoked.Created {
		t.Fatalf("CreateLocalBinding(revoke test) = %+v, %v", revoked, err)
	}
	revokedScan, err := restarted.ReconcileBatch(ctx, adminSession, revoked.Binding.ID, "source-local-revoke-scan")
	if err != nil || revokedScan.State != "completed" {
		t.Fatalf("ReconcileBatch(revoke test) = %+v, %v", revokedScan, err)
	}
	revokedObjects, err := restarted.ListObjects(ctx, adminSession, revoked.Binding.ID, 20)
	if err != nil || len(revokedObjects) != 1 {
		t.Fatalf("ListObjects(revoke test) = %+v, %v", revokedObjects, err)
	}
	preparation, err := restarted.StartPreparation(ctx, adminSession, revoked.Binding.ID,
		StartPreparationInput{ScanID: revokedScan.ID}, "source-local-revoke-preparation")
	if err != nil || preparation.Created || preparation.Preparation.State != "queued" ||
		preparation.Preparation.EligibleCount != 1 {
		t.Fatalf("StartPreparation(revoke test) = %+v, %v", preparation, err)
	}
	preparationReplay, err := restarted.StartPreparation(ctx, adminSession, revoked.Binding.ID,
		StartPreparationInput{ScanID: revokedScan.ID}, "source-local-revoke-preparation-replay")
	if err != nil || preparationReplay.Created || preparationReplay.Preparation.ID != preparation.Preparation.ID {
		t.Fatalf("StartPreparation(replay) = %+v, %v", preparationReplay, err)
	}
	revokedMaterialization, err := restarted.RequestMaterialization(ctx, adminSession, revoked.Binding.ID,
		revokedObjects[0].ID, "source-local-revoke-materialization")
	if err != nil || !revokedMaterialization.Created {
		t.Fatalf("RequestMaterialization(revoke test) = %+v, %v", revokedMaterialization, err)
	}
	if err := restarted.RevokeBinding(ctx, adminSession, revoked.Binding.ID, "source-local-revoke-queued"); err != nil {
		t.Fatal(err)
	}
	var revokedBindingState, revokedJobState, revokedMaterializationState, revokedPreparationState string
	var revokedCancellationRequested *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT binding.state, job.state, job.cancel_requested_at, materialization.state
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_materializations AS materialization
		  ON materialization.source_binding_id = binding.source_binding_id
		JOIN carlina.jobs AS job ON job.job_id = materialization.materialization_job_id
		WHERE binding.source_binding_id = $1::uuid AND materialization.materialization_id = $2::uuid
	`, revoked.Binding.ID, revokedMaterialization.Materialization.ID).Scan(
		&revokedBindingState, &revokedJobState, &revokedCancellationRequested, &revokedMaterializationState,
	); err != nil || revokedBindingState != "revoked" || revokedJobState != string(jobs.StateCancelled) ||
		revokedCancellationRequested == nil || revokedMaterializationState != "failed" {
		t.Fatalf("revoke fence binding=%s job=%s cancelled=%v materialization=%s error=%v",
			revokedBindingState, revokedJobState, revokedCancellationRequested, revokedMaterializationState, err)
	}
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_preparations WHERE preparation_id = $1::uuid`,
		preparation.Preparation.ID).Scan(&revokedPreparationState); err != nil || revokedPreparationState != "cancelled" {
		t.Fatalf("revoke fence preparation state=%q error=%v", revokedPreparationState, err)
	}
	exercisePreparationFrontier(t, ctx, pool, repository, restarted, adminSession, revokedMemberSession, libraryID)

	if err := restartedRoots.Close(); err != nil {
		t.Fatal(err)
	}
	if err := repository.SyncLocalRootRuntime(ctx, &LocalRoots{roots: map[string]*localRoot{}, maximumFileBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	var runtimeAvailable bool
	var cancellationRequested *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT binding.runtime_available, job.cancel_requested_at
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_materializations AS materialization ON materialization.source_binding_id = binding.source_binding_id
		JOIN carlina.jobs AS job ON job.job_id = materialization.materialization_job_id
		WHERE binding.source_binding_id = $1::uuid AND materialization.materialization_id = $2::uuid`,
		created.Binding.ID, pendingMaterialization.Materialization.ID).Scan(&runtimeAvailable, &cancellationRequested); err != nil || runtimeAvailable || cancellationRequested == nil {
		t.Fatalf("local runtime loss fence available=%t cancelled=%v error=%v", runtimeAvailable, cancellationRequested, err)
	}
	if _, err := restarted.OpenOriginal(ctx, adminSession, created.Binding.ID, includeID, OriginalRequest{Method: http.MethodGet}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenOriginal(local root unavailable) = %v", err)
	}
	if objects, err := restarted.ListObjects(ctx, adminSession, created.Binding.ID, 20); err != nil || len(objects) != 0 {
		t.Fatalf("ListObjects(local root unavailable) = %+v, %v", objects, err)
	}
	if err := restarted.RevokeBinding(ctx, adminSession, created.Binding.ID, "source-local-revoke"); err != nil {
		t.Fatal(err)
	}
	bindings, err := restarted.ListBindings(ctx, adminSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings {
		if binding.ID == created.Binding.ID {
			t.Fatalf("revoked local binding remained listed: %+v", binding)
		}
	}
}

// exercisePreparationFrontier uses a small local source and the repository's
// private batch seam. It deliberately claims one exact durable job at a time
// so source.materialize jobs cannot obscure the continuation assertions.
func exercisePreparationFrontier(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository,
	coordinator *Coordinator, ownerSession, revokedMemberSession identity.Session, libraryID string,
) {
	t.Helper()
	binding, err := coordinator.CreateLocalBinding(ctx, ownerSession,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "prepare", RootPath: "/"}, "source-preparation-frontier-create")
	if err != nil || !binding.Created {
		t.Fatalf("CreateLocalBinding(preparation frontier) = %+v, %v", binding, err)
	}
	firstScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-1")
	if err != nil || firstScan.State != "completed" || firstScan.ObjectsSeen != 3 {
		t.Fatalf("ReconcileBatch(preparation frontier first) = %+v, %v", firstScan, err)
	}
	first, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: firstScan.ID}, "source-preparation-frontier-start-1")
	if err != nil || first.Created || first.Preparation.State != "queued" || first.Preparation.EligibleCount != 3 {
		t.Fatalf("StartPreparation(first) = %+v, %v", first, err)
	}
	stages, err := coordinator.GetPreparationStages(ctx, ownerSession, binding.Binding.ID, first.Preparation.ID)
	if err != nil || stages.ProjectionState != "refreshing" || stages.Queued != 0 || stages.Cached != 0 ||
		stages.Inspecting != 0 || stages.CatalogueReady != 0 || stages.Failed != 0 || stages.Preparation.ID != first.Preparation.ID {
		t.Fatalf("GetPreparationStages(initial) = %+v, %v", stages, err)
	}
	replay, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: firstScan.ID}, "source-preparation-frontier-start-1-replay")
	if err != nil || replay.Created || replay.Preparation.ID != first.Preparation.ID {
		t.Fatalf("StartPreparation(first replay) = %+v, %v", replay, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, first.Preparation.ID, 1)
	latestPreparation, err := coordinator.GetLatestPreparation(ctx, ownerSession, binding.Binding.ID)
	if err != nil || latestPreparation.ID != first.Preparation.ID {
		t.Fatalf("GetLatestPreparation() = %+v, %v", latestPreparation, err)
	}
	if _, err := coordinator.GetPreparation(ctx, revokedMemberSession, binding.Binding.ID, first.Preparation.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPreparation(revoked member) = %v, want ErrNotFound", err)
	}
	if _, err := coordinator.GetLatestPreparation(ctx, revokedMemberSession, binding.Binding.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetLatestPreparation(revoked member) = %v, want ErrNotFound", err)
	}
	var scanCount, seenFirst int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_scans WHERE source_binding_id = $1::uuid`, binding.Binding.ID).Scan(&scanCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND seen_scan_id = $2::uuid`, binding.Binding.ID, firstScan.ID).Scan(&seenFirst); err != nil || seenFirst != 3 {
		t.Fatalf("preparation frontier before blocked scan has seen=%d error=%v, want 3", seenFirst, err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-blocked"); !errors.Is(err, ErrBusy) {
		t.Fatalf("ReconcileBatch(while preparation active) = %v, want ErrBusy", err)
	}
	var scanCountAfter, seenFirstAfter int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_scans WHERE source_binding_id = $1::uuid`, binding.Binding.ID).Scan(&scanCountAfter); err != nil || scanCountAfter != scanCount {
		t.Fatalf("blocked scan changed source scan count from %d to %d: %v", scanCount, scanCountAfter, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND seen_scan_id = $2::uuid`, binding.Binding.ID, firstScan.ID).Scan(&seenFirstAfter); err != nil || seenFirstAfter != seenFirst {
		t.Fatalf("blocked scan changed preparation frontier from %d to %d: %v", seenFirst, seenFirstAfter, err)
	}

	firstJobID, firstPayload := sourcePreparationJob(t, ctx, pool, first.Preparation.ID)
	firstLease := claimExactPreparationJob(t, ctx, pool, firstJobID)
	var directObjectID string
	if err := pool.QueryRow(ctx, `
		SELECT source_object_id::text FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND seen_scan_id = $2::uuid
		  AND state = 'active' AND is_collection = FALSE
		ORDER BY source_object_id
		LIMIT 1`, binding.Binding.ID, firstScan.ID).Scan(&directObjectID); err != nil {
		t.Fatal(err)
	}
	type preparationCall struct {
		batch PreparationBatch
		err   error
	}
	type materializationCall struct {
		result MaterializationResult
		err    error
	}
	start := make(chan struct{})
	preparationCalls := make(chan preparationCall, 1)
	materializationCalls := make(chan materializationCall, 1)
	go func() {
		<-start
		batch, batchErr := repository.processPreparationBatch(ctx, firstLease, firstPayload, 2)
		preparationCalls <- preparationCall{batch: batch, err: batchErr}
	}()
	go func() {
		<-start
		result, materializationErr := coordinator.RequestMaterialization(ctx, ownerSession, binding.Binding.ID, directObjectID,
			"source-preparation-frontier-direct-race")
		materializationCalls <- materializationCall{result: result, err: materializationErr}
	}()
	close(start)
	preparationResult := <-preparationCalls
	directResult := <-materializationCalls
	if preparationResult.err != nil || preparationResult.batch.State != "queued" {
		t.Fatalf("concurrent processPreparationBatch(first) = %+v, %v", preparationResult.batch, preparationResult.err)
	}
	if directResult.err != nil || directResult.result.Materialization.ID == "" {
		t.Fatalf("concurrent RequestMaterialization() = %+v, %v", directResult.result, directResult.err)
	}
	batch := preparationResult.batch
	state, processed, enqueued, replayed, skipped, cursor, continuationID := sourcePreparationState(t, ctx, pool, first.Preparation.ID)
	if state != "queued" || processed != 2 || enqueued+replayed != 2 || skipped != 0 || cursor == "" || continuationID == firstJobID {
		t.Fatalf("first preparation frontier state=%q processed=%d enqueued=%d replayed=%d skipped=%d cursor=%q continuation=%q",
			state, processed, enqueued, replayed, skipped, cursor, continuationID)
	}
	var produced int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_materializations AS materialization
		JOIN carlina.source_objects AS object ON object.source_object_id = materialization.source_object_id
		WHERE object.source_binding_id = $1::uuid`, binding.Binding.ID).Scan(&produced); err != nil || produced != 2 {
		t.Fatalf("first preparation durable materializations=%d error=%v, want 2", produced, err)
	}
	continuationLease := claimExactPreparationJob(t, ctx, pool, continuationID)
	_, continuationPayload := sourcePreparationJob(t, ctx, pool, first.Preparation.ID)
	batch, err = repository.processPreparationBatch(ctx, continuationLease, continuationPayload, 2)
	if err != nil || batch.State != "enqueued" {
		t.Fatalf("processPreparationBatch(continuation) = %+v, %v", batch, err)
	}
	state, processed, enqueued, replayed, skipped, cursor, _ = sourcePreparationState(t, ctx, pool, first.Preparation.ID)
	if state != "enqueued" || processed != 3 || enqueued+replayed != 3 || skipped != 0 || cursor != "" {
		t.Fatalf("terminal preparation state=%q processed=%d enqueued=%d replayed=%d skipped=%d cursor=%q",
			state, processed, enqueued, replayed, skipped, cursor)
	}
	if stale, staleErr := repository.processPreparationBatch(ctx, firstLease, firstPayload, 2); staleErr != nil || stale.State != "queued" {
		t.Fatalf("stale predecessor preparation replay = %+v, %v", stale, staleErr)
	}
	t.Run("StageProjectionAuthorityLockInterleaving", func(t *testing.T) {
		exercisePreparationStageAuthorityLockInterleaving(t, ctx, pool, repository, coordinator,
			ownerSession, libraryID, binding.Binding.ID, first.Preparation.ID)
	})
	// Schema 61 deliberately takes fixed 250-row pages.  Add synthetic local
	// observations only after the preparation has finished: they exercise the
	// immutable scan witness used by the stage projector without changing the
	// source.prepare accounting fixture above.
	insertPreparationStageObjects(t, ctx, pool, binding.Binding.ID, libraryID, firstScan.ID, 247, "stage-250")
	seedPreparationStageMixedEvidence(t, ctx, pool, binding.Binding.ID, libraryID, firstScan.ID, ownerSession.User.ID)
	if _, err := repository.RecoverPreparationStageProjections(ctx, 20); err != nil {
		t.Fatalf("RecoverPreparationStageProjections(250) = %v", err)
	}
	stageLease, stagePayload := claimPreparationStageProjection(t, ctx, pool, first.Preparation.ID)
	if state, err := repository.ProcessPreparationStageProjectionBatch(ctx, stageLease, stagePayload); err != nil || state != "refreshing" {
		t.Fatalf("ProcessPreparationStageProjectionBatch(exact 250) = %q, %v", state, err)
	}
	var firstGeneration int64
	if err := pool.QueryRow(ctx, `SELECT dirty_generation FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&firstGeneration); err != nil {
		t.Fatal(err)
	}
	// Change the observed scan scope while the exact-250 continuation is leased.
	// Its stale generation must restart from the beginning, then publish only the
	// 251-object generation after its own terminal (one-row) page.
	insertPreparationStageObjects(t, ctx, pool, binding.Binding.ID, libraryID, firstScan.ID, 1, "stage-251")
	stageLease, stagePayload = claimPreparationStageProjection(t, ctx, pool, first.Preparation.ID)
	if state, err := repository.ProcessPreparationStageProjectionBatch(ctx, stageLease, stagePayload); err != nil || state != "refreshing" {
		t.Fatalf("ProcessPreparationStageProjectionBatch(dirty 251 first page) = %q, %v", state, err)
	}
	stageLease, stagePayload = claimPreparationStageProjection(t, ctx, pool, first.Preparation.ID)
	if state, err := repository.ProcessPreparationStageProjectionBatch(ctx, stageLease, stagePayload); err != nil || state != "clean" {
		t.Fatalf("ProcessPreparationStageProjectionBatch(dirty 251 terminal page) = %q, %v", state, err)
	}
	stages, err = coordinator.GetPreparationStages(ctx, ownerSession, binding.Binding.ID, first.Preparation.ID)
	// Counters are evidence, not a partition: the cached revision awaiting its
	// inspection job is already current and Timeline-visible, so it contributes
	// to both inspecting and catalogue_ready.
	if err != nil || stages.ProjectionState != "clean" || stages.Queued != 2 || stages.Cached != 2 || stages.Inspecting != 1 || stages.CatalogueReady != 2 || stages.Failed != 1 {
		t.Fatalf("GetPreparationStages(mixed evidence) = %+v, %v", stages, err)
	}
	var dirtyGeneration, observedGeneration int64
	var stageState string
	if err := pool.QueryRow(ctx, `SELECT projection_state,dirty_generation,observed_generation FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&stageState, &dirtyGeneration, &observedGeneration); err != nil || stageState != "clean" || dirtyGeneration <= firstGeneration || observedGeneration != dirtyGeneration {
		t.Fatalf("stage dirty-generation publication state=%q dirty=%d observed=%d initial=%d error=%v", stageState, dirtyGeneration, observedGeneration, firstGeneration, err)
	}
	t.Run("StageProjectionBulkStatementFence", func(t *testing.T) {
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer transaction.Rollback(ctx) //nolint:errcheck
		var epochBefore int64
		if err := transaction.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID).Scan(&epochBefore); err != nil {
			t.Fatal(err)
		}
		// This fixture prepares source inputs, not a captured derivative run.
		// Schema 97 keeps unrelated source changes outside that frozen cohort.
		var captured bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM carlina.library_derivative_preparation_states latest
			JOIN carlina.library_derivative_preparation_work_items work ON work.run_id=latest.latest_run_id
			WHERE latest.library_id=$1::uuid)`, libraryID).Scan(&captured); err != nil || captured {
			t.Fatalf("source-only fixture has captured derivative work=%t: %v", captured, err)
		}
		for statement := int64(1); statement <= 2; statement++ {
			result, err := transaction.Exec(ctx, `UPDATE carlina.source_objects
				SET etag=etag || '.stage-statement'
				WHERE source_binding_id=$1::uuid AND NOT is_collection`, binding.Binding.ID)
			if err != nil || result.RowsAffected() < 2 {
				t.Fatalf("bulk stage input update changed %d rows: %v", result.RowsAffected(), err)
			}
			var generation int64
			if err := transaction.QueryRow(ctx, `SELECT dirty_generation
				FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&generation); err != nil {
				t.Fatal(err)
			}
			if generation != dirtyGeneration+statement {
				t.Fatalf("bulk statement %d generation=%d, want %d", statement, generation, dirtyGeneration+statement)
			}
		}
		// A no-op still updates rows, but none of the projection inputs changed.
		if _, err := transaction.Exec(ctx, `UPDATE carlina.source_objects
			SET etag=etag WHERE source_binding_id=$1::uuid`, binding.Binding.ID); err != nil {
			t.Fatal(err)
		}
		var generation int64
		if err := transaction.QueryRow(ctx, `SELECT dirty_generation
			FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&generation); err != nil || generation != dirtyGeneration+2 {
			t.Fatalf("no-op generation=%d, want %d: %v", generation, dirtyGeneration+2, err)
		}
		var epochAfter int64
		if err := transaction.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID).Scan(&epochAfter); err != nil || epochAfter != epochBefore {
			t.Fatalf("uncaptured bulk derivative epoch=%d, want %d: %v", epochAfter, epochBefore, err)
		}
		// Rolling back preserves the original clean counts and generation for the
		// subsequent revocation/restoration and current-job interleaving checks.
	})
	t.Run("SelectionDecisionStatementFence", func(t *testing.T) {
		assertSelectionDecisionStatementFence(t, ctx, pool, coordinator, ownerSession, binding.Binding.ID, first.Preparation.ID, libraryID, dirtyGeneration)
	})
	// CurrentAssetSourceVisibilitySQL depends on the local binding creator's
	// membership. Revocation must invalidate the exact current preparation and
	// hide it; restoring that same authority may reopen only that current scope.
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=(SELECT created_by FROM carlina.source_bindings WHERE source_binding_id=$2::uuid)`, libraryID, binding.Binding.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.GetPreparationStages(ctx, ownerSession, binding.Binding.ID, first.Preparation.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPreparationStages(revoked local creator) = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=(SELECT created_by FROM carlina.source_bindings WHERE source_binding_id=$2::uuid)`, libraryID, binding.Binding.ID); err != nil {
		t.Fatal(err)
	}
	if stages, err := coordinator.GetPreparationStages(ctx, ownerSession, binding.Binding.ID, first.Preparation.ID); err != nil || stages.ProjectionState != "refreshing" || stages.CatalogueReady != 0 {
		t.Fatalf("GetPreparationStages(restored local creator) = %+v, %v", stages, err)
	}
	secondScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-2")
	if err != nil || secondScan.State != "completed" {
		t.Fatalf("ReconcileBatch(after terminal preparation) = %+v, %v", secondScan, err)
	}
	if _, err := coordinator.GetPreparationStages(ctx, ownerSession, binding.Binding.ID, first.Preparation.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPreparationStages(superseded scan) = %v, want ErrNotFound", err)
	}
	var staleState string
	if err := pool.QueryRow(ctx, `SELECT projection_state FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&staleState); err != nil || staleState != "stale" {
		t.Fatalf("superseded stage projection state=%q error=%v, want stale", staleState, err)
	}
	if _, err := repository.RecoverPreparationStageProjections(ctx, 10); err != nil {
		t.Fatalf("RecoverPreparationStageProjections(stale) = %v", err)
	}
	var staleJobID *string
	if err := pool.QueryRow(ctx, `SELECT active_job_id::text FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, first.Preparation.ID).Scan(&staleJobID); err != nil || staleJobID != nil {
		t.Fatalf("stale stage recovery job=%v error=%v, want nil", staleJobID, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, ownerSession, binding.Binding.ID)

	thirdScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-3")
	if err != nil || thirdScan.State != "completed" {
		t.Fatalf("ReconcileBatch(preparation frontier third) = %+v, %v", thirdScan, err)
	}
	second, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: thirdScan.ID}, "source-preparation-frontier-start-2")
	if err != nil || second.Created {
		t.Fatalf("StartPreparation(replay accounting) = %+v, %v", second, err)
	}
	secondJobID, secondPayload := sourcePreparationJob(t, ctx, pool, second.Preparation.ID)
	secondLease := claimExactPreparationJob(t, ctx, pool, secondJobID)
	batch, err = repository.processPreparationBatch(ctx, secondLease, secondPayload, 4)
	if err != nil || batch.State != "enqueued" {
		t.Fatalf("processPreparationBatch(replay accounting) = %+v, %v", batch, err)
	}
	state, processed, enqueued, replayed, skipped, _, _ = sourcePreparationState(t, ctx, pool, second.Preparation.ID)
	if state != "enqueued" || processed != 3 || enqueued != 0 || replayed != 3 || skipped != 0 {
		t.Fatalf("replay accounting state=%q processed=%d enqueued=%d replayed=%d skipped=%d",
			state, processed, enqueued, replayed, skipped)
	}

	fourthScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-4")
	if err != nil || fourthScan.State != "completed" {
		t.Fatalf("ReconcileBatch(preparation frontier fourth) = %+v, %v", fourthScan, err)
	}
	retryable, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: fourthScan.ID}, "source-preparation-frontier-retryable")
	if err != nil || retryable.Created {
		t.Fatalf("StartPreparation(retryable failure) = %+v, %v", retryable, err)
	}
	retryJobID, retryPayload := sourcePreparationJob(t, ctx, pool, retryable.Preparation.ID)
	retryLease := claimExactPreparationJob(t, ctx, pool, retryJobID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'running', started_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE preparation_id = $1::uuid`, retryable.Preparation.ID); err != nil {
		t.Fatal(err)
	}
	failedJob, err := repository.failPreparation(ctx, retryLease, jobs.Failure{
		Code: "source.prepare_test", Message: "retryable integration fault", Retryable: true,
	})
	if err != nil || failedJob.State != jobs.StateQueued {
		t.Fatalf("FailPreparation(retryable) = %+v, %v", failedJob, err)
	}
	state, processed, enqueued, replayed, skipped, cursor, continuationID = sourcePreparationState(t, ctx, pool, retryable.Preparation.ID)
	if state != "queued" || processed != 0 || enqueued != 0 || replayed != 0 || skipped != 0 || cursor != "" || continuationID != retryJobID {
		t.Fatalf("retryable reset state=%q processed=%d enqueued=%d replayed=%d skipped=%d cursor=%q job=%q",
			state, processed, enqueued, replayed, skipped, cursor, continuationID)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at = clock_timestamp() WHERE job_id = $1::uuid`, retryJobID); err != nil {
		t.Fatal(err)
	}
	retryLease = claimExactPreparationJob(t, ctx, pool, retryJobID)
	batch, err = repository.processPreparationBatch(ctx, retryLease, retryPayload, 4)
	if err != nil || batch.State != "enqueued" {
		t.Fatalf("processPreparationBatch(reclaimed retryable) = %+v, %v", batch, err)
	}

	fifthScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-5")
	if err != nil || fifthScan.State != "completed" {
		t.Fatalf("ReconcileBatch(preparation frontier fifth) = %+v, %v", fifthScan, err)
	}
	offline, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: fifthScan.ID}, "source-preparation-frontier-offline")
	if err != nil || offline.Created {
		t.Fatalf("StartPreparation(offline store) = %+v, %v", offline, err)
	}
	offlineJobID, offlinePayload := sourcePreparationJob(t, ctx, pool, offline.Preparation.ID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.stores SET state = 'offline'
		WHERE store_id = (SELECT derivative_store_id FROM carlina.libraries WHERE library_id = $1::uuid)`, libraryID); err != nil {
		t.Fatal(err)
	}
	offlineLease := claimExactPreparationJob(t, ctx, pool, offlineJobID)
	if _, err := repository.processPreparationBatch(ctx, offlineLease, offlinePayload, 4); !errors.Is(err, ErrConflict) {
		t.Fatalf("processPreparationBatch(offline store) = %v, want ErrConflict", err)
	}
	state, processed, enqueued, replayed, skipped, cursor, continuationID = sourcePreparationState(t, ctx, pool, offline.Preparation.ID)
	if state != "queued" || processed != 0 || enqueued != 0 || replayed != 0 || skipped != 0 || cursor != "" || continuationID != offlineJobID {
		t.Fatalf("offline preparation advanced state=%q processed=%d enqueued=%d replayed=%d skipped=%d cursor=%q job=%q",
			state, processed, enqueued, replayed, skipped, cursor, continuationID)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.stores SET state = 'active'
		WHERE store_id = (SELECT derivative_store_id FROM carlina.libraries WHERE library_id = $1::uuid)`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.CancelPreparation(ctx, ownerSession, binding.Binding.ID, offline.Preparation.ID,
		"source-preparation-frontier-offline-cancel"); err != nil {
		t.Fatal(err)
	}
	offlineRetry, err := coordinator.RetryPreparation(ctx, ownerSession, binding.Binding.ID, offline.Preparation.ID,
		"source-preparation-frontier-offline-retry")
	if err != nil || offlineRetry.State != "queued" || offlineRetry.RunRevision != 2 ||
		offlineRetry.ProcessedCount != 0 || offlineRetry.EnqueuedCount != 0 ||
		offlineRetry.ReplayedCount != 0 || offlineRetry.SkippedCount != 0 {
		t.Fatalf("RetryPreparation(offline) = %+v, %v", offlineRetry, err)
	}
	if _, err := coordinator.CancelPreparation(ctx, ownerSession, binding.Binding.ID, offline.Preparation.ID,
		"source-preparation-frontier-offline-retry-cancel"); err != nil {
		t.Fatal(err)
	}

	sixthScan, err := coordinator.ReconcileBatch(ctx, ownerSession, binding.Binding.ID, "source-preparation-frontier-scan-6")
	if err != nil || sixthScan.State != "completed" {
		t.Fatalf("ReconcileBatch(preparation frontier sixth) = %+v, %v", sixthScan, err)
	}
	selectionCancelled, err := coordinator.StartPreparation(ctx, ownerSession, binding.Binding.ID,
		StartPreparationInput{ScanID: sixthScan.ID}, "source-preparation-frontier-selection-cancel")
	if err != nil || selectionCancelled.Created {
		t.Fatalf("StartPreparation(selection cancellation) = %+v, %v", selectionCancelled, err)
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, ownerSession, binding.Binding.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{
			Name: "Preparation cancellation", DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded,
		}}, "source-preparation-frontier-selection-policy")
	if err != nil || !policy.Created {
		t.Fatalf("CreateSelectionPolicy(preparation cancellation) = %+v, %v", policy, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, ownerSession, binding.Binding.ID, policy.Policy.ID,
		"source-preparation-frontier-selection-activate"); err != nil {
		t.Fatal(err)
	}
	state, _, _, _, _, _, _ = sourcePreparationState(t, ctx, pool, selectionCancelled.Preparation.ID)
	if state != "cancelled" {
		t.Fatalf("selection activation preparation state=%q, want cancelled", state)
	}
}

func cancelLatestPreparation(t *testing.T, ctx context.Context, coordinator *Coordinator,
	session identity.Session, bindingID string,
) {
	t.Helper()
	preparation, err := coordinator.GetLatestPreparation(ctx, session, bindingID)
	if err != nil {
		t.Fatal(err)
	}
	if preparation.State != "queued" && preparation.State != "running" {
		return
	}
	if _, err := coordinator.CancelPreparation(ctx, session, bindingID, preparation.ID,
		"source-integration-auto-preparation-cancel"); err != nil {
		t.Fatalf("CancelPreparation(auto) = %v", err)
	}
}

func assertSourcePreparationJobCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	preparationID string, want int,
) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.jobs
		WHERE queue='source' AND kind='source.prepare' AND payload->>'preparation_id'=$1`, preparationID).Scan(&count); err != nil || count != want {
		t.Fatalf("source preparation jobs=%d error=%v, want %d", count, err, want)
	}
}

func sourcePreparationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, preparationID string) (string, PreparationJob) {
	t.Helper()
	var jobID string
	var payload []byte
	if err := pool.QueryRow(ctx, `
		SELECT job.job_id::text, job.payload
		FROM carlina.source_preparations AS preparation
		JOIN carlina.jobs AS job ON job.job_id = preparation.prepare_job_id
		WHERE preparation.preparation_id = $1::uuid`, preparationID).Scan(&jobID, &payload); err != nil {
		t.Fatal(err)
	}
	var decoded PreparationJob
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	return jobID, decoded
}

func claimExactPreparationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) jobs.Lease {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	const workerID = "source-preparation-integration"
	var lease jobs.Lease
	var attempt int16
	if err := transaction.QueryRow(ctx, `
		UPDATE carlina.jobs
		SET state = 'running', attempt_count = attempt_count + 1, lease_owner = $2,
			lease_token = gen_random_uuid(), lease_expires_at = clock_timestamp() + interval '30 seconds',
			started_at = COALESCE(started_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND queue = 'source' AND kind = 'source.prepare' AND state = 'queued'
		RETURNING job_id::text, lease_owner, lease_token::text, attempt_count`, jobID, workerID).Scan(
		&lease.JobID, &lease.WorkerID, &lease.Token, &attempt,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.job_attempts (job_id, attempt_number, worker_id, lease_token)
		VALUES ($1::uuid, $2, $3, $4::uuid)`, lease.JobID, attempt, lease.WorkerID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return lease
}

func insertPreparationStageObjects(t *testing.T, ctx context.Context, pool *pgxpool.Pool, bindingID, libraryID, scanID string, count int, prefix string) {
	t.Helper()
	command, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, library_id, external_id, identity_kind, path, name, is_collection,
			media_type, etag, content_length, modified_at, state, seen_scan_id
		)
		SELECT $1::uuid,$2::uuid,$4||':'||series::text,'local_statx','/'||$4||'-'||series::text||'.jpg',
			$4||'-'||series::text||'.jpg',FALSE,'image/jpeg','"'||$4||'-'||series::text||'"',1,
			clock_timestamp(),'active',$3::uuid
		FROM generate_series(1,$5) AS series`, bindingID, libraryID, scanID, prefix, count)
	if err != nil || command.RowsAffected() != int64(count) {
		t.Fatalf("insert preparation stage objects count=%d rows=%d error=%v", count, command.RowsAffected(), err)
	}
}

// seedPreparationStageMixedEvidence builds real source-backed current revisions;
// it does not shortcut the visibility predicate with a made-up stage row.
func seedPreparationStageMixedEvidence(t *testing.T, ctx context.Context, pool *pgxpool.Pool, bindingID, libraryID, scanID, userID string) {
	t.Helper()
	type materialization struct{ objectID, assetID, materializationID string }
	rows, err := pool.Query(ctx, `SELECT materialization.source_object_id::text,materialization.asset_id::text,materialization.materialization_id::text FROM carlina.source_materializations materialization JOIN carlina.source_objects object ON object.source_object_id=materialization.source_object_id WHERE object.source_binding_id=$1::uuid AND object.seen_scan_id=$2::uuid ORDER BY object.path`, bindingID, scanID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var values []materialization
	for rows.Next() {
		var value materialization
		if err := rows.Scan(&value.objectID, &value.assetID, &value.materializationID); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil || len(values) != 3 {
		t.Fatalf("mixed evidence source materializations=%d error=%v, want 3", len(values), err)
	}
	promote := func(value materialization, inspectionState string) {
		var storeID, blobID, inspectionID, revisionID string
		if err := pool.QueryRow(ctx, `SELECT derivative_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'cache','stage-mixed/'||gen_random_uuid()::text,lpad(md5(gen_random_uuid()::text),64,'a'),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID).Scan(&blobID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,finished_at) VALUES('media','media.inspect','{}'::jsonb,$1,CASE WHEN $1='succeeded' THEN clock_timestamp() ELSE NULL END) RETURNING job_id::text`, inspectionState).Scan(&inspectionID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,source_modified_at,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT $1::uuid,$2::uuid,$3::uuid,COALESCE(max(revision_number),0)+1,object.name,object.modified_at,'image/jpeg',1,repeat('b',64),'ready',1,1,1,1,1,'stage-fixture',clock_timestamp(),$4::uuid FROM carlina.source_objects object LEFT JOIN carlina.asset_revisions revision ON revision.asset_id=$1::uuid WHERE object.source_object_id=$5::uuid GROUP BY object.name,object.modified_at RETURNING revision_id::text`, value.assetID, libraryID, blobID, inspectionID, value.objectID).Scan(&revisionID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, value.assetID, revisionID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.source_materializations SET state='cached',cache_blob_id=$2::uuid,revision_id=$3::uuid,inspection_job_id=$4::uuid,completed_at=clock_timestamp() WHERE materialization_id=$1::uuid`, value.materializationID, blobID, revisionID, inspectionID); err != nil {
			t.Fatal(err)
		}
	}
	promote(values[1], "queued")
	// The fourth selected object receives a complete source asset/materialization
	// witness, including a succeeded inspection and current revision.
	var objectID, assetID, matJobID, matID string
	if err := pool.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_objects WHERE source_binding_id=$1::uuid AND path='/stage-250-1.jpg'`, bindingID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, objectID, bindingID, libraryID, assetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,finished_at) VALUES('source','source.materialize','{}'::jsonb,'succeeded',clock_timestamp()) RETURNING job_id::text`).Scan(&matJobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,source_name,source_modified_at,source_binding_id,selection_policy_id,selection_generation,selection_digest) SELECT object.source_object_id,$2::uuid,$3::uuid,$4::uuid,$5::uuid,object.etag,object.content_length,object.media_type,object.name,object.modified_at,object.source_binding_id,binding.active_policy_id,binding.selection_generation,policy.definition_digest FROM carlina.source_objects object JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE object.source_object_id=$1::uuid RETURNING materialization_id::text`, objectID, assetID, libraryID, userID, matJobID).Scan(&matID); err != nil {
		t.Fatal(err)
	}
	promote(materialization{objectID: objectID, assetID: assetID, materializationID: matID}, "succeeded")
	var failedObjectID, failedAssetID, failedJobID string
	if err := pool.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_objects WHERE source_binding_id=$1::uuid AND path='/stage-250-2.jpg'`, bindingID).Scan(&failedObjectID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&failedAssetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, failedObjectID, bindingID, libraryID, failedAssetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,finished_at) VALUES('source','source.materialize','{}'::jsonb,'succeeded',clock_timestamp()) RETURNING job_id::text`).Scan(&failedJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,source_name,source_modified_at,source_binding_id,selection_policy_id,selection_generation,selection_digest,state,failure_code,completed_at) SELECT object.source_object_id,$2::uuid,$3::uuid,$4::uuid,$5::uuid,object.etag,object.content_length,object.media_type,object.name,object.modified_at,object.source_binding_id,binding.active_policy_id,binding.selection_generation,policy.definition_digest,'failed','stage.fixture',clock_timestamp() FROM carlina.source_objects object JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE object.source_object_id=$1::uuid`, failedObjectID, failedAssetID, libraryID, userID, failedJobID); err != nil {
		t.Fatal(err)
	}
}

func claimPreparationStageProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, preparationID string) (jobs.Lease, PreparationStageProjectionJob) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	const workerID = "source-preparation-stage-integration"
	var lease jobs.Lease
	var payload []byte
	var attempt int16
	if err := transaction.QueryRow(ctx, `
		UPDATE carlina.jobs AS job SET state='running',attempt_count=attempt_count+1,lease_owner=$2,
			lease_token=gen_random_uuid(),lease_expires_at=clock_timestamp()+interval '30 seconds',
			started_at=COALESCE(started_at,clock_timestamp()),updated_at=clock_timestamp()
		FROM carlina.source_preparation_stage_projections projection
		WHERE projection.preparation_id=$1::uuid AND job.job_id=projection.active_job_id
			AND job.queue='source' AND job.kind='source.preparation_stage_projection' AND job.state='queued'
		RETURNING job.job_id::text,job.lease_owner,job.lease_token::text,job.attempt_count,job.payload`, preparationID, workerID).
		Scan(&lease.JobID, &lease.WorkerID, &lease.Token, &attempt, &payload); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token) VALUES($1::uuid,$2,$3,$4::uuid)`, lease.JobID, attempt, lease.WorkerID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var decoded PreparationStageProjectionJob
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	return lease, decoded
}

// exercisePreparationStageAuthorityLockInterleaving proves the stage projector
// does not acquire membership/provider locks after taking its projection row.
// The authority transaction keeps the binding creator's membership locked while
// the real projector runs, then commits revocation through the schema-61 trigger
// only after the old-truth pass has released the projection.
func exercisePreparationStageAuthorityLockInterleaving(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	repository *Repository, coordinator *Coordinator, ownerSession identity.Session, libraryID, bindingID, preparationID string,
) {
	t.Helper()
	recovered, err := repository.RecoverPreparationStageProjections(ctx, 10)
	if err != nil || recovered < 1 {
		t.Fatalf("RecoverPreparationStageProjections(authority lock) = %d, %v; want the target queued job", recovered, err)
	}
	lease, payload := claimPreparationStageProjection(t, ctx, pool, preparationID)
	if lease.JobID == "" || payload.PreparationID != preparationID || payload.Generation < 1 || payload.Sequence < 1 {
		t.Fatalf("claimed stage projector = lease=%+v payload=%+v", lease, payload)
	}

	authorityTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer authorityTransaction.Rollback(ctx) //nolint:errcheck
	var lockedMembershipUserID string
	if err := authorityTransaction.QueryRow(ctx, `
		SELECT membership.user_id::text
		FROM carlina.library_memberships AS membership
		JOIN carlina.source_bindings AS binding
		  ON binding.library_id = membership.library_id
		WHERE binding.source_binding_id = $1::uuid
		  AND membership.user_id = binding.created_by
		  AND membership.library_id = $2::uuid
		FOR UPDATE OF membership`, bindingID, libraryID).Scan(&lockedMembershipUserID); err != nil {
		t.Fatalf("lock source creator membership = %v", err)
	}
	if lockedMembershipUserID != ownerSession.User.ID {
		t.Fatalf("locked source creator membership user=%q, want owner %q", lockedMembershipUserID, ownerSession.User.ID)
	}

	projectorContext, cancelProjector := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProjector()
	type projectorResult struct {
		state string
		err   error
	}
	projectorDone := make(chan projectorResult, 1)
	go func() {
		state, processErr := repository.ProcessPreparationStageProjectionBatch(projectorContext, lease, payload)
		projectorDone <- projectorResult{state: state, err: processErr}
	}()
	var result projectorResult
	select {
	case result = <-projectorDone:
	case <-projectorContext.Done():
		t.Fatalf("ProcessPreparationStageProjectionBatch waited on membership lock while authority row remained held: %v", projectorContext.Err())
	}
	if result.err != nil || result.state != "clean" {
		t.Fatalf("ProcessPreparationStageProjectionBatch(locked authority) = %q, %v; want clean before revocation", result.state, result.err)
	}

	if _, err := authorityTransaction.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state='revoked', revoked_at=clock_timestamp()
		WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, lockedMembershipUserID); err != nil {
		t.Fatalf("revoke locked source creator membership = %v", err)
	}
	if err := authorityTransaction.Commit(ctx); err != nil {
		t.Fatalf("commit source creator membership revocation = %v", err)
	}

	var projectionState string
	var activeJobID, cursorSourceObjectID *string
	var queued, cached, inspecting, catalogueReady, failed int64
	if err := pool.QueryRow(ctx, `
		SELECT projection_state, active_job_id::text, cursor_source_object_id::text,
			queued_count, cached_count, inspecting_count, catalogue_ready_count, failed_count
		FROM carlina.source_preparation_stage_projections
		WHERE preparation_id=$1::uuid`, preparationID).Scan(
		&projectionState, &activeJobID, &cursorSourceObjectID, &queued, &cached, &inspecting, &catalogueReady, &failed,
	); err != nil {
		t.Fatal(err)
	}
	if projectionState != "stale" || activeJobID != nil || cursorSourceObjectID != nil ||
		queued != 0 || cached != 0 || inspecting != 0 || catalogueReady != 0 || failed != 0 {
		t.Fatalf("revoked source stage projection = state=%q job=%v cursor=%v queued=%d cached=%d inspecting=%d catalogue_ready=%d failed=%d; want stale and non-enumerable",
			projectionState, activeJobID, cursorSourceObjectID, queued, cached, inspecting, catalogueReady, failed)
	}
	var projectorJobState string
	var projectorJobResult string
	if err := pool.QueryRow(ctx, `
		SELECT state, COALESCE(result, '{}'::jsonb)::text
		FROM carlina.jobs WHERE job_id=$1::uuid`, lease.JobID).Scan(&projectorJobState, &projectorJobResult); err != nil {
		t.Fatal(err)
	}
	var decodedProjectorResult struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(projectorJobResult), &decodedProjectorResult); err != nil ||
		projectorJobState != string(jobs.StateSucceeded) || decodedProjectorResult.State != "clean" {
		t.Fatalf("authority-lock projector job = state=%q result=%s; want terminal clean", projectorJobState, projectorJobResult)
	}
	if recovered, err := repository.RecoverPreparationStageProjections(ctx, 10); err != nil || recovered != 0 {
		t.Fatalf("RecoverPreparationStageProjections(stale authority-lock scope) = %d, %v; want zero", recovered, err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state='active', revoked_at=NULL
		WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, lockedMembershipUserID); err != nil {
		t.Fatalf("restore source creator membership = %v", err)
	}
	reopened, err := coordinator.GetPreparationStages(ctx, ownerSession, bindingID, preparationID)
	if err != nil || reopened.ProjectionState != "refreshing" || reopened.Queued != 0 || reopened.Cached != 0 ||
		reopened.Inspecting != 0 || reopened.CatalogueReady != 0 || reopened.Failed != 0 {
		t.Fatalf("GetPreparationStages(restored authority-lock scope) = %+v, %v; want only current scope refreshing with zero counters", reopened, err)
	}
}

func sourcePreparationState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, preparationID string) (
	state string, processed, enqueued, replayed, skipped int64, cursor, jobID string,
) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		SELECT state, processed_count, enqueued_count, replayed_count, skipped_count,
			COALESCE(cursor_source_object_id::text, ''), prepare_job_id::text
		FROM carlina.source_preparations WHERE preparation_id = $1::uuid`, preparationID).Scan(
		&state, &processed, &enqueued, &replayed, &skipped, &cursor, &jobID,
	); err != nil {
		t.Fatal(err)
	}
	return state, processed, enqueued, replayed, skipped, cursor, jobID
}

func markSourceIntegrationRevisionReady(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'ready', source_width = 1, source_height = 1, width = 1, height = 1,
			orientation = 1, inspection_version = 'source-integration-v1',
			inspection_error_code = NULL, inspected_at = clock_timestamp()
		WHERE revision_id = $1::uuid AND state = 'pending_metadata'
	`, revisionID); err != nil {
		t.Fatal(err)
	}
}

func assertSourceIntegrationCachedOriginal(t *testing.T, ctx context.Context, browser *catalog.BrowserCatalog,
	userID, assetID string, want []byte, visible bool,
) {
	t.Helper()
	delivery, err := browser.OpenOriginal(ctx, userID, assetID, catalog.ByteRange{})
	if !visible {
		if !errors.Is(err, catalog.ErrNotFound) {
			t.Fatalf("OpenOriginal(stale local cached source) = %+v, %v; want ErrNotFound", delivery, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	observed, readErr := io.ReadAll(delivery.Reader)
	closeErr := delivery.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(observed, want) {
		t.Fatalf("OpenOriginal(current local cached source) bytes=%v read=%v close=%v", observed, readErr, closeErr)
	}
}

type integrationDAV struct {
	mu                         sync.Mutex
	generation                 int
	materializationModifiedAt  *time.Time
	materializationModifiedSet bool
	listingModifiedAt          *time.Time
	recoveryDirectories        int
}

var integrationOriginalBytes = []byte{0xff, 0x0a, 1, 2, 3, 4, 5, 6, 7, 8}
var integrationDAVModifiedAt = time.Date(2024, time.February, 29, 23, 59, 59, 0, time.UTC)
var localIntegrationOriginalBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 1, 2, 3, 4, 5}
var localIntegrationMutatedBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 1, 2, 3, 4, 6}
var localIntegrationExcludedBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 6, 5, 4, 3, 2}
var localIntegrationReplacementBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 7, 7, 7, 7, 7}

func (dav *integrationDAV) setGeneration(generation int) {
	dav.mu.Lock()
	defer dav.mu.Unlock()
	dav.generation = generation
}

func (dav *integrationDAV) setMaterializationModifiedAt(value *time.Time) {
	dav.mu.Lock()
	defer dav.mu.Unlock()
	dav.materializationModifiedSet = true
	if value == nil {
		dav.materializationModifiedAt = nil
		return
	}
	copy := value.Round(0).UTC()
	dav.materializationModifiedAt = &copy
}

func (dav *integrationDAV) setListingWitness(modifiedAt *time.Time, recoveryDirectories int) {
	dav.mu.Lock()
	defer dav.mu.Unlock()
	dav.listingModifiedAt = nil
	if modifiedAt != nil {
		copy := modifiedAt.UTC()
		dav.listingModifiedAt = &copy
	}
	dav.recoveryDirectories = recoveryDirectories
}

func (dav *integrationDAV) ListDAVDirectory(_ context.Context, _, _ string, _ []byte,
	directory string) ([]nextcloud.DAVEntry, error) {
	dav.mu.Lock()
	generation := dav.generation
	var listingModifiedAt *time.Time
	if dav.listingModifiedAt != nil {
		copy := *dav.listingModifiedAt
		listingModifiedAt = &copy
	}
	recoveryDirectories := dav.recoveryDirectories
	dav.mu.Unlock()
	if generation == 1 {
		if recoveryDirectories > 0 && strings.HasPrefix(directory, "/Photos/Recovery") {
			parts := strings.Split(directory, "/")
			ordinal, err := strconv.Atoi(strings.TrimPrefix(parts[len(parts)-1], "Recovery"))
			if err == nil && ordinal >= 0 && ordinal < recoveryDirectories {
				entries := []nextcloud.DAVEntry{{Path: directory, Name: fmt.Sprintf("Recovery%d", ordinal), FileID: fmt.Sprintf("recovery-%d", ordinal), IsCollection: true}}
				if ordinal+1 < recoveryDirectories {
					entries = append(entries, nextcloud.DAVEntry{Path: fmt.Sprintf("%s/Recovery%d", directory, ordinal+1), Name: fmt.Sprintf("Recovery%d", ordinal+1), FileID: fmt.Sprintf("recovery-%d", ordinal+1), IsCollection: true})
				}
				return entries, nil
			}
		}

		switch directory {
		case "/Photos":
			originalLength := int64(len(integrationOriginalBytes))
			entries := []nextcloud.DAVEntry{
				{Path: "/Photos", Name: "Photos", FileID: "100", IsCollection: true},
				{Path: "/Photos/carlina.jxl", Name: "carlina.jxl", FileID: "101", ETag: `"101-v1"`,
					MediaType: "image/jxl", ContentLength: &originalLength, ModifiedAt: listingModifiedAt},
				{Path: "/Photos/Nested", Name: "Nested", FileID: "102", IsCollection: true},
				{Path: "/Photos/readme.txt", Name: "readme.txt", FileID: "199", MediaType: "text/plain"},
			}
			if recoveryDirectories > 0 {
				entries = append(entries, nextcloud.DAVEntry{Path: "/Photos/Recovery0", Name: "Recovery0", FileID: "recovery-0", IsCollection: true})
			}

			for index := 1; index <= 9; index++ {
				name := "Folder" + strconv.Itoa(index)
				entries = append(entries, nextcloud.DAVEntry{
					Path: "/Photos/" + name, Name: name, FileID: strconv.Itoa(200 + index), IsCollection: true,
				})
			}
			return entries, nil
		case "/Photos/Nested":
			return []nextcloud.DAVEntry{
				{Path: "/Photos/Nested", Name: "Nested", FileID: "102", IsCollection: true},
				{Path: "/Photos/Nested/photo.jpg", Name: "photo.jpg", FileID: "103", MediaType: "image/jpeg"},
			}, nil
		default:
			if strings.HasPrefix(directory, "/Photos/Folder") {
				name := strings.TrimPrefix(directory, "/Photos/")
				return []nextcloud.DAVEntry{{Path: directory, Name: name, FileID: "folder-" + name, IsCollection: true}}, nil
			}
		}
	}
	if generation == 2 && directory == "/Photos" {
		originalLength := int64(len(integrationOriginalBytes))
		return []nextcloud.DAVEntry{
			{Path: "/Photos", Name: "Photos", FileID: "100", IsCollection: true},
			{Path: "/Photos/renamed.jxl", Name: "renamed.jxl", FileID: "101", ETag: `"101-v1"`,
				MediaType: "image/jxl", ContentLength: &originalLength},
		}, nil
	}
	if generation == 3 {
		return nil, nextcloud.ErrUnauthorized
	}
	if generation == 4 && directory == "/Photos" {
		entries := make([]nextcloud.DAVEntry, 0, 10001)
		entries = append(entries, nextcloud.DAVEntry{Path: "/Photos", Name: "Photos", FileID: "100", IsCollection: true})
		for index := 0; index < 10000; index++ {
			name := fmt.Sprintf("image-%05d.jxl", index)
			entries = append(entries, nextcloud.DAVEntry{
				Path: "/Photos/" + name, Name: name, FileID: fmt.Sprintf("large-%05d", index), MediaType: "image/jxl",
			})
		}
		return entries, nil
	}
	return nil, nextcloud.ErrDAVNotFound
}

func (dav *integrationDAV) OpenDAVFile(_ context.Context, _, _ string, _ []byte,
	input nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	dav.mu.Lock()
	generation := dav.generation
	modifiedSet := dav.materializationModifiedSet
	var modifiedAt *time.Time
	if dav.materializationModifiedAt != nil {
		copy := *dav.materializationModifiedAt
		modifiedAt = &copy
	}
	dav.mu.Unlock()
	if generation == 3 {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrUnauthorized
	}
	if generation == 6 {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVForbidden
	}
	if generation == 7 {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVNotFound
	}
	if generation == 5 {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVPrecondition
	}
	if input.ExpectedETag != `"101-v1"` || input.ExpectedBytes != int64(len(integrationOriginalBytes)) ||
		(input.Path != "/Photos/carlina.jxl" && input.Path != "/Photos/renamed.jxl") {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVPrecondition
	}
	content := integrationOriginalBytes
	status := http.StatusOK
	contentRange := ""
	if input.Range == "bytes=2-5" {
		content = integrationOriginalBytes[2:6]
		status = http.StatusPartialContent
		contentRange = "bytes 2-5/10"
	}
	responseLength := int64(len(content))
	if input.Method == http.MethodHead {
		content = nil
	}
	if !modifiedSet {
		copy := integrationDAVModifiedAt
		modifiedAt = &copy
	}
	return nextcloud.DAVFileResponse{
		StatusCode: status, Body: io.NopCloser(bytes.NewReader(content)), ContentLength: responseLength,
		TotalLength: int64(len(integrationOriginalBytes)), ContentRange: contentRange,
		MediaType: "image/jxl", ETag: `"101-v1"`, LastModified: modifiedAt,
	}, nil
}

func objectIDByExternal(t *testing.T, objects []Object, externalID string) string {
	t.Helper()
	for _, object := range objects {
		if object.ExternalID == externalID {
			return object.ID
		}
	}
	t.Fatalf("external object %s not found in %+v", externalID, objects)
	return ""
}

// cacheSourceForTest commits a source stream to the store and attaches it.
func cacheSourceForTest(ctx context.Context, repository *catalog.Repository, store storage.ObjectStore,
	lease jobs.Lease, request catalog.SourceCacheRequest, source io.ReadCloser,
) (catalog.SourceCacheResult, error) {
	defer source.Close() //nolint:errcheck
	staged, err := store.Stage(ctx, source, request.Bytes)
	if err != nil {
		return catalog.SourceCacheResult{}, err
	}
	defer store.Abort(context.WithoutCancel(ctx), staged) //nolint:errcheck
	key, err := storage.CacheObjectKey(request.LibraryID, staged.SHA256)
	if err != nil {
		return catalog.SourceCacheResult{}, err
	}
	object, err := store.Commit(ctx, staged, key)
	if err != nil {
		return catalog.SourceCacheResult{}, err
	}
	return repository.AttachSourceCache(ctx, lease, catalog.CachedSource{
		SourceCacheRequest: request, ObjectKey: object.Key, SHA256: staged.SHA256,
	})
}
