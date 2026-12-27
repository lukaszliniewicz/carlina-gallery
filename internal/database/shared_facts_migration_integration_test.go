//go:build integration

package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestMigration95RefusesPopulated94(t *testing.T) {
	dsn := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := Open(ctx, dsn, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 94); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// A historical run header is enough to refuse promotion. Replica mode models
	// the former unscoped row shape without inventing a current publication proof.
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_runs(library_id,space_id,derivative_policy_id,dimension,generation,created_by)
 VALUES(gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),128,1,gen_random_uuid()) RETURNING run_id::text`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = ApplyMigrations(ctx, pool)
	var postgres *pgconn.PgError
	if !errors.As(err, &postgres) || postgres.Code != "55000" || !strings.Contains(postgres.Message, "current-version rebuild") {
		t.Fatalf("migration95 refusal=%v", err)
	}
	if version, ok := MigrationApplyVersion(err); !ok || version != 95 {
		t.Fatalf("refusal version=%d known=%t", version, ok)
	}
	var factTable, runPreserved bool
	var version int64
	if err := pool.QueryRow(ctx, `SELECT to_regclass('carlina.embedding_facts') IS NOT NULL,EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE run_id=$1::uuid),(SELECT max(version) FROM carlina.schema_migrations)`, runID).Scan(&factTable, &runPreserved, &version); err != nil {
		t.Fatal(err)
	}
	if factTable || !runPreserved || version != 94 {
		t.Fatalf("partial migration: fact table=%t old run=%t ledger=%d", factTable, runPreserved, version)
	}
}
