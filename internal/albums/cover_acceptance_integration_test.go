//go:build integration

package albums

import (
	"context"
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

// Cover acceptance is deliberately separate from the schema-36 album suite.
// It exercises the schema-38 snapshot extension without weakening the older
// response, member-history, cursor, or source-authority assertions.

func TestStaticAlbumCoverLifecycleReplayAndArchivePostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	secondAsset, secondRevision := insertAlbumAsset(t, ctx, pool, libraryID, "second-cover.jpg", "e")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cover lifecycle", IdempotencyKey: "cover-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cover-add-one"})
	if err != nil || added.Album.Generation != 2 {
		t.Fatalf("add one = %+v, %v", added, err)
	}
	added, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "cover-add-two"})
	if err != nil || added.Album.Generation != 3 {
		t.Fatalf("add two = %+v, %v", added, err)
	}

	set := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 3, Operation: SetCover, IdempotencyKey: "cover-set-one"}
	setStatus, err := repository.Apply(ctx, actor, set)
	if err != nil || setStatus.Album.Generation != 4 || setStatus.Album.CoverAssetID != assetID {
		t.Fatalf("set cover = %+v, %v", setStatus, err)
	}
	var beforeReplayRevisions, beforeReplayAudits, beforeReplayEpoch int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid`, created.Album.ID).Scan(&beforeReplayRevisions); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1`, created.Album.ID).Scan(&beforeReplayAudits); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&beforeReplayEpoch); err != nil {
		t.Fatal(err)
	}
	replayed, err := repository.Apply(ctx, actor, set)
	if err != nil || !replayed.Replayed || replayed.Album.CoverAssetID != assetID {
		t.Fatalf("exact cover replay = %+v, %v", replayed, err)
	}
	var afterReplayRevisions, afterReplayAudits, afterReplayEpoch int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid`, created.Album.ID).Scan(&afterReplayRevisions); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1`, created.Album.ID).Scan(&afterReplayAudits); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&afterReplayEpoch); err != nil {
		t.Fatal(err)
	}
	if beforeReplayRevisions != afterReplayRevisions || beforeReplayAudits != afterReplayAudits || beforeReplayEpoch != afterReplayEpoch {
		t.Fatalf("replay changed durable state revisions=%d/%d audits=%d/%d epoch=%d/%d", beforeReplayRevisions, afterReplayRevisions, beforeReplayAudits, afterReplayAudits, beforeReplayEpoch, afterReplayEpoch)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 3, Operation: ClearCover, IdempotencyKey: set.IdempotencyKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent cover replay = %v, want ErrReplayConflict", err)
	}

	removed, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 4, Operation: Remove, IdempotencyKey: "cover-remove-selected"})
	if err != nil || removed.Album.Generation != 5 || removed.Album.CoverAssetID != "" {
		t.Fatalf("remove selected cover = %+v, %v", removed, err)
	}
	var operation string
	var coverAsset *string
	if err = pool.QueryRow(ctx, `SELECT operation,cover_asset_id::text FROM carlina.album_revisions WHERE album_revision_id=$1::uuid`, removed.Album.HeadRevisionID).Scan(&operation, &coverAsset); err != nil {
		t.Fatal(err)
	}
	if operation != string(Remove) || coverAsset != nil {
		t.Fatalf("remove snapshot operation=%q cover=%v, want remove/null", operation, coverAsset)
	}

	setSecond := Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 5, Operation: SetCover, IdempotencyKey: "cover-set-two"}
	if status, applyErr := repository.Apply(ctx, actor, setSecond); applyErr != nil || status.Album.CoverAssetID != secondAsset {
		t.Fatalf("set second cover = %+v, %v", status, applyErr)
	}
	v2WithCover, err := repository.StatusWithCover(ctx, actor, created.Album.ID)
	if err != nil || v2WithCover.Album.Cover == nil || v2WithCover.Album.Cover.AssetID != secondAsset {
		t.Fatalf("v2 safe cover = %+v, %v", v2WithCover, err)
	}
	v2WithCoverJSON, _ := json.Marshal(v2WithCover)
	if strings.Contains(string(v2WithCoverJSON), `cover_asset_id`) {
		t.Fatalf("v2 status disclosed raw cover identity: %s", v2WithCoverJSON)
	}
	archived, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 6, Operation: Archive, IdempotencyKey: "cover-archive"})
	if err != nil || !archived.Album.Archived || archived.Album.CoverAssetID != secondAsset {
		t.Fatalf("archive with cover = %+v, %v", archived, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 7, Operation: SetCover, IdempotencyKey: "cover-archived-set"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived set cover = %v, want ErrInvalidInput", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 7, Operation: ClearCover, IdempotencyKey: "cover-archived-clear"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived clear cover = %v, want ErrInvalidInput", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 7, Operation: Reactivate, IdempotencyKey: "cover-reactivate"}); err != nil {
		t.Fatal(err)
	}
	cleared, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, ExpectedGeneration: 8, Operation: ClearCover, IdempotencyKey: "cover-clear"})
	if err != nil || cleared.Album.Generation != 9 || cleared.Album.CoverAssetID != "" {
		t.Fatalf("clear after reactivate = %+v, %v", cleared, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 3, Operation: SetCover, IdempotencyKey: "cover-stale-generation"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale cover generation = %v, want ErrGeneration", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 9, Operation: SetCover, IdempotencyKey: "cover-nonmember"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("removed nonmember cover = %v, want ErrInvalidInput", err)
	}

	v1, err := repository.Status(ctx, actor, created.Album.ID)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := repository.StatusWithCover(ctx, actor, created.Album.ID)
	if err != nil {
		t.Fatal(err)
	}
	v1JSON, _ := json.Marshal(v1)
	v2JSON, _ := json.Marshal(v2)
	if strings.Contains(string(v1JSON), `"cover"`) || strings.Contains(string(v1JSON), `cover_asset_id`) {
		t.Fatalf("legacy status disclosed cover projection: %s", v1JSON)
	}
	if strings.Contains(string(v2JSON), `cover_asset_id`) {
		t.Fatalf("v2 status disclosed raw cover identity: %s", v2JSON)
	}
}

func TestStaticAlbumCoverRevisionAndAuthorizationFencesPostgreSQL(t *testing.T) {
	t.Run("revision replacement", func(t *testing.T) {
		ctx, pool := openAlbumsAcceptance(t)
		actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Revision fence", IdempotencyKey: "revision-create"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "revision-add"}); err != nil {
			t.Fatal(err)
		}
		replacement := insertAlbumReplacementRevision(t, ctx, pool, libraryID, assetID, revisionID)
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "revision-old-cover"}); !errors.Is(err, ErrRevision) {
			t.Fatalf("old revision cover = %v, want ErrRevision", err)
		}
		status, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: replacement, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "revision-new-cover"})
		if err != nil || status.Album.CoverAssetID != assetID {
			t.Fatalf("new revision cover = %+v, %v", status, err)
		}
	})

	for _, revoke := range []struct {
		name  string
		apply func(*testing.T, context.Context, *pgxpool.Pool, Actor, string)
	}{
		{name: "session", apply: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor Actor, _ string) {
			if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='cover.test' WHERE session_id=$1::uuid`, actor.SessionID); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "membership", apply: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor Actor, libraryID string) {
			if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(revoke.name, func(t *testing.T) {
			ctx, pool := openAlbumsAcceptance(t)
			actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Revoke fence", IdempotencyKey: "revoke-create-" + revoke.name})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "revoke-add-" + revoke.name}); err != nil {
				t.Fatal(err)
			}
			set := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "revoke-set-" + revoke.name}
			if _, err = repository.Apply(ctx, actor, set); err != nil {
				t.Fatal(err)
			}
			revoke.apply(t, ctx, pool, actor, libraryID)
			if _, err = repository.Apply(ctx, actor, set); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s exact replay after revoke = %v, want ErrNotFound", revoke.name, err)
			}
		})
	}

	t.Run("source", func(t *testing.T) {
		ctx, pool := openAlbumsAcceptance(t)
		actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
		authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, assetID, fmt.Sprintf("cover-source-%d", time.Now().UnixNano()))
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Source fence", IdempotencyKey: "source-cover-create"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "source-cover-add"}); err != nil {
			t.Fatal(err)
		}
		set := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "source-cover-set"}
		if _, err = repository.Apply(ctx, actor, set); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, authority.SourceGrantID); err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, set); !errors.Is(err, ErrNotFound) {
			t.Fatalf("source exact replay after revoke = %v, want ErrNotFound", err)
		}
	})
}

func TestStaticAlbumCoverConcurrencyAndSQLGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	secondAsset, secondRevision := insertAlbumAsset(t, ctx, pool, libraryID, "concurrent-cover.jpg", "e")
	thirdAsset, thirdRevision := insertAlbumAsset(t, ctx, pool, libraryID, "concurrent-cover-third.jpg", "f")
	orphanAsset, orphanRevision := insertAlbumAsset(t, ctx, pool, libraryID, "cover-orphan.jpg", "a")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Concurrent covers", IdempotencyKey: "concurrent-create"})
	if err != nil {
		t.Fatal(err)
	}
	for index, input := range []Input{
		{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "concurrent-add-one"},
		{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "concurrent-add-two"},
		{AlbumID: created.Album.ID, AssetID: thirdAsset, RevisionID: thirdRevision, ExpectedGeneration: 3, Operation: Add, IdempotencyKey: "concurrent-add-three"},
	} {
		if _, err = repository.Apply(ctx, actor, input); err != nil {
			t.Fatalf("add %d: %v", index, err)
		}
	}

	identical := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 4, Operation: SetCover, IdempotencyKey: "same-cover-command"}
	const writers = 8
	results := make(chan error, writers)
	var wait sync.WaitGroup
	for i := 0; i < writers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, applyErr := repository.Apply(ctx, actor, identical)
			results <- applyErr
		}()
	}
	wait.Wait()
	close(results)
	for applyErr := range results {
		if applyErr != nil {
			t.Fatalf("identical set cover = %v", applyErr)
		}
	}
	var setRevisions, setAudits int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid AND operation='set_cover'`, created.Album.ID).Scan(&setRevisions); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1 AND event_type='album.set_cover'`, created.Album.ID).Scan(&setAudits); err != nil {
		t.Fatal(err)
	}
	if setRevisions != 1 || setAudits != 1 {
		t.Fatalf("identical set cover effects revisions=%d audits=%d, want 1/1", setRevisions, setAudits)
	}

	// Both distinct commands use the same expected head. Exactly one may
	// publish; a loser must observe the fenced generation after retry.
	first, second := Input{AlbumID: created.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 5, Operation: SetCover, IdempotencyKey: "distinct-cover-one"}, Input{AlbumID: created.Album.ID, AssetID: thirdAsset, RevisionID: thirdRevision, ExpectedGeneration: 5, Operation: SetCover, IdempotencyKey: "distinct-cover-two"}
	distinctResults := make(chan error, 2)
	wait = sync.WaitGroup{}
	for _, input := range []Input{first, second} {
		wait.Add(1)
		go func(input Input) {
			defer wait.Done()
			_, applyErr := repository.Apply(ctx, actor, input)
			distinctResults <- applyErr
		}(input)
	}
	wait.Wait()
	close(distinctResults)
	var successes, generationLosers int
	for applyErr := range distinctResults {
		if applyErr == nil {
			successes++
		} else if errors.Is(applyErr, ErrGeneration) {
			generationLosers++
		} else {
			t.Fatalf("distinct set cover = %v", applyErr)
		}
	}
	if successes != 1 || generationLosers != 1 {
		t.Fatalf("distinct set cover successes=%d generation_losers=%d, want 1/1", successes, generationLosers)
	}

	status, err := repository.Status(ctx, actor, created.Album.ID)
	if err != nil {
		t.Fatal(err)
	}
	var head string
	if err = pool.QueryRow(ctx, `SELECT head_album_revision_id::text FROM carlina.album_states WHERE album_id=$1::uuid`, created.Album.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	expectCoverSQLFailure(t, ctx, pool, `UPDATE carlina.album_revisions SET cover_asset_id=NULL WHERE album_revision_id=$1::uuid`, head)
	expectCoverSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_revisions WHERE album_revision_id=$1::uuid`, head)
	expectCoverSQLFailure(t, ctx, pool, `UPDATE carlina.album_states SET cover_asset_id=NULL WHERE album_id=$1::uuid`, status.Album.ID)
	expectCoverSQLFailure(t, ctx, pool, `UPDATE carlina.album_library_projection_states SET generation=generation+2 WHERE library_id=$1::uuid`, libraryID)

	// A cover command cannot publish a non-member or an orphan immutable
	// snapshot. Include the observed revision so the cover-shape check passes;
	// each transaction then reaches the intended deferred publication guard.
	expectCoverSQLFailure(t, ctx, pool, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,cover_asset_id,cover_observed_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256)
		SELECT gen_random_uuid(),album_id,library_id,generation+1,'set_cover',head_album_revision_id,name,archived,next_ordinal,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'cover-nonmember','cover-nonmember-key',repeat('a',64)
		FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID, orphanAsset, orphanRevision, actor.UserID, actor.SessionID)

	// An otherwise-valid successor must still be published through the album
	// head and the same library epoch. Choose an included asset that is not the
	// current cover so predecessor validation cannot mask this assertion.
	var currentCover string
	if err = pool.QueryRow(ctx, `SELECT COALESCE(cover_asset_id::text,'') FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID).Scan(&currentCover); err != nil {
		t.Fatal(err)
	}
	validOrphanAsset, validOrphanRevision := secondAsset, secondRevision
	if currentCover == validOrphanAsset {
		validOrphanAsset, validOrphanRevision = thirdAsset, thirdRevision
	}
	expectCoverSQLFailure(t, ctx, pool, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,cover_asset_id,cover_observed_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256)
		SELECT gen_random_uuid(),album_id,library_id,generation+1,'set_cover',head_album_revision_id,name,archived,next_ordinal,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'cover-unpublished','cover-unpublished-key',repeat('b',64)
		FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID, validOrphanAsset, validOrphanRevision, actor.UserID, actor.SessionID)

	// A fully published successor with mismatched user/session provenance is
	// rejected independently of the history/state/epoch guards.
	foreignActor := insertAlbumActor(t, ctx, pool, libraryID, "contributor")
	expectCoverSQLTransactionFailure(t, ctx, pool, func(tx pgx.Tx) error {
		var generation, next int64
		var predecessor, name string
		var archived bool
		if err := tx.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal FROM carlina.album_states WHERE album_id=$1::uuid FOR UPDATE`, status.Album.ID).Scan(&generation, &predecessor, &name, &archived, &next); err != nil {
			return err
		}
		commandID, err := insertDirectCoverRevision(ctx, tx, status.Album.ID, libraryID, generation+1, predecessor, name, archived, next, validOrphanAsset, validOrphanRevision, foreignActor.UserID, actor.SessionID, "cover-provenance", "cover-provenance-key", strings.Repeat("c", 64))
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,cover_asset_id=$4::uuid,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND generation=$5`, status.Album.ID, generation+1, commandID, validOrphanAsset, generation); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=generation+1,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID)
		return err
	})
}

func TestStaticAlbumCoverScaleHydrationPlanPostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_ALBUMS_SCALE") != "1" {
		t.Skip("CARLINA_ALBUMS_SCALE=1 is required for the 140k cover hydration fixture")
	}
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, seedAsset, seedRevision := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cover scale", IdempotencyKey: "cover-scale-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: seedAsset, RevisionID: seedRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cover-scale-add"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: seedAsset, RevisionID: seedRevision, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "cover-scale-set"}); err != nil {
		t.Fatal(err)
	}
	var seedMemberHead, blobID string
	if err = pool.QueryRow(ctx, `SELECT head_album_member_revision_id::text FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, created.Album.ID, seedAsset).Scan(&seedMemberHead); err != nil {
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
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE cover_scale_seed(n bigint PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,job_id uuid NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cover_scale_seed SELECT n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$1::bigint) AS series(n)`, scaleMembers); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) SELECT asset_id,$1::uuid FROM cover_scale_seed`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM cover_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,$1::uuid,$2::uuid,1,'cover-scale-'||n||'.jpg','image/jpeg',1,repeat('a',64),'ready',1,1,1,1,1,'cover-scale-v1',clock_timestamp(),job_id FROM cover_scale_seed`, libraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets AS asset SET current_revision_id=seed.revision_id FROM cover_scale_seed AS seed WHERE asset.asset_id=seed.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) SELECT $1::uuid,asset_id,$2::uuid,1,$3::uuid,true,n+1 FROM cover_scale_seed`, created.Album.ID, libraryID, seedMemberHead); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.album_states SET next_ordinal=$2::bigint,updated_at=clock_timestamp() WHERE album_id=$1::uuid`, created.Album.ID, scaleMembers+2); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"assets", "asset_revisions", "album_member_states", "album_states"} {
		if _, err = pool.Exec(ctx, fmt.Sprintf(`ANALYZE carlina.%s`, table)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := repository.ListWithCovers(ctx, actor, libraryID, "", 100)
	if err != nil || len(page.Albums) != 1 || page.Albums[0].Cover == nil || page.Albums[0].Cover.AssetID != seedAsset {
		t.Fatalf("scale cover page = %+v, %v", page, err)
	}
	var plan []byte
	if err = pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON)
		SELECT state.album_id::text,asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text
		FROM carlina.album_states state
		JOIN carlina.assets asset ON asset.asset_id=state.cover_asset_id AND asset.library_id=state.library_id
		JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
		JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
		WHERE state.album_id=ANY($1::uuid[]) AND asset.state='active' AND revision.state='ready'
		  AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache')`, []string{created.Album.ID}).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	planText := strings.ToLower(string(plan))
	if strings.Contains(planText, "offset") || strings.Contains(planText, "album_revisions") || strings.Contains(planText, "album_member_revisions") {
		t.Fatalf("cover hydration plan scanned history/offset: %s", planText)
	}
	if !strings.Contains(planText, "actual loops") || !strings.Contains(planText, "shared hit blocks") {
		t.Fatalf("cover hydration plan omitted runtime evidence: %s", planText)
	}
	t.Logf("cover hydration 140k plan=%s", planText)
}

func TestStaticAlbumCoverRepeatableReadRevisionReplacementRacePostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cover replacement race", IdempotencyKey: "cover-race-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cover-race-add"}); err != nil {
		t.Fatal(err)
	}

	var beforeGeneration, beforeEpoch int64
	var beforeHead, beforeCover string
	if err = pool.QueryRow(ctx, `SELECT state.generation,state.head_album_revision_id::text,COALESCE(state.cover_asset_id::text,''),epoch.generation FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid`, created.Album.ID).Scan(&beforeGeneration, &beforeHead, &beforeCover, &beforeEpoch); err != nil {
		t.Fatal(err)
	}
	if beforeCover != "" {
		t.Fatalf("initial cover = %q, want empty", beforeCover)
	}

	txA, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback(ctx) //nolint:errcheck
	var generation, next int64
	var predecessor, name, observedRevision string
	var archived bool
	if err = txA.QueryRow(ctx, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal FROM carlina.album_states WHERE album_id=$1::uuid FOR SHARE`, created.Album.ID).Scan(&generation, &predecessor, &name, &archived, &next); err != nil {
		t.Fatal(err)
	}
	if err = txA.QueryRow(ctx, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id=$1::uuid AND library_id=$2::uuid`, assetID, libraryID).Scan(&observedRevision); err != nil {
		t.Fatal(err)
	}
	if observedRevision != revisionID || generation != beforeGeneration || predecessor != beforeHead {
		t.Fatalf("race snapshot generation=%d/head=%q/revision=%q, want %d/%q/%q", generation, predecessor, observedRevision, beforeGeneration, beforeHead, revisionID)
	}
	commandID, err := insertDirectCoverRevision(ctx, txA, created.Album.ID, libraryID, generation+1, predecessor, name, archived, next, assetID, observedRevision, actor.UserID, actor.SessionID, "cover-race-direct", "cover-race-direct", strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = txA.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,cover_asset_id=$4::uuid,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND generation=$5`, created.Album.ID, generation+1, commandID, assetID, generation); err != nil {
		t.Fatal(err)
	}
	if _, err = txA.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, libraryID, beforeEpoch+1, beforeEpoch); err != nil {
		t.Fatal(err)
	}

	// The replacement commits after A's Repeatable Read snapshot but before A
	// commits its otherwise-valid-looking cover successor. The deferred exact
	// current-revision witness must turn this into a serialization/constraint
	// failure, never a stale cover publication.
	replacementRevision := insertAlbumReplacementRevision(t, ctx, pool, libraryID, assetID, revisionID)
	if replacementRevision == revisionID {
		t.Fatal("replacement revision reused the old identity")
	}
	commitErr := txA.Commit(ctx)
	if commitErr == nil {
		t.Fatal("stale repeatable-read cover publication committed")
	}
	var pgErr *pgconn.PgError
	if !errors.As(commitErr, &pgErr) || (pgErr.Code != "40001" && pgErr.Code != "23514") {
		t.Fatalf("stale cover commit error = %v, want SQLSTATE 40001 or 23514", commitErr)
	}

	var afterGeneration, afterEpoch int64
	var afterHead, afterCover, afterCurrentRevision string
	if err = pool.QueryRow(ctx, `SELECT state.generation,state.head_album_revision_id::text,COALESCE(state.cover_asset_id::text,''),epoch.generation,asset.current_revision_id::text FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id JOIN carlina.assets asset ON asset.asset_id=$2::uuid AND asset.library_id=state.library_id WHERE state.album_id=$1::uuid`, created.Album.ID, assetID).Scan(&afterGeneration, &afterHead, &afterCover, &afterEpoch, &afterCurrentRevision); err != nil {
		t.Fatal(err)
	}
	if afterGeneration != beforeGeneration || afterHead != beforeHead || afterCover != beforeCover || afterEpoch != beforeEpoch || afterCurrentRevision != replacementRevision {
		t.Fatalf("stale race state generation=%d/%d head=%q/%q cover=%q/%q epoch=%d/%d current=%q/%q", afterGeneration, beforeGeneration, afterHead, beforeHead, afterCover, beforeCover, afterEpoch, beforeEpoch, afterCurrentRevision, replacementRevision)
	}
	var staleCommands int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_revision_id=$1::uuid`, commandID).Scan(&staleCommands); err != nil {
		t.Fatal(err)
	}
	if staleCommands != 0 {
		t.Fatalf("stale direct command survived rollback: %d rows", staleCommands)
	}
}

func TestStaticAlbumCoverSourceRevokeWinsAfterAuthorityLockPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, assetID, fmt.Sprintf("cover-source-race-%d", time.Now().UnixNano()))
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Cover source race", IdempotencyKey: "cover-source-race-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "cover-source-race-add"}); err != nil {
		t.Fatal(err)
	}
	set := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: SetCover, IdempotencyKey: "cover-source-race-set"}

	lockTx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	bindingKind, err := access.LockDerivativeSourceBinding(ctx, lockTx, assetID, libraryID)
	if err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = access.LockCurrentAssetSourceAuthority(ctx, lockTx, assetID, libraryID, bindingKind); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	revokeDone := make(chan error, 1)
	go func() {
		_, revokeErr := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, authority.SourceGrantID)
		revokeDone <- revokeErr
	}()
	select {
	case revokeErr := <-revokeDone:
		_ = lockTx.Rollback(ctx)
		t.Fatalf("source revoke bypassed held authority lock: %v", revokeErr)
	case <-time.After(100 * time.Millisecond):
	}
	if err = lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-revokeDone; err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, set); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cover set after source revoke = %v, want ErrNotFound", err)
	}
	var generation, epoch int64
	if err = pool.QueryRow(ctx, `SELECT state.generation,epoch.generation FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid`, created.Album.ID).Scan(&generation, &epoch); err != nil {
		t.Fatal(err)
	}
	if generation != 2 || epoch != 2 {
		t.Fatalf("source revoke changed album state generation=%d epoch=%d", generation, epoch)
	}
}

func insertAlbumReplacementRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, assetID, previousRevisionID string) string {
	t.Helper()
	var storeID, blobID, jobID, revisionID string
	if err := pool.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'a'),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "albums-replace/"+suffix+".jpg").Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT $1::uuid,$2::uuid,$3::uuid,revision_number+1,'replacement.jpg','image/jpeg',1,lpad(md5($4),64,'b'),'ready',1,1,1,1,1,'albums-cover-replacement',clock_timestamp(),$5::uuid FROM carlina.asset_revisions WHERE revision_id=$6::uuid RETURNING revision_id::text`, assetID, libraryID, blobID, suffix, jobID, previousRevisionID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return revisionID
}

func expectCoverSQLFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	_, execErr := tx.Exec(ctx, statement, args...)
	if execErr == nil {
		execErr = tx.Commit(ctx)
	}
	if execErr == nil {
		t.Fatalf("cover SQL unexpectedly succeeded: %s", statement)
	}
}

func expectCoverSQLTransactionFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, apply func(pgx.Tx) error) {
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
		t.Fatal("cover SQL transaction unexpectedly committed")
	}
}

func insertDirectCoverRevision(ctx context.Context, tx pgx.Tx, albumID, libraryID string, generation int64, predecessor, name string, archived bool, next int64, coverAsset, observedRevision, userID, sessionID, requestID, idempotencyKey, digest string) (string, error) {
	var commandID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&commandID); err != nil {
		return "", err
	}
	_, err := tx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,cover_asset_id,cover_observed_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'set_cover',$5::uuid,$6,$7,$8,$9::uuid,$10::uuid,$11::uuid,$12::uuid,$13,$14,$15)`, commandID, albumID, libraryID, generation, predecessor, name, archived, next, coverAsset, observedRevision, userID, sessionID, requestID, idempotencyKey, digest)
	return commandID, err
}
