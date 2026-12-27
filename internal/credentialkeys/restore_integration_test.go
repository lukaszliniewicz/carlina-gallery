//go:build integration

package credentialkeys

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRestoreVerificationAndRetirementPostgreSQL(t *testing.T) {
	pool := restoreTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	service, repository, claimed, sourceKeyID, activeKeyID := setupRewrapJob(t, ctx, pool)
	preDrainActiveOnly, err := NewService(pool, repository, rewrapTestKeyring(t, activeKeyID, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := preDrainActiveOnly.VerifyRestoreToFile(ctx, filepath.Join(t.TempDir(), "pre-drain-proof.json")); !errors.Is(err, ErrRestoreSourceRemaining) {
		t.Fatalf("VerifyRestoreToFile(source envelopes remain) = %v, want ErrRestoreSourceRemaining", err)
	}
	for range 6 {
		if _, err := service.ProcessRewrap(ctx, claimed, 1); err != nil {
			t.Fatalf("ProcessRewrap() = %v", err)
		}
	}
	if completed, err := service.ProcessRewrap(ctx, claimed, 1); err != nil || !completed.Completed {
		t.Fatalf("ProcessRewrap(completion) = %+v, %v", completed, err)
	}

	activeOnly, err := NewService(pool, repository, rewrapTestKeyring(t, activeKeyID, nil))
	if err != nil {
		t.Fatal(err)
	}
	proofPath := filepath.Join(t.TempDir(), "restored-proof.json")
	verification, err := activeOnly.VerifyRestoreToFile(ctx, proofPath)
	if err != nil {
		t.Fatalf("VerifyRestoreToFile() = %v", err)
	}
	if verification.Generation != 2 || verification.VerifiedEnvelopeCount != 7 {
		t.Fatalf("VerifyRestoreToFile() = %+v, want generation 2 and all retained envelope classes", verification)
	}
	proofInfo, err := os.Stat(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	if !proofInfo.Mode().IsRegular() || proofInfo.Mode().Perm() != 0o600 {
		t.Fatalf("restore proof mode = %v, want regular 0600", proofInfo.Mode())
	}
	var adminID string
	if err := pool.QueryRow(ctx, `SELECT user_id::text FROM carlina.users WHERE username = 'rewrap-test-admin'`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := activeOnly.Retire(ctx, adminID, 3, proofPath, "restore-stale-generation"); !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("Retire(stale generation) = %v, want ErrGenerationConflict", err)
	}
	if _, err := activeOnly.Retire(ctx, adminID, 2, proofPath, "restore-same-database"); !errors.Is(err, ErrRestoreDatabaseMatchesLive) {
		t.Fatalf("Retire(same database proof) = %v, want ErrRestoreDatabaseMatchesLive", err)
	}

	// A dedicated backup/restore integration harness supplies a separate
	// database name in production. This direct sealed fixture isolates the live
	// registry transaction without attempting CREATE/DROP DATABASE in CI.
	mismatchedCountProofPath := filepath.Join(t.TempDir(), "retirement-count-mismatch-proof.json")
	writeIntegrationRetirementProof(t, ctx, pool, activeOnly, mismatchedCountProofPath,
		verification.VerifiedEnvelopeCount+1, "restored_disposable_catalog")
	if _, err := activeOnly.Retire(ctx, adminID, 2, mismatchedCountProofPath,
		"restore-retire-count-mismatch"); !errors.Is(err, ErrRestoreProofInvalid) {
		t.Fatalf("Retire(mismatched restored envelope count) = %v, want ErrRestoreProofInvalid", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.credential_retired_keys`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("retirement rows after count mismatch = %d, want 0", count)
	}

	retirementProofPath := filepath.Join(t.TempDir(), "retirement-proof.json")
	writeIntegrationRetirementProof(t, ctx, pool, activeOnly, retirementProofPath, verification.VerifiedEnvelopeCount, "restored_disposable_catalog")
	retirement, err := activeOnly.Retire(ctx, adminID, 2, retirementProofPath, "restore-retire-success")
	if err != nil {
		t.Fatalf("Retire() = %v", err)
	}
	if retirement.Generation != 2 || retirement.Replayed || retirement.RetiredAt.IsZero() {
		t.Fatalf("Retire() = %+v", retirement)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.credential_retired_keys WHERE retired_key_id = $1`, sourceKeyID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("retired source key rows = %d, want 1", count)
	}
	if _, err := activeOnly.Retire(ctx, adminID, 2, retirementProofPath, "restore-retire-repeat"); !errors.Is(err, ErrRetirementRecorded) {
		t.Fatalf("Retire(repeat) = %v, want ErrRetirementRecorded", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.credential_retired_keys WHERE retired_key_id = $1`, sourceKeyID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("retired source key rows after repeat = %d, want 1", count)
	}
	var details string
	if err := pool.QueryRow(ctx, `SELECT details::text FROM carlina.audit_events WHERE request_id = 'restore-retire-success'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{sourceKeyID, activeKeyID, "job_id", "digest", "nonce", "ciphertext", "path"} {
		if strings.Contains(details, forbidden) {
			t.Fatalf("retirement audit disclosed %q: %s", forbidden, details)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE event_type = 'credential.key_retired'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("retirement audit rows = %d, want 1", count)
	}
}

func TestRestoreRejectsConfiguredPreviousKeyPostgreSQL(t *testing.T) {
	pool := restoreTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	service, _, _, _, _ := setupRewrapJob(t, ctx, pool)
	if _, err := service.VerifyRestoreToFile(ctx, filepath.Join(t.TempDir(), "proof.json")); !errors.Is(err, ErrActiveOnlyKeyring) {
		t.Fatalf("VerifyRestoreToFile(previous configured) = %v, want ErrActiveOnlyKeyring", err)
	}
}

func restoreTestPool(t *testing.T) *pgxpool.Pool {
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

func writeIntegrationRetirementProof(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	service *Service,
	path string,
	verifiedCount int64,
	restoredDatabase string,
) {
	t.Helper()
	var value authority
	if err := pool.QueryRow(ctx, `
		SELECT installation_id::text, credential_key_generation, credential_active_key_id
		FROM carlina.installation WHERE singleton`).
		Scan(&value.installationID, &value.generation, &value.activeKeyID); err != nil {
		t.Fatal(err)
	}
	sourceKeyID, err := priorGenerationSource(ctx, pool, value)
	if err != nil {
		t.Fatal(err)
	}
	job, err := successfulRewrapForRestore(ctx, pool, value, sourceKeyID)
	if err != nil {
		t.Fatal(err)
	}
	claims := restoreProof{
		InstallationID:         value.installationID,
		Generation:             value.generation,
		ActiveKeyID:            value.activeKeyID,
		SourceKeyID:            sourceKeyID,
		SuccessfulRewrapJobID:  job.jobID,
		RewrapResultDigest:     job.resultDigest,
		RewrapResultGeneration: job.generation,
		RestoredDatabaseName:   restoredDatabase,
		VerifiedEnvelopeCount:  verifiedCount,
	}
	purpose, plaintext, err := canonicalRestoreProof(claims)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	envelope, err := service.keyring.Seal(purpose, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	document, err := canonicalRestoreOuterProof(restoreOuterProof{Generation: value.generation, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext})
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(document)
	if err := identity.WriteProtectedArtifact(path, document, maximumRestoreProofBytes); err != nil {
		t.Fatal(err)
	}
}
