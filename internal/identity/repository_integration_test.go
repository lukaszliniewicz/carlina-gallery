//go:build integration

package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestIdentityLifecycleAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Bootstrap is deliberately one-shot. Do not mutate a database that already
	// contains principals; integration runs must point at an isolated database.
	var existingUsers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&existingUsers); err != nil {
		t.Fatal(err)
	}
	if existingUsers != 0 {
		t.Skipf("identity integration requires an isolated database with no users; found %d", existingUsers)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "identity-" + suffix
	libraryKey := "identity-" + suffix
	var storeID, libraryID string
	var testUserIDs []string
	var testFlowIDs []string
	var testCleanupIDs []string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		libraryKey, "Identity integration", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		for _, userID := range testUserIDs {
			_, _ = pool.Exec(cleanupContext, `
				DELETE FROM carlina.audit_events
				WHERE actor_user_id = $1::uuid OR subject_id = $1`, userID)
		}
		for _, flowID := range testFlowIDs {
			_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid`, flowID)
		}
		for _, cleanupID := range testCleanupIDs {
			_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id = $1::uuid`, cleanupID)
		}
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.audit_events WHERE request_id = $1`, "integration-"+suffix)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE username IN ($1, $2)`, "admin."+suffix, "viewer."+suffix)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.libraries WHERE library_id = $1::uuid`, libraryID)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.stores WHERE store_id = $1::uuid`, storeID)
	})

	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	previousCredentialCipher, err := NewCredentialCipher("integration-previous", []byte("abcdefghijklmnopqrstuvwxyz012345"))
	if err != nil {
		t.Fatal(err)
	}
	credentialCipher, err := NewCredentialCipher("integration-active", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	credentialKeyring, err := NewCredentialKeyring(credentialCipher, previousCredentialCipher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 1
		WHERE singleton`, previousCredentialCipher.KeyID()); err != nil {
		t.Fatal(err)
	}
	var installationID string
	if err := pool.QueryRow(ctx, `
		SELECT installation_id::text
		FROM carlina.installation
		WHERE singleton`).Scan(&installationID); err != nil {
		t.Fatal(err)
	}
	previousEnvelope, err := NewCredentialKeyring(previousCredentialCipher)
	if err != nil {
		t.Fatal(err)
	}
	attestationPurpose, err := credentialpurpose.GenerationAttestation(installationID, 1, previousCredentialCipher.KeyID())
	if err != nil {
		t.Fatal(err)
	}
	attestationPlaintext, err := json.Marshal(struct {
		SchemaVersion  int64  `json:"schema_version"`
		InstallationID string `json:"installation_id"`
		KeyGeneration  int64  `json:"key_generation"`
		ActiveKeyID    string `json:"active_key_id"`
	}{
		SchemaVersion: 1, InstallationID: installationID, KeyGeneration: 1, ActiveKeyID: previousCredentialCipher.KeyID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clearBytesForTest(attestationPlaintext)
	attestationEnvelope, err := previousEnvelope.Seal(attestationPurpose, attestationPlaintext)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.credential_key_attestations
			(installation_id, key_generation, active_key_id, key_id, nonce, ciphertext, envelope_version)
		VALUES ($1::uuid, 1, $2, $3, $4, $5, 1)`,
		installationID, previousCredentialCipher.KeyID(), attestationEnvelope.KeyID, attestationEnvelope.Nonce,
		attestationEnvelope.Ciphertext); err != nil {
		attestationEnvelope.Wipe()
		t.Fatal(err)
	}
	attestationEnvelope.Wipe()
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{CredentialKeyring: credentialKeyring})
	if err != nil {
		t.Fatal(err)
	}
	remoteServer := "https://cloud.example.test"
	originFixtureTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	remoteRevisionID, err := testsupport.EnsureNextcloudOriginActive(ctx, originFixtureTransaction, remoteServer)
	if err != nil {
		_ = originFixtureTransaction.Rollback(ctx)
		t.Fatalf("ensure active Nextcloud origin fixture: %v", err)
	}
	if err := originFixtureTransaction.Commit(ctx); err != nil {
		t.Fatalf("commit active Nextcloud origin fixture: %v", err)
	}
	remoteFence, err := nextcloudorigin.ResolvePinned(ctx, pool, remoteRevisionID)
	if err != nil {
		t.Fatalf("resolve active Nextcloud origin fixture: %v", err)
	}
	var previousCleanupID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&previousCleanupID); err != nil {
		t.Fatal(err)
	}
	envelope, err := previousEnvelope.Seal(nextcloudCleanupPurpose(previousCleanupID), []byte("nextcloud previous cleanup password"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups
			(cleanup_id, origin_revision_id, server_url, login_name, secret_hash, reason, key_id, nonce, ciphertext, envelope_version)
		VALUES ($1::uuid, $2::uuid, $3, 'previous-cleanup', $4, 'integration_cleanup', $5, $6, $7, 1)`,
		previousCleanupID, remoteRevisionID, remoteServer, hashSecretBytes([]byte("nextcloud previous cleanup password")), envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		envelope.Wipe()
		t.Fatal(err)
	}
	envelope.Wipe()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 2
		WHERE singleton`, credentialCipher.KeyID()); err != nil {
		t.Fatal(err)
	}
	testCleanupIDs = append(testCleanupIDs, previousCleanupID)
	previousCleanups, err := repository.LoadPendingNextcloudCredentialCleanups(ctx, 10)
	if err != nil || len(previousCleanups) != 1 || previousCleanups[0].CleanupID != previousCleanupID ||
		string(previousCleanups[0].AppPassword) != "nextcloud previous cleanup password" {
		t.Fatalf("previous-key pending Nextcloud cleanup = %+v, %v", previousCleanups, err)
	}
	if err := repository.MarkNextcloudCredentialCleanupComplete(ctx, remoteFence, previousCleanupID); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkNextcloudCredentialCleanupComplete(ctx, remoteFence, previousCleanupID); err != nil {
		t.Fatalf("idempotent previous cleanup completion = %v", err)
	}
	clearPendingCleanups(previousCleanups)
	var previousTerminalKey, previousTerminalNonce, previousTerminalCipher bool
	var previousTerminalVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id IS NULL, nonce IS NULL, ciphertext IS NULL, envelope_version
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid`, previousCleanupID).Scan(
		&previousTerminalKey, &previousTerminalNonce, &previousTerminalCipher, &previousTerminalVersion); err != nil ||
		!previousTerminalKey || !previousTerminalNonce || !previousTerminalCipher || previousTerminalVersion != 2 {
		t.Fatalf("previous cleanup terminal envelope key=%t nonce=%t ciphertext=%t version=%d error=%v",
			previousTerminalKey, previousTerminalNonce, previousTerminalCipher, previousTerminalVersion, err)
	}
	// An authority change obtains FOR UPDATE. A writer must be blocked by that
	// installation lock before it can touch a cleanup row, preserving the ADR's
	// installation-before-domain lock order under concurrency.
	authorityTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer authorityTransaction.Rollback(ctx) //nolint:errcheck
	var lockedAuthorityKey string
	var lockedAuthorityGeneration int64
	if err := authorityTransaction.QueryRow(ctx, `
		SELECT credential_active_key_id, credential_key_generation
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&lockedAuthorityKey, &lockedAuthorityGeneration); err != nil {
		t.Fatal(err)
	}
	blockedPassword := []byte("nextcloud authority-lock cleanup password")
	blockedResult := make(chan error, 1)
	go func() {
		blockedResult <- repository.EnqueueNextcloudCredentialCleanup(ctx, remoteRevisionID, remoteServer, "authority-lock",
			blockedPassword, "integration_cleanup")
	}()
	select {
	case result := <-blockedResult:
		t.Fatalf("cleanup writer completed while authority lock was held: %v", result)
	case <-time.After(150 * time.Millisecond):
	}
	if err := authorityTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-blockedResult; err != nil {
		t.Fatalf("cleanup writer after authority lock = %v", err)
	}
	clearBytesForTest(blockedPassword)
	lockedCleanups, err := repository.LoadPendingNextcloudCredentialCleanups(ctx, 10)
	if err != nil || len(lockedCleanups) != 1 || string(lockedCleanups[0].AppPassword) != "nextcloud authority-lock cleanup password" {
		t.Fatalf("authority-lock cleanup = %+v, %v", lockedCleanups, err)
	}
	testCleanupIDs = append(testCleanupIDs, lockedCleanups[0].CleanupID)
	if err := repository.MarkNextcloudCredentialCleanupComplete(ctx, remoteFence, lockedCleanups[0].CleanupID); err != nil {
		t.Fatal(err)
	}
	clearPendingCleanups(lockedCleanups)
	failureBarrierPassword := []byte("nextcloud cleanup-failure barrier password")
	if err := repository.EnqueueNextcloudCredentialCleanup(ctx, remoteRevisionID, remoteServer, "failure-barrier",
		failureBarrierPassword, "integration_cleanup"); err != nil {
		t.Fatal(err)
	}
	clearBytesForTest(failureBarrierPassword)
	failureBarrierCleanups, err := repository.LoadPendingNextcloudCredentialCleanups(ctx, 10)
	if err != nil || len(failureBarrierCleanups) != 1 {
		clearPendingCleanups(failureBarrierCleanups)
		t.Fatalf("cleanup-failure barrier setup = %+v, %v", failureBarrierCleanups, err)
	}
	failureBarrierCleanupID := failureBarrierCleanups[0].CleanupID
	clearPendingCleanups(failureBarrierCleanups)
	testCleanupIDs = append(testCleanupIDs, failureBarrierCleanupID)
	failureAuthorityTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer failureAuthorityTransaction.Rollback(ctx) //nolint:errcheck
	if _, err := failureAuthorityTransaction.Exec(ctx, `
		SELECT installation_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	failureResult := make(chan error, 1)
	go func() {
		failureResult <- repository.RecordNextcloudCredentialCleanupFailure(ctx, remoteFence, failureBarrierCleanupID, "remote_delete_failed")
	}()
	select {
	case result := <-failureResult:
		t.Fatalf("cleanup-failure writer completed while authority lock was held: %v", result)
	case <-time.After(150 * time.Millisecond):
	}
	failureProbe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var failureProbeID string
	failureProbeErr := failureProbe.QueryRow(ctx, `
		SELECT cleanup_id::text
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid
		FOR UPDATE NOWAIT`, failureBarrierCleanupID).Scan(&failureProbeID)
	_ = failureProbe.Rollback(ctx)
	if failureProbeErr != nil {
		t.Fatalf("cleanup-failure path locked cleanup before installation authority: %v", failureProbeErr)
	}
	if err := failureAuthorityTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-failureResult; err != nil {
		t.Fatalf("authority-ordered cleanup failure = %v", err)
	}
	var failureBarrierAttempts int
	var failureBarrierVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT attempt_count, envelope_version
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid`, failureBarrierCleanupID).Scan(
		&failureBarrierAttempts, &failureBarrierVersion); err != nil || failureBarrierAttempts != 1 || failureBarrierVersion != 1 {
		t.Fatalf("cleanup-failure metadata attempts=%d version=%d error=%v", failureBarrierAttempts, failureBarrierVersion, err)
	}
	if err := repository.MarkNextcloudCredentialCleanupComplete(ctx, remoteFence, failureBarrierCleanupID); err != nil {
		t.Fatal(err)
	}
	pendingPassword := []byte("nextcloud pending cleanup password")
	if err := repository.EnqueueNextcloudCredentialCleanup(ctx, remoteRevisionID, remoteServer, "cleanup-user",
		pendingPassword, "integration_cleanup"); err != nil {
		t.Fatal(err)
	}
	cleanups, err := repository.LoadPendingNextcloudCredentialCleanups(ctx, 10)
	if err != nil || len(cleanups) != 1 || string(cleanups[0].AppPassword) != string(pendingPassword) {
		t.Fatalf("pending Nextcloud cleanup = %+v, %v", cleanups, err)
	}
	testCleanupIDs = append(testCleanupIDs, cleanups[0].CleanupID)
	var pendingCleanupKeyID string
	var pendingCleanupVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id, envelope_version
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid AND state = 'pending'`, cleanups[0].CleanupID).Scan(
		&pendingCleanupKeyID, &pendingCleanupVersion); err != nil ||
		pendingCleanupKeyID != credentialCipher.KeyID() || pendingCleanupVersion != 1 {
		t.Fatalf("pending cleanup active envelope key=%q version=%d error=%v",
			pendingCleanupKeyID, pendingCleanupVersion, err)
	}
	if err := repository.RecordNextcloudCredentialCleanupFailure(ctx, remoteFence, cleanups[0].CleanupID, "remote_delete_failed"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid`, cleanups[0].CleanupID).Scan(&pendingCleanupVersion); err != nil || pendingCleanupVersion != 1 {
		t.Fatalf("cleanup failure envelope version=%d error=%v, want unchanged version one", pendingCleanupVersion, err)
	}
	if err := repository.MarkNextcloudCredentialCleanupComplete(ctx, remoteFence, cleanups[0].CleanupID); err != nil {
		t.Fatal(err)
	}
	var cleanupTerminalKey, cleanupTerminalNonce, cleanupTerminalCipher bool
	var cleanupTerminalVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id IS NULL, nonce IS NULL, ciphertext IS NULL, envelope_version
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid`, cleanups[0].CleanupID).Scan(
		&cleanupTerminalKey, &cleanupTerminalNonce, &cleanupTerminalCipher, &cleanupTerminalVersion); err != nil ||
		!cleanupTerminalKey || !cleanupTerminalNonce || !cleanupTerminalCipher || cleanupTerminalVersion != 2 {
		t.Fatalf("cleanup terminal envelope key=%t nonce=%t ciphertext=%t version=%d error=%v",
			cleanupTerminalKey, cleanupTerminalNonce, cleanupTerminalCipher, cleanupTerminalVersion, err)
	}
	clearPendingCleanups(cleanups)
	clearBytesForTest(pendingPassword)
	adminPassword := []byte("integration admin password")
	admin, err := repository.BootstrapAdmin(ctx, BootstrapInput{
		Username: "admin." + suffix, DisplayName: "Integration Admin", Email: "admin@example.test", Password: adminPassword,
	}, "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	if admin.SystemRole != SystemRoleAdmin {
		t.Fatalf("admin = %+v", admin)
	}
	testUserIDs = append(testUserIDs, admin.ID)
	memberships, err := repository.ListMemberships(ctx, admin.ID)
	if err != nil {
		t.Fatalf("bootstrap memberships = %+v, %v", memberships, err)
	}
	foundLibrary := false
	for _, membership := range memberships {
		if membership.LibraryID == libraryID && membership.Role == MembershipRoleOwner {
			foundLibrary = true
			break
		}
	}
	if !foundLibrary {
		t.Fatalf("bootstrap memberships do not contain owned test library %s: %+v", libraryID, memberships)
	}
	if _, err := repository.BootstrapAdmin(ctx, BootstrapInput{
		Username: "other." + suffix, DisplayName: "Other", Password: adminPassword,
	}, "integration-"+suffix); !errors.Is(err, ErrAlreadyBootstrapped) {
		t.Fatalf("second BootstrapAdmin() = %v", err)
	}

	if _, err := repository.AuthenticateLocal(ctx, "admin."+suffix, []byte("wrong but long password"), "integration", "integration-"+suffix); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong AuthenticateLocal() = %v", err)
	}
	issued, err := repository.AuthenticateLocal(ctx, "admin."+suffix, adminPassword, "integration", "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := repository.ResolveSession(ctx, issued.Token)
	if err != nil || resolved.User.ID != admin.ID || !ValidateCSRF(resolved, issued.CSRFToken) {
		t.Fatalf("ResolveSession() = %+v, %v", resolved, err)
	}
	refreshedCSRF, err := repository.RefreshCSRF(ctx, resolved)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = repository.ResolveSession(ctx, issued.Token)
	if err != nil || !ValidateCSRF(resolved, refreshedCSRF) || ValidateCSRF(resolved, issued.CSRFToken) {
		t.Fatalf("refreshed CSRF validation = %+v, %v", resolved, err)
	}
	// Requests close together leave the session row alone; a later one renews it.
	again, err := repository.ResolveSession(ctx, issued.Token)
	if err != nil || !again.LastSeenAt.Equal(resolved.LastSeenAt) || !again.IdleExpiresAt.Equal(resolved.IdleExpiresAt) {
		t.Fatalf("immediate ResolveSession() = %+v, %v, want an unchanged session", again, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET created_at = created_at - interval '5 minutes',
		last_seen_at = last_seen_at - interval '5 minutes', idle_expires_at = idle_expires_at - interval '5 minutes'
		WHERE session_id = $1::uuid`, resolved.ID); err != nil {
		t.Fatal(err)
	}
	if again, err = repository.ResolveSession(ctx, issued.Token); err != nil || again.IdleExpiresAt.Before(resolved.IdleExpiresAt) {
		t.Fatalf("later ResolveSession() = %+v, %v, want a renewed session", again, err)
	}

	mapToken, expiresAt, err := repository.IssueMapFilter(ctx, resolved, []string{libraryID})
	if err != nil || !expiresAt.After(time.Now()) {
		t.Fatalf("IssueMapFilter() = %q, %s, %v", mapToken, expiresAt, err)
	}
	scope, err := repository.ResolveMapAccess(ctx, mapToken)
	if err != nil || len(scope.Libraries) != 1 || scope.Libraries[0].LibraryID != libraryID ||
		scope.Libraries[0].Precision != places.PrecisionExact || scope.CacheKey == "" {
		t.Fatalf("ResolveMapAccess() = %+v, %v", scope, err)
	}

	cancelLoginFlow, cancelLoginSecret, err := repository.CreateNextcloudFlow(ctx, nil, remoteFence, remoteServer,
		remoteServer+"/login/v2/flow/cancel-login", remoteServer+"/login/v2/poll",
		[]byte("nextcloud-integration-poll-token-cancel-login"), "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testFlowIDs = append(testFlowIDs, cancelLoginFlow.ID)
	if err := repository.CancelNextcloudFlow(ctx, nil, cancelLoginFlow.ID, authTestInvalidSecret(),
		"integration-"+suffix); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("wrong browser secret cancellation = %v", err)
	}
	if err := repository.CancelNextcloudFlow(ctx, &resolved, cancelLoginFlow.ID, cancelLoginSecret,
		"integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("authenticated login-flow cancellation = %v", err)
	}
	if err := repository.CancelNextcloudFlow(ctx, nil, cancelLoginFlow.ID, cancelLoginSecret,
		"integration-"+suffix); err != nil {
		t.Fatalf("CancelNextcloudFlow(login) = %v", err)
	}
	if err := repository.CancelNextcloudFlow(ctx, nil, cancelLoginFlow.ID, cancelLoginSecret,
		"integration-"+suffix); err != nil {
		t.Fatalf("idempotent CancelNextcloudFlow(login) = %v", err)
	}
	// Terminal migration-15 rows intentionally clear every envelope column. Acquiring
	// one must return ErrConflict, rather than fail while scanning NULL key material.
	if _, err := repository.AcquireNextcloudFlow(ctx, nil, cancelLoginFlow.ID, cancelLoginSecret); !errors.Is(err, ErrConflict) {
		t.Fatalf("acquire cancelled login flow = %v", err)
	}
	var cancelledState string
	var cancelledCompleted, cancelledKeyCleared, cancelledNonceCleared, cancelledSecretCleared bool
	var cancelledEnvelopeVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT state, completed_at IS NOT NULL, key_id IS NULL, nonce IS NULL,
			poll_token_ciphertext IS NULL, envelope_version
		FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid`, cancelLoginFlow.ID).
		Scan(&cancelledState, &cancelledCompleted, &cancelledKeyCleared, &cancelledNonceCleared,
			&cancelledSecretCleared, &cancelledEnvelopeVersion); err != nil ||
		cancelledState != "cancelled" || !cancelledCompleted || !cancelledKeyCleared || !cancelledNonceCleared ||
		!cancelledSecretCleared || cancelledEnvelopeVersion != 2 {
		t.Fatalf("cancelled login flow state=%q completed=%t key=%t nonce=%t ciphertext=%t version=%d error=%v",
			cancelledState, cancelledCompleted, cancelledKeyCleared, cancelledNonceCleared, cancelledSecretCleared,
			cancelledEnvelopeVersion, err)
	}

	cancelLinkFlow, cancelLinkSecret, err := repository.CreateNextcloudFlow(ctx, &resolved, remoteFence, remoteServer,
		remoteServer+"/login/v2/flow/cancel-link", remoteServer+"/login/v2/poll",
		[]byte("nextcloud-integration-poll-token-cancel-link"), "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testFlowIDs = append(testFlowIDs, cancelLinkFlow.ID)
	if err := repository.CancelNextcloudFlow(ctx, nil, cancelLinkFlow.ID, cancelLinkSecret,
		"integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("anonymous linked-flow cancellation = %v", err)
	}
	if err := repository.CancelNextcloudFlow(ctx, &resolved, cancelLinkFlow.ID, cancelLinkSecret,
		"integration-"+suffix); err != nil {
		t.Fatalf("CancelNextcloudFlow(link) = %v", err)
	}
	if err := repository.CancelNextcloudFlow(ctx, &resolved, cancelLinkFlow.ID, cancelLinkSecret,
		"integration-"+suffix); err != nil {
		t.Fatalf("idempotent CancelNextcloudFlow(link) = %v", err)
	}

	remotePassword := []byte("nextcloud integration app password one")
	linkFlow, linkBrowserSecret, err := repository.CreateNextcloudFlow(ctx, &resolved, remoteFence, remoteServer,
		remoteServer+"/login/v2/flow/link", remoteServer+"/login/v2/poll",
		[]byte("nextcloud-integration-poll-token-link"), "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testFlowIDs = append(testFlowIDs, linkFlow.ID)
	if _, err := repository.AcquireNextcloudFlow(ctx, &resolved, linkFlow.ID, authTestInvalidSecret()); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("wrong browser secret acquisition = %v", err)
	}
	linkPoll, err := repository.AcquireNextcloudFlow(ctx, &resolved, linkFlow.ID, linkBrowserSecret)
	if err != nil || string(linkPoll.PollToken) != "nextcloud-integration-poll-token-link" || linkPoll.Intent != NextcloudFlowIntentLink {
		t.Fatalf("AcquireNextcloudFlow(link) = %+v, %v", linkPoll, err)
	}
	connector, issuedExternal, err := repository.CompleteNextcloudFlow(ctx, remoteFence, linkPoll, NextcloudAccountInput{
		ServerURL: remoteServer, UserID: "nc-admin-" + suffix, LoginName: "admin@example.test",
		DisplayName: "Nextcloud Admin", Email: "ADMIN@EXAMPLE.TEST",
		Capabilities: map[string]any{"version": map[string]any{"major": 34}},
	}, remotePassword, "integration", "integration-"+suffix)
	clearBytesForTest(remotePassword)
	if err != nil || issuedExternal != nil || connector.State != "active" {
		t.Fatalf("CompleteNextcloudFlow(link) = %+v, %+v, %v", connector, issuedExternal, err)
	}
	connectors, err := repository.ListConnectorAccounts(ctx, admin.ID)
	if err != nil || len(connectors) != 1 || connectors[0].ID != connector.ID {
		t.Fatalf("ListConnectorAccounts() = %+v, %v", connectors, err)
	}
	storedCredential, err := repository.LoadNextcloudCredential(ctx, resolved, connector.ID)
	if err != nil || string(storedCredential.AppPassword) != "nextcloud integration app password one" {
		t.Fatalf("LoadNextcloudCredential() account=%+v error=%v", storedCredential.Account, err)
	}
	clearBytesForTest(storedCredential.AppPassword)
	lastUsedAuthorityTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lastUsedAuthorityTransaction.Rollback(ctx) //nolint:errcheck
	if _, err := lastUsedAuthorityTransaction.Exec(ctx, `
		SELECT installation_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	lastUsedResult := make(chan struct {
		credential ConnectorCredential
		err        error
	}, 1)
	go func() {
		credential, loadErr := repository.LoadNextcloudCredential(ctx, resolved, connector.ID)
		lastUsedResult <- struct {
			credential ConnectorCredential
			err        error
		}{credential: credential, err: loadErr}
	}()
	select {
	case result := <-lastUsedResult:
		clearBytesForTest(result.credential.AppPassword)
		t.Fatalf("last-used writer completed while authority lock was held: %v", result.err)
	case <-time.After(150 * time.Millisecond):
	}
	lastUsedProbe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lastUsedCredentialID string
	lastUsedProbeErr := lastUsedProbe.QueryRow(ctx, `
		SELECT credential_id::text
		FROM carlina.connector_credentials
		WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'
		FOR UPDATE NOWAIT`, connector.ID).Scan(&lastUsedCredentialID)
	_ = lastUsedProbe.Rollback(ctx)
	if lastUsedProbeErr != nil {
		t.Fatalf("last-used path locked credential before installation authority: %v", lastUsedProbeErr)
	}
	if err := lastUsedAuthorityTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	lastUsed := <-lastUsedResult
	if lastUsed.err != nil || string(lastUsed.credential.AppPassword) != "nextcloud integration app password one" {
		clearBytesForTest(lastUsed.credential.AppPassword)
		t.Fatalf("authority-ordered LoadNextcloudCredential() = %+v, %v", lastUsed.credential.Account, lastUsed.err)
	}
	clearBytesForTest(lastUsed.credential.AppPassword)

	// Login Flow v2's app-password alternative can transfer the same remote
	// token again. It must authenticate without retiring that still-active token
	// or scheduling it for remote deletion.
	sameFlow, sameBrowserSecret, err := repository.CreateNextcloudFlow(ctx, nil, remoteFence, remoteServer,
		remoteServer+"/login/v2/flow/same", remoteServer+"/login/v2/poll",
		[]byte("nextcloud-integration-poll-token-same"), "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testFlowIDs = append(testFlowIDs, sameFlow.ID)
	samePoll, err := repository.AcquireNextcloudFlow(ctx, nil, sameFlow.ID, sameBrowserSecret)
	if err != nil || samePoll.Intent != NextcloudFlowIntentLogin {
		t.Fatalf("AcquireNextcloudFlow(same credential) = %+v, %v", samePoll, err)
	}
	samePassword := []byte("nextcloud integration app password one")
	connector, sameIssuedSession, err := repository.CompleteNextcloudFlow(ctx, remoteFence, samePoll, NextcloudAccountInput{
		ServerURL: remoteServer, UserID: "nc-admin-" + suffix, LoginName: "admin@example.test",
		DisplayName: "Nextcloud Admin", Email: "admin@example.test",
		Capabilities: map[string]any{"version": map[string]any{"major": 34}},
	}, samePassword, "integration", "integration-"+suffix)
	clearBytesForTest(samePassword)
	if err != nil || sameIssuedSession == nil || sameIssuedSession.Session.User.ID != admin.ID {
		t.Fatalf("CompleteNextcloudFlow(same credential) = %+v, %+v, %v", connector, sameIssuedSession, err)
	}
	storedCredential, err = repository.LoadNextcloudCredential(ctx, resolved, connector.ID)
	if err != nil || string(storedCredential.AppPassword) != "nextcloud integration app password one" {
		t.Fatalf("unchanged credential account=%+v error=%v", storedCredential.Account, err)
	}
	clearBytesForTest(storedCredential.AppPassword)
	retiredCredentials, err := repository.LoadRetiredNextcloudCredentials(ctx, connector.ID, 10)
	if err != nil || len(retiredCredentials) != 0 {
		t.Fatalf("retired credential after same-secret login = %+v, %v", retiredCredentials, err)
	}
	if err := repository.RevokeSession(ctx, sameIssuedSession.Session, "test_cleanup", "integration-"+suffix); err != nil {
		t.Fatal(err)
	}

	loginFlow, loginBrowserSecret, err := repository.CreateNextcloudFlow(ctx, nil, remoteFence, remoteServer,
		remoteServer+"/login/v2/flow/login", remoteServer+"/login/v2/poll",
		[]byte("nextcloud-integration-poll-token-login"), "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testFlowIDs = append(testFlowIDs, loginFlow.ID)
	loginPoll, err := repository.AcquireNextcloudFlow(ctx, nil, loginFlow.ID, loginBrowserSecret)
	if err != nil || loginPoll.Intent != NextcloudFlowIntentLogin {
		t.Fatalf("AcquireNextcloudFlow(login) = %+v, %v", loginPoll, err)
	}
	rotatedPassword := []byte("nextcloud integration app password two")
	connector, issuedExternal, err = repository.CompleteNextcloudFlow(ctx, remoteFence, loginPoll, NextcloudAccountInput{
		ServerURL: remoteServer, UserID: "nc-admin-" + suffix, LoginName: "admin@example.test",
		DisplayName: "Nextcloud Admin", Email: "admin@example.test",
		Capabilities: map[string]any{"version": map[string]any{"major": 34}},
	}, rotatedPassword, "integration", "integration-"+suffix)
	clearBytesForTest(rotatedPassword)
	if err != nil || issuedExternal == nil || issuedExternal.Session.User.ID != admin.ID {
		t.Fatalf("CompleteNextcloudFlow(login) = %+v, %+v, %v", connector, issuedExternal, err)
	}
	if _, err := repository.ResolveSession(ctx, issuedExternal.Token); err != nil {
		t.Fatalf("external session resolution = %v", err)
	}
	storedCredential, err = repository.LoadNextcloudCredential(ctx, resolved, connector.ID)
	if err != nil || string(storedCredential.AppPassword) != "nextcloud integration app password two" {
		t.Fatalf("rotated credential account=%+v error=%v", storedCredential.Account, err)
	}
	clearBytesForTest(storedCredential.AppPassword)
	retiredCredentials, err = repository.LoadRetiredNextcloudCredentials(ctx, connector.ID, 10)
	if err != nil || len(retiredCredentials) != 1 ||
		string(retiredCredentials[0].AppPassword) != "nextcloud integration app password one" {
		t.Fatalf("retired credential after rotation = %+v, %v", retiredCredentials, err)
	}
	if err := repository.MarkRetiredNextcloudCredentialRevoked(ctx, remoteFence, retiredCredentials[0].CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkRetiredNextcloudCredentialRevoked(ctx, remoteFence, retiredCredentials[0].CredentialID); err != nil {
		t.Fatalf("idempotent retired credential revocation = %v", err)
	}
	var revokedCredentialKey, revokedCredentialNonce, revokedCredentialCipher bool
	var revokedCredentialVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id IS NULL, nonce IS NULL, ciphertext IS NULL, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid`, retiredCredentials[0].CredentialID).Scan(
		&revokedCredentialKey, &revokedCredentialNonce, &revokedCredentialCipher, &revokedCredentialVersion); err != nil ||
		!revokedCredentialKey || !revokedCredentialNonce || !revokedCredentialCipher || revokedCredentialVersion != 2 {
		t.Fatalf("revoked connector credential key=%t nonce=%t ciphertext=%t version=%d error=%v",
			revokedCredentialKey, revokedCredentialNonce, revokedCredentialCipher, revokedCredentialVersion, err)
	}
	clearRetiredCredentials(retiredCredentials)
	if err := repository.RevokeSession(ctx, issuedExternal.Session, "test_cleanup", "integration-"+suffix); err != nil {
		t.Fatal(err)
	}
	var connectorSourceGrantID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos')
		RETURNING source_grant_id::text
	`, connector.ID, libraryID).Scan(&connectorSourceGrantID); err != nil {
		t.Fatal(err)
	}
	publication, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publication.Exec(ctx, `
		SELECT binding.source_binding_id
		FROM carlina.source_bindings AS binding
		WHERE binding.source_binding_id = $1::uuid
		FOR UPDATE OF binding
	`, connectorSourceGrantID); err != nil {
		_ = publication.Rollback(ctx)
		t.Fatal(err)
	}
	revocationContext, cancelRevocation := context.WithCancel(ctx)
	revocationResult := make(chan error, 1)
	go func() {
		revocationResult <- repository.RevokeNextcloudConnector(
			revocationContext, resolved, connector.ID, "integration-"+suffix)
	}()
	lockDeadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND (query LIKE '%source_bindings%' OR query LIKE '%UPDATE carlina.source_grants%')
			)
		`).Scan(&waiting); err != nil {
			_ = publication.Rollback(ctx)
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(lockDeadline) {
			_ = publication.Rollback(ctx)
			t.Fatal("connector revocation did not wait on the canonical source binding")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := publication.Exec(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		_ = publication.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := publication.Exec(ctx, `
		SELECT connector_account_id
		FROM carlina.connector_accounts
		WHERE connector_account_id = $1::uuid
		FOR SHARE
	`, connector.ID); err != nil {
		_ = publication.Rollback(ctx)
		t.Fatalf("connector revocation locked authority before the source binding: %v", err)
	}
	cancelRevocation()
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-revocationResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled connector revocation = %v, want context cancellation", err)
	}

	grantTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := LockNextcloudConnectorMutation(ctx, grantTransaction, connector.ID); err != nil {
		_ = grantTransaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := grantTransaction.Exec(ctx, `
		SELECT connector_account_id
		FROM carlina.connector_accounts
		WHERE connector_account_id = $1::uuid
		FOR UPDATE
	`, connector.ID); err != nil {
		_ = grantTransaction.Rollback(ctx)
		t.Fatal(err)
	}
	retryRevocationResult := make(chan error, 1)
	go func() {
		retryRevocationResult <- repository.RevokeNextcloudConnector(
			ctx, resolved, connector.ID, "integration-retry-"+suffix)
	}()
	retryDeadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND query LIKE '%pg_advisory_xact_lock%'
			)
		`).Scan(&waiting); err != nil {
			_ = grantTransaction.Rollback(ctx)
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(retryDeadline) {
			_ = grantTransaction.Rollback(ctx)
			t.Fatal("connector revocation did not wait on the connector mutation lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var concurrentGrantID string
	if err := grantTransaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Concurrent')
		RETURNING source_grant_id::text
	`, connector.ID, libraryID).Scan(&concurrentGrantID); err != nil {
		_ = grantTransaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := grantTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-retryRevocationResult; err != nil {
		t.Fatalf("retried connector revocation = %v", err)
	}
	var revokedGrantCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.source_grants
		WHERE source_grant_id IN ($1::uuid, $2::uuid) AND state = 'revoked'
	`, connectorSourceGrantID, concurrentGrantID).Scan(&revokedGrantCount); err != nil {
		t.Fatal(err)
	}
	if revokedGrantCount != 2 {
		t.Fatalf("revoked source grants = %d, want both pre-existing and concurrent grants", revokedGrantCount)
	}
	var externalState string
	if err := pool.QueryRow(ctx, `
		SELECT state FROM carlina.external_identities
		WHERE provider = 'nextcloud' AND issuer = $1 AND subject = $2`,
		remoteServer, "nc-admin-"+suffix).Scan(&externalState); err != nil || externalState != "revoked" {
		t.Fatalf("external identity after disconnect = %q, %v", externalState, err)
	}
	retiredCredentials, err = repository.LoadRetiredNextcloudCredentials(ctx, connector.ID, 10)
	if err != nil || len(retiredCredentials) != 1 ||
		string(retiredCredentials[0].AppPassword) != "nextcloud integration app password two" {
		t.Fatalf("retired credential after disconnect = %+v, %v", retiredCredentials, err)
	}
	if err := repository.MarkRetiredNextcloudCredentialRevoked(ctx, remoteFence, retiredCredentials[0].CredentialID); err != nil {
		t.Fatal(err)
	}
	clearRetiredCredentials(retiredCredentials)
	connectors, err = repository.ListConnectorAccounts(ctx, admin.ID)
	if err != nil || len(connectors) != 0 {
		t.Fatalf("connectors after revocation = %+v, %v", connectors, err)
	}

	viewerPassword := []byte("integration viewer password")
	viewer, err := repository.CreateLocalUser(ctx, admin.ID, CreateLocalUserInput{
		Username: "viewer." + suffix, DisplayName: "Integration Viewer", SystemRole: SystemRoleUser,
		Password: viewerPassword,
	}, "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	testUserIDs = append(testUserIDs, viewer.ID)
	viewerSession, err := repository.AuthenticateLocal(ctx, "viewer."+suffix, viewerPassword, "integration", "integration-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	var externalIdentityID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.external_identities (user_id, provider, origin_revision_id, issuer, subject)
		VALUES ($1::uuid, 'nextcloud', $2::uuid, $3, $4)
		RETURNING identity_id::text`, admin.ID, remoteRevisionID, remoteServer, "admin-"+suffix).Scan(&externalIdentityID); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.connector_accounts
			(user_id, external_identity_id, provider, origin_revision_id, server_url, external_subject, login_name)
		VALUES ($1::uuid, $2::uuid, 'nextcloud', $3::uuid, $4, $5, $5)`,
		viewer.ID, externalIdentityID, remoteRevisionID, remoteServer, "viewer-"+suffix)
	assertForeignKeyViolation(t, err, "cross-user connector identity")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.map_filter_tokens
			(token_hash, user_id, session_id, filter_document, filter_digest, expires_at)
		VALUES ($1, $2::uuid, $3::uuid, '{}'::jsonb, $4, clock_timestamp() + interval '1 minute')`,
		strings.Repeat("a", 64), viewer.ID, resolved.ID, strings.Repeat("b", 64))
	assertForeignKeyViolation(t, err, "cross-user map session")
	users, err := repository.ListUsers(ctx, admin.ID)
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers() = %+v, %v", users, err)
	}
	if _, err := repository.ListUsers(ctx, viewer.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer ListUsers() = %v", err)
	}
	disableAuthorityTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer disableAuthorityTransaction.Rollback(ctx) //nolint:errcheck
	if _, err := disableAuthorityTransaction.Exec(ctx, `
		SELECT installation_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	disableResult := make(chan error, 1)
	go func() {
		disableResult <- repository.DisableUser(ctx, admin.ID, viewer.ID, "integration-"+suffix)
	}()
	select {
	case result := <-disableResult:
		t.Fatalf("DisableUser completed while authority lock was held: %v", result)
	case <-time.After(150 * time.Millisecond):
	}
	disableProbe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var disableProbeID string
	disableProbeErr := disableProbe.QueryRow(ctx, `
		SELECT user_id::text
		FROM carlina.users
		WHERE user_id = $1::uuid
		FOR UPDATE NOWAIT`, admin.ID).Scan(&disableProbeID)
	_ = disableProbe.Rollback(ctx)
	if disableProbeErr != nil {
		t.Fatalf("DisableUser locked authorization rows before installation authority: %v", disableProbeErr)
	}
	if err := disableAuthorityTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-disableResult; err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveSession(ctx, viewerSession.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disabled user session resolution = %v", err)
	}

	if err := repository.RevokeSession(ctx, resolved, "user_logout", "integration-"+suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveSession(ctx, issued.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked session resolution = %v", err)
	}
	if _, err := repository.ResolveMapAccess(ctx, mapToken); !errors.Is(err, places.ErrUnauthenticated) {
		t.Fatalf("revoked map filter resolution = %v", err)
	}

	var auditCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE actor_user_id IN ($1::uuid, $2::uuid) OR request_id = $3`, admin.ID, viewer.ID, "integration-"+suffix).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 5 {
		t.Fatalf("audit count = %d, want at least 5", auditCount)
	}
	mismatchedCipher, err := NewCredentialCipher("integration-mismatched", []byte("zyxwvutsrqponmlkjihgfedcba987654"))
	if err != nil {
		t.Fatal(err)
	}
	mismatchedKeyring, err := NewCredentialKeyring(mismatchedCipher)
	if err != nil {
		t.Fatal(err)
	}
	mismatchedRepository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{CredentialKeyring: mismatchedKeyring})
	if err != nil {
		t.Fatal(err)
	}
	err = mismatchedRepository.EnqueueNextcloudCredentialCleanup(ctx, remoteRevisionID, remoteServer, "mismatch-cleanup",
		[]byte("nextcloud mismatched cleanup password"), "integration_cleanup")
	if err == nil || strings.Contains(err.Error(), mismatchedCipher.KeyID()) || strings.Contains(err.Error(), credentialCipher.KeyID()) {
		t.Fatalf("mismatched credential authority enqueue error = %v, want redacted rejection", err)
	}
	t.Logf("verified identity lifecycle for admin %s, viewer %s, library %s", admin.ID, viewer.ID, libraryID)
}

func assertForeignKeyViolation(t *testing.T, err error, operation string) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "23503" {
		t.Fatalf("%s error = %v, want PostgreSQL foreign-key violation", operation, err)
	}
}

func authTestInvalidSecret() string {
	return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
}

func clearBytesForTest(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func ExampleDefaultArgon2Parameters() {
	parameters := DefaultArgon2Parameters()
	fmt.Printf("memory=%d KiB iterations=%d parallelism=%d\n", parameters.Memory, parameters.Iterations, parameters.Parallelism)
	// Output: memory=65536 KiB iterations=3 parallelism=1
}
