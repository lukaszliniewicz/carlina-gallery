//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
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

	firstRun, err := ApplyMigrationsWithPhases(ctx, pool, nil)
	if err != nil {
		t.Fatalf("ApplyMigrationsWithPhases() error = %v", err)
	}
	if firstRun.CurrentVersion != latestVersion || len(firstRun.Applied) != expectedApplied {
		t.Fatalf("first run = %+v", firstRun)
	}
	secondRun, err := ApplyMigrationsWithPhases(ctx, pool, nil)
	if err != nil {
		t.Fatalf("second ApplyMigrationsWithPhases() error = %v", err)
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
	var keyCheck []byte
	if err := pool.QueryRow(ctx, `SELECT encryption_key_check FROM carlina.installation WHERE singleton`).Scan(&keyCheck); err != nil {
		t.Fatalf("query the check value of the encryption key: %v", err)
	}
	if keyCheck != nil {
		t.Fatal("a fresh database already belongs to an encryption key")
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
			result, err := ApplyMigrationsWithPhases(ctx, pool, nil)
			if err == nil && len(result.Applied) != 0 {
				err = fmt.Errorf("concurrent current-schema run applied migrations: %+v", result.Applied)
			}
			concurrentResults <- err
		}()
	}
	for range 2 {
		if err := <-concurrentResults; err != nil {
			t.Fatalf("concurrent ApplyMigrationsWithPhases() error = %v", err)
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

	if _, err := ApplyMigrationsWithPhases(ctx, pool, nil); err == nil {
		t.Fatal("ApplyMigrationsWithPhases() error = nil, want migration-46 collision")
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
	retry, err := ApplyMigrationsWithPhases(ctx, pool, nil)
	if err != nil {
		t.Fatalf("ApplyMigrationsWithPhases() retry error = %v", err)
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
		t.Fatalf("ApplyMigrationsWithPhases(migration 30 upgrade) error = %v", err)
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
		t.Fatalf("ApplyMigrationsWithPhases(refresh-token upgrade) error = %v, want explicit safe rejection", err)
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
