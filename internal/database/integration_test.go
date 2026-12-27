//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// failedMigration returns the version of the migration that err comes from.
func failedMigration(err error) int64 {
	var failed *migrationApplyError
	if !errors.As(err, &failed) {
		return 0
	}
	return failed.version
}

func TestMigrationAndDoctorAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4,
		MinConnections: 0,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer pool.Close()

	before := Inspect(ctx, pool)
	if before.Schema.Status != "pending" && before.Schema.Status != "ok" {
		t.Fatalf("before migration report = %+v, want pending or current", before)
	}
	expectedApplied := len(before.Schema.Pending)
	available, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations() error = %v", err)
	}
	latestVersion := available[len(available)-1].Version

	firstRun, err := ApplyMigrations(ctx, pool)
	if err != nil {
		t.Fatalf("ApplyMigrations() error = %v", err)
	}
	if firstRun.CurrentVersion != latestVersion || len(firstRun.Applied) != expectedApplied {
		t.Fatalf("first run = %+v", firstRun)
	}
	secondRun, err := ApplyMigrations(ctx, pool)
	if err != nil {
		t.Fatalf("second ApplyMigrations() error = %v", err)
	}
	if secondRun.CurrentVersion != latestVersion || len(secondRun.Applied) != 0 {
		t.Fatalf("second run = %+v, want idempotent no-op", secondRun)
	}

	after := Inspect(ctx, pool)
	if !after.Healthy() {
		t.Fatalf("after migration report = %+v, want healthy", after)
	}
	var installationCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.installation
		WHERE singleton AND installation_id IS NOT NULL
	`).Scan(&installationCount); err != nil {
		t.Fatalf("query installation identity: %v", err)
	}
	if installationCount != 1 {
		t.Fatalf("installation count = %d, want 1", installationCount)
	}
	var credentialGeneration int64
	var credentialKeyID *string
	if err := pool.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation WHERE singleton`).Scan(&credentialGeneration, &credentialKeyID); err != nil {
		t.Fatalf("query fresh credential authority: %v", err)
	}
	if credentialGeneration != 0 || credentialKeyID != nil {
		t.Fatalf("fresh credential authority = (%d, %v), want uninitialized (0, nil)", credentialGeneration, credentialKeyID)
	}
	var nextcloudInitialized bool
	var nextcloudGeneration int64
	var nextcloudOrigin *string
	if err := pool.QueryRow(ctx, `
		SELECT nextcloud_authority_initialized, nextcloud_runtime_generation, nextcloud_runtime_origin
		FROM carlina.installation WHERE singleton`).Scan(&nextcloudInitialized, &nextcloudGeneration, &nextcloudOrigin); err != nil {
		t.Fatalf("query fresh Nextcloud runtime authority: %v", err)
	}
	if nextcloudInitialized || nextcloudGeneration != 0 || nextcloudOrigin != nil {
		t.Fatalf("fresh Nextcloud authority = (%t, %d, %v), want uninitialized", nextcloudInitialized, nextcloudGeneration, nextcloudOrigin)
	}
	var mediaRuntimeGeneration int64
	var mediaRuntimeProfileID, mediaRuntimeProfileDigest *string
	if err := pool.QueryRow(ctx, `
		SELECT media_runtime_activation_generation, media_runtime_profile_id::text, media_runtime_profile_digest
		FROM carlina.installation WHERE singleton`).Scan(&mediaRuntimeGeneration, &mediaRuntimeProfileID, &mediaRuntimeProfileDigest); err != nil {
		t.Fatalf("query fresh media runtime authority: %v", err)
	}
	if mediaRuntimeGeneration != 0 || mediaRuntimeProfileID != nil || mediaRuntimeProfileDigest != nil {
		t.Fatalf("fresh media runtime authority = (%d, %v, %v), want inactive", mediaRuntimeGeneration, mediaRuntimeProfileID, mediaRuntimeProfileDigest)
	}
	freshSuffix := fmt.Sprintf("%d", time.Now().UnixNano())
	rejectedTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin fresh-envelope rejection transaction: %v", err)
	}
	defer func() { _ = rejectedTransaction.Rollback(context.Background()) }()
	rejectedConnectorID := insertMigration15FreshConnector(t, ctx, rejectedTransaction, freshSuffix+"-reject")
	_, err = rejectedTransaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', 'migration15-fresh-key',
			repeat('f', 12)::bytea, repeat('f', 17)::bytea)`, rejectedConnectorID)
	assertMigration15PostgresCode(t, err, "55000")
	if err := rejectedTransaction.Rollback(ctx); err != nil {
		t.Fatalf("rollback fresh-envelope rejection transaction: %v", err)
	}

	terminalTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin fresh terminal-envelope transaction: %v", err)
	}
	defer func() { _ = terminalTransaction.Rollback(context.Background()) }()
	terminalConnectorID := insertMigration15FreshConnector(t, ctx, terminalTransaction, freshSuffix+"-terminal")
	if _, err := terminalTransaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, state, revoked_at
		) VALUES ($1::uuid, 'app_password', 'revoked', clock_timestamp())`, terminalConnectorID); err != nil {
		t.Fatalf("insert terminal all-null connector at generation zero: %v", err)
	}
	if err := terminalTransaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation WHERE singleton`).Scan(&credentialGeneration, &credentialKeyID); err != nil {
		t.Fatalf("query authority after terminal connector: %v", err)
	}
	if credentialGeneration != 0 || credentialKeyID != nil {
		t.Fatalf("terminal connector initialized authority = (%d, %v), want (0, nil)", credentialGeneration, credentialKeyID)
	}
	if err := terminalTransaction.Rollback(ctx); err != nil {
		t.Fatalf("rollback fresh terminal-envelope transaction: %v", err)
	}
	for _, table := range []string{"users", "connector_accounts"} {
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM carlina."+table).Scan(&count); err != nil {
			t.Fatalf("count %s after fresh-envelope assertions: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s after fresh-envelope assertions = %d, want 0", table, count)
		}
	}
	var applicationName string
	if err := pool.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&applicationName); err != nil {
		t.Fatalf("query application name: %v", err)
	}
	if applicationName != "carlina-gallery" {
		t.Fatalf("application_name = %q, want carlina-gallery", applicationName)
	}
	if err := (HealthProbe{Pool: pool, Timeout: time.Second}).Ping(ctx); err != nil {
		t.Fatalf("HealthProbe.Ping() error = %v", err)
	}

	concurrentResults := make(chan error, 2)
	for range 2 {
		go func() {
			result, err := ApplyMigrations(ctx, pool)
			if err == nil && len(result.Applied) != 0 {
				err = fmt.Errorf("concurrent current-schema run applied migrations: %+v", result.Applied)
			}
			concurrentResults <- err
		}()
	}
	for range 2 {
		if err := <-concurrentResults; err != nil {
			t.Fatalf("concurrent ApplyMigrations() error = %v", err)
		}
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin checksum test: %v", err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.schema_migrations SET checksum = repeat('0', 64) WHERE version = 1
	`); err != nil {
		t.Fatalf("corrupt checksum in transaction: %v", err)
	}
	if _, err := InspectSchema(ctx, transaction); err == nil {
		t.Fatal("InspectSchema() error = nil, want checksum drift")
	}
}

func TestApplyMigrationsAttributesMigration46FailureAndRetries(t *testing.T) {
	databaseURL := testpg.Empty(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer pool.Close()

	if err := applyMigrationsThrough(ctx, pool, 45); err != nil {
		t.Fatalf("apply migrations through 45: %v", err)
	}
	assertMigrationFailureLedgerVersion(t, ctx, pool, 45)

	const collisionTable = "carlina.trash_library_projection_states"
	if _, err := pool.Exec(ctx, `CREATE TABLE carlina.trash_library_projection_states (collision_marker text NOT NULL)`); err != nil {
		t.Fatalf("create migration-46 collision: %v", err)
	}
	collisionPresent := true
	t.Cleanup(func() {
		if collisionPresent {
			_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS carlina.trash_library_projection_states`)
		}
	})

	if _, err := ApplyMigrations(ctx, pool); err == nil {
		t.Fatal("ApplyMigrations() error = nil, want migration-46 collision")
	} else {
		if version := failedMigration(err); version != 46 {
			t.Fatalf("failed migration = %d for error %v", version, err)
		}
		if strings.Contains(err.Error(), collisionTable) || strings.Contains(err.Error(), "collision_marker") {
			t.Fatalf("migration failure leaked raw collision detail: %q", err)
		}
	}
	assertMigrationFailureLedgerVersion(t, ctx, pool, 45)

	if _, err := pool.Exec(ctx, `DROP TABLE carlina.trash_library_projection_states`); err != nil {
		t.Fatalf("remove migration-46 collision: %v", err)
	}
	collisionPresent = false

	available, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations() error = %v", err)
	}
	retry, err := ApplyMigrations(ctx, pool)
	if err != nil {
		t.Fatalf("ApplyMigrations() retry error = %v", err)
	}
	latestVersion := available[len(available)-1].Version
	if retry.CurrentVersion != latestVersion || len(retry.Applied) != len(available)-45 {
		t.Fatalf("retry = %+v, want current %d and %d applied migrations", retry, latestVersion, len(available)-45)
	}
	assertMigrationFailureLedgerVersion(t, ctx, pool, latestVersion)
}

func assertMigrationFailureLedgerVersion(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int64) {
	t.Helper()
	var count, current int64
	if err := pool.QueryRow(ctx, `SELECT count(*), coalesce(max(version), 0) FROM carlina.schema_migrations`).Scan(&count, &current); err != nil {
		t.Fatalf("query migration ledger version: %v", err)
	}
	if count != want || current != want {
		t.Fatalf("migration ledger count/current = %d/%d, want %d/%d", count, current, want, want)
	}
}

func TestMigration14UpgradesPopulatedMigration13Database(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 13); err != nil {
		t.Fatalf("apply migrations through 13: %v", err)
	}
	var installationID string
	if err := pool.QueryRow(ctx, `SELECT installation_id::text FROM carlina.installation WHERE singleton`).Scan(&installationID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = 7, embedding_manifest_digest = repeat('b', 64)
		WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	var providerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.embedding_provider_profiles (
			provider_key, kind, display_name, config_digest, capabilities, state
		) VALUES ('migration14-upgrade-openclip', 'openclip', 'Migration 14 upgrade',
			repeat('c', 64), '{}'::jsonb, 'unavailable')
		RETURNING provider_id::text`).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 14); err != nil {
		t.Fatalf("apply migration 14 upgrade: %v", err)
	}
	var gotInstallationID, manifestDigest, survivingProviderID string
	var manifestGeneration, runtimeGeneration int64
	var runtimeRevisionID, runtimeDigest, definitionSetDigest *string
	if err := pool.QueryRow(ctx, `
		SELECT installation_id::text, embedding_manifest_generation, embedding_manifest_digest,
			runtime_configuration_activation_generation, runtime_configuration_revision_id::text,
			runtime_configuration_digest, runtime_configuration_definition_set_digest
		FROM carlina.installation WHERE singleton`).Scan(
		&gotInstallationID, &manifestGeneration, &manifestDigest, &runtimeGeneration,
		&runtimeRevisionID, &runtimeDigest, &definitionSetDigest); err != nil {
		t.Fatal(err)
	}
	if gotInstallationID != installationID || manifestGeneration != 7 || manifestDigest != strings.Repeat("b", 64) ||
		runtimeGeneration != 0 || runtimeRevisionID != nil || runtimeDigest != nil || definitionSetDigest != nil {
		t.Fatalf("installation after migration 14 = id=%q manifest=(%d,%q) runtime=(%d,%v,%v,%v)",
			gotInstallationID, manifestGeneration, manifestDigest, runtimeGeneration,
			runtimeRevisionID, runtimeDigest, definitionSetDigest)
	}
	if err := pool.QueryRow(ctx, `
		SELECT provider_id::text FROM carlina.embedding_provider_profiles
		WHERE provider_key = 'migration14-upgrade-openclip'`).Scan(&survivingProviderID); err != nil || survivingProviderID != providerID {
		t.Fatalf("provider after migration 14 = %q, %v; want %q", survivingProviderID, err, providerID)
	}
}

func TestMigration15UpgradesPopulatedMigration14Database(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 14); err != nil {
		t.Fatalf("apply migrations through 14: %v", err)
	}

	legacy := insertMigration15LegacyEnvelopeRows(t, ctx, pool)
	if err := applyMigrationsThrough(ctx, pool, 15); err != nil {
		t.Fatalf("apply migration 15 upgrade: %v", err)
	}
	upgrade := inspectMigrationsThrough(t, ctx, pool, 15)
	if upgrade.CurrentVersion != 15 || len(upgrade.Pending) != 0 {
		t.Fatalf("migration 15 upgrade = %+v, want migration 15 committed", upgrade)
	}

	var activeKeyID *string
	var keyGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT credential_active_key_id, credential_key_generation
		FROM carlina.installation WHERE singleton`).Scan(&activeKeyID, &keyGeneration); err != nil {
		t.Fatal(err)
	}
	if activeKeyID == nil || *activeKeyID != legacy.keyID || keyGeneration != 1 {
		t.Fatalf("inferred authority = (%v, %d), want (%q, 1)", activeKeyID, keyGeneration, legacy.keyID)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = 'migration15-generation-two-key', credential_key_generation = 2
		WHERE singleton`)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, envelope_version, created_by
		) VALUES ($1::uuid, 2, 'migration15.secret', $2, repeat('j', 12)::bytea,
			repeat('j', 17)::bytea, 2, $3::uuid)`, legacy.runtimeSlotID, legacy.keyID, legacy.adminUserID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('j', 12)::bytea, repeat('j', 17)::bytea, 2)`,
		legacy.connectorID, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.nextcloud_login_flows (
			browser_secret_hash, expected_server_url, login_url, poll_url, key_id, nonce,
			poll_token_ciphertext, expires_at, envelope_version
		) VALUES (repeat('e', 64), 'https://migration15.example.test',
			'https://migration15.example.test/login-version', 'https://migration15.example.test/poll-version',
			$1, repeat('j', 12)::bytea, repeat('j', 17)::bytea, clock_timestamp() + interval '1 hour', 2)`, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups (
			server_url, login_name, secret_hash, reason, key_id, nonce, ciphertext, envelope_version
		) VALUES ('https://migration15.example.test', 'migration15-cleanup-version', repeat('e', 64),
			'migration15.cleanup', $1, repeat('j', 12)::bytea, repeat('j', 17)::bytea, 2)`, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")

	assertMigration15Envelope(t, ctx, pool, `
		SELECT key_id, encode(nonce, 'hex'), encode(ciphertext, 'hex'), envelope_version
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID, legacy.keyID, legacy.runtimeNonce, legacy.runtimeCiphertext)
	assertMigration15Envelope(t, ctx, pool, `
		SELECT key_id, encode(nonce, 'hex'), encode(ciphertext, 'hex'), envelope_version
		FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, legacy.activeCredentialID,
		legacy.keyID, legacy.connectorNonce, legacy.connectorCiphertext)
	assertMigration15Envelope(t, ctx, pool, `
		SELECT key_id, encode(nonce, 'hex'), encode(poll_token_ciphertext, 'hex'), envelope_version
		FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid`, legacy.pendingFlowID,
		legacy.keyID, legacy.flowNonce, legacy.flowCiphertext)
	assertMigration15Envelope(t, ctx, pool, `
		SELECT key_id, encode(nonce, 'hex'), encode(ciphertext, 'hex'), envelope_version
		FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID,
		legacy.keyID, legacy.cleanupNonce, legacy.cleanupCiphertext)

	for _, terminal := range []struct {
		name  string
		query string
		id    string
	}{
		{"revoked connector", `SELECT key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND envelope_version = 1 FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, legacy.revokedCredentialID},
		{"completed login flow", `SELECT key_id IS NULL AND nonce IS NULL AND poll_token_ciphertext IS NULL AND envelope_version = 1 FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid`, legacy.completedFlowID},
		{"deleted cleanup", `SELECT key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND envelope_version = 1 FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id = $1::uuid`, legacy.deletedCleanupID},
	} {
		var scrubbed bool
		if err := pool.QueryRow(ctx, terminal.query, terminal.id).Scan(&scrubbed); err != nil || !scrubbed {
			t.Fatalf("%s terminal scrub = %t, %v; want true", terminal.name, scrubbed, err)
		}
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'superseded', revoked_at = clock_timestamp()
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID); err != nil {
		t.Fatalf("supersede connector credential: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'active', revoked_at = NULL
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'active', revoked_at = NULL, key_id = $2, nonce = repeat('k', 12)::bytea,
			ciphertext = repeat('k', 17)::bytea, envelope_version = envelope_version + 1
		WHERE credential_id = $1::uuid`, legacy.revokedCredentialID, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	var retainedOldKeyCredentialID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', $2, repeat('q', 12)::bytea, repeat('q', 17)::bytea)
		RETURNING credential_id::text`, legacy.connectorID, legacy.keyID).Scan(&retainedOldKeyCredentialID); err != nil {
		t.Fatalf("insert retained old-key active connector: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET last_used_at = clock_timestamp()
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID); err != nil {
		t.Fatalf("unrelated connector update: %v", err)
	}
	var unchangedVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, legacy.activeCredentialID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 1 {
		t.Fatalf("unrelated connector update version = %d, %v; want 1", unchangedVersion, err)
	}

	_, err = pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET key_id = 'migration15-stale-key', nonce = repeat('s', 12)::bytea,
			ciphertext = repeat('s', 17)::bytea, envelope_version = envelope_version + 1
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID)
	assertMigration15PostgresCode(t, err, "55000")

	_, err = pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET key_id = 'migration15-stale-key', nonce = repeat('s', 12)::bytea,
			ciphertext = repeat('s', 17)::bytea, envelope_version = envelope_version + 1
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID)
	assertMigration15PostgresCode(t, err, "55000")

	_, err = pool.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'completed', completed_at = clock_timestamp(), key_id = NULL,
			poll_token_ciphertext = NULL, envelope_version = envelope_version + 1
		WHERE flow_id = $1::uuid`, legacy.pendingFlowID)
	assertMigration15PostgresCode(t, err, "23514")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET state = 'pending', completed_at = NULL, key_id = $2, nonce = repeat('m', 12)::bytea,
			ciphertext = repeat('m', 17)::bytea, envelope_version = envelope_version + 1
		WHERE cleanup_id = $1::uuid`, legacy.deletedCleanupID, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")

	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.credential_key_attestations (
			installation_id, key_generation, active_key_id, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 1, $2, $2, repeat('a', 12)::bytea, repeat('a', 17)::bytea)`, legacy.installationID, legacy.keyID); err != nil {
		t.Fatalf("insert generation attestation: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET active_key_id = 'migration15-other-key'
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET key_id = 'migration15-stale-key', nonce = repeat('b', 12)::bytea,
			ciphertext = repeat('b', 17)::bytea, envelope_version = envelope_version + 1
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET nonce = repeat('b', 12)::bytea, ciphertext = repeat('b', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID); err != nil {
		t.Fatalf("rewrap generation attestation: %v", err)
	}

	const generationTwoKeyID = "migration15-generation-two-key"
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 2
		WHERE singleton`, generationTwoKeyID); err != nil {
		t.Fatalf("rotate authority to generation two: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.credential_key_attestations (
			installation_id, key_generation, active_key_id, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 2, $2, $2, repeat('c', 12)::bytea, repeat('c', 17)::bytea)`,
		legacy.installationID, generationTwoKeyID); err != nil {
		t.Fatalf("insert generation-two attestation: %v", err)
	}

	var queuedRewrapJobID, nonAdminUserID, disabledAdminUserID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind)
		VALUES ('credential', 'credential.rewrap')
		RETURNING job_id::text`).Scan(&queuedRewrapJobID); err != nil {
		t.Fatalf("insert queued rewrap job: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ('migration15-nonadmin', 'Migration 15 non-admin')
		RETURNING user_id::text`).Scan(&nonAdminUserID); err != nil {
		t.Fatalf("insert non-admin: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role, disabled_at)
		VALUES ('migration15-disabled-admin', 'Migration 15 disabled admin', 'disabled', 'admin', clock_timestamp())
		RETURNING user_id::text`).Scan(&disabledAdminUserID); err != nil {
		t.Fatalf("insert disabled admin: %v", err)
	}
	retire := func(jobID string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO carlina.credential_retired_keys (
				retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
				restore_proof_digest, retired_by_user_id
			) VALUES ($1, $2::uuid, 2, $3::uuid, repeat('d', 64), $4::uuid)`,
			legacy.keyID, legacy.installationID, jobID, legacy.adminUserID)
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ($1, $2::uuid, 2, $3::uuid, repeat('d', 64), $4::uuid)`,
		legacy.keyID,
		legacy.installationID, queuedRewrapJobID, legacy.adminUserID)
	assertMigration15PostgresCode(t, err, "55000")

	for _, invalid := range []struct {
		name       string
		sourceKey  string
		targetKey  string
		generation int64
		schema     int64
	}{
		{"wrong schema", legacy.keyID, generationTwoKeyID, 2, 2},
		{"wrong source", "migration15-not-the-retired-key", generationTwoKeyID, 2, 1},
		{"wrong target", legacy.keyID, "migration15-wrong-target", 2, 1},
		{"wrong generation", legacy.keyID, generationTwoKeyID, 3, 1},
	} {
		jobID := insertMigration15SucceededRewrapJob(t, ctx, pool, invalid.sourceKey, invalid.targetKey, invalid.generation, invalid.schema)
		_, err = pool.Exec(ctx, `
			INSERT INTO carlina.credential_retired_keys (
				retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
				restore_proof_digest, retired_by_user_id
			) VALUES ($1, $2::uuid, 2, $3::uuid, repeat('d', 64), $4::uuid)`,
			legacy.keyID, legacy.installationID, jobID, legacy.adminUserID)
		assertMigration15PostgresCode(t, err, "55000")
	}
	for _, invalid := range []struct {
		name   string
		result any
	}{
		{"missing completion result", nil},
		{"malformed completion result", `[]`},
		{"extra completion result field", `{"schema_version":1,"target_key_generation":2,"extra":true}`},
		{"wrong completion result target generation", `{"schema_version":1,"target_key_generation":3}`},
	} {
		jobID := insertMigration15SucceededRewrapJobWithResult(t, ctx, pool,
			legacy.keyID, generationTwoKeyID, 2, 1, invalid.result)
		assertMigration15PostgresCode(t, retire(jobID), "55000")
	}

	nonAdminJobID := insertMigration15SucceededRewrapJob(t, ctx, pool,
		legacy.keyID, generationTwoKeyID, 2, 1)
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ($1, $2::uuid, 2, $3::uuid, repeat('d', 64), $4::uuid)`,
		legacy.keyID,
		legacy.installationID, nonAdminJobID, nonAdminUserID)
	assertMigration15PostgresCode(t, err, "55000")
	disabledAdminJobID := insertMigration15SucceededRewrapJob(t, ctx, pool,
		legacy.keyID, generationTwoKeyID, 2, 1)
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ($1, $2::uuid, 2, $3::uuid, repeat('d', 64), $4::uuid)`,
		legacy.keyID,
		legacy.installationID, disabledAdminJobID, disabledAdminUserID)
	assertMigration15PostgresCode(t, err, "55000")

	spareKeyRewrapJobID := insertMigration15SucceededRewrapJob(t, ctx, pool,
		"migration15-spare-key", generationTwoKeyID, 2, 1)
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ('migration15-spare-key', $1::uuid, 2, $2::uuid, repeat('d', 64), $3::uuid)`,
		legacy.installationID, spareKeyRewrapJobID, legacy.adminUserID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = 'migration15-generation-three-key', credential_key_generation = 3
		WHERE singleton`)
	assertMigration15PostgresCode(t, err, "55000")

	rewrapJobID := insertMigration15SucceededRewrapJob(t, ctx, pool,
		legacy.keyID, generationTwoKeyID, 2, 1)
	assertMigration15SourceKeyEnvelopeCounts(t, ctx, pool, legacy.keyID, migration15SourceKeyEnvelopeCounts{
		runtimeMaterials: 1, connectorCredentials: 2, loginFlows: 1, cleanups: 1, attestations: 1,
	})
	assertMigration15PostgresCode(t, retire(rewrapJobID), "55000")
	assertMigration15RetirementRejectsEachSourceKeyClass(t, ctx, pool, legacy, retainedOldKeyCredentialID,
		generationTwoKeyID, 2, rewrapJobID)
	assertMigration15SourceKeyEnvelopeCounts(t, ctx, pool, legacy.keyID, migration15SourceKeyEnvelopeCounts{
		runtimeMaterials: 1, connectorCredentials: 2, loginFlows: 1, cleanups: 1, attestations: 1,
	})

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET last_used_at = clock_timestamp()
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID); err != nil {
		t.Fatalf("update retained old-key connector after rotation: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, legacy.activeCredentialID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 1 {
		t.Fatalf("old-key connector metadata version = %d, %v; want 1", unchangedVersion, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET key_id = $2, nonce = repeat('u', 12)::bytea, ciphertext = repeat('u', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID, generationTwoKeyID); err != nil {
		t.Fatalf("rewrap original superseded connector with current generation-two key: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'superseded', revoked_at = clock_timestamp()
		WHERE credential_id = $1::uuid`, retainedOldKeyCredentialID); err != nil {
		t.Fatalf("supersede retained old-key connector after rotation: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, retainedOldKeyCredentialID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 1 {
		t.Fatalf("old-key connector state-only version = %d, %v; want 1", unchangedVersion, err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET nonce = repeat('u', 12)::bytea, ciphertext = repeat('u', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE credential_id = $1::uuid`, retainedOldKeyCredentialID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET key_id = $2, nonce = repeat('u', 12)::bytea, ciphertext = repeat('u', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE credential_id = $1::uuid`, retainedOldKeyCredentialID, generationTwoKeyID); err != nil {
		t.Fatalf("rewrap connector with current generation-two key: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.connector_credentials WHERE credential_id = $1::uuid`, retainedOldKeyCredentialID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 2 {
		t.Fatalf("rewrapped connector version = %d, %v; want 2", unchangedVersion, err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', $2, repeat('v', 12)::bytea, repeat('v', 17)::bytea)`,
		legacy.connectorID, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', $2, repeat('v', 12)::bytea, repeat('v', 17)::bytea)`,
		legacy.connectorID, generationTwoKeyID); err != nil {
		t.Fatalf("insert connector with current generation-two key: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET attempt_count = attempt_count + 1
		WHERE flow_id = $1::uuid`, legacy.pendingFlowID); err != nil {
		t.Fatalf("update retained old-key login flow after rotation: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid`, legacy.pendingFlowID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 1 {
		t.Fatalf("old-key login-flow metadata version = %d, %v; want 1", unchangedVersion, err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET nonce = repeat('l', 12)::bytea, poll_token_ciphertext = repeat('l', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE flow_id = $1::uuid`, legacy.pendingFlowID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'completed', completed_at = clock_timestamp(), key_id = NULL, nonce = NULL,
			poll_token_ciphertext = NULL, envelope_version = envelope_version + 1
		WHERE flow_id = $1::uuid`, legacy.pendingFlowID); err != nil {
		t.Fatalf("complete and clear old-key login-flow envelope after rotation: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'pending', completed_at = NULL, key_id = $2, nonce = repeat('l', 12)::bytea,
			poll_token_ciphertext = repeat('l', 17)::bytea, envelope_version = envelope_version + 1
		WHERE flow_id = $1::uuid`, legacy.pendingFlowID, generationTwoKeyID)
	assertMigration15PostgresCode(t, err, "55000")

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET attempt_count = attempt_count + 1, next_attempt_at = clock_timestamp() + interval '1 minute'
		WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID); err != nil {
		t.Fatalf("update retained old-key cleanup after rotation: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID).
		Scan(&unchangedVersion); err != nil || unchangedVersion != 1 {
		t.Fatalf("old-key cleanup metadata version = %d, %v; want 1", unchangedVersion, err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET nonce = repeat('m', 12)::bytea, ciphertext = repeat('m', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET state = 'deleted', completed_at = clock_timestamp(), key_id = NULL, nonce = NULL,
			ciphertext = NULL, envelope_version = envelope_version + 1
		WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID); err != nil {
		t.Fatalf("delete and clear old-key cleanup envelope after rotation: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET envelope_version = envelope_version
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID); err != nil {
		t.Fatalf("no-op retained old-key runtime envelope after rotation: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET nonce = repeat('s', 12)::bytea, ciphertext = repeat('s', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET key_id = $2, nonce = repeat('s', 12)::bytea, ciphertext = repeat('s', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID, generationTwoKeyID); err != nil {
		t.Fatalf("rewrap runtime secret material with current generation-two key: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET envelope_version = envelope_version
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID); err != nil {
		t.Fatalf("no-op retained old-key attestation after rotation: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET nonce = repeat('b', 12)::bytea, ciphertext = repeat('b', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.credential_key_attestations
		SET key_id = $2, nonce = repeat('b', 12)::bytea, ciphertext = repeat('b', 17)::bytea,
			envelope_version = envelope_version + 1
		WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID, generationTwoKeyID); err != nil {
		t.Fatalf("rewrap generation-one attestation with current generation-two key: %v", err)
	}

	assertMigration15SourceKeyEnvelopeCounts(t, ctx, pool, legacy.keyID, migration15SourceKeyEnvelopeCounts{})
	if err := retire(rewrapJobID); err != nil {
		t.Fatalf("retire key after exact completed rewrap and clearing source envelopes: %v", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.credential_retired_keys
		SET restore_proof_digest = repeat('e', 64)
		WHERE retired_key_id = $1`, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		DELETE FROM carlina.credential_retired_keys WHERE retired_key_id = $1`, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")

	_, err = pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 3
		WHERE singleton`, legacy.keyID)
	assertMigration15PostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = 'migration15-generation-three-key', credential_key_generation = 3
		WHERE singleton`); err != nil {
		t.Fatalf("rotate authority to generation three after retirement: %v", err)
	}
}

func TestMigration30UpgradesPendingMigration29PolicyWithoutChangingItsScope(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 29); err != nil {
		t.Fatalf("apply migrations through 29: %v", err)
	}

	var userID, sessionID, storeID, libraryID, policyID, runID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ('migration30-owner', 'Migration 30 owner')
		RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, repeat('a', 64), repeat('b', 64), 1,
			'migration 30 upgrade', clock_timestamp() + interval '5 minutes',
			clock_timestamp() + interval '10 minutes')
		RETURNING session_id::text`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ('migration30.original', 'local') RETURNING store_id::text`).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.libraries (library_key, name, original_store_id)
		VALUES ('migration30', 'Migration 30', $1::uuid) RETURNING library_id::text`, storeID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.capture_timezone_policy_revisions (
			library_id, generation, canonical_zone, tzdata_version, resolver_version,
			created_by_user_id, created_by_session_id, request_id
		) VALUES ($1::uuid, 1, 'UTC', '2026a', 'tzif-v1', $2::uuid, $3::uuid,
			'migration30-upgrade')
		RETURNING policy_revision_id::text`, libraryID, userID, sessionID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.capture_timezone_reprocess_runs (
			library_id, policy_revision_id, state, cursor_revision_id
		) VALUES ($1::uuid, $2::uuid, 'queued', gen_random_uuid())
		RETURNING run_id::text`, libraryID, policyID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_policy_states (
			library_id, generation, pending_policy_revision_id, pending_run_id
		) VALUES ($1::uuid, 1, $2::uuid, $3::uuid)`, libraryID, policyID, runID); err != nil {
		t.Fatal(err)
	}

	pending := inspectMigrationsThrough(t, ctx, pool, 31).Pending
	if len(pending) != 2 || pending[0].Version != 30 || pending[1].Version != 31 {
		t.Fatalf("pending migrations = %+v, want 30 and 31", pending)
	}
	if err := applyMigrationsThrough(ctx, pool, 31); err != nil {
		t.Fatalf("ApplyMigrations(migration 30 upgrade) error = %v", err)
	}
	if upgrade := inspectMigrationsThrough(t, ctx, pool, 31); upgrade.CurrentVersion != 31 || len(upgrade.Pending) != 0 {
		t.Fatalf("migration 30/31 upgrade = %+v, want schema 31", upgrade)
	}
	var scope, cursorSource, cursorRule, pendingPolicyID, pendingRunID string
	if err := pool.QueryRow(ctx, `
		SELECT policy.interpretation_scope, run.cursor_source, run.cursor_rule_version,
			state.pending_policy_revision_id::text, state.pending_run_id::text
		FROM carlina.capture_timezone_policy_states AS state
		JOIN carlina.capture_timezone_policy_revisions AS policy
		  ON policy.policy_revision_id = state.pending_policy_revision_id
		JOIN carlina.capture_timezone_reprocess_runs AS run
		  ON run.run_id = state.pending_run_id
		WHERE state.library_id = $1::uuid`, libraryID).Scan(
		&scope, &cursorSource, &cursorRule, &pendingPolicyID, &pendingRunID,
	); err != nil {
		t.Fatal(err)
	}
	if scope != "exif-only-v1" || cursorSource != "exif" || cursorRule != "exif-original-v1" ||
		pendingPolicyID != policyID || pendingRunID != runID {
		t.Fatalf("upgraded pending authority = scope=%q cursor=(%q,%q) policy=%q run=%q",
			scope, cursorSource, cursorRule, pendingPolicyID, pendingRunID)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_policy_revisions (
			library_id, generation, canonical_zone, tzdata_version, resolver_version,
			created_by_user_id, created_by_session_id, request_id
		) VALUES ($1::uuid, 2, 'UTC', '2026a', 'tzif-v1', $2::uuid, $3::uuid,
			'migration30-missing-scope')`, libraryID, userID, sessionID); err == nil {
		t.Fatal("post-migration policy insert without interpretation_scope succeeded")
	}
}

func TestMigration15RejectsRefreshTokenUpgrade(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 14); err != nil {
		t.Fatalf("apply migrations through 14: %v", err)
	}

	var userID, connectorID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ('migration15-refresh-admin', 'Migration 15 refresh failure admin')
		RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://migration15.example.test',
			'migration15-refresh-subject', 'migration15-refresh-login')
		RETURNING connector_account_id::text`, userID).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'refresh_token', 'migration15-legacy-key',
			repeat('r', 12)::bytea, repeat('r', 17)::bytea)`, connectorID); err != nil {
		t.Fatal(err)
	}

	err = applyMigrationsThrough(ctx, pool, 15)
	var postgresError *pgconn.PgError
	if failedMigration(err) != 15 || !errors.As(err, &postgresError) || postgresError.Code != "55000" || !strings.Contains(postgresError.Message, "cannot upgrade connector refresh_token credentials") {
		t.Fatalf("ApplyMigrations(refresh-token upgrade) error = %v, want explicit safe rejection", err)
	}
	plan := inspectMigrationsThrough(t, ctx, pool, 15)
	if plan.CurrentVersion != 14 || plan.LatestVersion != 15 || len(plan.Pending) != 1 || plan.Pending[0].Version != 15 {
		t.Fatalf("schema after rejected migration = %+v; want migration 15 pending", plan)
	}
	var attestationTable *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('carlina.credential_key_attestations')::text`).Scan(&attestationTable); err != nil || attestationTable != nil {
		t.Fatalf("attestation table after rejected migration = %v, %v; want absent", attestationTable, err)
	}
}

func TestMigration15RejectsMixedRetainedKeyUpgrade(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 14); err != nil {
		t.Fatalf("apply migrations through 14: %v", err)
	}
	legacy := insertMigration15LegacyEnvelopeRows(t, ctx, pool)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET key_id = 'migration15-second-retained-key', nonce = repeat('z', 12)::bytea,
			ciphertext = repeat('z', 17)::bytea
		WHERE credential_id = $1::uuid`, legacy.activeCredentialID); err != nil {
		t.Fatalf("introduce second retained legacy key: %v", err)
	}

	err = applyMigrationsThrough(ctx, pool, 15)
	var postgresError *pgconn.PgError
	if failedMigration(err) != 15 || !errors.As(err, &postgresError) || postgresError.Code != "55000" || !strings.Contains(postgresError.Message, "cannot infer credential key authority") {
		t.Fatalf("ApplyMigrations(mixed retained keys) error = %v, want explicit authority-inference rejection", err)
	}
	plan := inspectMigrationsThrough(t, ctx, pool, 15)
	if plan.CurrentVersion != 14 || plan.LatestVersion != 15 || len(plan.Pending) != 1 || plan.Pending[0].Version != 15 {
		t.Fatalf("schema after rejected mixed-key migration = %+v; want migration 15 pending", plan)
	}
	var authorityColumn *string
	if err := pool.QueryRow(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'carlina' AND table_name = 'installation'
			AND column_name = 'credential_active_key_id'`).Scan(&authorityColumn); err == nil || authorityColumn != nil {
		t.Fatalf("authority column after rejected mixed-key migration = %v, %v; want absent", authorityColumn, err)
	}
}

type migration15LegacyEnvelopeRows struct {
	installationID      string
	adminUserID         string
	keyID               string
	runtimeSlotID       string
	runtimeNonce        string
	runtimeCiphertext   string
	activeCredentialID  string
	revokedCredentialID string
	connectorID         string
	connectorNonce      string
	connectorCiphertext string
	pendingFlowID       string
	completedFlowID     string
	flowNonce           string
	flowCiphertext      string
	pendingCleanupID    string
	deletedCleanupID    string
	cleanupNonce        string
	cleanupCiphertext   string
}

type migration15SourceKeyEnvelopeCounts struct {
	runtimeMaterials     int64
	connectorCredentials int64
	loginFlows           int64
	cleanups             int64
	attestations         int64
}

func insertMigration15FreshConnector(t *testing.T, ctx context.Context, tx pgx.Tx, suffix string) string {
	t.Helper()
	var userID, connectorID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Migration 15 fresh authority test')
		RETURNING user_id::text`, "migration15fresh"+suffix).Scan(&userID); err != nil {
		t.Fatalf("insert fresh authority test user: %v", err)
	}
	const canonicalOrigin = "https://migration15-fresh.example.test"
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, canonicalOrigin)
	if err != nil {
		t.Fatalf("ensure fresh authority test origin pin: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, origin_revision_id, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', $2, $3::uuid, $4, $4)
		RETURNING connector_account_id::text`, userID, canonicalOrigin, originRevisionID, "migration15-fresh-"+suffix).Scan(&connectorID); err != nil {
		t.Fatalf("insert fresh authority test connector: %v", err)
	}
	return connectorID
}

func insertMigration15SucceededRewrapJob(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	sourceKeyID string,
	targetKeyID string,
	targetGeneration int64,
	schemaVersion int64,
) string {
	return insertMigration15SucceededRewrapJobWithResult(t, ctx, pool,
		sourceKeyID, targetKeyID, targetGeneration, schemaVersion,
		fmt.Sprintf(`{"schema_version":1,"target_key_generation":%d}`, targetGeneration))
}

func insertMigration15SucceededRewrapJobWithResult(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	sourceKeyID string,
	targetKeyID string,
	targetGeneration int64,
	schemaVersion int64,
	result any,
) string {
	t.Helper()
	var jobID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, state, result, finished_at)
		VALUES (
			'credential',
			'credential.rewrap',
			jsonb_build_object(
				'schema_version', $1::bigint,
				'source_key_id', $2::text,
				'target_key_id', $3::text,
				'target_key_generation', $4::bigint
			),
			'succeeded',
			$5::jsonb,
			clock_timestamp()
		)
		RETURNING job_id::text`, schemaVersion, sourceKeyID, targetKeyID, targetGeneration, result).Scan(&jobID); err != nil {
		t.Fatalf("insert succeeded credential rewrap job: %v", err)
	}
	return jobID
}

func insertMigration15LegacyEnvelopeRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) migration15LegacyEnvelopeRows {
	t.Helper()
	legacy := migration15LegacyEnvelopeRows{
		keyID:               "migration15-legacy-key",
		runtimeNonce:        strings.Repeat("72", 12),
		runtimeCiphertext:   strings.Repeat("74", 17),
		connectorNonce:      strings.Repeat("63", 12),
		connectorCiphertext: strings.Repeat("64", 17),
		flowNonce:           strings.Repeat("66", 12),
		flowCiphertext:      strings.Repeat("67", 17),
		cleanupNonce:        strings.Repeat("68", 12),
		cleanupCiphertext:   strings.Repeat("69", 17),
	}
	if err := pool.QueryRow(ctx, `SELECT installation_id::text FROM carlina.installation WHERE singleton`).Scan(&legacy.installationID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ('migration15-admin', 'Migration 15 upgrade admin', 'admin')
		RETURNING user_id::text`).Scan(&legacy.adminUserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ('migration15.secret', 'migration15.secret', 'api_key', $1::uuid)
		RETURNING secret_slot_id::text`, legacy.adminUserID).Scan(&legacy.runtimeSlotID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, created_by
		) VALUES ($1::uuid, 1, 'migration15.secret', $2, repeat('r', 12)::bytea,
			repeat('t', 17)::bytea, $3::uuid)`, legacy.runtimeSlotID, legacy.keyID, legacy.adminUserID); err != nil {
		t.Fatal(err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://migration15.example.test',
			'migration15-subject', 'migration15-login')
		RETURNING connector_account_id::text`, legacy.adminUserID).Scan(&legacy.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', $2, repeat('c', 12)::bytea, repeat('d', 17)::bytea)
		RETURNING credential_id::text`, legacy.connectorID, legacy.keyID).Scan(&legacy.activeCredentialID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, state, revoked_at
		) VALUES ($1::uuid, 'app_password', 'migration15-terminal-connector-key', repeat('v', 12)::bytea, repeat('w', 17)::bytea,
			'revoked', clock_timestamp())
		RETURNING credential_id::text`, legacy.connectorID).Scan(&legacy.revokedCredentialID); err != nil {
		t.Fatal(err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_login_flows (
			browser_secret_hash, expected_server_url, login_url, poll_url, key_id, nonce,
			poll_token_ciphertext, expires_at
		) VALUES (repeat('a', 64), 'https://migration15.example.test',
			'https://migration15.example.test/login', 'https://migration15.example.test/poll',
			$1, repeat('f', 12)::bytea, repeat('g', 17)::bytea, clock_timestamp() + interval '1 hour')
		RETURNING flow_id::text`, legacy.keyID).Scan(&legacy.pendingFlowID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_login_flows (
			browser_secret_hash, expected_server_url, login_url, poll_url, key_id, nonce,
			poll_token_ciphertext, state, completed_at, expires_at
		) VALUES (repeat('b', 64), 'https://migration15.example.test',
			'https://migration15.example.test/login-complete', 'https://migration15.example.test/poll-complete',
			'migration15-terminal-flow-key', repeat('h', 12)::bytea, NULL, 'completed', clock_timestamp(), clock_timestamp() + interval '1 hour')
		RETURNING flow_id::text`).Scan(&legacy.completedFlowID); err != nil {
		t.Fatal(err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups (
			server_url, login_name, secret_hash, reason, key_id, nonce, ciphertext
		) VALUES ('https://migration15.example.test', 'migration15-cleanup', repeat('c', 64),
			'migration15.cleanup', $1, repeat('h', 12)::bytea, repeat('i', 17)::bytea)
		RETURNING cleanup_id::text`, legacy.keyID).Scan(&legacy.pendingCleanupID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups (
			server_url, login_name, secret_hash, reason, key_id, state, completed_at
		) VALUES ('https://migration15.example.test', 'migration15-cleanup-deleted', repeat('d', 64),
			'migration15.cleanup', 'migration15-terminal-cleanup-key', 'deleted', clock_timestamp())
		RETURNING cleanup_id::text`).Scan(&legacy.deletedCleanupID); err != nil {
		t.Fatal(err)
	}
	return legacy
}

type migration15RowQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func assertMigration15RetirementRejectsEachSourceKeyClass(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	legacy migration15LegacyEnvelopeRows,
	retainedOldKeyCredentialID string,
	activeKeyID string,
	targetGeneration int64,
	successfulRewrapJobID string,
) {
	t.Helper()
	rewrapRuntimeMaterial := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.runtime_secret_materials
			SET key_id = $2, nonce = repeat('r', 12)::bytea, ciphertext = repeat('r', 17)::bytea,
				envelope_version = envelope_version + 1
			WHERE secret_slot_id = $1::uuid AND material_version = 1`, legacy.runtimeSlotID, activeKeyID)
		return err
	}
	rewrapConnectorCredentials := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.connector_credentials
			SET key_id = $3, nonce = repeat('c', 12)::bytea, ciphertext = repeat('c', 17)::bytea,
				envelope_version = envelope_version + 1
			WHERE credential_id IN ($1::uuid, $2::uuid)`,
			legacy.activeCredentialID, retainedOldKeyCredentialID, activeKeyID)
		return err
	}
	clearPendingLoginFlow := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.nextcloud_login_flows
			SET state = 'completed', completed_at = clock_timestamp(), key_id = NULL, nonce = NULL,
				poll_token_ciphertext = NULL, envelope_version = envelope_version + 1
			WHERE flow_id = $1::uuid`, legacy.pendingFlowID)
		return err
	}
	clearPendingCleanup := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.nextcloud_credential_cleanups
			SET state = 'deleted', completed_at = clock_timestamp(), key_id = NULL, nonce = NULL,
				ciphertext = NULL, envelope_version = envelope_version + 1
			WHERE cleanup_id = $1::uuid`, legacy.pendingCleanupID)
		return err
	}
	rewrapAttestation := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.credential_key_attestations
			SET key_id = $2, nonce = repeat('a', 12)::bytea, ciphertext = repeat('a', 17)::bytea,
				envelope_version = envelope_version + 1
			WHERE installation_id = $1::uuid AND key_generation = 1`, legacy.installationID, activeKeyID)
		return err
	}
	tests := []struct {
		name     string
		want     migration15SourceKeyEnvelopeCounts
		clearers []func(context.Context, pgx.Tx) error
	}{
		{
			"runtime secret material",
			migration15SourceKeyEnvelopeCounts{runtimeMaterials: 1},
			[]func(context.Context, pgx.Tx) error{rewrapConnectorCredentials, clearPendingLoginFlow, clearPendingCleanup, rewrapAttestation},
		},
		{
			"active or superseded connector credential",
			migration15SourceKeyEnvelopeCounts{connectorCredentials: 2},
			[]func(context.Context, pgx.Tx) error{rewrapRuntimeMaterial, clearPendingLoginFlow, clearPendingCleanup, rewrapAttestation},
		},
		{
			"pending login flow",
			migration15SourceKeyEnvelopeCounts{loginFlows: 1},
			[]func(context.Context, pgx.Tx) error{rewrapRuntimeMaterial, rewrapConnectorCredentials, clearPendingCleanup, rewrapAttestation},
		},
		{
			"pending credential cleanup",
			migration15SourceKeyEnvelopeCounts{cleanups: 1},
			[]func(context.Context, pgx.Tx) error{rewrapRuntimeMaterial, rewrapConnectorCredentials, clearPendingLoginFlow, rewrapAttestation},
		},
		{
			"credential-key attestation",
			migration15SourceKeyEnvelopeCounts{attestations: 1},
			[]func(context.Context, pgx.Tx) error{rewrapRuntimeMaterial, rewrapConnectorCredentials, clearPendingLoginFlow, clearPendingCleanup},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin source-key class transaction: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			for _, clear := range test.clearers {
				if err := clear(ctx, tx); err != nil {
					t.Fatalf("clear other source-key class: %v", err)
				}
			}
			assertMigration15SourceKeyEnvelopeCounts(t, ctx, tx, legacy.keyID, test.want)
			_, err = tx.Exec(ctx, `
				INSERT INTO carlina.credential_retired_keys (
					retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
					restore_proof_digest, retired_by_user_id
				) VALUES ($1, $2::uuid, $3, $4::uuid, repeat('d', 64), $5::uuid)`,
				legacy.keyID, legacy.installationID, targetGeneration, successfulRewrapJobID, legacy.adminUserID)
			assertMigration15PostgresCode(t, err, "55000")
		})
	}
}

func assertMigration15SourceKeyEnvelopeCounts(
	t *testing.T,
	ctx context.Context,
	pool migration15RowQueryer,
	keyID string,
	want migration15SourceKeyEnvelopeCounts,
) {
	t.Helper()
	counts := []struct {
		name  string
		query string
		want  int64
	}{
		{
			"runtime secret materials",
			`SELECT count(*) FROM carlina.runtime_secret_materials WHERE key_id = $1`,
			want.runtimeMaterials,
		},
		{
			"active or superseded connector credentials",
			`SELECT count(*) FROM carlina.connector_credentials WHERE key_id = $1 AND state IN ('active', 'superseded')`,
			want.connectorCredentials,
		},
		{
			"pending login flows",
			`SELECT count(*) FROM carlina.nextcloud_login_flows WHERE key_id = $1 AND state = 'pending'`,
			want.loginFlows,
		},
		{
			"pending credential cleanups",
			`SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE key_id = $1 AND state = 'pending'`,
			want.cleanups,
		},
		{
			"credential-key attestations",
			`SELECT count(*) FROM carlina.credential_key_attestations WHERE key_id = $1`,
			want.attestations,
		},
	}
	for _, count := range counts {
		var got int64
		if err := pool.QueryRow(ctx, count.query, keyID).Scan(&got); err != nil {
			t.Fatalf("count source-key %s: %v", count.name, err)
		}
		if got != count.want {
			t.Fatalf("source-key %s count = %d, want %d", count.name, got, count.want)
		}
	}
}

func assertMigration15Envelope(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, id, wantKeyID, wantNonce, wantCiphertext string) {
	t.Helper()
	var keyID, nonce, ciphertext string
	var envelopeVersion int64
	if err := pool.QueryRow(ctx, query, id).Scan(&keyID, &nonce, &ciphertext, &envelopeVersion); err != nil {
		t.Fatal(err)
	}
	if keyID != wantKeyID || nonce != wantNonce || ciphertext != wantCiphertext || envelopeVersion != 1 {
		t.Fatalf("retained envelope = (%q, %q, %q, %d), want (%q, %q, %q, 1)",
			keyID, nonce, ciphertext, envelopeVersion, wantKeyID, wantNonce, wantCiphertext)
	}
}

func assertMigration15PostgresCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("database error = nil, want SQLSTATE %s", want)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != want {
		t.Fatalf("database error = %v, want SQLSTATE %s", err, want)
	}
}

func applyMigrationsThrough(ctx context.Context, pool *pgxpool.Pool, through int) error {
	if err := requireCoreCapabilities(ctx, pool); err != nil {
		return err
	}
	connection, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration-13 upgrade connection: %w", err)
	}
	defer connection.Release()
	if _, err := connection.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLock); err != nil {
		return fmt.Errorf("lock migration-13 upgrade: %w", err)
	}
	defer func() {
		_, _ = connection.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLock)
	}()
	if err := ensureMigrationLedger(ctx, connection); err != nil {
		return err
	}
	available, err := LoadMigrations()
	if err != nil {
		return err
	}
	if through < 1 || through > len(available) {
		return fmt.Errorf("invalid migration target %d", through)
	}
	applied, err := readAppliedMigrations(ctx, connection)
	if err != nil {
		return err
	}
	plan, err := PlanMigrations(available[:through], applied)
	if err != nil {
		return err
	}
	for _, migration := range plan.Pending {
		if _, err := applyMigration(ctx, connection, migration); err != nil {
			return &migrationApplyError{version: migration.Version, err: err}
		}
	}
	return nil
}

// Historical migration fixtures compare their ledger with the immutable prefix
// they exercise, rather than applying unrelated later contracts to legacy rows.
func inspectMigrationsThrough(t *testing.T, ctx context.Context, pool *pgxpool.Pool, through int) SchemaPlan {
	t.Helper()
	available, err := LoadMigrations()
	if err != nil || through < 1 || through > len(available) {
		t.Fatalf("load migration prefix %d: %v", through, err)
	}
	applied, err := readAppliedMigrations(ctx, pool)
	if err != nil {
		t.Fatalf("read historical migration ledger: %v", err)
	}
	plan, err := PlanMigrations(available[:through], applied)
	if err != nil {
		t.Fatalf("inspect historical migration prefix: %v", err)
	}
	return plan
}
