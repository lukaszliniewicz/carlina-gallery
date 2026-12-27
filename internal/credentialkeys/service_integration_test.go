//go:build integration

package credentialkeys

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCredentialKeyAuthorityServicePostgreSQL(t *testing.T) {
	pool := credentialKeysTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	oldRing := credentialKeysTestKeyring(t, "credential-old", nil)
	newRing := credentialKeysTestKeyring(t, "credential-new", []string{"credential-old"})
	thirdRingWithOld := credentialKeysTestKeyring(t, "credential-third", []string{"credential-new", "credential-old"})
	thirdRing := credentialKeysTestKeyring(t, "credential-third", []string{"credential-new"})
	fourthRing := credentialKeysTestKeyring(t, "credential-fourth", []string{"credential-third"})
	adminID := insertCredentialKeysAdmin(t, ctx, pool, "credentialkeysadmin")
	viewerID := insertCredentialKeysUser(t, ctx, pool, "credentialkeysviewer")
	installationID := initializeInferredGenerationOne(t, ctx, pool, oldRing, adminID)

	service := credentialKeysTestService(t, pool, newRing)
	rotation, err := service.Rotate(ctx, adminID, 1, "credential-old", "credential-rotate-one")
	if err != nil {
		t.Fatalf("Rotate(inferred generation one) = %v", err)
	}
	if rotation.Generation != 2 || rotation.Replayed || rotation.Rewrap.State != string(jobs.StateQueued) {
		t.Fatalf("Rotate(inferred generation one) = %+v", rotation)
	}
	assertCredentialKeysAuthority(t, ctx, pool, 2, "credential-new")
	assertCredentialKeysAttestationCount(t, ctx, pool, 2)
	assertCredentialKeysJobPayload(t, ctx, pool, "credential-old", "credential-new", 2)
	assertCredentialKeysAuditRedacted(t, ctx, pool, "credential-rotate-one")

	if _, err := service.Rotate(ctx, viewerID, 2, "credential-new", "credential-viewer"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Rotate(viewer) = %v, want ErrForbidden", err)
	}
	if _, err := service.Rotate(ctx, adminID, 1, "credential-new", "credential-stale"); !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("Rotate(stale) = %v, want ErrGenerationConflict", err)
	}
	status, err := service.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Initialized || !status.ConfiguredAuthorityMatches || !status.AttestationReady || status.Generation != 2 {
		t.Fatalf("Status() = %+v", status)
	}
	if status.CurrentRewrap == nil || status.CurrentRewrap.State != string(jobs.StateQueued) {
		t.Fatalf("Status() current rewrap = %+v, want queued safe projection", status.CurrentRewrap)
	}
	assertCredentialKeysStatusRedacted(t, status)
	mismatched := credentialKeysTestService(t, pool, oldRing)
	mismatchedStatus, err := mismatched.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if mismatchedStatus.ConfiguredAuthorityMatches {
		t.Fatalf("Status(mismatched active key) = %+v, want mismatch", mismatchedStatus)
	}
	if err := mismatched.Synchronize(ctx); !errors.Is(err, ErrConfigurationMismatch) {
		t.Fatalf("Synchronize(mismatched active key) = %v, want ErrConfigurationMismatch", err)
	}

	missingPrevious := credentialKeysTestService(t, pool, credentialKeysTestKeyring(t, "credential-new", nil))
	missingStatus, err := missingPrevious.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if missingStatus.MissingReferencedKeyCount == 0 {
		t.Fatalf("Status() missing retained previous key = %+v, want positive missing count", missingStatus)
	}
	if err := missingPrevious.Synchronize(ctx); !errors.Is(err, ErrReferencedKeyUnavailable) {
		t.Fatalf("Synchronize(missing previous) = %v, want ErrReferencedKeyUnavailable", err)
	}

	if _, err := thirdRingRotate(t, ctx, pool, thirdRingWithOld, adminID, 2, "credential-new", "credential-rotate-three"); !errors.Is(err, ErrRetirementIncomplete) {
		t.Fatalf("Rotate(generation two before retirement) = %v, want ErrRetirementIncomplete", err)
	}

	markCurrentRewrapSucceeded(t, ctx, pool, 2)
	rewrapMigrationInferredMaterialAndAttestation(t, ctx, pool, newRing, installationID)
	insertRetiredKey(t, ctx, pool, installationID, adminID, "credential-old", 2)
	if err := service.Synchronize(ctx); !errors.Is(err, ErrRetiredPreviousKey) {
		t.Fatalf("Synchronize(retired previous) = %v, want ErrRetiredPreviousKey", err)
	}
	if _, err := thirdRingRotate(t, ctx, pool, thirdRingWithOld, adminID, 2, "credential-new", "credential-retired-previous"); !errors.Is(err, ErrRetiredPreviousKey) {
		t.Fatalf("Rotate(retired previous) = %v, want ErrRetiredPreviousKey", err)
	}

	rotation, err = thirdRingRotate(t, ctx, pool, thirdRing, adminID, 2, "credential-new", "credential-rotate-three")
	if err != nil {
		t.Fatalf("Rotate(generation three after retirement) = %v", err)
	}
	if rotation.Generation != 3 || rotation.Rewrap.State != string(jobs.StateQueued) {
		t.Fatalf("Rotate(generation three after retirement) = %+v", rotation)
	}
	assertCredentialKeysAuthority(t, ctx, pool, 3, "credential-third")

	tamperCurrentAttestation(t, ctx, pool, installationID, 3)
	fourthService := credentialKeysTestService(t, pool, fourthRing)
	if _, err := fourthService.Rotate(ctx, adminID, 3, "credential-third", "credential-tamper"); !errors.Is(err, ErrAttestationInvalid) {
		t.Fatalf("Rotate(tampered current attestation) = %v, want ErrAttestationInvalid", err)
	}
	assertCredentialKeysAuthority(t, ctx, pool, 3, "credential-third")
	assertCredentialKeysAttestationCount(t, ctx, pool, 3)
}

// TestCredentialKeyAuthoritySynchronizeBoundsInstallationLockPostgreSQL
// verifies that an assembly-supplied deadline is applied to the transaction's
// installation lock wait. It requires the same dedicated PostgreSQL URL as the
// other credential-authority integration cases and skips when it is absent.
func TestCredentialKeyAuthoritySynchronizeBoundsInstallationLockPostgreSQL(t *testing.T) {
	pool := credentialKeysTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const activeKeyID = "synchronize-lock-active"
	service := credentialKeysTestService(t, pool, credentialKeysTestKeyring(t, activeKeyID, nil))
	if err := service.Synchronize(ctx); err != nil {
		t.Fatalf("initialize credential key authority: %v", err)
	}

	lockHolder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin installation lock holder: %v", err)
	}
	defer func() { _ = lockHolder.Rollback(context.Background()) }()
	var installationID string
	if err := lockHolder.QueryRow(ctx, `
		SELECT installation_id::text FROM carlina.installation
		WHERE singleton FOR UPDATE`).Scan(&installationID); err != nil {
		t.Fatalf("hold installation authority row: %v", err)
	}

	const synchronizationTimeout = 200 * time.Millisecond
	synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, synchronizationTimeout)
	started := time.Now()
	err = service.Synchronize(synchronizeContext)
	elapsed := time.Since(started)
	synchronizeCancel()
	if err == nil {
		t.Fatal("Synchronize() succeeded while another transaction held the installation row")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Synchronize() waited %s for the held installation row, want bounded failure", elapsed)
	}
	for _, protected := range []string{activeKeyID, installationID, "nonce", "ciphertext"} {
		if strings.Contains(err.Error(), protected) {
			t.Fatalf("bounded synchronization error disclosed %q: %v", protected, err)
		}
	}

	if err := lockHolder.Rollback(ctx); err != nil {
		t.Fatalf("release installation lock holder: %v", err)
	}
	if err := service.Synchronize(ctx); err != nil {
		t.Fatalf("Synchronize() after releasing installation row: %v", err)
	}
}

func TestCredentialKeyAuthorityRotationRollsBackPostgreSQL(t *testing.T) {
	pool := credentialKeysTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	oldRing := credentialKeysTestKeyring(t, "rollback-old", nil)
	newRing := credentialKeysTestKeyring(t, "rollback-new", []string{"rollback-old"})
	adminID := insertCredentialKeysAdmin(t, ctx, pool, "credentialkeysrollback")
	service := credentialKeysTestService(t, pool, oldRing)
	if err := service.Synchronize(ctx); err != nil {
		t.Fatalf("Synchronize() = %v", err)
	}
	if err := service.Synchronize(ctx); err != nil {
		t.Fatalf("idempotent Synchronize() = %v", err)
	}
	assertCredentialKeysAttestationCount(t, ctx, pool, 1)
	status, err := service.Status(ctx)
	if err != nil {
		t.Fatalf("Status(initialized without rewrap job) = %v", err)
	}
	if !status.Initialized || status.Generation != 1 || status.CurrentRewrap != nil {
		t.Fatalf("Status(initialized without rewrap job) = %+v", status)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, state, finished_at, idempotency_key, max_attempts)
		VALUES ('credential', 'credential.rewrap', '{}'::jsonb, 'succeeded', clock_timestamp(), $1, 5)`,
		rewrapIdempotencyKey("credential-rollback")); err != nil {
		t.Fatal(err)
	}
	rotating := credentialKeysTestService(t, pool, newRing)
	if _, err := rotating.Rotate(ctx, adminID, 1, "rollback-old", "credential-rollback"); !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("Rotate(idempotency conflict) = %v, want ErrGenerationConflict", err)
	}
	assertCredentialKeysAuthority(t, ctx, pool, 1, "rollback-old")
	assertCredentialKeysAttestationCount(t, ctx, pool, 1)
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE request_id = 'credential-rollback'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 0 {
		t.Fatalf("rollback audit count = %d, want 0", auditCount)
	}
}

func TestCredentialKeyAuthorityRotationRejectsWrongExpectedSourcePostgreSQL(t *testing.T) {
	pool := credentialKeysTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const sourceKeyID = "source-fence-old"
	const targetKeyID = "source-fence-new"
	const wrongSourceKeyID = "source-fence-wrong"
	const requestID = "credential-wrong-source"
	oldRing := credentialKeysTestKeyring(t, sourceKeyID, nil)
	newRing := credentialKeysTestKeyring(t, targetKeyID, []string{sourceKeyID})
	adminID := insertCredentialKeysAdmin(t, ctx, pool, "credentialkeyssourcefence")
	initializeInferredGenerationOne(t, ctx, pool, oldRing, adminID)
	service := credentialKeysTestService(t, pool, newRing)

	if _, err := service.Rotate(ctx, adminID, 1, "Source-fence-invalid", "credential-invalid-source"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Rotate(invalid expected source) = %v, want ErrInvalidInput", err)
	}
	rotation, err := service.Rotate(ctx, adminID, 1, wrongSourceKeyID, requestID)
	if !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("Rotate(wrong expected source) = %v, want ErrGenerationConflict", err)
	}
	if rotation != (Rotation{}) {
		t.Fatalf("Rotate(wrong expected source) result = %+v, want zero rotation", rotation)
	}
	for _, forbidden := range []string{sourceKeyID, targetKeyID, wrongSourceKeyID, "nonce", "ciphertext"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("wrong expected source error disclosed %q: %v", forbidden, err)
		}
	}

	assertCredentialKeysAuthority(t, ctx, pool, 1, sourceKeyID)
	assertCredentialKeysAttestationCount(t, ctx, pool, 0)
	var jobCount, auditCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.jobs
		WHERE queue = 'credential' AND kind = 'credential.rewrap'`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE request_id = $1`, requestID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 0 || auditCount != 0 {
		t.Fatalf("wrong expected source mutation counts = jobs:%d audit:%d, want zero", jobCount, auditCount)
	}
}

func credentialKeysTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func credentialKeysTestKeyring(t *testing.T, activeID string, previousIDs []string) *identity.CredentialKeyring {
	t.Helper()
	active, err := identity.NewCredentialCipher(activeID, credentialKeysTestKeyBytes(activeID))
	if err != nil {
		t.Fatal(err)
	}
	previous := make([]*identity.CredentialCipher, 0, len(previousIDs))
	for _, keyID := range previousIDs {
		cipher, err := identity.NewCredentialCipher(keyID, credentialKeysTestKeyBytes(keyID))
		if err != nil {
			t.Fatal(err)
		}
		previous = append(previous, cipher)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous...)
	if err != nil {
		t.Fatal(err)
	}
	return keyring
}

func credentialKeysTestKeyBytes(keyID string) []byte {
	sum := sha256.Sum256([]byte(keyID))
	return append([]byte(nil), sum[:]...)
}

func credentialKeysTestService(t *testing.T, pool *pgxpool.Pool, keyring *identity.CredentialKeyring) *Service {
	t.Helper()
	repository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(pool, repository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func insertCredentialKeysAdmin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username string) string {
	t.Helper()
	return insertCredentialKeysUserWithRole(t, ctx, pool, username, "admin")
}

func insertCredentialKeysUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username string) string {
	t.Helper()
	return insertCredentialKeysUserWithRole(t, ctx, pool, username, "user")
}

func insertCredentialKeysUserWithRole(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username, role string) string {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $1, $2) RETURNING user_id::text`, username, role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func initializeInferredGenerationOne(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, adminID string) string {
	t.Helper()
	var installationID string
	if err := pool.QueryRow(ctx, `SELECT installation_id::text FROM carlina.installation WHERE singleton`).Scan(&installationID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 1
		WHERE singleton`, keyring.ActiveKeyID()); err != nil {
		t.Fatal(err)
	}
	var slotID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ('credentialkeys.slot', 'credentialkeys.purpose', 'credentialkeys.kind', $1::uuid)
		RETURNING secret_slot_id::text`, adminID).Scan(&slotID); err != nil {
		t.Fatal(err)
	}
	purpose, err := credentialpurpose.RuntimeMaterial(slotID, 1)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.Seal(purpose, []byte("inferred-generation-one-material"))
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, created_by
		) VALUES ($1::uuid, 1, 'credentialkeys.purpose', $2, $3, $4, $5::uuid)`,
		slotID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, adminID); err != nil {
		t.Fatal(err)
	}
	return installationID
}

func thirdRingRotate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, adminID string, generation int64, expectedSourceKeyID, requestID string) (Rotation, error) {
	t.Helper()
	return credentialKeysTestService(t, pool, keyring).Rotate(ctx, adminID, generation, expectedSourceKeyID, requestID)
}

func markCurrentRewrapSucceeded(t *testing.T, ctx context.Context, pool *pgxpool.Pool, generation int64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'succeeded',
			result = jsonb_build_object(
				'schema_version', 1,
				'target_key_generation', $1::bigint
			),
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE queue = 'credential' AND kind = 'credential.rewrap'
			AND payload->>'target_key_generation' = $2::text`, generation, strconv.FormatInt(generation, 10)); err != nil {
		t.Fatal(err)
	}
}

func rewrapMigrationInferredMaterialAndAttestation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, installationID string) {
	t.Helper()
	var slotID, keyID string
	var nonce, ciphertext []byte
	if err := pool.QueryRow(ctx, `
		SELECT secret_slot_id::text, key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials`).Scan(&slotID, &keyID, &nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	purpose, err := credentialpurpose.RuntimeMaterial(slotID, 1)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.RewrapAndVerify(purpose, keyID, nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
		WHERE secret_slot_id = $4::uuid AND material_version = 1`, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, slotID); err != nil {
		t.Fatal(err)
	}

	var attestationActiveKeyID, attestationKeyID string
	if err := pool.QueryRow(ctx, `
		SELECT active_key_id, key_id, nonce, ciphertext
		FROM carlina.credential_key_attestations
		WHERE installation_id = $1::uuid AND key_generation = 1`, installationID).
		Scan(&attestationActiveKeyID, &attestationKeyID, &nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	purpose, err = credentialpurpose.GenerationAttestation(installationID, 1, attestationActiveKeyID)
	if err != nil {
		t.Fatal(err)
	}
	attestation, err := keyring.RewrapAndVerify(purpose, attestationKeyID, nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	defer attestation.Wipe()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
		WHERE installation_id = $4::uuid AND key_generation = 1`,
		attestation.KeyID, attestation.Nonce, attestation.Ciphertext, installationID); err != nil {
		t.Fatal(err)
	}
}

func insertRetiredKey(t *testing.T, ctx context.Context, pool *pgxpool.Pool, installationID, adminID, retiredKeyID string, generation int64) {
	t.Helper()
	var jobID string
	if err := pool.QueryRow(ctx, `
		SELECT job_id::text FROM carlina.jobs
		WHERE queue = 'credential' AND kind = 'credential.rewrap'
			AND payload->>'target_key_generation' = $1::text`, strconv.FormatInt(generation, 10)).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ($1, $2::uuid, $3, $4::uuid, repeat('a', 64), $5::uuid)`,
		retiredKeyID, installationID, generation, jobID, adminID); err != nil {
		t.Fatal(err)
	}
}

func tamperCurrentAttestation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, installationID string, generation int64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET nonce = repeat('t', 12)::bytea, ciphertext = repeat('t', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE installation_id = $1::uuid AND key_generation = $2`, installationID, generation); err != nil {
		t.Fatal(err)
	}
}

func assertCredentialKeysAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, generation int64, keyID string) {
	t.Helper()
	var gotGeneration int64
	var gotKeyID string
	if err := pool.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation WHERE singleton`).Scan(&gotGeneration, &gotKeyID); err != nil {
		t.Fatal(err)
	}
	if gotGeneration != generation || gotKeyID != keyID {
		t.Fatalf("authority = (%d, %q), want (%d, %q)", gotGeneration, gotKeyID, generation, keyID)
	}
}

func assertCredentialKeysAttestationCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.credential_key_attestations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("attestation count = %d, want %d", count, want)
	}
}

func assertCredentialKeysJobPayload(t *testing.T, ctx context.Context, pool *pgxpool.Pool, source, target string, generation int64) {
	t.Helper()
	var payload []byte
	if err := pool.QueryRow(ctx, `
		SELECT payload FROM carlina.jobs WHERE queue = 'credential' AND kind = 'credential.rewrap'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"schema_version": 1, "source_key_id": source, "target_key_id": target, "target_key_generation": generation,
	}
	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["source_key_id"] != want["source_key_id"] ||
		got["target_key_id"] != want["target_key_id"] || got["target_key_generation"] != float64(generation) {
		t.Fatalf("rewrap payload = %s, want exact credential rewrap contract", payload)
	}
}

func assertCredentialKeysAuditRedacted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requestID string) {
	t.Helper()
	var details string
	if err := pool.QueryRow(ctx, `
		SELECT details::text FROM carlina.audit_events WHERE request_id = $1`, requestID).Scan(&details); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"credential-old", "credential-new", "ciphertext", "nonce", "payload", "job_id"} {
		if strings.Contains(details, forbidden) {
			t.Fatalf("rotation audit disclosed %q: %s", forbidden, details)
		}
	}
}

func assertCredentialKeysStatusRedacted(t *testing.T, status Status) {
	t.Helper()
	document, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"credential-old", "credential-new", "payload", "idempotency", "job_id", "ciphertext", "nonce"} {
		if strings.Contains(string(document), forbidden) {
			t.Fatalf("status disclosed %q: %s", forbidden, document)
		}
	}
}

func TestCredentialKeyAuthorityStaleWriterSerializationPostgreSQL(t *testing.T) {
	// The migration trigger itself owns the stale-writer fence. Keep this focused
	// test close to the service package so a future rotation refactor cannot
	// accidentally assume application-level serialization is sufficient.
	pool := credentialKeysTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	oldRing := credentialKeysTestKeyring(t, "stale-old", nil)
	newRing := credentialKeysTestKeyring(t, "stale-new", []string{"stale-old"})
	adminID := insertCredentialKeysAdmin(t, ctx, pool, "credentialkeysstale")
	installationID := initializeInferredGenerationOne(t, ctx, pool, oldRing, adminID)
	service := credentialKeysTestService(t, pool, newRing)
	if _, err := service.Rotate(ctx, adminID, 1, "stale-old", "stale-rotation"); err != nil {
		t.Fatal(err)
	}
	markCurrentRewrapSucceeded(t, ctx, pool, 2)
	rewrapMigrationInferredMaterialAndAttestation(t, ctx, pool, newRing, installationID)
	insertRetiredKey(t, ctx, pool, installationID, adminID, "stale-old", 2)

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	writerDone := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `
			UPDATE carlina.runtime_secret_materials
			SET key_id = 'stale-old', nonce = repeat('s', 12)::bytea,
				ciphertext = repeat('s', 17)::bytea, envelope_version = envelope_version + 1`)
		writerDone <- err
	}()
	if err := waitCredentialKeysWriterBlocked(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = 'stale-third', credential_key_generation = 3
		WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-writerDone; err == nil {
		t.Fatal("stale writer succeeded after authority changed")
	}
}

func waitCredentialKeysWriterBlocked(ctx context.Context, pool *pgxpool.Pool) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
					AND wait_event_type = 'Lock' AND query LIKE '%runtime_secret_materials%'
			)`).Scan(&blocked)
		if err != nil {
			return fmt.Errorf("inspect stale writer lock: %w", err)
		}
		if blocked {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("stale writer did not block on installation authority lock")
}
