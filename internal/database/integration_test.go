//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
	var keyCheck []byte
	if err := pool.QueryRow(ctx, `SELECT encryption_key_check FROM carlina.installation WHERE singleton`).Scan(&keyCheck); err != nil {
		t.Fatalf("query the check value of the encryption key: %v", err)
	}
	if keyCheck != nil {
		t.Fatal("a fresh database already belongs to an encryption key")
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

// A step that fails leaves nothing behind, says which one it was and nothing
// about the data, and can be tried again.
func TestAMigrationThatFails(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(t.Context(), `CREATE SCHEMA carlina; CREATE TABLE carlina.users (in_the_way text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrations(t.Context(), pool); failedMigration(err) != 1 || strings.Contains(err.Error(), "users") {
		t.Fatalf("migration %d failed: %v", failedMigration(err), err)
	}
	var applied, tables int
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM carlina.schema_migrations), count(*) FROM pg_tables WHERE schemaname = 'carlina'`).Scan(&applied, &tables); err != nil {
		t.Fatal(err)
	}
	if applied != 0 || tables != 2 {
		t.Errorf("%d steps and %d tables are left", applied, tables)
	}
	if _, err := pool.Exec(t.Context(), `DROP TABLE carlina.users`); err != nil {
		t.Fatal(err)
	}
	if run, err := ApplyMigrations(t.Context(), pool); err != nil || run.CurrentVersion != run.LatestVersion {
		t.Errorf("the second try: %+v, %v", run, err)
	}
}

// Version 0.10 has cut photos into pieces for a close look. Their files go a week after the
// update, and nothing else does.
func TestTheStepToPreviewsInFullSizeClearsTheOldPieces(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	if err := ensureMigrationLedger(t.Context(), connection); err != nil {
		t.Fatal(err)
	}
	steps, err := LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range steps[:3] {
		if _, err := applyMigration(t.Context(), connection, step); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := connection.Exec(t.Context(), `
		WITH store AS (
			INSERT INTO carlina.stores (backend_key, kind) VALUES ('photos', 'local') RETURNING store_id
		), library AS (
			INSERT INTO carlina.libraries (library_key, name, original_store_id) SELECT 'photos', 'Photos', store_id FROM store RETURNING library_id
		)
		INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
		SELECT library_id, store_id, purpose, replace(key, 'LIBRARY', library_id::text), repeat(digit, 64), 1, 'image/jpeg'
		FROM store, library, (VALUES
			('cache', 'libraries/LIBRARY/deep-zoom/one/g1/s1/0-0.jpg', 'a'), ('cache', 'libraries/LIBRARY/deep-zoom/one/g1/s1/1-0.jpg', 'b'),
			('cache', 'libraries/LIBRARY/copies/one', 'c'), ('original', 'libraries/LIBRARY/deep-zoom/one', 'd')) AS file (purpose, key, digit)`); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(t.Context(), `
		INSERT INTO carlina.jobs (queue, kind, payload) VALUES ('media', 'media.deep_zoom_pyramid', '{}'), ('media', 'media.preview', '{}')`); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	if _, err := ApplyMigrations(t.Context(), pool); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	var files, due, blobs, jobs int
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM carlina.preview_files_to_delete WHERE object_key LIKE '%/s1/%'),
			(SELECT count(*) FROM carlina.preview_files_to_delete WHERE delete_after < now() + interval '6 days'),
			(SELECT count(*) FROM carlina.blobs), (SELECT count(*) FROM carlina.jobs)`).Scan(&files, &due, &blobs, &jobs); err != nil {
		t.Fatal(err)
	}
	if files != 2 || due != 0 || blobs != 2 || jobs != 1 {
		t.Errorf("%d files to delete, %d of them soon, %d other files and %d jobs are left", files, due, blobs, jobs)
	}
}
