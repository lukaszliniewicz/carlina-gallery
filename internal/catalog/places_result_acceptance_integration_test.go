//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport/sessionpolicy"
)

// TestPlacesResultPostgreSQLAcceptance exercises the complete schema48 path:
// an actor-bound map token creates a private result, the result is resolved in
// the same repeatable-read transaction as the catalog page, and the normal
// Timeline authorization/source checks still apply.
func TestPlacesResultPostgreSQLAcceptance(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p := openPlacesResultAcceptanceDatabase(t, ctx, databaseURL)
	t.Cleanup(p.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "places.result." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, suffix, storeKey)
	hiddenAssetID := insertPlacesResultExtraAsset(t, ctx, p, fixture.LibraryID, suffix, storeKey)
	setPlacesResultLocations(t, ctx, p, fixture, hiddenAssetID)

	identityRepository := newPlacesResultIdentityRepository(t, p)
	session := insertPlacesResultSession(t, ctx, p, fixture.UserID, suffix+"-primary")
	mapToken, _, err := identityRepository.IssueMapFilter(ctx, session, []string{fixture.LibraryID})
	if err != nil {
		t.Fatalf("IssueMapFilter() error = %v", err)
	}
	resultRepository, err := places.NewResultRepository(p, identityRepository)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}

	result, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: -179.99, South: -80, East: 179.99, North: 80},
	})
	if err != nil {
		t.Fatalf("CreateResultScope() error = %v", err)
	}
	if result.ID == "" || !result.ExpiresAt.After(time.Now().UTC()) {
		t.Fatalf("CreateResultScope() = %+v, want opaque live result", result)
	}
	for _, statement := range []string{
		`UPDATE carlina.places_result_scopes SET west=west WHERE result_id=$1::uuid`,
		`UPDATE carlina.places_result_scope_members SET library_id=library_id WHERE result_id=$1::uuid`,
	} {
		_, updateErr := p.Exec(ctx, statement, result.ID)
		var postgresError *pgconn.PgError
		if !errors.As(updateErr, &postgresError) || postgresError.Code != "55000" {
			t.Fatalf("immutable Places result update error = %v, want SQLSTATE 55000", updateErr)
		}
	}

	page, scope := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if len(page.Items) != 2 || !timelineContainsAsset(page, fixture.ManagedAssetID) ||
		!timelineContainsAsset(page, fixture.SourceAssetID) || timelineContainsAsset(page, hiddenAssetID) {
		t.Fatalf("exact/coarse/hidden result page = %+v; want exact+coarse only", page.Items)
	}
	serialized, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"longitude", "latitude", "point", "west", "south", "east", "north", "selector_digest"} {
		if strings.Contains(string(serialized), `"`+forbidden+`"`) {
			t.Fatalf("Places result Timeline leaked private location field %q: %s", forbidden, serialized)
		}
	}
	if scope.SelectorDigest == "" || scope.CursorDigest == "" || len(scope.LibraryIDs) != 1 {
		t.Fatalf("resolved Places scope = %+v, want bounded cursor authority", scope)
	}

	// A coarse release is matched against its released cell centroid, never the
	// private canonical point. Prove both halves with disjoint tiny selectors.
	var coarseLongitude, coarseLatitude float64
	if err := p.QueryRow(ctx, `
		SELECT ST_X(released),ST_Y(released)
		FROM (
			SELECT ST_SetSRID(ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(point,5))),4326) AS released
			FROM carlina.asset_locations WHERE asset_id=$1::uuid
		) AS coarse`, fixture.SourceAssetID).Scan(&coarseLongitude, &coarseLatitude); err != nil {
		t.Fatal(err)
	}
	if coarseLongitude > -179.0001 && coarseLongitude < -178.9999 && coarseLatitude > 9.9999 && coarseLatitude < 10.0001 {
		t.Fatalf("coarse fixture centroid (%f,%f) does not separate from its canonical point", coarseLongitude, coarseLatitude)
	}
	canonicalOnly, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: -179.0001, South: 9.9999, East: -178.9999, North: 10.0001},
	})
	if err != nil {
		t.Fatal(err)
	}
	canonicalPage, _ := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, canonicalOnly.ID, TimelineOptions{Limit: 20})
	if timelineContainsAsset(canonicalPage, fixture.SourceAssetID) {
		t.Fatal("coarse release matched its private canonical point")
	}
	releasedOnly, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: coarseLongitude - 0.0001, South: coarseLatitude - 0.0001, East: coarseLongitude + 0.0001, North: coarseLatitude + 0.0001},
	})
	if err != nil {
		t.Fatal(err)
	}
	releasedPage, _ := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, releasedOnly.ID, TimelineOptions{Limit: 20})
	if !timelineContainsAsset(releasedPage, fixture.SourceAssetID) {
		t.Fatal("coarse release did not match its released display point")
	}

	// Selected-library location changes advance only the result cursor domain.
	pageOne, scopeBefore := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 1})
	if pageOne.NextCursor == "" {
		t.Fatal("one-item Places result page did not produce a continuation cursor")
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.asset_locations SET point = ST_SetSRID(ST_MakePoint(178.9, 10), 4326) WHERE asset_id=$1::uuid`, fixture.ManagedAssetID); err != nil {
		t.Fatal(err)
	}
	_, scopeAfter := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if scopeBefore.CursorDigest == scopeAfter.CursorDigest {
		t.Fatal("selected-library location mutation did not advance Places cursor digest")
	}
	if _, err := placesResultPageWithScope(t, ctx, p, browser, fixture.UserID, scopeAfter,
		TimelineOptions{Limit: 1, Cursor: pageOne.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("stale Places cursor error = %v, want ErrInvalidTimelineQuery", err)
	}

	// A separate library's location epoch is deliberately outside the result.
	unrelatedLibraryID := insertPlacesResultUnrelatedLibrary(t, ctx, p, fixture.UserID, suffix, storeKey)
	if _, err := p.Exec(ctx, `UPDATE carlina.places_result_library_states SET cursor_epoch=cursor_epoch+1, updated_at=clock_timestamp() WHERE library_id=$1::uuid`, unrelatedLibraryID); err != nil {
		t.Fatal(err)
	}
	pageTwo, scopeAfterSelected := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 1})
	if pageTwo.NextCursor == "" {
		t.Fatal("fresh Places page did not produce a continuation cursor")
	}
	_, scopeAfterUnrelated := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if scopeAfterSelected.CursorDigest != scopeAfterUnrelated.CursorDigest {
		t.Fatal("unrelated-library epoch changed selected Places cursor digest")
	}
	if _, err := placesResultPageWithScope(t, ctx, p, browser, fixture.UserID, scopeAfterUnrelated,
		TimelineOptions{Limit: 1, Cursor: pageTwo.NextCursor}); err != nil {
		t.Fatalf("cursor after unrelated-library mutation = %v, want accepted", err)
	}

	// A selected membership precision transition is also part of the result
	// cursor authority, independent of location-row epochs.
	precisionPage, precisionBefore := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 1})
	if precisionPage.NextCursor == "" {
		t.Fatal("precision cursor fixture did not produce a continuation")
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.library_memberships SET location_precision='coarse' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	_, precisionAfter := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if precisionBefore.CursorDigest == precisionAfter.CursorDigest {
		t.Fatal("membership precision transition did not fence the Places cursor")
	}
	if _, err := placesResultPageWithScope(t, ctx, p, browser, fixture.UserID, precisionAfter,
		TimelineOptions{Limit: 1, Cursor: precisionPage.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("pre-precision Places cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.library_memberships SET location_precision='exact' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}

	// Timeline revalidates the current-ready revision and source authority at
	// page time; a previously issued result never grants stale visibility.
	if _, err := p.Exec(ctx, `UPDATE carlina.asset_revisions SET state='pending_metadata' WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}
	page, _ = placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if timelineContainsAsset(page, fixture.ManagedAssetID) {
		t.Fatal("non-ready current revision remained visible in Places result")
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready' WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked', revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	page, _ = placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 20})
	if timelineContainsAsset(page, fixture.SourceAssetID) {
		t.Fatal("revoked source remained visible in Places result")
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.source_grants SET state='active', revoked_at=NULL WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}

	// Antimeridian bounds use the same opaque result contract and admit both
	// sides without putting geometry in the safe scope or page projection.
	anti, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: 170, South: -20, East: -170, North: 20},
	})
	if err != nil {
		t.Fatalf("antimeridian CreateResultScope() error = %v", err)
	}
	antiPage, _ := placesResultPage(t, ctx, p, resultRepository, browser,
		fixture.UserID, session.ID, anti.ID, TimelineOptions{Limit: 20})
	if len(antiPage.Items) != 2 || !timelineContainsAsset(antiPage, fixture.ManagedAssetID) || !timelineContainsAsset(antiPage, fixture.SourceAssetID) {
		t.Fatalf("antimeridian Places result = %+v, want both released points", antiPage.Items)
	}

	// Unknown, foreign, expired, and post-session-deletion scopes all collapse
	// to the same unavailable result without revealing existence.
	unknownID := "00000000-0000-4000-8000-000000000001"
	if _, err := resolvePlacesResultScope(t, ctx, p, resultRepository, fixture.UserID, session.ID, unknownID); !errors.Is(err, places.ErrResultScopeUnavailable) {
		t.Fatalf("unknown scope error = %v, want ErrResultScopeUnavailable", err)
	}
	foreignID := "00000000-0000-4000-8000-000000000002"
	if _, err := resolvePlacesResultScope(t, ctx, p, resultRepository, foreignID, session.ID, result.ID); !errors.Is(err, places.ErrResultScopeUnavailable) {
		t.Fatalf("foreign-user scope error = %v, want ErrResultScopeUnavailable", err)
	}
	expiredID := insertExpiredPlacesResultScope(t, ctx, p, fixture.UserID, session.ID, fixture.LibraryID)
	if _, err := resolvePlacesResultScope(t, ctx, p, resultRepository, fixture.UserID, session.ID, expiredID); !errors.Is(err, places.ErrResultScopeUnavailable) {
		t.Fatalf("expired scope error = %v, want ErrResultScopeUnavailable", err)
	}
	if _, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: -20, South: -20, East: 20, North: 20},
	}); err != nil {
		t.Fatalf("CreateResultScope() after expired scope = %v", err)
	}
	var expiredExists bool
	if err := p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.places_result_scopes WHERE result_id=$1::uuid)`, expiredID).Scan(&expiredExists); err != nil {
		t.Fatal(err)
	}
	if expiredExists {
		t.Fatal("expired Places scope was not opportunistically purged")
	}

	cascadeSession := insertPlacesResultSession(t, ctx, p, fixture.UserID, suffix+"-cascade")
	cascadeToken, _, err := identityRepository.IssueMapFilter(ctx, cascadeSession, []string{fixture.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	cascadeResult, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: cascadeSession.ID}, MapFilterToken: cascadeToken,
		Bounds: places.Bounds{West: -20, South: -20, East: 20, North: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `DELETE FROM carlina.sessions WHERE session_id=$1::uuid`, cascadeSession.ID); err != nil {
		t.Fatal(err)
	}
	var scopeExists, memberExists bool
	if err := p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.places_result_scopes WHERE result_id=$1::uuid)`, cascadeResult.ID).Scan(&scopeExists); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.places_result_scope_members WHERE result_id=$1::uuid)`, cascadeResult.ID).Scan(&memberExists); err != nil {
		t.Fatal(err)
	}
	if scopeExists || memberExists {
		t.Fatalf("session cascade left private result rows: scope=%t member=%t", scopeExists, memberExists)
	}

	_ = scope
}

func TestPlacesResultTimelineExplainContract(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p := openPlacesResultAcceptanceDatabase(t, ctx, databaseURL)
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "places.explain." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, suffix, storeKey)
	hiddenAssetID := insertPlacesResultExtraAsset(t, ctx, p, fixture.LibraryID, suffix, storeKey)
	setPlacesResultLocations(t, ctx, p, fixture, hiddenAssetID)
	identityRepository := newPlacesResultIdentityRepository(t, p)
	session := insertPlacesResultSession(t, ctx, p, fixture.UserID, suffix+"-explain")
	mapToken, _, err := identityRepository.IssueMapFilter(ctx, session, []string{fixture.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	resultRepository, err := places.NewResultRepository(p, identityRepository)
	if err != nil {
		t.Fatal(err)
	}
	result, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
		Bounds: places.Bounds{West: -179.99, South: -80, East: 179.99, North: 80},
	})
	if err != nil {
		t.Fatal(err)
	}
	locationScope, err := NewTimelineLocationResultScope(result.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		sort string
	}{
		{name: "capture keyset", sort: timelineSortCaptureNewest},
		{name: "filename keyset", sort: timelineSortFilenameAscending},
	} {
		t.Run(test.name, func(t *testing.T) {
			options, err := NormalizeTimelineOptions(TimelineOptions{Sort: test.sort, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			statement := timelineQuerySQLWithFilterAndLocationResult(options.Sort, false, CatalogFilter{}, locationScope)
			args := []any{fixture.UserID, options.LibraryIDs, options.DateBasis, nil, nil, "", "", "", "",
				"%", "%", "%", "%", nil, nil, false, 0, nil, "", "", options.Limit + 1, result.ID}
			plan := explainPlacesResultTimeline(t, ctx, p, statement, args...)
			if strings.Contains(strings.ToUpper(plan), " OFFSET ") || strings.Contains(plan, "places_result_scope_members_history") || strings.Contains(plan, "cluster") {
				t.Fatalf("Places %s plan contains an unbounded pagination/history/cluster expansion:\n%s", test.name, plan)
			}
			if !strings.Contains(strings.ToUpper(statement), "LIMIT $21") {
				t.Fatalf("Places %s SQL lost bounded keyset LIMIT: %s", test.name, statement)
			}
		})
	}

}

// TestPlacesResultSelectorParityPostgreSQL proves that the selector frozen in
// a v2 map token drives both the visible map relation and the opaque result
// Timeline. The browser never carries the selector after map issuance.
func TestPlacesResultSelectorParityPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p := openPlacesResultAcceptanceDatabase(t, ctx, databaseURL)
	t.Cleanup(p.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "places.selector." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, suffix, storeKey)
	setPlacesResultLocations(t, ctx, p, fixture, insertPlacesResultExtraAsset(t, ctx, p, fixture.LibraryID, suffix, storeKey))
	identityRepository := newPlacesResultIdentityRepository(t, p)
	session := insertPlacesResultSession(t, ctx, p, fixture.UserID, suffix+"-selector")
	resultRepository, err := places.NewResultRepository(p, identityRepository)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mapRepository, err := places.New(p)
	if err != nil {
		t.Fatal(err)
	}
	actor := catalogTagFixtureActor(t, ctx, p, fixture.UserID, fixture.LibraryID, suffix)
	tagRepository, err := tags.NewRepository(p)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := tagRepository.TaxonomyStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	leafID, branchID := catalogTagLeafAndBranch(t, taxonomy.Nodes)
	if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
		AssetID: fixture.SourceAssetID, RevisionID: fixture.SourceRevisionID, ExpectedGeneration: 0,
		ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{leafID},
		IdempotencyKey: "places-selector-tag-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	privatePreferences, err := preferences.NewRepository(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := privatePreferences.ApplyPreference(ctx, actorToPreferenceActor(actor), preferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0,
		Operation: preferences.Set, Favorite: true, IdempotencyKey: "places-selector-private-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	libraryPreferences, err := librarypreferences.NewRepository(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := libraryPreferences.ApplyPreference(ctx, libraryPreferenceActor(actor), librarypreferences.PreferenceInput{
		AssetID: fixture.SourceAssetID, ExpectedRevisionID: fixture.SourceRevisionID, ExpectedGeneration: 0,
		Operation: librarypreferences.Set, Favorite: true, IdempotencyKey: "places-selector-library-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	albumID, _ := insertCatalogAlbum(t, ctx, p, fixture.LibraryID, actor.UserID, actor.SessionID, "Places selector "+suffix,
		[]struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}})
	rawCapturedAt := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := p.Exec(ctx, `UPDATE carlina.asset_revisions SET captured_at=$1 WHERE revision_id=$2::uuid`, rawCapturedAt, fixture.SourceRevisionID); err != nil {
		t.Fatal(err)
	}
	correctedAt := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	appendCatalogCorrection(t, ctx, p, fixture, suffix+"-selector", 1, "set", correctedAt, correctedAt, 0, "")
	captureAfter := correctedAt.Add(-time.Second)

	for _, test := range []struct {
		name     string
		selector catalogpredicate.Selector
		want     []string
	}{
		{
			name:     "empty scalar",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}},
			want:     []string{fixture.ManagedAssetID, fixture.SourceAssetID},
		},
		{
			name: "scalar filename and frozen sort",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{FilenameTerms: []string{"managed"}}},
			want: []string{fixture.ManagedAssetID},
		},
		{
			name: "effective capture correction not raw revision date",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{CaptureAfter: &captureAfter}},
			want: []string{fixture.SourceAssetID},
		},
		{
			name: "exact tag",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{ExactTagNodeIDs: []string{leafID}}},
			want: []string{fixture.SourceAssetID},
		},
		{
			name: "branch tag",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{TagBranchNodeIDs: []string{branchID}}},
			want: []string{fixture.SourceAssetID},
		},
		{
			name: "private preference",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{Favorite: true}},
			want: []string{fixture.ManagedAssetID},
		},
		{
			name: "library preference",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{LibraryFavorite: true}},
			want: []string{fixture.SourceAssetID},
		},
		{
			name: "static album",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{AlbumID: albumID}},
			want: []string{fixture.ManagedAssetID},
		},
		{
			name: "combined scalar",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Scalar: &catalogpredicate.Filter{FilenameTerms: []string{"source"}, ExactTagNodeIDs: []string{leafID}, LibraryFavorite: true, CaptureAfter: &captureAfter}},
			want: []string{fixture.SourceAssetID},
		},
		{
			name: "boolean filename disjunction",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Expression: &catalogpredicate.Expression{Version: catalogpredicate.ExpressionVersion, Root: catalogpredicate.ExpressionRoot{AnyOf: []catalogpredicate.ExpressionClause{
					{FilenameTerms: []string{"managed"}}, {FilenameTerms: []string{"source"}},
				}}}},
			want: []string{fixture.ManagedAssetID, fixture.SourceAssetID},
		},
		{
			name: "boolean tag disjunction",
			selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
				Expression: &catalogpredicate.Expression{Version: catalogpredicate.ExpressionVersion, Root: catalogpredicate.ExpressionRoot{AnyOf: []catalogpredicate.ExpressionClause{
					{TagIDs: []string{leafID}}, {FilenameTerms: []string{"managed"}},
				}}}},
			want: []string{fixture.ManagedAssetID, fixture.SourceAssetID},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mapToken, _, issueErr := identityRepository.IssueMapFilterWithSelector(ctx, session, []string{fixture.LibraryID}, test.selector)
			if issueErr != nil {
				t.Fatal(issueErr)
			}
			scope, resolveErr := identityRepository.ResolveMapAccess(ctx, mapToken)
			if resolveErr != nil {
				t.Fatal(resolveErr)
			}
			viewport, viewportErr := mapRepository.Viewport(ctx, scope, places.ViewportQuery{Bounds: places.Bounds{West: -179.99, South: -80, East: 179.99, North: 80}, Zoom: 22})
			if viewportErr != nil {
				t.Fatal(viewportErr)
			}
			assertPlacesViewportAssetSet(t, viewport, test.want)

			result, createErr := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
				Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: mapToken,
				Bounds: places.Bounds{West: -179.99, South: -80, East: 179.99, North: 80},
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			page, resolved := placesResultPage(t, ctx, p, resultRepository, browser, fixture.UserID, session.ID, result.ID, TimelineOptions{Limit: 10})
			assertTimelineAssetSet(t, page, test.want)
			if resolved.Selector.Digest() != scope.SelectorDigest || resolved.Selector.Sort != test.selector.Sort {
				t.Fatalf("frozen selector = %+v, scope digest=%q", resolved.Selector.Descriptor(), scope.SelectorDigest)
			}
			wantSort := test.selector.Sort
			if wantSort == "" {
				wantSort = timelineSortCaptureNewest
			}
			if page.Sort != wantSort {
				t.Fatalf("projected result sort = %q, want %q", page.Sort, wantSort)
			}
			if test.selector.Sort == "filename_ascending" && len(page.Items) == 2 && page.Items[0].AssetID != fixture.ManagedAssetID {
				t.Fatalf("frozen filename sort = %+v, want managed first", page.Items)
			}
		})
	}

	// Predicate authority is live rather than an issuance-time permission. Its
	// guarded projection epoch rotates both map cache identity and the frozen
	// result Timeline cursor before a continuation can silently change.
	epochSelector := catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Sort: "filename_ascending",
		Expression: &catalogpredicate.Expression{Version: catalogpredicate.ExpressionVersion, Root: catalogpredicate.ExpressionRoot{AnyOf: []catalogpredicate.ExpressionClause{
			{TagIDs: []string{leafID}}, {FilenameTerms: []string{"managed"}},
		}}}}
	epochToken, _, err := identityRepository.IssueMapFilterWithSelector(ctx, session, []string{fixture.LibraryID}, epochSelector)
	if err != nil {
		t.Fatal(err)
	}
	mapBefore, err := identityRepository.ResolveMapAccess(ctx, epochToken)
	if err != nil {
		t.Fatal(err)
	}
	epochResult, err := resultRepository.CreateResultScope(ctx, places.ResultScopeCreateInput{
		Actor: places.ResultActor{UserID: fixture.UserID, SessionID: session.ID}, MapFilterToken: epochToken,
		Bounds: places.Bounds{West: -179.99, South: -80, East: 179.99, North: 80},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, oldScope := placesResultPage(t, ctx, p, resultRepository, browser, fixture.UserID, session.ID, epochResult.ID, TimelineOptions{Limit: 1})
	if first.NextCursor == "" {
		t.Fatalf("tag predicate result first page = %+v, want continuation", first)
	}
	if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
		AssetID: fixture.SourceAssetID, RevisionID: fixture.SourceRevisionID, ExpectedGeneration: 1,
		ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{},
		IdempotencyKey: "places-selector-tag-clear-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	mapAfter, err := identityRepository.ResolveMapAccess(ctx, epochToken)
	if err != nil {
		t.Fatal(err)
	}
	if mapBefore.CacheKey == mapAfter.CacheKey {
		t.Fatal("tag projection epoch did not rotate map cache identity")
	}
	if _, err := placesResultPageWithScope(t, ctx, p, browser, fixture.UserID, oldScope, TimelineOptions{Limit: 1, Cursor: first.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("tag projection continuation error = %v, want invalid Timeline cursor", err)
	}

	// Schema 62 makes legacy result documents structurally impossible; malformed
	// v2 private documents still fail closed at resolution.
	var malformedResultID string
	malformedTransaction, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer malformedTransaction.Rollback(ctx) //nolint:errcheck
	if err := malformedTransaction.QueryRow(ctx, `
		INSERT INTO carlina.places_result_scopes(
			selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,created_at,expires_at)
		VALUES('places-result-v2',$1,'{}'::jsonb,$2::uuid,$3::uuid,-20,-20,20,20,false,5,clock_timestamp(),clock_timestamp()+interval '1 minute')
		RETURNING result_id::text`, strings.Repeat("e", 64), fixture.UserID, session.ID).Scan(&malformedResultID); err != nil {
		t.Fatal(err)
	}
	if _, err := malformedTransaction.Exec(ctx, `INSERT INTO carlina.places_result_scope_members(result_id,library_id) VALUES($1::uuid,$2::uuid)`, malformedResultID, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if err := malformedTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := resolvePlacesResultScope(t, ctx, p, resultRepository, fixture.UserID, session.ID, malformedResultID); !errors.Is(err, places.ErrResultScopeUnavailable) {
		t.Fatalf("malformed v2 result = %v, want unavailable", err)
	}
	_, legacyErr := p.Exec(ctx, `
		INSERT INTO carlina.places_result_scopes(
			selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,created_at,expires_at)
		VALUES('places-result-v1',$1,'{}'::jsonb,$2::uuid,$3::uuid,-20,-20,20,20,false,5,clock_timestamp(),clock_timestamp()+interval '1 minute')`, strings.Repeat("e", 64), fixture.UserID, session.ID)
	var legacyPostgres *pgconn.PgError
	if !errors.As(legacyErr, &legacyPostgres) || legacyPostgres.Code != "23514" {
		t.Fatalf("legacy result insert = %v, want selector-version constraint", legacyErr)
	}
}

func assertPlacesViewportAssetSet(t *testing.T, viewport places.Viewport, want []string) {
	t.Helper()
	got := make(map[string]bool, len(viewport.Features))
	for _, feature := range viewport.Features {
		if feature.Properties.Kind != "photo" || feature.Properties.AssetID == "" {
			t.Fatalf("expected unclustered photo features, got %+v", viewport.Features)
		}
		got[feature.Properties.AssetID] = true
	}
	if len(got) != len(want) {
		t.Fatalf("map selector assets = %v, want %v", got, want)
	}
	for _, assetID := range want {
		if !got[assetID] {
			t.Fatalf("map selector assets = %v, missing %s", got, assetID)
		}
	}
}

func openPlacesResultAcceptanceDatabase(t *testing.T, ctx context.Context, databaseURL string) *pgxpool.Pool {
	t.Helper()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newPlacesResultIdentityRepository(t *testing.T, p *pgxpool.Pool) *identity.Repository {
	t.Helper()
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := identity.New(p, hasher, sessionpolicy.Default())
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

func insertPlacesResultSession(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, label string) identity.Session {
	t.Helper()
	hash := sha256.Sum256([]byte("places-result-session-token:" + label))
	csrf := sha256.Sum256([]byte("places-result-session-csrf:" + label))
	var sessionID string
	if err := p.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, $3, auth_revision, clock_timestamp()+interval '30 minutes', clock_timestamp()+interval '1 hour'
		FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, hex.EncodeToString(hash[:]), hex.EncodeToString(csrf[:])).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	return identity.Session{
		ID: sessionID, User: identity.User{ID: userID}, CreatedAt: now,
		LastSeenAt: now, IdleExpiresAt: now.Add(30 * time.Minute), AbsoluteExpiresAt: now.Add(time.Hour),
	}
}

func insertPlacesResultExtraAsset(t *testing.T, ctx context.Context, p *pgxpool.Pool, libraryID, suffix, storeKey string) string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	assetID := insertCatalogVisibilityAsset(t, ctx, tx, libraryID, mustPlacesResultStoreID(t, ctx, tx, libraryID), "original", "hidden-"+suffix, "hidden.jpg")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return assetID
}

func mustPlacesResultStoreID(t *testing.T, ctx context.Context, tx pgx.Tx, libraryID string) string {
	t.Helper()
	var storeID string
	if err := tx.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	return storeID
}

func setPlacesResultLocations(t *testing.T, ctx context.Context, p *pgxpool.Pool, fixture catalogSourceVisibilityFixture, hiddenAssetID string) {
	t.Helper()
	rows := []struct {
		assetID, revisionID, policy string
		longitude, latitude         float64
	}{
		{fixture.ManagedAssetID, fixture.ManagedRevisionID, "exact", 179.0, 10.0},
		{fixture.SourceAssetID, fixture.SourceRevisionID, "coarse", -179.0, 10.0},
	}
	var hiddenRevisionID string
	if err := p.QueryRow(ctx, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id=$1::uuid`, hiddenAssetID).Scan(&hiddenRevisionID); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, struct {
		assetID, revisionID, policy string
		longitude, latitude         float64
	}{hiddenAssetID, hiddenRevisionID, "hidden", 12, 12})
	for _, row := range rows {
		if _, err := p.Exec(ctx, `
			INSERT INTO carlina.asset_locations(revision_id,asset_id,library_id,source,source_revision,point,release_policy)
			VALUES($1::uuid,$2::uuid,$3::uuid,'exif','places-result-v1',ST_SetSRID(ST_MakePoint($4,$5),4326),$6)`,
			row.revisionID, row.assetID, fixture.LibraryID, row.longitude, row.latitude, row.policy); err != nil {
			t.Fatal(err)
		}
	}
}

func insertPlacesResultUnrelatedLibrary(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, suffix, storeKey string) string {
	t.Helper()
	var storeID, libraryID string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, storeKey+"-unrelated").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, p, "places.unrelated."+suffix, "Places unrelated "+suffix, storeID, storeID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := p.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'viewer',$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func placesResultPage(t *testing.T, ctx context.Context, p *pgxpool.Pool, resultRepository *places.ResultRepository, browser *BrowserCatalog, userID, sessionID, resultID string, options TimelineOptions) (TimelinePage, places.TimelineScope) {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scope, err := resultRepository.ResolveTimelineScopeInTransaction(ctx, tx, places.ResultActor{UserID: userID, SessionID: sessionID}, resultID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := browser.TimelinePlacesResultInTransaction(ctx, tx, scope, options)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return page, scope
}

func placesResultPageWithScope(t *testing.T, ctx context.Context, p *pgxpool.Pool, browser *BrowserCatalog, userID string, scope places.TimelineScope, options TimelineOptions) (TimelinePage, error) {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	page, err := browser.TimelinePlacesResultInTransaction(ctx, tx, scope, options)
	if err != nil {
		return TimelinePage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return page, nil
}

func resolvePlacesResultScope(t *testing.T, ctx context.Context, p *pgxpool.Pool, resultRepository *places.ResultRepository, userID, sessionID, resultID string) (places.TimelineScope, error) {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scope, err := resultRepository.ResolveTimelineScopeInTransaction(ctx, tx, places.ResultActor{UserID: userID, SessionID: sessionID}, resultID)
	if err != nil {
		return places.TimelineScope{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return scope, nil
}

func insertExpiredPlacesResultScope(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, sessionID, libraryID string) string {
	t.Helper()
	selector := catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}}
	selectorDocument, err := selector.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var resultID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.places_result_scopes(selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,created_at,expires_at)
		VALUES('places-result-v2',$1,$2::jsonb,$3::uuid,$4::uuid,-20,-20,20,20,false,5,clock_timestamp()-interval '2 seconds',clock_timestamp()-interval '1 second')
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

func explainPlacesResultTimeline(t *testing.T, ctx context.Context, p *pgxpool.Pool, statement string, args ...any) string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan=off; SET LOCAL enable_indexscan=off; SET LOCAL enable_indexonlyscan=off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN (COSTS OFF) "+statement, args...)
	if err != nil {
		t.Fatalf("EXPLAIN Places Timeline: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String()
}

func timelineContainsAsset(page TimelinePage, assetID string) bool {
	for _, item := range page.Items {
		if item.AssetID == assetID {
			return true
		}
	}
	return false
}
