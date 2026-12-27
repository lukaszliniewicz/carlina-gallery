//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	postgresPSQLCommand        = "/usr/bin/psql"
	postgresSocketDirectory    = "/var/run/postgresql"
	postgresPort               = "5432"
	postgresOSUser             = "postgres"
	postgresAdministrationDB   = "postgres"
	postgresApplicationDB      = "carlina_gallery"
	postgresApplicationRole    = "nc-gallery"
	postgresDataDirectory      = "/var/lib/postgresql/16/main"
	postgresCommandTimeout     = 30 * time.Second
	maximumPostgresOutputBytes = 4 << 10
)

type postgresOSIdentity struct {
	uid int
	gid int
}

type postgresRole struct {
	exists      bool
	login       bool
	superuser   bool
	createDB    bool
	createRole  bool
	replication bool
	bypassRLS   bool
	membership  bool
}

type postgresDatabase struct {
	exists           bool
	allowConnections bool
	isTemplate       bool
	owner            string
}

type postgresCatalog struct {
	serverVersionNum int
	dataDirectory    string
	role             postgresRole
	database         postgresDatabase
	vector           bool
	postgis          bool
}

type postgresOperation uint8

const (
	postgresCreateRole postgresOperation = iota + 1
	postgresCreateDatabase
	postgresCreateVectorExtension
	postgresCreatePostGISExtension
)

// postgresClient is deliberately not a database abstraction: it admits only
// the four fixed setup operations and one complete fixed catalog observation.
// The test seam keeps the root-to-postgres process boundary independently
// testable without opening an external database in package tests.
type postgresClient interface {
	observe(context.Context, postgresOSIdentity) (postgresCatalog, error)
	mutate(context.Context, postgresOSIdentity, postgresOperation) error
}

type postgresConfig struct {
	requireRoot bool
	isRoot      func() bool
	identity    identityObserver
	postgres    func() (postgresOSIdentity, error)
	client      postgresClient
}

func convergePostgreSQL(ctx context.Context, plan InitialPlan) (PostgreSQLResult, error) {
	return convergePostgreSQLWithConfig(ctx, plan, productionPostgresConfig())
}

// productionPostgresConfig is the fixed root-to-local-PostgreSQL contract
// shared by standalone convergence and the initial coordinator. It is not a
// general database configuration surface.
func productionPostgresConfig() postgresConfig {
	return postgresConfig{
		requireRoot: true,
		isRoot:      func() bool { return os.Geteuid() == 0 },
		identity:    linuxIdentityObserver{},
		postgres:    observePostgresOSIdentity,
		client:      linuxPostgresClient{},
	}
}

func convergePostgreSQLWithConfig(ctx context.Context, plan InitialPlan, config postgresConfig) (PostgreSQLResult, error) {
	if err := validateInitialPlan(plan); err != nil {
		return PostgreSQLResult{}, err
	}
	if !fixedPostgreSQLInstallation(plan) {
		return PostgreSQLResult{}, ErrInvalidInput
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.identity == nil || config.postgres == nil || config.client == nil {
		return PostgreSQLResult{}, ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return PostgreSQLResult{}, ErrUnavailable
	}
	if err := requireDatabaseServiceIdentity(config.identity); err != nil {
		return PostgreSQLResult{}, err
	}
	postgres, err := config.postgres()
	if err != nil || postgres.uid <= 0 || postgres.gid <= 0 {
		return PostgreSQLResult{}, ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		return PostgreSQLResult{}, err
	}

	state, err := observePostgresCatalog(ctx, config.client, postgres)
	if err != nil {
		return PostgreSQLResult{}, err
	}
	if err := validatePostgresCatalog(state); err != nil {
		return PostgreSQLResult{}, err
	}

	result := PostgreSQLResult{
		Role:             StatusUnchanged,
		Database:         StatusUnchanged,
		VectorExtension:  StatusUnchanged,
		PostGISExtension: StatusUnchanged,
	}
	if !state.role.exists {
		status, next, convergeErr := convergePostgresOperation(ctx, config.client, postgres, postgresCreateRole)
		if convergeErr != nil {
			return PostgreSQLResult{}, convergeErr
		}
		result.Role, state = status, next
	}
	if !state.database.exists {
		status, next, convergeErr := convergePostgresOperation(ctx, config.client, postgres, postgresCreateDatabase)
		if convergeErr != nil {
			return PostgreSQLResult{}, convergeErr
		}
		result.Database, state = status, next
	}
	if !state.vector {
		status, next, convergeErr := convergePostgresOperation(ctx, config.client, postgres, postgresCreateVectorExtension)
		if convergeErr != nil {
			return PostgreSQLResult{}, convergeErr
		}
		result.VectorExtension, state = status, next
	}
	if !state.postgis {
		status, _, convergeErr := convergePostgresOperation(ctx, config.client, postgres, postgresCreatePostGISExtension)
		if convergeErr != nil {
			return PostgreSQLResult{}, convergeErr
		}
		result.PostGISExtension = status
	}
	return result, nil
}

func fixedPostgreSQLInstallation(plan InitialPlan) bool {
	document := plan.Authority.Installation
	return document.PostgreSQLCluster == "16/main" && document.PostgreSQLRole == postgresApplicationRole &&
		document.PostgreSQLDatabase == postgresApplicationDB
}

func requireDatabaseServiceIdentity(observer identityObserver) error {
	observed, err := observer.observe()
	if err != nil {
		return ErrUnavailable
	}
	if !validExactIdentity(observed) {
		return ErrConflict
	}
	return nil
}

func observePostgresCatalog(ctx context.Context, client postgresClient, postgres postgresOSIdentity) (postgresCatalog, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return postgresCatalog{}, err
	}
	state, err := client.observe(ctx, postgres)
	if err != nil {
		return postgresCatalog{}, ErrUnavailable
	}
	return state, nil
}

func validatePostgresCatalog(state postgresCatalog) error {
	if state.serverVersionNum < 160000 || state.serverVersionNum >= 170000 || state.dataDirectory != postgresDataDirectory {
		return ErrConflict
	}
	if state.role.exists && (!state.role.login || state.role.superuser || state.role.createDB || state.role.createRole ||
		state.role.replication || state.role.bypassRLS || state.role.membership) {
		return ErrConflict
	}
	if state.database.exists && (!state.database.allowConnections || state.database.isTemplate || state.database.owner != postgresApplicationRole) {
		return ErrConflict
	}
	// Extensions are catalog singletons. Their names are fixed in the only
	// query below, so a present extension has no mutable contract here.
	return nil
}

func convergePostgresOperation(ctx context.Context, client postgresClient, postgres postgresOSIdentity, operation postgresOperation) (Status, postgresCatalog, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return "", postgresCatalog{}, err
	}
	mutationErr := client.mutate(ctx, postgres, operation)
	state, observeErr := observePostgresCatalog(ctx, client, postgres)
	if observeErr != nil {
		return "", postgresCatalog{}, observeErr
	}
	if err := validatePostgresCatalog(state); err != nil {
		return "", postgresCatalog{}, err
	}
	if !postgresOperationPresent(state, operation) {
		return "", postgresCatalog{}, ErrUnavailable
	}
	if mutationErr != nil {
		return StatusUnchanged, state, nil
	}
	return StatusCreated, state, nil
}

func postgresOperationPresent(state postgresCatalog, operation postgresOperation) bool {
	switch operation {
	case postgresCreateRole:
		return state.role.exists
	case postgresCreateDatabase:
		return state.database.exists
	case postgresCreateVectorExtension:
		return state.vector
	case postgresCreatePostGISExtension:
		return state.postgis
	default:
		return false
	}
}

func observePostgresOSIdentity() (postgresOSIdentity, error) {
	entry, err := user.Lookup(postgresOSUser)
	if err != nil {
		return postgresOSIdentity{}, err
	}
	uid, err := strconv.Atoi(entry.Uid)
	if err != nil || uid <= 0 {
		return postgresOSIdentity{}, errors.New("postgres identity unavailable")
	}
	gid, err := strconv.Atoi(entry.Gid)
	if err != nil || gid <= 0 {
		return postgresOSIdentity{}, errors.New("postgres identity unavailable")
	}
	return postgresOSIdentity{uid: uid, gid: gid}, nil
}

type postgresRequest uint8

const (
	postgresObserveServer postgresRequest = iota + 1
	postgresObserveRole
	postgresObserveDatabase
	postgresObserveExtensions
	postgresMutateRole
	postgresMutateDatabase
	postgresMutateVector
	postgresMutatePostGIS
)

type linuxPostgresClient struct{}

func (linuxPostgresClient) observe(ctx context.Context, postgres postgresOSIdentity) (postgresCatalog, error) {
	serverOutput, err := runPostgresRequest(ctx, postgres, postgresObserveServer)
	if err != nil {
		return postgresCatalog{}, err
	}
	serverVersionNum, dataDirectory, err := parsePostgresServer(serverOutput)
	if err != nil {
		return postgresCatalog{}, err
	}
	roleOutput, err := runPostgresRequest(ctx, postgres, postgresObserveRole)
	if err != nil {
		return postgresCatalog{}, err
	}
	role, err := parsePostgresRole(roleOutput)
	if err != nil {
		return postgresCatalog{}, err
	}
	databaseOutput, err := runPostgresRequest(ctx, postgres, postgresObserveDatabase)
	if err != nil {
		return postgresCatalog{}, err
	}
	database, err := parsePostgresDatabase(databaseOutput)
	if err != nil {
		return postgresCatalog{}, err
	}
	state := postgresCatalog{serverVersionNum: serverVersionNum, dataDirectory: dataDirectory, role: role, database: database}
	if !database.exists {
		return state, nil
	}
	extensionsOutput, err := runPostgresRequest(ctx, postgres, postgresObserveExtensions)
	if err != nil {
		return postgresCatalog{}, err
	}
	vector, postgis, err := parsePostgresExtensions(extensionsOutput)
	if err != nil {
		return postgresCatalog{}, err
	}
	state.vector, state.postgis = vector, postgis
	return state, nil
}

func (linuxPostgresClient) mutate(ctx context.Context, postgres postgresOSIdentity, operation postgresOperation) error {
	request := postgresRequest(0)
	switch operation {
	case postgresCreateRole:
		request = postgresMutateRole
	case postgresCreateDatabase:
		request = postgresMutateDatabase
	case postgresCreateVectorExtension:
		request = postgresMutateVector
	case postgresCreatePostGISExtension:
		request = postgresMutatePostGIS
	default:
		return errors.New("unsupported postgres operation")
	}
	_, err := runPostgresRequest(ctx, postgres, request)
	return err
}

func runPostgresRequest(ctx context.Context, postgres postgresOSIdentity, request postgresRequest) ([]byte, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errors.New("postgres request unavailable")
	}
	deadline, cancel := context.WithTimeout(ctx, postgresCommandTimeout)
	defer cancel()
	command, stdout, stderr, err := newPostgresCommand(deadline, postgres, request)
	if err != nil {
		return nil, err
	}
	if err := command.Run(); err != nil || deadline.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errors.New("postgres request unavailable")
	}
	return stdout.Bytes(), nil
}

func newPostgresCommand(ctx context.Context, postgres postgresOSIdentity, request postgresRequest) (*exec.Cmd, *postgresBoundedOutput, *postgresBoundedOutput, error) {
	name, args, ok := fixedPostgresCommand(postgres, request)
	if !ok || ctx == nil {
		return nil, nil, nil, errors.New("postgres command unavailable")
	}
	stdout := newPostgresBoundedOutput(maximumPostgresOutputBytes)
	stderr := newPostgresBoundedOutput(maximumPostgresOutputBytes)
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", "HOME=/nonexistent"}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(postgres.uid), Gid: uint32(postgres.gid), Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}

func fixedPostgresCommand(postgres postgresOSIdentity, request postgresRequest) (string, []string, bool) {
	if postgres.uid <= 0 || postgres.gid <= 0 {
		return "", nil, false
	}
	database := postgresAdministrationDB
	sql := ""
	switch request {
	case postgresObserveServer:
		sql = "SELECT current_setting('server_version_num'), current_setting('data_directory');"
	case postgresObserveRole:
		sql = "SELECT rolcanlogin, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, NOT EXISTS (SELECT 1 FROM pg_auth_members membership WHERE membership.member = role.oid) FROM pg_roles role WHERE rolname = 'nc-gallery';"
	case postgresObserveDatabase:
		sql = "SELECT datallowconn, datistemplate, pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'carlina_gallery';"
	case postgresObserveExtensions:
		database = postgresApplicationDB
		sql = "SELECT extname FROM pg_extension WHERE extname IN ('vector', 'postgis') ORDER BY extname;"
	case postgresMutateRole:
		sql = "CREATE ROLE \"nc-gallery\" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;"
	case postgresMutateDatabase:
		sql = "CREATE DATABASE \"carlina_gallery\" OWNER \"nc-gallery\" TEMPLATE template0 ENCODING 'UTF8';"
	case postgresMutateVector:
		database = postgresApplicationDB
		sql = "CREATE EXTENSION vector;"
	case postgresMutatePostGIS:
		database = postgresApplicationDB
		sql = "CREATE EXTENSION postgis;"
	default:
		return "", nil, false
	}
	return postgresPSQLCommand, []string{
		"-X", "-w", "-v", "ON_ERROR_STOP=1", "-h", postgresSocketDirectory, "-p", postgresPort, "-U", postgresOSUser,
		"-d", database, "-A", "-t", "-F", "\t", "-q", "-c", sql,
	}, true
}

func parsePostgresRole(output []byte) (postgresRole, error) {
	line, exists, err := exactPostgresOutputLine(output)
	if err != nil || !exists {
		return postgresRole{}, err
	}
	fields := strings.Split(line, "\t")
	if len(fields) != 7 {
		return postgresRole{}, errors.New("postgres role output unavailable")
	}
	values := make([]bool, len(fields))
	for index, field := range fields {
		if field == "t" {
			values[index] = true
		} else if field != "f" {
			return postgresRole{}, errors.New("postgres role output unavailable")
		}
	}
	return postgresRole{exists: true, login: values[0], superuser: values[1], createDB: values[2], createRole: values[3], replication: values[4], bypassRLS: values[5], membership: !values[6]}, nil
}

func parsePostgresServer(output []byte) (int, string, error) {
	line, exists, err := exactPostgresOutputLine(output)
	if err != nil || !exists {
		return 0, "", errors.New("postgres server output unavailable")
	}
	fields := strings.Split(line, "\t")
	if len(fields) != 2 || fields[1] == "" || strings.ContainsAny(fields[1], "\r\n\x00") {
		return 0, "", errors.New("postgres server output unavailable")
	}
	version, err := strconv.Atoi(fields[0])
	if err != nil || version <= 0 {
		return 0, "", errors.New("postgres server output unavailable")
	}
	return version, fields[1], nil
}

func parsePostgresDatabase(output []byte) (postgresDatabase, error) {
	line, exists, err := exactPostgresOutputLine(output)
	if err != nil || !exists {
		return postgresDatabase{}, err
	}
	fields := strings.Split(line, "\t")
	if len(fields) != 3 || (fields[0] != "t" && fields[0] != "f") || (fields[1] != "t" && fields[1] != "f") || fields[2] == "" {
		return postgresDatabase{}, errors.New("postgres database output unavailable")
	}
	return postgresDatabase{exists: true, allowConnections: fields[0] == "t", isTemplate: fields[1] == "t", owner: fields[2]}, nil
}

func parsePostgresExtensions(output []byte) (bool, bool, error) {
	line := strings.TrimSuffix(string(output), "\n")
	if line == "" {
		return false, false, nil
	}
	if strings.ContainsAny(line, "\r\x00") {
		return false, false, errors.New("postgres extension output unavailable")
	}
	vector, postgis := false, false
	for _, extension := range strings.Split(line, "\n") {
		switch extension {
		case "vector":
			if vector {
				return false, false, errors.New("postgres extension output unavailable")
			}
			vector = true
		case "postgis":
			if postgis {
				return false, false, errors.New("postgres extension output unavailable")
			}
			postgis = true
		default:
			return false, false, errors.New("postgres extension output unavailable")
		}
	}
	return vector, postgis, nil
}

func exactPostgresOutputLine(output []byte) (string, bool, error) {
	line := strings.TrimSuffix(string(output), "\n")
	if line == "" {
		return "", false, nil
	}
	if strings.ContainsAny(line, "\r\n\x00") {
		return "", false, errors.New("postgres output unavailable")
	}
	return line, true, nil
}

type postgresBoundedOutput struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func newPostgresBoundedOutput(limit int) *postgresBoundedOutput {
	return &postgresBoundedOutput{data: make([]byte, 0, limit), limit: limit}
}

func (output *postgresBoundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	written := len(data)
	remaining := output.limit - len(output.data)
	if remaining <= 0 {
		output.truncated = output.truncated || written > 0
		return written, nil
	}
	if len(data) > remaining {
		output.data = append(output.data, data[:remaining]...)
		output.truncated = true
		return written, nil
	}
	output.data = append(output.data, data...)
	return written, nil
}

func (output *postgresBoundedOutput) Truncated() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.truncated
}

func (output *postgresBoundedOutput) Bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	return append([]byte(nil), output.data...)
}
