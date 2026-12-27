//go:build integration

package sourceconfig

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestExistingNextcloudSelectionAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		// The migration phase keeps the advisory lock and its transaction on one
		// pinned connection. Exercise that path with the smallest possible pool
		// so an accidental callback pool reacquisition deadlocks deterministically.
		MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const origin = "https://cloud.example.test"
	selected := false
	phase := database.MigrationPhase{Version: 16, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
		if !selected {
			if err := selectOrigin(phaseCtx, tx, origin); err != nil {
				return err
			}
			selected = true
		}
		return InitializeEmptyIfFreshTx(phaseCtx, tx)
	}}
	if _, err := database.ApplyMigrationsWithPhases(ctx, pool, []database.MigrationPhase{phase}); err != nil {
		t.Fatal(err)
	}
	first, err := ReadActive(ctx, pool)
	if err != nil || !first.Active || first.Generation < 1 || first.Origin != origin {
		t.Fatalf("first active snapshot = %#v, %v", first, err)
	}
	if _, err := database.ApplyMigrationsWithPhases(ctx, pool, []database.MigrationPhase{phase}); err != nil {
		t.Fatalf("rerun error = %v", err)
	}
	second, err := ReadActive(ctx, pool)
	if err != nil || second != first {
		t.Fatalf("rerun snapshot = %#v, %v, want %#v", second, err, first)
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

// selectOrigin writes a selection as schema 16 stored it, before origins had
// revisions of their own.
func selectOrigin(ctx context.Context, tx pgx.Tx, origin string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins (origin, ordinal) VALUES ($1, 1)`, origin); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		WITH revision AS (
			INSERT INTO carlina.nextcloud_runtime_revisions (origin) VALUES ($1) RETURNING revision_id, generation
		)
		UPDATE carlina.installation
		SET nextcloud_authority_initialized = true,
		    nextcloud_runtime_revision_id = revision.revision_id,
		    nextcloud_runtime_generation = revision.generation,
		    nextcloud_runtime_origin = $1
		FROM revision
		WHERE singleton AND NOT nextcloud_authority_initialized`, origin)
	return err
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
	if _, err := database.ApplyMigrationsWithPhases(ctx, pool, []database.MigrationPhase{{Version: 16, Apply: InitializeEmptyIfFreshTx}}); err != nil {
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
