//go:build integration

package sourceconfig

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestInitialNextcloudRuntimeAuthorityAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		// The setup phase keeps the advisory lock and its transaction on one
		// pinned connection. Exercise that path with the smallest possible pool
		// so an accidental callback pool reacquisition deadlocks deterministically.
		MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	origins := []string{"https://cloud.example.test"}
	if _, err := database.ApplyMigrationsWithPhase(ctx, pool, 16, func(phaseCtx context.Context, tx pgx.Tx) error {
		return SynchronizeInitialTx(phaseCtx, tx, origins)
	}); err != nil {
		t.Fatal(err)
	}
	first, err := ReadActive(ctx, pool)
	if err != nil || !first.Active || first.Generation < 1 || first.Origin != origins[0] {
		t.Fatalf("first active snapshot = %#v, %v", first, err)
	}
	if err := SynchronizeInitial(ctx, pool, origins); err != nil {
		t.Fatalf("exact rerun error = %v", err)
	}
	second, err := ReadActive(ctx, pool)
	if err != nil || second != first {
		t.Fatalf("rerun snapshot = %#v, %v, want %#v", second, err, first)
	}
	if err := SynchronizeInitial(ctx, pool, []string{"https://other.example.test"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched rerun error = %v", err)
	}
	var allowedCount, revisionCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.nextcloud_allowed_origins`).Scan(&allowedCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.nextcloud_runtime_revisions`).Scan(&revisionCount); err != nil {
		t.Fatal(err)
	}
	if allowedCount != 1 || revisionCount != 1 {
		t.Fatalf("authority rows = %d allowed / %d revisions", allowedCount, revisionCount)
	}
	for name, query := range map[string]string{
		"allowed origin update":   `UPDATE carlina.nextcloud_allowed_origins SET ordinal = 2 WHERE origin = 'https://cloud.example.test'`,
		"allowed origin delete":   `DELETE FROM carlina.nextcloud_allowed_origins WHERE origin = 'https://cloud.example.test'`,
		"runtime revision update": `UPDATE carlina.nextcloud_runtime_revisions SET created_at = clock_timestamp()`,
		"runtime revision delete": `DELETE FROM carlina.nextcloud_runtime_revisions`,
	} {
		if _, err := pool.Exec(ctx, query); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
	}
}

func TestInitializeEmptyIfFreshAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := database.ApplyMigrationsWithPhase(ctx, pool, 16, InitializeEmptyIfFreshTx); err != nil {
		t.Fatalf("phased empty migration: %v", err)
	}
	snapshot, err := ReadActive(ctx, pool)
	if err != nil || snapshot.Active || snapshot.Generation != 0 || snapshot.SelectionRevisionID != "" || snapshot.OriginRevisionID != "" || snapshot.Origin != "" {
		t.Fatalf("empty migrated snapshot = %#v, %v", snapshot, err)
	}
	// The public migrator must preserve that initialized-empty authority on an
	// exact rerun rather than treating it as an incomplete legacy bootstrap.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitializeEmptyIfFreshTx(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("exact empty replay: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
