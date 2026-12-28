//go:build integration

package source

import (
	"bytes"
	"context"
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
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
	var storeID, previewStoreID, libraryID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		"source.original."+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	previewStoreKey := "source.cache." + suffix
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		previewStoreKey).Scan(&previewStoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibrary(ctx, pool,
		"source."+suffix, "Source integration", storeID, previewStoreID); insertErr != nil {
		t.Fatal(insertErr)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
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
	server := saveNextcloudServer(t, ctx, pool, identities, remoteURL)
	flow, browserSecret, err := identities.CreateNextcloudFlow(ctx, &session, server,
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
	connector, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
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
	}
	exerciseDAVRevocationCancellation(t, ctx, pool, coordinator, session, connector.ID, storeID,
		previewStoreID, created.Grant.ID, suffix)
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
	adminIssued, err := identities.AuthenticateLocal(ctx, "admin."+suffix, adminPassword,
		"source integration", "source-integration")
	if err != nil {
		t.Fatal(err)
	}
	_, err = identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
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

	dav.setGeneration(2)
	scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch(second) = %+v, %v", scan, err)
	}
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 1 || objects[0].Path != "/Photos/renamed.jxl" || objects[0].ID != firstID {
		t.Fatalf("ListObjects(after move/removal) = %+v, %v", objects, err)
	}
	dav.setGeneration(5)
	if _, err := coordinator.OpenOriginal(ctx, session, created.Grant.ID, firstID,
		OriginalRequest{Method: http.MethodGet}); !errors.Is(err, ErrChanged) {
		t.Fatalf("OpenOriginal(changed ETag) = %v", err)
	}
	// The next scan finds out what has become of the file.
	objects, err = coordinator.ListObjects(ctx, session, created.Grant.ID, 100)
	if err != nil || len(objects) != 1 || objects[0].ID != firstID {
		t.Fatalf("a download that failed hid a photo = %+v, %v", objects, err)
	}
	dav.setGeneration(2)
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
	replacementPurpose, err := credentialpurpose.NextcloudConnector(created.Grant.ConnectorAccountID)
	if err != nil {
		t.Fatal(err)
	}
	replacementPassword := []byte("source integration replacement app password")
	replacementNonce, replacementCiphertext, err := cipher.Seal(replacementPurpose, replacementPassword)
	clearBytes(replacementPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials
			(connector_account_id, secret_kind, nonce, ciphertext, state)
		VALUES ($1::uuid, 'app_password', $2, $3, 'active')`,
		created.Grant.ConnectorAccountID, replacementNonce, replacementCiphertext); err != nil {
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
	if err := repository.rejectOriginalPassword(ctx, staleObjectTarget, testDAVBinding{}); err != nil {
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
	dav.setGeneration(4)
	largeStarted := time.Now()
	scan, err = coordinator.ReconcileBatch(ctx, session, created.Grant.ID, "source-integration")
	if err != nil || scan.State != "completed" || scan.ObjectsSeen != 10001 {
		t.Fatalf("ReconcileBatch(10k flat directory) = %+v, %v", scan, err)
	}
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
	adminSession, err := identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	adminGrants, err := coordinator.ListGrants(ctx, adminSession)
	if err != nil || len(adminGrants) != 0 {
		t.Fatalf("admin connector isolation grants = %+v, %v", adminGrants, err)
	}
	if err := identities.RevokeMembership(ctx, admin.ID, libraryID, contributor.ID, "source-integration"); err != nil {
		t.Fatal(err)
	}
	assertDAVGrantState(t, ctx, pool, created.Grant.ID, "revoked")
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
	coordinator *Coordinator, session identity.Session, connectorID, originalStoreID, previewStoreID,
	mainBindingID, suffix string,
) {
	t.Helper()
	var libraryID string
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibrary(ctx, pool,
		"source.revoke."+suffix, "DAV revocation integration", originalStoreID, previewStoreID); insertErr != nil {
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
	roots, err := LoadLocalRoots(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots,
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
	if err := os.WriteFile(filepath.Join(selectedRoot, "chosen", "later.jpg"), localIntegrationOriginalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	selectedScan, err = coordinator.ReconcileBatch(ctx, adminSession, selected.Binding.ID, "source-local-selected-descendant-child")
	if err != nil || selectedScan.State != "completed" || selectedScan.ObjectsSeen != 3 {
		t.Fatalf("ReconcileBatch(selected descendant child arrival) = %+v, %v", selectedScan, err)
	}
	selectedObjects, err = coordinator.ListObjects(ctx, adminSession, selected.Binding.ID, 20)
	if err != nil || len(selectedObjects) != 2 || selectedObjects[0].Path != "/chosen/keep.jpg" || selectedObjects[1].Path != "/chosen/later.jpg" {
		t.Fatalf("ListObjects(selected descendant after child arrival) = %+v, %v", selectedObjects, err)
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

	assertListed := func(when string) {
		t.Helper()
		if objects, listErr := coordinator.ListObjects(ctx, adminSession, created.Binding.ID, 20); listErr != nil || len(objects) != 2 {
			t.Fatalf("ListObjects(%s) = %+v, %v; want both photos", when, objects, listErr)
		}
	}
	// The drive goes away and comes back. Nobody restarts anything.
	away := filepath.Join(t.TempDir(), "away")
	if err := os.Rename(root, away); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-away"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReconcileBatch(no folder) = %v, want ErrNotFound", err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-away"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReconcileBatch(empty place of the drive) = %v, want ErrNotFound", err)
	}
	assertListed("drive away")
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(away, root); err != nil {
		t.Fatal(err)
	}
	// The next scan spans more than one batch. Meanwhile somebody puts a symbolic
	// link in the place of a folder.
	for index := 0; index < maximumDirectoriesPerBatch+1; index++ {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("verify-%02d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	partialScan, err := coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-back")
	if err != nil || partialScan.State != "running" || partialScan.PendingDirectories == 0 {
		t.Fatalf("ReconcileBatch(first part) = %+v, %v", partialScan, err)
	}
	assertListed("half a scan")
	var pendingPaths []string
	if err := pool.QueryRow(ctx, `SELECT pending_paths FROM carlina.source_scans WHERE scan_id = $1::uuid`, partialScan.ID).
		Scan(&pendingPaths); err != nil || len(pendingPaths) == 0 {
		t.Fatalf("pending paths = %+v, %v", pendingPaths, err)
	}
	linkPath := filepath.Join(root, strings.TrimPrefix(pendingPaths[0], "/"))
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, linkPath); err != nil {
		t.Fatal(err)
	}
	for partialScan.State != "completed" {
		if partialScan, err = coordinator.ReconcileBatch(ctx, adminSession, created.Binding.ID, "source-local-back"); err != nil {
			t.Fatalf("ReconcileBatch(folder with a symbolic link) = %v", err)
		}
	}
	assertListed("a whole scan")
	restarted := coordinator
	original, err := restarted.OpenOriginal(ctx, adminSession, created.Binding.ID, includeID, OriginalRequest{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	originalBytes, readErr := io.ReadAll(original.Body)
	closeErr := original.Body.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(originalBytes, localIntegrationOriginalBytes) {
		t.Fatalf("OpenOriginal(local restarted) bytes=%q read=%v close=%v", originalBytes, readErr, closeErr)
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
	duplicateObjects, err := restarted.ListObjects(ctx, adminSession, duplicated.Binding.ID, 20)
	if err != nil || len(duplicateObjects) != 1 {
		t.Fatalf("ListObjects(duplicate initial) = %+v, %v", duplicateObjects, err)
	}
	if err := os.Link(firstDuplicate, filepath.Join(earlyDirectory, "alias.jpg")); err != nil {
		t.Fatal(err)
	}
	for duplicateInitial.State = ""; duplicateInitial.State != "completed"; {
		if duplicateInitial, err = restarted.ReconcileBatch(ctx, adminSession, duplicated.Binding.ID, "source-local-hard-link"); err != nil {
			t.Fatalf("ReconcileBatch(file with two names) = %v", err)
		}
	}
	firstID := duplicateObjects[0].ID
	if duplicateObjects, err = restarted.ListObjects(ctx, adminSession, duplicated.Binding.ID, 20); err != nil || len(duplicateObjects) != 2 ||
		(duplicateObjects[0].ID != firstID && duplicateObjects[1].ID != firstID) {
		t.Fatalf("ListObjects(file with two names) = %+v, %v; want the photo %s and another", duplicateObjects, err, firstID)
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
	if err := restarted.RevokeBinding(ctx, adminSession, revoked.Binding.ID, "source-local-revoke-queued"); err != nil {
		t.Fatal(err)
	}
	if err := repository.SyncLocalRootRuntime(ctx, &LocalRoots{}); err != nil {
		t.Fatal(err)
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
var localIntegrationExcludedBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 6, 5, 4, 3, 2}

func (dav *integrationDAV) setGeneration(generation int) {
	dav.mu.Lock()
	defer dav.mu.Unlock()
	dav.generation = generation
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
