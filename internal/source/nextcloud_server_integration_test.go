//go:build integration

package source

import (
	"context"
	"errors"
	"sync"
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
			ctx, person := t.Context(), connectPerson(t, address)
			dav := &listingDAV{entries: []nextcloud.DAVEntry{denseCollectionEntry(folder, "Photos", "1", "one"), photo}, err: test.answer}
			dav.before = func() { person.save(test.address) }
			coordinator, err := newCoordinatorWithBinder(person.repository, person.identities, testDAVBinder{client: dav,
				publish: func(ctx context.Context, transaction pgx.Tx) error {
					return nextcloudsettings.RequireAddress(ctx, transaction, address)
				}}, CoordinatorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			grant, err := coordinator.CreateGrant(ctx, person.session, CreateGrantInput{
				ConnectorAccountID: person.accountID, LibraryID: person.libraryID, RootPath: folder,
			}, "nextcloud-change")
			if err != nil {
				t.Fatal(err)
			}

			if _, err := coordinator.ReconcileBatch(ctx, person.session, grant.Grant.ID, "nextcloud-change"); !errors.Is(err, test.want) {
				t.Fatalf("ReconcileBatch() = %v, want %v", err, test.want)
			}
			var photos int
			var accountState, folderState string
			if err := person.pool.QueryRow(ctx, `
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
			person.save(address)
			if due, err := coordinator.ScheduleReconciliations(ctx, time.Hour, 10); err != nil || due.Eligible != 1 {
				t.Fatalf("ScheduleReconciliations() after switching on again = %+v, %v, want the folder", due, err)
			}
		})
	}
}

// connectedPerson is an administrator with a library and a Nextcloud account.
type connectedPerson struct {
	pool       *pgxpool.Pool
	identities *identity.Repository
	repository *Repository
	session    identity.Session
	accountID  string
	libraryID  string
	save       func(address string)
}

func connectPerson(t *testing.T, address string) connectedPerson {
	t.Helper()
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
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	chosen := nextcloudsettings.New(settings.NewRecords(pool), identities)
	return connectedPerson{
		pool: pool, identities: identities, repository: repository, session: session,
		accountID: account.ID, libraryID: fixture.LibraryID,
		save: func(address string) {
			t.Helper()
			if _, err := chosen.SaveServer(ctx, settings.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: "nextcloud-change"},
				nextcloudsettings.Server{URL: address}); err != nil {
				t.Error(err)
			}
		},
	}
}

// An administrator can save another address while one of their own uploads is
// being recorded. The upload has locked the setting and goes on to lock its
// owner, which the change of the address already holds.
func TestSavingTheAddressDoesNotWaitForAnUploadThatWaitsForIt(t *testing.T) {
	const address = "https://cloud.example.test"
	person := connectPerson(t, address)
	// PostgreSQL would otherwise end a deadlock, and both would be repeated.
	if _, err := person.pool.Exec(t.Context(), `DO $$ BEGIN
		EXECUTE format('ALTER DATABASE %I SET deadlock_timeout = ''10min''', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	person.pool.Reset()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	saved := make(chan struct{})
	var once sync.Once
	coordinator, err := newCoordinatorWithBinder(person.repository, person.identities, testDAVBinder{client: &listingDAV{},
		publish: func(ctx context.Context, transaction pgx.Tx) error {
			err := nextcloudsettings.RequireAddress(ctx, transaction, address)
			once.Do(func() {
				go func() {
					defer close(saved)
					person.save("https://new.example.test")
				}()
				waitForALock(t, ctx, person.pool)
			})
			return err
		}}, CoordinatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := coordinator.CreateGrant(ctx, person.session, CreateGrantInput{
		ConnectorAccountID: person.accountID, LibraryID: person.libraryID, RootPath: "/Photos",
	}, "upload-and-change")
	if err != nil {
		t.Fatal(err)
	}
	target, err := coordinator.ResolveNextcloudUploadTarget(ctx, person.session, NextcloudUploadTargetInput{
		DestinationID: nextcloudUploadDestinationPrefix + grant.Grant.ID, RelativeChild: "/", Filename: "a.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := coordinator.nextcloud.Bind(ctx, identity.ConnectorCredential{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ReconcileUploadedNextcloudObject(ctx, person.session, target, VerifiedNextcloudUploadObject{
		Path: target.FinalPath, FileID: "17", ETag: `"one"`, Bytes: 11, MediaType: "image/jpeg", Publication: NextcloudPublication{binding: binding},
	}, "upload-and-change"); err != nil {
		t.Fatalf("record the upload: %v", err)
	}
	<-saved
}

// An upload can be recorded later than it was made, after somebody has changed
// the file or another address was saved. What the server said then is only
// stored if it still holds.
func TestAnEarlierUploadIsLookedUpBeforeItIsRecorded(t *testing.T) {
	person := connectPerson(t, "https://cloud.example.test")
	dav := &uploadedDAV{}
	coordinator, err := newCoordinatorWithBinder(person.repository, person.identities, testDAVBinder{client: dav}, CoordinatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := coordinator.CreateGrant(t.Context(), person.session, CreateGrantInput{
		ConnectorAccountID: person.accountID, LibraryID: person.libraryID, RootPath: "/Photos",
	}, "earlier-upload")
	if err != nil {
		t.Fatal(err)
	}
	target, err := coordinator.ResolveNextcloudUploadTarget(t.Context(), person.session, NextcloudUploadTargetInput{
		DestinationID: nextcloudUploadDestinationPrefix + grant.Grant.ID, RelativeChild: "/", Filename: "a.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	upload := VerifiedNextcloudUploadObject{Path: target.FinalPath, FileID: "17", ETag: `"one"`, Bytes: 11, MediaType: "image/jpeg"}
	uploaded := nextcloud.DAVObjectStat{Path: target.FinalPath, FileID: "17", ETag: `"one"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "RGDNVW"}
	another, edited := uploaded, uploaded
	another.FileID, edited.ETag = "18", `"two"`
	for _, test := range []struct {
		name string
		stat nextcloud.DAVObjectStat
		err  error
		want error
	}{
		{"gone", nextcloud.DAVObjectStat{}, nextcloud.ErrDAVNotFound, ErrChanged},
		{"another file", another, nil, ErrChanged},
		{"edited", edited, nil, ErrChanged},
		{"no answer", nextcloud.DAVObjectStat{}, errors.New("timeout"), ErrRemote},
		{"still there", uploaded, nil, nil},
	} {
		dav.stat, dav.err = test.stat, test.err
		_, err := coordinator.ReconcileUploadedNextcloudObject(t.Context(), person.session, target, upload, "earlier-upload")
		if !errors.Is(err, test.want) {
			t.Fatalf("%s: ReconcileUploadedNextcloudObject() = %v, want %v", test.name, err, test.want)
		}
		var photos int
		if err := person.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.source_objects`).Scan(&photos); err != nil {
			t.Fatal(err)
		}
		if (photos == 1) != (test.want == nil) {
			t.Fatalf("%s: %d photos are recorded", test.name, photos)
		}
	}
}

// uploadedDAV is a Nextcloud that somebody has uploaded a file to.
type uploadedDAV struct {
	davClient
	stat nextcloud.DAVObjectStat
	err  error
}

func (dav *uploadedDAV) StatDAVObject(_ context.Context, _, _ string, _ []byte, request nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error) {
	if dav.err == nil && request.Path != dav.stat.Path {
		return nextcloud.DAVObjectStat{}, nextcloud.ErrDAVNotFound
	}
	return dav.stat, dav.err
}

// waitForALock waits until some statement in the database waits for a lock.
func waitForALock(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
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
