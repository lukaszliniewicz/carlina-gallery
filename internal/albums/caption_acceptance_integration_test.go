//go:build integration

package albums

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The broader album acceptance suite owns generic membership/source races.
// This focused schema-39 lane proves caption lifecycle, incarnation scoping,
// safe projections, direct-SQL sealing, and caption CAS atop that foundation.
func TestStaticAlbumMemberCaptionLifecyclePostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption lifecycle", IdempotencyKey: "caption-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-add"})
	if err != nil {
		t.Fatal(err)
	}
	set, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: added.Album.Generation, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "  Café  ", IdempotencyKey: "caption-set"})
	if err != nil || set.Album.Generation != 3 || set.LibraryGeneration != 3 {
		t.Fatalf("set caption = %+v, %v", set, err)
	}
	caption, err := repository.CaptionStatus(ctx, actor, created.Album.ID, assetID)
	if err != nil || caption.Generation != 1 || caption.Caption == nil || *caption.Caption != "Café" || len(caption.History) != 1 {
		t.Fatalf("caption status after set = %+v, %v", caption, err)
	}
	initialRevision := caption.CaptionRevisionID
	page, err := repository.ItemsWithCaptions(ctx, actor, created.Album.ID, "", 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].Caption == nil || *page.Items[0].Caption != "Café" {
		t.Fatalf("caption item projection = %+v, %v", page, err)
	}
	base, err := repository.Items(ctx, actor, created.Album.ID, "", 10)
	if err != nil || len(base.Items) != 1 || base.Items[0].Caption != nil {
		t.Fatalf("base item projection leaked caption = %+v, %v", base, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 3, ExpectedCaptionGeneration: 1, Operation: SetCaption, Caption: "Café", IdempotencyKey: "caption-noop"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("set-caption no-op = %v, want invalid input", err)
	}
	cleared, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 3, ExpectedCaptionGeneration: 1, Operation: ClearCaption, IdempotencyKey: "caption-clear"})
	if err != nil || cleared.Album.Generation != 4 {
		t.Fatalf("clear caption = %+v, %v", cleared, err)
	}
	caption, err = repository.CaptionStatus(ctx, actor, created.Album.ID, assetID)
	if err != nil || caption.Generation != 2 || caption.Caption != nil || len(caption.History) != 2 {
		t.Fatalf("caption status after clear = %+v, %v", caption, err)
	}
	clearedRevision := caption.CaptionRevisionID
	setAgain, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 4, ExpectedCaptionGeneration: 2, Operation: SetCaption, Caption: "Second caption", IdempotencyKey: "caption-set-again"})
	if err != nil || setAgain.Album.Generation != 5 {
		t.Fatalf("set caption again = %+v, %v", setAgain, err)
	}
	caption, err = repository.CaptionStatus(ctx, actor, created.Album.ID, assetID)
	if err != nil || caption.Generation != 3 {
		t.Fatalf("caption status after second set = %+v, %v", caption, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 5, ExpectedCaptionGeneration: 3, RestoreCaptionRevisionID: caption.CaptionRevisionID, Operation: RestoreCaption, IdempotencyKey: "caption-restore-current"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("restore current snapshot = %v, want invalid input", err)
	}
	// Restore the explicit cleared snapshot, proving nullable snapshots are
	// complete history rather than a special destructive operation.
	restored, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 5, ExpectedCaptionGeneration: 3, RestoreCaptionRevisionID: clearedRevision, Operation: RestoreCaption, IdempotencyKey: "caption-restore-clear"})
	if err != nil || restored.Album.Generation != 6 {
		t.Fatalf("restore cleared caption = %+v, %v", restored, err)
	}
	caption, err = repository.CaptionStatus(ctx, actor, created.Album.ID, assetID)
	if err != nil || caption.Generation != 4 || caption.Caption != nil || len(caption.History) != 4 {
		t.Fatalf("caption status after restore clear = %+v, %v", caption, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.album_member_caption_revisions SET caption='rewritten' WHERE album_member_caption_revision_id=$1::uuid`, initialRevision); err == nil {
		t.Fatal("caption history update was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.album_member_caption_states SET generation=generation+2 WHERE album_id=$1::uuid AND asset_id=$2::uuid`, created.Album.ID, assetID); err == nil {
		t.Fatal("caption state generation skip was accepted")
	}
	if _, err = pool.Exec(ctx, `DELETE FROM carlina.album_member_caption_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, created.Album.ID, assetID); err == nil {
		t.Fatal("caption state deletion was accepted")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.album_member_caption_revisions(album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,observed_revision_id,caption) SELECT head_album_revision_id,album_id,$2::uuid,library_id,1,99,'set_caption',$3::uuid,'late history' FROM carlina.album_states WHERE album_id=$1::uuid`, created.Album.ID, assetID, revisionID); err == nil {
		t.Fatal("post-publication caption history insert was accepted")
	}
	removed, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 6, Operation: Remove, IdempotencyKey: "caption-remove"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.CaptionStatus(ctx, actor, created.Album.ID, assetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed caption status = %v, want not found", err)
	}
	readded, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: removed.Album.Generation, Operation: Add, IdempotencyKey: "caption-readd"})
	if err != nil {
		t.Fatal(err)
	}
	caption, err = repository.CaptionStatus(ctx, actor, created.Album.ID, assetID)
	if err != nil || caption.Generation != 0 || caption.Caption != nil || caption.CaptionRevisionID != "" || len(caption.History) != 0 {
		t.Fatalf("re-added member inherited caption = %+v, %v", caption, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: readded.Album.Generation, ExpectedCaptionGeneration: 1, Operation: SetCaption, Caption: "stale", IdempotencyKey: "caption-stale-cas"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("caption stale generation = %v, want generation", err)
	}
}

func TestStaticAlbumMemberCaptionConcurrentReplayPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption replay", IdempotencyKey: "caption-replay-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-replay-add"}); err != nil {
		t.Fatal(err)
	}
	command := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "Concurrent", IdempotencyKey: "caption-concurrent-replay"}
	start := make(chan struct{})
	results := make(chan Status, 2)
	errs := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			status, applyErr := repository.Apply(ctx, actor, command)
			if applyErr == nil {
				results <- status
			} else {
				errs <- applyErr
			}
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	close(errs)
	for applyErr := range errs {
		t.Fatalf("concurrent replay = %v", applyErr)
	}
	var replayed int
	for status := range results {
		if status.Replayed {
			replayed++
		}
	}
	if replayed != 1 {
		t.Fatalf("concurrent results replayed=%d, want exactly one", replayed)
	}
	var parents, children, audits int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid AND operation='set_caption'`, created.Album.ID).Scan(&parents); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_member_caption_revisions WHERE album_id=$1::uuid`, created.Album.ID).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1 AND event_type='album.set_caption'`, created.Album.ID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if parents != 1 || children != 1 || audits != 1 {
		t.Fatalf("concurrent replay published parent/child/audit=%d/%d/%d, want 1/1/1", parents, children, audits)
	}
}

// This is intentionally not a merely orphaned child insert. It builds the
// complete, otherwise-valid child -> parent -> album-head -> epoch chain and
// proves that schema 39 rejects publication if its caption-state head is
// omitted. That protects the child authority from becoming invisible history.
func TestStaticAlbumMemberCaptionStatePublicationGuardPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption state guard", IdempotencyKey: "caption-state-guard-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-state-guard-add"}); err != nil {
		t.Fatal(err)
	}
	var beforeGeneration, beforeEpoch, beforeChildren, beforeParents int64
	var predecessor, name string
	var archived bool
	var nextOrdinal int64
	if err = pool.QueryRow(ctx, `SELECT state.generation,state.head_album_revision_id::text,state.name,state.archived,state.next_ordinal,epoch.generation,(SELECT count(*) FROM carlina.album_member_caption_revisions WHERE album_id=state.album_id),(SELECT count(*) FROM carlina.album_revisions WHERE album_id=state.album_id AND operation='set_caption') FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid`, created.Album.ID).Scan(&beforeGeneration, &predecessor, &name, &archived, &nextOrdinal, &beforeEpoch, &beforeChildren, &beforeParents); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var parentID, childID string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&parentID, &childID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_caption_revisions(album_member_caption_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,observed_revision_id,caption) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,1,1,'set_caption',$6::uuid,'missing state')`, childID, parentID, created.Album.ID, assetID, libraryID, revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'set_caption',$5::uuid,$6,$7,$8,$9::uuid,1,$10::uuid,$11::uuid,'caption-state-omitted','caption-state-omitted-key',repeat('a',64))`, parentID, created.Album.ID, libraryID, beforeGeneration+1, predecessor, name, archived, nextOrdinal, assetID, actor.UserID, actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.album_states SET generation=$2,head_album_revision_id=$3::uuid,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND generation=$4`, created.Album.ID, beforeGeneration+1, parentID, beforeGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.album_library_projection_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, libraryID, beforeEpoch+1, beforeEpoch); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err == nil {
		t.Fatal("fully linked caption child/parent/head publication without caption state committed")
	}
	var afterGeneration, afterEpoch, afterChildren, afterParents int64
	if err = pool.QueryRow(ctx, `SELECT state.generation,epoch.generation,(SELECT count(*) FROM carlina.album_member_caption_revisions WHERE album_id=state.album_id),(SELECT count(*) FROM carlina.album_revisions WHERE album_id=state.album_id AND operation='set_caption') FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid`, created.Album.ID).Scan(&afterGeneration, &afterEpoch, &afterChildren, &afterParents); err != nil {
		t.Fatal(err)
	}
	if afterGeneration != beforeGeneration || afterEpoch != beforeEpoch || afterChildren != beforeChildren || afterParents != beforeParents {
		t.Fatalf("failed caption-state publication changed durable state generation/epoch/children/parents=%d/%d/%d/%d want %d/%d/%d/%d", afterGeneration, afterEpoch, afterChildren, afterParents, beforeGeneration, beforeEpoch, beforeChildren, beforeParents)
	}
}

func TestStaticAlbumMemberCaptionAuthorityFencesPostgreSQL(t *testing.T) {
	t.Run("viewer and revision", func(t *testing.T) {
		ctx, pool := openAlbumsAcceptance(t)
		actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption fences", IdempotencyKey: "caption-fence-create"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-fence-add"}); err != nil {
			t.Fatal(err)
		}
		viewer := insertAlbumActor(t, ctx, pool, libraryID, "viewer")
		command := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "Fenced", IdempotencyKey: "caption-fence-set"}
		if _, err = repository.Apply(ctx, viewer, command); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("viewer caption write = %v, want access denied", err)
		}
		replacement := insertAlbumReplacementRevision(t, ctx, pool, libraryID, assetID, revisionID)
		if _, err = repository.Apply(ctx, actor, command); !errors.Is(err, ErrRevision) {
			t.Fatalf("stale revision caption write = %v, want revision", err)
		}
		command.RevisionID = replacement
		if _, err = repository.Apply(ctx, actor, command); err != nil {
			t.Fatalf("replacement revision caption write = %v", err)
		}
	})
	for _, revoke := range []struct {
		name  string
		apply func(*testing.T, context.Context, *pgxpool.Pool, Actor, string)
	}{
		{name: "session", apply: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor Actor, _ string) {
			if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='caption.test' WHERE session_id=$1::uuid`, actor.SessionID); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "membership", apply: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor Actor, libraryID string) {
			if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(revoke.name+" replay", func(t *testing.T) {
			ctx, pool := openAlbumsAcceptance(t)
			actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption replay fence", IdempotencyKey: "caption-replay-fence-create-" + revoke.name})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-replay-fence-add-" + revoke.name}); err != nil {
				t.Fatal(err)
			}
			command := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "Replay fence", IdempotencyKey: "caption-replay-fence-set-" + revoke.name}
			if _, err = repository.Apply(ctx, actor, command); err != nil {
				t.Fatal(err)
			}
			revoke.apply(t, ctx, pool, actor, libraryID)
			if _, err = repository.Apply(ctx, actor, command); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s replay after revoke = %v, want not found", revoke.name, err)
			}
		})
	}
	t.Run("source replay", func(t *testing.T) {
		ctx, pool := openAlbumsAcceptance(t)
		actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
		authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, assetID, fmt.Sprintf("caption-source-%d", time.Now().UnixNano()))
		repository, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Caption source fence", IdempotencyKey: "caption-source-create"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "caption-source-add"}); err != nil {
			t.Fatal(err)
		}
		command := Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "Source fence", IdempotencyKey: "caption-source-set"}
		if _, err = repository.Apply(ctx, actor, command); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, authority.SourceGrantID); err != nil {
			t.Fatal(err)
		}
		if _, err = repository.Apply(ctx, actor, command); !errors.Is(err, ErrNotFound) {
			t.Fatalf("caption source replay after revoke = %v, want not found", err)
		}
	})
}
