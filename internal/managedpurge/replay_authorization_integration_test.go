//go:build integration

package managedpurge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

func TestManagedPurgeDirectConfirmationMembershipRacePostgreSQL(t *testing.T) {
	ctx, pool, _, _ := openPurgeAcceptance(t)
	f := newPurgeFixture(t, ctx, pool, 1)
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var ignored int
	if err = tx.QueryRow(ctx, `SELECT 1`).Scan(&ignored); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.managed_purge_confirmations(asset_id,library_id,revision_id,lifecycle_generation,policy_generation,hold_generation,user_id,session_id,token_digest,expires_at) VALUES($1::uuid,$2::uuid,$3::uuid,2,0,0,$4::uuid,$5::uuid,$6,clock_timestamp()+interval '5 minutes')`, f.asset, f.library, f.revision, f.user, f.actor.SessionID, digest("direct-race-confirmation")); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.library, f.user); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	if !database.IsTransactionConflict(err) && err == nil {
		t.Fatalf("direct confirmation committed after membership revoke")
	}
	var confirmations, intents, jobs int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_confirmations WHERE asset_id=$1::uuid`, f.asset).Scan(&confirmations); err != nil || confirmations != 0 {
		t.Fatalf("confirmation publication=%d err=%v", confirmations, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_intents WHERE asset_id=$1::uuid`, f.asset).Scan(&intents); err != nil || intents != 0 {
		t.Fatalf("intent publication=%d err=%v", intents, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs j JOIN carlina.managed_purge_intents i ON j.idempotency_key='source.purge.'||i.purge_id::text WHERE i.asset_id=$1::uuid`, f.asset).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("job publication=%d err=%v", jobs, err)
	}
}

// A replay has the same live owner authority fence as the original command.
// These interleavings acquire the revoke lock first, then prove Apply waits and
// returns opaque not-found once the revoke commits rather than replaying a
// previously published command.
func TestManagedPurgeReplayRevocationWinsPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	for _, tc := range []struct{ name string }{
		{name: "session"},
		{name: "membership"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPurgeFixture(t, ctx, pool, 1)
			confirmation, err := svc.CreateConfirmation(ctx, f.actor, purgeConfirmationInput(f))
			if err != nil {
				t.Fatal(err)
			}
			input := purgeCommandInput(f, confirmation.Token, "replay-revoke-"+tc.name)
			if _, err = svc.Apply(ctx, f.actor, input); err != nil {
				t.Fatal(err)
			}

			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if tc.name == "session" {
				if _, err = tx.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance_test' WHERE session_id=$1::uuid`, f.actor.SessionID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err = tx.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.library, f.user); err != nil {
					t.Fatal(err)
				}
			}

			done := make(chan error, 1)
			go func() { _, callErr := svc.Apply(context.Background(), f.actor, input); done <- callErr }()
			select {
			case callErr := <-done:
				t.Fatalf("replay completed before %s revoke committed: %v", tc.name, callErr)
			case <-time.After(50 * time.Millisecond):
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if callErr := <-done; !errors.Is(callErr, ErrNotFound) {
				t.Fatalf("replay after %s revoke=%v, want ErrNotFound", tc.name, callErr)
			}
		})
	}
}

// Confirmation publication has the same complete authority fence. Holding the
// mutable session or membership first must make the command wait, then fail
// without publishing a confirmation once the revoke wins.
func TestManagedPurgeConfirmationRevocationWinsPostgreSQL(t *testing.T) {
	ctx, pool, _, svc := openPurgeAcceptance(t)
	for _, tc := range []struct{ name string }{{"session"}, {"membership"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPurgeFixture(t, ctx, pool, 1)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if tc.name == "session" {
				_, err = tx.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance_test' WHERE session_id=$1::uuid`, f.actor.SessionID)
			} else {
				_, err = tx.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.library, f.user)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, callErr := svc.CreateConfirmation(context.Background(), f.actor, purgeConfirmationInput(f))
				done <- callErr
			}()
			select {
			case callErr := <-done:
				t.Fatalf("confirmation completed before %s revoke: %v", tc.name, callErr)
			case <-time.After(50 * time.Millisecond):
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if callErr := <-done; !errors.Is(callErr, ErrNotFound) && !database.IsTransactionConflict(callErr) {
				t.Fatalf("confirmation after %s revoke=%v, want opaque denial or serialization abort", tc.name, callErr)
			}
			var count int
			if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.managed_purge_confirmations WHERE asset_id=$1::uuid`, f.asset).Scan(&count); err != nil || count != 0 {
				t.Fatalf("confirmation rows=%d err=%v", count, err)
			}
		})
	}
}
