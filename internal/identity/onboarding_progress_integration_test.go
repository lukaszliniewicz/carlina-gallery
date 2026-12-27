//go:build integration

package identity

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestInitialLibraryAIOnboardingProgressAgainstPostgreSQL(t *testing.T) {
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
		t.Skipf("onboarding progress integration requires an isolated database with no users; found %d", existingUsers)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	username := "onboarding.ai.admin." + suffix
	otherUsername := "onboarding.ai.other." + suffix
	originalStoreKey := "onboarding-ai-original-" + suffix
	derivativeStoreKey := "onboarding-ai-derivative-" + suffix
	requestPrefix := "onboarding-ai-" + suffix
	password := []byte("onboarding AI integration password")
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupContext, `
			UPDATE carlina.installation
			SET runtime_configuration_activation_generation = 0,
				runtime_configuration_revision_id = NULL,
				runtime_configuration_digest = NULL,
				runtime_configuration_definition_set_digest = NULL
			WHERE singleton`)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.runtime_configuration_activations WHERE actor_user_id IN (SELECT user_id FROM carlina.users WHERE username IN ($1, $2))`, username, otherUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.runtime_configuration_validations WHERE created_by IN (SELECT user_id FROM carlina.users WHERE username IN ($1, $2))`, username, otherUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.runtime_configuration_revisions WHERE created_by IN (SELECT user_id FROM carlina.users WHERE username IN ($1, $2))`, username, otherUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.libraries WHERE library_key = $1`, initialLibraryKey)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.audit_events WHERE request_id LIKE $1`, requestPrefix+"%")
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE username IN ($1, $2)`, username, otherUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.stores WHERE backend_key IN ($1, $2)`, originalStoreKey, derivativeStoreKey)
	})

	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{ManagedOriginalStoreKey: originalStoreKey, DerivativeStoreKey: derivativeStoreKey})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := repository.BootstrapAdmin(ctx, BootstrapInput{
		Username: username, DisplayName: "Onboarding AI Admin", Password: password,
	}, requestPrefix+"-bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	issuedOne, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-ai-one", requestPrefix+"-login-one")
	if err != nil {
		t.Fatal(err)
	}
	issuedTwo, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-ai-two", requestPrefix+"-login-two")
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
	created, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-library")
	if err != nil || !created.Created {
		t.Fatalf("CreateInitialLibrary() = %+v, %v", created, err)
	}

	status, err := repository.InitialOnboardingStatus(ctx, sessionOne)
	if err != nil || status != (InitialOnboardingStatus{}) {
		t.Fatalf("initial onboarding status = %+v, %v; want inactive and unskipped", status, err)
	}

	// Two live sessions may press Skip together. Both converge on one durable
	// record and one audit event rather than producing a workflow race.
	type skipResult struct {
		status InitialOnboardingStatus
		err    error
	}
	start := make(chan struct{})
	results := make(chan skipResult, 2)
	var calls sync.WaitGroup
	for index, session := range []Session{sessionOne, sessionTwo} {
		index, session := index, session
		calls.Add(1)
		go func() {
			defer calls.Done()
			<-start
			status, skipErr := repository.SkipInitialLibraryAI(ctx, session, requestPrefix+"-skip-"+strconv.Itoa(index))
			results <- skipResult{status: status, err: skipErr}
		}()
	}
	close(start)
	calls.Wait()
	close(results)
	for result := range results {
		if result.err != nil || result.status != (InitialOnboardingStatus{AISkipped: true}) {
			t.Fatalf("concurrent SkipInitialLibraryAI() = %+v, %v", result.status, result.err)
		}
	}
	replayed, err := repository.SkipInitialLibraryAI(ctx, sessionOne, requestPrefix+"-skip-replay")
	if err != nil || replayed != (InitialOnboardingStatus{AISkipped: true}) {
		t.Fatalf("replayed SkipInitialLibraryAI() = %+v, %v", replayed, err)
	}
	resumedRepository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{ManagedOriginalStoreKey: originalStoreKey, DerivativeStoreKey: derivativeStoreKey})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := resumedRepository.InitialOnboardingStatus(ctx, sessionOne)
	if err != nil || resumed != (InitialOnboardingStatus{AISkipped: true}) {
		t.Fatalf("restart InitialOnboardingStatus() = %+v, %v; want durable skip", resumed, err)
	}
	var skipRows, skipAudits int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.initial_library_onboarding_ai_skips),
			(SELECT count(*) FROM carlina.audit_events WHERE event_type = 'identity.initial_library_ai_skipped')`).Scan(&skipRows, &skipAudits); err != nil {
		t.Fatal(err)
	}
	if skipRows != 1 || skipAudits != 1 {
		t.Fatalf("durable skip rows=%d audits=%d, want exactly one each", skipRows, skipAudits)
	}

	otherAdmin, err := repository.CreateLocalUser(ctx, admin.ID, CreateLocalUserInput{
		Username: otherUsername, DisplayName: "Other Administrator", SystemRole: SystemRoleAdmin, Password: password,
	}, requestPrefix+"-other-admin")
	if err != nil {
		t.Fatal(err)
	}
	otherIssued, err := repository.AuthenticateLocal(ctx, otherUsername, password, "onboarding-ai-other", requestPrefix+"-other-login")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.InitialOnboardingStatus(ctx, otherIssued.Session); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-owner InitialOnboardingStatus() = %v, want forbidden", err)
	}
	if _, err := repository.SkipInitialLibraryAI(ctx, otherIssued.Session, requestPrefix+"-other-skip"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-owner SkipInitialLibraryAI() = %v, want forbidden", err)
	}
	if otherAdmin.ID == "" {
		t.Fatal("created second administrator has empty ID")
	}

	previousNow := repository.now
	repository.now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	if _, err := repository.InitialOnboardingStatus(ctx, sessionOne); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired InitialOnboardingStatus() = %v, want unauthenticated", err)
	}
	repository.now = previousNow
	revokedIssued, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-ai-revoked", requestPrefix+"-revoked-login")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.RevokeSession(ctx, revokedIssued.Session, "test_cleanup", requestPrefix+"-revoke"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SkipInitialLibraryAI(ctx, revokedIssued.Session, requestPrefix+"-revoked-skip"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked SkipInitialLibraryAI() = %v, want unauthenticated", err)
	}

	activateRuntimeForInitialOnboardingProgress(t, ctx, pool, admin.ID)
	status, err = repository.InitialOnboardingStatus(ctx, sessionOne)
	if err != nil || status != (InitialOnboardingStatus{AIActive: true}) {
		t.Fatalf("active-runtime onboarding status = %+v, %v; want derived active only", status, err)
	}
	activeReplay, err := repository.SkipInitialLibraryAI(ctx, sessionTwo, requestPrefix+"-active-skip")
	if err != nil || activeReplay != (InitialOnboardingStatus{AIActive: true}) {
		t.Fatalf("active-runtime SkipInitialLibraryAI() = %+v, %v; want derived active only", activeReplay, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE event_type = 'identity.initial_library_ai_skipped'`).Scan(&skipAudits); err != nil {
		t.Fatal(err)
	}
	if skipAudits != 1 {
		t.Fatalf("active-runtime skip produced audit count %d, want no new skip record", skipAudits)
	}

	if _, err := pool.Exec(ctx, `UPDATE carlina.users SET auth_revision = auth_revision + 1 WHERE user_id = $1::uuid`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.InitialOnboardingStatus(ctx, sessionTwo); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("stale InitialOnboardingStatus() = %v, want unauthenticated", err)
	}
}

func activateRuntimeForInitialOnboardingProgress(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actorUserID string) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	canonicalDocument := `{"domain":"initial-onboarding-progress-test"}`
	secretMaterialSetDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(`{"domain":"carlina.runtime-secret-material-set.v1","materials":[]}`)))
	definitionSetDigest := strings.Repeat("a", 64)
	var revisionID, revisionDigest, storedSecretMaterialSetDigest string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_revisions (
			schema_version, document, canonical_document, document_digest,
			secret_material_set_digest, created_by
		) VALUES (
			1, $1::jsonb, $1, encode(sha256(convert_to($1::text, 'UTF8')), 'hex'), $2, $3::uuid
		) RETURNING revision_id::text, document_digest, secret_material_set_digest
	`, canonicalDocument, secretMaterialSetDigest, actorUserID).Scan(&revisionID, &revisionDigest, &storedSecretMaterialSetDigest); err != nil {
		t.Fatal(err)
	}
	var validationID int64
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_validations (
			revision_id, revision_digest, secret_material_set_digest, definition_set_digest,
			adapter_build, status, safe_details, created_by
		) VALUES ($1::uuid, $2, $3, $4, 'onboarding-test', 'ok', '{"code":"test"}'::jsonb, $5::uuid)
		RETURNING validation_id
	`, revisionID, revisionDigest, storedSecretMaterialSetDigest, definitionSetDigest, actorUserID).Scan(&validationID); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := transaction.QueryRow(ctx, `SELECT COALESCE(max(activation_generation), 0) + 1 FROM carlina.runtime_configuration_activations`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_activations (
			activation_generation, validation_id, revision_id, revision_digest,
			secret_material_set_digest, definition_set_digest, actor_user_id
		) VALUES ($1, $2, $3::uuid, $4, $5, $6, $7::uuid)
	`, generation, validationID, revisionID, revisionDigest, storedSecretMaterialSetDigest, definitionSetDigest, actorUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_activation_generation = $1,
			runtime_configuration_revision_id = $2::uuid,
			runtime_configuration_digest = $3,
			runtime_configuration_definition_set_digest = $4
		WHERE singleton`, generation, revisionID, revisionDigest, definitionSetDigest); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
