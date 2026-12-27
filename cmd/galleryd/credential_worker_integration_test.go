//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

// TestCredentialWorkerRewrapsQueuedJobPostgreSQL runs the production command
// assembly against its own database.
func TestCredentialWorkerRewrapsQueuedJobPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	directory := t.TempDir()
	const oldKeyID = "credential-worker-old"
	const newKeyID = "credential-worker-new"
	oldKeyPath := writeCredentialWorkerKey(t, directory, "old.key", 0x41)
	newKeyPath := writeCredentialWorkerKey(t, directory, "new.key", 0x42)
	previousManifestPath := writeCredentialWorkerPreviousManifest(t, directory, oldKeyID, oldKeyPath)
	oldKeyring, err := identity.LoadCredentialKeyring(oldKeyPath, oldKeyID, "")
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 6 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	oldAuthority, err := credentialkeys.NewService(pool, jobRepository, oldKeyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldAuthority.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	administratorID := insertCredentialWorkerAdministrator(t, ctx, pool)
	seedCredentialWorkerSourceEnvelope(t, ctx, pool, oldKeyring, administratorID)

	newKeyring, err := identity.LoadCredentialKeyring(newKeyPath, newKeyID, previousManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	newAuthority, err := credentialkeys.NewService(pool, jobRepository, newKeyring)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newAuthority.Rotate(ctx, administratorID, 1, oldKeyID, "credential-worker-acceptance"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CARLINA_ENVIRONMENT", "test")
	t.Setenv("CARLINA_DATABASE_URL", databaseURL)
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", newKeyPath)
	t.Setenv("CARLINA_CREDENTIAL_KEY_ID", newKeyID)
	t.Setenv("CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", previousManifestPath)
	var stdout, stderr bytes.Buffer
	err = runArgs([]string{
		"worker", "credential", "--max-jobs", "1", "--worker-id", "credential-worker-acceptance",
		"--job-timeout", "5s", "--batch-size", "100", "--json",
	}, buildinfo.New("credential-worker-integration", "none", "unknown"), &stdout, &stderr)
	protected := []string{databaseURL, oldKeyID, newKeyID, oldKeyPath, newKeyPath, previousManifestPath, "ciphertext", "nonce"}
	assertCredentialWorkerOutputRedacted(t, protected, stdout.String(), stderr.String(), errorString(err))
	if err != nil {
		t.Fatalf("credential worker command = %v; stderr = %q", err, stderr.String())
	}
	var summary workers.CredentialSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("decode credential worker output = %v; output = %q", err, stdout.String())
	}
	if summary.Claimed != 1 || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 || summary.Cancelled != 0 ||
		summary.Batches < 1 || summary.Envelopes < 1 {
		t.Fatalf("credential worker summary = %+v, want one successful rewrap with aggregate progress", summary)
	}
	var state string
	if err := pool.QueryRow(ctx, `
		SELECT state FROM carlina.jobs WHERE queue = 'credential' AND kind = 'credential.rewrap'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(jobs.StateSucceeded) {
		t.Fatalf("credential rewrap job state = %q, want succeeded", state)
	}
	if retained := credentialWorkerSourceEnvelopeCount(t, ctx, pool, oldKeyID); retained != 0 {
		t.Fatalf("source-key retained envelope count = %d, want 0", retained)
	}
}

func writeCredentialWorkerKey(t *testing.T, directory, name string, value byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, bytes.Repeat([]byte{value}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeCredentialWorkerPreviousManifest(t *testing.T, directory, keyID, keyPath string) string {
	t.Helper()
	document, err := json.Marshal(struct {
		Version int `json:"version"`
		Keys    []struct {
			KeyID string `json:"key_id"`
			File  string `json:"file"`
		} `json:"keys"`
	}{
		Version: 1,
		Keys: []struct {
			KeyID string `json:"key_id"`
			File  string `json:"file"`
		}{{KeyID: keyID, File: keyPath}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "previous-keys.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func insertCredentialWorkerAdministrator(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	var administratorID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ('credential-worker-admin', 'credential-worker-admin', 'admin')
		RETURNING user_id::text`).Scan(&administratorID); err != nil {
		t.Fatal(err)
	}
	return administratorID
}

func seedCredentialWorkerSourceEnvelope(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	keyring *identity.CredentialKeyring, administratorID string,
) {
	t.Helper()
	var slotID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ('credential.worker', 'credential.worker', 'credential.worker', $1::uuid)
		RETURNING secret_slot_id::text`, administratorID).Scan(&slotID); err != nil {
		t.Fatal(err)
	}
	purpose, err := credentialpurpose.RuntimeMaterial(slotID, 1)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.Seal(purpose, []byte("credential-worker-test-material"))
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials
			(secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, created_by)
		VALUES ($1::uuid, 1, 'credential.worker', $2, $3, $4, $5::uuid)`,
		slotID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, administratorID); err != nil {
		t.Fatal(err)
	}
}

func credentialWorkerSourceEnvelopeCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyID string) int64 {
	t.Helper()
	var count int64
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.runtime_secret_materials WHERE key_id = $1) +
			(SELECT count(*) FROM carlina.connector_credentials WHERE key_id = $1) +
			(SELECT count(*) FROM carlina.nextcloud_login_flows WHERE key_id = $1) +
			(SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE key_id = $1) +
			(SELECT count(*) FROM carlina.credential_key_attestations WHERE key_id = $1)`, keyID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertCredentialWorkerOutputRedacted(t *testing.T, protected []string, values ...string) {
	t.Helper()
	for _, value := range values {
		for _, forbidden := range protected {
			if forbidden != "" && strings.Contains(value, forbidden) {
				t.Fatalf("credential worker output disclosed %q: %q", forbidden, value)
			}
		}
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
