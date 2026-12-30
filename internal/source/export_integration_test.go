//go:build integration

package source

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"golang.org/x/sys/unix"
)

// What follows is for the tests in package source_test, which use the workers.

const addressForTest = "https://cloud.example.com"

// NewCoordinatorForTest offers the folder on this server as "photos", and cloud
// as the saved Nextcloud server.
func NewCoordinatorForTest(t *testing.T, pool *pgxpool.Pool, identities *identity.Repository, folder string,
	cloud *FakeNextcloud, admission SourceInputAdmission) *Coordinator {
	t.Helper()
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	saved := func(ctx context.Context, tx pgx.Tx) error {
		return nextcloudsettings.RequireAddress(ctx, tx, addressForTest)
	}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: cloud, publish: saved}, CoordinatorOptions{
		LocalRoots: localRootsForTest(t, folder), ImportLimits: importsettings.New(settings.NewRecords(pool)),
		SourceInputAdmission: admission,
	})
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

// ScanNow looks through all sources until there is nothing left to find out.
func ScanNow(t *testing.T, coordinator *Coordinator) {
	t.Helper()
	if _, err := coordinator.repository.pool.Exec(t.Context(), `
		UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE state = 'active'`); err != nil {
		t.Fatal(err)
	}
	var complaints strings.Builder
	if err := coordinator.RunScans(t.Context(), time.Millisecond, true, &complaints); err != nil || complaints.Len() > 0 {
		t.Fatalf("scan the sources: %v %s", err, &complaints)
	}
}

// CountNow brings the numbers of photos up to date.
func CountNow(t *testing.T, coordinator *Coordinator) {
	t.Helper()
	if err := coordinator.CountPhotos(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// NumbersDoNotLast makes every disk one that gives its files other numbers after a restart.
func NumbersDoNotLast(t *testing.T) {
	before := diskKind
	diskKind = func(int) uint32 { return unix.CIFS_SUPER_MAGIC }
	t.Cleanup(func() { diskKind = before })
}

// WatchAtMost lowers the number of folders that the system lets anybody watch.
func WatchAtMost(t *testing.T, folders int) {
	before := addWatch
	watched := make(map[int]bool)
	addWatch = func(fd int, path string, mask uint32) (int, error) {
		watch, err := before(fd, path, mask)
		if watched[watch] = true; err == nil && len(watched) > folders {
			return 0, unix.ENOSPC
		}
		return watch, err
	}
	t.Cleanup(func() { addWatch = before })
}

// ForbidWatching lets nobody watch this folder, as if the gallery could not read it.
func ForbidWatching(t *testing.T, folder string) {
	before := addWatch
	addWatch = func(fd int, path string, mask uint32) (int, error) {
		if opened, err := os.Readlink(path); err != nil || opened == folder {
			return 0, errors.Join(err, unix.EACCES)
		}
		return before(fd, path, mask)
	}
	t.Cleanup(func() { addWatch = before })
}

// WriteLessPerTransaction makes the transactions of scans small.
func WriteLessPerTransaction(t *testing.T, writes int) {
	before := scanWrites
	scanWrites = writes
	t.Cleanup(func() { scanWrites = before })
}

// anyPassword stands for the passwords of Nextcloud accounts, which a fake
// Nextcloud does not look at.
type anyPassword struct{ pool *pgxpool.Pool }

func (passwords anyPassword) LoadNextcloudCredential(ctx context.Context, _ identity.Session, accountID string) (identity.ConnectorCredential, error) {
	return passwords.LoadNextcloudCredentialForWorker(ctx, accountID)
}

func (passwords anyPassword) LoadNextcloudCredentialForWorker(ctx context.Context, accountID string) (identity.ConnectorCredential, error) {
	credential := identity.ConnectorCredential{LoginName: "person", AppPassword: []byte("an-app-password-0123456789"),
		Account: identity.ConnectorAccount{ID: accountID, Provider: "nextcloud"}}
	err := passwords.pool.QueryRow(ctx, `
		SELECT external_subject, state, updated_at FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid`, accountID).
		Scan(&credential.Account.ExternalSubject, &credential.Account.State, &credential.Account.UpdatedAt)
	return credential, err
}

func (passwords anyPassword) LoadNextcloudCredentialForPinnedMutation(ctx context.Context, accountID, _ string) (identity.ConnectorCredential, error) {
	return passwords.LoadNextcloudCredentialForWorker(ctx, accountID)
}

func (anyPassword) RecordRejectedNextcloudPassword(context.Context, identity.Publication, string) error {
	return nil
}

// ConnectAccountForTest saves the address of a Nextcloud server and connects an
// account of it to the user of the session.
func ConnectAccountForTest(t *testing.T, pool *pgxpool.Pool, session identity.Session) (*identity.Repository, string) {
	t.Helper()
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
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := SignInForTest(t, pool, identities, session)
	if err != nil {
		t.Fatal(err)
	}
	return identities, accountID
}

// SignInForTest connects the one user of the fake Nextcloud to the user of the
// session.
func SignInForTest(t *testing.T, pool *pgxpool.Pool, identities *identity.Repository, session identity.Session) (accountID string, err error) {
	t.Helper()
	ctx := t.Context()
	server := saveNextcloudServer(t, ctx, pool, identities, addressForTest)
	flow, secret, err := identities.CreateNextcloudFlow(ctx, &session, server, addressForTest+"/login/v2/flow", addressForTest+"/login/v2/poll",
		[]byte("a-poll-token-0123456789-0123456789"), "test")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	account, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
		ServerURL: addressForTest, UserID: "person", LoginName: "person",
	}, []byte("an-app-password-0123456789"), "test", "test")
	return account.ID, err
}
