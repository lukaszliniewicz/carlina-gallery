package database

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestInspectSetupTopology(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		reader           *topologyReaderStub
		wantStatus       SetupTopologyStatus
		wantChecks       map[SetupTopologyCheckCode]SetupTopologyCheck
		redactedFragment string
	}{
		{
			name:       "healthy fixed topology",
			reader:     healthyTopologyReader(),
			wantStatus: SetupTopologyStatusPass,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckPostgreSQLMajor: {Code: SetupTopologyCheckPostgreSQLMajor, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExact},
				SetupTopologyCheckSessionUser:     {Code: SetupTopologyCheckSessionUser, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckCurrentUser:     {Code: SetupTopologyCheckCurrentUser, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckCurrentDatabase: {Code: SetupTopologyCheckCurrentDatabase, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckRoleLogin:       {Code: SetupTopologyCheckRoleLogin, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleSuperuser:   {Code: SetupTopologyCheckRoleSuperuser, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactDisabled},
				SetupTopologyCheckRoleReplication: {Code: SetupTopologyCheckRoleReplication, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactDisabled},
				SetupTopologyCheckRoleMembership:  {Code: SetupTopologyCheckRoleMembership, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactDisabled},
				SetupTopologyCheckDatabaseOwner:   {Code: SetupTopologyCheckDatabaseOwner, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckVectorExtension: {Code: SetupTopologyCheckVectorExtension, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactInstalled},
			},
		},
		{
			name: "mismatches including set role session",
			reader: &topologyReaderStub{
				session: topologySession{serverVersionNum: 170000, sessionUser: "operator", currentUser: SetupTopologyApplicationRole, currentDatabase: "other"},
				role:    topologyRole{login: false, superuser: true, createDB: true, createRole: true, replication: true, bypassRLS: true, membership: true}, roleFound: true,
				database: topologyDatabase{allowConnections: false, isTemplate: true, owner: "operator"}, databaseFound: true,
				extensions: []string{"postgis"},
			},
			wantStatus: SetupTopologyStatusFail,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckPostgreSQLMajor:  {Code: SetupTopologyCheckPostgreSQLMajor, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMismatch},
				SetupTopologyCheckSessionUser:      {Code: SetupTopologyCheckSessionUser, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMismatch},
				SetupTopologyCheckCurrentUser:      {Code: SetupTopologyCheckCurrentUser, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckCurrentDatabase:  {Code: SetupTopologyCheckCurrentDatabase, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMismatch},
				SetupTopologyCheckRoleLogin:        {Code: SetupTopologyCheckRoleLogin, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactDisabled},
				SetupTopologyCheckRoleSuperuser:    {Code: SetupTopologyCheckRoleSuperuser, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleCreateDB:     {Code: SetupTopologyCheckRoleCreateDB, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleCreateRole:   {Code: SetupTopologyCheckRoleCreateRole, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleReplication:  {Code: SetupTopologyCheckRoleReplication, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleBypassRLS:    {Code: SetupTopologyCheckRoleBypassRLS, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckRoleMembership:   {Code: SetupTopologyCheckRoleMembership, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckDatabaseConnect:  {Code: SetupTopologyCheckDatabaseConnect, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactDisabled},
				SetupTopologyCheckDatabaseTemplate: {Code: SetupTopologyCheckDatabaseTemplate, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactEnabled},
				SetupTopologyCheckDatabaseOwner:    {Code: SetupTopologyCheckDatabaseOwner, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMismatch},
				SetupTopologyCheckVectorExtension:  {Code: SetupTopologyCheckVectorExtension, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMissing},
			},
		},
		{
			name: "current user mismatch",
			reader: &topologyReaderStub{
				session:       topologySession{serverVersionNum: SetupTopologyPostgreSQLMajor * 10000, sessionUser: SetupTopologyApplicationRole, currentUser: "operator", currentDatabase: SetupTopologyApplicationDatabase},
				role:          healthyTopologyRole(),
				roleFound:     true,
				database:      healthyTopologyDatabase(),
				databaseFound: true,
				extensions:    []string{"vector", "postgis"},
			},
			wantStatus: SetupTopologyStatusFail,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckSessionUser: {Code: SetupTopologyCheckSessionUser, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactExpected},
				SetupTopologyCheckCurrentUser: {Code: SetupTopologyCheckCurrentUser, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMismatch},
			},
		},
		{
			name: "missing role and database",
			reader: &topologyReaderStub{
				session:    healthyTopologySession(),
				extensions: []string{"vector", "postgis"},
			},
			wantStatus: SetupTopologyStatusFail,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckRoleExists:     {Code: SetupTopologyCheckRoleExists, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMissing},
				SetupTopologyCheckRoleLogin:      {Code: SetupTopologyCheckRoleLogin, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMissing},
				SetupTopologyCheckDatabaseExists: {Code: SetupTopologyCheckDatabaseExists, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMissing},
				SetupTopologyCheckDatabaseOwner:  {Code: SetupTopologyCheckDatabaseOwner, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactMissing},
			},
		},
		{
			name: "query errors are closed and redacted",
			reader: &topologyReaderStub{
				sessionErr:    errors.New("server denied SELECT current_user for postgresql://leaked:secret@example.test/private"),
				roleErr:       errors.New("role query leaked server message"),
				databaseErr:   errors.New("database query leaked server message"),
				extensionsErr: errors.New("extension query leaked server message"),
			},
			wantStatus: SetupTopologyStatusBlocked,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckSessionUser:      {Code: SetupTopologyCheckSessionUser, Status: SetupTopologyStatusBlocked, Fact: SetupTopologyFactUnavailable},
				SetupTopologyCheckRoleExists:       {Code: SetupTopologyCheckRoleExists, Status: SetupTopologyStatusBlocked, Fact: SetupTopologyFactUnavailable},
				SetupTopologyCheckDatabaseExists:   {Code: SetupTopologyCheckDatabaseExists, Status: SetupTopologyStatusBlocked, Fact: SetupTopologyFactUnavailable},
				SetupTopologyCheckVectorExtension:  {Code: SetupTopologyCheckVectorExtension, Status: SetupTopologyStatusBlocked, Fact: SetupTopologyFactUnavailable},
				SetupTopologyCheckPostGISExtension: {Code: SetupTopologyCheckPostGISExtension, Status: SetupTopologyStatusBlocked, Fact: SetupTopologyFactUnavailable},
			},
			redactedFragment: "leaked",
		},
		{
			name: "duplicate extension fails closed",
			reader: &topologyReaderStub{
				session:       healthyTopologySession(),
				role:          healthyTopologyRole(),
				roleFound:     true,
				database:      healthyTopologyDatabase(),
				databaseFound: true,
				extensions:    []string{"vector", "vector", "postgis"},
			},
			wantStatus: SetupTopologyStatusFail,
			wantChecks: map[SetupTopologyCheckCode]SetupTopologyCheck{
				SetupTopologyCheckVectorExtension:  {Code: SetupTopologyCheckVectorExtension, Status: SetupTopologyStatusFail, Fact: SetupTopologyFactDuplicate},
				SetupTopologyCheckPostGISExtension: {Code: SetupTopologyCheckPostGISExtension, Status: SetupTopologyStatusPass, Fact: SetupTopologyFactInstalled},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), topologyContextKey{}, test.name)
			report := inspectSetupTopology(ctx, test.reader)
			if report.Status != test.wantStatus {
				t.Fatalf("report status = %q, want %q", report.Status, test.wantStatus)
			}
			if report.Healthy() != (test.wantStatus == SetupTopologyStatusPass) {
				t.Fatalf("Healthy() = %t for status %q", report.Healthy(), report.Status)
			}
			assertCompleteTopologyReport(t, report)
			for code, want := range test.wantChecks {
				if got := topologyCheck(report, code); got != want {
					t.Errorf("check %s = %+v, want %+v", code, got, want)
				}
			}
			if !test.reader.usedOnlyContext(ctx) {
				t.Fatal("reader did not receive the caller context for every query")
			}
			if test.redactedFragment != "" && strings.Contains(string(report.Status)+topologyChecksString(report.Checks), test.redactedFragment) {
				t.Fatalf("report exposed %q: %+v", test.redactedFragment, report)
			}
		})
	}
}

func TestInspectSetupTopologyNilInputsAreBlocked(t *testing.T) {
	t.Parallel()

	//lint:ignore SA1012 A nil context is the fail-closed contract under test.
	nilContextReport := inspectSetupTopology(nil, healthyTopologyReader())
	for _, report := range []SetupTopologyReport{
		InspectSetupTopology(context.Background(), nil),
		nilContextReport,
		inspectSetupTopology(context.Background(), nil),
	} {
		if report.Status != SetupTopologyStatusBlocked || report.Healthy() {
			t.Fatalf("nil input report = %+v, want complete blocked report", report)
		}
		assertCompleteTopologyReport(t, report)
		for _, check := range report.Checks {
			if check.Status != SetupTopologyStatusBlocked || check.Fact != SetupTopologyFactUnavailable {
				t.Fatalf("nil input check = %+v, want blocked unavailable", check)
			}
		}
	}
}

type topologyContextKey struct{}

type topologyReaderStub struct {
	session       topologySession
	sessionErr    error
	role          topologyRole
	roleFound     bool
	roleErr       error
	database      topologyDatabase
	databaseFound bool
	databaseErr   error
	extensions    []string
	extensionsErr error
	contexts      []context.Context
}

func (reader *topologyReaderStub) Session(ctx context.Context) (topologySession, error) {
	reader.contexts = append(reader.contexts, ctx)
	return reader.session, reader.sessionErr
}

func (reader *topologyReaderStub) Role(ctx context.Context, name string) (topologyRole, bool, error) {
	reader.contexts = append(reader.contexts, ctx)
	if name != SetupTopologyApplicationRole {
		return topologyRole{}, false, errors.New("unexpected role")
	}
	return reader.role, reader.roleFound, reader.roleErr
}

func (reader *topologyReaderStub) Database(ctx context.Context, name string) (topologyDatabase, bool, error) {
	reader.contexts = append(reader.contexts, ctx)
	if name != SetupTopologyApplicationDatabase {
		return topologyDatabase{}, false, errors.New("unexpected database")
	}
	return reader.database, reader.databaseFound, reader.databaseErr
}

func (reader *topologyReaderStub) Extensions(ctx context.Context, names []string) ([]string, error) {
	reader.contexts = append(reader.contexts, ctx)
	if strings.Join(names, ",") != "vector,postgis" {
		return nil, errors.New("unexpected extensions")
	}
	return reader.extensions, reader.extensionsErr
}

func (reader *topologyReaderStub) usedOnlyContext(want context.Context) bool {
	if len(reader.contexts) != 4 {
		return false
	}
	for _, got := range reader.contexts {
		if got != want {
			return false
		}
	}
	return true
}

func healthyTopologyReader() *topologyReaderStub {
	return &topologyReaderStub{
		session:       healthyTopologySession(),
		role:          healthyTopologyRole(),
		roleFound:     true,
		database:      healthyTopologyDatabase(),
		databaseFound: true,
		extensions:    []string{"vector", "postgis"},
	}
}

func healthyTopologySession() topologySession {
	return topologySession{
		serverVersionNum: SetupTopologyPostgreSQLMajor * 10000,
		sessionUser:      SetupTopologyApplicationRole,
		currentUser:      SetupTopologyApplicationRole,
		currentDatabase:  SetupTopologyApplicationDatabase,
	}
}

func healthyTopologyRole() topologyRole {
	return topologyRole{login: true}
}

func healthyTopologyDatabase() topologyDatabase {
	return topologyDatabase{allowConnections: true, owner: SetupTopologyApplicationRole}
}

func assertCompleteTopologyReport(t *testing.T, report SetupTopologyReport) {
	t.Helper()
	if len(report.Checks) != len(setupTopologyCheckOrder) {
		t.Fatalf("len(checks) = %d, want %d", len(report.Checks), len(setupTopologyCheckOrder))
	}
	for index, code := range setupTopologyCheckOrder {
		if report.Checks[index].Code != code {
			t.Fatalf("check[%d] code = %q, want %q", index, report.Checks[index].Code, code)
		}
	}
}

func topologyCheck(report SetupTopologyReport, code SetupTopologyCheckCode) SetupTopologyCheck {
	for _, check := range report.Checks {
		if check.Code == code {
			return check
		}
	}
	return SetupTopologyCheck{}
}

func topologyChecksString(checks []SetupTopologyCheck) string {
	var builder strings.Builder
	for _, check := range checks {
		builder.WriteString(string(check.Code))
		builder.WriteString(string(check.Status))
		builder.WriteString(string(check.Fact))
	}
	return builder.String()
}
