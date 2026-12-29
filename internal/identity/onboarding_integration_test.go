//go:build integration

package identity

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCreateInitialLibraryAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var existingUsers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&existingUsers); err != nil {
		t.Fatal(err)
	}
	if existingUsers != 0 {
		t.Skipf("onboarding integration requires an isolated database with no users; found %d", existingUsers)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	username := "admin." + suffix
	viewerUsername := "viewer." + suffix
	originalStoreKey := "onboarding-original-" + suffix
	previewStoreKey := "onboarding-preview-" + suffix
	requestPrefix := "onboarding-" + suffix
	password := []byte("onboarding integration password")
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.libraries WHERE library_key = $1`, initialLibraryKey)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.audit_events WHERE request_id LIKE $1`, requestPrefix+"%")
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE username IN ($1, $2)`, username, viewerUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.stores WHERE backend_key IN ($1, $2)`, originalStoreKey, previewStoreKey)
	})

	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{ManagedOriginalStoreKey: originalStoreKey, PreviewStoreKey: previewStoreKey})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := repository.BootstrapAdmin(ctx, BootstrapInput{
		Username: username, DisplayName: "Onboarding Admin", Password: password,
	}, requestPrefix+"-bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	issuedOne, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-one", requestPrefix+"-login-one")
	if err != nil {
		t.Fatal(err)
	}
	issuedTwo, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-two", requestPrefix+"-login-two")
	if err != nil {
		t.Fatal(err)
	}
	sessionOne, err := repository.ResolveSession(ctx, issuedOne.Token)
	if err != nil {
		t.Fatal(err)
	}
	sessionTwo, err := repository.ResolveSession(ctx, issuedTwo.Token)
	if err != nil {
		t.Fatal(err)
	}

	// A conflicting pre-existing store must leave no library or second store
	// behind. The failed action is one rolled-back serializable transaction.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 's3')`, originalStoreKey); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, NewLibrary{Name: "Photos"}, requestPrefix+"-bad-store"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting store CreateInitialLibrary() = %v, want conflict", err)
	}
	var librariesAfterConflict, storesAfterConflict int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.libraries),
			(SELECT count(*) FROM carlina.stores WHERE backend_key = $1)`, previewStoreKey).
		Scan(&librariesAfterConflict, &storesAfterConflict); err != nil {
		t.Fatal(err)
	}
	if librariesAfterConflict != 0 || storesAfterConflict != 0 {
		t.Fatalf("failed onboarding left libraries=%d preview stores=%d", librariesAfterConflict, storesAfterConflict)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.stores WHERE backend_key = $1`, originalStoreKey); err != nil {
		t.Fatal(err)
	}

	type callResult struct {
		result OnboardingLibraryResult
		err    error
	}
	start := make(chan struct{})
	results := make(chan callResult, 2)
	var calls sync.WaitGroup
	for index, session := range []Session{sessionOne, sessionTwo} {
		index, session := index, session
		calls.Add(1)
		go func() {
			defer calls.Done()
			<-start
			result, callErr := repository.CreateInitialLibrary(ctx, session, NewLibrary{Name: "Photos"},
				requestPrefix+"-race-"+strconv.Itoa(index))
			results <- callResult{result: result, err: callErr}
		}()
	}
	close(start)
	calls.Wait()
	close(results)
	createdCount := 0
	var created OnboardingLibraryResult
	for result := range results {
		if result.err != nil {
			t.Fatalf("racing CreateInitialLibrary() = %v", result.err)
		}
		if result.result.Created {
			createdCount++
			created = result.result
		}
	}
	if createdCount != 1 || created.Membership.LibraryKey != initialLibraryKey ||
		created.Membership.Role != MembershipRoleOwner || created.Membership.LocationPrecision != "exact" {
		t.Fatalf("race results created=%d result=%+v", createdCount, created)
	}
	var libraryCount, activeOwnerCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.libraries),
			(SELECT count(*) FROM carlina.library_memberships WHERE user_id = $1::uuid AND state = 'active' AND role = 'owner')`, admin.ID).
		Scan(&libraryCount, &activeOwnerCount); err != nil {
		t.Fatal(err)
	}
	if libraryCount != 1 || activeOwnerCount != 1 {
		t.Fatalf("post-race topology libraries=%d active owners=%d", libraryCount, activeOwnerCount)
	}
	replay, err := repository.CreateInitialLibrary(ctx, sessionOne, NewLibrary{Name: "Photos"}, requestPrefix+"-replay")
	if err != nil || replay.Created || replay.Membership != created.Membership {
		t.Fatalf("exact replay = %+v, %v; want unchanged %+v", replay, err, created.Membership)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, NewLibrary{Name: "Changed Photos"}, requestPrefix+"-changed-name"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed-name replay = %v, want conflict", err)
	}
	for language, want := range map[string]error{"en": nil, "pl": ErrConflict} {
		if _, err := repository.CreateInitialLibrary(ctx, sessionOne, NewLibrary{Name: "Photos", Language: language}, requestPrefix+"-language"); !errors.Is(err, want) {
			t.Errorf("a replay with tags in %q = %v, want %v", language, err, want)
		}
	}

	if _, err := repository.CreateLocalUser(ctx, sessionOne, CreateLocalUserInput{
		Username: viewerUsername, DisplayName: "Onboarding Viewer", SystemRole: SystemRoleUser, Password: password,
	}, requestPrefix+"-viewer"); err != nil {
		t.Fatal(err)
	}
	viewerIssued, err := repository.AuthenticateLocal(ctx, viewerUsername, password, "onboarding-viewer", requestPrefix+"-viewer-login")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, viewerIssued.Session, NewLibrary{Name: "Photos"}, requestPrefix+"-viewer-create"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin CreateInitialLibrary() = %v, want forbidden", err)
	}

	previousNow := repository.now
	repository.now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, NewLibrary{Name: "Photos"}, requestPrefix+"-expired"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired session CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	repository.now = previousNow
	revokedIssued, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-revoked", requestPrefix+"-revoked-login")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.RevokeSession(ctx, revokedIssued.Session, "test_cleanup", requestPrefix+"-revoke"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, revokedIssued.Session, NewLibrary{Name: "Photos"}, requestPrefix+"-revoked"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked session CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.users SET auth_revision = auth_revision + 1 WHERE user_id = $1::uuid`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionTwo, NewLibrary{Name: "Photos"}, requestPrefix+"-stale-revision"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("stale revision CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	currentAfterRevision, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-current", requestPrefix+"-current-login")
	if err != nil {
		t.Fatal(err)
	}
	if replayed, err := repository.CreateInitialLibrary(ctx, currentAfterRevision.Session, NewLibrary{Name: "Photos"}, requestPrefix+"-signed-in-again"); err != nil || replayed.Created {
		t.Fatalf("replay after signing in again = (%+v, %v), want existing initial library", replayed, err)
	}

	var auditSessionID, auditRequestID, auditSubjectID string
	if err := pool.QueryRow(ctx, `
		SELECT actor_session_id::text, request_id, subject_id
		FROM carlina.audit_events
		WHERE event_type = 'identity.initial_library_created'
		ORDER BY created_at DESC, event_id DESC
		LIMIT 1`).Scan(&auditSessionID, &auditRequestID, &auditSubjectID); err != nil {
		t.Fatal(err)
	}
	if (auditSessionID != sessionOne.ID && auditSessionID != sessionTwo.ID) ||
		(auditRequestID != requestPrefix+"-race-0" && auditRequestID != requestPrefix+"-race-1") || auditSubjectID != created.Membership.LibraryID {
		t.Fatalf("creation audit session=%q request=%q subject=%q", auditSessionID, auditRequestID, auditSubjectID)
	}
}
