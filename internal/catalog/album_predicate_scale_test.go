//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

const albumPredicateScaleMembers = 140_000
const albumPredicateScaleExpectedMembers = albumPredicateScaleMembers/50 + 2

// TestCatalogAlbumPredicateQueryPlan140k records the album-filter frontier
// against a nonempty selective album cohort. The fixture uses a disposable
// replication-role load only for synthetic current heads; ordinary album
// command publication is covered by the albums package acceptance suite.
func TestCatalogAlbumPredicateQueryPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_ALBUM_PREDICATE_SCALE") != "1" {
		t.Skip("CARLINA_ALBUM_PREDICATE_SCALE=1 is required for the 140k album predicate gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.album-predicate-scale." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	sourceCaptureAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, sourceCaptureAt.Add(24*time.Hour), &sourceCaptureAt)
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "album-predicate-scale-"+suffix)
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID,
		"Album predicate 140k", []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}})
	seedCatalogAlbumPredicateScaleRows(t, ctx, pool, fixture, albumID)
	tagLeafID, tagRootID := seedCatalogTagScaleProjection(t, ctx, pool, fixture.LibraryID, fixture.UserID)
	applyCatalogAlbumScaleSourceTag(t, ctx, pool, fixture, actor, tagLeafID, suffix)
	tagCohorts := inspectCatalogTagScaleCohorts(t, ctx, pool, fixture.LibraryID, tagLeafID, tagRootID)
	for _, relation := range []string{"assets", "asset_revisions", "album_states", "album_member_states", "album_member_order_states"} {
		if _, err := pool.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}
	var cohort int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_member_states WHERE album_id=$1::uuid AND included`, albumID).Scan(&cohort); err != nil {
		t.Fatal(err)
	}
	if cohort != albumPredicateScaleExpectedMembers {
		t.Fatalf("album selective cohort=%d, want exactly %d", cohort, albumPredicateScaleExpectedMembers)
	}
	var intersection int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.album_member_states album_member
		JOIN carlina.user_tag_states tag_state
		  ON tag_state.asset_id=album_member.asset_id
		 AND tag_state.revision_id=(SELECT current_revision_id FROM carlina.assets WHERE asset_id=album_member.asset_id)
		 AND tag_state.library_id=album_member.library_id
		 AND tag_state.active_user_tag_revision_id IS NOT NULL
		JOIN carlina.user_tag_revision_members tag_member
		  ON tag_member.user_tag_revision_id=tag_state.active_user_tag_revision_id
		 AND tag_member.asset_id=tag_state.asset_id
		 AND tag_member.revision_id=tag_state.revision_id
		 AND tag_member.library_id=tag_state.library_id
		WHERE album_member.album_id=$1::uuid AND album_member.included AND tag_member.node_id=$2::uuid`, albumID, tagLeafID).Scan(&intersection); err != nil {
		t.Fatal(err)
	}
	if intersection != tagCohorts.exact {
		t.Fatalf("album+exact-tag persisted intersection=%d, want exact cohort=%d", intersection, tagCohorts.exact)
	}

	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	filters := []struct {
		name   string
		filter CatalogFilter
	}{
		{name: "album_only", filter: CatalogFilter{AlbumID: albumID}},
		{name: "album_exact_tag", filter: CatalogFilter{AlbumID: albumID, ExactTagNodeIDs: []string{tagLeafID}}},
	}
	pages := make(map[string]struct {
		captureInitial, captureContinuation, filenameInitial, filenameContinuation TimelinePage
	}, len(filters))
	for _, filterCase := range filters {
		normalizedFilter, normalizeErr := NormalizeCatalogFilter(filterCase.filter)
		if normalizeErr != nil {
			t.Fatalf("normalize %s: %v", filterCase.name, normalizeErr)
		}
		initialCapture, captureErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, DateBasis: timelineDateBasisCapture, Direction: timelineDirectionNewest, Filter: normalizedFilter, Limit: 60})
		if captureErr != nil || len(initialCapture.Items) != 60 || initialCapture.NextCursor == "" {
			t.Fatalf("%s capture initial page=%d cursor=%q err=%v", filterCase.name, len(initialCapture.Items), initialCapture.NextCursor, captureErr)
		}
		continuationCapture, captureErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, DateBasis: timelineDateBasisCapture, Direction: timelineDirectionNewest, Filter: normalizedFilter, Limit: 60, Cursor: initialCapture.NextCursor})
		if captureErr != nil || len(continuationCapture.Items) != 60 || continuationCapture.Items[0].AssetID == initialCapture.Items[len(initialCapture.Items)-1].AssetID {
			t.Fatalf("%s capture continuation page=%d first=%+v err=%v", filterCase.name, len(continuationCapture.Items), continuationCapture.Items[:min(1, len(continuationCapture.Items))], captureErr)
		}
		initialFilename, filenameErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Sort: timelineSortFilenameAscending, Filter: normalizedFilter, Limit: 60})
		if filenameErr != nil || len(initialFilename.Items) != 60 || initialFilename.NextCursor == "" {
			t.Fatalf("%s filename initial page=%d cursor=%q err=%v", filterCase.name, len(initialFilename.Items), initialFilename.NextCursor, filenameErr)
		}
		continuationFilename, filenameErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Sort: timelineSortFilenameAscending, Filter: normalizedFilter, Limit: 60, Cursor: initialFilename.NextCursor})
		if filenameErr != nil || len(continuationFilename.Items) != 60 || continuationFilename.Items[0].AssetID == initialFilename.Items[len(initialFilename.Items)-1].AssetID {
			t.Fatalf("%s filename continuation page=%d first=%+v err=%v", filterCase.name, len(continuationFilename.Items), continuationFilename.Items[:min(1, len(continuationFilename.Items))], filenameErr)
		}
		pages[filterCase.name] = struct {
			captureInitial, captureContinuation, filenameInitial, filenameContinuation TimelinePage
		}{initialCapture, continuationCapture, initialFilename, continuationFilename}
	}
	filter := filters[1].filter
	rangeAfter := sourceCaptureAt.Add(-time.Hour)
	rangeBefore := sourceCaptureAt.Add(time.Hour)
	sourceFilter := CatalogFilter{
		AlbumID:         albumID,
		ExactTagNodeIDs: []string{tagLeafID},
		FilenameTerms:   []string{"source"},
		CaptureAfter:    &rangeAfter,
		CaptureBefore:   &rangeBefore,
	}
	roots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: filter, Limit: 10})
	if err != nil || len(roots.Sources) != 1 || roots.Sources[0].PhotoCount < 1 {
		t.Fatalf("album Folders source counts=%+v err=%v", roots.Sources, err)
	}
	entries, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: []string{fixture.LibraryID}, SourceID: fixture.SourceGrantID, Path: "/", Filter: filter, Limit: 10})
	if err != nil || len(entries.Entries) != 1 || entries.Entries[0].Item == nil {
		t.Fatalf("album Folders entries=%+v err=%v", entries.Entries, err)
	}
	rangedRoots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: sourceFilter, Limit: 10})
	if err != nil || len(rangedRoots.Sources) != 1 || rangedRoots.Sources[0].PhotoCount != 1 {
		t.Fatalf("album+tag+filename+capture Folders source counts=%+v err=%v", rangedRoots.Sources, err)
	}
	rangedEntries, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: []string{fixture.LibraryID}, SourceID: fixture.SourceGrantID, Path: "/", Filter: sourceFilter, Limit: 10})
	if err != nil || len(rangedEntries.Entries) != 1 || rangedEntries.Entries[0].Item == nil || rangedEntries.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("album+tag+filename+capture Folders entries=%+v err=%v", rangedEntries.Entries, err)
	}
	t.Logf("album predicate 140k assets=%d album_cohort=%d exact_tag_cohort=%d album_exact_tag_intersection=%d folders_sources=%d folders_entries=%d", albumPredicateScaleMembers, cohort, tagCohorts.exact, intersection, len(roots.Sources), len(entries.Entries))

	planCases := []struct {
		name   string
		sort   string
		last   TimelineItem
		flags  bool
		filter CatalogFilter
	}{
		{name: "album_capture_initial", sort: timelineSortCaptureNewest, flags: false, filter: filters[0].filter},
		{name: "album_capture_continuation", sort: timelineSortCaptureNewest, last: pages["album_only"].captureInitial.Items[len(pages["album_only"].captureInitial.Items)-1], flags: true, filter: filters[0].filter},
		{name: "album_filename_initial", sort: timelineSortFilenameAscending, flags: false, filter: filters[0].filter},
		{name: "album_filename_continuation", sort: timelineSortFilenameAscending, last: pages["album_only"].filenameInitial.Items[len(pages["album_only"].filenameInitial.Items)-1], flags: true, filter: filters[0].filter},
		{name: "album_tag_capture_initial", sort: timelineSortCaptureNewest, flags: false, filter: filters[1].filter},
		{name: "album_tag_capture_continuation", sort: timelineSortCaptureNewest, last: pages["album_exact_tag"].captureInitial.Items[len(pages["album_exact_tag"].captureInitial.Items)-1], flags: true, filter: filters[1].filter},
		{name: "album_tag_filename_initial", sort: timelineSortFilenameAscending, flags: false, filter: filters[1].filter},
		{name: "album_tag_filename_continuation", sort: timelineSortFilenameAscending, last: pages["album_exact_tag"].filenameInitial.Items[len(pages["album_exact_tag"].filenameInitial.Items)-1], flags: true, filter: filters[1].filter},
	}
	albumInitialPlans := make(map[string]albumPredicatePlanEvidence, 2)
	for _, planCase := range planCases {
		plan := explainCatalogAlbumTimelinePlan(t, ctx, pool, fixture.UserID, fixture.LibraryID, planCase.filter, planCase.sort, planCase.flags, planCase.last)
		planText := strings.ToLower(string(plan.raw))
		if plan.evidence.offsetNodes != 0 || plan.evidence.historyRelations {
			t.Fatalf("%s plan scanned album history/offset: %s", planCase.name, planText)
		}
		if plan.evidence.albumMemberNodes == 0 || plan.evidence.limitNodes == 0 || plan.evidence.limitRows < 1 || plan.evidence.limitRows > 61 || plan.evidence.limitLoops > 1 {
			t.Fatalf("%s plan omitted current membership/runtime evidence: %s", planCase.name, planText)
		}
		if plan.evidence.albumMemberSeqScanLoops > 1 || plan.evidence.albumMemberSeqScanRows > float64(cohort)*2 {
			t.Fatalf("%s plan repeatedly scanned album current projection: %+v", planCase.name, plan.evidence)
		}
		if strings.Contains(planCase.name, "tag") && (plan.evidence.tagMemberNodes == 0 || plan.evidence.tagStateNodes == 0 || plan.evidence.tagHistoryNodes != 0 || plan.evidence.tagPerAssetHistoryScan) {
			t.Fatalf("%s plan did not use only current tag projection: %+v", planCase.name, plan.evidence)
		}
		if !planCase.flags && !strings.Contains(planCase.name, "tag") {
			albumInitialPlans[planCase.sort] = plan.evidence
		}
		t.Logf("album predicate 140k %s plan=%s root=(node=%s rows=%.0f loops=%.0f) limit=(nodes=%d rows=%.0f loops=%.0f) album_member=(nodes=%d rows=%.0f max_loops=%.0f seq_loops=%.0f seq_rows=%.0f) tag_member=(nodes=%d rows=%.0f max_loops=%.0f) tag_state=(nodes=%d rows=%.0f max_loops=%.0f) indexes=%v", planCase.name, compactPlan(plan.raw), plan.evidence.rootNode, plan.evidence.rootRows, plan.evidence.rootLoops, plan.evidence.limitNodes, plan.evidence.limitRows, plan.evidence.limitLoops, plan.evidence.albumMemberNodes, plan.evidence.albumMemberRows, plan.evidence.albumMemberMaxLoops, plan.evidence.albumMemberSeqScanLoops, plan.evidence.albumMemberSeqScanRows, plan.evidence.tagMemberNodes, plan.evidence.tagMemberRows, plan.evidence.tagMemberMaxLoops, plan.evidence.tagStateNodes, plan.evidence.tagStateRows, plan.evidence.tagStateMaxLoops, plan.evidence.indexNames)
	}
	for _, baselineCase := range []struct {
		name string
		sort string
	}{
		{name: "capture", sort: timelineSortCaptureNewest},
		{name: "filename", sort: timelineSortFilenameAscending},
	} {
		baseline := explainCatalogAlbumTimelinePlan(t, ctx, pool, fixture.UserID, fixture.LibraryID, CatalogFilter{}, baselineCase.sort, false, TimelineItem{})
		if baseline.evidence.albumMemberNodes != 0 || baseline.evidence.limitNodes == 0 || baseline.evidence.limitRows < 1 {
			t.Fatalf("unfiltered %s baseline unexpectedly used album projection: %+v", baselineCase.name, baseline.evidence)
		}
		album := albumInitialPlans[baselineCase.sort]
		if album.executionMS > baseline.evidence.executionMS*10+1500 {
			t.Fatalf("album-only %s plan regressed against same-corpus unfiltered baseline: album=%.3fms baseline=%.3fms", baselineCase.name, album.executionMS, baseline.evidence.executionMS)
		}
		t.Logf("album predicate 140k baseline_%s plan=%s root=(node=%s rows=%.0f loops=%.0f) limit=(nodes=%d rows=%.0f loops=%.0f) album_execution_ms=%.3f", baselineCase.name, compactPlan(baseline.raw), baseline.evidence.rootNode, baseline.evidence.rootRows, baseline.evidence.rootLoops, baseline.evidence.limitNodes, baseline.evidence.limitRows, baseline.evidence.limitLoops, album.executionMS)
	}
	folderPlans := []struct {
		name    string
		entries bool
		filter  CatalogFilter
	}{
		{name: "folders_sources_album_tag", entries: false, filter: filter},
		{name: "folders_entries_album_tag", entries: true, filter: filter},
		{name: "folders_sources_album_tag_filename_range", entries: false, filter: sourceFilter},
		{name: "folders_entries_album_tag_filename_range", entries: true, filter: sourceFilter},
	}
	for _, folderPlan := range folderPlans {
		plan := explainCatalogAlbumFolderPlan(t, ctx, pool, fixture.UserID, fixture.LibraryID, fixture.SourceGrantID, "/", folderPlan.filter, folderPlan.entries)
		planText := strings.ToLower(string(plan.raw))
		if plan.evidence.offsetNodes != 0 || plan.evidence.historyRelations || plan.evidence.tagHistoryNodes != 0 || plan.evidence.tagPerAssetHistoryScan {
			t.Fatalf("%s plan scanned history/offset: %s", folderPlan.name, planText)
		}
		if plan.evidence.limitNodes == 0 || plan.evidence.limitRows < 1 || plan.evidence.albumMemberNodes == 0 || plan.evidence.tagMemberNodes == 0 || plan.evidence.tagStateNodes == 0 {
			t.Fatalf("%s plan omitted nonempty current projections: %+v", folderPlan.name, plan.evidence)
		}
		if plan.evidence.albumMemberSeqScanLoops > 1 || plan.evidence.albumMemberSeqScanRows > float64(cohort)*2 {
			t.Fatalf("%s plan repeatedly scanned album current projection: %+v", folderPlan.name, plan.evidence)
		}
		maxAlbumLoops := float64(2)
		if catalogFilterHasTagPredicates(folderPlan.filter) {
			maxAlbumLoops = float64(tagCohorts.exact)
		}
		if plan.evidence.albumMemberMaxLoops > maxAlbumLoops {
			t.Fatalf("%s plan exceeded bounded current tag frontier for indexed album probes: %+v", folderPlan.name, plan.evidence)
		}
		if plan.evidence.correctionNodes > 0 && plan.evidence.sourceFrontierRows > 0 && plan.evidence.correctionMaxLoops > plan.evidence.sourceFrontierRows {
			t.Fatalf("%s plan evaluated capture corrections beyond the source frontier: %+v", folderPlan.name, plan.evidence)
		}
		if strings.Contains(folderPlan.name, "filename_range") {
			if plan.evidence.correctionNodes == 0 || plan.evidence.correctionMaxLoops < 1 {
				t.Fatalf("%s plan did not nonvacuously evaluate the capture selector: %+v", folderPlan.name, plan.evidence)
			}
			if plan.evidence.sourceFrontierObserved && plan.evidence.sourceFrontierRows <= 0 {
				t.Fatalf("%s plan reported an empty authorized source frontier: %+v", folderPlan.name, plan.evidence)
			}
			if plan.evidence.filteredFrontierObserved && plan.evidence.filteredFrontierRows <= 0 {
				t.Fatalf("%s plan reported an empty filtered source frontier: %+v", folderPlan.name, plan.evidence)
			}
			if plan.evidence.correctionMaxLoops > 1 {
				t.Fatalf("%s plan evaluated the known one-source capture selector more than once: %+v", folderPlan.name, plan.evidence)
			}
		}
		t.Logf("album predicate 140k %s plan=%s root=(node=%s rows=%.0f loops=%.0f) limit=(nodes=%d rows=%.0f loops=%.0f) album_member=(nodes=%d rows=%.0f max_loops=%.0f seq_rows=%.0f) tag_member=(nodes=%d rows=%.0f max_loops=%.0f) tag_state=(nodes=%d rows=%.0f max_loops=%.0f) source_frontier_rows=%.0f filtered_frontier_rows=%.0f correction_max_loops=%.0f indexes=%v", folderPlan.name, compactPlan(plan.raw), plan.evidence.rootNode, plan.evidence.rootRows, plan.evidence.rootLoops, plan.evidence.limitNodes, plan.evidence.limitRows, plan.evidence.limitLoops, plan.evidence.albumMemberNodes, plan.evidence.albumMemberRows, plan.evidence.albumMemberMaxLoops, plan.evidence.albumMemberSeqScanRows, plan.evidence.tagMemberNodes, plan.evidence.tagMemberRows, plan.evidence.tagMemberMaxLoops, plan.evidence.tagStateNodes, plan.evidence.tagStateRows, plan.evidence.tagStateMaxLoops, plan.evidence.sourceFrontierRows, plan.evidence.filteredFrontierRows, plan.evidence.correctionMaxLoops, plan.evidence.indexNames)
	}
}

func seedCatalogAlbumPredicateScaleRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture, albumID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	var memberHead, orderHead, blobID string
	if err := tx.QueryRow(ctx, `SELECT head_album_member_revision_id::text FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, albumID, fixture.ManagedAssetID).Scan(&memberHead); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT head_album_member_order_revision_id::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, albumID, fixture.ManagedAssetID).Scan(&orderHead); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT blob_id::text FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE catalog_album_scale_rows(n bigint PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,job_id uuid NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO catalog_album_scale_rows SELECT n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$1::bigint) AS series(n)`, albumPredicateScaleMembers); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id,created_at) SELECT asset_id,$1::uuid,'2020-01-01T00:00:00Z'::timestamptz+n*interval '1 second' FROM catalog_album_scale_rows`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM catalog_album_scale_rows`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,captured_at,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,$1::uuid,$2::uuid,1,'album-scale-'||lpad(n::text,6,'0')||'.jpg','image/jpeg',128,repeat('a',64),'ready',32,24,32,24,1,'2020-01-01T00:00:00Z'::timestamptz+n*interval '1 second','album-scale-v1',clock_timestamp(),job_id FROM catalog_album_scale_rows`, fixture.LibraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets asset SET current_revision_id=rows.revision_id FROM catalog_album_scale_rows rows WHERE asset.asset_id=rows.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) SELECT $1::uuid,asset_id,$2::uuid,1,$3::uuid,true,n+2 FROM catalog_album_scale_rows WHERE n % 50 = 0`, albumID, fixture.LibraryID, memberHead); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) SELECT $1::uuid,asset_id,$2::uuid,n+2,1,$3::uuid,true,(n+2)*1024 FROM catalog_album_scale_rows WHERE n % 50 = 0`, albumID, fixture.LibraryID, orderHead); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET next_ordinal=$2::bigint,updated_at=clock_timestamp() WHERE album_id=$1::uuid`, albumID, albumPredicateScaleMembers+3); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func applyCatalogAlbumScaleSourceTag(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture, actor tags.Actor, leafID, suffix string) {
	t.Helper()
	repository, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, tags.UserTagInput{
		AssetID: fixture.SourceAssetID, RevisionID: fixture.SourceRevisionID, ExpectedGeneration: 0,
		ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{leafID},
		IdempotencyKey: "catalog-album-scale-source-tag-" + suffix,
	}); err != nil {
		t.Fatalf("tag source fixture for Folders scale plan: %v", err)
	}
}

type albumPredicatePlan struct {
	raw      []byte
	evidence albumPredicatePlanEvidence
}

type albumPredicatePlanEvidence struct {
	captureCorrectionPlanEvidence
	rootNode                  string
	rootRows                  float64
	rootLoops                 float64
	albumMemberNodes          int
	albumMemberRows           float64
	albumMemberMaxLoops       float64
	albumMemberSeqScanLoops   float64
	albumMemberSeqScanRows    float64
	tagMemberRows             float64
	tagStateRows              float64
	limitNodes                int
	limitRows                 float64
	limitLoops                float64
	offsetNodes               int
	historyRelations          bool
	sourceFrontierRows        float64
	filteredFrontierRows      float64
	sourceFrontierObserved    bool
	filteredFrontierObserved  bool
	sourceIdentityRows        float64
	sourceIdentityObserved    bool
	candidateFrontierRows     float64
	candidateFrontierObserved bool
}

func inspectCatalogAlbumPredicatePlan(document map[string]any) albumPredicatePlanEvidence {
	evidence := albumPredicatePlanEvidence{captureCorrectionPlanEvidence: inspectCaptureCorrectionPlan(document)}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		nodeType, _ := node["Node Type"].(string)
		cteName, _ := node["CTE Name"].(string)
		for key := range node {
			if strings.EqualFold(key, "Offset") {
				evidence.offsetNodes++
			}
		}
		if relation == "album_revisions" || relation == "album_member_revisions" || relation == "album_member_order_revisions" || relation == "user_tag_revisions" {
			evidence.historyRelations = true
		}
		loops := numberFromPlan(node["Actual Loops"])
		if loops == 0 {
			loops = 1
		}
		rows := numberFromPlan(node["Actual Rows"])
		if cteName == "authorized_visible_source_assets" {
			evidence.sourceFrontierObserved = true
			evidence.sourceFrontierRows += rows * loops
		}
		if cteName == "filtered_authorized_source_assets" {
			evidence.filteredFrontierObserved = true
			evidence.filteredFrontierRows += rows * loops
		}
		if cteName == "authorized_source_identities" {
			evidence.sourceIdentityObserved = true
			evidence.sourceIdentityRows += rows * loops
		}
		if cteName == "catalog_filter_candidates" {
			evidence.candidateFrontierObserved = true
			evidence.candidateFrontierRows += rows * loops
		}
		if strings.EqualFold(nodeType, "Limit") {
			evidence.limitNodes++
			if evidence.limitNodes == 1 {
				evidence.limitRows = rows
				evidence.limitLoops = loops
			}
		}
		switch relation {
		case "album_member_states":
			evidence.albumMemberNodes++
			evidence.albumMemberRows += rows
			if loops > evidence.albumMemberMaxLoops {
				evidence.albumMemberMaxLoops = loops
			}
			if strings.Contains(nodeType, "Seq Scan") {
				if loops > evidence.albumMemberSeqScanLoops {
					evidence.albumMemberSeqScanLoops = loops
				}
				evidence.albumMemberSeqScanRows += rows * loops
			}
		case "user_tag_revision_members":
			evidence.tagMemberRows += rows
		case "user_tag_states":
			evidence.tagStateRows += rows
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if childNode, ok := child.(map[string]any); ok {
				walk(childNode)
			}
		}
	}
	if root, ok := document["Plan"].(map[string]any); ok {
		evidence.rootNode, _ = root["Node Type"].(string)
		evidence.rootRows = numberFromPlan(root["Actual Rows"])
		evidence.rootLoops = numberFromPlan(root["Actual Loops"])
		walk(root)
	}
	return evidence
}

func explainCatalogAlbumTimelinePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID string, filter CatalogFilter, sort string, cursorActive bool, last TimelineItem) albumPredicatePlan {
	t.Helper()
	patterns := catalogFilenameLikePatterns(filter)
	var cursorAt any
	var cursorName string
	var cursorRank int
	var cursorAsset string
	if cursorActive {
		cursorAt = last.SortAt
		cursorName = last.SortFilename
		cursorRank = last.CaptureRank
		cursorAsset = last.AssetID
	}
	args := []any{userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "", patterns[0], patterns[1], patterns[2], patterns[3], nil, nil, cursorActive, cursorRank, cursorAt, cursorName, cursorAsset, 61}
	args = append(args, catalogPredicateArguments(filter)...)
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+timelineQuerySQLWithFilter(sort, false, filter), args...).Scan(&raw); err != nil {
		t.Fatalf("explain %s: %v", sort, err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode %s plan: %v", sort, err)
	}
	return albumPredicatePlan{raw: raw, evidence: inspectCatalogAlbumPredicatePlan(documents[0])}
}

func explainCatalogAlbumFolderPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID, sourceID, path string, filter CatalogFilter, entries bool) albumPredicatePlan {
	t.Helper()
	patterns := catalogFilenameLikePatterns(filter)
	var query string
	var args []any
	if entries {
		query = folderFoldersVisibleSourceAssetsSQL(9, 13, 14, filter, 15, 16, false) + `
,
descendants AS (
	SELECT visible_source_assets.*,
		CASE WHEN $4::text = '/' THEN substr(normalized_path, 2)
			 ELSE substr(normalized_path, length($4::text) + 2)
		END AS tail
	FROM visible_source_assets
	WHERE source_id = $3::text
	  AND (
		$4::text = '/'
		OR left(normalized_path, length($4::text) + 1) = $4::text || '/'
	  )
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
		args = []any{userID, []string{libraryID}, sourceID, path, nil, nil, nil, 11, patterns[0], patterns[1], patterns[2], patterns[3], nil, nil}
	} else {
		query = folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true) + folderLegacyAuthorizedSourceIdentitiesCTE(filter) + `
,
source_counts AS (
	SELECT source_id, kind, library_id, name AS library_name, count(DISTINCT asset_id)::bigint AS photo_count
	FROM visible_source_assets
	GROUP BY source_id, kind, library_id, name
),
numbered_authorized_source_identities AS (
	SELECT identity.*,
		row_number() OVER (PARTITION BY identity.kind ORDER BY identity.library_name, identity.library_id, identity.source_id) AS source_ordinal,
		CASE identity.kind WHEN 'nextcloud_dav' THEN 0 ELSE 1 END AS kind_rank
	FROM authorized_source_identities AS identity
),
numbered_sources AS (
	SELECT identity.source_id, identity.kind, identity.library_id, identity.library_name,
		counts.photo_count, identity.source_ordinal, identity.kind_rank
	FROM numbered_authorized_source_identities AS identity
	JOIN source_counts AS counts ON counts.source_id = identity.source_id
)
SELECT source_id, kind, library_id, library_name, photo_count, source_ordinal, kind_rank
FROM numbered_sources
WHERE $9::integer IS NULL
   OR (kind_rank, library_name, library_id, source_id) > ($9::integer, $10::text, $11::text, $12::text)
ORDER BY kind_rank, library_name, library_id, source_id
LIMIT $13`
		args = []any{userID, []string{libraryID}, patterns[0], patterns[1], patterns[2], patterns[3], nil, nil, nil, nil, nil, nil, 11}
	}
	args = append(args, catalogPredicateArguments(filter)...)
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+query, args...).Scan(&raw); err != nil {
		t.Fatalf("explain folders entries=%t: %v", entries, err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode folders entries=%t plan: %v", entries, err)
	}
	return albumPredicatePlan{raw: raw, evidence: inspectCatalogAlbumPredicatePlan(documents[0])}
}

func compactPlan(plan []byte) string {
	var documents []map[string]any
	if json.Unmarshal(plan, &documents) != nil || len(documents) != 1 {
		return string(plan)
	}
	return fmt.Sprintf("planning=%v execution=%v", documents[0]["Planning Time"], documents[0]["Execution Time"])
}
