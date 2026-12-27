//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

const captureCorrectionScaleAssets = 140_000
const catalogExpressionFolderScaleVisibleRows = 20_000

// TestTimelineCaptureCorrectionQueryPlan140k records representative plan
// evidence for the shared effective-date selector. It is intentionally behind
// an explicit scale tag and uses a dedicated disposable database.
func TestTimelineCaptureCorrectionQueryPlan140k(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	libraryID, userID := seedCaptureCorrectionScale(t, ctx, pool)
	tagLeafID, tagRootID := seedCatalogTagScaleProjection(t, ctx, pool, libraryID, userID)
	tagCohorts := inspectCatalogTagScaleCohorts(t, ctx, pool, libraryID, tagLeafID, tagRootID)
	maxExpression := maximalCatalogExpressionScaleExpression(t, ctx, pool, libraryID, tagLeafID, tagRootID)
	seedCatalogPreferenceScaleProjection(t, ctx, pool, libraryID, userID)
	seedCatalogLibraryPreferenceScaleProjection(t, ctx, pool, libraryID, userID)
	for _, relation := range []string{
		"assets", "asset_revisions", "asset_revision_date_facts",
		"capture_date_correction_states", "capture_date_correction_revisions",
		"taxonomy_version_nodes", "user_tag_revision_members", "user_tag_states",
		"asset_preference_revisions", "asset_preference_states", "catalog_preference_projection_user_states",
		"library_asset_preference_revisions", "library_asset_preference_states", "catalog_library_preference_projection_states",
	} {
		if _, err := pool.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}

	rangeAfter := time.Date(2019, 1, 2, 14, 53, 0, 0, time.UTC)
	rangeBefore := rangeAfter.Add(time.Minute)
	planCases := []struct {
		name      string
		sort      string
		patterns  [4]string
		after     any
		before    any
		wantIndex string
	}{
		{name: "capture_unfiltered", sort: timelineSortCaptureNewest, patterns: [4]string{"%", "%", "%", "%"}},
		{name: "filename_term", sort: timelineSortCaptureNewest, patterns: [4]string{"%scale-139999%", "%", "%", "%"}, wantIndex: "asset_revisions_ready_filename_trgm"},
		{name: "capture_range", sort: timelineSortCaptureNewest, patterns: [4]string{"%", "%", "%", "%"}, after: rangeAfter, before: rangeBefore},
		{name: "term_and_range", sort: timelineSortCaptureNewest, patterns: [4]string{"%scale-139999%", "%", "%", "%"}, after: rangeAfter, before: rangeBefore, wantIndex: "asset_revisions_ready_filename_trgm"},
		{name: "filename_sort", sort: timelineSortFilenameAscending, patterns: [4]string{"%", "%", "%", "%"}},
	}
	for _, planCase := range planCases {
		var raw []byte
		err = pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+timelineQuerySQL(planCase.sort),
			userID, []string{libraryID}, timelineDateBasisCapture, nil, nil,
			"", "", "/", "", planCase.patterns[0], planCase.patterns[1], planCase.patterns[2], planCase.patterns[3], planCase.after, planCase.before,
			false, 0, nil, "", "", 61,
		).Scan(&raw)
		if err != nil {
			t.Fatalf("explain %s: %v", planCase.name, err)
		}
		var planDocuments []map[string]any
		if err := json.Unmarshal(raw, &planDocuments); err != nil || len(planDocuments) != 1 {
			t.Fatalf("decode %s plan: %v (%s)", planCase.name, err, raw)
		}
		evidence := inspectCaptureCorrectionPlan(planDocuments[0])
		t.Logf("140k timeline %s: execution_ms=%.3f planning_ms=%.3f shared_hit_blocks=%.0f shared_read_blocks=%.0f indexes=%v sort_nodes=%d correction_nodes=%d correction_max_loops=%.0f correction_per_row_seq_scan=%t",
			planCase.name, evidence.executionMS, evidence.planningMS, evidence.sharedHits, evidence.sharedReads,
			evidence.indexNames, evidence.sortNodes, evidence.correctionNodes, evidence.correctionMaxLoops, evidence.correctionPerRowSeqScan)
		if evidence.correctionNodes < 2 {
			t.Fatalf("%s plan did not expose both correction relations: %+v", planCase.name, evidence)
		}
		if evidence.correctionPerRowSeqScan {
			t.Fatalf("%s correction history/state was sequentially rescanned per asset: %+v", planCase.name, evidence)
		}
		if planCase.wantIndex != "" && !containsPlanIndex(evidence.indexNames, planCase.wantIndex) {
			t.Fatalf("%s plan did not use %s: %+v", planCase.name, planCase.wantIndex, evidence)
		}
		if planCase.sort == timelineSortFilenameAscending && evidence.correctionMaxLoops > 61 {
			t.Fatalf("%s evaluated effective dates beyond its 61-row page frontier: %+v", planCase.name, evidence)
		}
	}
	tagCases := []struct {
		name               string
		sort               string
		filter             CatalogFilter
		pattern            string
		maxCorrectionLoops float64
	}{
		{name: "tag_exact_selective", sort: timelineSortCaptureNewest, filter: CatalogFilter{ExactTagNodeIDs: []string{tagLeafID}}, maxCorrectionLoops: float64(tagCohorts.exact)},
		{name: "tag_branch_root", sort: timelineSortCaptureNewest, filter: CatalogFilter{TagBranchNodeIDs: []string{tagRootID}}, maxCorrectionLoops: float64(tagCohorts.branch)},
		{name: "tag_two_predicate_intersection", sort: timelineSortCaptureNewest, filter: CatalogFilter{ExactTagNodeIDs: []string{tagLeafID}, TagBranchNodeIDs: []string{tagRootID}}, maxCorrectionLoops: float64(tagCohorts.exact)},
		{name: "filename_and_tag", sort: timelineSortCaptureNewest, filter: CatalogFilter{ExactTagNodeIDs: []string{tagLeafID}}, pattern: "%scale-140000%", maxCorrectionLoops: float64(tagCohorts.exact)},
		{name: "filename_sort_and_tag", sort: timelineSortFilenameAscending, filter: CatalogFilter{ExactTagNodeIDs: []string{tagLeafID}}, maxCorrectionLoops: 61},
	}
	for _, planCase := range tagCases {
		normalizedFilter, normalizeErr := NormalizeCatalogFilter(planCase.filter)
		if normalizeErr != nil {
			t.Fatalf("normalize %s filter: %v", planCase.name, normalizeErr)
		}
		patterns := [4]string{"%", "%", "%", "%"}
		if planCase.pattern != "" {
			patterns[0] = planCase.pattern
		}
		var raw []byte
		err = pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+timelineQuerySQLWithFilter(planCase.sort, false, normalizedFilter),
			userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "",
			patterns[0], patterns[1], patterns[2], patterns[3], nil, nil,
			false, 0, nil, "", "", 61, normalizedFilter.ExactTagNodeIDs, normalizedFilter.TagBranchNodeIDs,
		).Scan(&raw)
		if err != nil {
			t.Fatalf("explain %s: %v", planCase.name, err)
		}
		var documents []map[string]any
		if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
			t.Fatalf("decode %s plan: %v", planCase.name, err)
		}
		evidence := inspectCaptureCorrectionPlan(documents[0])
		t.Logf("140k timeline %s: execution_ms=%.3f indexes=%v tag_members(nodes=%d,max_loops=%.0f,seq_loops=%.0f,seq_rows=%.0f) tag_states(nodes=%d,max_loops=%.0f,seq_loops=%.0f,seq_rows=%.0f) correction_max_loops=%.0f",
			planCase.name, evidence.executionMS, evidence.indexNames,
			evidence.tagMemberNodes, evidence.tagMemberMaxLoops, evidence.tagMemberSeqScanMaxLoops, evidence.tagMemberSeqScanRows,
			evidence.tagStateNodes, evidence.tagStateMaxLoops, evidence.tagStateSeqScanMaxLoops, evidence.tagStateSeqScanRows,
			evidence.correctionMaxLoops)
		if evidence.tagMemberNodes == 0 || evidence.tagStateNodes == 0 {
			t.Fatalf("%s plan did not expose both current tag projection relations: %+v", planCase.name, evidence)
		}
		if evidence.tagHistoryNodes != 0 || evidence.tagPerAssetHistoryScan {
			t.Fatalf("%s plan scanned immutable user-tag history per asset: %+v", planCase.name, evidence)
		}
		if evidence.tagMemberSeqScanMaxLoops > catalogTagScaleMaxPredicateExpansion || evidence.tagStateSeqScanMaxLoops > catalogTagScaleMaxPredicateExpansion {
			t.Fatalf("%s sequentially rescanned current tag projection beyond bounded predicate expansion: %+v", planCase.name, evidence)
		}
		if evidence.tagMemberSeqScanRows > float64(tagCohorts.tagged)*2 || evidence.tagStateSeqScanRows > float64(tagCohorts.tagged)*2 {
			t.Fatalf("%s sequentially scanned unexpectedly many current tag rows for the %d-row cohort: %+v", planCase.name, tagCohorts.tagged, evidence)
		}
		if evidence.correctionMaxLoops > planCase.maxCorrectionLoops {
			t.Fatalf("%s evaluated effective dates beyond its %0.f-row tag frontier: %+v", planCase.name, planCase.maxCorrectionLoops, evidence)
		}
		if evidence.correctionMaxLoops < 1 {
			t.Fatalf("%s produced a vacuous tag frontier despite its nonempty persisted cohort: %+v", planCase.name, evidence)
		}
	}
	assertCatalogExpressionTimelineScalePlan(t, ctx, pool, userID, libraryID, maxExpression, tagCohorts)
	preferenceCases := []struct {
		name    string
		filter  CatalogFilter
		pattern string
	}{
		{name: "favorite_sparse", filter: CatalogFilter{Favorite: true}},
		{name: "rating_sparse", filter: CatalogFilter{RatingMin: 5}},
		{name: "favorite_and_rating", filter: CatalogFilter{Favorite: true, RatingMin: 5}},
		{name: "filename_and_preference", filter: CatalogFilter{Favorite: true}, pattern: "%scale-100%"},
		{name: "filename_sort_and_preference", filter: CatalogFilter{Favorite: true}},
	}
	for _, planCase := range preferenceCases {
		normalizedFilter, normalizeErr := NormalizeCatalogFilter(planCase.filter)
		if normalizeErr != nil {
			t.Fatalf("normalize %s filter: %v", planCase.name, normalizeErr)
		}
		patterns := [4]string{"%", "%", "%", "%"}
		if planCase.pattern != "" {
			patterns[0] = planCase.pattern
		}
		sort := timelineSortCaptureNewest
		if strings.HasPrefix(planCase.name, "filename_sort") {
			sort = timelineSortFilenameAscending
		}
		var raw []byte
		err = pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+timelineQuerySQLWithFilter(sort, false, normalizedFilter),
			userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "",
			patterns[0], patterns[1], patterns[2], patterns[3], nil, nil,
			false, 0, nil, "", "", 61,
		).Scan(&raw)
		if err != nil {
			t.Fatalf("explain %s: %v", planCase.name, err)
		}
		var documents []map[string]any
		if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
			t.Fatalf("decode %s plan: %v", planCase.name, err)
		}
		evidence := inspectCaptureCorrectionPlan(documents[0])
		t.Logf("140k timeline %s: execution_ms=%.3f indexes=%v preference_nodes=%d preference_history_nodes=%d preference_max_loops=%.0f preference_seq_scan_rows=%.0f correction_max_loops=%.0f",
			planCase.name, evidence.executionMS, evidence.indexNames, evidence.preferenceNodes, evidence.preferenceHistoryNodes,
			evidence.preferenceMaxLoops, evidence.preferenceSeqScanRows, evidence.correctionMaxLoops)
		if evidence.preferenceNodes == 0 || evidence.preferenceHistoryNodes != 0 {
			t.Fatalf("%s did not use only current preference state: %+v", planCase.name, evidence)
		}
		if evidence.preferenceMaxLoops > 61 || evidence.preferenceSeqScanRows > 4096 {
			t.Fatalf("%s preference projection exceeded bounded page/cohort work: %+v", planCase.name, evidence)
		}
		if planCase.name == "favorite_sparse" && !containsPlanIndex(evidence.indexNames, "asset_preference_states_favorite_current") {
			if evidence.preferenceSeqScanLoops > 1 || evidence.preferenceSeqScanRows > 4096 {
				t.Fatalf("%s plan omitted the current-state index and repeated a broad scan: %+v", planCase.name, evidence)
			}
			t.Logf("%s used a legitimate one-shot current-state scan for its small sparse cohort", planCase.name)
		}
		if planCase.name == "rating_sparse" && !containsPlanIndex(evidence.indexNames, "asset_preference_states_rating_current") {
			if evidence.preferenceSeqScanLoops > 1 || evidence.preferenceSeqScanRows > 4096 {
				t.Fatalf("%s plan omitted the current-state index and repeated a broad scan: %+v", planCase.name, evidence)
			}
			t.Logf("%s used a legitimate one-shot current-state scan for its small sparse cohort", planCase.name)
		}
		planJSON, _ := json.Marshal(documents)
		if strings.Contains(strings.ToUpper(string(planJSON)), "OFFSET") {
			t.Fatalf("%s plan introduced OFFSET pagination", planCase.name)
		}
	}
	libraryPreferenceCases := []struct {
		name          string
		filter        CatalogFilter
		cursorActive  bool
		wantIndex     string
		privateJoined bool
	}{
		{name: "library_favorite_initial", filter: CatalogFilter{LibraryFavorite: true}, wantIndex: "library_asset_preference_states_favorite_current"},
		{name: "library_favorite_continuation", filter: CatalogFilter{LibraryFavorite: true}, cursorActive: true, wantIndex: "library_asset_preference_states_favorite_current"},
		{name: "library_rating_initial", filter: CatalogFilter{LibraryRatingMin: 5}, wantIndex: "library_asset_preference_states_rating_current"},
		{name: "library_rating_continuation", filter: CatalogFilter{LibraryRatingMin: 5}, cursorActive: true, wantIndex: "library_asset_preference_states_rating_current"},
		{name: "private_and_library_initial", filter: CatalogFilter{Favorite: true, LibraryFavorite: true}, privateJoined: true},
		{name: "private_and_library_continuation", filter: CatalogFilter{Favorite: true, LibraryFavorite: true}, cursorActive: true, privateJoined: true},
	}
	for _, planCase := range libraryPreferenceCases {
		normalizedFilter, normalizeErr := NormalizeCatalogFilter(planCase.filter)
		if normalizeErr != nil {
			t.Fatalf("normalize %s filter: %v", planCase.name, normalizeErr)
		}
		var cursorAt any
		cursorAsset := ""
		if planCase.cursorActive {
			cursorAt, cursorAsset = libraryPreferenceScaleCursor(t, ctx, pool, libraryID)
		}
		var raw []byte
		err = pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, normalizedFilter),
			userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "",
			"%", "%", "%", "%", nil, nil,
			planCase.cursorActive, 0, cursorAt, "", cursorAsset, 61,
		).Scan(&raw)
		if err != nil {
			t.Fatalf("explain %s: %v", planCase.name, err)
		}
		var documents []map[string]any
		if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
			t.Fatalf("decode %s plan: %v", planCase.name, err)
		}
		evidence := inspectCaptureCorrectionPlan(documents[0])
		planJSON, _ := json.Marshal(documents)
		t.Logf("140k timeline %s: execution_ms=%.3f planning_ms=%.3f indexes=%v library_preference_nodes=%d library_history_nodes=%d library_seq_rows=%.0f private_preference_nodes=%d correction_max_loops=%.0f", planCase.name, evidence.executionMS, evidence.planningMS, evidence.indexNames, evidence.libraryPreferenceNodes, evidence.libraryPreferenceHistoryNodes, evidence.libraryPreferenceSeqScanRows, evidence.preferenceNodes, evidence.correctionMaxLoops)
		if evidence.limitNodes == 0 || evidence.limitRows < 1 || evidence.limitRows > 61 || evidence.limitLoops > 1 {
			t.Fatalf("%s plan did not retain bounded keyset LIMIT: %+v", planCase.name, evidence)
		}
		if evidence.libraryPreferenceNodes == 0 || evidence.libraryPreferenceHistoryNodes != 0 {
			t.Fatalf("%s plan did not use only current library preference state: %+v", planCase.name, evidence)
		}
		if planCase.privateJoined && (evidence.preferenceNodes == 0 || evidence.preferenceHistoryNodes != 0) {
			t.Fatalf("%s plan did not use only current private preference state: %+v", planCase.name, evidence)
		}
		if evidence.libraryPreferenceMaxLoops > 61 || evidence.libraryPreferenceSeqScanRows > 4096 {
			t.Fatalf("%s library preference work exceeded bounded page/cohort frontier: %+v", planCase.name, evidence)
		}
		if planCase.wantIndex != "" && !containsPlanIndex(evidence.indexNames, planCase.wantIndex) && evidence.libraryPreferenceSeqScanLoops > 1 {
			t.Fatalf("%s omitted %s and repeatedly scanned the current library projection: %+v", planCase.name, planCase.wantIndex, evidence)
		}
		if strings.Contains(strings.ToUpper(string(planJSON)), "OFFSET") {
			t.Fatalf("%s plan introduced OFFSET pagination", planCase.name)
		}
		if evidence.correctionNodes < 2 || evidence.correctionMaxLoops < 1 {
			t.Fatalf("%s plan lost current effective-date selector evidence: %+v", planCase.name, evidence)
		}
	}

	folderSourceID := seedCatalogLibraryPreferenceScaleSource(t, ctx, pool, libraryID, userID, 0, "catalog-library-preference-scale-")
	const folderSelectivePreferenceCohort = captureCorrectionScaleAssets / 100
	folderCases := []struct {
		name          string
		entries       bool
		filter        CatalogFilter
		wantIndex     string
		privateJoined bool
	}{
		{name: "folders_sources_library_favorite", filter: CatalogFilter{LibraryFavorite: true}, wantIndex: "library_asset_preference_states_favorite_current"},
		{name: "folders_entries_library_rating", entries: true, filter: CatalogFilter{LibraryRatingMin: 5}, wantIndex: "library_asset_preference_states_rating_current"},
		{name: "folders_entries_private_and_library", entries: true, filter: CatalogFilter{Favorite: true, LibraryFavorite: true}, wantIndex: "library_asset_preference_states_favorite_current", privateJoined: true},
	}
	for _, folderCase := range folderCases {
		plan := explainCatalogAlbumFolderPlan(t, ctx, pool, userID, libraryID, folderSourceID, "/", folderCase.filter, folderCase.entries)
		evidence := plan.evidence
		planText := strings.ToLower(string(plan.raw))
		t.Logf("140k %s: %s limit=(nodes=%d rows=%.0f loops=%.0f) source_identity=(observed=%t rows=%.0f) legacy_source_frontier=(observed=%t rows=%.0f) candidate_frontier=(observed=%t rows=%.0f) filtered_frontier=(observed=%t rows=%.0f) library_preference=(nodes=%d history=%d max_loops=%.0f seq_rows=%.0f) private_preference=(nodes=%d history=%d) correction=(nodes=%d max_loops=%.0f) indexes=%v",
			folderCase.name, compactPlan(plan.raw), evidence.limitNodes, evidence.limitRows, evidence.limitLoops,
			evidence.sourceIdentityObserved, evidence.sourceIdentityRows,
			evidence.sourceFrontierObserved, evidence.sourceFrontierRows,
			evidence.candidateFrontierObserved, evidence.candidateFrontierRows,
			evidence.filteredFrontierObserved, evidence.filteredFrontierRows,
			evidence.libraryPreferenceNodes, evidence.libraryPreferenceHistoryNodes, evidence.libraryPreferenceMaxLoops, evidence.libraryPreferenceSeqScanRows,
			evidence.preferenceNodes, evidence.preferenceHistoryNodes, evidence.correctionNodes, evidence.correctionMaxLoops, evidence.indexNames)
		if evidence.offsetNodes != 0 || strings.Contains(planText, "offset") {
			t.Fatalf("%s plan introduced OFFSET pagination: %s", folderCase.name, planText)
		}
		if evidence.limitNodes == 0 || evidence.limitRows < 1 || evidence.limitRows > 11 || evidence.limitLoops > 1 {
			t.Fatalf("%s plan did not retain bounded Folders LIMIT: %+v", folderCase.name, evidence)
		}
		if evidence.sourceFrontierObserved {
			t.Fatalf("%s traversed the legacy unfiltered authorized asset frontier: %+v", folderCase.name, evidence)
		}
		if !evidence.candidateFrontierObserved || evidence.candidateFrontierRows < 1 || evidence.candidateFrontierRows > folderSelectivePreferenceCohort {
			t.Fatalf("%s did not retain the bounded selective candidate cohort (max %d): %+v", folderCase.name, folderSelectivePreferenceCohort, evidence)
		}
		if !evidence.filteredFrontierObserved || evidence.filteredFrontierRows < 1 || evidence.filteredFrontierRows > folderSelectivePreferenceCohort {
			t.Fatalf("%s did not retain the bounded selective current source frontier (max %d): %+v", folderCase.name, folderSelectivePreferenceCohort, evidence)
		}
		if !folderCase.entries && (!evidence.sourceIdentityObserved || evidence.sourceIdentityRows < 1) {
			t.Fatalf("%s did not retain a nonempty binding-level unfiltered source identity frontier: %+v", folderCase.name, evidence)
		}
		if folderCase.entries && evidence.sourceIdentityObserved {
			t.Fatalf("%s retained an unnecessary source identity frontier after folderSource authorization: %+v", folderCase.name, evidence)
		}
		if evidence.libraryPreferenceNodes == 0 || evidence.libraryPreferenceHistoryNodes != 0 {
			t.Fatalf("%s did not use only current library preference projection: %+v", folderCase.name, evidence)
		}
		if folderCase.privateJoined && (evidence.preferenceNodes == 0 || evidence.preferenceHistoryNodes != 0) {
			t.Fatalf("%s did not use only current private preference projection: %+v", folderCase.name, evidence)
		}
		if evidence.libraryPreferenceMaxLoops > 61 || evidence.libraryPreferenceSeqScanRows > 4096 {
			t.Fatalf("%s repeatedly scanned too much current library preference state: %+v", folderCase.name, evidence)
		}
		if folderCase.wantIndex != "" && !containsPlanIndex(evidence.indexNames, folderCase.wantIndex) && evidence.libraryPreferenceSeqScanLoops > 1 {
			t.Fatalf("%s omitted %s and repeated a broad current-state scan: %+v", folderCase.name, folderCase.wantIndex, evidence)
		}
		if evidence.correctionNodes < 2 || evidence.correctionMaxLoops < 1 || evidence.correctionMaxLoops > evidence.filteredFrontierRows {
			t.Fatalf("%s did not bound effective-date hydration to the filtered source frontier: %+v", folderCase.name, evidence)
		}
	}
}

// TestCatalogExpressionFolderQueryPlan20k keeps the expression's Timeline
// evidence on the shared 140k corpus while exercising Folders through a real,
// bounded source/materialization graph. Twenty thousand visible rows are
// enough to make a candidate-correlated recursive taxonomy plan obvious,
// without letting fixture construction dominate this focused acceptance gate.
func TestCatalogExpressionFolderQueryPlan20k(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, MinConnections: 0, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	libraryID, userID := seedCaptureCorrectionScale(t, ctx, pool)
	tagLeafID, tagRootID := seedCatalogTagScaleProjection(t, ctx, pool, libraryID, userID)
	cohorts := inspectCatalogTagScaleCohorts(t, ctx, pool, libraryID, tagLeafID, tagRootID)
	expression := maximalCatalogExpressionScaleExpression(t, ctx, pool, libraryID, tagLeafID, tagRootID)
	sourceID := seedCatalogLibraryPreferenceScaleSource(t, ctx, pool, libraryID, userID, catalogExpressionFolderScaleVisibleRows, "catalog-expression-scale-")
	var visibleRows int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding ON binding.source_binding_id=source_asset.source_binding_id
		JOIN carlina.connector_accounts AS connector ON connector.connector_account_id=source_asset.connector_account_id
		WHERE source_asset.source_binding_id=$1::uuid AND connector.external_subject LIKE 'catalog-expression-scale-%'`, sourceID).Scan(&visibleRows); err != nil {
		t.Fatal(err)
	}
	if visibleRows < 10_000 || visibleRows != catalogExpressionFolderScaleVisibleRows {
		t.Fatalf("expression Folders visible source rows=%d, want exactly %d (and at least 10000)", visibleRows, catalogExpressionFolderScaleVisibleRows)
	}
	for _, relation := range []string{"source_objects", "source_assets", "source_materializations", "source_selection_decisions", "user_tag_revision_members", "user_tag_states"} {
		if _, err := pool.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}
	t.Logf("140k Folders expression fixture: visible_source_rows=%d", visibleRows)
	assertCatalogExpressionFolderScalePlan(t, ctx, pool, userID, libraryID, sourceID, expression, cohorts)
}

const catalogTagScaleMaxPredicateExpansion = 512

type catalogTagScaleCohort struct {
	exact  int64
	branch int64
	tagged int64
}

// inspectCatalogTagScaleCohorts derives test bounds from the committed current
// projection. That keeps the broad-root bound tied to the actual fixture rather
// than assuming a particular branch distribution.
func inspectCatalogTagScaleCohorts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, leafID, rootID string) catalogTagScaleCohort {
	t.Helper()
	var cohort catalogTagScaleCohort
	if err := pool.QueryRow(ctx, `
		SELECT count(DISTINCT state.asset_id)
		FROM carlina.user_tag_states state
		JOIN carlina.user_tag_revision_members member ON member.user_tag_revision_id = state.active_user_tag_revision_id
		WHERE state.library_id = $1::uuid AND state.active_user_tag_revision_id IS NOT NULL AND member.node_id = $2::uuid`, libraryID, leafID).Scan(&cohort.exact); err != nil {
		t.Fatalf("count exact tag scale cohort: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		WITH RECURSIVE branch_nodes AS (
			SELECT node.node_id
			FROM carlina.taxonomy_states state
			JOIN carlina.taxonomy_version_nodes node ON node.taxonomy_version_id = state.active_taxonomy_version_id
			WHERE state.library_id = $1::uuid AND node.node_id = $2::uuid
			UNION ALL
			SELECT child.node_id
			FROM branch_nodes parent
			JOIN carlina.taxonomy_states state ON state.library_id = $1::uuid
			JOIN carlina.taxonomy_version_nodes child ON child.taxonomy_version_id = state.active_taxonomy_version_id AND child.parent_node_id = parent.node_id
		)
		SELECT count(DISTINCT state.asset_id)
		FROM carlina.user_tag_states state
		JOIN carlina.user_tag_revision_members member ON member.user_tag_revision_id = state.active_user_tag_revision_id
		JOIN branch_nodes branch ON branch.node_id = member.node_id
		WHERE state.library_id = $1::uuid AND state.active_user_tag_revision_id IS NOT NULL`, libraryID, rootID).Scan(&cohort.branch); err != nil {
		t.Fatalf("count branch tag scale cohort: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.user_tag_states WHERE library_id = $1::uuid AND active_user_tag_revision_id IS NOT NULL`, libraryID).Scan(&cohort.tagged); err != nil {
		t.Fatalf("count tagged scale cohort: %v", err)
	}
	if cohort.exact == 0 || cohort.branch <= cohort.exact || cohort.branch != cohort.tagged {
		t.Fatalf("invalid tag scale cohorts: %+v", cohort)
	}
	return cohort
}

// maximalCatalogExpressionScaleExpression uses all 32 admitted tag leaves:
// four clauses each with four exact and four branch predicates. Every clause
// admits the same selective current cohort, so the source query cannot be
// optimized away before examining its 20k visible candidates. The clauses
// vary which matching ancestor branch they name, retaining four canonical OR
// clauses without introducing unknown leaves that would make a clause empty.
func maximalCatalogExpressionScaleExpression(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, mediaLeafID, mediaRootID string) CatalogExpression {
	t.Helper()
	nodes := make(map[string]string)
	rows, err := pool.Query(ctx, `
		SELECT stable.node_key,node.node_id::text
		FROM carlina.taxonomy_states AS state
		JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id=state.active_taxonomy_version_id
		JOIN carlina.taxonomy_stable_nodes AS stable ON stable.library_id=node.library_id AND stable.node_id=node.node_id
		WHERE state.library_id=$1::uuid AND stable.node_key=ANY($2::text[])`, libraryID,
		[]string{"subject", "subject.person", "subject.individual", "scene", "scene.setting", "scene.indoor", "activity-and-event", "activity-and-event.travel", "media.photograph"})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			t.Fatal(err)
		}
		nodes[key] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"subject", "subject.person", "subject.individual", "scene", "scene.setting", "scene.indoor", "activity-and-event", "activity-and-event.travel", "media.photograph"} {
		if nodes[key] == "" {
			t.Fatalf("scale taxonomy is missing %q", key)
		}
	}
	exact := []string{mediaLeafID, nodes["subject.individual"], nodes["scene.indoor"], nodes["activity-and-event.travel"]}
	return CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{TagIDs: exact, TagBranchIDs: []string{mediaRootID, nodes["subject"], nodes["scene"], nodes["activity-and-event"]}},
		{TagIDs: exact, TagBranchIDs: []string{nodes["media.photograph"], nodes["subject"], nodes["scene"], nodes["activity-and-event"]}},
		{TagIDs: exact, TagBranchIDs: []string{mediaRootID, nodes["subject.person"], nodes["scene"], nodes["activity-and-event"]}},
		{TagIDs: exact, TagBranchIDs: []string{mediaRootID, nodes["subject"], nodes["scene.setting"], nodes["activity-and-event"]}},
	}}}
}

func assertCatalogExpressionTimelineScalePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID string, expression CatalogExpression, cohorts catalogTagScaleCohort) {
	t.Helper()
	normalized, err := NormalizeCatalogExpression(expression)
	if err != nil {
		t.Fatalf("normalize maximal expression: %v", err)
	}
	compiled := catalogExpressionCompiledSQL(&normalized, 22, "revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	expectedArguments := 0
	for _, clause := range normalized.Root.AnyOf {
		expectedArguments += len(clause.FilenameTerms) + len(clause.TagIDs) + len(clause.TagBranchIDs)
		if clause.CaptureAfter != nil {
			expectedArguments++
		}
		if clause.CaptureBefore != nil {
			expectedArguments++
		}
	}
	if got := len(compiled.Arguments); got != expectedArguments {
		t.Fatalf("maximal expression arguments = %d, want %d", got, expectedArguments)
	}
	arguments := []any{userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "", "%", "%", "%", "%", nil, nil, false, 0, nil, "", "", 61}
	arguments = append(arguments, compiled.Arguments...)
	document := explainCatalogExpressionScalePlan(t, ctx, pool, timelineQuerySQLWithFilterAndExpressionAndLocationResult(timelineSortCaptureNewest, false, CatalogFilter{}, &normalized, TimelineLocationResultScope{}), arguments...)
	assertCatalogExpressionScalePlanEvidence(t, "Timeline", document, cohorts)
}

// The Folders probe traverses its live source-entry CTE, not an artificial
// catalog-only relation. It therefore covers the source admission path while
// retaining the same outer source/path authority as the browser endpoint.
func assertCatalogExpressionFolderScalePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID, sourceID string, expression CatalogExpression, cohorts catalogTagScaleCohort) {
	t.Helper()
	normalized, err := NormalizeCatalogExpression(expression)
	if err != nil {
		t.Fatalf("normalize maximal expression: %v", err)
	}
	// Use the real entries query, rather than a count probe. Besides exercising
	// the endpoint's source/path materialization, this gives every cursor and
	// pattern parameter its production type. The empty scalar filter leaves its
	// tag placeholders absent, so reserve those argument numbers beyond the
	// expression instead of creating untyped gaps before it.
	base := folderFoldersVisibleSourceAssetsSQL(9, 13, 14, CatalogFilter{}, 47, 48, false)
	arguments := []any{userID, []string{libraryID}, sourceID, "/", nil, nil, nil, 11, "%", "%", "%", "%", nil, nil}
	arguments = append(arguments, folderExpressionArguments(&normalized)...)
	// The count probe has no outer folder-pagination fields ($5-$8), so it
	// uses its own dense parameter layout. PostgreSQL cannot infer the type of
	// unused numbered parameters in a partial CTE query.
	countBase := folderFoldersVisibleSourceAssetsSQL(5, 9, 10, CatalogFilter{}, 43, 44, false)
	countVisibleSourceAssets := folderVisibleSourceAssetsSQLWithExpression(countBase, &normalized, 11)
	countArguments := []any{userID, []string{libraryID}, sourceID, "/", "%", "%", "%", "%", nil, nil}
	countArguments = append(countArguments, folderExpressionArguments(&normalized)...)
	var expressionMatches int
	if err := pool.QueryRow(ctx, countVisibleSourceAssets+`
SELECT count(*)
FROM visible_source_assets
WHERE source_id=$3::text
  AND ($4::text='/' OR left(normalized_path,length($4::text)+1)=$4::text || '/')`, countArguments...).Scan(&expressionMatches); err != nil {
		t.Fatalf("count expression-filtered Folders candidates: %v", err)
	}
	if expressionMatches == 0 {
		t.Fatal("maximal expression matched no visible Folders source rows")
	}
	t.Logf("20k Folders expression visible matches=%d", expressionMatches)
	statement := folderVisibleSourceAssetsSQLWithExpression(base, &normalized, 15) + `
,
descendants AS (
	SELECT visible_source_assets.*,
		CASE WHEN $4::text = '/' THEN substr(normalized_path, 2)
			 ELSE substr(normalized_path, length($4::text) + 2)
		END AS tail
	FROM visible_source_assets
	WHERE source_id = $3::text
	  AND ($4::text = '/' OR left(normalized_path, length($4::text) + 1) = $4::text || '/')
),
folder_entries AS (
	SELECT
		CASE WHEN $4::text = '/' THEN '/' || split_part(tail, '/', 1)
			 ELSE $4::text || '/' || split_part(tail, '/', 1)
		END AS path,
		split_part(tail, '/', 1) AS name,
		count(DISTINCT asset_id)::bigint AS photo_count
	FROM descendants
	WHERE position('/' IN tail) > 0
	GROUP BY 1, 2
),
all_entries AS (
	SELECT 0 AS kind_rank, 'folder'::text AS kind, name, path, photo_count,
		''::text AS asset_id, NULL::text AS revision_id, NULL::text AS library_id,
		NULL::text AS library_name, NULL::text AS filename, NULL::integer AS width,
		NULL::integer AS height, NULL::timestamptz AS captured_at,
		NULL::timestamptz AS created_at, NULL::timestamp without time zone AS captured_local,
		NULL::text AS capture_provenance, NULL::text AS capture_timezone, NULL::text AS precision,
		NULL::smallint AS offset_minutes,
		NULL::timestamptz AS sort_at,
		NULL::double precision AS focal_x, NULL::double precision AS focal_y
	FROM folder_entries
	UNION ALL
	SELECT 1 AS kind_rank, 'photo'::text AS kind, tail AS name,
		normalized_path AS path, 0::bigint AS photo_count,
		asset_id, revision_id, library_id, name AS library_name, source_filename, width, height,
		captured_at, created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes, sort_at, focal_x, focal_y
	FROM descendants
	WHERE position('/' IN tail) = 0 AND tail <> ''
)
SELECT kind_rank, kind, name, path, photo_count, asset_id, revision_id, library_id, library_name,
	filename, width, height, captured_at, created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes, sort_at, focal_x, focal_y
FROM all_entries
WHERE $5::integer IS NULL
   OR (kind_rank, name, asset_id) > ($5::integer, $6::text, $7::text)
ORDER BY kind_rank, name, asset_id
LIMIT $8`
	document := explainCatalogExpressionScalePlan(t, ctx, pool, statement, arguments...)
	assertCatalogExpressionScalePlanEvidence(t, "Folders source entries", document, cohorts)
}

type catalogExpressionScalePlanEvidence struct {
	captureCorrectionPlanEvidence
	recursiveUnionNodes    int
	recursiveUnionMaxLoops float64
	branchCTENodes         int
	branchCTEMaxLoops      float64
	predicateCTENodes      int
	predicateCTEMaxLoops   float64
	clauseCTENodes         int
	clauseCTEMaxLoops      float64
}

func explainCatalogExpressionScalePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, arguments ...any) map[string]any {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+statement, arguments...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode expression scale plan: %v (%s)", err, raw)
	}
	return documents[0]
}

func inspectCatalogExpressionScalePlan(document map[string]any) catalogExpressionScalePlanEvidence {
	evidence := catalogExpressionScalePlanEvidence{captureCorrectionPlanEvidence: inspectCaptureCorrectionPlan(document)}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		nodeType, _ := node["Node Type"].(string)
		cteName, _ := node["CTE Name"].(string)
		loops := numberFromPlan(node["Actual Loops"])
		if loops == 0 {
			loops = 1
		}
		if nodeType == "Recursive Union" {
			evidence.recursiveUnionNodes++
			if loops > evidence.recursiveUnionMaxLoops {
				evidence.recursiveUnionMaxLoops = loops
			}
		}
		switch cteName {
		case "expression_tag_branch_nodes":
			evidence.branchCTENodes++
			if loops > evidence.branchCTEMaxLoops {
				evidence.branchCTEMaxLoops = loops
			}
		case "expression_tag_predicate_matches":
			evidence.predicateCTENodes++
			if loops > evidence.predicateCTEMaxLoops {
				evidence.predicateCTEMaxLoops = loops
			}
		case "expression_clause_tag_matches":
			evidence.clauseCTENodes++
			if loops > evidence.clauseCTEMaxLoops {
				evidence.clauseCTEMaxLoops = loops
			}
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

func assertCatalogExpressionScalePlanEvidence(t *testing.T, surface string, document map[string]any, cohorts catalogTagScaleCohort) {
	t.Helper()
	evidence := inspectCatalogExpressionScalePlan(document)
	t.Logf("140k %s maximal expression: execution_ms=%.3f planning_ms=%.3f recursive_union=(nodes=%d max_loops=%.0f) expression_ctes=(branch=%d/%.0f predicate=%d/%.0f clause=%d/%.0f) tag_current=(members nodes=%d max_loops=%.0f seq_rows=%.0f; states nodes=%d max_loops=%.0f seq_rows=%.0f) tag_history=%d",
		surface, evidence.executionMS, evidence.planningMS,
		evidence.recursiveUnionNodes, evidence.recursiveUnionMaxLoops,
		evidence.branchCTENodes, evidence.branchCTEMaxLoops, evidence.predicateCTENodes, evidence.predicateCTEMaxLoops, evidence.clauseCTENodes, evidence.clauseCTEMaxLoops,
		evidence.tagMemberNodes, evidence.tagMemberMaxLoops, evidence.tagMemberSeqScanRows,
		evidence.tagStateNodes, evidence.tagStateMaxLoops, evidence.tagStateSeqScanRows, evidence.tagHistoryNodes)
	if evidence.recursiveUnionNodes != 1 || evidence.recursiveUnionMaxLoops != 1 {
		t.Fatalf("%s did not initialize one set-based recursive branch expansion: %+v", surface, evidence)
	}
	// A materialized branch CTE can be scanned once for each matched current
	// tag row (or clause probe); that is not recursive expansion. The recursive
	// union above is the initialization evidence. The two materialized match
	// relations themselves must each be built once.
	if evidence.branchCTENodes == 0 || evidence.predicateCTENodes == 0 || evidence.predicateCTEMaxLoops != 1 || evidence.clauseCTENodes == 0 || evidence.clauseCTEMaxLoops != 1 {
		t.Fatalf("%s did not build the set-based expression tag relations: %+v", surface, evidence)
	}
	if evidence.tagHistoryNodes != 0 || evidence.tagPerAssetHistoryScan {
		t.Fatalf("%s entered immutable tag history: %+v", surface, evidence)
	}
	if evidence.tagMemberSeqScanMaxLoops > 1 || evidence.tagStateSeqScanMaxLoops > 1 {
		t.Fatalf("%s repeatedly scanned current tag projections instead of materializing a set frontier: %+v", surface, evidence)
	}
	// The synthetic fixture has one current member row for each of the tagged
	// 10%% cohort. A few set-based union/hash passes are legitimate;
	// page-sized or 140k-candidate repetition is not.
	maximumCurrentRows := float64(cohorts.tagged * 4)
	if evidence.tagMemberSeqScanRows > maximumCurrentRows || evidence.tagStateSeqScanRows > maximumCurrentRows {
		t.Fatalf("%s examined current tag rows beyond its bounded set frontier (max %.0f): %+v", surface, maximumCurrentRows, evidence)
	}
}

// seedCatalogTagScaleProjection adds active accepted leaf tags to a bounded
// 10% competing cohort: every hundredth current revision gets the selective
// target leaf and the remaining tagged rows get a distinct leaf. It writes the
// same append-only/state shape the repository commits, but batches a synthetic
// qualification corpus rather than issuing interactive commands. This leaves
// enough nonmatching current members to exercise a selective projection
// without publishing 140k tag snapshots solely to influence a query plan.
func seedCatalogTagScaleProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID string) (string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var versionID, leafID, otherLeafID, rootID, subjectIndividualID, sceneIndoorID, activityTravelID, sessionID string
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT generation,active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, libraryID).Scan(&generation, &versionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT node.node_id::text FROM carlina.taxonomy_version_nodes AS node JOIN carlina.taxonomy_stable_nodes AS stable ON stable.library_id=node.library_id AND stable.node_id=node.node_id WHERE node.taxonomy_version_id=$1::uuid AND stable.node_key='media.digital'`, versionID).Scan(&leafID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT node.node_id::text FROM carlina.taxonomy_version_nodes AS node JOIN carlina.taxonomy_stable_nodes AS stable ON stable.library_id=node.library_id AND stable.node_id=node.node_id WHERE node.taxonomy_version_id=$1::uuid AND stable.node_key='media'`, versionID).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT node.node_id::text FROM carlina.taxonomy_version_nodes AS node JOIN carlina.taxonomy_stable_nodes AS stable ON stable.library_id=node.library_id AND stable.node_id=node.node_id WHERE node.taxonomy_version_id=$1::uuid AND stable.node_key='media.film-scan'`, versionID).Scan(&otherLeafID); err != nil {
		t.Fatal(err)
	}
	var extraLeafIDs []string
	if err := tx.QueryRow(ctx, `SELECT array_agg(node.node_id::text ORDER BY stable.node_key) FROM carlina.taxonomy_version_nodes AS node JOIN carlina.taxonomy_stable_nodes AS stable ON stable.library_id=node.library_id AND stable.node_id=node.node_id WHERE node.taxonomy_version_id=$1::uuid AND stable.node_key=ANY($2::text[])`, versionID, []string{"subject.individual", "scene.indoor", "activity-and-event.travel"}).Scan(&extraLeafIDs); err != nil {
		t.Fatal(err)
	}
	if len(extraLeafIDs) != 3 {
		t.Fatalf("scale taxonomy extra leaves=%d, want 3", len(extraLeafIDs))
	}
	activityTravelID, sceneIndoorID, subjectIndividualID = extraLeafIDs[0], extraLeafIDs[1], extraLeafIDs[2]
	if err := tx.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE user_id=$1::uuid ORDER BY created_at LIMIT 1`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CARLINA_SCALE_REUSE") == "1" {
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.user_tag_states WHERE library_id=$1::uuid AND active_user_tag_revision_id IS NOT NULL`, libraryID).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active > 0 {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			return leafID, rootID
		}
	}
	for _, statement := range []string{
		`CREATE TEMP TABLE catalog_tag_scale_rows(asset_id uuid PRIMARY KEY,revision_id uuid NOT NULL,user_tag_revision_id uuid NOT NULL,node_id uuid NOT NULL) ON COMMIT DROP`,
		`INSERT INTO catalog_tag_scale_rows SELECT asset.asset_id,revision.revision_id,gen_random_uuid(),CASE WHEN revision.source_filename LIKE '%00.jpg' THEN '` + leafID + `'::uuid ELSE '` + otherLeafID + `'::uuid END FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id WHERE asset.library_id='` + libraryID + `'::uuid AND revision.source_filename LIKE '%0.jpg'`,
		`INSERT INTO carlina.user_tag_states(asset_id,revision_id,library_id,generation) SELECT asset_id,revision_id,'` + libraryID + `'::uuid,0 FROM catalog_tag_scale_rows`,
		`INSERT INTO carlina.user_tag_revision_members(user_tag_revision_id,asset_id,revision_id,library_id,node_id) SELECT user_tag_revision_id,asset_id,revision_id,'` + libraryID + `'::uuid,node_id FROM catalog_tag_scale_rows`,
		`INSERT INTO carlina.user_tag_revision_members(user_tag_revision_id,asset_id,revision_id,library_id,node_id) SELECT rows.user_tag_revision_id,rows.asset_id,rows.revision_id,'` + libraryID + `'::uuid,extra.node_id FROM catalog_tag_scale_rows AS rows CROSS JOIN (VALUES ('` + subjectIndividualID + `'::uuid),('` + sceneIndoorID + `'::uuid),('` + activityTravelID + `'::uuid)) AS extra(node_id) WHERE rows.node_id='` + leafID + `'::uuid`,
		`INSERT INTO carlina.user_tag_revisions(user_tag_revision_id,asset_id,revision_id,library_id,generation,operation,taxonomy_version_id,taxonomy_generation,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT user_tag_revision_id,asset_id,revision_id,'` + libraryID + `'::uuid,1,'set','` + versionID + `'::uuid,` + fmt.Sprintf("%d", generation) + `,'` + userID + `'::uuid,'` + sessionID + `'::uuid,'catalog-tag-scale','catalog-tag-scale-' || asset_id,lpad(md5(asset_id::text),64,'0') FROM catalog_tag_scale_rows`,
		`UPDATE carlina.user_tag_states state SET generation=1,head_user_tag_revision_id=rows.user_tag_revision_id,active_user_tag_revision_id=rows.user_tag_revision_id FROM catalog_tag_scale_rows rows WHERE state.asset_id=rows.asset_id AND state.revision_id=rows.revision_id`,
		`UPDATE carlina.catalog_tag_projection_library_states SET generation=1 WHERE library_id='` + libraryID + `'::uuid`,
	} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			t.Fatalf("seed catalog tag scale projection: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return leafID, rootID
}

func seedCaptureCorrectionScale(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (string, string) {
	t.Helper()
	if os.Getenv("CARLINA_SCALE_REUSE") == "1" {
		var libraryID, userID string
		err := pool.QueryRow(ctx, `
			SELECT library.library_id::text, membership.user_id::text
			FROM carlina.libraries AS library
			JOIN carlina.library_memberships AS membership ON membership.library_id = library.library_id
			WHERE library.library_key LIKE 'phase3c-scale-%' AND membership.role = 'owner' AND membership.state = 'active'
			ORDER BY library.created_at DESC LIMIT 1`).Scan(&libraryID, &userID)
		if err == nil {
			return libraryID, userID
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("locate reusable scale corpus: %v", err)
		}
	}
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var storeID, libraryID, userID, blobID, sessionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "phase3c-scale-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, transaction,
		"phase3c-scale-"+suffix, "Phase 3C scale "+suffix, storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2) RETURNING user_id::text`, "phase3c-scale-"+suffix, "Phase 3C scale").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		) VALUES ($1::uuid, $2::uuid, 'original', $3, repeat('a', 64), 128, 'image/jpeg')
		RETURNING blob_id::text`, libraryID, storeID, "scale/"+suffix+"/original.jpg").Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			created_at, last_seen_at, rotated_at, idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, md5($2) || md5($2 || 'token'), md5($2) || md5($2 || 'csrf'),
			1, 'phase3c-scale', clock_timestamp(), clock_timestamp(), clock_timestamp(),
			clock_timestamp() + interval '1 hour', clock_timestamp() + interval '1 hour')
		RETURNING session_id::text`, userID, suffix).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		CREATE TEMP TABLE phase3c_scale_ids (
			n integer PRIMARY KEY, asset_id uuid NOT NULL, revision_id uuid NOT NULL, job_id uuid NOT NULL
		) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO phase3c_scale_ids
		SELECT n, gen_random_uuid(), gen_random_uuid(), gen_random_uuid()
		FROM generate_series(1, $1::integer) AS n`, captureCorrectionScaleAssets); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs (job_id, queue, kind, state, result, finished_at)
		SELECT job_id, 'media', 'media.inspect', 'succeeded', '{}'::jsonb, clock_timestamp()
		FROM phase3c_scale_ids`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.assets (asset_id, library_id, created_at)
		SELECT asset_id, $1::uuid, '2020-01-01T00:00:00Z'::timestamptz + n * interval '1 second'
		FROM phase3c_scale_ids`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revisions (
			revision_id, asset_id, library_id, blob_id, revision_number, source_filename,
			media_type, byte_length, sha256, state, width, height, source_width,
			source_height, orientation, captured_at, captured_local, captured_offset_minutes,
			inspection_version, inspected_at, inspection_job_id
		)
		SELECT revision_id, asset_id, $1::uuid, $2::uuid, 1, 'scale-' || n || '.jpg',
			'image/jpeg', 128, repeat('a', 64), 'ready', 32, 24, 32, 24, 1,
			'2019-01-01T00:00:00Z'::timestamptz + n * interval '1 second',
			'2019-01-01 00:00:00'::timestamp + n * interval '1 second', 0,
			'phase3c-scale-v1', clock_timestamp(), job_id
		FROM phase3c_scale_ids`, libraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets AS asset SET current_revision_id = ids.revision_id
		FROM phase3c_scale_ids AS ids WHERE asset.asset_id = ids.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, resolved_at, offset_minutes
		)
		SELECT revision_id, asset_id, $1::uuid, 'exif', 'exif-original-v1', 'resolved',
			'camera_reported', '2019-01-01 00:00:00'::timestamp + n * interval '1 second',
			'2019-01-01T00:00:00Z'::timestamptz + n * interval '1 second', 0
		FROM phase3c_scale_ids`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_revisions (
			asset_id, library_id, generation, operation, observed_revision_id,
			captured_local, resolved_at, offset_minutes, created_by_user_id,
			created_by_session_id, request_id, idempotency_key, command_sha256
		)
		SELECT asset_id, $1::uuid, 1, 'set', revision_id,
			'2018-01-01 00:00:00'::timestamp + n * interval '1 second',
			'2018-01-01T00:00:00Z'::timestamptz + n * interval '1 second', 0,
			$2::uuid, $3::uuid, 'phase3c-scale', 'scale-' || n,
			md5('scale-' || n) || md5('scale-command-' || n)
		FROM phase3c_scale_ids WHERE n % 100 = 0`, libraryID, userID, sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_states (
			asset_id, library_id, generation, head_correction_revision_id, active_correction_revision_id
		)
		SELECT correction.asset_id, correction.library_id, 1,
			correction.correction_revision_id, correction.correction_revision_id
		FROM carlina.capture_date_correction_revisions AS correction
		WHERE correction.library_id = $1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_library_states (library_id, generation)
		VALUES ($1::uuid, $2)`, libraryID, captureCorrectionScaleAssets/100); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return libraryID, userID
}

type captureCorrectionPlanEvidence struct {
	executionMS                   float64
	planningMS                    float64
	sharedHits                    float64
	sharedReads                   float64
	correctionNodes               int
	correctionMaxLoops            float64
	correctionPerRowSeqScan       bool
	indexNames                    []string
	sortNodes                     int
	tagHistoryNodes               int
	tagPerAssetHistoryScan        bool
	tagMemberNodes                int
	tagMemberMaxLoops             float64
	tagMemberSeqScanMaxLoops      float64
	tagMemberSeqScanRows          float64
	tagStateNodes                 int
	tagStateMaxLoops              float64
	tagStateSeqScanMaxLoops       float64
	tagStateSeqScanRows           float64
	preferenceNodes               int
	preferenceHistoryNodes        int
	preferenceMaxLoops            float64
	preferenceSeqScanRows         float64
	preferenceSeqScanLoops        float64
	libraryPreferenceNodes        int
	libraryPreferenceHistoryNodes int
	libraryPreferenceMaxLoops     float64
	libraryPreferenceSeqScanRows  float64
	libraryPreferenceSeqScanLoops float64
	limitNodes                    int
	limitRows                     float64
	limitLoops                    float64
}

func inspectCaptureCorrectionPlan(document map[string]any) captureCorrectionPlanEvidence {
	evidence := captureCorrectionPlanEvidence{
		executionMS: numberFromPlan(document["Execution Time"]),
		planningMS:  numberFromPlan(document["Planning Time"]),
	}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		evidence.sharedHits += numberFromPlan(node["Shared Hit Blocks"])
		evidence.sharedReads += numberFromPlan(node["Shared Read Blocks"])
		relation, _ := node["Relation Name"].(string)
		nodeType, _ := node["Node Type"].(string)
		if indexName, ok := node["Index Name"].(string); ok {
			evidence.indexNames = append(evidence.indexNames, indexName)
		}
		if strings.Contains(nodeType, "Sort") {
			evidence.sortNodes++
		}
		if strings.EqualFold(nodeType, "Limit") {
			evidence.limitNodes++
			if evidence.limitNodes == 1 {
				evidence.limitRows = numberFromPlan(node["Actual Rows"])
				evidence.limitLoops = numberFromPlan(node["Actual Loops"])
			}
		}
		if strings.HasPrefix(relation, "capture_date_correction_") {
			evidence.correctionNodes++
			loops := numberFromPlan(node["Actual Loops"])
			if loops > evidence.correctionMaxLoops {
				evidence.correctionMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") && loops > 1 {
				evidence.correctionPerRowSeqScan = true
			}
		}
		if relation == "user_tag_revisions" {
			evidence.tagHistoryNodes++
			if strings.Contains(nodeType, "Seq Scan") && numberFromPlan(node["Actual Loops"]) > 1 {
				evidence.tagPerAssetHistoryScan = true
			}
		}
		loops := numberFromPlan(node["Actual Loops"])
		if loops == 0 {
			loops = 1
		}
		actualRows := numberFromPlan(node["Actual Rows"])
		switch relation {
		case "asset_preference_states":
			evidence.preferenceNodes++
			if loops > evidence.preferenceMaxLoops {
				evidence.preferenceMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				evidence.preferenceSeqScanRows += actualRows * loops
				if loops > evidence.preferenceSeqScanLoops {
					evidence.preferenceSeqScanLoops = loops
				}
			}
		case "asset_preference_revisions":
			evidence.preferenceHistoryNodes++
		case "library_asset_preference_states":
			evidence.libraryPreferenceNodes++
			if loops > evidence.libraryPreferenceMaxLoops {
				evidence.libraryPreferenceMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				evidence.libraryPreferenceSeqScanRows += actualRows * loops
				if loops > evidence.libraryPreferenceSeqScanLoops {
					evidence.libraryPreferenceSeqScanLoops = loops
				}
			}
		case "library_asset_preference_revisions":
			evidence.libraryPreferenceHistoryNodes++
		case "user_tag_revision_members":
			evidence.tagMemberNodes++
			if loops > evidence.tagMemberMaxLoops {
				evidence.tagMemberMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				if loops > evidence.tagMemberSeqScanMaxLoops {
					evidence.tagMemberSeqScanMaxLoops = loops
				}
				evidence.tagMemberSeqScanRows += actualRows * loops
			}
		case "user_tag_states":
			evidence.tagStateNodes++
			if loops > evidence.tagStateMaxLoops {
				evidence.tagStateMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				if loops > evidence.tagStateSeqScanMaxLoops {
					evidence.tagStateSeqScanMaxLoops = loops
				}
				evidence.tagStateSeqScanRows += actualRows * loops
			}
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

func containsPlanIndex(indexNames []string, want string) bool {
	for _, indexName := range indexNames {
		if indexName == want {
			return true
		}
	}
	return false
}

// seedCatalogPreferenceScaleProjection creates sparse current preference
// cohorts using the same immutable-history/state/epoch publication shape as
// the repository. Browsing must only touch asset_preference_states; the
// history rows exist to make an accidental history join visible in EXPLAIN.
func seedCatalogPreferenceScaleProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if os.Getenv("CARLINA_SCALE_REUSE") == "1" {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_preference_states WHERE library_id=$1::uuid AND scope_user_id=$2::uuid AND generation>0`, libraryID, userID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	var sessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE user_id=$1::uuid ORDER BY created_at LIMIT 1`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	statements := []struct {
		sql  string
		args []any
	}{
		{sql: `CREATE TEMP TABLE catalog_preference_scale_rows(asset_id uuid PRIMARY KEY, revision_id uuid NOT NULL, preference_revision_id uuid NOT NULL, favorite boolean NOT NULL, rating smallint NOT NULL) ON COMMIT DROP`},
		{sql: `INSERT INTO catalog_preference_scale_rows
		 SELECT asset.asset_id, asset.current_revision_id, gen_random_uuid(), (revision.source_filename LIKE '%00.jpg'),
			CASE WHEN revision.source_filename LIKE '%00.jpg' THEN 5 ELSE 4 END
		 FROM carlina.assets asset
		 JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id
		 WHERE asset.library_id=$1::uuid AND revision.source_filename LIKE 'scale-%'
		   AND (revision.source_filename LIKE '%00.jpg' OR revision.source_filename LIKE '%50.jpg')`, args: []any{libraryID}},
		{sql: `INSERT INTO carlina.asset_preference_states(asset_id,library_id,scope_kind,scope_user_id,generation)
		 SELECT asset_id,$1::uuid,'user',$2::uuid,0 FROM catalog_preference_scale_rows`, args: []any{libraryID, userID}},
		{sql: `INSERT INTO carlina.catalog_preference_projection_user_states(library_id,user_id,generation)
		 VALUES($1::uuid,$2::uuid,0) ON CONFLICT(library_id,user_id) DO NOTHING`, args: []any{libraryID, userID}},
		{sql: `UPDATE carlina.catalog_preference_projection_user_states
		 SET generation=1,updated_at=clock_timestamp()
		 WHERE library_id=$1::uuid AND user_id=$2::uuid AND generation=0`, args: []any{libraryID, userID}},
		{sql: `INSERT INTO carlina.asset_preference_revisions(
			asset_preference_revision_id,asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,
			favorite,rating,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256)
		 SELECT preference_revision_id,asset_id,$1::uuid,'user',$2::uuid,revision_id,1,'set',favorite,rating,
			$2::uuid,$3::uuid,'phase3b-scale','scale-preference-' || asset_id,md5(asset_id::text) || md5(asset_id::text || '-preference')
		 FROM catalog_preference_scale_rows`, args: []any{libraryID, userID, sessionID}},
		{sql: `UPDATE carlina.asset_preference_states state
		 SET generation=1,head_asset_preference_revision_id=rows.preference_revision_id,favorite=rows.favorite,rating=rows.rating,updated_at=clock_timestamp()
		 FROM catalog_preference_scale_rows rows
		 WHERE state.asset_id=rows.asset_id AND state.scope_kind='user' AND state.scope_user_id=$1::uuid`, args: []any{userID}},
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("seed catalog preference scale projection: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// seedCatalogLibraryPreferenceScaleProjection deliberately mirrors the shape
// of the shared authority's immutable history/current-head projections while
// using a disposable synthetic corpus. The replication-role fence is limited
// to this scale fixture: normal command publication and its direct-DML guards
// are covered by librarypreferences integration acceptance. Keeping history
// rows here lets EXPLAIN prove that catalog browsing stayed on current state.
func seedCatalogLibraryPreferenceScaleProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if os.Getenv("CARLINA_SCALE_REUSE") == "1" {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.library_asset_preference_states WHERE library_id=$1::uuid AND generation>0`, libraryID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	var sessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE user_id=$1::uuid ORDER BY created_at LIMIT 1`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	statements := []struct {
		sql  string
		args []any
	}{
		{sql: `SET LOCAL session_replication_role = replica`},
		{sql: `CREATE TEMP TABLE catalog_library_preference_scale_rows(asset_id uuid PRIMARY KEY, revision_id uuid NOT NULL, preference_revision_id uuid NOT NULL, favorite boolean NOT NULL, rating smallint NOT NULL) ON COMMIT DROP`},
		{sql: `INSERT INTO catalog_library_preference_scale_rows
			SELECT asset.asset_id, asset.current_revision_id, gen_random_uuid(), (revision.source_filename LIKE '%00.jpg'),
				CASE WHEN revision.source_filename LIKE '%00.jpg' THEN 5 ELSE 4 END
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id
			WHERE asset.library_id=$1::uuid AND revision.source_filename LIKE 'scale-%'
			  AND (revision.source_filename LIKE '%00.jpg' OR revision.source_filename LIKE '%50.jpg')`, args: []any{libraryID}},
		{sql: `INSERT INTO carlina.library_asset_preference_revisions(
			library_asset_preference_revision_id,asset_id,library_id,observed_revision_id,generation,operation,
			favorite,rating,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256)
			SELECT preference_revision_id,asset_id,$1::uuid,revision_id,1,'set',favorite,rating,
			$2::uuid,$3::uuid,'phase3b-library-scale','scale-library-preference-' || asset_id,
			md5(asset_id::text) || md5(asset_id::text || '-library-preference')
			FROM catalog_library_preference_scale_rows`, args: []any{libraryID, userID, sessionID}},
		{sql: `INSERT INTO carlina.library_asset_preference_states(asset_id,library_id,generation,head_library_asset_preference_revision_id,favorite,rating)
			SELECT asset_id,$1::uuid,1,preference_revision_id,favorite,rating FROM catalog_library_preference_scale_rows`, args: []any{libraryID}},
		{sql: `INSERT INTO carlina.catalog_library_preference_projection_states(library_id,generation)
			VALUES($1::uuid,1) ON CONFLICT(library_id) DO UPDATE SET generation=excluded.generation`, args: []any{libraryID}},
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("seed catalog library preference scale projection: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// seedCatalogLibraryPreferenceScaleSource attaches the retained 140k capture
// corpus to one synthetic, live DAV binding. It is intentionally a real
// source-object/materialization/selection graph rather than a hand-written
// Folders subquery: the Folders plan must prove that source identity remains
// unfiltered while shared-preference matching happens before date hydration.
// All rows are disposable scale data; regular source authority coverage lives
// in the catalog/source packages.
func seedCatalogLibraryPreferenceScaleSource(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID string, maximumRows int, subjectPrefix string) string {
	t.Helper()
	if maximumRows < 0 {
		t.Fatalf("invalid source scale maximum rows %d", maximumRows)
	}
	if os.Getenv("CARLINA_SCALE_REUSE") == "1" {
		var existing string
		err := pool.QueryRow(ctx, `
			SELECT binding.source_binding_id::text
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id=binding.nextcloud_source_grant_id
			JOIN carlina.connector_accounts AS connector ON connector.connector_account_id=source_grant.connector_account_id
			WHERE binding.library_id=$1::uuid AND connector.external_subject LIKE $2
			ORDER BY binding.created_at DESC LIMIT 1`, libraryID, subjectPrefix+"%").Scan(&existing)
		if err == nil {
			return existing
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("locate reusable library preference scale source: %v", err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	ensureCatalogVisibilityCredentialAuthority(t, ctx, tx)
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://scale.example.test")
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	var connectorAccountID, sourceGrantID, sourceBindingID, scanID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name)
		VALUES($1::uuid,'nextcloud','https://scale.example.test',$2::uuid,$3,$3)
		RETURNING connector_account_id::text`, userID, originRevisionID, subjectPrefix+suffix).Scan(&connectorAccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version)
		VALUES($1::uuid,'app_password',$2,repeat('n',12)::bytea,repeat('c',17)::bytea,1)`, connectorAccountID, catalogVisibilityCredentialKeyID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path)
		VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text`, connectorAccountID, libraryID).Scan(&sourceGrantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.source_bindings WHERE nextcloud_source_grant_id=$1::uuid`, sourceGrantID).Scan(&sourceBindingID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at)
		VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp())
		RETURNING scan_id::text`, sourceGrantID, userID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	statements := []struct {
		sql  string
		args []any
	}{
		{sql: `CREATE TEMP TABLE catalog_library_preference_source_rows(
			asset_id uuid PRIMARY KEY, revision_id uuid NOT NULL, blob_id uuid NOT NULL,
			inspection_job_id uuid NOT NULL, source_object_id uuid NOT NULL, materialization_job_id uuid NOT NULL,
			source_filename text NOT NULL
		) ON COMMIT DROP`},
		{sql: `INSERT INTO catalog_library_preference_source_rows
			SELECT asset.asset_id, revision.revision_id, revision.blob_id, revision.inspection_job_id,
				gen_random_uuid(), gen_random_uuid(), revision.source_filename
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id
			WHERE asset.library_id=$1::uuid AND revision.source_filename LIKE 'scale-%'
			ORDER BY revision.source_filename
			LIMIT NULLIF($2::integer,0)`, args: []any{libraryID, maximumRows}},
		{sql: `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at)
			SELECT materialization_job_id,'source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()
			FROM catalog_library_preference_source_rows`},
		{sql: `INSERT INTO carlina.source_objects(
			source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,
			path,name,is_collection,media_type,etag,content_length,seen_scan_id)
			SELECT source_object_id,$1::uuid,$1::uuid,$2::uuid,$3::uuid,$5 || asset_id,
			'fileid','/Photos/' || source_filename,source_filename,false,'image/jpeg','"catalog-library-preference-scale"',128,$4::uuid
			FROM catalog_library_preference_source_rows`, args: []any{sourceGrantID, connectorAccountID, libraryID, scanID, subjectPrefix}},
		{sql: `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id)
			SELECT source_object_id,$1::uuid,$1::uuid,$2::uuid,$3::uuid,asset_id
			FROM catalog_library_preference_source_rows`, args: []any{sourceGrantID, connectorAccountID, libraryID}},
		{sql: `INSERT INTO carlina.source_materializations(
			source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,
			source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,
			selection_generation,selection_digest,source_name,source_modified_at,completed_at)
			SELECT rows.source_object_id,rows.asset_id,$1::uuid,$2::uuid,rows.materialization_job_id,'"catalog-library-preference-scale"',128,
			'image/jpeg','cached',rows.blob_id,rows.revision_id,rows.inspection_job_id,binding.source_binding_id,binding.active_policy_id,
			binding.selection_generation,policy.definition_digest,rows.source_filename,revision.source_modified_at,clock_timestamp()
			FROM catalog_library_preference_source_rows AS rows
			JOIN carlina.source_objects object ON object.source_object_id=rows.source_object_id
			JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id
			JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id
			JOIN carlina.asset_revisions revision ON revision.revision_id=rows.revision_id`, args: []any{libraryID, userID}},
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("seed library preference Folders scale source: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return sourceBindingID
}

func libraryPreferenceScaleCursor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) (time.Time, string) {
	t.Helper()
	var captured time.Time
	var assetID string
	if err := pool.QueryRow(ctx, `
		SELECT revision.captured_at, state.asset_id::text
		FROM carlina.library_asset_preference_states AS state
		JOIN carlina.assets AS asset ON asset.asset_id=state.asset_id AND asset.library_id=state.library_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id
		WHERE state.library_id=$1::uuid AND state.favorite
		ORDER BY revision.captured_at DESC, state.asset_id DESC
		LIMIT 1`, libraryID).Scan(&captured, &assetID); err != nil {
		t.Fatalf("read library preference scale cursor: %v", err)
	}
	return captured, assetID
}

func numberFromPlan(value any) float64 {
	number, _ := value.(float64)
	return number
}
