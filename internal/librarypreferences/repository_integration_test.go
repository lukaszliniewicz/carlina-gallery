//go:build integration

package librarypreferences

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This deliberately exercises the real shared visibility fragment: a managed
// asset is enough to prove the core command route without borrowing private
// preference tables or asserting catalog/UI policy.
func TestLibraryPreferenceLifecycleAndViewerFencePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fx := insertFixture(t, ctx, pool)
	repo, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repo.PreferenceStatus(ctx, fx.viewer, fx.asset)
	if err != nil || status.Editable || status.Generation != 0 {
		t.Fatalf("viewer status = %+v, %v", status, err)
	}
	rating := 4
	_, err = repo.ApplyPreference(ctx, fx.viewer, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "viewer"})
	if err != ErrAccessDenied {
		t.Fatalf("viewer ApplyPreference() = %v, want access denied", err)
	}
	input := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "set"}
	status, err = repo.ApplyPreference(ctx, fx.contributor, input)
	if err != nil || status.Generation != 1 || !status.Favorite || status.Rating == nil || *status.Rating != 4 || !status.Editable {
		t.Fatalf("set = %+v, %v", status, err)
	}
	replay, err := repo.ApplyPreference(ctx, fx.contributor, input)
	if err != nil || !replay.Replayed || replay.PreferenceRevisionID != status.PreferenceRevisionID {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	clear := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 1, Operation: Clear, IdempotencyKey: "clear"}
	status, err = repo.ApplyPreference(ctx, fx.contributor, clear)
	if err != nil || status.Generation != 2 || status.Favorite || status.Rating != nil {
		t.Fatalf("clear = %+v, %v", status, err)
	}
	restore := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 2, Operation: Restore, RestorePreferenceRevisionID: replay.PreferenceRevisionID, IdempotencyKey: "restore"}
	status, err = repo.ApplyPreference(ctx, fx.contributor, restore)
	if err != nil || status.Generation != 3 || !status.Favorite || status.Rating == nil || *status.Rating != 4 || len(status.History) != 3 {
		t.Fatalf("restore = %+v, %v", status, err)
	}
	assertEightDistinctAssetWriters(t, ctx, pool, repo, fx)
	assertDirectPublicationAndImmutabilityFences(t, ctx, pool, fx, status)
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fx.contributor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.ApplyPreference(ctx, fx.contributor, restore); err != ErrNotFound {
		t.Fatalf("revoked replay = %v, want opaque not found", err)
	}
	setLibraryPreferenceTestAssetState(t, ctx, pool, fx.asset, "trashed")
	if _, err = repo.PreferenceStatus(ctx, fx.viewer, fx.asset); err != ErrNotFound {
		t.Fatalf("hidden status = %v, want not found", err)
	}
}

func TestLibraryPreferenceDirectPublicationMatrixPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 3
	seed, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "seed"})
	if err != nil {
		t.Fatal(err)
	}
	// An orphan successor cannot be append-only history without its guarded head.
	expectRevisionConstraint(t, ctx, p, fx, seed, fx.contributor, "set", true, &rating, "", "orphan", "library_asset_preference_revisions_valid")
	// A restore is a byte-for-byte preference snapshot, not a convenient branch.
	expectRevisionConstraint(t, ctx, p, fx, seed, fx.contributor, "restore", false, nil, seed.PreferenceRevisionID, "false-restore", "library_asset_preference_revisions_valid")
	// The observed revision must be the current one even for direct SQL.
	newRevision := replaceFixtureRevision(t, ctx, p, fx)
	old := fx.revision
	fx.revision = newRevision
	expectRevisionConstraint(t, ctx, p, fx, seed, fx.contributor, "set", true, &rating, "", "stale-observed", "library_asset_preference_revisions_valid", old)
	// Direct provenance must retain a live contributor, not merely a valid FK.
	viewer := fx.viewer
	expectRevisionConstraint(t, ctx, p, fx, seed, viewer, "set", true, &rating, "", "viewer", "library_asset_preference_revisions_publication_authority")
	nonmember := insertDetachedActor(t, ctx, p, "detached")
	expectRevisionConstraint(t, ctx, p, fx, seed, nonmember, "set", true, &rating, "", "nonmember", "library_asset_preference_revisions_publication_authority")
	if _, err = p.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fx.contributor.SessionID); err != nil {
		t.Fatal(err)
	}
	expectRevisionConstraint(t, ctx, p, fx, seed, fx.contributor, "set", true, &rating, "", "revoked", "library_asset_preference_revisions_publication_authority")
}

func TestLibraryPreferenceDirectEpochAndAuditFencesPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		name         string
		advanceEpoch bool
		staleAudit   bool
		constraint   string
	}{{"no epoch", false, false, "library_asset_preference_states_epoch_link"}, {"stale audit", true, true, "library_asset_preference_revisions_publication_authority"}} {
		t.Run(tc.name, func(t *testing.T) {
			fx := insertFixture(t, ctx, p)
			repo, _ := NewRepository(p)
			rating := 2
			seed, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "seed"})
			if err != nil {
				t.Fatal(err)
			}
			var epoch int64
			if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
				t.Fatal(err)
			}
			auditEpoch := epoch
			if tc.advanceEpoch {
				auditEpoch++
			}
			if tc.staleAudit {
				insertDirectAudit(t, ctx, p, fx, seed.Generation+1, auditEpoch, "stale-audit")
			}
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if !tc.staleAudit {
				insertDirectAuditTx(t, ctx, tx, fx, seed.Generation+1, auditEpoch, "same-audit")
			}
			id := insertDirectRevision(t, ctx, tx, fx, seed, fx.contributor, "direct-"+tc.name)
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$2,head_library_asset_preference_revision_id=$3::uuid,favorite=true,rating=2 WHERE asset_id=$1::uuid`, fx.asset, seed.Generation+1, id); err != nil {
				t.Fatal(err)
			}
			if tc.advanceEpoch {
				if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2 WHERE library_id=$1::uuid`, fx.library, epoch+1); err != nil {
					t.Fatal(err)
				}
			}
			_, err = tx.Exec(ctx, `SET CONSTRAINTS carlina.`+tc.constraint+` IMMEDIATE`)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23514" {
				t.Fatalf("%s = %v, want 23514", tc.name, err)
			}
		})
	}
}

func TestLibraryPreferenceDelayedReplayRevalidatesAuthorityPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Each subcase begins with an already committed command. The command must
	// not be replayable after the current authority or reviewed revision moves.
	for _, kind := range []string{"session", "membership", "revision", "asset"} {
		t.Run(kind, func(t *testing.T) {
			fx := insertFixture(t, ctx, p)
			repo, _ := NewRepository(p)
			rating := 5
			in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "delayed"}
			if _, err := repo.ApplyPreference(ctx, fx.contributor, in); err != nil {
				t.Fatal(err)
			}
			divergent := in
			other := 4
			divergent.Rating = &other
			switch kind {
			case "session":
				_, err = p.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fx.contributor.SessionID)
			case "membership":
				_, err = p.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fx.library, fx.contributor.UserID)
			case "revision":
				_ = replaceFixtureRevision(t, ctx, p, fx)
				err = nil
			case "asset":
				setLibraryPreferenceTestAssetState(t, ctx, p, fx.asset, "trashed")
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			want := ErrNotFound
			if kind == "revision" {
				want = ErrRevision
			}
			if _, err = repo.ApplyPreference(ctx, fx.contributor, in); err != want {
				t.Fatalf("exact delayed replay = %v, want %v", err, want)
			}
			if _, err = repo.ApplyPreference(ctx, fx.contributor, divergent); err != want {
				t.Fatalf("divergent delayed replay = %v, want %v", err, want)
			}
		})
	}
}

// setLibraryPreferenceTestAssetState creates a pre-existing hidden fixture for
// authority tests. It is intentionally not a source-mutation lifecycle test:
// schema 43 requires real append-only intent/event/audit provenance for every
// production transition. A local replication-role override keeps this legacy
// fixture explicit, transaction-local, and coherent (generation zero with the
// matching trashed_at shape) without weakening production guards.
func setLibraryPreferenceTestAssetState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, state string) {
	t.Helper()
	if state != "active" && state != "trashed" {
		t.Fatalf("invalid library preference fixture state %q", state)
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

func TestLibraryPreferenceSerializationRecoveryRevalidatesLiveAuthorityPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 20, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, kind := range []string{"session", "membership", "revision", "source"} {
		t.Run(kind, func(t *testing.T) {
			fx := insertFixture(t, ctx, p)
			repo, _ := NewRepository(p)
			if kind == "source" {
				_ = attachFixtureSourceAuthority(t, ctx, p, fx)
			}
			rating := 3
			in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "recover"}
			first, err := repo.ApplyPreference(ctx, fx.contributor, in)
			if err != nil {
				t.Fatal(err)
			}
			serial := &pgconn.PgError{Code: "40001"}
			if replay, err := repo.resolve(ctx, fx.contributor, in, preferenceDigest(in), serial); err != nil || !replay.Replayed {
				t.Fatalf("live recovery replay=%+v err=%v", replay, err)
			}
			divergent := in
			other := 4
			divergent.Rating = &other
			if _, err := repo.resolve(ctx, fx.contributor, divergent, preferenceDigest(divergent), serial); err != ErrReplayConflict {
				t.Fatalf("live recovery divergent=%v", err)
			}
			want := ErrNotFound
			switch kind {
			case "session":
				_, err = p.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fx.contributor.SessionID)
			case "membership":
				_, err = p.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fx.library, fx.contributor.UserID)
			case "revision":
				_ = replaceFixtureRevision(t, ctx, p, fx)
				want = ErrRevision
			case "source":
				var grant string
				if err = p.QueryRow(ctx, `SELECT source_grant_id::text FROM carlina.source_assets WHERE asset_id=$1::uuid`, fx.asset).Scan(&grant); err == nil {
					_, err = p.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, grant)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range []PreferenceInput{in, divergent} {
				if _, err := repo.resolve(ctx, fx.contributor, candidate, preferenceDigest(candidate), serial); err != want {
					t.Fatalf("%s recovery=%v want %v", kind, err, want)
				}
			}
			var generation, epoch, audits int64
			if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
				t.Fatal(err)
			}
			if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
				t.Fatal(err)
			}
			if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if generation != first.Generation || epoch != 1 || audits != 1 {
				t.Fatalf("%s recovery changed facts %d/%d/%d", kind, generation, epoch, audits)
			}
		})
	}
}

func TestLibraryPreferenceSerializationRecoveryConcurrentReplayPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 32, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 2
	in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "recover-concurrent"}
	first, err := repo.ApplyPreference(ctx, fx.contributor, in)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			replay, err := repo.resolve(ctx, fx.contributor, in, preferenceDigest(in), &pgconn.PgError{Code: "40001"})
			if err == nil && !replay.Replayed {
				err = errors.New("missing replay marker")
			}
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	var generation, epoch, audits, history int64
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.library_asset_preference_revisions WHERE asset_id=$1::uuid`, fx.asset).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if generation != first.Generation || epoch != 1 || audits != 1 || history != 1 {
		t.Fatalf("concurrent recovery facts generation=%d epoch=%d audit=%d history=%d", generation, epoch, audits, history)
	}
}

func TestLibraryPreferenceSerializationRecoveryMembershipRevokeWinsWhileBlockedPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 20, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 3
	in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "blocked-recovery"}
	first, err := repo.ApplyPreference(ctx, fx.contributor, in)
	if err != nil {
		t.Fatal(err)
	}
	revoker, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revoker.Rollback(ctx)
	if _, err = revoker.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fx.library, fx.contributor.UserID); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := repo.resolve(ctx, fx.contributor, in, preferenceDigest(in), &pgconn.PgError{Code: "40001"})
		result <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	blocked := false
	for time.Now().Before(deadline) {
		var waiting int
		if err = p.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%library_memberships%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			blocked = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("serialization recovery did not block on the uncommitted membership authority lock")
	}
	if err = revoker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-result
	if err != ErrNotFound {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			t.Fatalf("recovery leaked raw PostgreSQL error %s", pg.Code)
		}
		t.Fatalf("blocked recovery = %v, want not found", err)
	}
	var generation, epoch, audits int64
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if generation != first.Generation || epoch != 1 || audits != 1 {
		t.Fatalf("revoke-wins recovery advanced facts generation=%d epoch=%d audits=%d", generation, epoch, audits)
	}
}

func TestLibraryPreferenceConcurrentPublicApplyIdenticalKeyPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 32, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 5
	in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "public-concurrent"}
	// Both callers must wait at the managed-local binding/asset fence, rather
	// than relying on a lucky scheduler race.
	blocker, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck
	if _, err = blocker.Exec(ctx, `SELECT asset_id FROM carlina.assets WHERE asset_id=$1::uuid FOR UPDATE`, fx.asset); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		s   PreferenceStatus
		err error
	}
	out := make(chan outcome, 2)
	for range 2 {
		go func() { s, err := repo.ApplyPreference(ctx, fx.contributor, in); out <- outcome{s, err} }()
	}
	deadline := time.Now().Add(3 * time.Second)
	blocked := false
	for time.Now().Before(deadline) {
		var waiters int
		if err = p.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM carlina.assets AS asset%'`).Scan(&waiters); err != nil {
			t.Fatal(err)
		}
		if waiters >= 2 {
			blocked = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("both public ApplyPreference calls did not block at the canonical managed-local asset fence")
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	results := []outcome{<-out, <-out}
	replayed := 0
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("public concurrent ApplyPreference = %v", r.err)
		}
		if r.s.Replayed {
			replayed++
		}
	}
	if replayed != 1 {
		t.Fatalf("public concurrent replayed=%d, want one", replayed)
	}
	var generation, epoch, audits, history int64
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.library_asset_preference_revisions WHERE asset_id=$1::uuid`, fx.asset).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || epoch != 1 || audits != 1 || history != 1 {
		t.Fatalf("public concurrent facts generation=%d epoch=%d audits=%d history=%d", generation, epoch, audits, history)
	}
}

func TestLibraryPreferenceSourceBackedReplayFencePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 4
	in := PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "source-replay"}
	first, err := repo.ApplyPreference(ctx, fx.contributor, in)
	if err != nil {
		t.Fatal(err)
	}
	source := attachFixtureSourceAuthority(t, ctx, p, fx)
	if replay, err := repo.ApplyPreference(ctx, fx.contributor, in); err != nil || !replay.Replayed {
		t.Fatalf("live source replay = %+v, %v", replay, err)
	}
	divergent := in
	other := 5
	divergent.Rating = &other
	if _, err := repo.ApplyPreference(ctx, fx.contributor, divergent); err != ErrReplayConflict {
		t.Fatalf("live source divergent replay = %v, want conflict", err)
	}
	if _, err = p.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, source.grant); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []PreferenceInput{in, divergent} {
		if _, err := repo.ApplyPreference(ctx, fx.contributor, candidate); err != ErrNotFound {
			t.Fatalf("revoked source replay = %v, want opaque not found", err)
		}
	}
	var generation, epoch, audits int64
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if generation != first.Generation || epoch != 1 || audits != 1 {
		t.Fatalf("revoked source mutated facts generation=%d epoch=%d audits=%d", generation, epoch, audits)
	}
}

func TestLibraryPreferenceRepeatableReadRevisionReplacementFencePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	repo, _ := NewRepository(p)
	rating := 1
	seed, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "rr-seed"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var generation, epoch int64
	var head string
	if err = tx.QueryRow(ctx, `SELECT generation,head_library_asset_preference_revision_id::text FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation, &head); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if generation != seed.Generation || head != seed.PreferenceRevisionID {
		t.Fatal("unexpected RR seed snapshot")
	}
	id := insertDirectRevision(t, ctx, tx, fx, seed, fx.contributor, "rr-stale")
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$2,head_library_asset_preference_revision_id=$3::uuid,favorite=true,rating=2 WHERE asset_id=$1::uuid`, fx.asset, generation+1, id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2 WHERE library_id=$1::uuid`, fx.library, epoch+1); err != nil {
		t.Fatal(err)
	}
	insertDirectAuditTx(t, ctx, tx, fx, generation+1, epoch+1, "rr-stale")
	replacement := replaceFixtureRevision(t, ctx, p, fx)
	err = tx.Commit(ctx)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || (pg.Code != "40001" && pg.Code != "23514") {
		t.Fatalf("stale RR revision commit = %v, want 40001/23514", err)
	}
	var afterGeneration, afterEpoch, audits int64
	var current string
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&afterGeneration); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&afterEpoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id=$1::uuid`, fx.asset).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if afterGeneration != generation || afterEpoch != epoch || current != replacement || audits != 1 {
		t.Fatalf("RR stale publication survived gen=%d epoch=%d current=%q audits=%d", afterGeneration, afterEpoch, current, audits)
	}
}

func TestLibraryPreferenceRepeatableReadSourceRevocationFencePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fx := insertFixture(t, ctx, p)
	source := attachFixtureSourceAuthority(t, ctx, p, fx)
	repo, _ := NewRepository(p)
	rating := 1
	seed, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "rr-source-seed"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var generation, epoch int64
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	id := insertDirectRevision(t, ctx, tx, fx, seed, fx.contributor, "rr-source-stale")
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$2,head_library_asset_preference_revision_id=$3::uuid,favorite=true,rating=2 WHERE asset_id=$1::uuid`, fx.asset, generation+1, id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2 WHERE library_id=$1::uuid`, fx.library, epoch+1); err != nil {
		t.Fatal(err)
	}
	insertDirectAuditTx(t, ctx, tx, fx, generation+1, epoch+1, "rr-source-stale")
	if _, err = p.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, source.grant); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || (pg.Code != "40001" && pg.Code != "23514") {
		t.Fatalf("stale RR source commit = %v, want 40001/23514", err)
	}
	var afterGeneration, afterEpoch, audits int64
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&afterGeneration); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&afterEpoch); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if afterGeneration != generation || afterEpoch != epoch || audits != 1 {
		t.Fatalf("RR source stale publication survived gen=%d epoch=%d audits=%d", afterGeneration, afterEpoch, audits)
	}
}

func TestLibraryPreferenceRepeatableReadActorAuthorityFencePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, kind := range []string{"session", "membership"} {
		t.Run(kind, func(t *testing.T) {
			fx := insertFixture(t, ctx, p)
			repo, _ := NewRepository(p)
			rating := 1
			seed, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: fx.asset, ExpectedRevisionID: fx.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "rr-actor-seed"})
			if err != nil {
				t.Fatal(err)
			}
			tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			var generation, epoch int64
			if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&generation); err != nil {
				t.Fatal(err)
			}
			if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
				t.Fatal(err)
			}
			id := insertDirectRevision(t, ctx, tx, fx, seed, fx.contributor, "rr-actor-"+kind)
			if _, err = tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$2,head_library_asset_preference_revision_id=$3::uuid,favorite=true,rating=2 WHERE asset_id=$1::uuid`, fx.asset, generation+1, id); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2 WHERE library_id=$1::uuid`, fx.library, epoch+1); err != nil {
				t.Fatal(err)
			}
			insertDirectAuditTx(t, ctx, tx, fx, generation+1, epoch+1, "rr-actor-"+kind)
			if kind == "session" {
				_, err = p.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fx.contributor.SessionID)
			} else {
				_, err = p.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fx.library, fx.contributor.UserID)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = tx.Commit(ctx)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || (pg.Code != "40001" && pg.Code != "23514") {
				t.Fatalf("RR %s commit = %v, want 40001/23514", kind, err)
			}
			var afterGeneration, afterEpoch, audits int64
			if err = p.QueryRow(ctx, `SELECT generation FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset).Scan(&afterGeneration); err != nil {
				t.Fatal(err)
			}
			if err = p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&afterEpoch); err != nil {
				t.Fatal(err)
			}
			if err = p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='library_asset_preference' AND subject_id=$1`, fx.asset).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if afterGeneration != generation || afterEpoch != epoch || audits != 1 {
				t.Fatalf("RR %s publication survived gen=%d epoch=%d audits=%d", kind, afterGeneration, afterEpoch, audits)
			}
		})
	}
}

type fixtureSourceAuthority struct{ grant string }

func attachFixtureSourceAuthority(t *testing.T, ctx context.Context, p *pgxpool.Pool, fx fixture) fixtureSourceAuthority {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var out fixtureSourceAuthority
	var connector, binding, scan, object, blob, inspection, materialization string
	var key *string
	if err = tx.QueryRow(ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if key == nil {
		k := "library-preference-source-key"
		if _, err = tx.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, k); err != nil {
			t.Fatal(err)
		}
		key = &k
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://library-preferences.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud','https://library-preferences.example.test',$2::uuid,$3,$3) RETURNING connector_account_id::text`, fx.contributor.UserID, originRevisionID, "lp-"+fx.asset).Scan(&connector); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version) VALUES($1::uuid,'app_password',$2,repeat('n',12)::bytea,repeat('c',17)::bytea,1)`, connector, *key); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text`, connector, fx.library).Scan(&out.grant); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.source_bindings WHERE nextcloud_source_grant_id=$1::uuid`, out.grant).Scan(&binding); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, out.grant, fx.contributor.UserID).Scan(&scan); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,path,name,modified_at,is_collection,media_type,etag,content_length,seen_scan_id) SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,'fileid','/Photos/'||source_filename,source_filename,source_modified_at,false,'image/jpeg','"lp-v1"',1,$6::uuid FROM carlina.asset_revisions WHERE revision_id=$7::uuid RETURNING source_object_id::text`, out.grant, binding, connector, fx.library, "lp-"+fx.asset, scan, fx.revision).Scan(&object); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid)`, object, out.grant, binding, connector, fx.library, fx.asset); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT blob_id::text,inspection_job_id::text FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, fx.revision).Scan(&blob, &inspection); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&materialization); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"lp-v1"',1,'image/jpeg','cached',$6::uuid,$7::uuid,$8::uuid,(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),clock_timestamp())`, object, fx.asset, fx.library, fx.contributor.UserID, materialization, blob, fx.revision, inspection); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return out
}

func insertDirectRevision(t *testing.T, ctx context.Context, tx pgx.Tx, fx fixture, seed PreferenceStatus, actor Actor, key string) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.library_asset_preference_revisions(asset_id,library_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'set',true,2,$5::uuid,$6::uuid,$7::uuid,$8,$9,repeat('b',64)) RETURNING library_asset_preference_revision_id::text`, fx.asset, fx.library, fx.revision, seed.Generation+1, seed.PreferenceRevisionID, actor.UserID, actor.SessionID, key, key).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func insertDirectAudit(t *testing.T, ctx context.Context, p *pgxpool.Pool, fx fixture, generation, epoch int64, key string) {
	t.Helper()
	if _, err := p.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'library_asset_preference.set','library_asset_preference',$4,'success',$5,jsonb_build_object('operation','set','generation',$6::bigint,'catalog_library_preference_projection_generation',$7::bigint))`, fx.contributor.UserID, fx.contributor.SessionID, fx.library, fx.asset, key, generation, epoch); err != nil {
		t.Fatal(err)
	}
}
func insertDirectAuditTx(t *testing.T, ctx context.Context, tx pgx.Tx, fx fixture, generation, epoch int64, key string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'library_asset_preference.set','library_asset_preference',$4,'success',$5,jsonb_build_object('operation','set','generation',$6::bigint,'catalog_library_preference_projection_generation',$7::bigint))`, fx.contributor.UserID, fx.contributor.SessionID, fx.library, fx.asset, key, generation, epoch); err != nil {
		t.Fatal(err)
	}
}

func expectRevisionConstraint(t *testing.T, ctx context.Context, p *pgxpool.Pool, fx fixture, seed PreferenceStatus, actor Actor, op string, favorite bool, rating *int, restore, key, constraint string, observed ...string) {
	t.Helper()
	rev := fx.revision
	if len(observed) > 0 {
		rev = observed[0]
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var predecessor any = seed.PreferenceRevisionID
	var restores any = nil
	if restore != "" {
		restores = restore
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.library_asset_preference_revisions(asset_id,library_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,restores_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid,$10::uuid,$11::uuid,$12,$13,repeat('a',64))`, fx.asset, fx.library, rev, seed.Generation+1, op, favorite, rating, predecessor, restores, actor.UserID, actor.SessionID, key, key)
	if err != nil {
		t.Fatalf("insert %s = %v", key, err)
	}
	_, err = tx.Exec(ctx, `SET CONSTRAINTS carlina.`+constraint+` IMMEDIATE`)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23514" {
		t.Fatalf("%s constraint = %v, want 23514", key, err)
	}
}

func insertDetachedActor(t *testing.T, ctx context.Context, p *pgxpool.Pool, name string) Actor {
	t.Helper()
	var u, s string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, name+fmt.Sprint(time.Now().UnixNano())).Scan(&u); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(name + u))
	csrf := hex.EncodeToString(h[:])
	if err := p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'d'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, u, name+u, csrf).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: u, SessionID: s, CSRFHash: csrf, RequestID: "detached"}
}

func replaceFixtureRevision(t *testing.T, ctx context.Context, p *pgxpool.Pool, fx fixture) string {
	t.Helper()
	var blob, job, revision string
	key := fmt.Sprintf("replacement-%d", time.Now().UnixNano())
	if err := p.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'e'),1,'image/jpeg') RETURNING blob_id::text`, fx.library, fx.store, key+".jpg").Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,2,$4,'image/jpeg',1,lpad(md5($4),64,'f'),'ready',1,1,1,1,1,'library-preferences',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, fx.asset, fx.library, blob, key+".jpg", job).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, fx.asset, revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func assertEightDistinctAssetWriters(t *testing.T, ctx context.Context, p *pgxpool.Pool, repo *Repository, fx fixture) {
	t.Helper()
	before := int64(0)
	if err := p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&before); err != nil {
		t.Fatal(err)
	}
	type target struct{ asset, revision string }
	targets := make([]target, 8)
	for i := range targets {
		targets[i].asset, targets[i].revision = insertFixtureAsset(t, ctx, p, fx.library, fx.store, fmt.Sprintf("eight-%d", i))
	}
	errs := make(chan error, len(targets))
	for i, target := range targets {
		i, target := i, target
		go func() {
			rating := i%5 + 1
			_, err := repo.ApplyPreference(ctx, fx.contributor, PreferenceInput{AssetID: target.asset, ExpectedRevisionID: target.revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: fmt.Sprintf("eight-%d", i)})
			errs <- err
		}()
	}
	for range targets {
		if err := <-errs; err != nil {
			t.Fatalf("distinct writer = %v", err)
		}
	}
	var epoch, heads, audits int64
	if err := p.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.library_asset_preference_states WHERE library_id=$1::uuid AND generation=1`, fx.library).Scan(&heads); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND subject_type='library_asset_preference'`, fx.library).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if epoch != before+8 || heads != 8 || audits != before+8 {
		t.Fatalf("eight-writer facts epoch=%d heads=%d audits=%d, want %d/8/%d", epoch, heads, audits, before+8, before+8)
	}
}

func assertDirectPublicationAndImmutabilityFences(t *testing.T, ctx context.Context, p *pgxpool.Pool, fx fixture, status PreferenceStatus) {
	t.Helper()
	for _, q := range []string{
		`UPDATE carlina.library_asset_preference_revisions SET favorite=false WHERE library_asset_preference_revision_id=$1::uuid`,
		`DELETE FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=$1::uuid`,
	} {
		if _, err := p.Exec(ctx, q, status.PreferenceRevisionID); err == nil {
			t.Fatalf("direct immutable mutation unexpectedly succeeded: %s", q)
		}
	}
	if _, err := p.Exec(ctx, `DELETE FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, fx.asset); err == nil {
		t.Fatal("direct state delete unexpectedly succeeded")
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var epoch int64
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid FOR UPDATE`, fx.library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	var direct string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.library_asset_preference_revisions(asset_id,library_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'set',true,5,$5::uuid,$6::uuid,$7::uuid,'direct-no-audit','direct-no-audit',repeat('a',64)) RETURNING library_asset_preference_revision_id::text`, fx.asset, fx.library, fx.revision, status.Generation+1, status.PreferenceRevisionID, fx.contributor.UserID, fx.contributor.SessionID).Scan(&direct)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$2,head_library_asset_preference_revision_id=$3::uuid,favorite=true,rating=5 WHERE asset_id=$1::uuid`, fx.asset, status.Generation+1, direct); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2 WHERE library_id=$1::uuid`, fx.library, epoch+1); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23514" {
		t.Fatalf("unaudited direct publication commit = %v, want 23514", err)
	}
}

type fixture struct {
	library, store, asset, revision string
	contributor, viewer             Actor
}

func insertFixture(t *testing.T, ctx context.Context, p *pgxpool.Pool) fixture {
	t.Helper()
	n := fmt.Sprintf("lp-%d", time.Now().UnixNano())
	var f fixture
	if err := p.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, n).Scan(&f.store); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if f.library, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, p, n, n, f.store, f.store, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	f.contributor = insertActor(t, ctx, p, f.library, "contributor", n+" contributor")
	f.viewer = insertActor(t, ctx, p, f.library, "viewer", n+" viewer")
	var blob, job string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'a'),1,'image/jpeg') RETURNING blob_id::text`, f.library, f.store, n+".jpg").Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, f.library).Scan(&f.asset); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4,'image/jpeg',1,lpad(md5($4),64,'b'),'ready',1,1,1,1,1,'library-preferences',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, f.asset, f.library, blob, n+".jpg", job).Scan(&f.revision); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.asset, f.revision); err != nil {
		t.Fatal(err)
	}
	return f
}
func insertActor(t *testing.T, ctx context.Context, p *pgxpool.Pool, library, role, name string) Actor {
	t.Helper()
	var u, s string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, name).Scan(&u); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,$3,$2::uuid)`, library, u, role); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(name))
	csrf := hex.EncodeToString(h[:])
	if err := p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'c'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, u, name, csrf).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: u, SessionID: s, CSRFHash: csrf, RequestID: "library-preferences-" + role}
}

func insertFixtureAsset(t *testing.T, ctx context.Context, p *pgxpool.Pool, library, store, label string) (string, string) {
	t.Helper()
	var blob, asset, revision, job string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'a'),1,'image/jpeg') RETURNING blob_id::text`, library, store, label+".jpg").Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, library).Scan(&asset); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4,'image/jpeg',1,lpad(md5($4),64,'b'),'ready',1,1,1,1,1,'library-preferences',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, asset, library, blob, label+".jpg", job).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset, revision); err != nil {
		t.Fatal(err)
	}
	return asset, revision
}
