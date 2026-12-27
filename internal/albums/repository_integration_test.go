//go:build integration

package albums

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestStaticAlbumCommandsAndProjectionEpochPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Summer", IdempotencyKey: "album-create"})
	if err != nil || created.Album.Generation != 1 || created.LibraryGeneration != 1 || created.Album.Archived {
		t.Fatalf("create = %+v, %v", created, err)
	}
	if replay, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Summer", IdempotencyKey: "album-create"}); err != nil || !replay.Replayed || replay.Album.ID != created.Album.ID {
		t.Fatalf("create replay = %+v, %v", replay, err)
	}
	if _, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Else", IdempotencyKey: "album-create"}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent create replay = %v", err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "album-add"})
	if err != nil || added.Album.Generation != 2 || added.Album.NextOrdinal != 2 || added.LibraryGeneration != 2 {
		t.Fatalf("add = %+v, %v", added, err)
	}
	if replay, replayErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "album-add"}); replayErr != nil || !replay.Replayed || replay.Album.Generation != added.Album.Generation {
		t.Fatalf("add exact replay after included transition = %+v, %v", replay, replayErr)
	}
	removed, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: Remove, IdempotencyKey: "album-remove"})
	if err != nil || removed.Album.Generation != 3 {
		t.Fatalf("remove = %+v, %v", removed, err)
	}
	if replay, replayErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: Remove, IdempotencyKey: "album-remove"}); replayErr != nil || !replay.Replayed || replay.Album.Generation != removed.Album.Generation {
		t.Fatalf("remove exact replay after excluded transition = %+v, %v", replay, replayErr)
	}
	readded, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 3, Operation: Add, IdempotencyKey: "album-readd"})
	if err != nil || readded.Album.NextOrdinal != 3 {
		t.Fatalf("re-add = %+v, %v", readded, err)
	}
	if _, replayErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "album-add"}); !errors.Is(replayErr, ErrNotFound) {
		t.Fatalf("old add replay after re-add = %v, want ErrNotFound", replayErr)
	}
	archived, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 4, Operation: Archive, IdempotencyKey: "album-archive"})
	if err != nil || !archived.Album.Archived {
		t.Fatalf("archive = %+v, %v", archived, err)
	}
	listed, err := repository.List(ctx, actor, libraryID, "", 25)
	if err != nil || len(listed.Albums) != 1 || !listed.Albums[0].Archived {
		t.Fatalf("list archived = %+v, %v", listed, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 5, Operation: Reactivate, IdempotencyKey: "album-reactivate"}); err != nil {
		t.Fatalf("reactivate = %v", err)
	}
	items, err := repository.Items(ctx, actor, created.Album.ID, "", 25)
	if err != nil || len(items.Items) != 1 || items.Items[0].Ordinal != 2 || items.Items[0].Item.AssetID != assetID {
		t.Fatalf("items = %+v, %v", items, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.album_library_projection_states SET updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID); err == nil {
		t.Fatal("projection epoch rewrite was accepted")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.album_states SET name='rewritten' WHERE album_id=$1::uuid`, created.Album.ID); err == nil {
		t.Fatal("album state rewrite was accepted")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AssetMemberships(ctx, actor, assetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked review membership = %v", err)
	}
}

func TestStaticAlbumCoverCommandsPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cover test", IdempotencyKey: "cover-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cover-add"})
	if err != nil {
		t.Fatal(err)
	}
	covered, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: added.Album.Generation, Operation: SetCover, IdempotencyKey: "cover-set"})
	if err != nil || covered.Album.CoverAssetID != assetID || covered.Album.Generation != 3 || covered.LibraryGeneration != 3 {
		t.Fatalf("set cover = %+v, %v", covered, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: "00000000-0000-4000-8000-000000000001", ExpectedGeneration: covered.Album.Generation, Operation: SetCover, IdempotencyKey: "cover-stale"}); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale cover revision = %v, want ErrRevision", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: covered.Album.Generation, Operation: Archive, IdempotencyKey: "cover-archive"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 4, Operation: ClearCover, IdempotencyKey: "cover-clear-archived"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived clear cover = %v, want ErrInvalidInput", err)
	}
	reactivated, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 4, Operation: Reactivate, IdempotencyKey: "cover-reactivate"})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: reactivated.Album.Generation, Operation: Remove, IdempotencyKey: "cover-remove"})
	if err != nil || removed.Album.CoverAssetID != "" || removed.Album.Generation != 6 || removed.LibraryGeneration != 6 {
		t.Fatalf("remove selected cover = %+v, %v", removed, err)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid AND operation='remove' AND cover_asset_id IS NULL`, created.Album.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("remove snapshot cover clear count = %d, %v", count, err)
	}
}

func TestStaticAlbumMoveDestinationAuthorityAndReplayPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	t.Run("hidden-destination-and-revoke-race-are-opaque", func(t *testing.T) {
		actor, libraryID, firstAsset, firstRevision := insertAlbumFixture(t, ctx, pool)
		destinationAsset, destinationRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
		authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, destinationAsset, "move-destination-race-"+time.Now().UTC().Format("20060102150405.000000000"))
		targetAsset, targetRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Destination authority", IdempotencyKey: "move-destination-create"})
		if err != nil {
			t.Fatal(err)
		}
		for index, item := range []struct{ asset, revision string }{{firstAsset, firstRevision}, {destinationAsset, destinationRevision}, {targetAsset, targetRevision}} {
			if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: item.asset, RevisionID: item.revision, ExpectedGeneration: int64(index + 1), Operation: Add, IdempotencyKey: fmt.Sprintf("move-destination-add-%d", index)}); err != nil {
				t.Fatal(err)
			}
		}
		move := Input{AlbumID: created.Album.ID, AssetID: targetAsset, RevisionID: targetRevision, ExpectedGeneration: 4, BeforeOrdinal: 2, Operation: MoveMember, IdempotencyKey: "move-hidden-destination"}
		if _, err = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, move); !errors.Is(err, ErrNotFound) {
			t.Fatalf("hidden destination move = %v, want ErrNotFound", err)
		}

		// Restore visibility, then hold the destination binding while a move has
		// pre-resolved its ordinal. The revocation commits first and must win.
		if _, err = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='include',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err = access.LockDerivativeSourceBinding(ctx, tx, destinationAsset, libraryID); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			_, applyErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: targetAsset, RevisionID: targetRevision, ExpectedGeneration: 4, BeforeOrdinal: 2, Operation: MoveMember, IdempotencyKey: "move-destination-race"})
			result <- applyErr
		}()
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-result; !errors.Is(err, ErrNotFound) {
			t.Fatalf("destination revoke race move = %v, want ErrNotFound", err)
		}
	})

	t.Run("exact-replay-does-not-require-old-destination", func(t *testing.T) {
		actor, libraryID, firstAsset, firstRevision := insertAlbumFixture(t, ctx, pool)
		destinationAsset, destinationRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
		targetAsset, targetRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Destination replay", IdempotencyKey: "move-replay-create"})
		if err != nil {
			t.Fatal(err)
		}
		for index, item := range []struct{ asset, revision string }{{firstAsset, firstRevision}, {destinationAsset, destinationRevision}, {targetAsset, targetRevision}} {
			if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: item.asset, RevisionID: item.revision, ExpectedGeneration: int64(index + 1), Operation: Add, IdempotencyKey: fmt.Sprintf("move-replay-add-%d", index)}); err != nil {
				t.Fatal(err)
			}
		}
		move := Input{AlbumID: created.Album.ID, AssetID: targetAsset, RevisionID: targetRevision, ExpectedGeneration: 4, BeforeOrdinal: 2, Operation: MoveMember, IdempotencyKey: "move-replay-old-destination"}
		moved, err := repository.Apply(ctx, actor, move)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: destinationAsset, RevisionID: destinationRevision, ExpectedGeneration: moved.Album.Generation, Operation: Remove, IdempotencyKey: "move-replay-remove-destination"}); err != nil {
			t.Fatal(err)
		}
		if replay, replayErr := repository.Apply(ctx, actor, move); replayErr != nil || !replay.Replayed {
			t.Fatalf("move replay after destination removal = %+v, %v", replay, replayErr)
		}
	})
}

func TestStaticAlbumCrossMoveLockOrderPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, libraryID, firstAsset, firstRevision := insertAlbumFixture(t, ctx, pool)
	secondAsset, secondRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
	thirdAsset, thirdRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cross move locks", IdempotencyKey: "cross-move-create"})
	if err != nil {
		t.Fatal(err)
	}
	for index, item := range []struct{ asset, revision string }{{firstAsset, firstRevision}, {secondAsset, secondRevision}, {thirdAsset, thirdRevision}} {
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: item.asset, RevisionID: item.revision, ExpectedGeneration: int64(index + 1), Operation: Add, IdempotencyKey: fmt.Sprintf("cross-move-add-%d", index)}); err != nil {
			t.Fatal(err)
		}
	}
	results := make(chan error, 2)
	go func() {
		_, applyErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: firstAsset, RevisionID: firstRevision, ExpectedGeneration: 4, BeforeOrdinal: 3, Operation: MoveMember, IdempotencyKey: "cross-move-first"})
		results <- applyErr
	}()
	go func() {
		_, applyErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: thirdAsset, RevisionID: thirdRevision, ExpectedGeneration: 4, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "cross-move-third"})
		results <- applyErr
	}()
	for range 2 {
		if applyErr := <-results; applyErr != nil && !errors.Is(applyErr, ErrGeneration) {
			t.Fatalf("cross move result = %v, want success or ErrGeneration", applyErr)
		}
	}
}

// authLibrary is the sole authority fence for metadata-only commands. These
// interleavings prove its session/user/membership SHARE locks keep a revocation
// from slipping between authorization and album-state publication: a revoke
// that arrives second waits; a revoke that committed first makes Create fail.
func TestAlbumMetadataAuthorityRevocationFencesPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, kind := range []string{"session", "membership"} {
		t.Run(kind, func(t *testing.T) {
			actor, libraryID, _, _ := insertAlbumFixture(t, ctx, pool)
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = authLibrary(ctx, tx, actor, libraryID, true, true); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var revokeErr error
				if kind == "session" {
					_, revokeErr = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, actor.SessionID)
				} else {
					_, revokeErr = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID)
				}
				done <- revokeErr
			}()
			select {
			case err := <-done:
				t.Fatalf("%s revoke did not wait: %v", kind, err)
			case <-time.After(100 * time.Millisecond):
			}
			if err = tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Denied", IdempotencyKey: "revoked-" + kind}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s revoke did not win before create: %v", kind, err)
			}
		})
	}
}

func TestAlbumItemsCursorSkipsUndeliverableFrontierMemberPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, libraryID, hiddenAsset, hiddenRevision := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cursor", IdempotencyKey: "cursor-create"})
	if err != nil {
		t.Fatal(err)
	}
	visibleOne, revisionOne := insertAlbumExtraAsset(t, ctx, pool, libraryID)
	visibleTwo, revisionTwo := insertAlbumExtraAsset(t, ctx, pool, libraryID)
	for index, command := range []Input{{AlbumID: created.Album.ID, AssetID: hiddenAsset, RevisionID: hiddenRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cursor-hidden"}, {AlbumID: created.Album.ID, AssetID: visibleOne, RevisionID: revisionOne, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "cursor-visible-one"}, {AlbumID: created.Album.ID, AssetID: visibleTwo, RevisionID: revisionTwo, ExpectedGeneration: 3, Operation: Add, IdempotencyKey: "cursor-visible-two"}} {
		if _, err = repository.Apply(ctx, actor, command); err != nil {
			t.Fatalf("add %d: %v", index, err)
		}
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.blobs blob SET state='orphaned' FROM carlina.asset_revisions revision WHERE revision.revision_id=$1::uuid AND blob.blob_id=revision.blob_id`, hiddenRevision); err != nil {
		t.Fatal(err)
	}
	page, err := repository.Items(ctx, actor, created.Album.ID, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Item.AssetID != visibleOne || page.NextCursor == "" {
		t.Fatalf("items=%+v", page)
	}
	document, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(document), hiddenAsset) {
		t.Fatalf("undeliverable asset leaked into cursor %s", document)
	}
	cursor, err := decodeItemCursor(page.NextCursor)
	if err != nil || cursor.Ordinal != 2 {
		t.Fatalf("cursor=%+v %v", cursor, err)
	}
}

func TestAlbumItemsUndeliverableFirstMemberDoesNotCreateCursorPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, libraryID, unavailableAsset, unavailableRevision := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "No cursor", IdempotencyKey: "deliverable-create"})
	if err != nil {
		t.Fatal(err)
	}
	validAsset, validRevision := insertAlbumExtraAsset(t, ctx, pool, libraryID)
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: unavailableAsset, RevisionID: unavailableRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "deliverable-unavailable"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: validAsset, RevisionID: validRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "deliverable-valid"}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.blobs blob SET state='orphaned' FROM carlina.asset_revisions revision WHERE revision.revision_id=$1::uuid AND blob.blob_id=revision.blob_id`, unavailableRevision); err != nil {
		t.Fatal(err)
	}
	page, err := repository.Items(ctx, actor, created.Album.ID, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Ordinal != 2 || page.Items[0].Item.AssetID != validAsset || page.NextCursor != "" {
		t.Fatalf("items=%+v", page)
	}
}

func insertAlbumFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (Actor, string, string, string) {
	t.Helper()
	suffix := time.Now().UTC().Format("20060102150405.000000000")
	var storeID, libraryID, userID, sessionID, blobID, assetID, revisionID, inspectionJobID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "albums-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "albums-library-"+suffix, "Albums integration", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES('Albums user') RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'contributor',$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	csrf := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'b'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, suffix, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "albums/"+suffix+".jpg", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc").Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'summer.jpg','image/jpeg',1,$4,'ready',1,1,1,1,1,'albums-test-v1',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "albums-integration"}, libraryID, assetID, revisionID
}

func insertAlbumExtraAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) (string, string) {
	t.Helper()
	suffix := time.Now().UTC().Format("20060102150405.000000000")
	var storeID, blobID, assetID, revisionID, jobID string
	if err := pool.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'a'),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "albums/extra-"+suffix).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'extra.jpg','image/jpeg',1,lpad(md5($1::text),64,'d'),'ready',1,1,1,1,1,'albums-test-v1',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, jobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}
