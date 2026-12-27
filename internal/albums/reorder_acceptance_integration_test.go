//go:build integration

package albums

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

// Schema-40 acceptance is deliberately separate from the schema-36/38/39
// suites. It checks that ordering is an append-only member-incarnation
// authority, not a mutable rank column hidden behind a convenient API.

func TestStaticAlbumReorderLifecycleReplayAndIncarnationsPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, asset1, revision1 := insertAlbumFixture(t, ctx, pool)
	asset2, revision2 := insertAlbumAsset(t, ctx, pool, libraryID, "order-two.jpg", "e")
	asset3, revision3 := insertAlbumAsset(t, ctx, pool, libraryID, "order-three.jpg", "d")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Ordering", IdempotencyKey: "order-create"})
	if err != nil {
		t.Fatal(err)
	}
	albumID := created.Album.ID
	add1Input := Input{AlbumID: albumID, AssetID: asset1, RevisionID: revision1, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "order-add-one"}
	added1, err := repository.Apply(ctx, actor, add1Input)
	if err != nil {
		t.Fatal(err)
	}
	replayedAdd, err := repository.Apply(ctx, actor, add1Input)
	if err != nil || !replayedAdd.Replayed || replayedAdd.Album.Generation != added1.Album.Generation {
		t.Fatalf("sequential exact add replay = %+v, %v", replayedAdd, err)
	}
	captioned, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset1, RevisionID: revision1, ExpectedGeneration: added1.Album.Generation, ExpectedCaptionGeneration: 0, Caption: "kept through moves", Operation: SetCaption, IdempotencyKey: "order-caption"})
	if err != nil {
		t.Fatal(err)
	}
	covered, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset1, RevisionID: revision1, ExpectedGeneration: captioned.Album.Generation, Operation: SetCover, IdempotencyKey: "order-cover"})
	if err != nil {
		t.Fatal(err)
	}
	add2Input := Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: covered.Album.Generation, Operation: Add, IdempotencyKey: "order-add-two"}
	added2, err := repository.Apply(ctx, actor, add2Input)
	if err != nil {
		t.Fatal(err)
	}
	added3, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: added2.Album.Generation, Operation: Add, IdempotencyKey: "order-add-three"})
	if err != nil {
		t.Fatal(err)
	}
	if added3.Album.NextOrdinal != 4 {
		t.Fatalf("tail add advanced ordinal to %d, want 4", added3.Album.NextOrdinal)
	}
	assertOrderAssetIDs(t, ctx, pool, albumID, []string{asset1, asset2, asset3})

	// Move to the beginning, then to the end, then between two current
	// members. Each command is one parent generation, one library epoch, one
	// immutable order event and one state advance.
	moveToStart := Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: added3.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-move-start"}
	start, err := repository.Apply(ctx, actor, moveToStart)
	if err != nil {
		t.Fatalf("move before first = %v", err)
	}
	assertOrderAssetIDs(t, ctx, pool, albumID, []string{asset3, asset1, asset2})
	assertAlbumOrderState(t, ctx, pool, albumID, asset3, true, 2)

	moveToEnd := Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: start.Album.Generation, Operation: MoveMember, IdempotencyKey: "order-move-end"}
	end, err := repository.Apply(ctx, actor, moveToEnd)
	if err != nil {
		t.Fatalf("move to end = %v", err)
	}
	assertOrderAssetIDs(t, ctx, pool, albumID, []string{asset1, asset2, asset3})

	moveMiddle := Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: end.Album.Generation, BeforeOrdinal: 2, Operation: MoveMember, IdempotencyKey: "order-move-middle"}
	middle, err := repository.Apply(ctx, actor, moveMiddle)
	if err != nil {
		t.Fatalf("move before second = %v", err)
	}
	assertOrderAssetIDs(t, ctx, pool, albumID, []string{asset1, asset3, asset2})

	// Moving an item before itself and moving the current tail to append are
	// no-ops and must not consume parent/order/epoch generations.
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: middle.Album.Generation, BeforeOrdinal: 3, Operation: MoveMember, IdempotencyKey: "order-noop-self"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("move before self = %v, want ErrInvalidInput", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: middle.Album.Generation, Operation: MoveMember, IdempotencyKey: "order-noop-tail"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("move current tail to end = %v, want ErrInvalidInput", err)
	}

	// Exact replay remains stable after a later move; the same key with a
	// different destination is a digest conflict and neither changes state.
	replay, err := repository.Apply(ctx, actor, moveToStart)
	if err != nil || !replay.Replayed || replay.Album.Generation != middle.Album.Generation {
		t.Fatalf("delayed exact replay = %+v, %v", replay, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: added3.Album.Generation, BeforeOrdinal: 2, Operation: MoveMember, IdempotencyKey: moveToStart.IdempotencyKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent move replay = %v, want ErrReplayConflict", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset3, RevisionID: revision3, ExpectedGeneration: added3.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-stale-generation"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale move generation = %v, want ErrGeneration", err)
	}

	// Keep one pre-remove move and caption command so replay keys from the old
	// member incarnation can be exercised after remove/re-add below.
	oldMove := Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: middle.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-old-move-key"}
	stalePage, err := repository.Items(ctx, actor, albumID, "", 1)
	if err != nil || stalePage.NextCursor == "" {
		t.Fatalf("pre-move item cursor = %+v, %v", stalePage, err)
	}
	oldMoved, err := repository.Apply(ctx, actor, oldMove)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Items(ctx, actor, albumID, stalePage.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("stale order cursor = %v, want ErrCursor", err)
	}
	oldCaption := Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: oldMoved.Album.Generation, ExpectedCaptionGeneration: 0, Caption: "old incarnation", Operation: SetCaption, IdempotencyKey: "order-old-caption-key"}
	captionedTwo, err := repository.Apply(ctx, actor, oldCaption)
	if err != nil {
		t.Fatal(err)
	}

	// The order projection must not disturb other complete album snapshots.
	withCaptions, err := repository.ItemsWithCaptions(ctx, actor, albumID, "", 20)
	if err != nil || len(withCaptions.Items) != 3 {
		t.Fatalf("caption order projection = %+v, %v", withCaptions, err)
	}
	itemsJSON, marshalErr := json.Marshal(withCaptions)
	if marshalErr != nil || strings.Contains(string(itemsJSON), `"rank"`) {
		t.Fatalf("rank leaked into item JSON: %s", itemsJSON)
	}
	for _, item := range withCaptions.Items {
		if item.Item.AssetID == asset1 {
			if item.Caption == nil || *item.Caption != "kept through moves" {
				t.Fatalf("caption lost after reorder: %+v", item)
			}
		}
	}
	status, err := repository.StatusWithCover(ctx, actor, albumID)
	if err != nil || status.Album.Cover == nil || status.Album.Cover.AssetID != asset1 {
		t.Fatalf("cover lost after reorder = %+v, %v", status, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", status), "rank") {
		t.Fatalf("rank leaked into status projection: %+v", status)
	}
	statusJSON, marshalErr := json.Marshal(status)
	if marshalErr != nil || strings.Contains(string(statusJSON), `"rank"`) {
		t.Fatalf("rank leaked into status JSON: %s", statusJSON)
	}
	var auditDetails string
	if err = pool.QueryRow(ctx, `SELECT details::text FROM carlina.audit_events WHERE subject_id=$1 ORDER BY created_at DESC LIMIT 1`, albumID).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(auditDetails, `"rank"`) || strings.Contains(auditDetails, asset1) || strings.Contains(auditDetails, asset2) || strings.Contains(auditDetails, asset3) {
		t.Fatalf("unsafe order audit projection: %s", auditDetails)
	}

	// Remove preserves sealed order history but excludes the current state.
	removeInput := Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: captionedTwo.Album.Generation, Operation: Remove, IdempotencyKey: "order-remove-two"}
	removed, err := repository.Apply(ctx, actor, removeInput)
	if err != nil {
		t.Fatal(err)
	}
	removeReplay, err := repository.Apply(ctx, actor, removeInput)
	if err != nil || !removeReplay.Replayed || removeReplay.Album.Generation != removed.Album.Generation {
		t.Fatalf("sequential exact remove replay = %+v, %v", removeReplay, err)
	}
	assertAlbumOrderState(t, ctx, pool, albumID, asset2, false, 3)
	if got := countOrderHistory(t, ctx, pool, albumID, asset2); got != 3 {
		t.Fatalf("remove order history rows = %d, want add+move+remove", got)
	}
	readded, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: removed.Album.Generation, Operation: Add, IdempotencyKey: "order-readd-two"})
	if err != nil {
		t.Fatal(err)
	}
	assertOrderAssetIDs(t, ctx, pool, albumID, []string{asset1, asset3, asset2})
	var oldIncluded, currentIncluded bool
	var oldOrdinal, currentOrdinal int64
	if err = pool.QueryRow(ctx, `SELECT included,member_ordinal FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=2`, albumID, asset2).Scan(&oldIncluded, &oldOrdinal); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT included,member_ordinal FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND included`, albumID, asset2).Scan(&currentIncluded, &currentOrdinal); err != nil {
		t.Fatal(err)
	}
	if oldIncluded || oldOrdinal != 2 || !currentIncluded || currentOrdinal == oldOrdinal {
		t.Fatalf("remove/re-add order incarnation old=%v/%d current=%v/%d", oldIncluded, oldOrdinal, currentIncluded, currentOrdinal)
	}
	var oldOrderHistory int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_member_order_revisions WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, albumID, asset2, oldOrdinal).Scan(&oldOrderHistory); err != nil {
		t.Fatal(err)
	}
	if oldOrderHistory != 3 {
		// The pre-remove incarnation has exactly add, move, and remove events.
		t.Fatalf("old order incarnation was inherited: %d rows", oldOrderHistory)
	}
	// Old keys are bound to the removed incarnation. They must fail closed
	// after re-add, without changing album/epoch/audit state or inheriting the
	// previous caption/order authority.
	oldKeys := []Input{
		add2Input,
		removeInput,
		oldMove,
		oldCaption,
	}
	for _, oldInput := range oldKeys {
		beforeGeneration, beforeEpoch, beforeAudit := albumMutationCounts(t, ctx, pool, albumID, libraryID)
		if _, err = repository.Apply(ctx, actor, oldInput); err == nil {
			t.Fatalf("old %s key unexpectedly replayed or mutated after re-add", oldInput.Operation)
		}
		afterGeneration, afterEpoch, afterAudit := albumMutationCounts(t, ctx, pool, albumID, libraryID)
		if beforeGeneration != afterGeneration || beforeEpoch != afterEpoch || beforeAudit != afterAudit {
			t.Fatalf("old %s key changed state after re-add: generation %d/%d epoch %d/%d audit %d/%d", oldInput.Operation, beforeGeneration, afterGeneration, beforeEpoch, afterEpoch, beforeAudit, afterAudit)
		}
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: readded.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-readd-move"}); err != nil {
		t.Fatal(err)
	}
}

func TestStaticAlbumReorderAuthorizationRevisionAndArchivePostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	secondAsset, secondRevision := insertAlbumAsset(t, ctx, pool, libraryID, "order-auth-two.jpg", "e")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Order authorization", IdempotencyKey: "order-auth-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "order-auth-add-one"}); err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "order-auth-add-two"})
	if err != nil {
		t.Fatal(err)
	}
	viewer := insertAlbumActor(t, ctx, pool, libraryID, "viewer")
	move := Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: added.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-viewer-move"}
	if _, err = repository.Apply(ctx, viewer, move); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer move = %v, want ErrAccessDenied", err)
	}
	archived, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: added.Album.Generation, Operation: Archive, IdempotencyKey: "order-auth-archive"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: archived.Album.Generation, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-archived-move"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived move = %v, want ErrInvalidInput", err)
	}
	if page, pageErr := repository.Items(ctx, viewer, created.Album.ID, "", 20); pageErr != nil || len(page.Items) != 2 {
		t.Fatalf("archived viewer read = %+v, %v", page, pageErr)
	}

	// The exact current revision is part of every move authority fence.
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: archived.Album.Generation, Operation: Reactivate, IdempotencyKey: "order-auth-reactivate"}); err != nil {
		t.Fatal(err)
	}
	replacement := insertAlbumReplacementRevision(t, ctx, pool, libraryID, secondAsset, secondRevision)
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: archived.Album.Generation + 1, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-old-revision"}); !errors.Is(err, ErrRevision) {
		t.Fatalf("old revision move = %v, want ErrRevision", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: replacement, ExpectedGeneration: archived.Album.Generation + 1, BeforeOrdinal: 1, Operation: MoveMember, IdempotencyKey: "order-new-revision"}); err != nil {
		t.Fatal(err)
	}

	// Replaying an exact command is still authorization-gated.
	set := Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: replacement, ExpectedGeneration: archived.Album.Generation + 2, Operation: MoveMember, IdempotencyKey: "order-revoke-replay"}
	if _, err = repository.Apply(ctx, actor, set); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='order.test' WHERE session_id=$1::uuid`, actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, set); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked exact move replay = %v, want ErrNotFound", err)
	}

	t.Run("source-revocation-wins-before-order-publication", func(t *testing.T) {
		ctx, pool := openAlbumsAcceptance(t)
		actor, libraryID, sourceAsset, sourceRevision := insertAlbumFixture(t, ctx, pool)
		authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, sourceAsset, fmt.Sprintf("order-race-%d", time.Now().UnixNano()))
		tailAsset, tailRevision := insertAlbumAsset(t, ctx, pool, libraryID, "order-source-tail.jpg", "e")
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Order source race", IdempotencyKey: "order-source-race-create"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: sourceAsset, RevisionID: sourceRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "order-source-race-add-source"}); err != nil {
			t.Fatal(err)
		}
		added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: tailAsset, RevisionID: tailRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "order-source-race-add-tail"})
		if err != nil {
			t.Fatal(err)
		}
		move := Input{AlbumID: created.Album.ID, AssetID: sourceAsset, RevisionID: sourceRevision, ExpectedGeneration: added.Album.Generation, Operation: MoveMember, IdempotencyKey: "order-source-race-move"}
		beforeGeneration, beforeEpoch, beforeAudit := albumMutationCounts(t, ctx, pool, created.Album.ID, libraryID)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err = access.LockDerivativeSourceBinding(ctx, tx, sourceAsset, libraryID); err != nil {
			t.Fatal(err)
		}
		moveResult := make(chan error, 1)
		go func() {
			_, moveErr := repository.Apply(ctx, actor, move)
			moveResult <- moveErr
		}()
		// The move is blocked on the source-binding lock. Revocation commits
		// first, so the command must revalidate and fail before album/order CAS.
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-moveResult; !errors.Is(err, ErrNotFound) {
			t.Fatalf("source revoke race move = %v, want ErrNotFound", err)
		}
		afterGeneration, afterEpoch, afterAudit := albumMutationCounts(t, ctx, pool, created.Album.ID, libraryID)
		if beforeGeneration != afterGeneration || beforeEpoch != afterEpoch || beforeAudit != afterAudit {
			t.Fatalf("source revoke race changed album state generation %d/%d epoch %d/%d audit %d/%d", beforeGeneration, afterGeneration, beforeEpoch, afterEpoch, beforeAudit, afterAudit)
		}
	})
}

func TestStaticAlbumReorderCompetingMovesPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, asset1, revision1 := insertAlbumFixture(t, ctx, pool)
	asset2, revision2 := insertAlbumAsset(t, ctx, pool, libraryID, "order-race-two.jpg", "e")
	asset3, revision3 := insertAlbumAsset(t, ctx, pool, libraryID, "order-race-three.jpg", "d")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Order race", IdempotencyKey: "order-race-create"})
	if err != nil {
		t.Fatal(err)
	}
	for index, item := range []struct{ asset, revision string }{{asset1, revision1}, {asset2, revision2}, {asset3, revision3}} {
		status, applyErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: item.asset, RevisionID: item.revision, ExpectedGeneration: int64(index + 1), Operation: Add, IdempotencyKey: fmt.Sprintf("order-race-add-%d", index)})
		if applyErr != nil {
			t.Fatal(applyErr)
		}
		created = status
	}
	type result struct {
		status Status
		err    error
	}
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for index, item := range []struct {
		asset, revision string
		before          int64
	}{{asset1, revision1, 3}, {asset3, revision3, 1}} {
		wait.Add(1)
		go func(index int, item struct {
			asset, revision string
			before          int64
		}) {
			defer wait.Done()
			results <- func() result {
				status, applyErr := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: item.asset, RevisionID: item.revision, ExpectedGeneration: created.Album.Generation, BeforeOrdinal: item.before, Operation: MoveMember, IdempotencyKey: fmt.Sprintf("order-race-move-%d", index)})
				return result{status: status, err: applyErr}
			}()
		}(index, item)
	}
	wait.Wait()
	close(results)
	var successes, generations int
	for item := range results {
		if item.err == nil {
			successes++
		} else if errors.Is(item.err, ErrGeneration) {
			generations++
		} else {
			t.Fatalf("competing move = %v", item.err)
		}
	}
	if successes != 1 || generations != 1 {
		t.Fatalf("competing moves successes=%d generation-losers=%d, want 1/1", successes, generations)
	}
	var albumGeneration int64
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_states WHERE album_id=$1::uuid`, created.Album.ID).Scan(&albumGeneration); err != nil {
		t.Fatal(err)
	}
	if albumGeneration != created.Album.Generation+1 {
		t.Fatalf("competing moves published album generation=%d, want %d", albumGeneration, created.Album.Generation+1)
	}
}

func TestStaticAlbumReorderImmutablePublicationGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Order guards", IdempotencyKey: "order-guards-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "order-guards-add"})
	if err != nil {
		t.Fatal(err)
	}
	var orderRevisionID, orderHead string
	var orderGeneration, ordinal int64
	if err = pool.QueryRow(ctx, `SELECT head_album_member_order_revision_id::text,generation,member_ordinal FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND included`, added.Album.ID, assetID).Scan(&orderHead, &orderGeneration, &ordinal); err != nil {
		t.Fatal(err)
	}
	orderRevisionID = orderHead
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_member_order_revisions SET rank=rank+1 WHERE album_member_order_revision_id=$1::uuid`, orderRevisionID)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_member_order_revisions WHERE album_member_order_revision_id=$1::uuid`, orderRevisionID)
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_member_order_states SET included=false WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, added.Album.ID, assetID, ordinal)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, added.Album.ID, assetID, ordinal)

	// A parent move without its exact order child, and an order child without
	// its state/head publication, are both rejected at the deferred fence.
	expectAlbumSQLFailure(t, ctx, pool, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT gen_random_uuid(),album_id,library_id,generation+1,'move_member',head_album_revision_id,name,archived,next_ordinal,$2::uuid,$3,$4::uuid,$5::uuid,'order-orphan-parent','order-orphan-parent-key',repeat('a',64) FROM carlina.album_states WHERE album_id=$1::uuid`, added.Album.ID, assetID, ordinal, actor.UserID, actor.SessionID)

	var albumGeneration, epoch int64
	var albumHead, name string
	var archived bool
	var nextOrdinal int64
	if err = pool.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal FROM carlina.album_states WHERE album_id=$1::uuid`, added.Album.ID).Scan(&albumGeneration, &albumHead, &name, &archived, &nextOrdinal); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	beforeRankGeneration, beforeRankEpoch, beforeRankAudit := albumMutationCounts(t, ctx, pool, added.Album.ID, libraryID)
	// Rank is private pagination authority, bounded to 64 integer and 64
	// fractional digits. Disable publication triggers/FKs only inside these
	// disposable transactions so the CHECK constraints themselves are tested.
	validIntegerRank := `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,rank) VALUES(NULL,$1::uuid,$2::uuid,$3::uuid,$4,1,'bootstrap',(10::numeric^64-1))`
	validFractionalRank := `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,rank) VALUES(NULL,$1::uuid,$2::uuid,$3::uuid,$4,1,'bootstrap',(('0.'||repeat('0',63)||'1')::numeric))`
	expectOrderCheckAccepts(t, ctx, pool, validIntegerRank, added.Album.ID, assetID, libraryID, ordinal+1001)
	expectOrderCheckAccepts(t, ctx, pool, validFractionalRank, added.Album.ID, assetID, libraryID, ordinal+1002)
	expectOrderCheckConstraintFailure(t, ctx, pool, `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,rank) VALUES(NULL,$1::uuid,$2::uuid,$3::uuid,$4,1,'bootstrap',(10::numeric^64))`, "album_member_order_revisions_rank_pageable", added.Album.ID, assetID, libraryID, ordinal+1003)
	expectOrderCheckConstraintFailure(t, ctx, pool, `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,rank) VALUES(NULL,$1::uuid,$2::uuid,$3::uuid,$4,1,'bootstrap',(-10::numeric^64))`, "album_member_order_revisions_rank_pageable", added.Album.ID, assetID, libraryID, ordinal+1004)
	expectOrderCheckConstraintFailure(t, ctx, pool, `INSERT INTO carlina.album_member_order_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,rank) VALUES(NULL,$1::uuid,$2::uuid,$3::uuid,$4,1,'bootstrap',(1::numeric/(10::numeric^65)))`, "album_member_order_revisions_rank_pageable", added.Album.ID, assetID, libraryID, ordinal+1005)
	validStateInteger := `UPDATE carlina.album_member_order_states SET rank=(10::numeric^64-1) WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`
	validStateFractional := `UPDATE carlina.album_member_order_states SET rank=(('0.'||repeat('0',63)||'1')::numeric) WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`
	expectOrderCheckAccepts(t, ctx, pool, validStateInteger, added.Album.ID, assetID, ordinal)
	expectOrderCheckAccepts(t, ctx, pool, validStateFractional, added.Album.ID, assetID, ordinal)
	expectOrderCheckConstraintFailure(t, ctx, pool, `UPDATE carlina.album_member_order_states SET rank=(10::numeric^64) WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, "album_member_order_states_rank_pageable", added.Album.ID, assetID, ordinal)
	expectOrderCheckConstraintFailure(t, ctx, pool, `UPDATE carlina.album_member_order_states SET rank=(-10::numeric^64) WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, "album_member_order_states_rank_pageable", added.Album.ID, assetID, ordinal)
	expectOrderCheckConstraintFailure(t, ctx, pool, `UPDATE carlina.album_member_order_states SET rank=(1::numeric/(10::numeric^65)) WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, "album_member_order_states_rank_pageable", added.Album.ID, assetID, ordinal)
	afterRankGeneration, afterRankEpoch, afterRankAudit := albumMutationCounts(t, ctx, pool, added.Album.ID, libraryID)
	if beforeRankGeneration != afterRankGeneration || beforeRankEpoch != afterRankEpoch || beforeRankAudit != afterRankAudit {
		t.Fatalf("out-of-range rank changed projections generation %d/%d epoch %d/%d audit %d/%d", beforeRankGeneration, afterRankGeneration, beforeRankEpoch, afterRankEpoch, beforeRankAudit, afterRankAudit)
	}

	// A repeatable-read writer that observed the old revision cannot publish a
	// direct order child after a concurrent asset revision replacement. The
	// deferred exact-current-revision witness must fail (or serialization-fail)
	// rather than accepting a stale observed revision.
	rrTx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer rrTx.Rollback(ctx) //nolint:errcheck
	var observedRevision, rrAlbumHead, rrName, rrOrderHead, rrRank string
	var rrAlbumGeneration, rrEpoch, rrNext, rrOrderGeneration int64
	var rrArchived bool
	if err = rrTx.QueryRow(ctx, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id=$1::uuid`, assetID).Scan(&observedRevision); err != nil {
		t.Fatal(err)
	}
	if err = rrTx.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal FROM carlina.album_states WHERE album_id=$1::uuid`, added.Album.ID).Scan(&rrAlbumGeneration, &rrAlbumHead, &rrName, &rrArchived, &rrNext); err != nil {
		t.Fatal(err)
	}
	if err = rrTx.QueryRow(ctx, `SELECT generation,head_album_member_order_revision_id::text,rank::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND member_ordinal=$3`, added.Album.ID, assetID, ordinal).Scan(&rrOrderGeneration, &rrOrderHead, &rrRank); err != nil {
		t.Fatal(err)
	}
	if err = rrTx.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&rrEpoch); err != nil {
		t.Fatal(err)
	}
	_ = insertAlbumReplacementRevision(t, ctx, pool, libraryID, assetID, observedRevision)
	var rrParent, rrChild string
	if err = rrTx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&rrParent, &rrChild); err != nil {
		t.Fatal(err)
	}
	if _, err = rrTx.Exec(ctx, `INSERT INTO carlina.album_member_order_revisions(album_member_order_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_order_revision_id,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,'move_member',$8::uuid,$9::uuid,($10::numeric+1024))`, rrChild, rrParent, added.Album.ID, assetID, libraryID, ordinal, rrOrderGeneration+1, rrOrderHead, observedRevision, rrRank); err != nil {
		t.Fatal(err)
	}
	if _, err = rrTx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'move_member',$5::uuid,$6,$7,$8,$9::uuid,$10,$11::uuid,$12::uuid,'order-rr-stale','order-rr-stale-key',repeat('c',64))`, rrParent, added.Album.ID, libraryID, rrAlbumGeneration+1, rrAlbumHead, rrName, rrArchived, rrNext, assetID, ordinal, actor.UserID, actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = rrTx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid WHERE album_id=$1::uuid AND generation=$4`, added.Album.ID, rrAlbumGeneration+1, rrParent, rrAlbumGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err = rrTx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=$2 WHERE library_id=$1::uuid AND generation=$3`, libraryID, rrEpoch+1, rrEpoch); err != nil {
		t.Fatal(err)
	}
	if _, err = rrTx.Exec(ctx, `UPDATE carlina.album_member_order_states SET generation=$2,head_album_member_order_revision_id=$3::uuid,rank=($4::numeric+1024) WHERE album_id=$1::uuid AND asset_id=$5::uuid AND member_ordinal=$6 AND generation=$7`, added.Album.ID, rrOrderGeneration+1, rrChild, rrRank, assetID, ordinal, rrOrderGeneration); err != nil {
		t.Fatal(err)
	}
	if err = rrTx.Commit(ctx); err == nil {
		t.Fatal("repeatable-read stale observed order transaction unexpectedly committed")
	}
	expectOrderSQLTransactionFailure(t, ctx, pool, func(tx pgx.Tx) error {
		var parentID, childID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&parentID, &childID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_member_order_revisions(album_member_order_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_order_revision_id,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,'move_member',$8::uuid,$9::uuid,'2048'::numeric)`, childID, parentID, added.Album.ID, assetID, libraryID, ordinal, orderGeneration+1, orderHead, revisionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'move_member',$5::uuid,$6,$7,$8,$9::uuid,$10,$11::uuid,$12::uuid,'order-no-state','order-no-state-key',repeat('b',64))`, parentID, added.Album.ID, libraryID, albumGeneration+1, albumHead, name, archived, nextOrdinal, assetID, ordinal, actor.UserID, actor.SessionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid WHERE album_id=$1::uuid AND generation=$4`, added.Album.ID, albumGeneration+1, parentID, albumGeneration); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=$2 WHERE library_id=$1::uuid AND generation=$3`, libraryID, epoch+1, epoch); err != nil {
			return err
		}
		return nil
	})
}

func TestStaticAlbumReorderScalePostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_ALBUMS_SCALE") != "1" {
		t.Skip("CARLINA_ALBUMS_SCALE=1 is required for the 140k acceptance fixture")
	}
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, seedAsset, seedRevision := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Order scale", IdempotencyKey: "order-scale-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: seedAsset, RevisionID: seedRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "order-scale-seed"})
	if err != nil {
		t.Fatal(err)
	}
	var memberHead, orderHead, blobID string
	if err = pool.QueryRow(ctx, `SELECT head_album_member_revision_id::text FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, added.Album.ID, seedAsset).Scan(&memberHead); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT head_album_member_order_revision_id::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, added.Album.ID, seedAsset).Scan(&orderHead); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.blobs WHERE library_id=$1::uuid ORDER BY created_at DESC LIMIT 1`, libraryID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	const scaleMembers = 140000
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE order_scale_seed(n bigint PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,job_id uuid NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO order_scale_seed SELECT n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$1::bigint) AS series(n)`, scaleMembers); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) SELECT asset_id,$1::uuid FROM order_scale_seed`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM order_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,$1::uuid, $2::uuid,1,'order-scale-'||n||'.jpg','image/jpeg',1,repeat('a',64),'ready',1,1,1,1,1,'order-scale-v1',clock_timestamp(),job_id FROM order_scale_seed`, libraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets AS asset SET current_revision_id=seed.revision_id FROM order_scale_seed AS seed WHERE asset.asset_id=seed.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) SELECT $1::uuid,asset_id,$2::uuid,1,$3::uuid,true,n+1 FROM order_scale_seed`, added.Album.ID, libraryID, memberHead); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) SELECT $1::uuid,asset_id,$2::uuid,n+1,1,$3::uuid,true,(n+1)*1024 FROM order_scale_seed`, added.Album.ID, libraryID, orderHead); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.album_states SET next_ordinal=$2::bigint WHERE album_id=$1::uuid`, added.Album.ID, scaleMembers+2); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"assets", "asset_revisions", "album_member_states", "album_member_order_states"} {
		if _, err = pool.Exec(ctx, fmt.Sprintf(`ANALYZE carlina.%s`, table)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := repository.Items(ctx, actor, added.Album.ID, "", 100)
	if err != nil || len(page.Items) != 100 || page.NextCursor == "" {
		t.Fatalf("order scale first page = %d cursor=%q err=%v", len(page.Items), page.NextCursor, err)
	}
	continuation, err := repository.Items(ctx, actor, added.Album.ID, page.NextCursor, 100)
	if err != nil || len(continuation.Items) != 100 || continuation.Items[0].Ordinal <= page.Items[len(page.Items)-1].Ordinal {
		t.Fatalf("order scale continuation = %d first=%+v err=%v", len(continuation.Items), continuation.Items, err)
	}
	if page.Items[0].Item.AssetID == "" || page.Items[0].Ordinal < 1 || continuation.Items[0].Ordinal <= page.Items[0].Ordinal {
		t.Fatalf("order scale functional frontier is vacuous: first=%+v continuation=%+v", page.Items[0], continuation.Items[0])
	}
	decoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if bytesContain(decoded, page.Items[0].Item.AssetID) {
		t.Fatalf("order cursor exposed asset identity: %q", decoded)
	}

	itemCursor, err := decodeItemCursor(page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	productionFrontier := `SELECT member.asset_id::text,asset.current_revision_id::text,member.ordinal,ordering.rank::text FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included JOIN carlina.assets asset ON asset.asset_id=member.asset_id AND asset.library_id=member.library_id JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (NOT $3::boolean OR (ordering.rank,member.ordinal)>($4::numeric,$5::bigint)) AND asset.state='active' AND revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache') AND ` + access.CurrentAssetSourceVisibilitySQL + ` ORDER BY ordering.rank,member.ordinal LIMIT $6`
	productionArgs := [][]any{
		{added.Album.ID, libraryID, false, "0", int64(0), 101},
		{added.Album.ID, libraryID, true, itemCursor.Rank, itemCursor.Ordinal, 101},
	}
	for index, args := range productionArgs {
		var plan []byte
		if err = pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+productionFrontier, args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		assertOrderProductionPlan(t, plan, index)
	}
	// The exact production join can legitimately choose a parallel scan on a
	// synthetic 140k source-visibility fixture. Keep independent direct-index
	// evidence for the sparse current frontier without planner hints.
	indexFrontier := `SELECT ordering.asset_id::text,ordering.member_ordinal,ordering.rank FROM carlina.album_member_order_states ordering WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (ordering.rank,ordering.member_ordinal)>($3::numeric,$4::bigint) ORDER BY ordering.rank,ordering.member_ordinal LIMIT $5`
	indexArgs := [][]any{
		{added.Album.ID, libraryID, "0", int64(0), 101},
		{added.Album.ID, libraryID, itemCursor.Rank, itemCursor.Ordinal, 101},
	}
	for index, args := range indexArgs {
		var plan []byte
		if err = pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+indexFrontier, args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		text := strings.ToLower(string(plan))
		if strings.Contains(text, "offset") || strings.Contains(text, "album_member_order_revisions") || strings.Contains(text, "album_member_revisions") || strings.Contains(text, "album_member_caption_revisions") {
			t.Fatalf("order scale plan %d scanned forbidden history/offset: %s", index, text)
		}
		if !strings.Contains(text, "album_member_order_states") {
			t.Fatalf("order scale plan %d omitted order-state current frontier: %s", index, text)
		}
		if !strings.Contains(text, "album_member_order_states_current_order") {
			t.Fatalf("order scale plan %d did not use the partial current-order index: %s", index, text)
		}
		t.Logf("order scale index plan %d: %s", index, summarizePlan(plan))
	}
}

func assertOrderAssetIDs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID string, want []string) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT asset_id::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND included ORDER BY rank,member_ordinal`, albumID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var asset string
		if err = rows.Scan(&asset); err != nil {
			t.Fatal(err)
		}
		got = append(got, asset)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func assertAlbumOrderState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, assetID string, included bool, generation int64) {
	t.Helper()
	var gotIncluded bool
	var gotGeneration int64
	if err := pool.QueryRow(ctx, `SELECT included,generation FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND included=$3`, albumID, assetID, included).Scan(&gotIncluded, &gotGeneration); err != nil {
		t.Fatal(err)
	}
	if gotIncluded != included || gotGeneration != generation {
		t.Fatalf("order state included=%v generation=%d, want %v/%d", gotIncluded, gotGeneration, included, generation)
	}
}

func countOrderHistory(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, assetID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_member_order_revisions WHERE album_id=$1::uuid AND asset_id=$2::uuid`, albumID, assetID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func albumMutationCounts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, libraryID string) (generation, epoch, audits int64) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.album_states WHERE album_id=$1::uuid`, albumID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1`, albumID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	return generation, epoch, audits
}

func expectOrderSQLTransactionFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, apply func(pgx.Tx) error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = apply(tx); err == nil {
		err = tx.Commit(ctx)
	}
	if err == nil {
		t.Fatal("order SQL transaction unexpectedly committed")
	}
}

func expectOrderCheckAccepts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, statement, args...); err != nil {
		t.Fatalf("valid rank boundary rejected: %v", err)
	}
}

func expectOrderCheckConstraintFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement, constraint string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, statement, args...); err == nil {
		t.Fatalf("rank CHECK unexpectedly accepted invalid value: %s", statement)
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("rank CHECK returned non-PostgreSQL error: %v", err)
		}
		if pgErr.Code != "23514" || pgErr.ConstraintName != constraint {
			t.Fatalf("rank CHECK error code=%s constraint=%q, want 23514/%q", pgErr.Code, pgErr.ConstraintName, constraint)
		}
	}
}

func bytesContain(haystack []byte, needle string) bool {
	return needle != "" && strings.Contains(string(haystack), needle)
}

func summarizePlan(raw []byte) string {
	var explain []map[string]any
	if json.Unmarshal(raw, &explain) != nil || len(explain) == 0 {
		return string(raw)
	}
	return fmt.Sprintf("planning=%v execution=%v", explain[0]["Planning Time"], explain[0]["Execution Time"])
}

func assertOrderProductionPlan(t *testing.T, raw []byte, frontier int) {
	t.Helper()
	text := strings.ToLower(string(raw))
	for _, forbidden := range []string{"offset", "album_member_order_revisions", "album_member_revisions", "album_member_caption_revisions"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("production order frontier %d scanned forbidden %s: %s", frontier, forbidden, text)
		}
	}
	if !strings.Contains(text, "album_member_order_states") || !strings.Contains(text, "actual rows") || !strings.Contains(text, "actual loops") {
		t.Fatalf("production order frontier %d omitted bounded order-state plan evidence: %s", frontier, text)
	}
	var explain []map[string]any
	if err := json.Unmarshal(raw, &explain); err != nil || len(explain) == 0 {
		t.Fatalf("production order frontier %d has invalid EXPLAIN JSON", frontier)
	}
	root, _ := explain[0]["Plan"].(map[string]any)
	if root == nil {
		root, _ = explain[0]["plan"].(map[string]any)
	}
	if root == nil {
		t.Fatalf("production order frontier %d has no root plan", frontier)
	}
	rows := planNumber(root, "Actual Rows", "actual rows")
	loops := planNumber(root, "Actual Loops", "actual loops")
	if rows < 1 || rows > 101 || loops < 1 || loops > 8 {
		t.Fatalf("production order frontier %d root rows=%v loops=%v, want bounded 1..101/1..8", frontier, rows, loops)
	}
	t.Logf("production order frontier %d root=%v rows=%v loops=%v", frontier, root["Node Type"], rows, loops)
}

func planNumber(plan map[string]any, keys ...string) float64 {
	for _, key := range keys {
		if value, ok := plan[key].(float64); ok {
			return value
		}
	}
	return 0
}
