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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Timeline is one page as smart albums and Places read it.
func (catalog *BrowserCatalog) Timeline(ctx context.Context, userID string, options TimelineOptions) (page TimelinePage, err error) {
	err = pgx.BeginTxFunc(ctx, catalog.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		page, err = catalog.TimelineInTransaction(ctx, transaction, userID, options, TimelineInternalScope{})
		return err
	})
	return page, err
}

func TestBrowserCatalogTagPredicatesUseCurrentHeadsAndFenceBothCursors(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.tag-predicates." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, suffix)
	tagRepository, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := tagRepository.TaxonomyStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	leafID, branchID := catalogTagLeafAndBranch(t, taxonomy.Nodes)
	for index, asset := range []struct{ assetID, revisionID string }{
		{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID},
	} {
		if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
			AssetID: asset.assetID, RevisionID: asset.revisionID, ExpectedGeneration: 0,
			ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{leafID},
			IdempotencyKey: "catalog-tag-set-" + suffix + "-" + strconv.Itoa(index+1),
		}); err != nil {
			t.Fatalf("set current tag %d: %v", index, err)
		}
	}
	managedCapturedAt := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	sourceCapturedAt := time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC)
	setTimelineFixtureDates(t, ctx, pool, fixture.ManagedAssetID, managedCapturedAt, &managedCapturedAt)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, sourceCapturedAt, &sourceCapturedAt)
	branchFilter := CatalogFilter{TagBranchNodeIDs: []string{branchID}}
	tagScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, branchFilter)
	noTagScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, CatalogFilter{})
	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: branchFilter, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("branch Timeline first page = %+v, %v; want cursor", page, err)
	}
	if exact, queryErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{ExactTagNodeIDs: []string{leafID}}, Limit: 10}); queryErr != nil || len(exact.Items) != 2 {
		t.Fatalf("exact Timeline = %+v, %v; want two active current heads", exact, queryErr)
	}
	unknownID := "00000000-0000-4000-8000-0000000002ff"
	if unknown, queryErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{ExactTagNodeIDs: []string{unknownID}}, Limit: 10}); queryErr != nil || len(unknown.Items) != 0 {
		t.Fatalf("unknown tag = %+v, %v; want safe empty result", unknown, queryErr)
	}
	if combined, queryErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{ExactTagNodeIDs: []string{leafID, unknownID}}, Limit: 10}); queryErr != nil || len(combined.Items) != 0 {
		t.Fatalf("AND tag predicate = %+v, %v; want empty", combined, queryErr)
	}
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{TagIDs: []string{unknownID}},
		{FilenameTerms: []string{"source"}},
	}}}
	if expressionPage, queryErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Expression: &expression, Limit: 10}); queryErr != nil || len(expressionPage.Items) != 1 || expressionPage.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("OR expression Timeline = %+v, %v; want exact source filename branch", expressionPage, queryErr)
	}
	if expressionFolders, queryErr := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Expression: &expression, Limit: 10}); queryErr != nil || len(expressionFolders.Entries) != 1 || expressionFolders.Entries[0].Item == nil || expressionFolders.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("OR expression Folders = %+v, %v; want exact source filename branch", expressionFolders, queryErr)
	}
	branchExpression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{TagBranchIDs: []string{branchID}},
		{FilenameTerms: []string{"catalog-expression-no-match-" + suffix}},
	}}}
	branchExpressionPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Expression: &branchExpression, Limit: 1})
	if err != nil || len(branchExpressionPage.Items) != 1 || branchExpressionPage.NextCursor == "" {
		t.Fatalf("tag-branch OR expression Timeline = %+v, %v; want first item and cursor", branchExpressionPage, err)
	}
	if branchExpressionPage.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("tag-branch OR expression Timeline item = %s, want source asset", branchExpressionPage.Items[0].AssetID)
	}
	if expressionFolders, queryErr := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Expression: &branchExpression, Limit: 10}); queryErr != nil || len(expressionFolders.Entries) != 1 || expressionFolders.Entries[0].Item == nil || expressionFolders.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("tag-branch OR expression Folders = %+v, %v; want source asset from branch clause", expressionFolders, queryErr)
	}
	dateExpression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{CaptureBefore: timePointer(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))},
		{CaptureAfter: timePointer(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))},
	}}}
	dateExpressionPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Expression: &dateExpression, Limit: 1})
	if err != nil || len(dateExpressionPage.Items) != 1 || dateExpressionPage.NextCursor == "" {
		t.Fatalf("date-only OR expression Timeline = %+v, %v; want first item and cursor", dateExpressionPage, err)
	}
	if dateExpressionPage.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("date-only OR expression Timeline item = %s, want source asset", dateExpressionPage.Items[0].AssetID)
	}
	if expressionFolders, queryErr := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Expression: &dateExpression, Limit: 10}); queryErr != nil || len(expressionFolders.Entries) != 1 || expressionFolders.Entries[0].Item == nil || expressionFolders.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("date-only OR expression Folders = %+v, %v; want source asset from after clause", expressionFolders, queryErr)
	}
	assertCatalogExpressionSetBasedExplain(t, ctx, pool, fixture, leafID, branchID)
	branchExpressionScopeBefore := catalogCursorScopeForExpressionTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, &branchExpression)
	dateExpressionScopeBefore := catalogCursorScopeForExpressionTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, &dateExpression)
	folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: branchFilter, Limit: 10})
	if err != nil || len(folders.Entries) != 1 || folders.Entries[0].Item == nil || folders.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("branch Folders = %+v, %v; want source-tag parity", folders, err)
	}

	// Deprecating a leaf does not rewrite its valid historical/current tag
	// member. The branch still includes it from the new complete taxonomy and
	// the old tag-active Timeline cursor is invalidated by taxonomy generation.
	taxonomy, err = tagRepository.ApplyTaxonomy(ctx, actor, tags.TaxonomyInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: tags.TaxonomyDeprecate,
		NodeID: leafID, IdempotencyKey: "catalog-tag-deprecate-" + suffix,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: branchFilter, Limit: 1, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("taxonomy-advanced Timeline cursor error = %v, want invalid", err)
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Expression: &branchExpression, Limit: 1, Cursor: branchExpressionPage.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("taxonomy-advanced tag-branch expression cursor error = %v, want invalid", err)
	}
	if dateExpressionScopeAfter := catalogCursorScopeForExpressionTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, &dateExpression); dateExpressionScopeAfter != dateExpressionScopeBefore {
		t.Fatalf("taxonomy mutation changed date-only expression cursor authority scope: before=%s after=%s", dateExpressionScopeBefore, dateExpressionScopeAfter)
	}
	dateExpressionContinuation, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Expression: &dateExpression, Limit: 1, Cursor: dateExpressionPage.NextCursor})
	if err != nil || len(dateExpressionContinuation.Items) != 1 || dateExpressionContinuation.Items[0].AssetID != fixture.ManagedAssetID {
		t.Fatalf("date-only expression cursor after taxonomy mutation = %+v, %v; want managed continuation", dateExpressionContinuation, err)
	}
	if branchExpressionScopeAfter := catalogCursorScopeForExpressionTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, &branchExpression); branchExpressionScopeAfter == branchExpressionScopeBefore {
		t.Fatal("taxonomy mutation did not invalidate tag-branch expression cursor authority scope")
	}
	if tagScopeAfter := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, branchFilter); tagScopeAfter == tagScopeBefore {
		t.Fatal("taxonomy mutation did not invalidate shared tag-active Timeline/Folders authority scope")
	}
	if noTagScopeAfter := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, CatalogFilter{}); noTagScopeAfter != noTagScopeBefore {
		t.Fatal("taxonomy mutation changed no-tag date-only cursor authority scope")
	}
	legacy, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: branchFilter, Limit: 10})
	if err != nil || len(legacy.Items) != 2 {
		t.Fatalf("deprecated legacy branch = %+v, %v; want both retained current heads", legacy, err)
	}
	// A new current tag head (here an explicit clear) advances the separate
	// catalog projection epoch and therefore invalidates the same tag-active
	// scope without perturbing no-tag date authority.
	tagScopeBeforeTagHead := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, branchFilter)
	if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
		AssetID: fixture.ManagedAssetID, RevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 1,
		ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{},
		IdempotencyKey: "catalog-tag-clear-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	if tagScopeAfterTagHead := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, branchFilter); tagScopeAfterTagHead == tagScopeBeforeTagHead {
		t.Fatal("current tag-head mutation did not invalidate shared Timeline/Folders authority scope")
	}
	// Source authority remains outside tag membership: revocation removes the
	// source item even though its current tag head is still present.
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
	revoked, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: branchFilter, Limit: 10})
	if !errors.Is(err, ErrAccessDenied) || len(revoked.Entries) != 0 {
		t.Fatalf("revoked tagged source = %+v, %v; want access denial", revoked, err)
	}
}

// assertCatalogExpressionSetBasedExplain executes both query families with
// the largest first-slice OR shape (four mixed exact/branch clauses). The SQL
// compiler assertions cover the no-correlated-recursion invariant; this live
// PostgreSQL check catches placeholder/type/CTE integration regressions.
func assertCatalogExpressionSetBasedExplain(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture, leafID, branchID string) {
	t.Helper()
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"alpha"}, TagIDs: []string{leafID}, TagBranchIDs: []string{branchID}},
		{FilenameTerms: []string{"bravo"}, TagIDs: []string{leafID}, TagBranchIDs: []string{branchID}},
		{FilenameTerms: []string{"charlie"}, TagIDs: []string{leafID}, TagBranchIDs: []string{branchID}},
		{FilenameTerms: []string{"delta"}, TagIDs: []string{leafID}, TagBranchIDs: []string{branchID}},
	}}}
	normalized, err := NormalizeTimelineOptions(TimelineOptions{Expression: &expression, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	compiled := catalogExpressionCompiledSQL(normalized.Expression, 16, "revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	arguments := []any{fixture.UserID, []string{fixture.LibraryID}, timelineDateBasisCapture, "%", "%", "%", "%", nil, nil, false, 0, nil, "", "", 2}
	arguments = append(arguments, compiled.Arguments...)
	assertCatalogExpressionExplainDocument(t, ctx, pool, timelineQuerySQLWithFilterAndExpressionAndLocationResult(timelineSortCaptureNewest, false, CatalogFilter{}, normalized.Expression, TimelineLocationResultScope{}), arguments...)

	base := folderFoldersVisibleSourceAssetsSQL(3, 7, 8, CatalogFilter{}, 14, 15, false)
	base = folderVisibleSourceAssetsSQLWithExpression(base, normalized.Expression, 9)
	folderArguments := []any{fixture.UserID, []string{fixture.LibraryID}, "%", "%", "%", "%", nil, nil}
	folderArguments = append(folderArguments, folderExpressionArguments(normalized.Expression)...)
	assertCatalogExpressionExplainDocument(t, ctx, pool, base+`SELECT count(*) FROM visible_source_assets`, folderArguments...)
}

func assertCatalogExpressionExplainDocument(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, arguments ...any) {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+statement, arguments...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode expression EXPLAIN: %v (%s)", err, raw)
	}
	plan := string(raw)
	for _, forbidden := range []string{"user_tag_revisions"} {
		if strings.Contains(plan, forbidden) {
			t.Fatalf("expression EXPLAIN entered forbidden %s shape: %s", forbidden, plan)
		}
	}
}

func catalogTagFixtureActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID, suffix string) tags.Actor {
	t.Helper()
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, userID)
	token := sha256.Sum256([]byte("catalog-tag-token-" + suffix))
	csrf := sha256.Sum256([]byte("catalog-tag-csrf-" + suffix))
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '5 minutes',clock_timestamp()+interval '10 minutes'
		FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text
	`, userID, hex.EncodeToString(token[:]), hex.EncodeToString(csrf[:])).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return tags.Actor{UserID: userID, SessionID: sessionID, CSRFHash: hex.EncodeToString(csrf[:]), RequestID: "catalog-tag-integration"}
}

func catalogTagLeafAndBranch(t *testing.T, nodes []tags.TaxonomyNode) (string, string) {
	t.Helper()
	parents := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		if node.ParentID != "" {
			parents[node.ParentID] = true
		}
	}
	for _, node := range nodes {
		if node.ParentID != "" && !parents[node.ID] {
			return node.ID, node.ParentID
		}
	}
	t.Fatal("seed taxonomy had no branch with a selectable leaf")
	return "", ""
}

func catalogCursorScopeForTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string, libraryIDs []string, filter CatalogFilter) string {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scope, err := catalogCursorAuthorityScopeDigestWithExpression(ctx, tx, userID, libraryIDs, filter, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return scope
}

func catalogCursorScopeForExpressionTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string, libraryIDs []string, expression *CatalogExpression) string {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scope, err := catalogCursorAuthorityScopeDigestWithExpression(ctx, tx, userID, libraryIDs, CatalogFilter{}, expression)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestBrowserCatalogTimelineQueryFiltersOrderingAndPagination(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.timeline-query." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	knownLatest := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID,
		"original", "timeline-known-latest-"+suffix, "known%_latest.jpg")
	knownEarliest := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID,
		"original", "timeline-known-earliest-"+suffix, "Cafe\u0301-known.jpg")
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	setTimelineFixtureDates(t, ctx, pool, fixture.ManagedAssetID, time.Date(2026, 8, 4, 9, 0, 0, 0, time.UTC), nil)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC), timePointer(time.Date(2026, 8, 2, 9, 0, 0, 0, time.UTC)))
	setTimelineFixtureDates(t, ctx, pool, knownLatest, time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC), timePointer(time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC)))
	setTimelineFixtureDates(t, ctx, pool, knownEarliest, time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC), timePointer(time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)))

	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, page, []string{knownLatest, fixture.SourceAssetID, knownEarliest, fixture.ManagedAssetID})
	labels := timelineDateLabels(page)
	if labels[knownLatest] != timelineItemDateCapture || labels[fixture.SourceAssetID] != timelineItemDateCapture ||
		labels[fixture.ManagedAssetID] != timelineItemDateImportFallback {
		t.Fatalf("capture date labels = %#v", labels)
	}

	importPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Sort: timelineSortImportNewest, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, importPage, []string{fixture.SourceAssetID, fixture.ManagedAssetID, knownLatest, knownEarliest})
	for _, item := range importPage.Items {
		if item.DateBasis != timelineItemDateImport {
			t.Fatalf("import item %s date basis = %q", item.AssetID, item.DateBasis)
		}
	}

	after := time.Date(2026, 8, 2, 9, 0, 0, 0, time.UTC)
	before := time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC)
	filtered, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Filter: CatalogFilter{FilenameTerms: []string{"source"}, CaptureAfter: &after, CaptureBefore: &before}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, filtered, []string{fixture.SourceAssetID})
	literalWildcards, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Filter: CatalogFilter{FilenameTerms: []string{"%_l"}}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, literalWildcards, []string{knownLatest})
	unicodeNormalized, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Filter: CatalogFilter{FilenameTerms: []string{"CAFÉ"}}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, unicodeNormalized, []string{knownEarliest})
	captureAfter := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	captureBefore := time.Date(2026, 8, 4, 0, 0, 0, 0, time.UTC)
	captureFiltered, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Filter: CatalogFilter{CaptureAfter: &captureAfter, CaptureBefore: &captureBefore}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, captureFiltered, []string{knownLatest, fixture.SourceAssetID, knownEarliest})
	filenameSorted, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Sort: timelineSortFilenameAscending, Limit: 10})
	if err != nil || len(filenameSorted.Items) != 4 || filenameSorted.NextCursor != "" {
		t.Fatalf("filename sort = %+v, %v", filenameSorted, err)
	}
	var filenamePages []TimelineItem
	filenameCursor := ""
	for {
		filenamePage, pageErr := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
			LibraryIDs: []string{strings.ToUpper(fixture.LibraryID)},
			Sort:       timelineSortFilenameAscending, Limit: 2, Cursor: filenameCursor,
		})
		if pageErr != nil {
			t.Fatal(pageErr)
		}
		filenamePages = append(filenamePages, filenamePage.Items...)
		filenameCursor = filenamePage.NextCursor
		if filenameCursor == "" {
			break
		}
	}
	if len(filenamePages) != len(filenameSorted.Items) {
		t.Fatalf("filename pagination returned %d items, want %d", len(filenamePages), len(filenameSorted.Items))
	}
	for index := range filenameSorted.Items {
		if filenamePages[index].AssetID != filenameSorted.Items[index].AssetID {
			t.Fatalf("filename pagination item %d = %s, want %s", index, filenamePages[index].AssetID, filenameSorted.Items[index].AssetID)
		}
	}

	assertTimelinePagesNoGapsOrDuplicates(t, ctx, browser, fixture.UserID, 4)
}

func TestBrowserCatalogFilenamePhraseParsesAndFiltersTimelineAndFolders(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.filename-phrase." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey, "Family Lake Source.jpg")
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	terms, err := ParseCatalogFilenameQuery(`"family lake"`)
	if err != nil {
		t.Fatal(err)
	}
	filter := CatalogFilter{FilenameTerms: terms}

	timeline, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: filter, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	assertTimelineOrder(t, timeline, []string{fixture.SourceAssetID})
	folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Filter: filter, Limit: 10,
	})
	if err != nil || len(folders.Entries) != 1 || folders.Entries[0].Name != "Family Lake Source.jpg" {
		t.Fatalf("Folders(filename phrase) = %+v, %v", folders, err)
	}
}

func setTimelineFixtureDates(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID string, createdAt time.Time, capturedAt *time.Time) {
	t.Helper()
	testsupport.Exec(t, pool, `UPDATE carlina.assets SET created_at = $2 WHERE asset_id = $1::uuid`, assetID, createdAt)
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = $2::timestamptz AT TIME ZONE 'UTC' WHERE asset_id = $1::uuid`, assetID, capturedAt)
}

func timePointer(value time.Time) *time.Time { return &value }

func assertTimelinePagesNoGapsOrDuplicates(t *testing.T, ctx context.Context, browser *BrowserCatalog, userID string, want int) {
	t.Helper()
	seen := make(map[string]struct{}, want)
	cursor := ""
	for pageNumber := 0; pageNumber < want+1; pageNumber++ {
		page, err := browser.Timeline(ctx, userID, TimelineOptions{Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 {
			if page.NextCursor != "" {
				t.Fatalf("empty timeline page has cursor %q", page.NextCursor)
			}
			break
		}
		if len(page.Items) != 1 {
			t.Fatalf("timeline page length = %d, want 1", len(page.Items))
		}
		if _, duplicate := seen[page.Items[0].AssetID]; duplicate {
			t.Fatalf("timeline cursor repeated asset %s", page.Items[0].AssetID)
		}
		seen[page.Items[0].AssetID] = struct{}{}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if len(seen) != want {
		t.Fatalf("timeline cursor returned %d unique assets, want %d", len(seen), want)
	}
}

func assertTimelineOrder(t *testing.T, page TimelinePage, want []string) {
	t.Helper()
	if len(page.Items) != len(want) {
		t.Fatalf("timeline items = %+v, want %v", page.Items, want)
	}
	for index, assetID := range want {
		if page.Items[index].AssetID != assetID {
			t.Fatalf("timeline item %d = %s, want %s; page=%+v", index, page.Items[index].AssetID, assetID, page.Items)
		}
	}
}

func timelineDateLabels(page TimelinePage) map[string]string {
	labels := make(map[string]string, len(page.Items))
	for _, item := range page.Items {
		labels[item.AssetID] = item.DateBasis
	}
	return labels
}
