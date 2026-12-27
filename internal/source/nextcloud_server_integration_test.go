//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// saveNextcloudServer saves an address and connects to it. Connecting does not
// contact the server yet, so the address need not exist.
func saveNextcloudServer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, identities *identity.Repository, address string) *nextcloud.Connection {
	t.Helper()
	if err := testsupport.SaveNextcloudServer(ctx, pool, address); err != nil {
		t.Fatal(err)
	}
	servers, err := nextcloud.NewServers(nextcloudsettings.New(settings.NewRecords(pool), identities), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := servers.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return connection
}

// The setting changes while a folder is being listed. Whatever the old server
// then answers must not reach the gallery.
func TestAnAnswerFromBeforeAChangeIsNotStored(t *testing.T) {
	const address, folder = "https://cloud.example.test", "/Photos"
	photo := nextcloud.DAVEntry{Path: folder + "/a.jpg", Name: "a.jpg", FileID: "17", ETag: "one", MediaType: "image/jpeg"}
	for _, test := range []struct {
		name, address string
		answer        error
		want          error
		wantAccount   string
	}{
		{"moved, photos found", "https://new.example.test", nil, nextcloudsettings.ErrChanged, "reauthorization_required"},
		{"moved, folder gone", "https://new.example.test", nextcloud.ErrDAVNotFound, nextcloudsettings.ErrChanged, "reauthorization_required"},
		{"switched off, photos found", "", nil, nextcloudsettings.ErrSwitchedOff, "active"},
		{"switched off, password refused", "", nextcloud.ErrUnauthorized, nextcloudsettings.ErrSwitchedOff, "active"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("nextcloud-change"))
			if err != nil {
				t.Fatal(err)
			}
			session := identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}}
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
			identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
				IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
				PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
			}, identity.RepositoryOptions{CredentialCipher: cipher})
			if err != nil {
				t.Fatal(err)
			}
			server := saveNextcloudServer(t, ctx, pool, identities, address)
			flow, secret, err := identities.CreateNextcloudFlow(ctx, &session, server, address+"/login/v2/flow", address+"/login/v2/poll",
				[]byte("nextcloud-change-poll-token-0123456789"), "nextcloud-change")
			if err != nil {
				t.Fatal(err)
			}
			poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
			if err != nil {
				t.Fatal(err)
			}
			account, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
				ServerURL: address, UserID: "person", LoginName: "person",
			}, []byte("nextcloud-change-app-password"), "test", "nextcloud-change")
			if err != nil {
				t.Fatal(err)
			}

			chosen := nextcloudsettings.New(settings.NewRecords(pool), identities)
			save := func(address string) {
				t.Helper()
				if _, err := chosen.SaveServer(ctx, settings.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: "nextcloud-change"},
					nextcloudsettings.Server{URL: address}); err != nil {
					t.Fatal(err)
				}
			}
			dav := &listingDAV{entries: []nextcloud.DAVEntry{denseCollectionEntry(folder, "Photos", "1", "one"), photo}, err: test.answer}
			dav.before = func() { save(test.address) }
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: dav,
				publish: func(ctx context.Context, transaction pgx.Tx) error {
					return nextcloudsettings.RequireAddress(ctx, transaction, address)
				}}, CoordinatorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			grant, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
				ConnectorAccountID: account.ID, LibraryID: fixture.LibraryID, RootPath: folder,
			}, "nextcloud-change")
			if err != nil {
				t.Fatal(err)
			}

			if _, err := coordinator.ReconcileBatch(ctx, session, grant.Grant.ID, "nextcloud-change"); !errors.Is(err, test.want) {
				t.Fatalf("ReconcileBatch() = %v, want %v", err, test.want)
			}
			var photos int
			var accountState, folderState string
			if err := pool.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM carlina.source_objects), account.state, source_grant.state
				FROM carlina.connector_accounts AS account
				JOIN carlina.source_grants AS source_grant USING (connector_account_id)`).Scan(&photos, &accountState, &folderState); err != nil {
				t.Fatal(err)
			}
			if photos != 0 || accountState != test.wantAccount || folderState != "active" {
				t.Fatalf("%d photos were stored, the account is %s and the folder %s, want 0, %s and active",
					photos, accountState, folderState, test.wantAccount)
			}
			if due, err := coordinator.ScheduleReconciliations(ctx, time.Hour, 10); err != nil || due.Eligible != 0 {
				t.Fatalf("ScheduleReconciliations() = %+v, %v, want nothing to do", due, err)
			}
			if test.address != "" {
				return
			}
			save(address)
			if due, err := coordinator.ScheduleReconciliations(ctx, time.Hour, 10); err != nil || due.Eligible != 1 {
				t.Fatalf("ScheduleReconciliations() after switching on again = %+v, %v, want the folder", due, err)
			}
		})
	}
}

type listingDAV struct {
	davClient
	entries []nextcloud.DAVEntry
	err     error
	before  func()
}

func (dav *listingDAV) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	dav.before()
	return dav.entries, dav.err
}
