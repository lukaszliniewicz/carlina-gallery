//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestTargetedNextcloudUploadReconciliationAgainstPostgreSQL intentionally
// uses a dedicated environment variable so it cannot share the broad source
// integration fixture database. It covers the no-full-scan path against the
// live schema while normal test runs compile and skip it.
func TestTargetedNextcloudUploadReconciliationAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var users int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if users != 0 {
		t.Fatalf("targeted upload integration database is not isolated: found %d users", users)
	}

	var originalStoreID, derivativeStoreID, libraryID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ('source-upload-original', 'local') RETURNING store_id::text`).Scan(&originalStoreID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ('source-upload-derivative', 'local') RETURNING store_id::text`).Scan(&derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"source-upload", "Source upload", originalStoreID, derivativeStoreID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}

	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("source-upload-test", []byte("0123456789abcdef0123456789abcdef"))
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
	keyService, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal(err)
	}
	adminPassword := []byte("source upload integration admin password")
	admin, err := identities.BootstrapAdmin(ctx, identity.BootstrapInput{
		Username: "uploadadmin", DisplayName: "Upload admin", Password: adminPassword,
	}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	ownerPassword := []byte("source upload integration owner password")
	owner, err := identities.CreateLocalUser(ctx, admin.ID, identity.CreateLocalUserInput{
		Username: "uploadowner", DisplayName: "Upload owner", Password: ownerPassword,
	}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, owner.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleOwner,
	}, "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, admin.ID, libraryID, admin.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleContributor,
	}, "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	issued, err := identities.AuthenticateLocal(ctx, "uploadowner", ownerPassword, "source upload", "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	adminIssued, err := identities.AuthenticateLocal(ctx, "uploadadmin", adminPassword, "source upload", "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, err := identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	session, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	remoteURL := "https://upload.example.test"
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
	flow, secret, err := identities.CreateNextcloudFlow(ctx, &session, remoteFence, remoteURL,
		"https://upload.example.test/flow", "https://upload.example.test/poll",
		[]byte("source-upload-poll-token-long-enough"), "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	password := []byte("source upload app password")
	connector, _, err := identities.CompleteNextcloudFlow(ctx, remoteFence, poll, identity.NextcloudAccountInput{
		ServerURL: remoteURL, UserID: "upload-user", LoginName: "upload-login",
		DisplayName: "Upload Nextcloud", Capabilities: map[string]any{},
	}, password, "source upload", "source-upload-test")
	clearBytes(password)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: &browseDAV{}},
		CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: connector.ID, LibraryID: libraryID, RootPath: "/Photos",
	}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	destinations, err := coordinator.ListNextcloudUploadDestinations(ctx, session)
	if err != nil || len(destinations) != 1 || destinations[0].ID != nextcloudUploadDestinationPrefix+grant.Grant.ID {
		t.Fatalf("ListNextcloudUploadDestinations() = %+v, %v", destinations, err)
	}
	if hidden, listErr := coordinator.ListNextcloudUploadDestinations(ctx, adminSession); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListNextcloudUploadDestinations(non-owner contributor) = %+v, %v", hidden, listErr)
	}
	if _, resolveErr := coordinator.ResolveNextcloudUploadTarget(ctx, adminSession, NextcloudUploadTargetInput{
		DestinationID: destinations[0].ID, RelativeChild: "/", Filename: "Lake.jpg",
	}); !errors.Is(resolveErr, ErrNotFound) {
		t.Fatalf("ResolveNextcloudUploadTarget(non-owner contributor) = %v", resolveErr)
	}
	target, err := coordinator.ResolveNextcloudUploadTarget(ctx, session, NextcloudUploadTargetInput{
		DestinationID: destinations[0].ID, RelativeChild: "/", Filename: "Lake.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	verified := VerifiedNextcloudUploadObject{
		Path: target.FinalPath, FileID: "upload-file-1", ETag: `"upload-v1"`, Bytes: 42, MediaType: "image/jpeg",
	}
	first, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
	if err != nil || !first.Created || first.Materialization.State != "requested" || first.Materialization.JobID == "" {
		t.Fatalf("ReconcileUploadedNextcloudObject(first) = %+v, %v", first, err)
	}
	replay, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
	if err != nil || replay.Created || replay.SourceObjectID != first.SourceObjectID || replay.Materialization.ID != first.Materialization.ID {
		t.Fatalf("ReconcileUploadedNextcloudObject(replay) = %+v, %v", replay, err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, VerifiedNextcloudUploadObject{
		Path: target.FinalPath, FileID: "upload-file-1", ETag: `"upload-v2"`, Bytes: 42, MediaType: "image/jpeg",
	}, "source-upload-test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed verified facts error = %v", err)
	}
	// The target-specific reconciliation locks the concrete library and
	// derivative-store rows before it can create an asset or enqueue a job.
	// An offline store must therefore reject the attempt without a partial
	// observation, object, or materialization.
	offlineTarget, err := coordinator.ResolveNextcloudUploadTarget(ctx, session, NextcloudUploadTargetInput{
		DestinationID: destinations[0].ID, RelativeChild: "/", Filename: "Offline.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state = 'offline' WHERE store_id = $1::uuid`, derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, offlineTarget, VerifiedNextcloudUploadObject{
		Path: offlineTarget.FinalPath, FileID: "upload-file-offline", ETag: `"upload-offline-v1"`, Bytes: 42, MediaType: "image/jpeg",
	}, "source-upload-test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("offline derivative store reconciliation error = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state = 'active' WHERE store_id = $1::uuid`, derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	var scans, objects int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.source_scans WHERE source_binding_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid)
	`, target.SourceBindingID).Scan(&scans, &objects); err != nil || scans != 1 || objects != 1 {
		t.Fatalf("targeted reconciliation scan/object counts = %d/%d, %v", scans, objects, err)
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, session, grant.Grant.ID, CreateSelectionPolicyInput{Definition: SelectionDefinition{
		Name: "Exclude root upload", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/Lake.jpg"}},
	}}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.Grant.ID, policy.Policy.ID, "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("policy-drift reconciliation error = %v", err)
	}
	var materializations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id = $1::uuid`, first.SourceObjectID).Scan(&materializations); err != nil || materializations != 1 {
		t.Fatalf("policy drift mutated materializations = %d, %v", materializations, err)
	}
	if err := identities.RevokeSession(ctx, session, "test_cleanup", "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked-session reconciliation error = %v", err)
	}
}
