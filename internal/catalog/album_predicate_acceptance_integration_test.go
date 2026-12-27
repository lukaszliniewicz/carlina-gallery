//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestBrowserCatalogAlbumPredicateDynamicArguments exercises every dynamic
// placeholder layout through the public read paths. In particular, an album
// value must precede the exact/branch tag arrays in both Timeline query
// families and the three Folders projections.
func TestBrowserCatalogAlbumPredicateDynamicArguments(t *testing.T) {
	ctx, pool, browser, fixture, actor := openCatalogAlbumPredicateFixture(t)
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
		{fixture.ManagedAssetID, fixture.ManagedRevisionID},
		{fixture.SourceAssetID, fixture.SourceRevisionID},
	} {
		if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
			AssetID: asset.assetID, RevisionID: asset.revisionID, ExpectedGeneration: 0,
			ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet,
			NodeIDs: []string{leafID}, IdempotencyKey: "album-predicate-tags-" + strconv.Itoa(index),
		}); err != nil {
			t.Fatalf("set tag %d: %v", index, err)
		}
	}
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID,
		"Album predicate dynamic arguments", []struct{ assetID, revisionID string }{
			{fixture.ManagedAssetID, fixture.ManagedRevisionID},
			{fixture.SourceAssetID, fixture.SourceRevisionID},
		})
	managedDate := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	sourceDate := managedDate.Add(24 * time.Hour)
	setTimelineFixtureDates(t, ctx, pool, fixture.ManagedAssetID, managedDate, &managedDate)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, sourceDate, &sourceDate)

	cases := []struct {
		name   string
		filter CatalogFilter
	}{
		{name: "album-only", filter: CatalogFilter{AlbumID: albumID}},
		{name: "tag-only", filter: CatalogFilter{ExactTagNodeIDs: []string{leafID}, TagBranchNodeIDs: []string{branchID}}},
		{name: "album-and-tag", filter: CatalogFilter{AlbumID: albumID, ExactTagNodeIDs: []string{leafID}, TagBranchNodeIDs: []string{branchID}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			capture, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
				DateBasis: timelineDateBasisCapture, Direction: timelineDirectionOldest,
				Filter: test.filter, Limit: 10,
			})
			if err != nil || len(capture.Items) != 2 || capture.Items[0].AssetID != fixture.ManagedAssetID || capture.Items[1].AssetID != fixture.SourceAssetID {
				t.Fatalf("capture Timeline = %+v, %v; want managed then source", capture, err)
			}
			filename, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
				Sort: timelineSortFilenameAscending, Filter: test.filter, Limit: 10,
			})
			if err != nil || len(filename.Items) != 2 || filename.Items[0].Filename != "managed.jpg" || filename.Items[1].Filename != "source.jpg" {
				t.Fatalf("filename Timeline = %+v, %v; want managed then source", filename, err)
			}
			roots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: test.filter, Limit: 10})
			if err != nil || len(roots.Sources) != 1 || roots.Sources[0].PhotoCount != 1 {
				t.Fatalf("filtered Folders sources = %+v, %v; want one visible source photo", roots, err)
			}
			entries, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
				SourceID: fixture.SourceGrantID, Path: "/", Filter: test.filter, Limit: 10,
			})
			if err != nil || len(entries.Entries) != 1 || entries.Entries[0].Item == nil || entries.Entries[0].Item.AssetID != fixture.SourceAssetID {
				t.Fatalf("filtered Folders entries = %+v, %v; want source member", entries, err)
			}
		})
	}
}

// TestBrowserCatalogAlbumPredicateAuthorizationMatrix keeps the album
// identity opaque across foreign, unselected, revoked and unknown cases. The
// source-backed member is also revoked independently to prove the final
// source-authority frontier still applies after the album join.
func TestBrowserCatalogAlbumPredicateAuthorizationMatrix(t *testing.T) {
	ctx, pool, browser, fixture, actor := openCatalogAlbumPredicateFixture(t)
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID,
		"Authorized album", []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}})

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	foreign := insertCatalogSourceVisibilityFixture(t, ctx, pool, "foreign-album-"+suffix, "foreign-album-store-"+suffix)
	foreignActor := catalogTagFixtureActor(t, ctx, pool, foreign.UserID, foreign.LibraryID, "foreign-album-"+suffix)
	foreignAlbum, _ := insertCatalogAlbum(t, ctx, pool, foreign.LibraryID, foreignActor.UserID, foreignActor.SessionID,
		"Foreign album", []struct{ assetID, revisionID string }{{foreign.ManagedAssetID, foreign.ManagedRevisionID}})
	excluded := insertCatalogSourceVisibilityFixture(t, ctx, pool, "excluded-album-"+suffix, "excluded-album-store-"+suffix)
	mustCatalogVisibilityExec(t, ctx, pool, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'viewer',$2::uuid)`, excluded.LibraryID, fixture.UserID)
	excludedAlbum, _ := insertCatalogAlbum(t, ctx, pool, excluded.LibraryID, actor.UserID, actor.SessionID,
		"Excluded album", []struct{ assetID, revisionID string }{{excluded.ManagedAssetID, excluded.ManagedRevisionID}})

	unknownAlbum := "00000000-0000-4000-8000-0000000004fe"
	for _, test := range []struct {
		name      string
		albumID   string
		libraries []string
	}{
		{name: "unknown", albumID: unknownAlbum},
		{name: "foreign", albumID: foreignAlbum},
		{name: "excluded-library", albumID: excludedAlbum, libraries: []string{fixture.LibraryID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{LibraryIDs: test.libraries, Filter: CatalogFilter{AlbumID: test.albumID}, Limit: 10})
			if err != nil || len(page.Items) != 0 {
				t.Fatalf("Timeline = %+v, %v; want ordinary empty result", page, err)
			}
			folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{LibraryIDs: test.libraries, Filter: CatalogFilter{AlbumID: test.albumID}, Limit: 10})
			if err != nil || len(folders.Sources) != 0 {
				t.Fatalf("Folders sources = %+v, %v; want ordinary empty result", folders, err)
			}
		})
	}

	archiveCatalogAlbum(t, ctx, pool, albumID, fixture.LibraryID, actor.UserID, actor.SessionID)
	archivedPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(archivedPage.Items) != 2 {
		t.Fatalf("archived album Timeline = %+v, %v; want readable current members", archivedPage, err)
	}

	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
	revokedPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(revokedPage.Items) != 1 || revokedPage.Items[0].AssetID != fixture.ManagedAssetID {
		t.Fatalf("source-revoked album Timeline = %+v, %v; want managed member only", revokedPage, err)
	}
	revokedRoots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(revokedRoots.Sources) != 0 {
		t.Fatalf("source-revoked album Folders = %+v, %v; want empty source projection", revokedRoots, err)
	}

	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID)
	noMembership, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(noMembership.Items) != 0 {
		t.Fatalf("revoked membership Timeline = %+v, %v; want ordinary empty result", noMembership, err)
	}
	noMembershipFolders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(noMembershipFolders.Sources) != 0 {
		t.Fatalf("revoked membership Folders = %+v, %v; want ordinary empty result", noMembershipFolders, err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID)
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.users SET state='disabled',disabled_at=clock_timestamp(),auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, fixture.UserID)
	disabled, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(disabled.Items) != 0 {
		t.Fatalf("disabled-user Timeline = %+v, %v; want ordinary empty result", disabled, err)
	}
	disabledFolders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: CatalogFilter{AlbumID: albumID}, Limit: 10})
	if err != nil || len(disabledFolders.Sources) != 0 {
		t.Fatalf("disabled-user Folders = %+v, %v; want ordinary empty result", disabledFolders, err)
	}
}

// TestBrowserCatalogAlbumPredicateScopeIsolation verifies that the requested
// album generation, rather than the global album/tag/preference projections,
// fences both catalog views. It also builds a real stale Folders cursor so the
// two views exercise the same repeatable-read authority contract.
func TestBrowserCatalogAlbumPredicateScopeIsolation(t *testing.T) {
	ctx, pool, browser, fixture, actor := openCatalogAlbumPredicateFixture(t)
	albumID, _ := insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID,
		"Album predicate scope", []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}})
	filter := CatalogFilter{AlbumID: albumID}
	initial, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: filter, Limit: 1})
	if err != nil || len(initial.Items) != 1 || initial.NextCursor == "" {
		t.Fatalf("initial Timeline = %+v, %v; want one item and cursor", initial, err)
	}
	initialScope := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	initialFolderScope := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	if initialScope != initialFolderScope {
		t.Fatal("Timeline and Folders did not share album authority scope")
	}
	folderDigest := folderQueryDigestWithFilter([]string{fixture.LibraryID}, fixture.SourceGrantID, "/", "entries", filter, initialFolderScope)
	staleFolderCursor := encodeFolderCursor(folderCursor{Digest: folderDigest, Mode: "entries", Rank: 1, Name: "source.jpg", AssetID: fixture.SourceAssetID})

	// Tag and preference epochs are intentionally unrelated to an album-only
	// predicate. Mutate both through their repositories, then prove the old
	// Timeline cursor remains valid.
	tagRepository, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := tagRepository.TaxonomyStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	leafID, _ := catalogTagLeafAndBranch(t, taxonomy.Nodes)
	if _, err := tagRepository.ApplyUserTags(ctx, actor, tags.UserTagInput{
		AssetID: fixture.ManagedAssetID, RevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0,
		ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{leafID},
		IdempotencyKey: "album-scope-tag-unrelated",
	}); err != nil {
		t.Fatal(err)
	}
	preferenceRepository, err := preferences.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	rating := 4
	if _, err := preferenceRepository.ApplyPreference(ctx, preferences.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: "album-scope-preference"}, preferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0,
		Operation: preferences.Set, Favorite: true, Rating: &rating, IdempotencyKey: "album-scope-preference",
	}); err != nil {
		t.Fatal(err)
	}
	if afterUnrelated := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter); afterUnrelated != initialScope {
		t.Fatal("unrelated taxonomy/preference projections invalidated album-only scope")
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: filter, Limit: 1, Cursor: initial.NextCursor}); err != nil {
		t.Fatalf("album-only cursor after unrelated projections = %v", err)
	}

	// An unrelated album in the same library advances the library album-list
	// projection, but must not fence this album's item predicate.
	insertCatalogAlbum(t, ctx, pool, fixture.LibraryID, actor.UserID, actor.SessionID, "Unrelated album", nil)
	if afterUnrelated := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter); afterUnrelated != initialScope {
		t.Fatal("unrelated album invalidated requested album scope")
	}

	moveCatalogAlbumMember(t, ctx, pool, albumID, fixture.LibraryID, actor.UserID, actor.SessionID, fixture.ManagedAssetID, fixture.ManagedRevisionID, 1)
	afterMove := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	if afterMove == initialScope {
		t.Fatal("matching album reorder did not advance album-only scope")
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: filter, Limit: 1, Cursor: initial.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("stale Timeline after album reorder = %v, want ErrInvalidTimelineQuery", err)
	}
	if _, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: filter, Limit: 10, Cursor: staleFolderCursor}); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("stale Folders cursor after album reorder = %v, want ErrInvalidFolderQuery", err)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	thirdAsset := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID, timelineFixtureStoreID(t, ctx, transaction, fixture.LibraryID), "original", "album-third-"+strconv.FormatInt(time.Now().UnixNano(), 36), "third.jpg")
	var thirdRevision string
	if err := transaction.QueryRow(ctx, `SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id=$1::uuid`, thirdAsset).Scan(&thirdRevision); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	beforeAdd := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	addCatalogAlbumMember(t, ctx, pool, albumID, fixture.LibraryID, actor.UserID, actor.SessionID, thirdAsset, thirdRevision)
	afterAdd := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	if afterAdd == beforeAdd {
		t.Fatal("matching album add did not advance album-only scope")
	}
	removeCatalogAlbumMember(t, ctx, pool, albumID, fixture.LibraryID, thirdAsset, thirdRevision, actor.UserID, actor.SessionID)
	afterRemove := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, filter)
	if afterRemove == afterAdd {
		t.Fatalf("matching album remove scope=%q after add=%q", afterRemove, afterAdd)
	}
}

func moveCatalogAlbumMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, libraryID, userID, sessionID, assetID, revisionID string, beforeOrdinal int64) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation, orderGeneration, ordinal int64
	var head, name, orderHead string
	var archived bool
	var nextOrdinal int64
	var cover any
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal,cover_asset_id::text FROM carlina.album_states WHERE album_id=$1::uuid FOR UPDATE`, albumID).Scan(&generation, &head, &name, &archived, &nextOrdinal, &cover); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT ordinal FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND included FOR UPDATE`, albumID, assetID, libraryID).Scan(&ordinal); err != nil {
		t.Fatal(err)
	}
	var memberOrderRank, beforeRank string
	if err := tx.QueryRow(ctx, `SELECT generation,head_album_member_order_revision_id::text,rank::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 FOR UPDATE`, albumID, assetID, libraryID, ordinal).Scan(&orderGeneration, &orderHead, &memberOrderRank); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT rank::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND library_id=$2::uuid AND member_ordinal=$3 AND included`, albumID, libraryID, beforeOrdinal).Scan(&beforeRank); err != nil {
		t.Fatal(err)
	}
	var commandID, orderRevisionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&commandID, &orderRevisionID); err != nil {
		t.Fatal(err)
	}
	newGeneration := generation + 1
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_revisions(album_member_order_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_order_revision_id,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,'move_member',$8::uuid,$9::uuid,($10::numeric/2))`, orderRevisionID, commandID, albumID, assetID, libraryID, ordinal, orderGeneration+1, orderHead, revisionID, beforeRank); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,cover_asset_id,cover_observed_revision_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'move_member',$5::uuid,$6,$7,$8,$9::uuid,$10,$11::uuid,$12::uuid,$13,$14,$15,$16::uuid,NULL)`, commandID, albumID, libraryID, newGeneration, head, name, archived, nextOrdinal, assetID, ordinal, userID, sessionID, "catalog-album-move-"+albumID, "catalog-album-move-"+albumID, "1111111111111111111111111111111111111111111111111111111111111111", cover); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_member_order_states SET generation=$5,head_album_member_order_revision_id=$6::uuid,rank=$7::numeric,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 AND generation=$5-1`, albumID, assetID, libraryID, ordinal, orderGeneration+1, orderRevisionID, "512"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND generation=$2-1`, albumID, newGeneration, commandID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func addCatalogAlbumMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, libraryID, userID, sessionID, assetID, revisionID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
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
	var commandID, orderRevisionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&commandID, &orderRevisionID); err != nil {
		t.Fatal(err)
	}
	newGeneration := generation + 1
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_revisions(album_member_revision_id,album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'add',$6)`, commandID, commandID, albumID, libraryID, assetID, nextOrdinal); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_revisions(album_member_order_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,observed_revision_id,rank) SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,1,'add',$7::uuid,COALESCE(max(rank),0)+1024 FROM carlina.album_member_order_states WHERE album_id=$3::uuid AND library_id=$5::uuid AND included`, orderRevisionID, commandID, albumID, assetID, libraryID, nextOrdinal, revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256,cover_asset_id,cover_observed_revision_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'add',$5::uuid,$6,false,$7,$8::uuid,$9,$10::uuid,$11::uuid,$12,$13,$14,$15::uuid,NULL)`, commandID, albumID, libraryID, newGeneration, head, name, nextOrdinal+1, assetID, nextOrdinal, userID, sessionID, "catalog-album-add-"+assetID, "catalog-album-add-"+assetID, "2222222222222222222222222222222222222222222222222222222222222222", cover); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4::uuid,true,$5)`, albumID, assetID, libraryID, commandID, nextOrdinal); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) SELECT $1::uuid,$2::uuid,$3::uuid,$4,1,$5::uuid,true,rank FROM carlina.album_member_order_revisions WHERE album_member_order_revision_id=$5::uuid`, albumID, assetID, libraryID, nextOrdinal, orderRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,next_ordinal=$4,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND generation=$2-1`, albumID, newGeneration, commandID, nextOrdinal+1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func openCatalogAlbumPredicateFixture(t *testing.T) (context.Context, *pgxpool.Pool, *BrowserCatalog, catalogSourceVisibilityFixture, tags.Actor) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.album-predicate." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "album-predicate-"+suffix)
	return ctx, pool, browser, fixture, actor
}
