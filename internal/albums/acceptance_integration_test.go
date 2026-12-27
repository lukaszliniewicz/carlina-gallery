//go:build integration

package albums

import (
	"bytes"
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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// These tests deliberately use only the albums repository boundary and direct
// SQL checks for the immutable/append-only contract. They are kept separate
// from the small smoke test in repository_integration_test.go so that every
// acceptance lane can be selected independently by the tagged PG gate.

func openAlbumsAcceptance(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	timeout := 2 * time.Minute
	if os.Getenv("CARLINA_ALBUMS_SCALE") == "1" {
		timeout = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 24, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err = database.ApplyMigrationsWithPhases(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	return ctx, pool
}

func TestStaticAlbumsAuthorizationLifecycleAndCursorsPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	roles := map[string]Actor{
		"contributor": actor,
		"viewer":      insertAlbumActor(t, ctx, pool, libraryID, "viewer"),
		"manager":     insertAlbumActor(t, ctx, pool, libraryID, "manager"),
		"owner":       insertAlbumActor(t, ctx, pool, libraryID, "owner"),
	}

	created, err := repository.Apply(ctx, actor, Input{
		LibraryID: libraryID, Operation: Create, Name: "Cafe\u0301", IdempotencyKey: "lifecycle-create",
	})
	if err != nil {
		t.Fatalf("create = %v", err)
	}
	if created.Album.Name != "Café" || created.Album.Generation != 1 || created.Album.NextOrdinal != 1 || created.LibraryGeneration != 1 {
		t.Fatalf("normalized create = %+v", created.Album)
	}
	albumID := created.Album.ID

	// Duplicate names are stable identities, not a uniqueness constraint.
	duplicate, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Café", IdempotencyKey: "lifecycle-duplicate"})
	if err != nil || duplicate.Album.ID == albumID {
		t.Fatalf("duplicate name create = %+v, %v", duplicate.Album, err)
	}

	if _, err = repository.Apply(ctx, roles["viewer"], Input{LibraryID: libraryID, Operation: Create, Name: "viewer write", IdempotencyKey: "viewer-write"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer write = %v, want ErrAccessDenied", err)
	}
	for _, role := range []string{"contributor", "manager", "owner"} {
		status, applyErr := repository.Apply(ctx, roles[role], Input{LibraryID: libraryID, Operation: Create, Name: role, IdempotencyKey: "role-create-" + role})
		if applyErr != nil || status.Album.ID == "" {
			t.Fatalf("%s write = %+v, %v", role, status, applyErr)
		}
	}

	added, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "lifecycle-add"})
	if err != nil || added.Album.Generation != 2 || added.Album.NextOrdinal != 2 {
		t.Fatalf("add = %+v, %v", added, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "lifecycle-add-duplicate"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate add = %v, want ErrInvalidInput", err)
	}

	asset2, revision2 := insertAlbumAsset(t, ctx, pool, libraryID, "second.jpg", "e")
	added2, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "lifecycle-add-second"})
	if err != nil || added2.Album.NextOrdinal != 3 {
		t.Fatalf("second add = %+v, %v", added2, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: "00000000-0000-4000-8000-000000000001", ExpectedGeneration: 3, Operation: Remove, IdempotencyKey: "stale-revision"}); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision = %v, want ErrRevision", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: 3, Operation: Remove, IdempotencyKey: "lifecycle-remove-second"}); err != nil {
		t.Fatalf("remove second = %v", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: 4, Operation: Remove, IdempotencyKey: "lifecycle-remove-again"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("remove absent = %v, want ErrInvalidInput", err)
	}
	readded, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: asset2, RevisionID: revision2, ExpectedGeneration: 4, Operation: Add, IdempotencyKey: "lifecycle-readd"})
	if err != nil || readded.Album.NextOrdinal != 4 {
		t.Fatalf("re-add = %+v, %v", readded, err)
	}

	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 5, Operation: Rename, Name: "Café", IdempotencyKey: "lifecycle-noop-rename"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("no-op rename = %v, want ErrInvalidInput", err)
	}
	renamed, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 5, Operation: Rename, Name: "A summer album", IdempotencyKey: "lifecycle-rename"})
	if err != nil || renamed.Album.Name != "A summer album" || renamed.Album.Generation != 6 {
		t.Fatalf("rename = %+v, %v", renamed.Album, err)
	}
	archived, err := repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 6, Operation: Archive, IdempotencyKey: "lifecycle-archive"})
	if err != nil || !archived.Album.Archived {
		t.Fatalf("archive = %+v, %v", archived.Album, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 7, Operation: Archive, IdempotencyKey: "lifecycle-archive-again"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archive again = %v, want ErrInvalidInput", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 7, Operation: Rename, Name: "archived rename", IdempotencyKey: "lifecycle-archived-rename"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived rename = %v, want ErrInvalidInput", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 7, Operation: Reactivate, IdempotencyKey: "lifecycle-reactivate"}); err != nil {
		t.Fatalf("reactivate = %v", err)
	}

	status, err := repository.Status(ctx, actor, albumID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Album.Generation != 8 || status.Album.Archived || len(status.History) != 8 {
		t.Fatalf("final status = %+v", status)
	}
	if status.History[0].Operation != Reactivate || status.History[1].Operation != Archive || status.History[2].Operation != Rename {
		t.Fatalf("history ordering = %+v", status.History[:3])
	}
	if len(status.History) > 0 {
		serialized, marshalErr := json.Marshal(status.History)
		if marshalErr != nil || strings.Contains(string(serialized), asset2) || strings.Contains(string(serialized), assetID) {
			t.Fatalf("history exposed historic asset identity: %s", serialized)
		}
	}

	for role, roleActor := range roles {
		if _, err = repository.List(ctx, roleActor, libraryID, "", 50); err != nil {
			t.Errorf("%s list = %v", role, err)
		}
		if _, err = repository.Status(ctx, roleActor, albumID); err != nil {
			t.Errorf("%s status = %v", role, err)
		}
		page, itemErr := repository.Items(ctx, roleActor, albumID, "", 50)
		if itemErr != nil || len(page.Items) != 2 {
			t.Errorf("%s items = %d, %v", role, len(page.Items), itemErr)
		}
		memberships, membershipErr := repository.AssetMemberships(ctx, roleActor, assetID)
		if membershipErr != nil || len(memberships) != 1 || memberships[0].AlbumID != albumID {
			t.Errorf("%s memberships = %+v, %v", role, memberships, membershipErr)
		}
	}

	// A page frontier is bound to the exact album/library generation that made
	// it. Both metadata and membership commands invalidate the corresponding
	// cursor, preventing page-two drift.
	listPage, err := repository.List(ctx, actor, libraryID, "", 1)
	if err != nil || listPage.NextCursor == "" {
		t.Fatalf("list cursor = %+v, %v", listPage, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, ExpectedGeneration: 8, Operation: Rename, Name: "Cursor invalidated", IdempotencyKey: "cursor-rename"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.List(ctx, actor, libraryID, listPage.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("stale list cursor = %v, want ErrCursor", err)
	}

	itemPage, err := repository.Items(ctx, actor, albumID, "", 1)
	if err != nil || itemPage.NextCursor == "" {
		t.Fatalf("item cursor = %+v, %v", itemPage, err)
	}
	if encoded, decodeErr := base64.RawURLEncoding.DecodeString(itemPage.NextCursor); decodeErr != nil || bytes.Contains(encoded, []byte(assetID)) || bytes.Contains(encoded, []byte(asset2)) {
		t.Fatalf("item cursor exposed raw member asset identity: %q", encoded)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 9, Operation: Remove, IdempotencyKey: "cursor-remove"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Items(ctx, actor, albumID, itemPage.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("stale item cursor = %v, want ErrCursor", err)
	}

	// Current item projections omit trashed and unready assets without exposing
	// why. Membership history remains, while current AssetMemberships is empty.
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 10, Operation: Add, IdempotencyKey: "restore-for-visibility"}); err != nil {
		t.Fatal(err)
	}
	setAlbumTestAssetState(t, ctx, pool, assetID, "trashed")
	if page, e := repository.Items(ctx, actor, albumID, "", 50); e != nil || len(page.Items) != 1 {
		t.Fatalf("trashed current item projection = %+v, %v", page, e)
	}
	if memberships, e := repository.AssetMemberships(ctx, actor, assetID); !errors.Is(e, ErrNotFound) || memberships != nil {
		t.Fatalf("trashed memberships = %+v, %v", memberships, e)
	}
	setAlbumTestAssetState(t, ctx, pool, assetID, "active")
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='pending_metadata' WHERE revision_id=$1::uuid`, revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: albumID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 11, Operation: Remove, IdempotencyKey: "unready-remove"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unready write = %v, want ErrNotFound", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready' WHERE revision_id=$1::uuid`, revisionID); err != nil {
		t.Fatal(err)
	}
}

// setAlbumTestAssetState creates a pre-existing projection fixture for the
// album read-authority assertions. It is deliberately outside source-mutation
// lifecycle coverage: schema 43 demands real append-only intent/event/audit
// provenance for production transitions. This transaction-local replication
// role override keeps the test fixture explicit and coherent at generation
// zero, while leaving production triggers untouched.
func setAlbumTestAssetState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, state string) {
	t.Helper()
	if state != "active" && state != "trashed" {
		t.Fatalf("invalid album fixture state %q", state)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	trashedAt := "NULL"
	if state == "trashed" {
		trashedAt = "clock_timestamp()"
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET state=$2,lifecycle_generation=0,lifecycle_mutation_id=NULL,trashed_at=`+trashedAt+` WHERE asset_id=$1::uuid`, assetID, state); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStaticAlbumsRevocationForeignAndAuditPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Private history", IdempotencyKey: "auth-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "auth-add"}); err != nil {
		t.Fatal(err)
	}

	foreignActor, foreignLibrary, foreignAsset, foreignRevision := insertAlbumFixture(t, ctx, pool)
	if _, err = repository.List(ctx, actor, foreignLibrary, "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign library list = %v, want ErrNotFound", err)
	}
	foreignAlbum, err := repository.Apply(ctx, foreignActor, Input{LibraryID: foreignLibrary, Operation: Create, Name: "Foreign", IdempotencyKey: "foreign-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Status(ctx, actor, foreignAlbum.Album.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign album status = %v, want ErrNotFound", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: foreignAsset, RevisionID: foreignRevision, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "foreign-asset"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign asset add = %v, want ErrNotFound", err)
	}
	if _, err = repository.Status(ctx, actor, "00000000-0000-4000-8000-000000000001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("guessed album status = %v, want ErrNotFound", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: "00000000-0000-4000-8000-000000000002", RevisionID: revisionID, ExpectedGeneration: 2, Operation: Add, IdempotencyKey: "guessed-asset"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("guessed asset add = %v, want ErrNotFound", err)
	}

	var auditCount int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1`, created.Album.ID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 2 {
		t.Fatalf("audit count = %d, want exactly one row per mutation", auditCount)
	}
	var eventType, details string
	if err = pool.QueryRow(ctx, `SELECT event_type,details::text FROM carlina.audit_events WHERE subject_id=$1 ORDER BY created_at DESC LIMIT 1`, created.Album.ID).Scan(&eventType, &details); err != nil {
		t.Fatal(err)
	}
	if eventType != "album.add" || strings.Contains(details, assetID) || strings.Contains(details, "source") || strings.Contains(details, "path") {
		t.Fatalf("unsafe audit projection = %q %q", eventType, details)
	}

	// Session, user, and membership revocation all fail closed and do not turn
	// into an opaque history/cache read.
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='albums.test' WHERE session_id=$1::uuid`, actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Status(ctx, actor, created.Album.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked session status = %v, want ErrNotFound", err)
	}
	if _, err = repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "replayed after revoke", IdempotencyKey: "auth-create"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked replay = %v, want ErrNotFound", err)
	}

	userActor := insertAlbumActor(t, ctx, pool, libraryID, "contributor")
	if _, err = pool.Exec(ctx, `UPDATE carlina.users SET auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, userActor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.List(ctx, userActor, libraryID, "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked user auth status = %v, want ErrNotFound", err)
	}
	membershipActor := insertAlbumActor(t, ctx, pool, libraryID, "contributor")
	if _, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, membershipActor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.List(ctx, membershipActor, libraryID, "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked membership list = %v, want ErrNotFound", err)
	}
}

func TestStaticAlbumsSourceBackedAuthorityPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	authority := attachAlbumSourceAuthority(t, ctx, pool, libraryID, assetID, "source-authority")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Source-backed", IdempotencyKey: "source-album-create"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "source-album-add"})
	if err != nil || added.Album.Generation != 2 {
		t.Fatalf("live source-backed add = %+v, %v", added, err)
	}
	assertAlbumMutationFacts(t, ctx, pool, created.Album.ID, assetID, 2, 1, 2, 2)

	// Selection decisions are current source authority, not album state. A
	// withdrawal must win before the album lock and leave every album fact
	// unchanged.
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: Remove, IdempotencyKey: "source-selection-withdraw-remove"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("selection-withdraw remove = %v, want ErrNotFound", err)
	}
	assertAlbumMutationFacts(t, ctx, pool, created.Album.ID, assetID, 2, 1, 2, 2)
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='include',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid`, authority.SourceObjectID, authority.BindingID); err != nil {
		t.Fatal(err)
	}

	if _, err = pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, Operation: Remove, IdempotencyKey: "source-grant-revoke-remove"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grant-revoked remove = %v, want ErrNotFound", err)
	}
	// This is an exact replay key, but recovery is still authorization-gated;
	// it must not return the historical album status after source revocation.
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "source-album-add"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grant-revoked replay = %v, want ErrNotFound", err)
	}
	assertAlbumMutationFacts(t, ctx, pool, created.Album.ID, assetID, 2, 1, 2, 2)
}

func assertAlbumMutationFacts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, albumID, assetID string, wantGeneration, wantMemberGeneration, wantEpoch, wantAudit int64) {
	t.Helper()
	var generation, memberGeneration, epoch, audits int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.album_states WHERE album_id=$1::uuid`, albumID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, albumID, assetID).Scan(&memberGeneration); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT epoch.generation FROM carlina.album_states state JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid`, albumID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='album' AND subject_id=$1`, albumID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if generation != wantGeneration || memberGeneration != wantMemberGeneration || epoch != wantEpoch || audits != wantAudit {
		t.Fatalf("album mutation facts generation=%d member_generation=%d epoch=%d audits=%d, want %d/%d/%d/%d", generation, memberGeneration, epoch, audits, wantGeneration, wantMemberGeneration, wantEpoch, wantAudit)
	}
}

type albumSourceAuthority struct {
	SourceGrantID, BindingID, SourceObjectID string
}

func attachAlbumSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, assetID, suffix string) albumSourceAuthority {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var activeKey *string
	if err = tx.QueryRow(ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&activeKey); err != nil {
		t.Fatal(err)
	}
	if activeKey == nil {
		key := "albums-source-test-key"
		if _, err = tx.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, key); err != nil {
			t.Fatal(err)
		}
		activeKey = &key
	}
	var ownerID, connectorID, inspectionJobID, materializationJobID, blobID, revisionID, scanID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, "Albums source owner "+suffix).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'owner',$2::uuid)`, libraryID, ownerID); err != nil {
		t.Fatal(err)
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://cloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud','https://cloud.example.test',$2::uuid,$3,$3) RETURNING connector_account_id::text`, ownerID, originRevisionID, "albums-source-"+suffix).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version) VALUES($1::uuid,'app_password',$2,repeat('n',12)::bytea,repeat('c',17)::bytea,1)`, connectorID, *activeKey); err != nil {
		t.Fatal(err)
	}
	var authority albumSourceAuthority
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text`, connectorID, libraryID).Scan(&authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	authority.BindingID = authority.SourceGrantID
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, authority.SourceGrantID, ownerID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,path,name,modified_at,is_collection,media_type,etag,content_length,seen_scan_id) SELECT $1::uuid,$1::uuid,$2::uuid,$3::uuid,$4,'fileid','/Photos/'||revision.source_filename,revision.source_filename,revision.source_modified_at,false,'image/jpeg','"albums-source-v1"',128,$5::uuid FROM carlina.assets AS asset JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id WHERE asset.asset_id=$6::uuid RETURNING source_object_id::text`, authority.SourceGrantID, connectorID, libraryID, "albums-source-object-"+suffix, scanID, assetID).Scan(&authority.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, authority.SourceObjectID, authority.SourceGrantID, connectorID, libraryID, assetID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT revision_id::text,blob_id::text,inspection_job_id::text FROM carlina.asset_revisions WHERE asset_id=$1::uuid AND library_id=$2::uuid AND revision_id=(SELECT current_revision_id FROM carlina.assets WHERE asset_id=$1::uuid)`, assetID, libraryID).Scan(&revisionID, &blobID, &inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"albums-source-v1"',128,'image/jpeg','cached',$6::uuid,$7::uuid,$8::uuid,(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),clock_timestamp())`, authority.SourceObjectID, assetID, libraryID, ownerID, materializationJobID, blobID, revisionID, inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM carlina.connector_credentials WHERE connector_account_id=$1::uuid`, connectorID)
	})
	return authority
}

func TestStaticAlbumsImmutableAndPublicationGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, assetID, revisionID := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Guarded", IdempotencyKey: "guards-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: status.Album.ID, AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "guards-add"}); err != nil {
		t.Fatal(err)
	}
	var head, previous, memberHead string
	if err = pool.QueryRow(ctx, `SELECT head_album_revision_id::text FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT predecessor_revision_id::text FROM carlina.album_revisions WHERE album_revision_id=$1::uuid`, head).Scan(&previous); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT head_album_member_revision_id::text FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, status.Album.ID, assetID).Scan(&memberHead); err != nil {
		t.Fatal(err)
	}

	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.albums SET created_at=clock_timestamp() WHERE album_id=$1::uuid`, status.Album.ID)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.albums WHERE album_id=$1::uuid`, status.Album.ID)
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_revisions SET name='rewritten' WHERE album_revision_id=$1::uuid`, head)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_revisions WHERE album_revision_id=$1::uuid`, head)
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_member_revisions SET ordinal=99 WHERE album_member_revision_id=$1::uuid`, memberHead)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_member_revisions WHERE album_member_revision_id=$1::uuid`, memberHead)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, status.Album.ID, assetID)
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_library_projection_states SET generation=generation+2 WHERE library_id=$1::uuid`, libraryID)
	expectAlbumSQLFailure(t, ctx, pool, `DELETE FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID)

	// A state head cannot rewind or advance without its adjacent immutable
	// command and the same-transaction projection epoch.
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_states SET generation=2,head_album_revision_id=$2::uuid,name='Guarded',archived=false,next_ordinal=1 WHERE album_id=$1::uuid`, status.Album.ID, previous)
	expectAlbumSQLFailure(t, ctx, pool, `UPDATE carlina.album_member_states SET included=false WHERE album_id=$1::uuid AND asset_id=$2::uuid`, status.Album.ID, assetID)

	// Valid-looking history that is not published through the current head is
	// rejected by deferred publication checks at commit.
	expectAlbumSQLFailure(t, ctx, pool, `INSERT INTO carlina.album_revisions(album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT album_id,library_id,generation+1,'rename',head_album_revision_id,'orphan',archived,next_ordinal, $2::uuid,$3::uuid,'orphan-request','orphan-key',repeat('a',64) FROM carlina.album_states WHERE album_id=$1::uuid`, status.Album.ID, actor.UserID, actor.SessionID)
	expectAlbumSQLFailure(t, ctx, pool, `INSERT INTO carlina.album_member_revisions(album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,$3::uuid,'add',99)`, status.Album.ID, libraryID, assetID)
}

func TestStaticAlbumsReplayAndConcurrencyPostgreSQL(t *testing.T) {
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, _, _ := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	const identical = 8
	results := make(chan struct {
		status Status
		err    error
	}, identical)
	var wait sync.WaitGroup
	for i := 0; i < identical; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			status, applyErr := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Exactly once", IdempotencyKey: "same-concurrent-create"})
			results <- struct {
				status Status
				err    error
			}{status, applyErr}
		}()
	}
	wait.Wait()
	close(results)
	var albumID string
	for result := range results {
		if result.err != nil {
			t.Fatalf("identical create error = %v", result.err)
		}
		if albumID == "" {
			albumID = result.status.Album.ID
		} else if result.status.Album.ID != albumID {
			t.Fatalf("identical create split identities: %s and %s", albumID, result.status.Album.ID)
		}
	}
	var revisions, audits, epochs int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_revisions WHERE album_id=$1::uuid`, albumID).Scan(&revisions); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_id=$1`, albumID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	if revisions != 1 || audits != 1 || epochs != 1 {
		t.Fatalf("identical create effects = revisions %d audits %d epoch %d", revisions, audits, epochs)
	}

	// Distinct commands on one library serialize through the projection epoch,
	// while distinct album identities remain independent histories.
	const distinct = 6
	distinctResults := make(chan error, distinct)
	for i := 0; i < distinct; i++ {
		wait.Add(1)
		name := fmt.Sprintf("parallel-%d", i)
		key := fmt.Sprintf("parallel-key-%d", i)
		go func(name, key string) {
			defer wait.Done()
			_, applyErr := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: name, IdempotencyKey: key})
			distinctResults <- applyErr
		}(name, key)
	}
	wait.Wait()
	close(distinctResults)
	for applyErr := range distinctResults {
		if applyErr != nil {
			t.Fatalf("distinct create = %v", applyErr)
		}
	}
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	if epochs != 1+distinct {
		t.Fatalf("parallel epoch = %d, want %d", epochs, 1+distinct)
	}

	stale, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "CAS target", IdempotencyKey: "cas-create"})
	if err != nil {
		t.Fatal(err)
	}
	casResults := make(chan error, 2)
	wait = sync.WaitGroup{}
	for i := 0; i < 2; i++ {
		wait.Add(1)
		key := fmt.Sprintf("cas-rename-%d", i)
		go func(key string) {
			defer wait.Done()
			_, applyErr := repository.Apply(ctx, actor, Input{AlbumID: stale.Album.ID, ExpectedGeneration: 1, Operation: Rename, Name: key, IdempotencyKey: key})
			casResults <- applyErr
		}(key)
	}
	wait.Wait()
	close(casResults)
	var successes, losers int
	for applyErr := range casResults {
		if applyErr == nil {
			successes++
		} else if errors.Is(applyErr, ErrGeneration) {
			losers++
		} else {
			t.Fatalf("stale CAS error = %v", applyErr)
		}
	}
	if successes != 1 || losers != 1 {
		t.Fatalf("stale CAS results successes=%d losers=%d", successes, losers)
	}

	// Replay remains exact after later commands advance both album and library
	// generations, but a divergent payload under the same key is a conflict.
	replayKey := "replay-after-advance"
	replayInput := Input{AlbumID: stale.Album.ID, ExpectedGeneration: 2, Operation: Archive, IdempotencyKey: replayKey}
	first, err := repository.Apply(ctx, actor, replayInput)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := repository.Apply(ctx, actor, Input{AlbumID: stale.Album.ID, ExpectedGeneration: first.Album.Generation, Operation: Reactivate, IdempotencyKey: "replay-advancing-command"})
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := repository.Apply(ctx, actor, replayInput)
	if err != nil || !replayed.Replayed || replayed.Album.Generation != advanced.Album.Generation {
		t.Fatalf("delayed replay = %+v, %v", replayed, err)
	}
	if _, err = repository.Apply(ctx, actor, Input{AlbumID: stale.Album.ID, ExpectedGeneration: 2, Operation: Rename, Name: "divergent", IdempotencyKey: replayKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay = %v, want ErrReplayConflict", err)
	}
}

func TestStaticAlbumsScalePostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_ALBUMS_SCALE") != "1" {
		t.Skip("CARLINA_ALBUMS_SCALE=1 is required for the 140k acceptance fixture")
	}
	ctx, pool := openAlbumsAcceptance(t)
	actor, libraryID, seedAsset, seedRevision := insertAlbumFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, actor, Input{LibraryID: libraryID, Operation: Create, Name: "Scale album", IdempotencyKey: "scale-create"})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := repository.Apply(ctx, actor, Input{AlbumID: created.Album.ID, AssetID: seedAsset, RevisionID: seedRevision, ExpectedGeneration: 1, Operation: Add, IdempotencyKey: "scale-seed-add"})
	if err != nil {
		t.Fatal(err)
	}
	created = seeded
	var seedMemberHead, seedOrderHead string
	if err = pool.QueryRow(ctx, `SELECT head_album_member_revision_id::text FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, created.Album.ID, seedAsset).Scan(&seedMemberHead); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT head_album_member_order_revision_id::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid`, created.Album.ID, seedAsset).Scan(&seedOrderHead); err != nil {
		t.Fatal(err)
	}
	var blobID string
	if err = pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.blobs WHERE library_id=$1::uuid ORDER BY created_at DESC LIMIT 1`, libraryID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}

	// The fixture uses the same verified managed-local blob and terminal
	// inspection shape for every asset. The current-state tables are loaded
	// with session_replication_role=replica inside this disposable scale
	// database; this is intentionally a synthetic query-plan fixture, not a
	// publication path. Normal/immutable acceptance above exercises the live
	// triggers and the scale gate never claims these rows are append-only
	// history.
	const scaleMembers = 140000
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE album_scale_seed(n bigint PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,job_id uuid NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO album_scale_seed SELECT n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$1::bigint) AS series(n)`, scaleMembers); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) SELECT asset_id,$1::uuid FROM album_scale_seed`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM album_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,$1::uuid,$2::uuid,1,'scale-'||n||'.jpg','image/jpeg',1,repeat('a',64),'ready',1,1,1,1,1,'albums-scale-v1',clock_timestamp(),job_id FROM album_scale_seed`, libraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets AS asset SET current_revision_id=seed.revision_id FROM album_scale_seed AS seed WHERE asset.asset_id=seed.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) SELECT $1::uuid,asset_id,$2::uuid,1,$3::uuid,true,n+1 FROM album_scale_seed`, created.Album.ID, libraryID, seedMemberHead); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) SELECT $1::uuid,asset_id,$2::uuid,n+1,1,$3::uuid,true,(n+1)*1024 FROM album_scale_seed`, created.Album.ID, libraryID, seedOrderHead); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.album_states SET next_ordinal=$2::bigint,updated_at=clock_timestamp() WHERE album_id=$1::uuid`, created.Album.ID, scaleMembers+2); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"assets", "asset_revisions", "album_member_states", "album_member_order_states", "album_states"} {
		if _, err = pool.Exec(ctx, fmt.Sprintf(`ANALYZE carlina.%s`, table)); err != nil {
			t.Fatal(err)
		}
	}

	var memberCount, assetCount int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.album_member_states WHERE album_id=$1::uuid AND included`, created.Album.ID).Scan(&memberCount); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.assets WHERE library_id=$1::uuid AND state='active'`, libraryID).Scan(&assetCount); err != nil {
		t.Fatal(err)
	}
	if memberCount < scaleMembers || assetCount < scaleMembers {
		t.Fatalf("scale fixture counts members=%d assets=%d", memberCount, assetCount)
	}
	page, err := repository.Items(ctx, actor, created.Album.ID, "", 100)
	if err != nil || len(page.Items) != 100 || page.NextCursor == "" {
		t.Fatalf("scale first item page = %d cursor=%q err=%v", len(page.Items), page.NextCursor, err)
	}
	captionPage, err := repository.ItemsWithCaptions(ctx, actor, created.Album.ID, "", 100)
	if err != nil || len(captionPage.Items) != 100 || captionPage.NextCursor == "" || captionPage.Items[0].Caption != nil {
		t.Fatalf("scale caption item page = %d cursor=%q first=%+v err=%v", len(captionPage.Items), captionPage.NextCursor, captionPage.Items, err)
	}
	continuation, err := repository.Items(ctx, actor, created.Album.ID, page.NextCursor, 100)
	if err != nil || len(continuation.Items) != 100 || continuation.Items[0].Ordinal <= page.Items[len(page.Items)-1].Ordinal {
		t.Fatalf("scale continuation = %d first=%+v err=%v", len(continuation.Items), continuation.Items, err)
	}
	memberships, err := repository.AssetMemberships(ctx, actor, page.Items[0].Item.AssetID)
	if err != nil || len(memberships) != 1 || memberships[0].AlbumID != created.Album.ID {
		t.Fatalf("scale reverse memberships = %+v err=%v", memberships, err)
	}

	planQueries := []string{
		`SELECT album_id::text,name,archived,generation,head_album_revision_id::text,next_ordinal,created_at FROM carlina.album_states JOIN carlina.albums USING(album_id,library_id) WHERE album_states.library_id=$1::uuid ORDER BY archived,name,album_id LIMIT 101`,
		`SELECT ordering.asset_id::text,asset.current_revision_id::text,member.ordinal,ordering.rank FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included JOIN carlina.assets asset ON asset.asset_id=member.asset_id AND asset.library_id=member.library_id JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (ordering.rank,ordering.member_ordinal)>($3::numeric,$4::bigint) AND asset.state='active' AND revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache') AND ` + access.CurrentAssetSourceVisibilitySQL + ` ORDER BY ordering.rank,ordering.member_ordinal LIMIT $5`,
		`SELECT ordering.asset_id::text,asset.current_revision_id::text,member.ordinal,ordering.rank,caption_state.caption FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included LEFT JOIN carlina.album_member_caption_states caption_state ON caption_state.album_id=member.album_id AND caption_state.asset_id=member.asset_id AND caption_state.library_id=member.library_id AND caption_state.member_ordinal=member.ordinal JOIN carlina.assets asset ON asset.asset_id=member.asset_id AND asset.library_id=member.library_id JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (ordering.rank,ordering.member_ordinal)>($3::numeric,$4::bigint) AND asset.state='active' AND revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache') AND ` + access.CurrentAssetSourceVisibilitySQL + ` ORDER BY ordering.rank,ordering.member_ordinal LIMIT $5`,
		`SELECT state.album_id::text,state.library_id::text,state.ordinal,album.name,album.archived,album.generation FROM carlina.album_member_states state JOIN carlina.album_states album ON album.album_id=state.album_id AND album.library_id=state.library_id WHERE state.asset_id=$1::uuid AND state.library_id=$2::uuid AND state.included ORDER BY album.archived,album.name,state.album_id`,
	}
	for index, query := range planQueries {
		var plan []byte
		args := []any{libraryID}
		if index == 1 || index == 2 {
			args = []any{created.Album.ID, libraryID, 0, int64(0), 101}
		} else if index == 3 {
			args = []any{page.Items[0].Item.AssetID, libraryID}
		}
		if err = pool.QueryRow(ctx, `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+query, args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		planText := strings.ToLower(string(plan))
		if strings.Contains(planText, "offset") || strings.Contains(planText, "album_member_revisions") || strings.Contains(planText, "album_revisions") {
			t.Fatalf("scale plan %d scanned forbidden history/offset: %s", index, planText)
		}
		if !strings.Contains(planText, "actual loops") || !strings.Contains(planText, "shared hit blocks") {
			t.Fatalf("scale plan %d omitted loop/buffer evidence: %s", index, planText)
		}
		if (index == 1 || index == 2) && !strings.Contains(planText, "album_member_order_states") {
			t.Fatalf("scale item frontier omitted the order-state current frontier: %s", planText)
		}
		if index == 3 && !strings.Contains(planText, "album_member_states_asset_included") {
			t.Fatalf("scale reverse membership did not use asset index: %s", planText)
		}
		var explain []map[string]any
		if err = json.Unmarshal(plan, &explain); err != nil {
			t.Fatal(err)
		}
		root, _ := explain[0]["Plan"].(map[string]any)
		if root == nil {
			root, _ = explain[0]["plan"].(map[string]any)
		}
		nodeType, rows, loops, hits := root["Node Type"], root["Actual Rows"], root["Actual Loops"], root["Shared Hit Blocks"]
		if nodeType == nil {
			nodeType, rows, loops, hits = root["node type"], root["actual rows"], root["actual loops"], root["shared hit blocks"]
		}
		planning, execution := explain[0]["Planning Time"], explain[0]["Execution Time"]
		if planning == nil {
			planning, execution = explain[0]["planning time"], explain[0]["execution time"]
		}
		t.Logf("scale plan %d node=%v rows=%v loops=%v shared_hits=%v planning=%v execution=%v", index, nodeType, rows, loops, hits, planning, execution)
	}
}

func insertAlbumActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, role string) Actor {
	t.Helper()
	var userID, sessionID string
	name := fmt.Sprintf("Albums %s %d", role, time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, name).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,$3,$2::uuid)`, libraryID, userID, role); err != nil {
		t.Fatal(err)
	}
	csrf := fmt.Sprintf("%064x", time.Now().UnixNano())
	token := fmt.Sprintf("album-actor-%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'a'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "albums-" + role}
}

func insertAlbumAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, filename, hashPrefix string) (string, string) {
	t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var storeID, blobID, assetID, revisionID, jobID string
	if err := pool.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "albums-accept/"+suffix+".jpg", strings.Repeat(hashPrefix, 64/len(hashPrefix))).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("f", 64)
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4,'image/jpeg',1,$5,'ready',1,1,1,1,1,'albums-accept-v1',clock_timestamp(),$6::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, filename, sha, jobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}

func expectAlbumSQLFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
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
		t.Fatalf("SQL unexpectedly succeeded: %s", statement)
	}
}
