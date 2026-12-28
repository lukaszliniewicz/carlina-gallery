//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestSearchResultPagePostgreSQLAcceptance exercises the public catalog side
// of an opaque semantic result. The catalog receives only the actor-bound
// result ID/digest and still rechecks current revision, blob, membership, and
// source authority on every page and continuation.
func TestSearchResultPagePostgreSQLAcceptance(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "search.result.catalog." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, suffix, storeKey)
	actorSession := insertCatalogSearchResultSession(t, ctx, p, fixture.UserID, suffix)
	resultID, selectorDigest := insertCatalogSearchResultSnapshot(t, ctx, p, fixture, actorSession)
	browser, err := NewBrowserCatalog(p, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	scope := SearchResultPageScope{ResultID: resultID, UserID: fixture.UserID, SessionID: actorSession, SelectorDigest: selectorDigest}

	first, err := catalogSearchResultPage(t, ctx, p, browser, scope, "", 1)
	if err != nil {
		t.Fatalf("first SearchResultPageInTransaction() error = %v", err)
	}
	if len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first search result page = %+v, want one item and continuation", first)
	}
	second, err := catalogSearchResultPage(t, ctx, p, browser, scope, first.NextCursor, 1)
	if err != nil {
		t.Fatalf("continuation SearchResultPageInTransaction() error = %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].AssetID == first.Items[0].AssetID || second.NextCursor != "" {
		t.Fatalf("continuation page = %+v, want remaining item and no cursor", second)
	}
	if strings.Contains(first.NextCursor, fixture.ManagedAssetID) || strings.Contains(first.NextCursor, "model") || strings.Contains(first.NextCursor, "score") {
		t.Fatalf("cursor visibly contains private result identity: %q", first.NextCursor)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(first.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	var cursorFields map[string]json.RawMessage
	if err := json.Unmarshal(decoded, &cursorFields); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"asset", "rank", "model", "score", "vector"} {
		if _, exists := cursorFields[forbidden]; exists {
			t.Fatalf("cursor contains forbidden field %q: %s", forbidden, decoded)
		}
	}
	if _, err := catalogSearchResultPage(t, ctx, p, browser, scope, first.NextCursor+"x", 1); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("tampered cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
	foreignScope := scope
	foreignScope.SelectorDigest = strings.Repeat("f", 64)
	if _, err := catalogSearchResultPage(t, ctx, p, browser, foreignScope, first.NextCursor, 1); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("scope-rebound cursor error = %v, want ErrInvalidTimelineQuery", err)
	}

	// The saved ranked item is not a media authorization. Current asset state,
	// current revision, and current blob authority are independently checked.
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.assets SET state='trashed', trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, fixture.ManagedAssetID)
	page, err := catalogSearchResultPage(t, ctx, p, browser, scope, "", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID || page.NextCursor != "" {
		t.Fatalf("hidden first result page = %+v, %v; want ordinal 2 immediately and no cursor", page, err)
	}
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("disabled managed asset page = %+v, %v; want source item only", page, err)
	}
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.assets SET state='active', trashed_at=NULL WHERE asset_id=$1::uuid`, fixture.ManagedAssetID)
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.source_objects SET state='missing', missing_at=clock_timestamp() WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.ManagedAssetID {
		t.Fatalf("revoked source page = %+v, %v; want managed item only", page, err)
	}
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.source_objects SET state='active', missing_at=NULL WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.blobs SET state='deleting' WHERE blob_id=(SELECT blob_id FROM carlina.asset_revisions WHERE revision_id=$1::uuid)`, fixture.ManagedRevisionID)
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("missing managed blob page = %+v, %v; want source item only", page, err)
	}

	// Direct DML cannot mutate or truncate the private result snapshot.
	for _, statement := range []string{
		`UPDATE carlina.search_result_scopes SET selector_digest=selector_digest WHERE result_id=$1::uuid`,
		`UPDATE carlina.search_result_scope_items SET ordinal=ordinal WHERE result_id=$1::uuid`,
	} {
		_, updateErr := p.Exec(ctx, statement, resultID)
		assertCatalogSearchResultSQLState(t, updateErr, "55000")
	}
	_, err = p.Exec(ctx, `TRUNCATE carlina.search_result_scope_items`)
	assertCatalogSearchResultSQLState(t, err, "55000")
}

func catalogSearchResultPage(t *testing.T, ctx context.Context, p *pgxpool.Pool, browser *BrowserCatalog, scope SearchResultPageScope, cursor string, limit int) (TimelinePage, error) {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return TimelinePage{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	page, err := browser.SearchResultPageInTransaction(ctx, tx, scope, cursor, limit)
	if err != nil {
		return TimelinePage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return TimelinePage{}, err
	}
	return page, nil
}

func insertCatalogSearchResultSession(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, suffix string) string {
	t.Helper()
	token := sha256.Sum256([]byte("catalog-search-result-session:" + suffix))
	var sessionID string
	if err := p.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '1 hour')
		RETURNING session_id::text
	`, userID, hex.EncodeToString(token[:]), strings.Repeat("a", 64)).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func insertCatalogSearchResultSnapshot(t *testing.T, ctx context.Context, p *pgxpool.Pool, fixture catalogSourceVisibilityFixture, sessionID string) (string, string) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	selectorDigest := strings.Repeat("4", 64)
	var resultID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.search_result_scopes(selector_digest,user_id,session_id,created_at,expires_at)
		VALUES($1,$2::uuid,$3::uuid,clock_timestamp(),clock_timestamp()+interval '5 minutes') RETURNING result_id::text
	`, selectorDigest, fixture.UserID, sessionID).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	for ordinal, item := range []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}} {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_items(result_id,ordinal,asset_id,revision_id,library_id) VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5::uuid)`, resultID, ordinal+1, item.assetID, item.revisionID, fixture.LibraryID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultID, selectorDigest
}

func assertCatalogSearchResultSQLState(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("SQL operation succeeded, want SQLSTATE %s", want)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != want {
		t.Fatalf("SQL error = %v, want SQLSTATE %s", err, want)
	}
}
