//go:build integration

package preferences

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestProjectionEpochRejectsDirectMutation makes the cursor fence executable:
// a timestamp-only update must never be able to mint an xid marker which a
// concurrent preference-head publication could mistake for a real epoch step.
func TestProjectionEpochRejectsDirectMutation(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	var userID, storeID, libraryID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "preference-epoch-"+suffix[:12], "Preference epoch").Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "preference-epoch-"+suffix[:12]).Scan(&storeID); err != nil {
		t.Fatalf("insert store: %v", err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "preference-epoch-"+suffix[:12], "Preference epoch", storeID, "", ""); insertErr != nil {
		t.Fatalf("insert library: %v", insertErr)
	}

	assertProjectionCommitFails(t, ctx, pool, `INSERT INTO carlina.catalog_preference_projection_user_states(library_id,user_id,generation) VALUES($1::uuid,$2::uuid,1)`, libraryID, userID)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.catalog_preference_projection_user_states(library_id,user_id) VALUES($1::uuid,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatalf("insert zero projection state: %v", err)
	}
	assertProjectionCommitFails(t, ctx, pool, `UPDATE carlina.catalog_preference_projection_user_states SET updated_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, userID)
	assertProjectionCommitFails(t, ctx, pool, `UPDATE carlina.catalog_preference_projection_user_states SET generation=generation+2 WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, userID)
	if _, err := pool.Exec(ctx, `UPDATE carlina.catalog_preference_projection_user_states SET generation=generation+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, userID); err != nil {
		t.Fatalf("advance projection state exactly once: %v", err)
	}
}

func assertProjectionCommitFails(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		t.Fatalf("direct projection mutation unexpectedly failed before deferred check: %v", err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatalf("direct projection mutation committed: %s", query)
	}
}
