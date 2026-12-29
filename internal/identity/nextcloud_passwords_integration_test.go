//go:build integration

package identity

import (
	"slices"
	"testing"
)

// cloudTest has people who can connect the account of the family in Nextcloud.
type cloudTest struct {
	*accountsTest
	server fixedNextcloudServer
}

func newCloudTest(t *testing.T) *cloudTest {
	t.Helper()
	test := &cloudTest{accountsTest: newAccountsTest(t), server: "https://cloud.example.test"}
	var err error
	if test.credentialCipher, err = NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	return test
}

// connect lets somebody connect the account of the family with an app password that is there
// already, as Nextcloud allows.
func (test *cloudTest) connect(t *testing.T, session Session, password string) (accountID string) {
	t.Helper()
	address := test.server.URL()
	flow, secret, err := test.CreateNextcloudFlow(t.Context(), &session, test.server, address+"/login/v2/flow", address+"/login/v2/poll",
		[]byte("a token for one connection to Nextcloud"), "test")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := test.AcquireNextcloudFlow(t.Context(), &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	account, _, err := test.CompleteNextcloudFlow(t.Context(), test.server, poll, NextcloudAccountInput{
		ServerURL: address, UserID: "family", LoginName: "family"}, []byte(password), "test", "test")
	if err != nil {
		t.Fatalf("connect with %q: %v", password, err)
	}
	return account.ID
}

// wantDeleted checks which old passwords the gallery still wants to delete from Nextcloud.
func (test *cloudTest) wantDeleted(t *testing.T, when string, want ...string) {
	t.Helper()
	var got []string
	old, err := test.LoadRetiredNextcloudCredentials(t.Context(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, credential := range old {
		got = append(got, string(credential.AppPassword))
	}
	unsaved, err := test.LoadPendingNextcloudCredentialCleanups(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, credential := range unsaved {
		got = append(got, string(credential.AppPassword))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s, the gallery wants to delete %q, want %q", when, got, want)
	}
}

func TestAPasswordThatIsUsedAgainIsNotDeleted(t *testing.T) {
	const older, shared, newest = "an older app password", "the app password of all", "the newest app password"
	test := newCloudTest(t)
	ada, bea := test.ada(t), test.signIn(t, "bea", firstPassword, "").Session
	test.connect(t, ada, older)
	account := test.connect(t, ada, shared)
	if err := test.RevokeNextcloudConnector(t.Context(), ada, account, "test"); err != nil {
		t.Fatal(err)
	}
	// Bea has tried it before, and it could not be saved then.
	if err := test.EnqueueNextcloudCredentialCleanup(t.Context(), test.server.URL(), false, "family", []byte(shared), "persistence_failed"); err != nil {
		t.Fatal(err)
	}
	test.wantDeleted(t, "before", older, shared, shared)

	account = test.connect(t, bea, shared)
	test.wantDeleted(t, "after another person has connected the account", older)
	test.connect(t, bea, newest)
	test.wantDeleted(t, "after another password", older, shared)
	test.connect(t, bea, shared)
	test.wantDeleted(t, "after the password from before", older, newest)

	var present string
	if err := test.pool.QueryRow(t.Context(), `
		SELECT credential_id::text FROM carlina.connector_credentials WHERE connector_account_id = $1::uuid AND state = 'active'`, account).Scan(&present); err != nil {
		t.Fatal(err)
	}
	if left, err := test.HasRetiredNextcloudCredentials(t.Context(), account); err != nil || !left {
		t.Fatalf("an old password is left: %t, %v", left, err)
	}
	// Also one that waits for the next attempt is still there.
	old, err := test.LoadRetiredNextcloudCredentials(t.Context(), account, 10)
	if err != nil || len(old) != 1 {
		t.Fatalf("%d old passwords of Bea, %v", len(old), err)
	}
	if err := test.RecordRetiredNextcloudCredentialFailure(t.Context(), old[0].CredentialID); err != nil {
		t.Fatal(err)
	}
	if left, err := test.HasRetiredNextcloudCredentials(t.Context(), account); err != nil || !left {
		t.Fatalf("a password that waits is left: %t, %v", left, err)
	}
	if err := test.MarkRetiredNextcloudCredentialRevoked(t.Context(), old[0].CredentialID); err != nil {
		t.Fatal(err)
	}
	if left, err := test.HasRetiredNextcloudCredentials(t.Context(), account); err != nil || left {
		t.Fatalf("after the last one was deleted, one is left: %t, %v", left, err)
	}
}
