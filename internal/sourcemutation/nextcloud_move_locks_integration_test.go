//go:build integration

package sourcemutation

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Workers lock the folders of several people in the order of their IDs. A
// change of the address locks all of them too, and the accounts can come in
// another order than their folders.
func TestMovingTheAccountsLocksFoldersInTheOrderOfTheWorkers(t *testing.T) {
	ctx, pool, _, _ := openMutationAcceptance(t)
	photo := insertNextcloudMutationFixture(t, ctx, pool, "move-locks")
	accounts := openAccounts(t, pool)
	const firstFolder, lastFolder = "00000000-0000-4000-8000-000000000001", "ffffffff-ffff-4fff-8fff-ffffffffffff"
	for _, account := range []struct{ id, folder, root string }{
		{"00000000-0000-4000-8000-0000000000a1", lastFolder, "/One"},
		{"00000000-0000-4000-8000-0000000000a2", firstFolder, "/Two"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO carlina.connector_accounts (connector_account_id, user_id, provider, server_url, external_subject, login_name, state)
			VALUES ($1::uuid, $2::uuid, 'nextcloud', 'https://nextcloud.example.test', $3, $3, 'active')`, account.id, photo.UserID, account.root); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO carlina.source_grants (source_grant_id, connector_account_id, library_id, root_path, state, grant_revision)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'active', 1)`, account.folder, account.id, photo.LibraryID, account.root); err != nil {
			t.Fatal(err)
		}
	}
	worker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Rollback(ctx) //nolint:errcheck
	lock := func(folder string) error {
		_, err := worker.Exec(ctx, `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, folder)
		return err
	}
	if err := lock(firstFolder); err != nil {
		t.Fatal(err)
	}
	moved := make(chan error, 1)
	go func() {
		moved <- pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
			if err := testsupport.SaveNextcloudServer(ctx, transaction, "https://new.example.test"); err != nil {
				return err
			}
			return accounts.MoveNextcloudAccounts(ctx, transaction, "https://new.example.test", false)
		})
	}()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := lock(lastFolder); err != nil {
		t.Errorf("the worker: %v", err)
	}
	if err := worker.Commit(ctx); err != nil {
		t.Error(err)
	}
	if err := <-moved; err != nil {
		t.Errorf("the change of the address: %v", err)
	}
}
