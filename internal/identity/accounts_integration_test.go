//go:build integration

package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

const (
	firstPassword  = "the first long password"
	secondPassword = "the second long password"
)

type accountsTest struct {
	*Repository
	now   time.Time
	admin User
	bea   User
}

func newAccountsTest(t *testing.T) *accountsTest {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hasher, err := NewArgon2idHasher(Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool, hasher, SessionPolicy{
		IdleTimeout: 24 * time.Hour, AbsoluteTimeout: 48 * time.Hour,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	test := &accountsTest{Repository: repository, now: time.Now().UTC().Truncate(time.Second)}
	repository.now = func() time.Time { return test.now }
	if test.admin, err = repository.BootstrapAdmin(t.Context(), BootstrapInput{Username: "ada", DisplayName: "Ada", Password: []byte(firstPassword)}, "test"); err != nil {
		t.Fatal(err)
	}
	if test.bea, err = repository.CreateLocalUser(t.Context(), test.ada(t), CreateLocalUserInput{
		Username: "bea", DisplayName: "Bea", Password: []byte(firstPassword)}, "test"); err != nil {
		t.Fatal(err)
	}
	return test
}

func (test *accountsTest) signIn(t *testing.T, username, password, browser string) IssuedSession {
	t.Helper()
	issued, err := test.AuthenticateLocal(t.Context(), username, []byte(password), browser, "test")
	if err != nil {
		t.Fatalf("%s cannot sign in with %q: %v", username, password, err)
	}
	return issued
}

// ada is the administrator with a new session.
func (test *accountsTest) ada(t *testing.T) Session {
	t.Helper()
	return test.signIn(t, "ada", firstPassword, "").Session
}

// library is a library with these owners.
func (test *accountsTest) library(t *testing.T, owners ...string) (libraryID string) {
	t.Helper()
	if err := test.pool.QueryRow(t.Context(), `
		WITH store AS (INSERT INTO carlina.stores (backend_key, kind) VALUES ('shared', 'local') RETURNING store_id)
		INSERT INTO carlina.libraries (library_key, name, original_store_id) SELECT 'shared', 'Shared', store_id FROM store
		RETURNING library_id::text`).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := test.pool.Exec(t.Context(), `
		INSERT INTO carlina.library_memberships (library_id, user_id, role)
		SELECT $1::uuid, unnest($2::uuid[]), 'owner'`, libraryID, owners); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func (test *accountsTest) wantRefused(t *testing.T, username, password string) {
	t.Helper()
	if _, err := test.AuthenticateLocal(t.Context(), username, []byte(password), "", "test"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("%s with %q: %v, want it refused", username, password, err)
	}
}

func (test *accountsTest) wantSignedIn(t *testing.T, want bool, sessions ...IssuedSession) {
	t.Helper()
	for index, issued := range sessions {
		if _, err := test.ResolveSession(t.Context(), issued.Token); (err == nil) != want {
			t.Fatalf("session %d: %v, want it signed in: %t", index, err, want)
		}
	}
}

func TestSomebodyChangesTheirPassword(t *testing.T) {
	test := newAccountsTest(t)
	here, phone, other := test.signIn(t, "bea", firstPassword, "here"), test.signIn(t, "bea", firstPassword, "phone"), test.signIn(t, "ada", firstPassword, "")
	if err := test.ChangePassword(t.Context(), here.Session, []byte("a wrong long password"), []byte(secondPassword), "test"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("with a wrong password: %v", err)
	}
	if err := test.ChangePassword(t.Context(), here.Session, []byte(firstPassword), []byte("short"), "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("to a short password: %v", err)
	}
	test.wantSignedIn(t, true, here, phone)
	if err := test.ChangePassword(t.Context(), here.Session, []byte(firstPassword), []byte(secondPassword), "test"); err != nil {
		t.Fatal(err)
	}
	test.wantSignedIn(t, true, here, other)
	test.wantSignedIn(t, false, phone)
	test.wantRefused(t, "bea", firstPassword)
	test.signIn(t, "bea", secondPassword, "")
	test.signIn(t, "ada", firstPassword, "")
}

// Whoever has found an open browser could otherwise try passwords without end.
func TestWrongPasswordsCountWhenChangingOne(t *testing.T) {
	test := newAccountsTest(t)
	here := test.signIn(t, "bea", firstPassword, "")
	for range 3 {
		if err := test.ChangePassword(t.Context(), here.Session, []byte("a wrong long password"), []byte(secondPassword), "test"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	if err := test.ChangePassword(t.Context(), here.Session, []byte(firstPassword), []byte(secondPassword), "test"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("right after three wrong ones: %v", err)
	}
	test.now = test.now.Add(time.Second)
	if err := test.ChangePassword(t.Context(), here.Session, []byte(firstPassword), []byte(secondPassword), "test"); err != nil {
		t.Fatalf("a second later: %v", err)
	}
}

// Whoever tries passwords on the sign-in page must not keep the person who is
// signed in from choosing another one.
func TestSomebodySignedInDoesNotWaitForOthers(t *testing.T) {
	test := newAccountsTest(t)
	here, there := test.signIn(t, "bea", firstPassword, ""), test.signIn(t, "bea", firstPassword, "")
	for range 5 {
		test.wantRefused(t, "bea", "a wrong long password")
	}
	for range 3 {
		if err := test.ChangePassword(t.Context(), there.Session, []byte("a wrong long password"), []byte(secondPassword), "test"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	if err := test.ChangePassword(t.Context(), here.Session, []byte(firstPassword), []byte(secondPassword), "test"); err != nil {
		t.Fatalf("with the right password, while others try: %v", err)
	}
	test.signIn(t, "bea", secondPassword, "")
}

// A request can wait between the check of its session and what it changes.
func TestNothingChangesForASessionThatHasEnded(t *testing.T) {
	test := newAccountsTest(t)
	ada, bea, other := test.signIn(t, "ada", firstPassword, ""), test.signIn(t, "bea", firstPassword, ""), test.signIn(t, "bea", firstPassword, "")
	cid, err := test.CreateLocalUser(t.Context(), test.ada(t), CreateLocalUserInput{Username: "cid", DisplayName: "Cid", Password: []byte(firstPassword)}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := test.DisableUser(t.Context(), test.ada(t), cid.ID, "test"); err != nil {
		t.Fatal(err)
	}
	libraryID := test.library(t, test.bea.ID, test.admin.ID)
	for _, ended := range []IssuedSession{ada, bea} {
		if err := test.RevokeSession(t.Context(), ended.Session, "logout", "test"); err != nil {
			t.Fatal(err)
		}
	}
	_, create := test.CreateLocalUser(t.Context(), ada.Session, CreateLocalUserInput{Username: "dee", DisplayName: "Dee", Password: []byte(firstPassword)}, "test")
	_, setMembership := test.SetMembership(t.Context(), ada.Session, libraryID, test.bea.ID, SetMembershipInput{Role: MembershipRoleViewer}, "test")
	for name, err := range map[string]error{
		"create a user":     create,
		"disable a user":    test.DisableUser(t.Context(), ada.Session, test.bea.ID, "test"),
		"allow programs":    test.AllowPrograms(t.Context(), ada.Session, test.bea.ID, true, "test"),
		"set a role":        setMembership,
		"remove a member":   test.RevokeMembership(t.Context(), ada.Session, libraryID, test.bea.ID, "test"),
		"change a password": test.ChangePassword(t.Context(), bea.Session, []byte(firstPassword), []byte(secondPassword), "test"),
		"sign out others":   test.SignOut(t.Context(), bea.Session, "", "test"),
		"set a password":    test.SetPassword(t.Context(), ada.Session, test.bea.ID, []byte(secondPassword), "test"),
		"enable a user":     test.EnableUser(t.Context(), ada.Session, cid.ID, "test"),
	} {
		if !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: %v, want it refused", name, err)
		}
	}
	test.wantSignedIn(t, true, other)
	test.signIn(t, "bea", firstPassword, "")
	test.wantRefused(t, "cid", firstPassword)
	test.wantRefused(t, "dee", firstPassword)
	if memberships, err := test.ListMemberships(t.Context(), test.bea.ID); err != nil || len(memberships) != 1 || memberships[0].Role != MembershipRoleOwner {
		t.Errorf("Bea is in %+v, %v", memberships, err)
	}
}

// Both administrators hold what the other one needs, unless they begin with the same.
func TestTwoAdministratorsChangeEachOther(t *testing.T) {
	test := newAccountsTest(t)
	if _, err := test.pool.Exec(t.Context(), `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, test.bea.ID); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]struct {
		do func(Session, string) error
		// The first one signs the other one out or switches the account off.
		both bool
	}{
		"set a password": {do: func(by Session, whose string) error {
			return test.SetPassword(t.Context(), by, whose, []byte(firstPassword), "test")
		}},
		"switch off": {do: func(by Session, whose string) error { return test.DisableUser(t.Context(), by, whose, "test") }},
		"programs":   {both: true, do: func(by Session, whose string) error { return test.AllowPrograms(t.Context(), by, whose, true, "test") }},
	} {
		for range 8 {
			if _, err := test.pool.Exec(t.Context(), `UPDATE carlina.users SET state = 'active', disabled_at = NULL`); err != nil {
				t.Fatal(err)
			}
			ada := Session{ID: testsupport.SignedIn(t, test.pool, test.admin.ID), User: test.admin}
			bea := Session{ID: testsupport.SignedIn(t, test.pool, test.bea.ID), User: test.bea}
			results := make(chan error, 2)
			go func() { results <- change.do(ada, bea.User.ID) }()
			go func() { results <- change.do(bea, ada.User.ID) }()
			refused := 0
			for range 2 {
				if err := <-results; errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrForbidden) {
					refused++
				} else if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			if refused == 1 == change.both || refused == 2 {
				t.Fatalf("%s: %d of them were refused", name, refused)
			}
		}
	}
}

func TestWrongPasswordsMakeEverybodyWaitButNotForLong(t *testing.T) {
	test := newAccountsTest(t)
	for range 2 {
		test.wantRefused(t, "bea", "a wrong long password")
	}
	for _, wait := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		test.wantRefused(t, "bea", "a wrong long password")
		test.now = test.now.Add(wait*time.Second - time.Millisecond)
		test.wantRefused(t, "bea", firstPassword)
		test.now = test.now.Add(time.Millisecond)
	}
	test.signIn(t, "bea", firstPassword, "")
	for range 2 {
		test.wantRefused(t, "bea", "a wrong long password")
	}
	test.signIn(t, "bea", firstPassword, "")
}

func TestAnAdministratorSetsAPassword(t *testing.T) {
	test := newAccountsTest(t)
	bea := test.signIn(t, "bea", firstPassword, "")
	for range 3 {
		test.wantRefused(t, "bea", "a wrong long password")
	}
	ada := test.ada(t)
	if err := test.SetPassword(t.Context(), bea.Session, test.admin.ID, []byte(secondPassword), "test"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("by somebody who is no administrator: %v", err)
	}
	if err := test.SetPassword(t.Context(), ada, test.admin.ID, []byte(secondPassword), "test"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("for themselves: %v", err)
	}
	if err := test.SetPassword(t.Context(), ada, test.bea.ID, []byte(secondPassword), "test"); err != nil {
		t.Fatal(err)
	}
	test.wantSignedIn(t, false, bea)
	test.signIn(t, "bea", secondPassword, "")
	admin := test.signIn(t, "ada", firstPassword, "")
	if err := test.ResetPassword(t.Context(), " Ada ", []byte(secondPassword), "test"); err != nil {
		t.Fatal(err)
	}
	test.wantSignedIn(t, false, admin)
	test.signIn(t, "ada", secondPassword, "")
	if err := test.ResetPassword(t.Context(), "nobody", []byte(secondPassword), "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("for nobody: %v", err)
	}
}

func TestAnAccountIsSwitchedOnAgain(t *testing.T) {
	test := newAccountsTest(t)
	before, ada := test.signIn(t, "bea", firstPassword, ""), test.ada(t)
	if err := test.EnableUser(t.Context(), ada, test.bea.ID, "test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("one that is on: %v", err)
	}
	if err := test.DisableUser(t.Context(), test.ada(t), test.bea.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.wantRefused(t, "bea", firstPassword)
	test.wantSignedIn(t, false, before)
	if err := test.EnableUser(t.Context(), ada, test.bea.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.wantSignedIn(t, false, before)
	test.signIn(t, "bea", firstPassword, "")
}

func TestSigningOutOtherDevices(t *testing.T) {
	test := newAccountsTest(t)
	other := test.signIn(t, "ada", firstPassword, "of Ada")
	old := test.signIn(t, "bea", firstPassword, "old")
	test.now = test.now.Add(20 * time.Hour)
	here, phone, tablet := test.signIn(t, "bea", firstPassword, "here"), test.signIn(t, "bea", firstPassword, "phone"), test.signIn(t, "bea", firstPassword, "tablet")
	test.now = test.now.Add(5 * time.Hour)
	test.wantSignedIn(t, true, tablet)
	devices := func() (browsers []string) {
		t.Helper()
		list, err := test.Devices(t.Context(), here.Session)
		if err != nil {
			t.Fatal(err)
		}
		for index, device := range list {
			if device.Current != (index == 0) {
				t.Fatalf("the device at hand is not the first one: %+v", list)
			}
			browsers = append(browsers, device.Browser)
		}
		return browsers
	}
	if got := devices(); len(got) != 3 || got[0] != "here" || got[1] != "tablet" || got[2] != "phone" {
		t.Fatalf("the devices are %q", got)
	}
	if err := test.SignOut(t.Context(), here.Session, other.Session.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.now = test.now.Add(-5 * time.Hour)
	test.wantSignedIn(t, true, other, here, phone, tablet, old)
	for range 2 {
		if err := test.SignOut(t.Context(), here.Session, phone.Session.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	test.wantSignedIn(t, false, phone)
	test.wantSignedIn(t, true, other, here, tablet)
	if err := test.SignOut(t.Context(), here.Session, "", "test"); err != nil {
		t.Fatal(err)
	}
	test.wantSignedIn(t, false, tablet, old)
	test.wantSignedIn(t, true, other, here)
}

// Two owners of a library lose their accounts at the same moment, or one of them
// the membership. Somebody who can sign in has to be left.
func TestTheLastTwoOwnersAreNotSwitchedOffTogether(t *testing.T) {
	for name, second := range map[string]func(test *accountsTest, by Session, libraryID, userID string) error{
		"both are switched off": func(test *accountsTest, by Session, _, userID string) error {
			return test.DisableUser(context.Background(), by, userID, "test")
		},
		"one is removed": func(test *accountsTest, by Session, libraryID, userID string) error {
			return test.RevokeMembership(context.Background(), by, libraryID, userID, "test")
		},
	} {
		t.Run(name, func(t *testing.T) {
			test := newAccountsTest(t)
			cem, err := test.CreateLocalUser(t.Context(), test.ada(t), CreateLocalUserInput{
				Username: "cem", DisplayName: "Cem", Password: []byte(firstPassword)}, "test")
			if err != nil {
				t.Fatal(err)
			}
			// Two administrators, because one would have to wait for themselves.
			dee, err := test.CreateLocalUser(t.Context(), test.ada(t), CreateLocalUserInput{
				Username: "dee", DisplayName: "Dee", SystemRole: SystemRoleAdmin, Password: []byte(firstPassword)}, "test")
			if err != nil {
				t.Fatal(err)
			}
			libraryID := test.library(t, test.bea.ID, cem.ID)
			// Both wait for the library, so that neither has a head start.
			busy, err := test.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer busy.Rollback(context.Background()) //nolint:errcheck
			if _, err := busy.Exec(t.Context(), `SELECT FROM carlina.libraries FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			ada, results := test.ada(t), make(chan error, 2)
			byDee := Session{ID: testsupport.SignedIn(t, test.pool, dee.ID), User: dee}
			go func() { results <- test.DisableUser(context.Background(), ada, test.bea.ID, "test") }()
			go func() { results <- second(test, byDee, libraryID, cem.ID) }()
			for waiting := 0; waiting < 2; {
				if len(results) > 0 {
					t.Fatalf("one did not wait for the library: %v", <-results)
				}
				// Within a transaction, PostgreSQL would always give the first answer again.
				if err := test.pool.QueryRow(t.Context(), `
					SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if err := busy.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			first, other := <-results, <-results
			if (first == nil) == (other == nil) || !errors.Is(errors.Join(first, other), ErrConflict) {
				t.Fatalf("the two changes ended with %v and %v, want one of them refused", first, other)
			}
		})
	}
}
