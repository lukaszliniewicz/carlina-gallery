//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestSmartAlbumItemsTimelinePlan140k uses the same 140k production-shaped
// fixture and exact Timeline SQL as the catalog album scale gate, but binds an
// opaque smart-album internal cursor scope and exercises initial plus
// continuation pages. It intentionally admits only current static/tag
// projections and the effective-date selector; smart-album history is not a
// catalog execution relation.
func TestSmartAlbumItemsTimelinePlan140k(t *testing.T) {
	if os.Getenv("CARLINA_SMART_ALBUM_SCALE") != "1" {
		t.Skip("CARLINA_SMART_ALBUM_SCALE=1 is required for the smart Items 140k plan gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	storeKey := "catalog.smart-items-scale." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC), nil)
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "smart-items-scale-"+suffix)
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID,
		"Smart Items scale album", []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}})
	seedCatalogAlbumPredicateScaleRows(t, ctx, pool, fixture, albumID)
	// Give the same 1/50 cohort used by the static album a selective lexical
	// witness. Keeping the numeric suffix intact preserves the competing tag
	// cohorts seeded below (1/10 tagged, 1/100 exact leaf).
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='smart-scale-'||split_part(split_part(source_filename,'-',3),'.',1)||'.jpg' WHERE library_id=$1::uuid AND source_filename LIKE 'album-scale-%' AND split_part(split_part(source_filename,'-',3),'.',1)::bigint % 50=0`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	tagLeafID, _ := seedCatalogTagScaleProjection(t, ctx, pool, fixture.LibraryID, fixture.UserID)
	applyCatalogAlbumScaleSourceTag(t, ctx, pool, fixture, actor, tagLeafID, suffix)
	for _, relation := range []string{"assets", "asset_revisions", "blobs", "album_member_states", "user_tag_states", "user_tag_revision_members"} {
		if _, err := pool.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}
	// The shared 140k corpus spans roughly two days from 2020-01-01. Keep the
	// half-open range deliberately nonselective so filename/tag/album frontiers
	// remain nonvacuous while the effective-date selector is exercised.
	after := time.Date(2019, 12, 31, 0, 0, 0, 0, time.UTC)
	before := time.Date(2020, 1, 4, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name               string
		filter             CatalogFilter
		maxCorrectionLoops float64
		wantAlbum          bool
		wantTag            bool
	}{
		{name: "term_and_range", filter: CatalogFilter{FilenameTerms: []string{"smart-scale"}, CaptureAfter: &after, CaptureBefore: &before}, maxCorrectionLoops: albumPredicateScaleExpectedMembers},
		{name: "static_and_exact_tag", filter: CatalogFilter{AlbumID: albumID, ExactTagNodeIDs: []string{tagLeafID}}, maxCorrectionLoops: albumPredicateScaleExpectedMembers, wantAlbum: true, wantTag: true},
		{name: "term_static_exact_tag_range", filter: CatalogFilter{FilenameTerms: []string{"smart-scale"}, AlbumID: albumID, ExactTagNodeIDs: []string{tagLeafID}, CaptureAfter: &after, CaptureBefore: &before}, maxCorrectionLoops: albumPredicateScaleExpectedMembers, wantAlbum: true, wantTag: true},
	}
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			filter, err := NormalizeCatalogFilter(test.filter)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := NewTimelineInternalScope("smart-album-items-v1", "scale-"+test.name, "generation-1", "head-scale", "expression-scale", timelineSortCaptureOldest)
			if err != nil {
				t.Fatal(err)
			}
			initial := runSmartScaleTimelinePage(t, ctx, pool, browser, fixture.UserID, fixture.LibraryID, filter, scope, "")
			if len(initial.Items) != 60 || initial.NextCursor == "" {
				t.Fatalf("initial page = %d cursor=%q, want 60 and cursor", len(initial.Items), initial.NextCursor)
			}
			continuation := runSmartScaleTimelinePage(t, ctx, pool, browser, fixture.UserID, fixture.LibraryID, filter, scope, initial.NextCursor)
			if len(continuation.Items) != 60 {
				t.Fatalf("continuation page = %d, want 60", len(continuation.Items))
			}
			for _, planCase := range []struct {
				label  string
				last   TimelineItem
				active bool
			}{
				{label: "initial", active: false},
				{label: "continuation", last: initial.Items[len(initial.Items)-1], active: true},
			} {
				plan := explainSmartScaleTimelinePlan(t, ctx, pool, fixture.UserID, fixture.LibraryID, filter, planCase.active, planCase.last)
				if plan.evidence.historyRelations || plan.evidence.offsetNodes != 0 {
					t.Fatalf("%s plan scanned history/used OFFSET: %s", planCase.label, compactPlan(plan.raw))
				}
				if plan.evidence.limitNodes == 0 || plan.evidence.limitRows == 0 || plan.evidence.limitLoops > 1 {
					t.Fatalf("%s plan limit evidence = %+v", planCase.label, plan.evidence)
				}
				if plan.evidence.correctionNodes == 0 || plan.evidence.correctionMaxLoops < 1 || plan.evidence.correctionMaxLoops > test.maxCorrectionLoops {
					t.Fatalf("%s plan effective selector evidence = %+v", planCase.label, plan.evidence)
				}
				if test.wantAlbum && plan.evidence.albumMemberNodes == 0 {
					t.Fatalf("%s plan omitted current static-album projection: %+v", planCase.label, plan.evidence)
				}
				if test.wantTag && (plan.evidence.tagMemberNodes == 0 || plan.evidence.tagStateNodes == 0 || plan.evidence.tagHistoryNodes != 0) {
					t.Fatalf("%s plan omitted current-only tag projection: %+v", planCase.label, plan.evidence)
				}
				if stringsContainsAny(string(plan.raw), "smart_album_revisions", "offset") {
					t.Fatalf("%s raw plan exposed forbidden relation/offset: %s", planCase.label, plan.raw)
				}
				t.Logf("smart Items 140k %s %s plan=%s root=%s rows=%.0f correction_max_loops=%.0f tag_rows=%.0f album_rows=%.0f indexes=%v", test.name, planCase.label, compactPlan(plan.raw), plan.evidence.rootNode, plan.evidence.rootRows, plan.evidence.correctionMaxLoops, plan.evidence.tagMemberRows, plan.evidence.albumMemberRows, plan.evidence.indexNames)
			}
		})
	}
}

func runSmartScaleTimelinePage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, browser *BrowserCatalog, userID, libraryID string, filter CatalogFilter, scope TimelineInternalScope, cursor string) TimelinePage {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	page, err := browser.TimelineInTransaction(ctx, tx, userID, TimelineOptions{LibraryIDs: []string{libraryID}, Sort: timelineSortCaptureOldest, Filter: filter, Cursor: cursor, Limit: 60}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return page
}

func explainSmartScaleTimelinePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID string, filter CatalogFilter, cursorActive bool, last TimelineItem) albumPredicatePlan {
	t.Helper()
	patterns := catalogFilenameLikePatterns(filter)
	var cursorAt any
	var cursorName, cursorAsset string
	var cursorRank int
	if cursorActive {
		cursorAt, cursorName, cursorAsset, cursorRank = last.SortAt, last.SortFilename, last.AssetID, last.CaptureRank
	}
	args := []any{userID, []string{libraryID}, timelineDateBasisCapture, nil, nil, "", "", "/", "", patterns[0], patterns[1], patterns[2], patterns[3], nullableTimelineTime(filter.CaptureAfter), nullableTimelineTime(filter.CaptureBefore), cursorActive, cursorRank, cursorAt, cursorName, cursorAsset, 61}
	args = append(args, catalogPredicateArguments(filter)...)
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+timelineQuerySQLWithFilter(timelineSortCaptureOldest, false, filter), args...).Scan(&raw); err != nil {
		t.Fatalf("explain smart scale timeline: %v", err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode smart scale plan: %v", err)
	}
	return albumPredicatePlan{raw: raw, evidence: inspectCatalogAlbumPredicatePlan(documents[0])}
}

func stringsContainsAny(value string, terms ...string) bool {
	for _, term := range terms {
		if strings.Contains(strings.ToLower(value), strings.ToLower(term)) {
			return true
		}
	}
	return false
}
