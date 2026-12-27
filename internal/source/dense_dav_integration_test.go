//go:build integration

package source

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

const (
	denseDAVRawEntryCount    = 27610
	denseDAVConvertedCount   = 26684
	denseDAVUnsupportedCount = 926
	denseDAVJPEGCount        = 26681
)

func TestDenseDAVDirectoryDiscoveryPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var storeID, derivativeStoreID, libraryID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		"dense.dav.original."+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		"dense.dav.cache."+suffix).Scan(&derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	if libraryID, err = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"dense-dav-"+suffix, "Dense DAV test", storeID, derivativeStoreID, ""); err != nil {
		t.Fatal(err)
	}

	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("dense-dav-integration",
		[]byte("0123456789abcdef0123456789abcdef"))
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
	adminPassword := []byte("dense DAV integration admin password")
	admin, err := identities.BootstrapAdmin(ctx, identity.BootstrapInput{
		Username: "dense-admin." + suffix, DisplayName: "Dense DAV Admin", Password: adminPassword,
	}, "dense-dav-integration")
	if err != nil {
		t.Fatal(err)
	}
	ownerPassword := []byte("dense DAV integration owner password")
	owner, err := identities.CreateLocalUser(ctx, admin.ID, identity.CreateLocalUserInput{
		Username: "dense-owner." + suffix, DisplayName: "Dense DAV Owner", Password: ownerPassword,
	}, "dense-dav-integration")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, owner.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse,
	}, "dense-dav-integration"); err != nil {
		t.Fatal(err)
	}
	ownerUsername := "dense-owner." + suffix
	issued, err := identities.AuthenticateLocal(ctx, ownerUsername, ownerPassword,
		"dense DAV integration", "dense-dav-integration")
	if err != nil {
		t.Fatal(err)
	}
	session, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	remoteURL := "https://dense.example.test"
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
		remoteURL+"/login/v2/flow/dense", remoteURL+"/login/v2/poll",
		[]byte("dense synthetic login poll token long enough"), "dense-dav-integration")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, browserSecret)
	if err != nil {
		t.Fatal(err)
	}
	appPassword := []byte("dense synthetic Nextcloud app password")
	connector, _, err := identities.CompleteNextcloudFlow(ctx, remoteFence, poll, identity.NextcloudAccountInput{
		ServerURL: remoteURL, UserID: "nc-dense-" + suffix, LoginName: "dense-login-" + suffix,
		DisplayName: "Dense synthetic Nextcloud", Capabilities: map[string]any{
			"version": map[string]any{"major": 34},
		},
	}, appPassword, "dense DAV synthetic flow", "dense-dav-integration")
	clearBytes(appPassword)
	if err != nil {
		t.Fatal(err)
	}

	dav := newDenseDAVFixture()
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: dav},
		CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connector.ID, LibraryID: libraryID, RootPath: "/Dense",
	}, "dense-dav-create-grant")
	if err != nil || !grant.Created {
		t.Fatalf("CreateGrant(dense synthetic root) = %+v, %v", grant, err)
	}
	defaultExclude, err := coordinator.CreateSelectionPolicy(ctx, session, grant.Grant.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{
			Name: "Dense default exclude", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive,
		}}, "dense-dav-exclude-policy")
	if err != nil || !defaultExclude.Created {
		t.Fatalf("CreateSelectionPolicy(default exclude) = %+v, %v", defaultExclude, err)
	}
	activation, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.Grant.ID,
		defaultExclude.Policy.ID, "dense-dav-exclude-activation")
	if err != nil || !activation.Activated {
		t.Fatalf("ActivateSelectionPolicy(default exclude before scan) = %+v, %v", activation, err)
	}

	discoveryStarted := time.Now()
	var scan Scan
	for batch := 0; batch < 4; batch++ {
		scan, err = coordinator.ReconcileBatch(ctx, session, grant.Grant.ID,
			fmt.Sprintf("dense-dav-discovery-%d", batch+1))
		if err != nil {
			t.Fatalf("ReconcileBatch(dense discovery %d): %v", batch+1, err)
		}
		if scan.State == "completed" {
			break
		}
		if scan.State != "running" {
			t.Fatalf("ReconcileBatch(dense discovery) returned unexpected state %q", scan.State)
		}
	}
	discoveryElapsed := time.Since(discoveryStarted)
	t.Logf("synthetic dense DAV discovery wall time: %s", discoveryElapsed.Round(time.Millisecond))
	if scan.State != "completed" || scan.DirectoriesProcessed != 3 || scan.ObjectsSeen != 26686 ||
		scan.IgnoredSeen != denseDAVUnsupportedCount {
		t.Fatalf("completed dense DAV scan = %+v; want 3 directories, 26686 object observations, and %d ignored",
			scan, denseDAVUnsupportedCount)
	}
	if calls := dav.listingCalls(); len(calls) != 3 || calls["/Dense"] != 1 ||
		calls["/Dense/EmptyA"] != 1 || calls["/Dense/EmptyB"] != 1 {
		t.Fatalf("synthetic DAV listing calls = %v, want one listing for each of the three directories", calls)
	}
	if opens := dav.openCount(); opens != 0 {
		t.Fatalf("synthetic DAV OpenDAVFile calls = %d, want zero", opens)
	}
	var objectCount, distinctObjects, activeObjects int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(DISTINCT external_id), count(*) FILTER (WHERE state = 'active')
		FROM carlina.source_objects WHERE source_binding_id = $1::uuid`, grant.Grant.ID).Scan(
		&objectCount, &distinctObjects, &activeObjects); err != nil {
		t.Fatal(err)
	}
	if objectCount != denseDAVConvertedCount || distinctObjects != denseDAVConvertedCount || activeObjects != denseDAVConvertedCount {
		t.Fatalf("dense source object inventory count=%d distinct=%d active=%d, want %d each",
			objectCount, distinctObjects, activeObjects, denseDAVConvertedCount)
	}
	var decisionCount, distinctDecisions, excludedDecisions int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(DISTINCT source_object_id), count(*) FILTER (WHERE action = 'exclude')
		FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid`,
		grant.Grant.ID, defaultExclude.Policy.ID).Scan(&decisionCount, &distinctDecisions, &excludedDecisions); err != nil {
		t.Fatal(err)
	}
	if decisionCount != denseDAVConvertedCount || distinctDecisions != denseDAVConvertedCount ||
		excludedDecisions != denseDAVConvertedCount {
		t.Fatalf("dense selection decisions count=%d distinct=%d excluded=%d, want %d each",
			decisionCount, distinctDecisions, excludedDecisions, denseDAVConvertedCount)
	}
	var materializations, sourceAssets, catalogAssets, nativeJobs int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.source_materializations AS materialization
			 JOIN carlina.source_objects AS object USING (source_object_id)
			 WHERE object.source_binding_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_assets AS source_asset
			 JOIN carlina.source_objects AS object USING (source_object_id)
			 WHERE object.source_binding_id = $1::uuid),
			(SELECT count(*) FROM carlina.assets WHERE library_id = $2::uuid),
			(SELECT count(*) FROM carlina.jobs WHERE queue = 'media')
	`, grant.Grant.ID, libraryID).Scan(&materializations, &sourceAssets, &catalogAssets, &nativeJobs); err != nil {
		t.Fatal(err)
	}
	if materializations != 0 || sourceAssets != 0 || catalogAssets != 0 || nativeJobs != 0 {
		t.Fatalf("dense discovery side effects materializations=%d source-assets=%d catalog-assets=%d native-jobs=%d",
			materializations, sourceAssets, catalogAssets, nativeJobs)
	}
	preparation, err := coordinator.GetLatestPreparation(ctx, session, grant.Grant.ID)
	if err != nil || preparation.State != "queued" || preparation.EligibleCount != 0 {
		t.Fatalf("GetLatestPreparation(dense discovery) = %+v, %v; want queued with zero eligible", preparation, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, preparation.ID, 1)
	jobID, _ := sourcePreparationJob(t, ctx, pool, preparation.ID)
	var preparationJobState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id = $1::uuid`, jobID).
		Scan(&preparationJobState); err != nil {
		t.Fatal(err)
	}
	if preparationJobState != "queued" {
		t.Fatalf("dense source.prepare job state = %q, want queued", preparationJobState)
	}
	unchangedObjectsBefore, err := denseRowWitness(ctx, pool, `
		SELECT (to_jsonb(object) - 'seen_scan_id' - 'updated_at')::text
		FROM carlina.source_objects AS object
		WHERE object.source_binding_id = $1::uuid ORDER BY object.source_object_id`, grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	unchangedDecisionsBefore, err := denseRowWitness(ctx, pool, `
		SELECT (to_jsonb(decision) - 'evaluated_at')::text
		FROM carlina.source_selection_decisions AS decision
		WHERE decision.source_binding_id = $1::uuid AND decision.policy_id = $2::uuid
		ORDER BY decision.source_object_id`, grant.Grant.ID, defaultExclude.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Retain the prior preparation and its projection while rescanning populated
	// objects. This exercises the statement-level invalidation callbacks.
	cancelLatestPreparation(t, ctx, coordinator, session, grant.Grant.ID)
	rescanContext, cancelRescan := context.WithTimeout(ctx, 60*time.Second)
	rescanStarted := time.Now()
	var rescan Scan
	var rescanErr error
	var rescanID string
	for batch := 0; batch < 4; batch++ {
		rescan, rescanErr = coordinator.ReconcileBatch(rescanContext, session, grant.Grant.ID,
			fmt.Sprintf("dense-dav-populated-rescan-%d", batch+1))
		if rescanErr != nil {
			break
		}
		if rescanID != "" && rescan.ID != rescanID {
			cancelRescan()
			t.Fatalf("dense populated rescan changed identity between batches: %q -> %q", rescanID, rescan.ID)
		}
		rescanID = rescan.ID
		if rescan.State != "running" {
			break
		}
	}
	rescanElapsed := time.Since(rescanStarted)
	cancelRescan()
	t.Logf("synthetic dense DAV populated rescan wall time: %s", rescanElapsed.Round(time.Millisecond))
	if rescanErr != nil || rescanElapsed > 60*time.Second || rescan.ID == scan.ID || rescan.ID == "" ||
		rescan.State != "completed" || rescan.DirectoriesProcessed != 3 || rescan.ObjectsSeen != 26686 ||
		rescan.IgnoredSeen != denseDAVUnsupportedCount {
		t.Fatalf("ReconcileBatch(dense populated rescan) = %+v, %v in %s; want new completed scan within 60s with 3 directories, 26686 observations, and %d ignored",
			rescan, rescanErr, rescanElapsed, denseDAVUnsupportedCount)
	}
	if calls := dav.listingCalls(); len(calls) != 3 || calls["/Dense"] != 2 ||
		calls["/Dense/EmptyA"] != 2 || calls["/Dense/EmptyB"] != 2 {
		t.Fatalf("synthetic DAV listing calls after rescan = %v, want two listings for each directory", calls)
	}
	unchangedObjectsAfter, err := denseRowWitness(ctx, pool, `
		SELECT (to_jsonb(object) - 'seen_scan_id' - 'updated_at')::text
		FROM carlina.source_objects AS object
		WHERE object.source_binding_id = $1::uuid ORDER BY object.source_object_id`, grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	unchangedDecisionsAfter, err := denseRowWitness(ctx, pool, `
		SELECT (to_jsonb(decision) - 'evaluated_at')::text
		FROM carlina.source_selection_decisions AS decision
		WHERE decision.source_binding_id = $1::uuid AND decision.policy_id = $2::uuid
		ORDER BY decision.source_object_id`, grant.Grant.ID, defaultExclude.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchangedObjectsAfter != unchangedObjectsBefore || unchangedDecisionsAfter != unchangedDecisionsBefore {
		t.Fatalf("unchanged populated rescan changed object identity/facts or selection: objects %+v -> %+v; decisions %+v -> %+v",
			unchangedObjectsBefore, unchangedObjectsAfter, unchangedDecisionsBefore, unchangedDecisionsAfter)
	}
	var currentObjects, correctDecisions int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (
			WHERE decision.source_binding_id = object.source_binding_id
			  AND decision.action = 'exclude' AND decision.winning_rule_ordinal IS NULL
			  AND decision.normalized_path = CASE WHEN object.path = '/Dense' THEN '/'
			    ELSE substr(object.path, length('/Dense') + 1) END)
		FROM carlina.source_objects AS object
		LEFT JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = object.source_object_id AND decision.policy_id = $3::uuid
		WHERE object.source_binding_id = $1::uuid AND object.state = 'active' AND object.seen_scan_id = $2::uuid
	`, grant.Grant.ID, rescan.ID, defaultExclude.Policy.ID).Scan(&currentObjects, &correctDecisions); err != nil {
		t.Fatal(err)
	}
	if currentObjects != denseDAVConvertedCount || correctDecisions != denseDAVConvertedCount {
		t.Fatalf("dense rescan current objects=%d correct default-exclude decisions=%d, want %d each",
			currentObjects, correctDecisions, denseDAVConvertedCount)
	}
	var inputReservations, revisionInputs int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.source_input_reservations),
			(SELECT count(*) FROM carlina.source_revision_inputs WHERE library_id = $2::uuid),
			(SELECT count(*) FROM carlina.source_materializations AS materialization
			 JOIN carlina.source_objects AS object USING (source_object_id)
			 WHERE object.source_binding_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_assets AS source_asset
			 JOIN carlina.source_objects AS object USING (source_object_id)
			 WHERE object.source_binding_id = $1::uuid),
			(SELECT count(*) FROM carlina.assets WHERE library_id = $2::uuid),
			(SELECT count(*) FROM carlina.jobs WHERE queue = 'media')
	`, grant.Grant.ID, libraryID).Scan(&inputReservations, &revisionInputs, &materializations,
		&sourceAssets, &catalogAssets, &nativeJobs); err != nil {
		t.Fatal(err)
	}
	if inputReservations != 0 || revisionInputs != 0 || materializations != 0 || sourceAssets != 0 ||
		catalogAssets != 0 || nativeJobs != 0 || dav.openCount() != 0 {
		t.Fatalf("dense rescan media side effects inputs=%d revision-inputs=%d materializations=%d source-assets=%d catalog-assets=%d native-jobs=%d file-opens=%d",
			inputReservations, revisionInputs, materializations, sourceAssets, catalogAssets, nativeJobs, dav.openCount())
	}
	rescanPreparation, err := coordinator.GetLatestPreparation(ctx, session, grant.Grant.ID)
	if err != nil || rescanPreparation.ID == preparation.ID || rescanPreparation.ScanID != rescan.ID ||
		rescanPreparation.State != "queued" || rescanPreparation.EligibleCount != 0 {
		t.Fatalf("GetLatestPreparation(dense populated rescan) = %+v, %v; want new queued rescan preparation with zero eligible",
			rescanPreparation, err)
	}
	assertSourcePreparationJobCount(t, ctx, pool, rescanPreparation.ID, 1)
	var oldPreparationState, oldPreparationScanID, oldJobState string
	var oldJobCancelled bool
	if err := pool.QueryRow(ctx, `
		SELECT preparation.state, preparation.scan_id::text, job.state,
			job.cancel_requested_at IS NOT NULL AND job.finished_at IS NOT NULL
		FROM carlina.source_preparations AS preparation
		JOIN carlina.jobs AS job ON job.job_id = preparation.prepare_job_id
		WHERE preparation.preparation_id = $1::uuid AND job.job_id = $2::uuid
	`, preparation.ID, jobID).Scan(&oldPreparationState, &oldPreparationScanID, &oldJobState, &oldJobCancelled); err != nil {
		t.Fatal(err)
	}
	if oldPreparationState != "cancelled" || oldPreparationScanID != scan.ID || oldJobState != "cancelled" || !oldJobCancelled {
		t.Fatalf("prior dense preparation/job authority state=%q scan=%q job=%q cancelled=%t; want cancelled authority tied to original scan",
			oldPreparationState, oldPreparationScanID, oldJobState, oldJobCancelled)
	}
	var sourcePrepareJobsBeforeRollback int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.jobs WHERE queue = 'source' AND kind = 'source.prepare'
	`).Scan(&sourcePrepareJobsBeforeRollback); err != nil {
		t.Fatal(err)
	}
	if sourcePrepareJobsBeforeRollback != 2 {
		t.Fatalf("dense source.prepare jobs before rollback test = %d, want 2", sourcePrepareJobsBeforeRollback)
	}

	// Cancel the new queued preparation before the independent running padding scan.
	cancelLatestPreparation(t, ctx, coordinator, session, grant.Grant.ID)
	exerciseSelectionActivation50000(t, ctx, pool, repository, coordinator, session, grant.Grant, libraryID)

	objectsBefore, err := denseRowWitness(ctx, pool, `
		SELECT to_jsonb(object)::text FROM carlina.source_objects AS object
		WHERE object.source_binding_id = $1::uuid ORDER BY object.source_object_id`, grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	decisionsBefore, err := denseRowWitness(ctx, pool, `
		SELECT to_jsonb(decision)::text FROM carlina.source_selection_decisions AS decision
		WHERE decision.source_binding_id = $1::uuid ORDER BY decision.source_object_id, decision.policy_id`,
		grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	step, err := repository.acquireStep(ctx, session, grant.Grant.ID, "dense-dav-rollback-rescan")
	if err != nil {
		t.Fatal(err)
	}
	if step.Directory != "/Dense" {
		t.Fatalf("fresh dense rollback scan directory = %q, want /Dense", step.Directory)
	}
	installDenseLateDecisionTrigger(t, ctx, pool)
	rootEntries := dav.directoryEntries("/Dense")
	converted, ignored, err := convertDAVEntries(rootEntries)
	if err != nil {
		t.Fatalf("convertDAVEntries(dense rollback root): %v", err)
	}
	if len(converted) != denseDAVConvertedCount || ignored != denseDAVUnsupportedCount {
		t.Fatalf("rollback root projection objects=%d ignored=%d", len(converted), ignored)
	}
	for index := range converted {
		converted[index].ETag += "-rollback"
	}
	if _, err := repository.applyStep(ctx, step, converted, ignored, testDAVBinding{client: dav}); err == nil ||
		!strings.Contains(err.Error(), "dense test deliberate selection decision failure") {
		t.Fatalf("applyStep(dense late decision trigger) error = %v, want deliberate late decision failure", err)
	}
	objectsAfter, err := denseRowWitness(ctx, pool, `
		SELECT to_jsonb(object)::text FROM carlina.source_objects AS object
		WHERE object.source_binding_id = $1::uuid ORDER BY object.source_object_id`, grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	decisionsAfter, err := denseRowWitness(ctx, pool, `
		SELECT to_jsonb(decision)::text FROM carlina.source_selection_decisions AS decision
		WHERE decision.source_binding_id = $1::uuid ORDER BY decision.source_object_id, decision.policy_id`,
		grant.Grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if objectsAfter != objectsBefore || decisionsAfter != decisionsBefore {
		t.Fatalf("late decision failure changed durable dense state: objects %d/%s -> %d/%s, decisions %d/%s -> %d/%s",
			objectsBefore.count, objectsBefore.digest, objectsAfter.count, objectsAfter.digest,
			decisionsBefore.count, decisionsBefore.digest, decisionsAfter.count, decisionsAfter.digest)
	}
	var scanState string
	var pending, processed []string
	var directories, objectsSeen, ignoredSeen int
	var completedAt sql.NullTime
	if err := pool.QueryRow(ctx, `
		SELECT state, pending_paths, processed_paths, directories_processed, objects_seen, ignored_seen, completed_at
		FROM carlina.source_scans WHERE scan_id = $1::uuid`, step.ScanID).Scan(
		&scanState, &pending, &processed, &directories, &objectsSeen, &ignoredSeen, &completedAt); err != nil {
		t.Fatal(err)
	}
	if scanState != "running" || len(pending) != 1 || pending[0] != "/Dense" || len(processed) != 0 ||
		directories != 0 || objectsSeen != 0 || ignoredSeen != 0 || completedAt.Valid {
		t.Fatalf("failed dense root step state=%q pending=%v processed=%v dirs=%d objects=%d ignored=%d completed=%v",
			scanState, pending, processed, directories, objectsSeen, ignoredSeen, completedAt.Time)
	}
	var failedScanPreparations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_preparations WHERE scan_id = $1::uuid`,
		step.ScanID).Scan(&failedScanPreparations); err != nil {
		t.Fatal(err)
	}
	if failedScanPreparations != 0 {
		t.Fatalf("failed dense root step created %d preparation records, want zero", failedScanPreparations)
	}
	var sourcePrepareJobsAfterRollback int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.jobs WHERE queue = 'source' AND kind = 'source.prepare'
	`).Scan(&sourcePrepareJobsAfterRollback); err != nil {
		t.Fatal(err)
	}
	if sourcePrepareJobsAfterRollback != sourcePrepareJobsBeforeRollback {
		t.Fatalf("failed dense root step changed source.prepare jobs: %d -> %d",
			sourcePrepareJobsBeforeRollback, sourcePrepareJobsAfterRollback)
	}
}

type denseDAVFixture struct {
	mu        sync.Mutex
	entries   map[string][]nextcloud.DAVEntry
	calls     []string
	openCalls int
}

func newDenseDAVFixture() *denseDAVFixture {
	root := make([]nextcloud.DAVEntry, 0, denseDAVRawEntryCount)
	root = append(root, denseCollectionEntry("/Dense", "Dense", "dense-root", "root-v1"))
	for index := 0; index < denseDAVJPEGCount; index++ {
		name := fmt.Sprintf("capture-%05d.jpg", index)
		root = append(root, nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("dense-file-%05d", index),
			ETag: fmt.Sprintf("jpeg-%05d", index), MediaType: "image/jpeg",
		})
	}
	for index, name := range []string{"EmptyA", "EmptyB"} {
		path := "/Dense/" + name
		root = append(root, denseCollectionEntry(path, name, fmt.Sprintf("dense-dir-%d", index),
			fmt.Sprintf("dir-%d-v1", index)))
	}
	for index := 0; index < denseDAVUnsupportedCount; index++ {
		name := fmt.Sprintf("notes-%04d.txt", index)
		root = append(root, nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("dense-unsupported-%04d", index),
			ETag: fmt.Sprintf("note-%04d", index), MediaType: "text/plain",
		})
	}
	return &denseDAVFixture{entries: map[string][]nextcloud.DAVEntry{
		"/Dense":        root,
		"/Dense/EmptyA": {denseCollectionEntry("/Dense/EmptyA", "EmptyA", "dense-dir-0", "dir-0-v1")},
		"/Dense/EmptyB": {denseCollectionEntry("/Dense/EmptyB", "EmptyB", "dense-dir-1", "dir-1-v1")},
	}}
}

func denseCollectionEntry(path, name, fileID, etag string) nextcloud.DAVEntry {
	return nextcloud.DAVEntry{Path: path, Name: name, FileID: fileID, ETag: etag, IsCollection: true}
}

func (fixture *denseDAVFixture) ListDAVDirectory(ctx context.Context, _ string, _ string, _ []byte,
	directory string,
) ([]nextcloud.DAVEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	entries, ok := fixture.entries[directory]
	if !ok {
		return nil, fmt.Errorf("unexpected synthetic DAV directory")
	}
	fixture.calls = append(fixture.calls, directory)
	return append([]nextcloud.DAVEntry(nil), entries...), nil
}

func (fixture *denseDAVFixture) OpenDAVFile(context.Context, string, string, []byte,
	nextcloud.DAVFileRequest,
) (nextcloud.DAVFileResponse, error) {
	fixture.mu.Lock()
	fixture.openCalls++
	fixture.mu.Unlock()
	return nextcloud.DAVFileResponse{}, fmt.Errorf("synthetic dense DAV fixture forbids original reads")
}

func (fixture *denseDAVFixture) listingCalls() map[string]int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	calls := make(map[string]int, len(fixture.calls))
	for _, directory := range fixture.calls {
		calls[directory]++
	}
	return calls
}

func (fixture *denseDAVFixture) openCount() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return fixture.openCalls
}

func (fixture *denseDAVFixture) directoryEntries(directory string) []nextcloud.DAVEntry {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return append([]nextcloud.DAVEntry(nil), fixture.entries[directory]...)
}

type denseWitness struct {
	count  int
	digest string
}

func denseRowWitness(ctx context.Context, pool *pgxpool.Pool, query string, arguments ...any) (denseWitness, error) {
	rows, err := pool.Query(ctx, query, arguments...)
	if err != nil {
		return denseWitness{}, err
	}
	defer rows.Close()
	hash := sha256.New()
	count := 0
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			return denseWitness{}, err
		}
		_, _ = hash.Write([]byte(row))
		_, _ = hash.Write([]byte{'\n'})
		count++
	}
	if err := rows.Err(); err != nil {
		return denseWitness{}, err
	}
	return denseWitness{count: count, digest: hex.EncodeToString(hash.Sum(nil))}, nil
}

func installDenseLateDecisionTrigger(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
) {
	t.Helper()
	cleanup := func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupContext,
			`DROP TRIGGER IF EXISTS dense_dav_test_fail_final_decision ON carlina.source_selection_decisions`); err != nil {
			t.Errorf("drop dense DAV test trigger: %v", err)
		}
		if _, err := pool.Exec(cleanupContext,
			`DROP FUNCTION IF EXISTS carlina.dense_dav_test_fail_final_decision()`); err != nil {
			t.Errorf("drop dense DAV test trigger function: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `
		CREATE FUNCTION carlina.dense_dav_test_fail_final_decision() RETURNS trigger
		LANGUAGE plpgsql AS $dense_dav_test$
		DECLARE
			object_count integer;
			changed_etag_count integer;
			current_binding_id uuid;
			current_scan_id uuid;
		BEGIN
			SELECT source_binding_id, seen_scan_id
			INTO current_binding_id, current_scan_id
			FROM carlina.source_objects WHERE source_object_id = NEW.source_object_id;
			SELECT count(*), count(*) FILTER (WHERE etag LIKE '%-rollback')
			INTO object_count, changed_etag_count
			FROM carlina.source_objects
			WHERE source_binding_id = current_binding_id AND seen_scan_id = current_scan_id;
			IF object_count <> 26684 OR changed_etag_count <> 26684 THEN
				RAISE EXCEPTION 'dense test decision trigger ran before all object upserts';
			END IF;
			RAISE EXCEPTION 'dense test deliberate selection decision failure' USING ERRCODE = '23514';
		END
		$dense_dav_test$;
	`); err != nil {
		cleanup()
		t.Fatalf("create dense DAV test trigger function: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		CREATE TRIGGER dense_dav_test_fail_final_decision
		BEFORE INSERT OR UPDATE ON carlina.source_selection_decisions
		FOR EACH ROW WHEN (NEW.normalized_path = '/capture-26680.jpg')
		EXECUTE FUNCTION carlina.dense_dav_test_fail_final_decision()
	`); err != nil {
		cleanup()
		t.Fatalf("create dense DAV test trigger: %v", err)
	}
	t.Cleanup(cleanup)
}

func exerciseSelectionActivation50000(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository,
	coordinator *Coordinator, session identity.Session, grant Grant, libraryID string) {
	t.Helper()
	const targetObjects = 50000
	const qualifiedObjects = 10000

	if grant.LibraryID != libraryID {
		t.Fatalf("dense activation grant library %q, want %q", grant.LibraryID, libraryID)
	}
	limits := CurrentSelectionLimits()
	if limits.MaxActivationBatchObjects != 500 || !limits.AsyncActivation || limits.MaxPreviewObjects != 10000 {
		t.Fatalf("selection limits batch=%d preview=%d, want 500 and 10000",
			limits.MaxActivationBatchObjects, limits.MaxPreviewObjects)
	}

	var activeBefore int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active'`, grant.ID).Scan(&activeBefore); err != nil {
		t.Fatal(err)
	}
	if activeBefore != denseDAVConvertedCount {
		t.Fatalf("dense activation initial active objects = %d, want %d", activeBefore, denseDAVConvertedCount)
	}
	paddingCount := targetObjects - activeBefore
	if paddingCount != 23316 {
		t.Fatalf("dense activation padding count = %d, want 23316", paddingCount)
	}

	paddingStep, err := repository.acquireStep(ctx, session, grant.ID, "dense-dav-activation-50k-padding")
	if err != nil {
		t.Fatalf("acquire source scan for dense activation padding: %v", err)
	}
	if paddingStep.Directory != "/Dense" {
		t.Fatalf("dense activation padding scan directory = %q, want /Dense", paddingStep.Directory)
	}
	var paddingScanState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_scans WHERE scan_id = $1::uuid`,
		paddingStep.ScanID).Scan(&paddingScanState); err != nil {
		t.Fatal(err)
	}
	if paddingScanState != "running" {
		t.Fatalf("dense activation padding scan state = %q, want running", paddingScanState)
	}

	command, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, state, seen_scan_id
		)
		SELECT $1::uuid, $1::uuid, $2::uuid, $3::uuid,
			'activation-50k-' || generated.object_number::text, 'path',
			CASE WHEN generated.object_number <= 10000 THEN '/Dense/qualified/' ELSE '/Dense/unselected/' END
				|| 'capture-' || lpad(generated.object_number::text, 5, '0') || '.jpg',
			'capture-' || lpad(generated.object_number::text, 5, '0') || '.jpg',
			false, 'image/jpeg', 'activation-50k-' || generated.object_number::text, 100, 'active', $4::uuid
		FROM generate_series(1, $5::integer) AS generated(object_number)
	`, grant.ID, grant.ConnectorAccountID, libraryID, paddingStep.ScanID, paddingCount)
	if err != nil {
		t.Fatalf("insert dense activation padding objects: %v", err)
	}
	if command.RowsAffected() != int64(paddingCount) {
		t.Fatalf("dense activation padding INSERT rows = %d, want %d", command.RowsAffected(), paddingCount)
	}
	var activeAfterPadding int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active'`, grant.ID).Scan(&activeAfterPadding); err != nil {
		t.Fatal(err)
	}
	if activeAfterPadding != targetObjects {
		t.Fatalf("dense activation active objects after padding = %d, want %d", activeAfterPadding, targetObjects)
	}

	rules := make([]SelectionRule, 0, 128)
	for ordinal := 0; ordinal < 127; ordinal++ {
		rules = append(rules, SelectionRule{
			Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: fmt.Sprintf("/absent-rule-%03d", ordinal),
		})
	}
	rules = append(rules, SelectionRule{
		Action: SelectionInclude, Matcher: SelectionMatchPrefix, Pattern: "/qualified",
	})
	if len(rules) != 128 {
		t.Fatalf("dense activation policy has %d rules, want 128", len(rules))
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, session, grant.ID, CreateSelectionPolicyInput{
		Definition: SelectionDefinition{
			Name: "Dense 50k activation", DefaultAction: SelectionExclude,
			CaseMode: SelectionCaseSensitive, Rules: rules,
		},
	}, "dense-dav-activation-50k-policy")
	if err != nil || !policy.Created || policy.Policy.ID == "" {
		t.Fatalf("CreateSelectionPolicy(dense 50k candidate) = %+v, %v", policy, err)
	}

	preview, err := coordinator.PreviewSelection(ctx, session, grant.ID, PreviewSelectionInput{
		PolicyID: policy.Policy.ID,
	})
	if err != nil {
		t.Fatalf("PreviewSelection(dense 50k candidate) = %+v, %v", preview, err)
	}
	if preview.Evaluation.Evaluated != 10000 || !preview.Evaluation.Truncated || len(preview.InventorySamples) > 256 {
		t.Fatalf("dense activation bounded preview = %+v samples=%d, want 10000 evaluated, truncated, at most 256 samples",
			preview.Evaluation, len(preview.InventorySamples))
	}

	selectionBefore, err := coordinator.GetSelection(ctx, session, grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	previousPolicyID := selectionBefore.ActivePolicy.ID
	if previousPolicyID == "" || previousPolicyID == policy.Policy.ID {
		t.Fatalf("dense activation prior active policy = %q, candidate = %q", previousPolicyID, policy.Policy.ID)
	}
	type authorityWitness struct {
		activePolicyID      string
		selectionGeneration int64
		bindingRevision     int64
		grantRevision       int64
		activationCount     int64
	}
	readAuthority := func() (authorityWitness, error) {
		var witness authorityWitness
		err := pool.QueryRow(ctx, `
			SELECT binding.active_policy_id::text, binding.selection_generation, binding.authority_revision,
				source_grant.grant_revision,
				(SELECT count(*) FROM carlina.source_selection_activations AS activation
				 WHERE activation.source_binding_id = binding.source_binding_id)
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
			WHERE binding.source_binding_id = $1::uuid`, grant.ID).Scan(
			&witness.activePolicyID, &witness.selectionGeneration, &witness.bindingRevision,
			&witness.grantRevision, &witness.activationCount)
		return witness, err
	}
	beforeActivation, err := readAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if beforeActivation.activePolicyID != previousPolicyID ||
		beforeActivation.selectionGeneration != selectionBefore.SelectionGeneration {
		t.Fatalf("dense activation preflight selection disagrees: API=%q/%d database=%q/%d",
			previousPolicyID, selectionBefore.SelectionGeneration,
			beforeActivation.activePolicyID, beforeActivation.selectionGeneration)
	}
	var candidateDecisionsBefore int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid`, grant.ID, policy.Policy.ID).
		Scan(&candidateDecisionsBefore); err != nil {
		t.Fatal(err)
	}
	if candidateDecisionsBefore != 0 {
		t.Fatalf("dense activation candidate already has %d decisions before activation", candidateDecisionsBefore)
	}

	// Statistics from just before the activation are the worst case: they know
	// every object and no decision of the new policy.
	if _, err := pool.Exec(ctx, "ANALYZE carlina.source_objects, carlina.source_selection_decisions"); err != nil {
		t.Fatal(err)
	}
	activationStarted := time.Now()
	activation, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.ID, policy.Policy.ID,
		"dense-dav-activation-50k")
	if err != nil || activation.Activated || activation.Activation == nil {
		t.Fatalf("enqueue dense selection activation: %+v error=%v", activation, err)
	}
	activation = driveSelectionActivationWork(t, ctx, pool, coordinator, session, grant.ID, activation)
	elapsed := time.Since(activationStarted)
	if err != nil || !activation.Activated {
		t.Fatalf("ActivateSelectionPolicy(dense 50k candidate) = %+v, %v", activation, err)
	}
	t.Logf("selection_activation_50k elapsed_ms=%d evaluated=%d included=%d excluded=%d rules=128",
		elapsed.Milliseconds(), activation.Evaluation.Evaluated, activation.Evaluation.Included, activation.Evaluation.Excluded)
	// A shared machine with the race detector needs about 15 seconds. A plan that
	// compares everything with everything needs minutes.
	if elapsed > 30*time.Second {
		t.Fatalf("dense 50k successful activation took %s, want at most 30s", elapsed)
	}
	wantEvaluation := SelectionEvaluation{
		Included: qualifiedObjects, Excluded: targetObjects - qualifiedObjects,
		Changed: qualifiedObjects, Reactivated: qualifiedObjects, Evaluated: targetObjects,
	}
	if activation.Evaluation != wantEvaluation {
		t.Fatalf("dense 50k activation evaluation = %+v, want %+v", activation.Evaluation, wantEvaluation)
	}

	var candidateDecisions, candidateIncluded, candidateExcluded int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE action = 'include'), count(*) FILTER (WHERE action = 'exclude')
		FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid`, grant.ID, policy.Policy.ID).Scan(
		&candidateDecisions, &candidateIncluded, &candidateExcluded); err != nil {
		t.Fatal(err)
	}
	if candidateDecisions != targetObjects || candidateIncluded != qualifiedObjects ||
		candidateExcluded != targetObjects-qualifiedObjects {
		t.Fatalf("dense 50k persisted decisions total=%d include=%d exclude=%d, want 50000/10000/40000",
			candidateDecisions, candidateIncluded, candidateExcluded)
	}
	afterActivation, err := readAuthority()
	if err != nil {
		t.Fatal(err)
	}
	selectionAfter, err := coordinator.GetSelection(ctx, session, grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterActivation.activePolicyID != policy.Policy.ID || activation.State.ActivePolicy.ID != policy.Policy.ID ||
		selectionAfter.ActivePolicy.ID != policy.Policy.ID ||
		afterActivation.selectionGeneration != beforeActivation.selectionGeneration+1 ||
		selectionAfter.SelectionGeneration != selectionBefore.SelectionGeneration+1 ||
		afterActivation.bindingRevision != beforeActivation.bindingRevision+1 ||
		afterActivation.grantRevision != beforeActivation.grantRevision+1 ||
		afterActivation.activationCount != beforeActivation.activationCount+1 {
		t.Fatalf("dense 50k activation publication before=%+v after=%+v API=%q/%d result=%q",
			beforeActivation, afterActivation, selectionAfter.ActivePolicy.ID,
			selectionAfter.SelectionGeneration, activation.State.ActivePolicy.ID)
	}
	var afterPaddingScanState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_scans WHERE scan_id = $1::uuid`,
		paddingStep.ScanID).Scan(&afterPaddingScanState); err != nil {
		t.Fatal(err)
	}
	if afterPaddingScanState != "cancelled" {
		t.Fatalf("dense activation padding scan state after activation = %q, want cancelled", afterPaddingScanState)
	}

	var overflowObjectID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, state, seen_scan_id
		) VALUES ($1::uuid, $1::uuid, $2::uuid, $3::uuid, 'activation-50k-overflow', 'path',
			'/Dense/unselected/overflow-50k.jpg', 'overflow-50k.jpg', false, 'image/jpeg',
			'activation-50k-overflow', 100, 'active', $4::uuid)
		RETURNING source_object_id::text`, grant.ID, grant.ConnectorAccountID, libraryID, paddingStep.ScanID).
		Scan(&overflowObjectID); err != nil {
		t.Fatalf("insert dense 50,001st supported object: %v", err)
	}
	var activeAfterOverflowInsert int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND state = 'active'`, grant.ID).
		Scan(&activeAfterOverflowInsert); err != nil {
		t.Fatal(err)
	}
	if activeAfterOverflowInsert != targetObjects+1 {
		t.Fatalf("dense active objects after overflow witness = %d, want 50001", activeAfterOverflowInsert)
	}
	var overflowCandidateDecisions int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND source_object_id = $2::uuid AND policy_id = $3::uuid`,
		grant.ID, overflowObjectID, policy.Policy.ID).Scan(&overflowCandidateDecisions); err != nil {
		t.Fatal(err)
	}
	if overflowCandidateDecisions != 0 {
		t.Fatalf("50,001st object received %d decisions for active ruled default-exclude policy, want zero",
			overflowCandidateDecisions)
	}

	selectionBeforeOverflowAttempt, err := coordinator.GetSelection(ctx, session, grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if selectionBeforeOverflowAttempt.ActivePolicy.ID != policy.Policy.ID || previousPolicyID == policy.Policy.ID {
		t.Fatalf("dense overflow attempt policies active=%q attempted=%q",
			selectionBeforeOverflowAttempt.ActivePolicy.ID, previousPolicyID)
	}
	beforeOverflowAttempt, err := readAuthority()
	if err != nil {
		t.Fatal(err)
	}
	var previousPolicyDecisionsBefore int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid`, grant.ID, previousPolicyID).
		Scan(&previousPolicyDecisionsBefore); err != nil {
		t.Fatal(err)
	}
	overflowActivation, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.ID, previousPolicyID, "dense-dav-activation-50001")
	if err != nil || overflowActivation.Activation == nil || overflowActivation.Activated {
		t.Fatalf("enqueue 50,001-object activation: %+v error=%v", overflowActivation, err)
	}
	queuedAuthority, err := readAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if queuedAuthority != beforeOverflowAttempt {
		t.Fatal("queued 50,001-object activation changed authority before coverage")
	}
	overflowActivation = driveSelectionActivationWork(t, ctx, pool, coordinator, session, grant.ID, overflowActivation)
	if overflowActivation.State.ActivePolicy.ID != previousPolicyID || overflowActivation.State.SelectionGeneration != selectionBeforeOverflowAttempt.SelectionGeneration+1 || overflowActivation.Evaluation.Evaluated != 50001 {
		t.Fatalf("50,001-object activation did not complete: %+v", overflowActivation)
	}
	var previousPolicyDecisionsAfter int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid AND policy_id=$2::uuid`, grant.ID, previousPolicyID).Scan(&previousPolicyDecisionsAfter); err != nil {
		t.Fatal(err)
	}
	if previousPolicyDecisionsAfter != 50001 || previousPolicyDecisionsAfter < previousPolicyDecisionsBefore {
		t.Fatalf("50,001-object candidate coverage=%d", previousPolicyDecisionsAfter)
	}

}
