//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestCredentialsCommandStatusAndRotatePostgreSQL runs the protected command
// assembly against its own database.
func TestCredentialsCommandStatusAndRotatePostgreSQL(t *testing.T) {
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
	const oldKeyID = "credentials-cli-old"
	const newKeyID = "credentials-cli-new"
	oldKeyPath := writeCredentialsCommandIntegrationKey(t, directory, "old.key", 0x51)
	newKeyPath := writeCredentialsCommandIntegrationKey(t, directory, "new.key", 0x52)
	previousManifestPath := writeCredentialsCommandIntegrationManifest(t, directory, oldKeyID, oldKeyPath)

	oldKeyring, err := identity.LoadCredentialKeyring(oldKeyPath, oldKeyID, "")
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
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
	administratorID := insertCredentialsCommandIntegrationAdministrator(t, ctx, pool)

	t.Setenv("CARLINA_ENVIRONMENT", "test")
	t.Setenv("CARLINA_DATABASE_URL", databaseURL)
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", oldKeyPath)
	t.Setenv("CARLINA_CREDENTIAL_KEY_ID", oldKeyID)
	t.Setenv("CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", "")
	assertCredentialsCommandStatusFixture(t, ctx)

	var statusOutput, statusError bytes.Buffer
	err = runArgs([]string{"credentials", "status", "--timeout", "20s", "--json"},
		buildinfo.New("credentials-cli-integration", "none", "unknown"), &statusOutput, &statusError)
	assertCredentialsCommandOutputRedacted(t, []string{
		databaseURL, oldKeyID, newKeyID, oldKeyPath, newKeyPath, previousManifestPath,
		"ciphertext", "nonce", "plaintext", "payload", "job_id",
	}, statusOutput.String(), statusError.String(), credentialCommandErrorString(err))
	if err != nil {
		t.Fatalf("credential status command failed at %s", credentialsCommandStatusFailureCode(err))
	}
	var status credentialStatusProjection
	if err := json.Unmarshal(statusOutput.Bytes(), &status); err != nil {
		t.Fatal("credential status output was not valid safe JSON")
	}
	if !status.Initialized || status.Generation != 1 || !status.ConfiguredAuthorityMatches || !status.AttestationReady {
		t.Fatalf("credential status projection was not initialized for generation one: %+v", status)
	}

	// New active plus retained old matches the planned-stop rotation state. If
	// command assembly synchronized first, it would reject this intentional
	// durable/configured mismatch rather than call the fenced Rotate operation.
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", newKeyPath)
	t.Setenv("CARLINA_CREDENTIAL_KEY_ID", newKeyID)
	t.Setenv("CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", previousManifestPath)
	var rotationOutput, rotationError bytes.Buffer
	err = runArgs([]string{
		"credentials", "rotate", "--actor-user-id", administratorID, "--expected-generation", "1",
		"--expected-source-key-id", oldKeyID, "--request-id", "credentials-cli-rotate", "--timeout", "20s", "--json",
	}, buildinfo.New("credentials-cli-integration", "none", "unknown"), &rotationOutput, &rotationError)
	assertCredentialsCommandOutputRedacted(t, []string{
		databaseURL, oldKeyID, newKeyID, oldKeyPath, newKeyPath, previousManifestPath,
		"ciphertext", "nonce", "plaintext", "payload", "job_id", administratorID,
	}, rotationOutput.String(), rotationError.String(), credentialCommandErrorString(err))
	if err != nil {
		t.Fatal("credential rotation command failed")
	}
	var rotation credentialRotationProjection
	if err := json.Unmarshal(rotationOutput.Bytes(), &rotation); err != nil {
		t.Fatal("credential rotation output was not valid safe JSON")
	}
	if rotation.Generation != 2 || rotation.Rewrap.State != "queued" || rotation.Replayed {
		t.Fatalf("credential rotation projection = %+v, want a new queued generation-two rewrap", rotation)
	}
	var generation int64
	if err := pool.QueryRow(ctx, `SELECT credential_key_generation FROM carlina.installation WHERE singleton`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if generation != 2 {
		t.Fatalf("credential authority generation = %d, want 2", generation)
	}
}

// assertCredentialsCommandStatusFixture isolates the real command's four
// construction stages before runArgs is used. It returns only stable stage
// codes in test output: raw database, key, and envelope errors remain local
// to the test process and never weaken the CLI's production redaction boundary.
func assertCredentialsCommandStatusFixture(t *testing.T, ctx context.Context) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal("credentials status fixture failed at configuration")
	}
	dependencies, err := openCredentialCommandDependencies(ctx, cfg, credentialKeyringFull)
	if err != nil {
		t.Fatalf("credentials status fixture failed at %s", credentialsCommandAssemblyFailureCode(err))
	}
	t.Cleanup(dependencies.Close)
	if _, err := dependencies.service.Status(ctx); err != nil {
		t.Fatalf("credentials status fixture failed at %s", credentialsCommandStatusFailureCode(err))
	}
}

func credentialsCommandAssemblyFailureCode(err error) string {
	switch {
	case errors.Is(err, errCredentialCommandDatabase):
		return "database"
	case errors.Is(err, errCredentialCommandKeyMaterial):
		return "keyring"
	case errors.Is(err, errCredentialCommandAuthority):
		return "authority-construction"
	default:
		return "unknown-assembly"
	}
}

func credentialsCommandStatusFailureCode(err error) string {
	switch {
	case errors.Is(err, credentialkeys.ErrUnavailable):
		return "authority-unavailable"
	case errors.Is(err, credentialkeys.ErrConfigurationMismatch):
		return "authority-configuration"
	case errors.Is(err, credentialkeys.ErrReferencedKeyUnavailable):
		return "referenced-key"
	case errors.Is(err, credentialkeys.ErrRetiredPreviousKey):
		return "retired-previous-key"
	case errors.Is(err, credentialkeys.ErrAttestationInvalid):
		return "attestation"
	}

	// Status keeps raw SQL failures private. Its operation labels are static,
	// redaction-safe categories, so test output can distinguish fixture/schema
	// failures without printing a database name, query, envelope, or key ID.
	message := err.Error()
	switch {
	case strings.Contains(message, "read credential key authority"):
		return "authority-read"
	case strings.Contains(message, "read retained credential key references"):
		return "references-read"
	case strings.Contains(message, "read retired configured credential keys"):
		return "retired-previous-read"
	case strings.Contains(message, "read credential key attestation"):
		return "attestation-read"
	case strings.Contains(message, "read current credential rewrap status"):
		return "rewrap-read"
	default:
		return "unknown-status"
	}
}

func writeCredentialsCommandIntegrationKey(t *testing.T, directory, name string, value byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, bytes.Repeat([]byte{value}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeCredentialsCommandIntegrationManifest(t *testing.T, directory, keyID, keyPath string) string {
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

func insertCredentialsCommandIntegrationAdministrator(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	var administratorID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ('credentials-cli-admin', 'credentials-cli-admin', 'admin')
		RETURNING user_id::text`).Scan(&administratorID); err != nil {
		t.Fatal(err)
	}
	return administratorID
}

func assertCredentialsCommandOutputRedacted(t *testing.T, protected []string, values ...string) {
	t.Helper()
	for _, value := range values {
		for _, forbidden := range protected {
			if forbidden != "" && strings.Contains(value, forbidden) {
				t.Fatalf("credentials command output disclosed protected detail %q", forbidden)
			}
		}
	}
}

func credentialCommandErrorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
