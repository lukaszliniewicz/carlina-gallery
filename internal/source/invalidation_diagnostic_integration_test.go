//go:build integration

package source

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Temporary hosted-runner diagnosis: only aggregate settings and
// plan measurements leave the disposable fixture. Never log query text/values.
func diagnoseSourceInvalidation(t *testing.T, pool *pgxpool.Pool, grantID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	var settings string
	if err := pool.QueryRow(ctx, `SELECT string_agg(name || '=' || setting, ',' ORDER BY name) FROM pg_settings WHERE name IN ('jit','jit_above_cost','work_mem','default_statistics_target','shared_buffers','track_io_timing','server_version')`).Scan(&settings); err == nil {
		t.Logf("invalidation settings: %s", settings)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Log("invalidation diagnostic could not begin")
		return
	}
	defer func() {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rollbackCancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	var raw []byte
	err = tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) UPDATE carlina.source_objects
	 SET state='missing',missing_at=$2,updated_at=$2 WHERE source_grant_id=$1::uuid AND state='active'`, grantID, time.Now().UTC()).Scan(&raw)
	if err != nil {
		t.Logf("invalidation diagnostic exceeded budget or failed (deadline=%t)", ctx.Err() != nil)
		return
	}
	var plans []map[string]any
	if json.Unmarshal(raw, &plans) != nil || len(plans) != 1 {
		t.Log("invalidation diagnostic returned no plan")
		return
	}
	plan := plans[0]
	for _, key := range []string{"Planning Time", "Execution Time", "Triggers", "JIT"} {
		t.Logf("invalidation %s: %v", key, plan[key])
	}
	var visit func(map[string]any, int)
	visit = func(node map[string]any, depth int) {
		measurements := make(map[string]any)
		for _, key := range []string{"Node Type", "Actual Total Time", "Actual Rows", "Actual Loops", "Rows Removed by Filter", "Shared Hit Blocks", "Shared Read Blocks", "Temp Read Blocks", "Temp Written Blocks"} {
			if value, ok := node[key]; ok {
				measurements[key] = value
			}
		}
		t.Logf("invalidation node depth=%d: %v", depth, measurements)
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if next, ok := child.(map[string]any); ok {
				visit(next, depth+1)
			}
		}
	}
	if node, ok := plan["Plan"].(map[string]any); ok {
		visit(node, 0)
	}
}
