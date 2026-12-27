//go:build integration

package retention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestRetentionPolicyAndHoldPublicationPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fx := retentionFixture(t, ctx, pool)
	repo, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	policy, err := repo.LibraryPolicy(ctx, fx.actor, fx.libraryID)
	if err != nil || policy.Generation != 0 || !policy.EligibilityEnabled || policy.ManagedEligibilityAfterDays != ManagedEligibilityAfterDays {
		t.Fatalf("default policy=%+v err=%v", policy, err)
	}
	var before int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.trash_library_projection_states WHERE library_id=$1::uuid`, fx.libraryID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	changed, err := repo.SetLibraryPolicy(ctx, fx.actor, PolicyInput{LibraryID: fx.libraryID, ExpectedGeneration: 0, EligibilityEnabled: false, IdempotencyKey: "disable"})
	if err != nil || changed.Generation != 1 || changed.EligibilityEnabled {
		t.Fatalf("set policy=%+v err=%v", changed, err)
	}
	replayed, err := repo.SetLibraryPolicy(ctx, fx.actor, PolicyInput{LibraryID: fx.libraryID, ExpectedGeneration: 0, EligibilityEnabled: false, IdempotencyKey: "disable"})
	if err != nil || !replayed.Replayed || replayed.Generation != 1 {
		t.Fatalf("policy replay=%+v err=%v", replayed, err)
	}
	var after int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.trash_library_projection_states WHERE library_id=$1::uuid`, fx.libraryID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("policy did not advance trash epoch: %d -> %d", before, after)
	}

	if _, err := repo.HoldStatus(ctx, fx.actor, fx.assetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("active asset retention hold status=%v, want opaque not found", err)
	}
	if _, err := repo.ApplyHold(ctx, fx.actor, HoldInput{AssetID: fx.assetID, ExpectedRevisionID: fx.revisionID, ExpectedGeneration: 0, Operation: ApplyHold, IdempotencyKey: "active"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("active asset retention hold apply=%v, want opaque not found", err)
	}
	if err := directActiveHoldPublication(ctx, pool, fx); err == nil || !strings.Contains(err.Error(), "exact current Trash source authority") {
		t.Fatalf("direct active hold publication=%v, want Trash-scope authority rejection", err)
	}
	foreign := retentionFixture(t, ctx, pool)
	if _, err := repo.HoldStatus(ctx, foreign.actor, fx.assetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign asset retention hold status=%v, want opaque not found", err)
	}
	if _, err := repo.ApplyHold(ctx, fx.actor, HoldInput{AssetID: fx.assetID, ExpectedRevisionID: fx.revisionID, ExpectedGeneration: 0, Operation: ReleaseHold, IdempotencyKey: "bad"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("release without closed category=%v", err)
	}

	for _, statement := range []struct{ sql, id string }{
		{`UPDATE carlina.retention_library_policy_states SET generation=generation+1 WHERE library_id=$1::uuid`, fx.libraryID},
		{`UPDATE carlina.asset_retention_hold_states SET held=true WHERE asset_id=$1::uuid`, fx.assetID},
		{`DELETE FROM carlina.retention_library_policy_revisions WHERE library_id=$1::uuid`, fx.libraryID},
	} {
		if _, err := pool.Exec(ctx, statement.sql, statement.id); err == nil {
			t.Fatalf("direct retention DML unexpectedly succeeded: %s", statement.sql)
		}
	}
	if _, err := pool.Exec(ctx, `TRUNCATE carlina.asset_retention_hold_states`); err == nil {
		t.Fatal("retention hold state truncate unexpectedly succeeded")
	} else {
		var postgres *pgconn.PgError
		if !errors.As(err, &postgres) || postgres.Code != "55000" {
			t.Fatalf("retention hold truncate error=%v, want SQLSTATE 55000", err)
		}
	}
}

type retentionTestFixture struct {
	libraryID, assetID, revisionID string
	actor                          Actor
}

// directActiveHoldPublication is intentionally a structurally complete
// same-transaction DML attempt: revision, state, projection event, Trash epoch
// and matching audit all exist. Only the deferred Trash-surface authority
// proof must reject it.
func directActiveHoldPublication(ctx context.Context, pool *pgxpool.Pool, fx retentionTestFixture) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var revisionID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_retention_hold_revisions(asset_id,library_id,observed_revision_id,generation,operation,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,1,'apply',$4::uuid,$5::uuid,'direct-active','direct-active',repeat('d',64)) RETURNING hold_revision_id::text`, fx.assetID, fx.libraryID, fx.revisionID, fx.actor.UserID, fx.actor.SessionID).Scan(&revisionID)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.asset_retention_hold_states SET generation=1,head_hold_revision_id=$2::uuid,held=true WHERE asset_id=$1::uuid AND generation=0`, fx.assetID, revisionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.retention_projection_events(library_id,asset_id,event_kind,hold_revision_id) VALUES($1::uuid,$2::uuid,'hold',$3::uuid)`, fx.libraryID, fx.assetID, revisionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, fx.libraryID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'retention.hold.apply','retention',$4,'success','direct-active','{"generation":1}'::jsonb)`, fx.actor.UserID, fx.actor.SessionID, fx.libraryID, revisionID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func retentionFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) retentionTestFixture {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	catalogRepo, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	storeKey := "retention." + suffix
	var storeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"retention."+suffix, "Retention", storeID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(storeKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepo, store)
	if err != nil {
		t.Fatal(err)
	}
	media, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingested, err := ingestor.Ingest(ctx, catalog.UploadRequest{MaximumBytes: 1 << 20, LibraryID: libraryID, IdempotencyKey: "retention:" + suffix, Filename: "retention.jpg", MediaType: "image/jpeg"}, bytes.NewReader(media))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready',inspection_version='retention-v1',inspected_at=clock_timestamp(),source_width=24,source_height=16,width=24,height=16,orientation=1 WHERE revision_id=$1::uuid`, ingested.RevisionID); err != nil {
		t.Fatal(err)
	}
	var userID, sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'user') RETURNING user_id::text`, "retention."+suffix, "Retention").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	csrfHash := sha256.Sum256([]byte("retention-csrf:" + suffix))
	csrf := hex.EncodeToString(csrfHash[:])
	tokenHash := sha256.Sum256([]byte("retention-token:" + suffix))
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, hex.EncodeToString(tokenHash[:]), csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return retentionTestFixture{libraryID: libraryID, assetID: ingested.AssetID, revisionID: ingested.RevisionID, actor: Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "retention-" + strings.TrimSpace(suffix)}}
}
