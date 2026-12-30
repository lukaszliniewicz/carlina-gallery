//go:build integration

package photochanges_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
)

// Whatever ends the sessions of a person locks the account and then the sessions. A
// request that held its session while it waits for the account would block both.
func TestARequestLocksTheAccountBeforeItsSession(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	for name, hold := range map[string]func(context.Context, pgx.Tx) error{
		"any session": func(ctx context.Context, tx pgx.Tx) error {
			return access.RequireSession(ctx, tx, f.owner.UserID, f.owner.SessionID)
		},
		"a change of photos": func(ctx context.Context, tx pgx.Tx) error { return photochanges.SignedIn(ctx, tx, f.owner) },
		"a program": func(ctx context.Context, tx pgx.Tx) error {
			return changelog.Hold(ctx, tx, changelog.Actor{UserID: program.UserID, ProgramID: program.SessionID})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ending, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer ending.Rollback(context.Background()) //nolint:errcheck
			if _, err := ending.Exec(t.Context(), `SELECT FROM carlina.users WHERE user_id = $1::uuid FOR UPDATE`, f.UserID); err != nil {
				t.Fatal(err)
			}
			request := make(chan error, 1)
			go func() {
				request <- pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return hold(t.Context(), tx) })
			}()
			deadline := time.Now().Add(15 * time.Second)
			for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
				select {
				case err := <-request:
					t.Fatalf("the request has not waited for the account: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the request neither waits nor ends")
				}
				if err := f.pool.QueryRow(t.Context(), `
					SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ending.Exec(t.Context(), `SELECT FROM carlina.sessions WHERE user_id = $1::uuid FOR UPDATE NOWAIT`, f.UserID); err != nil {
				t.Errorf("the request already holds the session: %v", err)
			}
			if err := ending.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-request; err != nil {
				t.Errorf("the request: %v", err)
			}
		})
	}
}
