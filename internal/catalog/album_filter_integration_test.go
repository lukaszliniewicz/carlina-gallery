//go:build integration

package catalog

import (
	"context"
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserCatalogAlbumPredicateAuthorizationParityAndCursorFence(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.album-filter." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	baseActor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "album-"+suffix)
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, baseActor.UserID, baseActor.SessionID,
		"Catalog album "+suffix,
		[]struct{ assetID, revisionID string }{{fixture.SourceAssetID, fixture.SourceRevisionID}, {fixture.ManagedAssetID, fixture.ManagedRevisionID}})

	filter := CatalogFilter{AlbumID: albumID}
	scopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: filter, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("album Timeline first page = %+v, %v; want one item and cursor", page, err)
	}
	folderPage, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		LibraryIDs: []string{fixture.LibraryID}, SourceID: fixture.SourceGrantID, Path: "/", Filter: filter, Limit: 10,
	})
	if err != nil || len(folderPage.Entries) != 1 || folderPage.Entries[0].Item == nil || folderPage.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("album Folders = %+v, %v; want the same visible source member", folderPage, err)
	}
	folderScope := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	if folderScope != scopeBefore {
		t.Fatal("Timeline and Folders album authority scopes diverged")
	}

	// An unrelated album generation must not invalidate the requested album's
	// cursor authority component.
	unrelatedID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, baseActor.UserID, baseActor.SessionID,
		"Unrelated "+suffix, []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}})
	if scopeAfterUnrelated := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter); scopeAfterUnrelated != scopeBefore {
		t.Fatal("unrelated album generation invalidated requested album scope")
	}

	// Adding a current member advances the exact matching album generation and
	// must reject the old Timeline cursor. The album query itself remains opaque.
	removeCatalogAlbumMember(t, ctx, pool, albumID, fixture.LibraryID, fixture.ManagedAssetID, fixture.ManagedRevisionID, baseActor.UserID, baseActor.SessionID)
	if scopeAfterMatch := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter); scopeAfterMatch == scopeBefore {
		t.Fatal("matching album generation did not invalidate authority scope")
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: filter, Limit: 1, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("stale album Timeline cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
	remaining, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: filter, Limit: 10})
	if err != nil || len(remaining.Items) != 1 || remaining.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("excluded album member Timeline = %+v, %v; want source member only", remaining, err)
	}

	// An unknown album identity is an ordinary empty predicate. It does not
	// return an authorization error or an existence-specific scope component.
	unknown := CatalogFilter{AlbumID: "00000000-0000-4000-8000-0000000004ff"}
	unknownPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: unknown, Limit: 10})
	if err != nil || len(unknownPage.Items) != 0 {
		t.Fatalf("unknown album Timeline = %+v, %v; want safe empty result", unknownPage, err)
	}
	unknownFolder, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: []string{fixture.LibraryID}, SourceID: fixture.SourceGrantID, Path: "/", Filter: unknown, Limit: 10})
	if err != nil || len(unknownFolder.Entries) != 0 {
		t.Fatalf("unknown album Folders = %+v, %v; want safe empty entries", unknownFolder, err)
	}

	archiveCatalogAlbum(t, ctx, pool, albumID, fixture.LibraryID, baseActor.UserID, baseActor.SessionID)
	archived, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: filter, Limit: 10})
	if err != nil || len(archived.Items) != 1 || archived.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("archived album Timeline = %+v, %v; want readable current membership", archived, err)
	}
	archivedScope := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	unknownScope := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, unknown)
	if archivedScope == unknownScope {
		t.Fatal("authorized archived album lost its generation-bound scope")
	}

	// Source visibility remains a final frontier: membership alone cannot make
	// a revoked source item appear in Timeline or Folders.
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
	revoked, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: []string{fixture.LibraryID}, Filter: CatalogFilter{AlbumID: unrelatedID}, Limit: 10})
	if err != nil || len(revoked.Items) != 1 || revoked.Items[0].AssetID != fixture.ManagedAssetID {
		t.Fatalf("hidden source album Timeline = %+v, %v; want only managed member", revoked, err)
	}
}

func insertCatalogAlbum(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, userID, sessionID, name string, members []struct{ assetID, revisionID string }) (string, int64) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var albumID, head string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.albums(library_id) VALUES($1::uuid) RETURNING album_id::text`, libraryID).Scan(&albumID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.album_revisions(
			album_id,library_id,generation,operation,name,archived,next_ordinal,
			created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,
			cover_asset_id,cover_observed_revision_id)
		VALUES($1::uuid,$2::uuid,1,'create',$3,false,1,$4::uuid,$5::uuid,$6,$7,$8,NULL,NULL)
		RETURNING album_revision_id::text`, albumID, libraryID, name, userID, sessionID, "catalog-album-create-"+albumID, "catalog-album-create-"+albumID, strings.Repeat("a", 64)).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_states(album_id,library_id,generation,head_album_revision_id,name,archived,next_ordinal,cover_asset_id) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4,false,1,NULL)`, albumID, libraryID, head, name); err != nil {
		t.Fatal(err)
	}
	generation := int64(1)
	nextOrdinal := int64(1)
	for _, member := range members {
		generation++
		ordinal := nextOrdinal
		nextOrdinal++
		var commandID, memberRevisionID, orderRevisionID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&commandID); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.album_member_revisions(album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'add',$5) RETURNING album_member_revision_id::text`, commandID, albumID, libraryID, member.assetID, ordinal).Scan(&memberRevisionID); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::bigint,1,'add',$6::uuid,($5::numeric*1024)) RETURNING album_member_order_revision_id::text`, commandID, albumID, member.assetID, libraryID, ordinal, member.revisionID).Scan(&orderRevisionID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.album_revisions(
				album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,
				member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,
				cover_asset_id,cover_observed_revision_id)
			VALUES($1::uuid,$2::uuid,$3::uuid,$4,'add',$5::uuid,$6,false,$7,$8::uuid,$9,$10::uuid,$11::uuid,$12,$13,$14,NULL,NULL)`, commandID, albumID, libraryID, generation, head, name, nextOrdinal, member.assetID, ordinal, userID, sessionID, "catalog-album-add-"+albumID+"-"+member.assetID, "catalog-album-add-"+albumID+"-"+member.assetID, strings.Repeat("b", 64)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4::uuid,true,$5)`, albumID, member.assetID, libraryID, memberRevisionID, ordinal); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::bigint,1,$5::uuid,true,($4::numeric*1024))`, albumID, member.assetID, libraryID, ordinal, orderRevisionID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,next_ordinal=$4 WHERE album_id=$1::uuid AND generation=$2-1`, albumID, generation, commandID, nextOrdinal); err != nil {
			t.Fatal(err)
		}
		head = commandID
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return albumID, generation
}

func removeCatalogAlbumMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, libraryID, assetID, revisionID, userID, sessionID string) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation, nextOrdinal int64
	var head, name string
	var archived bool
	var cover any
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal,cover_asset_id::text FROM carlina.album_states WHERE album_id=$1::uuid FOR UPDATE`, albumID).Scan(&generation, &head, &name, &archived, &nextOrdinal, &cover); err != nil {
		t.Fatal(err)
	}
	var memberGeneration, ordinal int64
	var memberHead string
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_member_revision_id::text,ordinal FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid FOR UPDATE`, albumID, assetID, libraryID).Scan(&memberGeneration, &memberHead, &ordinal); err != nil {
		t.Fatal(err)
	}
	var orderGeneration int64
	var orderHead, rank string
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_member_order_revision_id::text,rank::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 FOR UPDATE`, albumID, assetID, libraryID, ordinal).Scan(&orderGeneration, &orderHead, &rank); err != nil {
		t.Fatal(err)
	}
	newGeneration := generation + 1
	var commandID, memberRevisionID, orderRevisionID string
	newCover := cover
	if cover != nil && cover.(string) == assetID {
		newCover = nil
	}
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&commandID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.album_member_revisions(album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'remove',$5) RETURNING album_member_revision_id::text`, commandID, albumID, libraryID, assetID, ordinal).Scan(&memberRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_order_revision_id,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,'remove',$7::uuid,$8::uuid,$9::numeric) RETURNING album_member_order_revision_id::text`, commandID, albumID, assetID, libraryID, ordinal, orderGeneration+1, orderHead, revisionID, rank).Scan(&orderRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.album_revisions(
			album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,
			member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,cover_asset_id,cover_observed_revision_id)
		VALUES($1::uuid,$2::uuid,$3::uuid,$4,'remove',$5::uuid,$6,$7,$8,$9::uuid,$10,$11::uuid,$12::uuid,$13,$14,$15,$16::uuid,NULL)`, commandID, albumID, libraryID, newGeneration, head, name, archived, nextOrdinal, assetID, ordinal, userID, sessionID, "catalog-album-remove-"+albumID+"-"+assetID, "catalog-album-remove-"+albumID+"-"+assetID, strings.Repeat("c", 64), newCover); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_member_states SET generation=$5,head_album_member_revision_id=$6::uuid,included=false WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND ordinal=$4 AND generation=$5-1`, albumID, assetID, libraryID, ordinal, memberGeneration+1, memberRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_member_order_states SET generation=$5,head_album_member_order_revision_id=$6::uuid,included=false,rank=$7::numeric WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 AND generation=$5-1`, albumID, assetID, libraryID, ordinal, orderGeneration+1, orderRevisionID, rank); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,cover_asset_id=$4::uuid WHERE album_id=$1::uuid AND generation=$2-1`, albumID, newGeneration, commandID, newCover); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func archiveCatalogAlbum(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, libraryID, userID, sessionID string) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation, nextOrdinal int64
	var head, name string
	var cover any
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,next_ordinal,cover_asset_id::text FROM carlina.album_states WHERE album_id=$1::uuid FOR UPDATE`, albumID).Scan(&generation, &head, &name, &nextOrdinal, &cover); err != nil {
		t.Fatal(err)
	}
	newGeneration := generation + 1
	var commandID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.album_revisions(
			album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,
			created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,cover_asset_id,cover_observed_revision_id)
		VALUES($1::uuid,$2::uuid,$3,'archive',$4::uuid,$5,true,$6,$7::uuid,$8::uuid,$9,$10,$11,$12::uuid,NULL)
		RETURNING album_revision_id::text`, albumID, libraryID, newGeneration, head, name, nextOrdinal, userID, sessionID, "catalog-album-archive-"+albumID, "catalog-album-archive-"+albumID, strings.Repeat("d", 64), cover).Scan(&commandID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,archived=true WHERE album_id=$1::uuid AND generation=$2-1`, albumID, newGeneration, commandID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
