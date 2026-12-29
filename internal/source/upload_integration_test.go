//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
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

	var originalStoreID, previewStoreID, libraryID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ('source-upload-original', 'local') RETURNING store_id::text`).Scan(&originalStoreID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ('source-upload-preview', 'local') RETURNING store_id::text`).Scan(&previewStoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibrary(ctx, pool,
		"source-upload", "Source upload", originalStoreID, previewStoreID); insertErr != nil {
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
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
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
	adminSession := identity.Session{ID: testsupport.SignedIn(t, pool, admin.ID), User: admin}
	ownerPassword := []byte("source upload integration owner password")
	owner, err := identities.CreateLocalUser(ctx, adminSession, identity.CreateLocalUserInput{
		Username: "uploadowner", DisplayName: "Upload owner", Password: ownerPassword,
	}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, adminSession, libraryID, owner.ID, identity.SetMembershipInput{
		Role: identity.MembershipRoleOwner,
	}, "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := identities.SetMembership(ctx, adminSession, libraryID, admin.ID, identity.SetMembershipInput{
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
	adminSession, err = identities.ResolveSession(ctx, adminIssued.Token)
	if err != nil {
		t.Fatal(err)
	}
	session, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	remoteURL := "https://upload.example.test"
	server := saveNextcloudServer(t, ctx, pool, identities, remoteURL)
	flow, secret, err := identities.CreateNextcloudFlow(ctx, &session, server,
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
	connector, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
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
	dav := &uploadedDAV{stat: nextcloud.DAVObjectStat{
		Path: "/Photos/Lake.jpg", FileID: "upload-file-1", ETag: `"upload-v1"`, Bytes: 42,
	}}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: dav},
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
	if err != nil || len(destinations) != 1 || destinations[0].LibraryID != libraryID {
		t.Fatalf("ListNextcloudUploadDestinations() = %+v, %v", destinations, err)
	}
	if hidden, listErr := coordinator.ListNextcloudUploadDestinations(ctx, adminSession); listErr != nil || len(hidden) != 0 {
		t.Fatalf("ListNextcloudUploadDestinations(non-owner contributor) = %+v, %v", hidden, listErr)
	}
	destinationID := nextcloudUploadDestinationPrefix + grant.Grant.ID
	if _, resolveErr := coordinator.ResolveNextcloudUploadTarget(ctx, adminSession, UploadTargetInput{
		DestinationID: destinationID, RelativeChild: "/", Filename: "Lake.jpg",
	}); !errors.Is(resolveErr, ErrNotFound) {
		t.Fatalf("ResolveNextcloudUploadTarget(non-owner contributor) = %v", resolveErr)
	}
	target, err := coordinator.ResolveNextcloudUploadTarget(ctx, session, UploadTargetInput{
		DestinationID: destinationID, RelativeChild: "/", Filename: "Lake.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	verified := VerifiedNextcloudUploadObject{
		Path: target.FinalPath, FileID: "upload-file-1", ETag: `"upload-v1"`, Bytes: 42, MediaType: "image/jpeg",
	}
	first, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
	if err != nil || first.Materialization.State != "requested" {
		t.Fatalf("ReconcileUploadedNextcloudObject(first) = %+v, %v", first, err)
	}
	replay, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
	if err != nil || replay.SourceObjectID != first.SourceObjectID || replay.Materialization != first.Materialization {
		t.Fatalf("ReconcileUploadedNextcloudObject(replay) = %+v, %v", replay, err)
	}
	// The file has arrived, so whatever happened to it or to the folder since is no
	// reason to call the upload a failure.
	for _, change := range []string{
		`UPDATE carlina.source_objects SET etag = '"upload-v2"', modified_at = clock_timestamp(), permissions = 'RGDNVW' WHERE source_binding_id = $1::uuid`,
		`UPDATE carlina.source_objects SET media_type = 'image/png' WHERE source_binding_id = $1::uuid`,
		`UPDATE carlina.source_objects SET path = '/Photos/.carlina-upload-0123.jpg', name = '.carlina-upload-0123.jpg' WHERE source_binding_id = $1::uuid`,
		`UPDATE carlina.source_objects SET state = 'missing', missing_at = clock_timestamp() WHERE source_binding_id = $1::uuid`,
	} {
		if _, err := pool.Exec(ctx, change, target.SourceBindingID); err != nil {
			t.Fatal(err)
		}
		linked, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
		if err != nil || linked.SourceObjectID != first.SourceObjectID {
			t.Fatalf("after %s: %+v, %v", change, linked, err)
		}
		var path, state string
		if err := pool.QueryRow(ctx, `SELECT path, state FROM carlina.source_objects WHERE source_object_id = $1::uuid`,
			first.SourceObjectID).Scan(&path, &state); err != nil || path != target.FinalPath || state != "active" {
			t.Fatalf("after %s the file is %s at %s, %v", change, state, path, err)
		}
	}
	// Somebody has moved it since Nextcloud was asked, and a scan has seen that. The upload
	// is over all the same, and must not put the file back to where it was.
	moveTo := func(path string) {
		if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET path = $2, name = 'Pond.jpg', etag = '"upload-v3"' WHERE source_binding_id = $1::uuid`,
			target.SourceBindingID, path); err != nil {
			t.Fatal(err)
		}
	}
	const moved = "/Photos/2026/Pond.jpg"
	moveTo(moved)
	linked, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test")
	if err != nil || linked.SourceObjectID != first.SourceObjectID {
		t.Fatalf("after a move: %+v, %v", linked, err)
	}
	var place, etag, chosen string
	if err := pool.QueryRow(ctx, `
		SELECT file.path, file.etag, decision.normalized_path FROM carlina.source_objects AS file
		JOIN carlina.source_selection_decisions AS decision USING (source_object_id) WHERE source_object_id = $1::uuid`,
		first.SourceObjectID).Scan(&place, &etag, &chosen); err != nil || place != moved || etag != `"upload-v3"` || chosen != "/2026/Pond.jpg" {
		t.Fatalf("a moved file is at %s with %s, chosen as %s, %v", place, etag, chosen, err)
	}
	moveTo(target.FinalPath)
	var objects int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid`, target.SourceBindingID).Scan(&objects); err != nil || objects != 1 {
		t.Fatalf("one upload made %d files, %v", objects, err)
	}
	imports := func() (requested int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id = $1::uuid`,
			first.SourceObjectID).Scan(&requested); err != nil {
			t.Fatal(err)
		}
		return requested
	}
	before := imports()
	policy, err := coordinator.CreateSelectionPolicy(ctx, session, grant.Grant.ID, CreateSelectionPolicyInput{Definition: SelectionDefinition{
		Name: "Exclude root upload", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/Lake.jpg"}},
	}}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.Grant.ID, policy.Policy.ID, "source-upload-test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("policy-drift reconciliation error = %v", err)
	}
	policy, err = coordinator.CreateSelectionPolicy(ctx, session, grant.Grant.ID, CreateSelectionPolicyInput{Definition: SelectionDefinition{
		Name: "Exclude another folder", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/2026/Pond.jpg"}},
	}}, "source-upload-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, grant.Grant.ID, policy.Policy.ID, "source-upload-test", nil); err != nil {
		t.Fatal(err)
	}
	moveTo(moved)
	// Trying again would not help, so Nextcloud's answer comes with the error.
	if result, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test"); !errors.Is(err, ErrChanged) || !result.Publication.Valid() {
		t.Fatalf("a file that was moved to where it is left out: %+v, %v", result, err)
	}
	if after := imports(); after != before {
		t.Fatalf("a file that is left out now was imported: %d imports, %d before", after, before)
	}
	if err := identities.RevokeSession(ctx, session, "test_cleanup", "source-upload-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, session, target, verified, "source-upload-test"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked-session reconciliation error = %v", err)
	}
}
