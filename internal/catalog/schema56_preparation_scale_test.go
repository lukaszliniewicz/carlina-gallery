//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestDerivativePreparationFreezeQueryPlan140k is opt-in because the corpus
// is intentionally large and belongs in its own disposable database.  The
// query below is the shipped freeze frontier shape: current ready revisions,
// exact current source visibility, tuple cursor, deterministic keyset order,
// and LIMIT 250.  This gate rejects an accidental OFFSET, a sort that expands
// the whole relation, or a sequential frontier scan.
func TestDerivativePreparationFreezeQueryPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_SCHEMA56_SCALE") != "1" {
		t.Skip("CARLINA_SCHEMA56_SCALE=1 is required for the schema56 140k plan gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, MinConnections: 1, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	libraryID, userID := seedCaptureCorrectionScale(t, ctx, pool)
	if _, err := testsupport.EnsureSchema54Runtime(ctx, pool, "schema56-scale"); err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, libraryID, policyID); err != nil {
		t.Fatal(err)
	}
	var sessionID, csrf string
	if err := pool.QueryRow(ctx, `SELECT session_id::text,csrf_hash FROM carlina.sessions WHERE user_id=$1::uuid AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1`, userID).Scan(&sessionID, &csrf); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema56-scale-policy"}, derivativepolicy.ActivationInput{LibraryID: libraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema56-scale-policy"}); err != nil {
		t.Fatal(err)
	}
	// Use the exact parameterized production discovery SQL.  The scale gate
	// must not drift into testing a copied/older hydrated query: hydration and
	// source-authority revalidation happen only after this bounded raw page.
	frontier := derivativePreparationRawFrontierSQL
	upper := strings.ToUpper(frontier)
	if strings.Contains(upper, "OFFSET") {
		t.Fatal("schema56 freeze frontier contains OFFSET")
	}
	var raw []byte
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `PREPARE schema56_freeze_plan(uuid,timestamptz,uuid,timestamptz,uuid,bigint) AS `+frontier); err != nil {
		t.Fatal(err)
	}
	explain := fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE schema56_freeze_plan('%s'::uuid,NULL::timestamptz,NULL::uuid,NULL::timestamptz,NULL::uuid,250)", libraryID)
	if err := tx.QueryRow(ctx, explain).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode schema56 freeze plan: %v", err)
	}
	evidence := inspectSchema56FreezePlan(documents[0])
	t.Logf("schema56 140k freeze: execution_ms=%.3f planning_ms=%.3f index=%s frontier_rows=%.0f seq_frontier=%t sort=%t limit_rows=%.0f", evidence.executionMS, evidence.planningMS, evidence.frontierIndex, evidence.frontierRows, evidence.frontierSeqScan, evidence.sort, evidence.limitRows)
	if evidence.frontierSeqScan {
		t.Fatalf("schema56 freeze frontier fell back to sequential scan: %+v", evidence)
	}
	if evidence.frontierIndex == "" {
		t.Fatalf("schema56 freeze frontier did not expose its keyset index: %+v", evidence)
	}
	if evidence.sort {
		t.Fatalf("schema56 freeze frontier introduced an unbounded sort: %+v", evidence)
	}
	if evidence.limitRows < 1 || evidence.limitRows > 250 || evidence.frontierRows > 250 {
		t.Fatalf("schema56 freeze frontier exceeded bounded page: %+v", evidence)
	}
}

type schema56FreezePlanEvidence struct {
	executionMS     float64
	planningMS      float64
	frontierIndex   string
	frontierRows    float64
	frontierSeqScan bool
	sort            bool
	limitRows       float64
}

func inspectSchema56FreezePlan(document map[string]any) schema56FreezePlanEvidence {
	evidence := schema56FreezePlanEvidence{executionMS: numberFromPlan(document["Execution Time"]), planningMS: numberFromPlan(document["Planning Time"])}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		nodeType, _ := node["Node Type"].(string)
		if relation == "asset_revisions" {
			evidence.frontierRows += numberFromPlan(node["Actual Rows"]) * maxPlanNumber(numberFromPlan(node["Actual Loops"]), 1)
			if strings.Contains(strings.ToLower(nodeType), "seq scan") {
				evidence.frontierSeqScan = true
			}
			if index, ok := node["Index Name"].(string); ok {
				evidence.frontierIndex = index
			}
		}
		if strings.Contains(strings.ToLower(nodeType), "sort") {
			evidence.sort = true
		}
		if nodeType == "Limit" && evidence.limitRows == 0 {
			evidence.limitRows = numberFromPlan(node["Actual Rows"])
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if childMap, ok := child.(map[string]any); ok {
					walk(childMap)
				}
			}
		}
	}
	if plan, ok := document["Plan"].(map[string]any); ok {
		walk(plan)
	}
	return evidence
}

func maxPlanNumber(value, fallback float64) float64 {
	if value > fallback {
		return value
	}
	return fallback
}
