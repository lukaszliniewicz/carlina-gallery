//go:build integration

package nextcloud

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

const (
	oldAddress = "https://old.example.com"
	newAddress = "https://new.example.com"
)

// gallery is a gallery with an administrator, who also owns a library.
type gallery struct {
	pool      *pgxpool.Pool
	accounts  *identity.Repository
	settings  *nextcloudsettings.Service
	servers   *Servers
	logins    *Coordinator
	actor     settings.Actor
	session   identity.Session
	libraryID string
}

func openGallery(t *testing.T, remotes ...*fakeNextcloud) gallery {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(t.Context(), pool, testsupport.Schema54Suffix("nextcloud"))
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	service := nextcloudsettings.New(settings.NewRecords(pool), accounts)
	servers := serversFor(t, service, remotes...)
	logins, err := NewCoordinator(accounts, servers, slog.New(slog.NewTextHandler(io.Discard, nil)), 2)
	if err != nil {
		t.Fatal(err)
	}
	return gallery{pool: pool, accounts: accounts, settings: service, servers: servers, logins: logins,
		actor:     settings.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "nextcloud-test"},
		session:   identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}},
		libraryID: fixture.LibraryID}
}

func (g gallery) save(t *testing.T, address string) {
	t.Helper()
	if _, err := g.settings.SaveServer(t.Context(), g.actor, nextcloudsettings.Server{URL: address}); err != nil {
		t.Fatalf("save %q: %v", address, err)
	}
}

// connect signs in at Nextcloud: from a session of the gallery, or instead of one.
func (g gallery) connect(t *testing.T, session *identity.Session) (PollResult, error) {
	t.Helper()
	started, err := g.logins.StartFlow(t.Context(), session, "nextcloud-test")
	if err != nil {
		t.Fatal(err)
	}
	return g.logins.PollFlow(t.Context(), session, started.Flow.ID, started.BrowserSecret, "test", "nextcloud-test")
}

func (g gallery) count(t *testing.T, query string, arguments ...any) int {
	t.Helper()
	var count int
	if err := g.pool.QueryRow(t.Context(), query, arguments...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestAnotherAddressMovesTheAccounts(t *testing.T) {
	before, now := newFakeNextcloud(t, "old.example.com"), newFakeNextcloud(t, "new.example.com")
	g := openGallery(t, before, now)
	// Another process, which started before there was an address.
	worker := serversFor(t, nextcloudsettings.New(settings.NewRecords(g.pool), g.accounts), before, now)
	if _, err := worker.Connect(t.Context()); !errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		t.Fatalf("Connect() before the first address = %v", err)
	}

	g.save(t, oldAddress)
	connection, err := worker.ConnectAccount(t.Context(), oldAddress)
	if err != nil {
		t.Fatalf("the worker does not use the address without a restart: %v", err)
	}
	// The second sign-in replaces the app password of the first. The server
	// keeps the first one, so it still has to be deleted.
	before.keepPasswords.Store(true)
	first, err := g.connect(t, &g.session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.connect(t, &g.session); err != nil {
		t.Fatal(err)
	}
	var grantID string
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text`, first.Connector.ID, g.libraryID).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	pending, err := g.logins.StartFlow(t.Context(), &g.session, "nextcloud-test")
	if err != nil {
		t.Fatal(err)
	}
	users := g.count(t, `SELECT count(*) FROM carlina.users`)
	credential, err := g.accounts.LoadNextcloudCredentialForWorker(t.Context(), first.Connector.ID)
	if err != nil {
		t.Fatal(err)
	}
	reached := before.passwords.Load()

	g.save(t, newAddress)

	accounts, err := g.accounts.ListConnectorAccounts(t.Context(), g.session.User.ID)
	if err != nil || len(accounts) != 1 || accounts[0].ID != first.Connector.ID || accounts[0].ServerURL != newAddress ||
		accounts[0].State != "reauthorization_required" {
		t.Fatalf("accounts after the move = %+v, %v", accounts, err)
	}
	if count, err := g.settings.Accounts(t.Context()); err != nil || count != 1 {
		t.Fatalf("Accounts() = %d, %v, want 1", count, err)
	}
	if left := g.count(t, `SELECT count(*) FROM carlina.connector_credentials WHERE COALESCE(nonce, ciphertext) IS NOT NULL`); left != 0 {
		t.Fatalf("%d app passwords are left", left)
	}
	if _, err := g.accounts.LoadNextcloudCredentialForWorker(t.Context(), first.Connector.ID); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("load an app password after the move = %v", err)
	}
	// Work that began before the move still holds the password.
	if _, err := connection.Client.ListDAVDirectory(t.Context(), "person", credential.LoginName, credential.AppPassword, "/"); !errors.Is(err, nextcloudsettings.ErrChanged) {
		t.Fatalf("request of earlier work = %v", err)
	}
	if _, err := g.logins.PollFlow(t.Context(), &g.session, pending.Flow.ID, pending.BrowserSecret, "test", "nextcloud-test"); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("poll a sign-in at the old address = %v", err)
	}
	if before.passwords.Load() != reached || now.passwords.Load() != 0 {
		t.Fatalf("after the move, %d requests with a password reached the old server and %d the new one",
			before.passwords.Load()-reached, now.passwords.Load())
	}

	// Only the replaced password is deleted, and only from the server that issued it.
	before.keepPasswords.Store(false)
	g.logins.runCleanupPass(t.Context())
	if before.passwords.Load() != reached+1 || now.passwords.Load() != 0 {
		t.Fatalf("the clean-up sent %d requests to the old server and %d to the new one, want 1 and 0",
			before.passwords.Load()-reached, now.passwords.Load())
	}
	if left := g.count(t, `SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE state = 'pending'`); left != 0 {
		t.Fatalf("%d clean-ups are left", left)
	}

	// Signing in with Nextcloud finds the same person, account and folder.
	again, err := g.connect(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.Session == nil || again.Session.Session.User.ID != g.session.User.ID ||
		again.Connector.ID != first.Connector.ID || again.Connector.State != "active" {
		t.Fatalf("connected again = %+v", again)
	}
	if got := g.count(t, `SELECT count(*) FROM carlina.users`); got != users {
		t.Fatalf("%d users after connecting again, want %d", got, users)
	}
	if active := g.count(t, `
		SELECT count(*) FROM carlina.source_grants JOIN carlina.source_bindings USING (library_id)
		WHERE source_grant_id = $1::uuid AND source_grants.state = 'active' AND source_bindings.state = 'active'
		  AND nextcloud_source_grant_id = source_grant_id AND connector_account_id = $2::uuid`, grantID, first.Connector.ID); active != 1 {
		t.Fatal("the folder is no longer in use")
	}
}

func TestSwitchingNextcloudOffKeepsTheAccounts(t *testing.T) {
	remote := newFakeNextcloud(t, "old.example.com")
	g := openGallery(t, remote)
	g.save(t, oldAddress)
	connected, err := g.connect(t, &g.session)
	if err != nil {
		t.Fatal(err)
	}
	reached := remote.passwords.Load()

	g.save(t, "")
	if _, err := g.logins.StartFlow(t.Context(), &g.session, "nextcloud-test"); !errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		t.Fatalf("StartFlow() while Nextcloud is off = %v", err)
	}
	g.logins.runCleanupPass(t.Context())
	if remote.passwords.Load() != reached {
		t.Fatal("a request with a password reached the server while Nextcloud was off")
	}

	g.save(t, oldAddress)
	credential, err := g.accounts.LoadNextcloudCredentialForWorker(t.Context(), connected.Connector.ID)
	if err != nil || credential.Account.State != "active" {
		t.Fatalf("the account after switching on again = %+v, %v", credential.Account, err)
	}
	connection, err := g.servers.ConnectAccount(t.Context(), credential.Account.ServerURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Client.VerifyAccount(t.Context(), Credentials{
		Server: oldAddress, LoginName: credential.LoginName, AppPassword: credential.AppPassword,
	}); err != nil {
		t.Fatalf("use the account again: %v", err)
	}
}

// A password that waits to be deleted from a server at home can only be deleted
// if the gallery still knows that it may go there.
func TestSwitchingNextcloudOffRemembersTheNetworkOfItsServer(t *testing.T) {
	remote := newFakeNextcloud(t, "old.example.com")
	g := openGallery(t, remote)
	g.save(t, oldAddress)
	remote.keepPasswords.Store(true)
	for range 2 {
		if _, err := g.connect(t, &g.session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.settings.SaveServer(t.Context(), g.actor, nextcloudsettings.Server{URL: oldAddress, OwnNetwork: true}); err != nil {
		t.Fatal(err)
	}
	g.save(t, "")
	g.save(t, newAddress)
	if left := g.count(t, `SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE server_url = $1 AND own_network`, oldAddress); left != 1 {
		t.Fatalf("%d passwords wait to be deleted from the server at home, want 1", left)
	}
}

// The decision to give up is made before the password is forgotten. An administrator can
// save the old address again in between.
func TestAPasswordOfTheSavedServerIsNotGivenUp(t *testing.T) {
	remote := newFakeNextcloud(t, "old.example.com")
	g := openGallery(t, remote)
	g.save(t, oldAddress)
	remote.keepPasswords.Store(true)
	for range 2 {
		if _, err := g.connect(t, &g.session); err != nil {
			t.Fatal(err)
		}
	}
	g.save(t, newAddress)
	var cleanupID string
	if err := g.pool.QueryRow(t.Context(), `SELECT cleanup_id::text FROM carlina.nextcloud_credential_cleanups WHERE server_url = $1`, oldAddress).Scan(&cleanupID); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		saved string
		want  int
	}{{oldAddress, 1}, {newAddress, 0}} {
		g.save(t, step.saved)
		if err := g.accounts.AbandonNextcloudCredentialCleanup(t.Context(), cleanupID); err != nil {
			t.Fatal(err)
		}
		if left := g.count(t, `SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id = $1::uuid`, cleanupID); left != step.want {
			t.Fatalf("with %s saved, %d passwords wait to be deleted, want %d", step.saved, left, step.want)
		}
	}
}

func TestAnAnswerFromBeforeTheMoveIsNotStored(t *testing.T) {
	before, now := newFakeNextcloud(t, "old.example.com"), newFakeNextcloud(t, "new.example.com")
	g := openGallery(t, before, now)
	g.save(t, oldAddress)
	before.beforeAnswer = func(path string) {
		if strings.HasSuffix(path, "/cloud/capabilities") { // the last answer of a sign-in
			g.save(t, newAddress)
		}
	}
	if _, err := g.connect(t, &g.session); !errors.Is(err, nextcloudsettings.ErrChanged) {
		t.Fatalf("PollFlow() = %v, want ErrChanged", err)
	}
	if stored := g.count(t, `SELECT (SELECT count(*) FROM carlina.connector_accounts) + (SELECT count(*) FROM carlina.external_identities)`); stored != 0 {
		t.Fatal("an account of the old server was stored")
	}
	cleanups, err := g.accounts.LoadPendingNextcloudCredentialCleanups(t.Context(), 10)
	if err != nil || len(cleanups) != 1 || cleanups[0].ServerURL != oldAddress {
		t.Fatalf("clean-ups = %+v, %v, want one at the old server", cleanups, err)
	}
	if now.passwords.Load() != 0 {
		t.Fatal("the new server got the password of the old one")
	}
}

func TestAMoveWaitsForWhatIsBeingStored(t *testing.T) {
	g := openGallery(t)
	g.save(t, oldAddress)
	storing, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer storing.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck
	if err := nextcloudsettings.RequireAddress(t.Context(), storing, oldAddress); err != nil {
		t.Fatal(err)
	}
	moved := make(chan error, 1)
	go func() {
		_, err := g.settings.SaveServer(t.Context(), g.actor, nextcloudsettings.Server{URL: newAddress})
		moved <- err
	}()
	select {
	case err := <-moved:
		t.Fatalf("the address changed while an answer was being stored: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := storing.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(t.Context(), g.pool, func(transaction pgx.Tx) error {
		return nextcloudsettings.RequireAddress(t.Context(), transaction, oldAddress)
	})
	if !errors.Is(err, nextcloudsettings.ErrChanged) {
		t.Fatalf("RequireAddress() after the move = %v", err)
	}
}

func TestAMoveDoesNotMergeAccounts(t *testing.T) {
	g := openGallery(t)
	g.save(t, oldAddress)
	for index, address := range []string{oldAddress, newAddress} {
		if _, err := g.pool.Exec(t.Context(), `
			INSERT INTO carlina.connector_accounts (user_id, provider, server_url, external_subject, login_name)
			VALUES ($1::uuid, 'nextcloud', $2, 'person', $3)`, g.session.User.ID, address, []string{"first", "second"}[index]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.settings.SaveServer(t.Context(), g.actor, nextcloudsettings.Server{URL: newAddress}); !errors.Is(err, identity.ErrNextcloudAddressInUse) {
		t.Fatalf("SaveServer() = %v, want ErrNextcloudAddressInUse", err)
	}
	if saved, err := g.settings.Server(t.Context()); err != nil || saved.URL != oldAddress {
		t.Fatalf("saved server = %+v, %v, want the old one", saved, err)
	}
}
