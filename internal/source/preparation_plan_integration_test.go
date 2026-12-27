//go:build integration

package source

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Exercise the production statement with generic parameter estimates, as seen
// before statistics catch up to a newly completed dense scan. Bound actual work
// rather than requiring a particular index or join chosen by PostgreSQL.
func assertPreparationFrontierGenericPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	scanID, bindingID, policyID string,
) {
	t.Helper()
	for _, id := range []string{scanID, bindingID, policyID} {
		if !uuidPattern.MatchString(id) {
			t.Fatal("invalid synthetic preparation identity")
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Conn().Deallocate(cleanupCtx, "preparation_frontier_regression")
		_ = tx.Rollback(cleanupCtx)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Conn().Prepare(ctx, "preparation_frontier_regression", preparationFrontierCountSQL); err != nil {
		t.Fatal(err)
	}
	var eligible int64
	if err := tx.QueryRow(ctx, "preparation_frontier_regression", scanID, bindingID, policyID).
		Scan(&eligible); err != nil || eligible != 10000 {
		t.Fatalf("generic preparation frontier = %d, error=%v; want 10000", eligible, err)
	}
	// PostgreSQL EXECUTE cannot bind parameters. These fixture UUIDs have been
	// validated above; no caller-controlled text or credentials enter this SQL.
	statement := fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE preparation_frontier_regression('%s','%s','%s')",
		scanID, bindingID, policyID)
	var raw []byte
	if err := tx.QueryRow(ctx, statement).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan struct {
			NodeType   string `json:"Node Type"`
			SharedHits int64  `json:"Shared Hit Blocks"`
		} `json:"Plan"`
		ExecutionMS float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 ||
		plans[0].Plan.NodeType != "Aggregate" || plans[0].Plan.SharedHits <= 0 {
		t.Fatal("generic preparation frontier returned no measurement")
	}
	// The observed regression used 50,499,203 shared hits for 10,000 objects.
	// This ceiling allows 100 per object and avoids wall-clock runner flakiness.
	t.Logf("generic preparation frontier: eligible=%d shared_hits=%d execution_ms=%.3f",
		eligible, plans[0].Plan.SharedHits, plans[0].ExecutionMS)
	if plans[0].Plan.SharedHits > 1000000 {
		t.Fatal("generic preparation frontier exceeds bounded lookup work")
	}
	for _, ids := range [][3]string{
		{"00000000-0000-0000-0000-000000000000", bindingID, policyID},
		{scanID, "00000000-0000-0000-0000-000000000000", policyID},
		{scanID, bindingID, "00000000-0000-0000-0000-000000000000"},
	} {
		if err := tx.QueryRow(ctx, "preparation_frontier_regression", ids[0], ids[1], ids[2]).
			Scan(&eligible); err != nil || eligible != 0 {
			t.Fatalf("mismatched preparation frontier = %d, error=%v; want zero", eligible, err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET state='missing', missing_at=clock_timestamp()
		WHERE source_object_id = (SELECT source_object_id FROM carlina.source_objects
		WHERE source_binding_id=$1::uuid AND seen_scan_id=$2::uuid AND state='active' AND is_collection=false
		ORDER BY source_object_id LIMIT 1)`, bindingID, scanID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "preparation_frontier_regression", scanID, bindingID, policyID).
		Scan(&eligible); err != nil || eligible != 9999 {
		t.Fatalf("missing object preparation frontier = %d, error=%v; want 9999", eligible, err)
	}
}
