//go:build integration

package identity

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

func (test *accountsTest) connect(t *testing.T, session Session, name string, days int) (Program, string) {
	t.Helper()
	program, key, err := test.ConnectProgram(t.Context(), session, name, []Scope{ScopePictures, ScopeView, ScopeView}, days, "test")
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	return program, key
}

func (test *accountsTest) wantKey(t *testing.T, what, key string, want bool) {
	t.Helper()
	if _, err := test.ResolveKey(t.Context(), key, ""); (err == nil) != want || err != nil && !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("%s: %v, want the key to work: %t", what, err, want)
	}
}

func (test *accountsTest) allow(t *testing.T, user User, allowed bool) {
	t.Helper()
	if err := test.AllowPrograms(t.Context(), test.ada(t), user.ID, allowed, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestSomebodyConnectsAProgram(t *testing.T) {
	test := newAccountsTest(t)
	here := test.signIn(t, "bea", firstPassword, "here").Session
	if _, _, err := test.ConnectProgram(t.Context(), here, "Claude", []Scope{ScopeView}, 90, "test"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("before an administrator allows it: %v", err)
	}
	test.allow(t, test.bea, true)
	for what, wrong := range map[string]struct {
		name   string
		scopes []Scope
		days   int
	}{
		"no name":                           {" ", []Scope{ScopeView}, 90},
		"a long name":                       {strings.Repeat("ł", 101), []Scope{ScopeView}, 90},
		"nothing that it may do":            {"Claude", nil, 90},
		"something that is not there":       {"Claude", []Scope{"everything"}, 90},
		"what only an administrator may do": {"Claude", []Scope{ScopeView, ScopeAdminRead}, 90},
		"more than a year":                  {"Claude", []Scope{ScopeView}, 366},
		"less than a day":                   {"Claude", []Scope{ScopeView}, -1},
	} {
		if _, _, err := test.ConnectProgram(t.Context(), here, wrong.name, wrong.scopes, wrong.days, "test"); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("with %s: %v", what, err)
		}
	}

	program, key := test.connect(t, here, " Claude ", 0)
	if program.Name != "Claude" || !slices.Equal(program.Scopes, []Scope{ScopeView, ScopePictures}) || !program.Ends.Equal(test.now.Add(90*day)) ||
		!strings.HasPrefix(key, "cg_") {
		t.Fatalf("the program is %+v", program)
	}
	list := func() []Program {
		t.Helper()
		programs, err := test.Programs(t.Context(), here)
		if err != nil {
			t.Fatal(err)
		}
		return programs
	}
	if programs := list(); len(programs) != 1 || programs[0].ID != program.ID || programs[0].Used != nil || programs[0].Client != "" || !programs[0].Ends.Equal(program.Ends) {
		t.Fatalf("the list is %+v", programs)
	}

	test.now = test.now.Add(time.Second)
	session, err := test.ResolveKey(t.Context(), key, "claude-code 2.3")
	if err != nil || session.ID != program.ID || session.User.ID != test.bea.ID || session.Program == nil || session.Program.Name != "Claude" ||
		!slices.Equal(session.Program.Scopes, program.Scopes) {
		t.Fatalf("the session of the program is %+v, %v", session, err)
	}
	first := test.now
	if programs := list(); programs[0].Used == nil || !programs[0].Used.Equal(first) || programs[0].Client != "claude-code 2.3" {
		t.Fatalf("after the first use: %+v", programs)
	}
	test.now = test.now.Add(time.Second)
	test.wantKey(t, "a second later", key, true)
	if programs := list(); !programs[0].Used.Equal(first) {
		t.Errorf("each use is written: %+v", programs)
	}

	// Each of them only opens its own door.
	if _, err := test.ResolveSession(t.Context(), key); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("a key as a browser: %v", err)
	}
	if _, err := test.ResolveSession(t.Context(), strings.TrimPrefix(key, "cg_")); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("a part of a key as a browser: %v", err)
	}
	browser := test.signIn(t, "bea", firstPassword, "phone")
	for _, token := range []string{browser.Token, "cg_" + browser.Token, "", "cg_"} {
		test.wantKey(t, "the token of a browser", token, false)
	}
	var kept int
	if err := test.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM (SELECT s::text AS line FROM carlina.sessions AS s UNION ALL SELECT p::text FROM carlina.programs AS p
			UNION ALL SELECT a::text FROM carlina.audit_events AS a) AS lines WHERE line LIKE '%' || $1 || '%'`,
		strings.TrimPrefix(key, "cg_")).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("the key itself is kept in %d places, %v", kept, err)
	}
}

func TestTheKeyOfAProgramEnds(t *testing.T) {
	test := newAccountsTest(t)
	test.allow(t, test.bea, true)
	here := test.signIn(t, "bea", firstPassword, "here").Session

	_, unused := test.connect(t, here, "Nobody uses it", 30)
	test.now = test.now.Add(29 * day)
	test.wantKey(t, "after 29 days without use", unused, true)
	test.now = test.now.Add(day)
	test.wantKey(t, "after 30 days", unused, false)
	here = test.signIn(t, "bea", firstPassword, "here").Session

	program, key := test.connect(t, here, "Disconnected", 90)
	_, other := test.connect(t, here, "Another", 90)
	foreign := test.signIn(t, "ada", firstPassword, "").Session
	if err := test.DisconnectProgram(t.Context(), foreign, program.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "after somebody else has disconnected it", key, true)
	gone := test.signIn(t, "bea", firstPassword, "lost phone").Session
	if err := test.RevokeSession(t.Context(), gone, "logout", "test"); err != nil {
		t.Fatal(err)
	}
	if err := test.DisconnectProgram(t.Context(), gone, program.ID, "test"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disconnected with a session that has ended: %v", err)
	}
	test.wantKey(t, "after somebody has tried with a session that has ended", key, true)
	for range 2 {
		if err := test.DisconnectProgram(t.Context(), here, program.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	test.wantKey(t, "after it was disconnected", key, false)
	test.wantKey(t, "the other one", other, true)

	if err := test.SetPassword(t.Context(), foreign, test.bea.ID, []byte(secondPassword), "test"); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "after an administrator has set a password", other, false)
	here = test.signIn(t, "bea", secondPassword, "here").Session
	_, key = test.connect(t, here, "Third", 90)
	if err := test.ChangePassword(t.Context(), here, []byte(secondPassword), []byte(firstPassword), "test"); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "after a new password", key, false)

	_, key = test.connect(t, here, "Fourth", 90)
	test.allow(t, test.bea, false)
	test.wantKey(t, "after programs are not allowed any more", key, false)
	test.allow(t, test.bea, true)
	test.wantKey(t, "after they are allowed again", key, false)

	_, key = test.connect(t, here, "Fifth", 90)
	if err := test.DisableUser(t.Context(), test.ada(t), test.bea.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "of an account that is switched off", key, false)
	if err := test.EnableUser(t.Context(), foreign, test.bea.ID, "test"); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "of an account that is switched on again", key, false)

	// Those that have ended stay in the list, until the person takes them away.
	here = test.signIn(t, "bea", firstPassword, "here").Session
	programs, err := test.Programs(t.Context(), here)
	if err != nil || len(programs) != 5 {
		t.Fatalf("the list is %+v, %v", programs, err)
	}
	for _, program := range programs {
		if program.Name == "Disconnected" || program.Ends.After(test.now) {
			t.Errorf("in the list: %+v", program)
		}
		if err := test.DisconnectProgram(t.Context(), here, program.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if programs, err := test.Programs(t.Context(), here); err != nil || len(programs) != 0 {
		t.Errorf("after taking them away: %+v, %v", programs, err)
	}
}

func TestAnAdministratorMayAlwaysConnectPrograms(t *testing.T) {
	test := newAccountsTest(t)
	here := test.signIn(t, "ada", firstPassword, "here").Session
	if !here.User.Programs || test.bea.Programs {
		t.Fatalf("Ada may connect programs: %t, Bea: %t", here.User.Programs, test.bea.Programs)
	}
	_, key, err := test.ConnectProgram(t.Context(), here, "Claude", Scopes, 365, "test")
	if err != nil {
		t.Fatal(err)
	}
	test.allow(t, test.admin, false)
	test.wantKey(t, "of an administrator", key, true)
	if err := test.AllowPrograms(t.Context(), Session{User: test.bea}, test.bea.ID, true, "test"); !errors.Is(err, ErrForbidden) {
		t.Errorf("Bea allows it herself: %v", err)
	}
	test.allow(t, test.bea, true)
	users, err := test.ListUsers(t.Context(), test.admin.ID)
	if err != nil || len(users) != 2 || !users[0].Programs || !users[1].Programs {
		t.Errorf("the people are %+v, %v", users, err)
	}
	// Whoever is no administrator any more needs the permission.
	if _, err := test.pool.Exec(t.Context(), `UPDATE carlina.users SET system_role = 'user' WHERE user_id = $1::uuid`, test.admin.ID); err != nil {
		t.Fatal(err)
	}
	test.wantKey(t, "of somebody who was one", key, false)
}

func TestProgramsAreNoDevices(t *testing.T) {
	test := newAccountsTest(t)
	test.allow(t, test.bea, true)
	here := test.signIn(t, "bea", firstPassword, "here").Session
	program, key := test.connect(t, here, "Claude", 90)
	devices, err := test.Devices(t.Context(), here)
	if err != nil || len(devices) != 1 || !devices[0].Current {
		t.Fatalf("the devices are %+v, %v", devices, err)
	}
	for _, device := range []string{"", program.ID} {
		if err := test.SignOut(t.Context(), here, device, "test"); err != nil {
			t.Fatal(err)
		}
	}
	test.wantKey(t, "after signing out all other devices", key, true)
}
