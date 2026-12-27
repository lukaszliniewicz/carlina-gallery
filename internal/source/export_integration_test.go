//go:build integration

package source

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// What follows is for the tests in package source_test, which use the workers.

// NewCoordinatorForTest offers the folder on this server as "photos", and cloud
// as the saved Nextcloud server.
func NewCoordinatorForTest(t *testing.T, pool *pgxpool.Pool, identities *identity.Repository, folder string,
	cloud *FakeNextcloud, admission SourceInputAdmission) *Coordinator {
	t.Helper()
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: cloud}, CoordinatorOptions{
		LocalRoots: localRootsForTest(t, folder), ImportLimits: importsettings.New(settings.NewRecords(pool)),
		SourceInputAdmission: admission,
	})
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

// ConnectAccountForTest saves the address of a Nextcloud server and connects an
// account of it to the user of the session.
func ConnectAccountForTest(t *testing.T, pool *pgxpool.Pool, session identity.Session) (*identity.Repository, string) {
	t.Helper()
	const address = "https://cloud.example.com"
	ctx := t.Context()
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
		[]byte("a-poll-token-0123456789-0123456789"), "test")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	account, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
		ServerURL: address, UserID: "person", LoginName: "person",
	}, []byte("an-app-password-0123456789"), "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	return identities, account.ID
}
