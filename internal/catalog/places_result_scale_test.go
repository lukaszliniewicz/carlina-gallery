//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestPlacesResultTimelineQueryPlan140k is an explicit production-shape gate
// for the private spatial frontier. It reuses only the base 140k catalog seed;
// no tag/preference history is required for this result-scope plan.
func TestPlacesResultTimelineQueryPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_PLACES_RESULT_SCALE") != "1" {
		t.Skip("CARLINA_PLACES_RESULT_SCALE=1 is required for the Places result 140k plan gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	libraryID, userID := seedCaptureCorrectionScale(t, ctx, pool)
	seedPlacesResultScaleLocations(t, ctx, pool, libraryID)
	resultID := seedPlacesResultScaleScope(t, ctx, pool, libraryID, userID)
	if _, err := pool.Exec(ctx, `ANALYZE carlina.asset_locations; ANALYZE carlina.assets; ANALYZE carlina.asset_revisions`); err != nil {
		t.Fatal(err)
	}
	locationScope, err := NewTimelineLocationResultScope(resultID)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		sort string
	}{
		{name: "capture", sort: timelineSortCaptureNewest},
		{name: "filename", sort: timelineSortFilenameAscending},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement := timelineQuerySQLWithFilterAndLocationResult(test.sort, false, CatalogFilter{}, locationScope)
			var raw []byte
			if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement,
				userID, []string{libraryID}, timelineDateBasisCapture, nil, nil,
				"", "", "", "", "%", "%", "%", "%", nil, nil,
				false, 0, nil, "", "", 61, resultID,
			).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var documents []map[string]any
			if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
				t.Fatalf("decode Places %s plan: %v", test.name, err)
			}
			evidence := inspectPlacesResultScalePlan(documents[0])
			t.Logf("140k Places %s: execution_ms=%.3f planning_ms=%.3f location_rows=%.0f location_loops=%.0f result_rows=%.0f gist=%t seq=%t limit_rows=%.0f sort_nodes=%d",
				test.name, evidence.executionMS, evidence.planningMS, evidence.locationRows,
				evidence.locationLoops, evidence.resultRows, evidence.locationGiST, evidence.locationSeqScan,
				evidence.limitRows, evidence.sortNodes)
			if !evidence.locationGiST || evidence.locationSeqScan {
				t.Fatalf("Places %s did not retain its GiST spatial frontier: %+v", test.name, evidence)
			}
			if evidence.limitRows > 61 || evidence.limitRows == 0 || evidence.locationLoops > 4 || evidence.resultRows > 2_000 {
				t.Fatalf("Places %s lost bounded page/frontier execution: %+v", test.name, evidence)
			}
			upperStatement := strings.ToUpper(statement)
			if strings.Contains(upperStatement, "\nOFFSET ") || strings.Contains(upperStatement, " CLUSTER ") {
				t.Fatalf("Places %s admitted OFFSET or cluster expansion", test.name)
			}
		})
	}
}

func seedPlacesResultScaleLocations(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) {
	t.Helper()
	var existing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_locations WHERE library_id=$1::uuid`, libraryID).Scan(&existing); err != nil {
		t.Fatal(err)
	}
	if existing == captureCorrectionScaleAssets {
		return
	}
	if existing != 0 {
		t.Fatalf("Places scale library has partial location fixture: %d", existing)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The production trigger is covered by the functional acceptance. Avoid
	// 140k row-level epoch increments while constructing this disposable corpus.
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.asset_locations(revision_id,asset_id,library_id,source,source_revision,point,release_policy)
		SELECT revision.revision_id,asset.asset_id,asset.library_id,'exif','places-scale-v1',
			ST_SetSRID(ST_MakePoint(18.0 + (row_number() OVER (ORDER BY asset.asset_id) % 1000) / 10000.0,
				50.0 + (row_number() OVER (ORDER BY asset.asset_id) % 700) / 10000.0),4326),'exact'
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id
		WHERE asset.library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=origin`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.places_result_library_states(library_id,cursor_epoch) VALUES($1::uuid,1) ON CONFLICT (library_id) DO UPDATE SET cursor_epoch=carlina.places_result_library_states.cursor_epoch+1,updated_at=clock_timestamp()`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func seedPlacesResultScaleScope(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID string) string {
	t.Helper()
	var sessionID string
	if err := pool.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE user_id=$1::uuid AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	selector := catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}}
	selectorDocument, err := selector.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var resultID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.places_result_scopes(selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,expires_at)
		VALUES('places-result-v2',$1,$2::jsonb,$3::uuid,$4::uuid,18.005,50.005,18.006,50.006,false,5,clock_timestamp()+interval '10 minutes')
		RETURNING result_id::text`, selector.Digest(), selectorDocument, userID, sessionID).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.places_result_scope_members(result_id,library_id) VALUES($1::uuid,$2::uuid)`, resultID, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultID
}

type placesResultScalePlanEvidence struct {
	executionMS, planningMS       float64
	locationRows, locationLoops   float64
	resultRows                    float64
	limitRows                     float64
	locationGiST, locationSeqScan bool
	sortNodes                     int
}

func inspectPlacesResultScalePlan(document map[string]any) placesResultScalePlanEvidence {
	evidence := placesResultScalePlanEvidence{
		executionMS: numberFromPlan(document["Execution Time"]),
		planningMS:  numberFromPlan(document["Planning Time"]),
	}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		nodeType, _ := node["Node Type"].(string)
		if indexName, _ := node["Index Name"].(string); indexName == "asset_locations_point_gist" {
			evidence.locationGiST = true
		}
		if subplan, _ := node["Subplan Name"].(string); subplan == "CTE places_result_matches" {
			evidence.resultRows = numberFromPlan(node["Actual Rows"]) * numberFromPlan(node["Actual Loops"])
		}
		if relation == "asset_locations" {
			rows := numberFromPlan(node["Actual Rows"])
			loops := numberFromPlan(node["Actual Loops"])
			evidence.locationRows += rows * loops
			if loops > evidence.locationLoops {
				evidence.locationLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				evidence.locationSeqScan = true
			}
		}
		if nodeType == "Limit" && evidence.limitRows == 0 {
			evidence.limitRows = numberFromPlan(node["Actual Rows"])
		}
		if strings.Contains(nodeType, "Sort") {
			evidence.sortNodes++
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if childNode, ok := child.(map[string]any); ok {
				walk(childNode)
			}
		}
	}
	if root, ok := document["Plan"].(map[string]any); ok {
		walk(root)
	}
	return evidence
}
