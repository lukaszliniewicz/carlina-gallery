package database

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// SetupTopologyPostgreSQLMajor is the only PostgreSQL major supported by
	// the fixed setup topology.
	SetupTopologyPostgreSQLMajor = 16
	// SetupTopologyApplicationRole is the fixed login role in the immutable
	// setup authority.
	SetupTopologyApplicationRole = "nc-gallery"
	// SetupTopologyApplicationDatabase is the fixed database in the immutable
	// setup authority.
	SetupTopologyApplicationDatabase = "carlina_gallery"
)

// SetupTopologyStatus is the closed outcome of the topology or one check.
type SetupTopologyStatus string

const (
	SetupTopologyStatusPass    SetupTopologyStatus = "pass"
	SetupTopologyStatusFail    SetupTopologyStatus = "fail"
	SetupTopologyStatusBlocked SetupTopologyStatus = "blocked"
)

// SetupTopologyCheckCode identifies one fixed setup-topology requirement.
type SetupTopologyCheckCode string

const (
	SetupTopologyCheckPostgreSQLMajor  SetupTopologyCheckCode = "postgresql_major"
	SetupTopologyCheckSessionUser      SetupTopologyCheckCode = "session_user"
	SetupTopologyCheckCurrentUser      SetupTopologyCheckCode = "current_user"
	SetupTopologyCheckCurrentDatabase  SetupTopologyCheckCode = "current_database"
	SetupTopologyCheckRoleExists       SetupTopologyCheckCode = "role_exists"
	SetupTopologyCheckRoleLogin        SetupTopologyCheckCode = "role_login"
	SetupTopologyCheckRoleSuperuser    SetupTopologyCheckCode = "role_superuser"
	SetupTopologyCheckRoleCreateDB     SetupTopologyCheckCode = "role_createdb"
	SetupTopologyCheckRoleCreateRole   SetupTopologyCheckCode = "role_createrole"
	SetupTopologyCheckRoleReplication  SetupTopologyCheckCode = "role_replication"
	SetupTopologyCheckRoleBypassRLS    SetupTopologyCheckCode = "role_bypassrls"
	SetupTopologyCheckRoleMembership   SetupTopologyCheckCode = "role_membership"
	SetupTopologyCheckDatabaseExists   SetupTopologyCheckCode = "database_exists"
	SetupTopologyCheckDatabaseConnect  SetupTopologyCheckCode = "database_connect"
	SetupTopologyCheckDatabaseTemplate SetupTopologyCheckCode = "database_template"
	SetupTopologyCheckDatabaseOwner    SetupTopologyCheckCode = "database_owner"
	SetupTopologyCheckVectorExtension  SetupTopologyCheckCode = "extension_vector"
	SetupTopologyCheckPostGISExtension SetupTopologyCheckCode = "extension_postgis"
)

var setupTopologyCheckOrder = []SetupTopologyCheckCode{
	SetupTopologyCheckPostgreSQLMajor,
	SetupTopologyCheckSessionUser,
	SetupTopologyCheckCurrentUser,
	SetupTopologyCheckCurrentDatabase,
	SetupTopologyCheckRoleExists,
	SetupTopologyCheckRoleLogin,
	SetupTopologyCheckRoleSuperuser,
	SetupTopologyCheckRoleCreateDB,
	SetupTopologyCheckRoleCreateRole,
	SetupTopologyCheckRoleReplication,
	SetupTopologyCheckRoleBypassRLS,
	SetupTopologyCheckRoleMembership,
	SetupTopologyCheckDatabaseExists,
	SetupTopologyCheckDatabaseConnect,
	SetupTopologyCheckDatabaseTemplate,
	SetupTopologyCheckDatabaseOwner,
	SetupTopologyCheckVectorExtension,
	SetupTopologyCheckPostGISExtension,
}

// SetupTopologyFact is a closed, redacted explanation for a check outcome.
type SetupTopologyFact string

const (
	SetupTopologyFactExact       SetupTopologyFact = "exact"
	SetupTopologyFactExpected    SetupTopologyFact = "expected"
	SetupTopologyFactPresent     SetupTopologyFact = "present"
	SetupTopologyFactEnabled     SetupTopologyFact = "enabled"
	SetupTopologyFactDisabled    SetupTopologyFact = "disabled"
	SetupTopologyFactInstalled   SetupTopologyFact = "installed"
	SetupTopologyFactMismatch    SetupTopologyFact = "mismatch"
	SetupTopologyFactMissing     SetupTopologyFact = "missing"
	SetupTopologyFactDuplicate   SetupTopologyFact = "duplicate"
	SetupTopologyFactUnavailable SetupTopologyFact = "unavailable"
)

// SetupTopologyCheck is one deterministic, non-sensitive topology result.
// It never contains a database error, query, DSN, server version, or observed
// role/database name.
type SetupTopologyCheck struct {
	Code   SetupTopologyCheckCode `json:"code"`
	Status SetupTopologyStatus    `json:"status"`
	Fact   SetupTopologyFact      `json:"fact"`
}

// SetupTopologyReport proves whether the connection and server catalogs match
// the fixed PostgreSQL setup topology. Its contents are safe to display.
type SetupTopologyReport struct {
	Status SetupTopologyStatus  `json:"status"`
	Checks []SetupTopologyCheck `json:"checks"`
}

// Healthy reports whether every fixed topology requirement passed.
func (report SetupTopologyReport) Healthy() bool {
	return report.Status == SetupTopologyStatusPass
}

// InspectSetupTopology reads the fixed setup topology through an existing pool.
// It only issues SELECT queries and always returns a complete redacted report.
func InspectSetupTopology(ctx context.Context, pool *pgxpool.Pool) SetupTopologyReport {
	if ctx == nil || pool == nil {
		return unavailableSetupTopologyReport()
	}
	return inspectSetupTopology(ctx, pgxTopologyReader{queryer: pool})
}

type topologyReader interface {
	Session(context.Context) (topologySession, error)
	Role(context.Context, string) (topologyRole, bool, error)
	Database(context.Context, string) (topologyDatabase, bool, error)
	Extensions(context.Context, []string) ([]string, error)
}

type topologySession struct {
	serverVersionNum int
	sessionUser      string
	currentUser      string
	currentDatabase  string
}

type topologyRole struct {
	login       bool
	superuser   bool
	createDB    bool
	createRole  bool
	replication bool
	bypassRLS   bool
	membership  bool
}

type topologyDatabase struct {
	allowConnections bool
	isTemplate       bool
	owner            string
}

func inspectSetupTopology(ctx context.Context, reader topologyReader) SetupTopologyReport {
	if ctx == nil || reader == nil {
		return unavailableSetupTopologyReport()
	}

	report := SetupTopologyReport{Checks: make([]SetupTopologyCheck, 0, len(setupTopologyCheckOrder))}
	inspectTopologySession(&report, ctx, reader)
	inspectTopologyRole(&report, ctx, reader)
	inspectTopologyDatabase(&report, ctx, reader)
	inspectTopologyExtensions(&report, ctx, reader)
	report.finalize()
	return report
}

func inspectTopologySession(report *SetupTopologyReport, ctx context.Context, reader topologyReader) {
	session, err := reader.Session(ctx)
	if err != nil {
		report.addUnavailable(
			SetupTopologyCheckPostgreSQLMajor,
			SetupTopologyCheckSessionUser,
			SetupTopologyCheckCurrentUser,
			SetupTopologyCheckCurrentDatabase,
		)
		return
	}
	if session.serverVersionNum >= SetupTopologyPostgreSQLMajor*10000 && session.serverVersionNum < (SetupTopologyPostgreSQLMajor+1)*10000 {
		report.add(SetupTopologyCheckPostgreSQLMajor, SetupTopologyStatusPass, SetupTopologyFactExact)
	} else {
		report.add(SetupTopologyCheckPostgreSQLMajor, SetupTopologyStatusFail, SetupTopologyFactMismatch)
	}
	if session.sessionUser == SetupTopologyApplicationRole {
		report.add(SetupTopologyCheckSessionUser, SetupTopologyStatusPass, SetupTopologyFactExpected)
	} else {
		report.add(SetupTopologyCheckSessionUser, SetupTopologyStatusFail, SetupTopologyFactMismatch)
	}
	if session.currentUser == SetupTopologyApplicationRole {
		report.add(SetupTopologyCheckCurrentUser, SetupTopologyStatusPass, SetupTopologyFactExpected)
	} else {
		report.add(SetupTopologyCheckCurrentUser, SetupTopologyStatusFail, SetupTopologyFactMismatch)
	}
	if session.currentDatabase == SetupTopologyApplicationDatabase {
		report.add(SetupTopologyCheckCurrentDatabase, SetupTopologyStatusPass, SetupTopologyFactExpected)
	} else {
		report.add(SetupTopologyCheckCurrentDatabase, SetupTopologyStatusFail, SetupTopologyFactMismatch)
	}
}

func inspectTopologyRole(report *SetupTopologyReport, ctx context.Context, reader topologyReader) {
	role, found, err := reader.Role(ctx, SetupTopologyApplicationRole)
	if err != nil {
		report.addUnavailable(
			SetupTopologyCheckRoleExists,
			SetupTopologyCheckRoleLogin,
			SetupTopologyCheckRoleSuperuser,
			SetupTopologyCheckRoleCreateDB,
			SetupTopologyCheckRoleCreateRole,
			SetupTopologyCheckRoleReplication,
			SetupTopologyCheckRoleBypassRLS,
			SetupTopologyCheckRoleMembership,
		)
		return
	}
	if !found {
		report.addMissing(
			SetupTopologyCheckRoleExists,
			SetupTopologyCheckRoleLogin,
			SetupTopologyCheckRoleSuperuser,
			SetupTopologyCheckRoleCreateDB,
			SetupTopologyCheckRoleCreateRole,
			SetupTopologyCheckRoleReplication,
			SetupTopologyCheckRoleBypassRLS,
			SetupTopologyCheckRoleMembership,
		)
		return
	}
	report.add(SetupTopologyCheckRoleExists, SetupTopologyStatusPass, SetupTopologyFactPresent)
	report.addBoolean(SetupTopologyCheckRoleLogin, role.login, true)
	report.addBoolean(SetupTopologyCheckRoleSuperuser, role.superuser, false)
	report.addBoolean(SetupTopologyCheckRoleCreateDB, role.createDB, false)
	report.addBoolean(SetupTopologyCheckRoleCreateRole, role.createRole, false)
	report.addBoolean(SetupTopologyCheckRoleReplication, role.replication, false)
	report.addBoolean(SetupTopologyCheckRoleBypassRLS, role.bypassRLS, false)
	report.addBoolean(SetupTopologyCheckRoleMembership, role.membership, false)
}

func inspectTopologyDatabase(report *SetupTopologyReport, ctx context.Context, reader topologyReader) {
	database, found, err := reader.Database(ctx, SetupTopologyApplicationDatabase)
	if err != nil {
		report.addUnavailable(
			SetupTopologyCheckDatabaseExists,
			SetupTopologyCheckDatabaseConnect,
			SetupTopologyCheckDatabaseTemplate,
			SetupTopologyCheckDatabaseOwner,
		)
		return
	}
	if !found {
		report.addMissing(
			SetupTopologyCheckDatabaseExists,
			SetupTopologyCheckDatabaseConnect,
			SetupTopologyCheckDatabaseTemplate,
			SetupTopologyCheckDatabaseOwner,
		)
		return
	}
	report.add(SetupTopologyCheckDatabaseExists, SetupTopologyStatusPass, SetupTopologyFactPresent)
	report.addBoolean(SetupTopologyCheckDatabaseConnect, database.allowConnections, true)
	report.addBoolean(SetupTopologyCheckDatabaseTemplate, database.isTemplate, false)
	if database.owner == SetupTopologyApplicationRole {
		report.add(SetupTopologyCheckDatabaseOwner, SetupTopologyStatusPass, SetupTopologyFactExpected)
	} else {
		report.add(SetupTopologyCheckDatabaseOwner, SetupTopologyStatusFail, SetupTopologyFactMismatch)
	}
}

func inspectTopologyExtensions(report *SetupTopologyReport, ctx context.Context, reader topologyReader) {
	required := append([]string(nil), requiredExtensions...)
	installed, err := reader.Extensions(ctx, required)
	if err != nil {
		report.addUnavailable(SetupTopologyCheckVectorExtension, SetupTopologyCheckPostGISExtension)
		return
	}
	counts := make(map[string]int, len(required))
	for _, name := range required {
		counts[name] = 0
	}
	for _, name := range installed {
		if _, required := counts[name]; required {
			counts[name]++
		}
	}
	for _, name := range required {
		switch counts[name] {
		case 0:
			report.add(topologyExtensionCheckCode(name), SetupTopologyStatusFail, SetupTopologyFactMissing)
		case 1:
			report.add(topologyExtensionCheckCode(name), SetupTopologyStatusPass, SetupTopologyFactInstalled)
		default:
			report.add(topologyExtensionCheckCode(name), SetupTopologyStatusFail, SetupTopologyFactDuplicate)
		}
	}
}

func topologyExtensionCheckCode(name string) SetupTopologyCheckCode {
	switch name {
	case "vector":
		return SetupTopologyCheckVectorExtension
	case "postgis":
		return SetupTopologyCheckPostGISExtension
	default:
		return ""
	}
}

func (report *SetupTopologyReport) addBoolean(code SetupTopologyCheckCode, actual, expected bool) {
	if actual == expected {
		if actual {
			report.add(code, SetupTopologyStatusPass, SetupTopologyFactEnabled)
		} else {
			report.add(code, SetupTopologyStatusPass, SetupTopologyFactDisabled)
		}
		return
	}
	if actual {
		report.add(code, SetupTopologyStatusFail, SetupTopologyFactEnabled)
	} else {
		report.add(code, SetupTopologyStatusFail, SetupTopologyFactDisabled)
	}
}

func (report *SetupTopologyReport) addUnavailable(codes ...SetupTopologyCheckCode) {
	for _, code := range codes {
		report.add(code, SetupTopologyStatusBlocked, SetupTopologyFactUnavailable)
	}
}

func (report *SetupTopologyReport) addMissing(codes ...SetupTopologyCheckCode) {
	for _, code := range codes {
		report.add(code, SetupTopologyStatusFail, SetupTopologyFactMissing)
	}
}

func (report *SetupTopologyReport) add(code SetupTopologyCheckCode, status SetupTopologyStatus, fact SetupTopologyFact) {
	report.Checks = append(report.Checks, SetupTopologyCheck{Code: code, Status: status, Fact: fact})
}

func (report *SetupTopologyReport) finalize() {
	report.Status = SetupTopologyStatusPass
	for _, check := range report.Checks {
		if check.Status == SetupTopologyStatusFail {
			report.Status = SetupTopologyStatusFail
			return
		}
		if check.Status == SetupTopologyStatusBlocked {
			report.Status = SetupTopologyStatusBlocked
		}
	}
}

func unavailableSetupTopologyReport() SetupTopologyReport {
	report := SetupTopologyReport{Checks: make([]SetupTopologyCheck, 0, len(setupTopologyCheckOrder))}
	report.addUnavailable(setupTopologyCheckOrder...)
	report.finalize()
	return report
}

type topologyQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type pgxTopologyReader struct{ queryer topologyQueryer }

func (reader pgxTopologyReader) Session(ctx context.Context) (topologySession, error) {
	var session topologySession
	err := reader.queryer.QueryRow(ctx, `
		SELECT current_setting('server_version_num')::integer,
		       session_user,
		       current_user,
		       current_database()
	`).Scan(
		&session.serverVersionNum,
		&session.sessionUser,
		&session.currentUser,
		&session.currentDatabase,
	)
	return session, err
}

func (reader pgxTopologyReader) Role(ctx context.Context, name string) (topologyRole, bool, error) {
	var role topologyRole
	err := reader.queryer.QueryRow(ctx, `
		SELECT rolcanlogin,
		       rolsuper,
		       rolcreatedb,
		       rolcreaterole,
		       rolreplication,
		       rolbypassrls,
		       EXISTS (
		           SELECT 1
		           FROM pg_auth_members AS membership
		           WHERE membership.member = role.oid
		       )
		FROM pg_roles AS role
		WHERE role.rolname = $1
	`, name).Scan(
		&role.login,
		&role.superuser,
		&role.createDB,
		&role.createRole,
		&role.replication,
		&role.bypassRLS,
		&role.membership,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return topologyRole{}, false, nil
	}
	return role, err == nil, err
}

func (reader pgxTopologyReader) Database(ctx context.Context, name string) (topologyDatabase, bool, error) {
	var database topologyDatabase
	err := reader.queryer.QueryRow(ctx, `
		SELECT datallowconn,
		       datistemplate,
		       pg_get_userbyid(datdba)
		FROM pg_database
		WHERE datname = $1
	`, name).Scan(
		&database.allowConnections,
		&database.isTemplate,
		&database.owner,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return topologyDatabase{}, false, nil
	}
	return database, err == nil, err
}

func (reader pgxTopologyReader) Extensions(ctx context.Context, names []string) ([]string, error) {
	rows, err := reader.queryer.Query(ctx, `
		SELECT extname
		FROM pg_extension
		WHERE extname = ANY($1::text[])
		ORDER BY extname
	`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	installed := make([]string, 0, len(names))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		installed = append(installed, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return installed, nil
}
