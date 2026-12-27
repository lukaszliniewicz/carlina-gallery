//go:build integration

package database

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestOpenAppliesThePlannerProfilePostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var jit, joinLimit string
	if err := pool.QueryRow(ctx, `SELECT current_setting('jit'), current_setting('join_collapse_limit')`).Scan(&jit, &joinLimit); err != nil {
		t.Fatal(err)
	}
	if jit != "off" || joinLimit != "4" {
		t.Fatalf("jit = %s, join_collapse_limit = %s; want off and 4", jit, joinLimit)
	}
}
