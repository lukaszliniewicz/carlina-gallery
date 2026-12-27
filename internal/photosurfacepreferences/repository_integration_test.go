//go:build integration

package photosurfacepreferences

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

type integrationFixture struct {
	pool   *pgxpool.Pool
	actor  Actor
	second Actor
}

func openPhotoSurfacePreferencesIntegration(t *testing.T) *integrationFixture {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 16, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture := &integrationFixture{pool: pool}
	fixture.actor = insertPhotoSurfaceActor(t, ctx, pool, "first")
	fixture.second = insertPhotoSurfaceActor(t, ctx, pool, "second")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM carlina.users WHERE user_id IN ($1::uuid,$2::uuid)`, fixture.actor.UserID, fixture.second.UserID)
	})
	return fixture
}

func TestPhotoSurfacePreferencesPostgreSQLLifecycleAndIsolation(t *testing.T) {
	fixture := openPhotoSurfacePreferencesIntegration(t)
	repository, err := NewRepository(fixture.pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	initial, err := repository.PreferenceStatus(ctx, fixture.actor)
	if err != nil {
		t.Fatal(err)
	}
	if initial != Defaults() || initial.Generation != 0 {
		t.Fatalf("initial = %+v, want generation-zero defaults", initial)
	}
	var rows int
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*) FROM carlina.user_photo_surface_preferences WHERE user_id=$1::uuid`, fixture.actor.UserID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("status created %d preference rows", rows)
	}

	first, err := repository.ReplacePreference(ctx, fixture.actor, Input{
		ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious, ShowDetails: false,
	})
	if err != nil || first.Generation != 1 || first.Layout != LayoutGrid || first.ThumbnailSize != ThumbnailSpacious || first.ShowDetails {
		t.Fatalf("first replace = %+v, %v", first, err)
	}
	noOp, err := repository.ReplacePreference(ctx, fixture.actor, Input{
		ExpectedGeneration: 1, Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious, ShowDetails: false,
	})
	if err != nil || noOp != first {
		t.Fatalf("identical replace = %+v, %v; first=%+v", noOp, err, first)
	}
	reset, err := repository.ReplacePreference(ctx, fixture.actor, Input{
		ExpectedGeneration: 1, Layout: LayoutMosaic, ThumbnailSize: ThumbnailComfortable, ShowDetails: true,
	})
	if err != nil || reset.Generation != 2 || reset != (Preferences{Generation: 2, Layout: LayoutMosaic, ThumbnailSize: ThumbnailComfortable, ShowDetails: true}) {
		t.Fatalf("reset = %+v, %v", reset, err)
	}
	if _, err := repository.ReplacePreference(ctx, fixture.actor, Input{
		ExpectedGeneration: 1, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact, ShowDetails: true,
	}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale generation error = %v, want ErrGeneration", err)
	}
	other, err := repository.PreferenceStatus(ctx, fixture.second)
	if err != nil || other != Defaults() {
		t.Fatalf("other user status = %+v, %v", other, err)
	}
}

func TestPhotoSurfacePreferencesPostgreSQLSerializesSameUserWrites(t *testing.T) {
	fixture := openPhotoSurfacePreferencesIntegration(t)
	repository, err := NewRepository(fixture.pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for _, contender := range []Input{
		{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious, ShowDetails: false},
		{ExpectedGeneration: 0, Layout: LayoutMosaic, ThumbnailSize: ThumbnailCompact, ShowDetails: false},
	} {
		contender := contender
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, replaceErr := repository.ReplacePreference(ctx, fixture.actor, contender)
			results <- replaceErr
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	var successes, conflicts int
	for replaceErr := range results {
		switch {
		case replaceErr == nil:
			successes++
		case errors.Is(replaceErr, ErrGeneration):
			conflicts++
		default:
			t.Fatalf("concurrent replace error = %v", replaceErr)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent results successes=%d conflicts=%d, want one each", successes, conflicts)
	}
}

func TestPhotoSurfacePreferencesPostgreSQLDisableLockOrderDoesNotDeadlock(t *testing.T) {
	fixture := openPhotoSurfacePreferencesIntegration(t)
	repository, err := NewRepository(fixture.pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	disableTransaction, err := fixture.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer disableTransaction.Rollback(ctx) //nolint:errcheck
	var lockedUser string
	if err := disableTransaction.QueryRow(ctx, `SELECT user_id::text FROM carlina.users WHERE user_id=$1::uuid FOR UPDATE`, fixture.actor.UserID).Scan(&lockedUser); err != nil {
		t.Fatal(err)
	}

	replacementDone := make(chan error, 1)
	go func() {
		_, replaceErr := repository.ReplacePreference(ctx, fixture.actor, Input{
			ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious, ShowDetails: false,
		})
		replacementDone <- replaceErr
	}()
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := waitForPhotoSurfacePreferenceUserWaiter(waitCtx, fixture.pool); err != nil {
		t.Fatal(err)
	}

	// This is the lock portion of identity.DisableUser: users is updated first,
	// then sessions. The replacement is already waiting on the user row, so it
	// must not hold the session row while waiting and the disable can commit.
	if _, err := disableTransaction.Exec(ctx, `
		UPDATE carlina.users
		SET state='disabled', auth_revision=auth_revision+1,
			updated_at=clock_timestamp(), disabled_at=clock_timestamp()
		WHERE user_id=$1::uuid AND state='active'`, fixture.actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := disableTransaction.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at=clock_timestamp(), revocation_reason='user_disabled'
		WHERE session_id=$1::uuid AND revoked_at IS NULL`, fixture.actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := disableTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-replacementDone; !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("replacement after disable lock interleaving error = %v, want ErrUnauthenticated", err)
	}

	var preferenceRows int
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*) FROM carlina.user_photo_surface_preferences WHERE user_id=$1::uuid`, fixture.actor.UserID).Scan(&preferenceRows); err != nil {
		t.Fatal(err)
	}
	if preferenceRows != 0 {
		t.Fatalf("replacement created %d preference rows after disable won", preferenceRows)
	}
}

func TestPhotoSurfacePreferencesPostgreSQLRejectsStaleOrInactiveSessions(t *testing.T) {
	fixture := openPhotoSurfacePreferencesIntegration(t)
	repository, err := NewRepository(fixture.pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := fixture.pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(), revocation_reason='test' WHERE session_id=$1::uuid`, fixture.actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreferenceStatus(ctx, fixture.actor); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked session error = %v, want ErrUnauthenticated", err)
	}
	if _, err := repository.ReplacePreference(ctx, fixture.actor, Input{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked session replace error = %v, want ErrUnauthenticated", err)
	}

	expired := insertPhotoSurfaceActor(t, ctx, fixture.pool, "expired")
	defer func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id=$1::uuid`, expired.UserID)
	}()
	if _, err := fixture.pool.Exec(ctx, `UPDATE carlina.sessions SET created_at=clock_timestamp()-interval '1 hour', idle_expires_at=clock_timestamp()-interval '2 seconds', absolute_expires_at=clock_timestamp()-interval '1 second' WHERE session_id=$1::uuid`, expired.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreferenceStatus(ctx, expired); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired session error = %v, want ErrUnauthenticated", err)
	}
	if _, err := repository.ReplacePreference(ctx, expired, Input{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired session replace error = %v, want ErrUnauthenticated", err)
	}

	authStale := insertPhotoSurfaceActor(t, ctx, fixture.pool, "auth-revision")
	defer func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id=$1::uuid`, authStale.UserID)
	}()
	if _, err := fixture.pool.Exec(ctx, `UPDATE carlina.users SET auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, authStale.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreferenceStatus(ctx, authStale); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("auth-revision session error = %v, want ErrUnauthenticated", err)
	}
	if _, err := repository.ReplacePreference(ctx, authStale, Input{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("auth-revision session replace error = %v, want ErrUnauthenticated", err)
	}

	csrfStale := insertPhotoSurfaceActor(t, ctx, fixture.pool, "csrf-stale")
	defer func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id=$1::uuid`, csrfStale.UserID)
	}()
	if _, err := fixture.pool.Exec(ctx, `UPDATE carlina.sessions SET csrf_hash=$2 WHERE session_id=$1::uuid`, csrfStale.SessionID, "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreferenceStatus(ctx, csrfStale); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("CSRF-stale session error = %v, want ErrUnauthenticated", err)
	}
	if _, err := repository.ReplacePreference(ctx, csrfStale, Input{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("CSRF-stale session replace error = %v, want ErrUnauthenticated", err)
	}

	disabled := insertPhotoSurfaceActor(t, ctx, fixture.pool, "disabled")
	defer func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id=$1::uuid`, disabled.UserID)
	}()
	if _, err := fixture.pool.Exec(ctx, `UPDATE carlina.users SET state='disabled', disabled_at=clock_timestamp() WHERE user_id=$1::uuid`, disabled.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreferenceStatus(ctx, disabled); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disabled user error = %v, want ErrUnauthenticated", err)
	}
	if _, err := repository.ReplacePreference(ctx, disabled, Input{ExpectedGeneration: 0, Layout: LayoutGrid, ThumbnailSize: ThumbnailCompact}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disabled user replace error = %v, want ErrUnauthenticated", err)
	}
}

func insertPhotoSurfaceActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) Actor {
	t.Helper()
	username := fmt.Sprintf("psp-%s-%d", label, time.Now().UnixNano())
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users(username,display_name,system_role)
		VALUES($1,'Photo surface integration test','user')
		RETURNING user_id::text`, username).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	seed := sha256.Sum256([]byte(username))
	tokenHash := hex.EncodeToString(seed[:])
	csrfSeed := sha256.Sum256([]byte(username + ":csrf"))
	csrfHash := hex.EncodeToString(csrfSeed[:])
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours')
		RETURNING session_id::text`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrfHash}
}

func waitForPhotoSurfacePreferenceUserWaiter(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			  AND query LIKE '%SELECT state FROM carlina.users WHERE user_id = $1::uuid FOR UPDATE%'`).Scan(&waiting); err != nil {
			return fmt.Errorf("inspect photo surface preference user waiter: %w", err)
		}
		if waiting > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for photo surface preference user lock waiter: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
