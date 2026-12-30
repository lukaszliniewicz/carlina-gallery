//go:build integration

package identity

import (
	"slices"
	"testing"
	"time"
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

// Nextcloud rejects a password, and before the gallery has written that down, its owner
// connects the account again.
func TestALateRejectionDoesNotStopANewPassword(t *testing.T) {
	test := newCloudTest(t)
	account := test.connect(t, test.ada(t), "the rejected app password")
	var rejected string
	if err := test.pool.QueryRow(t.Context(), `
		SELECT credential_id::text FROM carlina.connector_credentials WHERE state = 'active'`).Scan(&rejected); err != nil {
		t.Fatal(err)
	}
	connecting, err := test.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer connecting.Rollback(t.Context()) //nolint:errcheck
	for _, statement := range []string{
		`UPDATE carlina.connector_accounts SET verified_at = now(), updated_at = now() WHERE connector_account_id = $1::uuid`,
		`UPDATE carlina.connector_credentials SET state = 'superseded', revoked_at = now() WHERE connector_account_id = $1::uuid`,
		`INSERT INTO carlina.connector_credentials (connector_account_id, secret_kind, nonce, ciphertext, state)
			SELECT connector_account_id, secret_kind, nonce, ciphertext, 'active' FROM carlina.connector_credentials WHERE connector_account_id = $1::uuid`,
	} {
		if _, err := connecting.Exec(t.Context(), statement, account); err != nil {
			t.Fatal(err)
		}
	}
	recorded := make(chan error, 1)
	go func() { recorded <- test.RecordRejectedNextcloudPassword(t.Context(), test.server, rejected) }()
	for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
		if len(recorded) > 0 {
			t.Fatalf("the rejection did not wait for the new password: %v", <-recorded)
		}
		if err := test.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	if err := connecting.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-recorded; err != nil {
		t.Fatal(err)
	}
	var state, old string
	if err := test.pool.QueryRow(t.Context(), `
		SELECT account.state, credential.state FROM carlina.connector_accounts AS account
		JOIN carlina.connector_credentials AS credential USING (connector_account_id) WHERE credential.credential_id = $1::uuid`, rejected).Scan(&state, &old); err != nil {
		t.Fatal(err)
	}
	if state != "active" || old != "revoked" {
		t.Errorf("the account is %s and the rejected password %s, want active and revoked", state, old)
	}
}
