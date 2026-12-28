//go:build integration

package managedpurge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type purgeFixture struct {
	library, asset, revision, blob, user string
	actor                                Actor
	store                                storage.ObjectStore
	blobs                                []string
}

func openPurgeAcceptance(t *testing.T) (context.Context, *pgxpool.Pool, *jobs.Repository, *Repository) {
	t.Helper()
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 40, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Each worker call is one bounded item, but the tagged 64-history proof can
	// run on a deliberately constrained disposable database. Keep the fixture
	// lease comfortably above that single-item transaction; expiry paths set an
	// exact past lease explicitly rather than relying on elapsed wall time.
	jr, err := jobs.New(pool, jobs.Options{LeaseDuration: 10 * time.Second, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(pool, jr)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, pool, jr, svc
}

func TestManagedPurgeHistoricalPlanContinuationPostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)
	// A 64-blob immutable history proves the worker's one-marker continuation
	// does not shortcut the frozen whole-plan fence or leave later originals.
	f := newPurgeFixture(t, ctx, pool, 64)
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.previews (preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with, format, quality)
		SELECT gen_random_uuid(), asset.library_id, asset.asset_id, asset.current_revision_id, library.original_store_id, size, 24, 16, 100, repeat('a', 64), 1, 'jpeg', 'balanced'
		FROM carlina.assets AS asset JOIN carlina.libraries AS library USING (library_id), unnest(ARRAY['small', 'medium']) AS size
		WHERE asset.asset_id = $1::uuid`, f.asset); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH search AS (
			INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector)
			SELECT current_revision_id, asset_id, library_id, 'test' FROM carlina.assets WHERE asset_id = $1::uuid
			RETURNING revision_id, library_id
		)
		INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
			cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
		SELECT gen_random_uuid(), revision_id, 0, 0, 1, 1, array_fill(0.5, ARRAY[10]), 0.9, 16, original_store_id, 0, 0, 1, 1, 100, repeat('a', 64)
		FROM search JOIN carlina.libraries USING (library_id)`, f.asset); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH vector AS (INSERT INTO carlina.face_vectors (face_id, model, embedding) SELECT face_id, 'test', '[1]' FROM carlina.faces),
		person AS (INSERT INTO carlina.people (library_id, name) SELECT library_id, 'Anna' FROM carlina.assets WHERE asset_id = $1::uuid RETURNING person_id)
		INSERT INTO carlina.person_faces (face_id, person_id, asset_id) SELECT face_id, person_id, $1::uuid FROM carlina.faces, person`, f.asset); err != nil {
		t.Fatal(err)
	}
	confirm, err := svc.CreateConfirmation(ctx, f.actor, ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0})
	if err != nil {
		t.Fatal(err)
	}
	status, err := svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: confirm.Token, Acknowledgement: "PURGE", IdempotencyKey: "purge-history"})
	if err != nil || status.State != StatePending || status.LifecycleGeneration != 3 {
		t.Fatalf("Apply=%+v %v", status, err)
	}
	for _, blob := range f.blobs {
		var state string
		if err = pool.QueryRow(ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, blob).Scan(&state); err != nil || state != "purge_pending" {
			t.Fatalf("plan blob %s state=%q err=%v", blob, state, err)
		}
	}
	processor, err := NewProcessor(pool, jr, []storage.ObjectStore{f.store})
	if err != nil {
		t.Fatal(err)
	}
	prioritizePurgeJob(t, ctx, pool, f.asset)
	job, found, err := jr.ClaimKind(ctx, "source", JobKind, "purge-history")
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
	}
	for attempt := 0; attempt < 80; attempt++ {
		err = processor.ProcessManagedPurge(ctx, job)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrContinuation) {
			t.Fatal(err)
		}
		job, found, err = jr.ClaimKind(ctx, "source", JobKind, "purge-history")
		if err != nil || !found {
			t.Fatalf("continuation claim=%+v found=%t err=%v", job, found, err)
		}
		if attempt == 79 {
			t.Fatal("64-blob plan did not converge within bounded continuations")
		}
	}
	var assetState string
	var generation int64
	if err = pool.QueryRow(ctx, `SELECT state,lifecycle_generation FROM carlina.assets WHERE asset_id=$1::uuid`, f.asset).Scan(&assetState, &generation); err != nil || assetState != "purged" || generation != 4 {
		t.Fatalf("asset=%q/%d err=%v", assetState, generation, err)
	}
	for _, blob := range f.blobs {
		var state string
		var key string
		if err = pool.QueryRow(ctx, `SELECT state,object_key FROM carlina.blobs WHERE blob_id=$1::uuid`, blob).Scan(&state, &key); err != nil || state != "purged" {
			t.Fatalf("tombstone=%q %v", state, err)
		}
		if _, err = f.store.Stat(ctx, key); !errors.Is(err, storage.ErrObjectNotFound) {
			t.Fatalf("purged store object stat=%v", err)
		}
	}
	var pictures, files int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.previews) + (SELECT count(*) FROM carlina.faces) + (SELECT count(*) FROM carlina.face_searches) +
		(SELECT count(*) FROM carlina.face_vectors) + (SELECT count(*) FROM carlina.people) + (SELECT count(*) FROM carlina.person_faces),
		(SELECT count(*) FROM carlina.preview_files_to_delete)`).Scan(&pictures, &files); err != nil || pictures != 0 || files != 3 {
		t.Fatalf("after the purge %d previews, faces and people are left and %d files are to be deleted, want 0 and 3: %v", pictures, files, err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: confirm.Token, Acknowledgement: "PURGE", IdempotencyKey: "purge-history"}); err != nil {
		t.Fatalf("exact replay=%v", err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: confirm.Token, Acknowledgement: "PURGE", IdempotencyKey: "purge-history-consumed"}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("consumed token=%v", err)
	}
}

func TestManagedPurgeRejectsIncompleteHistoricalPlanPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 3)
	// A historical original that is not available must reject the entire
	// request; it must never be omitted from a seemingly successful plan.
	if _, err := pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, f.blobs[0]); err != nil {
		t.Fatal(err)
	}
	c, err := svc.CreateConfirmation(ctx, f.actor, ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: c.Token, Acknowledgement: "PURGE", IdempotencyKey: "incomplete-history"}); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("incomplete history apply=%v", err)
	}
}

func TestManagedPurgeWorkerRevocationRollsBackBeforeDeletePostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 2)
	c, err := svc.CreateConfirmation(ctx, f.actor, ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: c.Token, Acknowledgement: "PURGE", IdempotencyKey: "revoke-before-marker"}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance_test' WHERE session_id=$1::uuid`, f.actor.SessionID); err != nil {
		t.Fatal(err)
	}
	prioritizePurgeJob(t, ctx, pool, f.asset)
	job, found, err := jr.ClaimKind(ctx, "source", JobKind, "purge-revocation")
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
	}
	processor, err := NewProcessor(pool, jr, []storage.ObjectStore{f.store})
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.ProcessManagedPurge(ctx, job); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.assets WHERE asset_id=$1::uuid`, f.asset).Scan(&state); err != nil || state != "trashed" {
		t.Fatalf("rolled back asset state=%q err=%v", state, err)
	}
	for _, blob := range f.blobs {
		if err = pool.QueryRow(ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, blob).Scan(&state); err != nil || state != "available" {
			t.Fatalf("rolled back blob state=%q err=%v", state, err)
		}
	}
}

func TestManagedPurgeSharedPlanAndConfirmationOpacityPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	shared := newPurgeAssetSharingBlob(t, ctx, pool, f)
	confirmation, err := svc.CreateConfirmation(ctx, f.actor, ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0})
	if err != nil {
		t.Fatalf("shared confirmation=%v", err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: confirmation.Token, Acknowledgement: "PURGE", IdempotencyKey: "shared-plan"}); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("shared plan apply=%v", err)
	}
	_ = shared
	if _, err := svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: "not-a-real-token", Acknowledgement: "PURGE", IdempotencyKey: "opaque-token"}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("opaque token=%v", err)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, f.blob).Scan(&state); err != nil || state != "available" {
		t.Fatalf("shared no-effect blob=%q %v", state, err)
	}
}

func TestManagedPurgePendingBlobRejectsNewRevisionReferencePostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 2)
	c, err := svc.CreateConfirmation(ctx, f.actor, ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, CommandInput{AssetID: f.asset, ConfirmationToken: c.Token, Acknowledgement: "PURGE", IdempotencyKey: "pending-ref"}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET blob_id=$1::uuid WHERE revision_id=$2::uuid`, f.blobs[0], f.revision); err == nil {
		t.Fatal("purge_pending blob accepted a new revision reference")
	}
	var state string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, f.blobs[0]).Scan(&state); err != nil || state != "purge_pending" {
		t.Fatalf("tombstone state=%q err=%v", state, err)
	}
}

func TestManagedPurgeAuthorizationRolesAndRevocationPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)

	t.Run("manager contributor and foreign are denied", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		for _, role := range []string{"manager", "contributor"} {
			actor := addPurgeMember(t, ctx, pool, f.library, role)
			if _, err := svc.CreateConfirmation(ctx, actor, purgeConfirmationInput(f)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("role %s confirmation error=%v, want opaque not-found", role, err)
			}
			if _, err := svc.Status(ctx, actor, f.asset); !errors.Is(err, ErrNotFound) {
				t.Fatalf("role %s status error=%v, want opaque not-found", role, err)
			}
		}
		foreign := addPurgeUser(t, ctx, pool, "foreign")
		if _, err := svc.CreateConfirmation(ctx, foreign, purgeConfirmationInput(f)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign confirmation error=%v, want opaque not-found", err)
		}
	})

	t.Run("revoked session and membership fail closed", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance_test' WHERE session_id=$1::uuid`, f.actor.SessionID); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "revoked-session")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revoked session apply=%v, want opaque not-found", err)
		}

		g := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err = svc.CreateConfirmation(ctx, g.actor, purgeConfirmationInput(g))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, g.library, g.user); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, g.actor, purgeCommandInput(g, confirmation.Token, "revoked-membership")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revoked membership apply=%v, want opaque not-found", err)
		}
	})
}

func TestManagedPurgeConfirmationAndIdempotencyMatrixPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)

	t.Run("unknown expired session-bound and consumed tokens are opaque", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		if _, err := svc.Apply(ctx, f.actor, purgeCommandInput(f, "unknown-confirmation", "unknown-token")); !errors.Is(err, ErrConfirmation) {
			t.Fatalf("unknown token=%v, want ErrConfirmation", err)
		}

		expiredToken := "expired-confirmation-fixture"
		// Confirmation authority is immutable. Seed a second, already-expired
		// structurally valid row only under the integration fixture role rather
		// than rewriting the live confirmation to manufacture expiry.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_confirmations(asset_id,library_id,revision_id,lifecycle_generation,policy_generation,hold_generation,user_id,session_id,token_digest,created_at,expires_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7::uuid,$8::uuid,$9,clock_timestamp()-interval '4 minutes',clock_timestamp()-interval '1 minute')`, f.asset, f.library, f.revision, 2, 0, 0, f.user, f.actor.SessionID, digest(expiredToken)); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, expiredToken, "expired-token")); !errors.Is(err, ErrConfirmation) {
			t.Fatalf("expired token=%v, want ErrConfirmation", err)
		}

		bound, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		otherSession := newPurgeActor(t, ctx, pool, f.user, "second-session")
		if _, err = svc.Apply(ctx, otherSession, purgeCommandInput(f, bound.Token, "foreign-session")); !errors.Is(err, ErrConfirmation) {
			t.Fatalf("foreign session token=%v, want ErrConfirmation", err)
		}

		status, err := svc.Apply(ctx, f.actor, purgeCommandInput(f, bound.Token, "consume-token"))
		if err != nil || status.State != StatePending {
			t.Fatalf("consume token status=%+v err=%v", status, err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, bound.Token, "consumed-token")); !errors.Is(err, ErrConfirmation) {
			t.Fatalf("consumed token=%v, want ErrConfirmation", err)
		}
	})

	t.Run("divergent idempotency replay is rejected", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		key := "divergent-replay"
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, key)); err != nil {
			t.Fatal(err)
		}
		// A replay key is part of the immutable command identity. Reusing it
		// with a different token must not silently return the prior result.
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, "different-token", key)); !errors.Is(err, ErrReplayConflict) {
			t.Fatalf("divergent replay=%v, want ErrReplayConflict", err)
		}
	})
}

func TestManagedPurgeConfirmationSessionCapPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	var wg sync.WaitGroup
	results := make(chan error, maxOutstandingConfirmationsPerSession+18)
	for range maxOutstandingConfirmationsPerSession + 18 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	created := 0
	for err := range results {
		if err == nil {
			created++
			continue
		}
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("cap create error=%v", err)
		}
	}
	if created != maxOutstandingConfirmationsPerSession {
		t.Fatalf("created=%d want cap=%d", created, maxOutstandingConfirmationsPerSession)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.managed_purge_confirmations SET created_at=clock_timestamp()-interval '4 minutes',expires_at=clock_timestamp()-interval '1 minute' WHERE confirmation_id=(SELECT confirmation_id FROM carlina.managed_purge_confirmations WHERE session_id=$1::uuid ORDER BY created_at LIMIT 1)`, f.actor.SessionID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f)); err != nil {
		t.Fatalf("expired confirmation replacement=%v", err)
	}
}

func TestManagedPurgeEligibilityFencesPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)

	t.Run("managed-only policy age hold and source fences", func(t *testing.T) {
		cases := []struct {
			name      string
			mutate    func(*purgeFixture)
			wantApply bool
		}{
			{name: "under thirty days", mutate: func(f *purgeFixture) { setPurgeAge(t, ctx, pool, f.asset, 29) }},
			{name: "not trashed", mutate: func(f *purgeFixture) { setPurgeAssetState(t, ctx, pool, f.asset, "active") }},
			{name: "non-original current blob", mutate: func(f *purgeFixture) { setPurgeBlobPurpose(t, ctx, pool, f.blob, "cache") }},
			{name: "source attachment witness", mutate: func(f *purgeFixture) { setPurgeSourceAttachmentWitness(t, ctx, pool, f.asset) }},
			{name: "policy disabled", mutate: func(f *purgeFixture) { disablePurgePolicy(t, ctx, pool, f) }},
			{name: "administrative hold", mutate: func(f *purgeFixture) { applyPurgeHold(t, ctx, pool, f) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newPurgeFixture(t, ctx, pool, 1)
				tc.mutate(&f)
				confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
				if tc.wantApply {
					if err != nil {
						t.Fatal(err)
					}
					if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "eligibility-"+tc.name)); err != nil {
						t.Fatalf("apply=%v", err)
					}
					return
				}
				if !errors.Is(err, ErrNotEligible) {
					t.Fatalf("confirmation=%v, want ErrNotEligible", err)
				}
			})
		}

		t.Run("read-only local store fails during complete plan freeze", func(t *testing.T) {
			f := newPurgeFixture(t, ctx, pool, 1)
			if _, err := pool.Exec(ctx, `UPDATE carlina.stores s SET state='read_only' FROM carlina.libraries l WHERE l.original_store_id=s.store_id AND l.library_id=$1::uuid`, f.library); err != nil {
				t.Fatal(err)
			}
			confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "readonly-store")); !errors.Is(err, ErrNotEligible) {
				t.Fatalf("read-only store apply=%v, want ErrNotEligible", err)
			}
		})
	})

	t.Run("stale revision lifecycle policy and hold generations fail closed", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		old := purgeConfirmationInput(f)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, old)
		if err != nil {
			t.Fatal(err)
		}
		addPurgeHistoryBlob(t, ctx, pool, &f, 1)
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "stale-revision")); !errors.Is(err, ErrStale) {
			t.Fatalf("stale revision=%v, want ErrStale", err)
		}

		g := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err = svc.CreateConfirmation(ctx, g.actor, purgeConfirmationInput(g))
		if err != nil {
			t.Fatal(err)
		}
		bumpPurgeLifecycleGeneration(t, ctx, pool, g.asset)
		if _, err = svc.Apply(ctx, g.actor, purgeCommandInput(g, confirmation.Token, "stale-lifecycle")); !errors.Is(err, ErrStale) {
			t.Fatalf("stale lifecycle=%v, want ErrStale", err)
		}

		h := newPurgeFixture(t, ctx, pool, 1)
		if _, err = svc.CreateConfirmation(ctx, h.actor, ConfirmationInput{AssetID: h.asset, ExpectedRevisionID: h.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 1, ExpectedHoldGeneration: 0}); !errors.Is(err, ErrStale) {
			t.Fatalf("stale policy generation=%v, want ErrStale", err)
		}
		if _, err = svc.CreateConfirmation(ctx, h.actor, ConfirmationInput{AssetID: h.asset, ExpectedRevisionID: h.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 1}); !errors.Is(err, ErrStale) {
			t.Fatalf("stale hold generation=%v, want ErrStale", err)
		}
	})
}

func TestManagedPurgeWorkerRecoveryMatrixPostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)

	t.Run("generic reaper leaves domain job for domain recovery", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "reaper-before-marker")); err != nil {
			t.Fatal(err)
		}
		prioritizePurgeJob(t, ctx, pool, f.asset)
		job, found, err := jr.ClaimKind(ctx, "source", JobKind, "reaper-before-marker")
		if err != nil || !found {
			t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, job.ID); err != nil {
			t.Fatal(err)
		}
		if count, err := jr.ReapExpiredJobs(ctx); err != nil || count != 0 {
			t.Fatalf("generic reaper count=%d err=%v, want no domain recovery", count, err)
		}
		processor, err := NewProcessor(pool, jr, []storage.ObjectStore{f.store})
		if err != nil {
			t.Fatal(err)
		}
		if count, err := processor.ReapExpiredManagedPurges(ctx, 10); err != nil || count < 1 {
			t.Fatalf("domain reaper count=%d err=%v, want target recovered", count, err)
		}
		assertPurgeAssetAndBlobs(t, ctx, pool, f, "trashed", "available")
		var jobState string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, job.ID).Scan(&jobState); err != nil || jobState != "dead" {
			t.Fatalf("pre-marker recovery job=%q err=%v, want terminal dead", jobState, err)
		}
		var intentState string
		if err := pool.QueryRow(ctx, `SELECT i.state FROM carlina.assets a JOIN carlina.managed_purge_intents i ON i.purge_id=a.lifecycle_purge_id WHERE a.asset_id=$1::uuid`, f.asset).Scan(&intentState); err != nil || intentState != "rolled_back" {
			t.Fatalf("target reaper intent=%q err=%v, want rolled_back", intentState, err)
		}
		var terminalEvents, terminalAudits int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_events e JOIN carlina.assets a ON a.lifecycle_purge_id=e.purge_id WHERE a.asset_id=$1::uuid AND e.transition='rolled_back' AND e.failure_code='lease_recovered'`, f.asset).Scan(&terminalEvents); err != nil || terminalEvents != 1 {
			t.Fatalf("target reaper events=%d err=%v", terminalEvents, err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events a JOIN carlina.assets x ON x.lifecycle_purge_id=a.subject_id::uuid WHERE x.asset_id=$1::uuid AND a.event_type='managed_purge.rolled_back'`, f.asset).Scan(&terminalAudits); err != nil || terminalAudits != 1 {
			t.Fatalf("target reaper audits=%d err=%v", terminalAudits, err)
		}
	})

	t.Run("marker crash absent object retries exactly", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "retry-absent")); err != nil {
			t.Fatal(err)
		}
		prioritizePurgeJob(t, ctx, pool, f.asset)
		job, found, err := jr.ClaimKind(ctx, "source", JobKind, "retry-absent")
		if err != nil || !found {
			t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
		}
		fault := &faultingPurgeStore{ObjectStore: f.store, deleteErr: errors.New("simulated crash after delete"), deleteBeforeError: true}
		processor, err := NewProcessor(pool, jr, []storage.ObjectStore{fault})
		if err != nil {
			t.Fatal(err)
		}
		if err = processor.ProcessManagedPurge(ctx, job); err == nil {
			t.Fatal("simulated crash unexpectedly succeeded")
		}
		if err = processor.ProcessManagedPurge(ctx, job); err != nil {
			t.Fatalf("exact retry after absent-object witness=%v", err)
		}
		// The worker's first pass committed the marker and deleted the object;
		// the retry path has a durable absence witness even though its old lease
		// cannot acknowledge completion.
		var started bool
		if err = pool.QueryRow(ctx, `SELECT delete_started_at IS NOT NULL FROM carlina.managed_purge_plan_items p JOIN carlina.assets a ON a.lifecycle_purge_id=p.purge_id WHERE a.asset_id=$1::uuid`, f.asset).Scan(&started); err != nil || !started {
			t.Fatalf("marker started=%t err=%v", started, err)
		}
	})

	t.Run("present object is ambiguous and missing backend is unavailable", func(t *testing.T) {
		f := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "retry-present")); err != nil {
			t.Fatal(err)
		}
		prioritizePurgeJob(t, ctx, pool, f.asset)
		job, found, err := jr.ClaimKind(ctx, "source", JobKind, "retry-present")
		if err != nil || !found {
			t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
		}
		fault := &faultingPurgeStore{ObjectStore: f.store, deleteErr: errors.New("simulated crash before external delete")}
		processor, err := NewProcessor(pool, jr, []storage.ObjectStore{fault})
		if err != nil {
			t.Fatal(err)
		}
		if err = processor.ProcessManagedPurge(ctx, job); err == nil {
			t.Fatal("simulated store failure unexpectedly succeeded")
		}
		var presentKey string
		if err = pool.QueryRow(ctx, `SELECT object_key FROM carlina.managed_purge_plan_items WHERE purge_id=(SELECT lifecycle_purge_id FROM carlina.assets WHERE asset_id=$1::uuid)`, f.asset).Scan(&presentKey); err != nil {
			t.Fatal(err)
		}
		_, statErr := f.store.Stat(ctx, presentKey)
		if statErr != nil {
			t.Fatalf("present witness stat=%v", statErr)
		}
		if err = processor.ProcessManagedPurge(ctx, job); err != nil {
			t.Fatalf("present object reconciliation=%v", err)
		}
		assertPurgeIntentFailure(t, ctx, pool, f.asset, string(FailureStoreAmbiguous))

		g := newPurgeFixture(t, ctx, pool, 1)
		confirmation, err = svc.CreateConfirmation(ctx, g.actor, purgeConfirmationInput(g))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, g.actor, purgeCommandInput(g, confirmation.Token, "missing-backend")); err != nil {
			t.Fatal(err)
		}
		prioritizePurgeJob(t, ctx, pool, g.asset)
		job, found, err = jr.ClaimKind(ctx, "source", JobKind, "missing-backend")
		if err != nil || !found {
			t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
		}
		processor, err = NewProcessor(pool, jr, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = processor.ProcessManagedPurge(ctx, job); err != nil {
			t.Fatalf("missing backend pre-effect rollback=%v", err)
		}
		assertPurgeIntentFailure(t, ctx, pool, g.asset, string(FailureStoreUnavailable))
		assertPurgeAssetAndBlobs(t, ctx, pool, g, "trashed", "available")
	})
}

func TestManagedPurgeExpiredWorkerAndReaperLockOrderPostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "expired-lock-order")); err != nil {
		t.Fatal(err)
	}
	prioritizePurgeJob(t, ctx, pool, f.asset)
	job, found, err := jr.ClaimKind(ctx, "source", JobKind, "expired-lock-order")
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, job.ID); err != nil {
		t.Fatal(err)
	}
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lockTx.Exec(ctx, `SELECT 1 FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, job.ID); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	processor, err := NewProcessor(pool, jr, []storage.ObjectStore{f.store})
	if err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	workerDone := make(chan error, 1)
	reaperDone := make(chan error, 1)
	go func() { workerDone <- processor.ProcessManagedPurge(context.Background(), job) }()
	go func() { _, e := processor.ReapExpiredManagedPurges(context.Background(), 1); reaperDone <- e }()
	time.Sleep(50 * time.Millisecond)
	if err = lockTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	workerErr, reaperErr := <-workerDone, <-reaperDone
	if isDeadlock(workerErr) || isDeadlock(reaperErr) {
		t.Fatalf("worker/reaper deadlock worker=%v reaper=%v", workerErr, reaperErr)
	}
	assertPurgeAssetAndBlobs(t, ctx, pool, f, "trashed", "available")
}

func TestManagedPurgeReferenceGuardsAndTombstoneHistoryPostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "reference-guards")); err != nil {
		t.Fatal(err)
	}
	prioritizePurgeJob(t, ctx, pool, f.asset)
	job, found, err := jr.ClaimKind(ctx, "source", JobKind, "reference-guards")
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%t err=%v", job, found, err)
	}
	processor, err := NewProcessor(pool, jr, []storage.ObjectStore{f.store})
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.ProcessManagedPurge(ctx, job); err != nil {
		t.Fatal(err)
	}
	assertPurgeAssetAndBlobs(t, ctx, pool, f, "purged", "purged")

	// Catalog identity and audit/event history are tombstoned, not deleted.
	var revisions, ingests, intents, events, audits int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_revisions WHERE asset_id=$1::uuid`, f.asset).Scan(&revisions); err != nil || revisions < 1 {
		t.Fatalf("revision history=%d err=%v", revisions, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_ingests WHERE asset_id=$1::uuid`, f.asset).Scan(&ingests); err != nil || ingests < 1 {
		t.Fatalf("managed ingest history=%d err=%v", ingests, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_intents WHERE asset_id=$1::uuid`, f.asset).Scan(&intents); err != nil || intents != 1 {
		t.Fatalf("intent history=%d err=%v", intents, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_events WHERE asset_id=$1::uuid`, f.asset).Scan(&events); err != nil || events < 2 {
		t.Fatalf("purge events=%d err=%v", events, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE event_type='managed_purge.requested' AND library_id=$1::uuid`, f.library).Scan(&audits); err != nil || audits < 1 {
		t.Fatalf("purge audit=%d err=%v", audits, err)
	}
	if status, err := svc.Status(ctx, f.actor, f.asset); err != nil || status.State != StateCompleted {
		t.Fatalf("completed public status=%+v err=%v", status, err)
	}
	if _, err = svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f)); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("purged confirmation=%v, want ErrNotEligible", err)
	}

	for name, guard := range map[string]struct {
		statement string
		args      []any
	}{
		"asset revision":          {`INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,$3::uuid,99,'forged.jpg','image/jpeg',1,repeat('a',64),'ready')`, []any{f.asset, f.library, f.blob}},
		"managed ingest":          {`INSERT INTO carlina.managed_ingests(idempotency_key,library_id,blob_id,asset_id,revision_id,job_id,source_filename,media_type,byte_length,sha256) VALUES('forged-'||gen_random_uuid()::text,$2::uuid,$3::uuid,$1::uuid,$4::uuid,gen_random_uuid(),'forged.jpg','image/jpeg',1,repeat('a',64))`, []any{f.asset, f.library, f.blob, f.revision}},
		"source cache":            {`SELECT carlina.reject_purged_blob_reference_value($1::uuid,$2::uuid)`, []any{f.blob, f.library}},
		"deep zoom pyramid":       {`INSERT INTO carlina.deep_zoom_pyramids(revision_id,asset_id,library_id,source_blob_id,source_sha256,representation_contract,render_contract,tile_size,tile_overlap,width,height,maximum_scale_factor,tile_count,memory_mib,generation,job_id) VALUES($4::uuid,$1::uuid,$2::uuid,$3::uuid,repeat('a',64),'iiif3-jpeg-v1','libvips-v1',512,0,1,1,1,1,1,1,gen_random_uuid())`, []any{f.asset, f.library, f.blob, f.revision}},
		"deep zoom tile":          {`INSERT INTO carlina.deep_zoom_tiles(pyramid_id,revision_id,asset_id,library_id,scale_factor,tile_x,tile_y,region_x,region_y,region_width,region_height,output_width,output_height,object_key,blob_id) VALUES(gen_random_uuid(),$4::uuid,$1::uuid,$2::uuid,1,0,0,0,0,1,1,1,1,'forged',$3::uuid)`, []any{f.asset, f.library, f.blob, f.revision}},
		"deep zoom eviction blob": {`INSERT INTO carlina.deep_zoom_eviction_blobs(eviction_id,blob_id,library_id,backend_key,object_key) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,'purge.acceptance','forged')`, []any{f.blob, f.library}},
		"deep zoom eviction head": {`INSERT INTO carlina.deep_zoom_evictions(pyramid_id,revision_id,asset_id,library_id,job_id,active_blob_id) VALUES(gen_random_uuid(),$4::uuid,$1::uuid,$2::uuid,gen_random_uuid(),$3::uuid)`, []any{f.asset, f.library, f.blob, f.revision}},
	} {
		t.Run(name, func(t *testing.T) {
			assertPurgeSQLState(t, ctx, pool, guard.statement, "23514", guard.args...)
		})
	}

	assertPurgeSQLState(t, ctx, pool, `UPDATE carlina.managed_purge_plan_items SET object_key='forged' WHERE purge_id=(SELECT lifecycle_purge_id FROM carlina.assets WHERE asset_id=$1::uuid)`, "55000", f.asset)
	assertPurgeSQLState(t, ctx, pool, `DELETE FROM carlina.managed_purge_events WHERE asset_id=$1::uuid`, "55000", f.asset)
	assertPurgeSQLState(t, ctx, pool, `DELETE FROM carlina.managed_purge_intents WHERE asset_id=$1::uuid`, "55000", f.asset)
}

func TestManagedPurgeDirectPublicationAndBlobMarkerNegativesPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)

	// The deferred publication proof rejects an intent with no exact plan,
	// source/job/event/audit tuple, even when all identity FKs are valid.
	assertPurgeSQLState(t, ctx, pool, `INSERT INTO carlina.managed_purge_intents(asset_id,library_id,observed_revision_id,execution_generation,policy_generation,hold_generation,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,3,0,0,$4::uuid,$5::uuid,'forged-publication','forged-publication',repeat('a',64))`, "23514", f.asset, f.library, f.revision, f.user, f.actor.SessionID)

	// A raw blob marker has no domain proof and must not create an orphaned
	// purge_pending state. This assertion intentionally captures SQLSTATE if a
	// migration forgets to seal this direct-write surface.
	assertPurgeSQLState(t, ctx, pool, `UPDATE carlina.blobs SET state='purge_pending' WHERE blob_id=$1::uuid`, "55000", f.blob)

	confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, "direct-marker-completion")); err != nil {
		t.Fatal(err)
	}
	assertPurgeSQLState(t, ctx, pool, `UPDATE carlina.assets SET state='purged',purged_at=clock_timestamp() WHERE asset_id=$1::uuid`, "23514", f.asset)
}

func TestManagedPurgeConcurrentConfirmationAndHoldRacePostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
			results <- err
		}(n)
	}
	wg.Wait()
	close(results)
	created := 0
	for err := range results {
		if err == nil {
			created++
			continue
		}
		if !errors.Is(err, ErrStale) && !errors.Is(err, ErrNotEligible) {
			t.Fatalf("concurrent confirmation error=%v", err)
		}
	}
	if created != 2 {
		t.Fatalf("concurrent confirmations=%d, want both exact read-only confirmations", created)
	}

	// Once an owner hold commits, a confirmation racing with it must fail at
	// the exact hold-generation/eligibility fence rather than enqueueing purge.
	h := newPurgeFixture(t, ctx, pool, 1)
	retentionRepo, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	var holdWG sync.WaitGroup
	holdWG.Add(2)
	holdResults := make(chan error, 2)
	go func() {
		defer holdWG.Done()
		_, e := retentionRepo.ApplyHold(ctx, retention.Actor{UserID: h.actor.UserID, SessionID: h.actor.SessionID, CSRFHash: h.actor.CSRFHash, RequestID: "race-hold"}, retention.HoldInput{AssetID: h.asset, ExpectedRevisionID: h.revision, Operation: retention.ApplyHold, IdempotencyKey: "race-hold"})
		holdResults <- e
	}()
	go func() {
		defer holdWG.Done()
		_, e := svc.CreateConfirmation(ctx, h.actor, purgeConfirmationInput(h))
		holdResults <- e
	}()
	holdWG.Wait()
	close(holdResults)
	for err := range holdResults {
		if err != nil && !errors.Is(err, ErrNotEligible) && !errors.Is(err, ErrStale) && !errors.Is(err, retention.ErrGeneration) && !errors.Is(err, retention.ErrRevision) {
			t.Fatalf("hold race error=%v", err)
		}
	}
	var pending int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_intents WHERE asset_id=$1::uuid`, h.asset).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("hold race published %d purge intents", pending)
	}
}

func newPurgeFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, history int) purgeFixture {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	cr, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	key := "purge.orig." + suffix
	var storeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, key).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibrary(ctx, pool,
		"purge."+suffix, "Purge acceptance", storeID, "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(key, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	ing, err := catalog.NewIngestor(cr, store)
	if err != nil {
		t.Fatal(err)
	}
	media, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	first, err := ing.Ingest(ctx, catalog.UploadRequest{MaximumBytes: 1 << 20, LibraryID: libraryID, IdempotencyKey: "purge:" + suffix, Filename: "first.jpg", MediaType: "image/jpeg"}, bytes.NewReader(media))
	if err != nil {
		t.Fatal(err)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET state='ready',inspection_version='acceptance-v1',inspected_at=clock_timestamp(),source_width=24,source_height=16,width=24,height=16,orientation=1 WHERE revision_id=$1::uuid`, first.RevisionID)
	f := purgeFixture{library: libraryID, asset: first.AssetID, revision: first.RevisionID, blob: first.BlobID, store: store, blobs: []string{first.BlobID}}
	for n := 1; n < history; n++ {
		addPurgeHistoryBlob(t, ctx, pool, &f, n)
	}
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,'Purge Owner','user') RETURNING user_id::text`, `purge.user.`+suffix).Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, f.library, f.user); err != nil {
		t.Fatal(err)
	}
	f.actor = newPurgeActor(t, ctx, pool, f.user, "owner")
	sm, err := sourcemutation.NewRepository(pool, mustJobs(t, pool))
	if err != nil {
		t.Fatal(err)
	}
	person := sourcemutation.Actor{UserID: f.actor.UserID, SessionID: f.actor.SessionID, RequestID: "purge-trash"}
	if err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		return sm.Begin(ctx, tx, person, f.asset, sourcemutation.Trash)
	}); err != nil {
		t.Fatal(err)
	}
	j, ok, err := mustJobs(t, pool).ClaimKind(ctx, "source", "source.mutation", "purge-trash")
	if err != nil || !ok {
		t.Fatalf("claim trash %v %t", err, ok)
	}
	if err = sm.ProcessSourceMutation(ctx, j); err != nil {
		t.Fatal(err)
	}
	agePurgeAsset(t, ctx, pool, f.asset)
	return f
}

func prioritizePurgeJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string) {
	t.Helper()
	// The package acceptance database is intentionally shared by test cases.
	// Prefer this fixture's opaque job so unrelated failed test work cannot be
	// claimed by a generic source worker first.
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=-32768 WHERE queue='source' AND kind='source.purge' AND state='queued'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs j SET priority=32767,available_at=clock_timestamp()-interval '1 second' FROM carlina.assets a WHERE a.asset_id=$1::uuid AND j.idempotency_key='source.purge.'||a.lifecycle_purge_id::text`, asset); err != nil {
		t.Fatal(err)
	}
}

func mustJobs(t *testing.T, pool *pgxpool.Pool) *jobs.Repository {
	t.Helper()
	r, err := jobs.New(pool, jobs.Options{LeaseDuration: 2 * time.Second, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func newPurgeActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, user, label string) Actor {
	t.Helper()
	sum := sha256.Sum256([]byte("purge:" + label + strconv.FormatInt(time.Now().UnixNano(), 36)))
	csrf := hex.EncodeToString(sum[:])
	var sid string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, user, hex.EncodeToString(sum[:]), csrf).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: user, SessionID: sid, CSRFHash: csrf, RequestID: "purge-" + label}
}
func agePurgeAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string) {
	t.Helper()
	setPurgeAge(t, ctx, pool, asset, 31)
}
func addPurgeHistoryBlob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *purgeFixture, n int) {
	t.Helper()
	content := []byte(fmt.Sprintf("purge-history-%d-%s", n, time.Now().String()))
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	key, err := storage.OriginalObjectKey(f.library, sha)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := f.store.Stage(ctx, bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.Commit(ctx, stage, key); err != nil {
		t.Fatal(err)
	}
	var storeID, blob, rev, job string
	if err = pool.QueryRow(ctx, `SELECT l.original_store_id::text,gen_random_uuid()::text,gen_random_uuid()::text,gen_random_uuid()::text FROM carlina.libraries l WHERE l.library_id=$1::uuid`, f.library).Scan(&storeID, &blob, &rev, &job); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) VALUES($1::uuid,'media','media.inspect','succeeded','{}',clock_timestamp())`, job); err != nil {
		t.Fatal(err)
	}
	testsupport.Exec(t, pool, `INSERT INTO carlina.blobs(blob_id,library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,$3::uuid,'original',$4,$5,$6,'image/jpeg')`, blob, f.library, storeID, key, sha, len(content))
	testsupport.Exec(t, pool, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT $1::uuid,asset_id,library_id,$2::uuid,revision_number+1,$3,'image/jpeg',$4,$5,'ready',24,16,24,16,1,'acceptance-v1',clock_timestamp(),$6::uuid FROM carlina.asset_revisions WHERE revision_id=$7::uuid`, rev, blob, fmt.Sprintf("history-%d.jpg", n), len(content), sha, job, f.revision)
	testsupport.Exec(t, pool, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.asset, rev)
	f.revision = rev
	f.blob = blob
	f.blobs = append(f.blobs, blob)
}
func newPurgeAssetSharingBlob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f purgeFixture) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var asset, revision, job string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&asset, &revision, &job); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) VALUES($1::uuid,'media','media.inspect','succeeded','{}',clock_timestamp())`, job); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) VALUES($1::uuid,$2::uuid)`, asset, f.library); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT $1::uuid,$2::uuid,library_id,blob_id,1,'shared.jpg',media_type,byte_length,sha256,'ready',24,16,24,16,1,'acceptance-v1',clock_timestamp(),$3::uuid FROM carlina.asset_revisions WHERE revision_id=$4::uuid`, revision, asset, job, f.revision); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset, revision); err != nil {
		t.Fatal(err)
	}
	testsupport.Relist(t, tx, asset)
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return asset
}

func purgeConfirmationInput(f purgeFixture) ConfirmationInput {
	return ConfirmationInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedLifecycleGeneration: 2, ExpectedPolicyGeneration: 0, ExpectedHoldGeneration: 0}
}

func purgeCommandInput(f purgeFixture, token, key string) CommandInput {
	return CommandInput{AssetID: f.asset, ConfirmationToken: token, Acknowledgement: "PURGE", IdempotencyKey: key}
}

func addPurgeUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) Actor {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var user string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'user') RETURNING user_id::text`, "purge."+label+"."+suffix, "Purge "+label).Scan(&user); err != nil {
		t.Fatal(err)
	}
	return newPurgeActor(t, ctx, pool, user, label+"-actor")
}

func addPurgeMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, library, role string) Actor {
	t.Helper()
	actor := addPurgeUser(t, ctx, pool, role)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,$3,'active','exact',1,$2::uuid)`, library, actor.UserID, role); err != nil {
		t.Fatal(err)
	}
	return actor
}

func setPurgeAge(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string, days int) {
	t.Helper()
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE carlina.assets SET trashed_at = now() - $2::int * interval '1 day' WHERE asset_id = $1::uuid`, asset, days)
		return err
	})
}

func setPurgeAssetState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset, state string) {
	t.Helper()
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE carlina.assets SET state = $2, trashed_at = CASE WHEN $2 = 'trashed' THEN now() - interval '31 days' END
			WHERE asset_id = $1::uuid`, asset, state)
		return err
	})
}

func setPurgeBlobPurpose(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blob, purpose string) {
	t.Helper()
	testsupport.Exec(t, pool, `UPDATE carlina.blobs SET purpose=$2 WHERE blob_id=$1::uuid`, blob, purpose)
}

func setPurgeSourceAttachmentWitness(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET source_attachment_generation=1 WHERE asset_id=$1::uuid`, asset); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func bumpPurgeLifecycleGeneration(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET lifecycle_generation=lifecycle_generation+1 WHERE asset_id=$1::uuid`, asset); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func disablePurgePolicy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *purgeFixture) {
	t.Helper()
	repo, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := retention.Actor{UserID: f.actor.UserID, SessionID: f.actor.SessionID, CSRFHash: f.actor.CSRFHash, RequestID: "disable-purge-policy"}
	if _, err = repo.SetLibraryPolicy(ctx, actor, retention.PolicyInput{LibraryID: f.library, ExpectedGeneration: 0, EligibilityEnabled: false, IdempotencyKey: "disable-purge-policy"}); err != nil {
		t.Fatal(err)
	}
}

func applyPurgeHold(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *purgeFixture) {
	t.Helper()
	repo, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := retention.Actor{UserID: f.actor.UserID, SessionID: f.actor.SessionID, CSRFHash: f.actor.CSRFHash, RequestID: "apply-purge-hold"}
	if _, err = repo.ApplyHold(ctx, actor, retention.HoldInput{AssetID: f.asset, ExpectedRevisionID: f.revision, ExpectedGeneration: 0, Operation: retention.ApplyHold, IdempotencyKey: "apply-purge-hold"}); err != nil {
		t.Fatal(err)
	}
}

func assertPurgeAssetAndBlobs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f purgeFixture, assetState, blobState string) {
	t.Helper()
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.assets WHERE asset_id=$1::uuid`, f.asset).Scan(&state); err != nil || state != assetState {
		t.Fatalf("asset state=%q err=%v, want %q", state, err, assetState)
	}
	for _, blob := range f.blobs {
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, blob).Scan(&state); err != nil || state != blobState {
			t.Fatalf("blob %s state=%q err=%v, want %q", blob, state, err, blobState)
		}
	}
}

func assertPurgeIntentFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset, want string) {
	t.Helper()
	var got string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(i.failure_code,'') FROM carlina.managed_purge_intents i JOIN carlina.assets a ON a.lifecycle_purge_id=i.purge_id WHERE a.asset_id=$1::uuid`, asset).Scan(&got); err != nil || got != want {
		t.Fatalf("purge failure=%q err=%v, want %q", got, err, want)
	}
}

func assertPurgeSQLState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, expected string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, query, args...)
	if err == nil {
		err = tx.Commit(ctx)
	} else {
		_ = tx.Rollback(ctx)
	}
	if err == nil {
		t.Fatalf("query succeeded, want SQLSTATE %s", expected)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("query error=%v, want PostgreSQL SQLSTATE %s", err, expected)
	}
	if pgErr.Code != expected {
		t.Fatalf("query SQLSTATE=%s message=%q, want %s", pgErr.Code, pgErr.Message, expected)
	}
}

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func (f *faultingPurgeStore) Delete(ctx context.Context, key string) error {
	if f.deleteBeforeError {
		_ = f.ObjectStore.Delete(ctx, key)
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.ObjectStore.Delete(ctx, key)
}

type faultingPurgeStore struct {
	storage.ObjectStore
	deleteErr         error
	deleteBeforeError bool
}

// A purge that did not happen leaves a photo in the trash like any other: somebody
// can take it out, or delete it for good after all.
func TestAPhotoIsStillInTheTrashAfterARollbackPostgreSQL(t *testing.T) {
	ctx, pool, jr, svc := openPurgeAcceptance(t)
	purge := func(f purgeFixture, generation int64, stores ...storage.ObjectStore) (state string) {
		t.Helper()
		input := purgeConfirmationInput(f)
		input.ExpectedLifecycleGeneration = generation
		confirmation, err := svc.CreateConfirmation(ctx, f.actor, input)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Apply(ctx, f.actor, purgeCommandInput(f, confirmation.Token, fmt.Sprintf("purge-%d", generation))); err != nil {
			t.Fatal(err)
		}
		prioritizePurgeJob(t, ctx, pool, f.asset)
		processor, err := NewProcessor(pool, jr, stores)
		if err != nil {
			t.Fatal(err)
		}
		job, found, err := jr.ClaimKind(ctx, "source", JobKind, "purge-again")
		if err != nil || !found {
			t.Fatalf("claim = %t, %v", found, err)
		}
		if err = processor.ProcessManagedPurge(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err = pool.QueryRow(ctx, `SELECT state FROM carlina.assets WHERE asset_id = $1::uuid`, f.asset).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}

	again, restored := newPurgeFixture(t, ctx, pool, 1), newPurgeFixture(t, ctx, pool, 1)
	for _, f := range []purgeFixture{again, restored} {
		// This worker does not know the store.
		if state := purge(f, 2); state != "trashed" {
			t.Fatalf("after the first attempt the photo is %s", state)
		}
	}
	if state := purge(again, 4, again.store); state != "purged" {
		t.Errorf("after the second attempt the photo is %s", state)
	}

	moves, err := sourcemutation.NewRepository(pool, jr)
	if err != nil {
		t.Fatal(err)
	}
	person := sourcemutation.Actor{UserID: restored.actor.UserID, SessionID: restored.actor.SessionID, RequestID: "restore"}
	if err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		return moves.Begin(ctx, tx, person, restored.asset, sourcemutation.Restore)
	}); err != nil {
		t.Fatal(err)
	}
	job, found, err := jr.ClaimKind(ctx, "source", "source.mutation", "restore")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	if err := moves.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatal(err)
	}
	assertPurgeAssetAndBlobs(t, ctx, pool, restored, "active", "available")
}
