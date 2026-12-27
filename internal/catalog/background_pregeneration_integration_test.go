//go:build integration

package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBackgroundPregenerationSchema59Inventory(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, table := range []string{
		"library_background_pregeneration_profiles",
		"library_background_pregeneration_current",
		"library_background_pregeneration_jobs",
		"review_pregeneration_windows",
		"review_pregeneration_claims",
		"review_pregeneration_origins",
	} {
		var present bool
		if err = pool.QueryRow(ctx, `SELECT to_regclass('carlina.' || $1) IS NOT NULL`, table).Scan(&present); err != nil {
			t.Fatalf("inventory %s: %v", table, err)
		}
		if !present {
			t.Fatalf("schema 59 table %s is missing", table)
		}
	}
	var scheduleBudgetPresent bool
	if err = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema='carlina' AND table_name='library_background_pregeneration_profiles' AND column_name='max_schedule_per_pass')`).Scan(&scheduleBudgetPresent); err != nil {
		t.Fatal(err)
	}
	if !scheduleBudgetPresent {
		t.Fatal("schema 59 max_schedule_per_pass column is missing")
	}
	var screenAllowed bool
	if err = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='carlina.library_background_pregeneration_profiles'::regclass AND pg_get_constraintdef(oid) LIKE '%screen%')`).Scan(&screenAllowed); err != nil {
		t.Fatal(err)
	}
	if screenAllowed {
		t.Fatal("background profile constraint admits screen")
	}
}
