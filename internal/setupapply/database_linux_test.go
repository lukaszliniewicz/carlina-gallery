//go:build linux

package setupapply

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConvergePostgreSQLCreatesAndRerunsExactly(t *testing.T) {
	plan, config, client := newPostgresFixture(t)
	result, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("convergePostgreSQLWithConfig() error = %v", err)
	}
	wantCreated := PostgreSQLResult{
		Role: StatusCreated, Database: StatusCreated, VectorExtension: StatusCreated, PostGISExtension: StatusCreated,
	}
	if result != wantCreated {
		t.Fatalf("initial result = %#v, want %#v", result, wantCreated)
	}
	if !reflect.DeepEqual(client.operations, []postgresOperation{
		postgresCreateRole, postgresCreateDatabase, postgresCreateVectorExtension, postgresCreatePostGISExtension,
	}) || !exactPostgresCatalog(client.state) {
		t.Fatalf("operations=%#v state=%#v", client.operations, client.state)
	}

	result, err = convergePostgreSQLWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("exact rerun error = %v", err)
	}
	wantUnchanged := PostgreSQLResult{
		Role: StatusUnchanged, Database: StatusUnchanged, VectorExtension: StatusUnchanged, PostGISExtension: StatusUnchanged,
	}
	if result != wantUnchanged || len(client.operations) != 4 {
		t.Fatalf("rerun result=%#v operations=%#v", result, client.operations)
	}
}

func TestConvergePostgreSQLResumesAndFailsClosedOnObservedConflict(t *testing.T) {
	t.Run("partial resume", func(t *testing.T) {
		plan, config, client := newPostgresFixture(t)
		client.state.role = exactPostgresRole()
		result, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if err != nil {
			t.Fatalf("partial resume error = %v", err)
		}
		if result.Role != StatusUnchanged || result.Database != StatusCreated || result.VectorExtension != StatusCreated || result.PostGISExtension != StatusCreated {
			t.Fatalf("partial result = %#v", result)
		}
	})
	for _, test := range []struct {
		name  string
		state postgresCatalog
	}{
		{name: "role capability mismatch", state: postgresCatalog{role: postgresRole{exists: true, login: true, superuser: true}}},
		{name: "role membership mismatch", state: postgresCatalog{role: postgresRole{exists: true, login: true, membership: true}}},
		{name: "database owner mismatch", state: postgresCatalog{role: exactPostgresRole(), database: postgresDatabase{exists: true, allowConnections: true, owner: "other"}}},
		{name: "database template mismatch", state: postgresCatalog{role: exactPostgresRole(), database: postgresDatabase{exists: true, allowConnections: true, isTemplate: true, owner: postgresApplicationRole}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, client := newPostgresFixture(t)
			client.state = test.state
			client.state.serverVersionNum = 160000
			client.state.dataDirectory = postgresDataDirectory
			_, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrConflict) || len(client.operations) != 0 {
				t.Fatalf("preflight result=%v operations=%#v", err, client.operations)
			}
		})
	}
}

func TestConvergePostgreSQLBindsDDLToExactLiveServer(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*postgresCatalog)
	}{
		{name: "postgres 15", adjust: func(state *postgresCatalog) { state.serverVersionNum = 150000 }},
		{name: "postgres 17", adjust: func(state *postgresCatalog) { state.serverVersionNum = 170000 }},
		{name: "wrong data directory", adjust: func(state *postgresCatalog) { state.dataDirectory = "/private/other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, client := newPostgresFixture(t)
			test.adjust(&client.state)
			_, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrConflict) || len(client.operations) != 0 {
				t.Fatalf("live-server preflight error=%v operations=%#v", err, client.operations)
			}
		})
	}

	t.Run("post-mutation reobservation keeps the same live-server contract", func(t *testing.T) {
		plan, config, client := newPostgresFixture(t)
		client.mutateFn = func(operation postgresOperation) error {
			client.apply(operation)
			client.state.dataDirectory = "/private/other"
			return nil
		}
		_, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrConflict) || !reflect.DeepEqual(client.operations, []postgresOperation{postgresCreateRole}) {
			t.Fatalf("post-mutation server conflict error=%v operations=%#v", err, client.operations)
		}
	})
}

func TestConvergePostgreSQLAcceptsExactConcurrentWinnerAndResumes(t *testing.T) {
	t.Run("failed database create with exact winner", func(t *testing.T) {
		plan, config, client := newPostgresFixture(t)
		client.state.role = exactPostgresRole()
		client.mutateFn = func(operation postgresOperation) error {
			if operation == postgresCreateDatabase {
				client.apply(operation)
				return errors.New("private concurrent database error")
			}
			client.apply(operation)
			return nil
		}
		result, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if err != nil || result.Database != StatusUnchanged || result.VectorExtension != StatusCreated || result.PostGISExtension != StatusCreated {
			t.Fatalf("concurrent winner result=%#v err=%v", result, err)
		}
	})

	t.Run("failed mutation without winner is resumable", func(t *testing.T) {
		plan, config, client := newPostgresFixture(t)
		client.state.role = exactPostgresRole()
		client.mutateFn = func(postgresOperation) error { return errors.New("private mutation failure") }
		_, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private") || len(client.operations) != 1 {
			t.Fatalf("failed mutation error=%v operations=%#v", err, client.operations)
		}
		client.mutateFn = nil
		result, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if err != nil || result.Database != StatusCreated || result.VectorExtension != StatusCreated || result.PostGISExtension != StatusCreated {
			t.Fatalf("resume result=%#v err=%v", result, err)
		}
	})

	t.Run("post-mutation mismatch remains conflict", func(t *testing.T) {
		plan, config, client := newPostgresFixture(t)
		client.state.role = exactPostgresRole()
		client.mutateFn = func(operation postgresOperation) error {
			if operation == postgresCreateDatabase {
				client.state.database = postgresDatabase{exists: true, allowConnections: true, owner: "other"}
				return nil
			}
			client.apply(operation)
			return nil
		}
		_, err := convergePostgreSQLWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrConflict) || len(client.operations) != 1 {
			t.Fatalf("post-mutation conflict error=%v operations=%#v", err, client.operations)
		}
	})
}

func TestConvergePostgreSQLRejectsRootIdentityPlanAndContextBeforeMutation(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(*InitialPlan, *postgresConfig, *fakePostgresClient)
		ctx    context.Context
		want   error
	}{
		{
			name: "service identity mismatch",
			adjust: func(_ *InitialPlan, config *postgresConfig, _ *fakePostgresClient) {
				config.identity.(*fakeIdentityObserver).value = identityObservation{}
			},
			ctx: context.Background(), want: ErrConflict,
		},
		{
			name: "root required",
			adjust: func(_ *InitialPlan, config *postgresConfig, _ *fakePostgresClient) {
				config.requireRoot = true
				config.isRoot = func() bool { return false }
			},
			ctx: context.Background(), want: ErrUnavailable,
		},
		{
			name: "postgres account unavailable",
			adjust: func(_ *InitialPlan, config *postgresConfig, _ *fakePostgresClient) {
				config.postgres = func() (postgresOSIdentity, error) {
					return postgresOSIdentity{}, errors.New("private postgres account")
				}
			},
			ctx: context.Background(), want: ErrUnavailable,
		},
		{
			name: "invalid plan",
			adjust: func(plan *InitialPlan, _ *postgresConfig, _ *fakePostgresClient) {
				plan.Authority.Installation.Digest = "invalid"
			},
			ctx: context.Background(), want: ErrInvalidInput,
		},
		{
			name:   "canceled context",
			adjust: func(_ *InitialPlan, _ *postgresConfig, _ *fakePostgresClient) {},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			}(),
			want: ErrUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, config, client := newPostgresFixture(t)
			test.adjust(&plan, &config, client)
			_, err := convergePostgreSQLWithConfig(test.ctx, plan, config)
			if !errors.Is(err, test.want) || strings.Contains(err.Error(), "private") || len(client.operations) != 0 {
				t.Fatalf("error=%v operations=%#v", err, client.operations)
			}
		})
	}
}

func TestPostgresCommandBoundaryAndParsers(t *testing.T) {
	identity := postgresOSIdentity{uid: 27, gid: 28}
	name, args, ok := fixedPostgresCommand(identity, postgresObserveRole)
	if !ok || name != postgresPSQLCommand || !reflect.DeepEqual(args, expectedPostgresArgs(postgresAdministrationDB,
		"SELECT rolcanlogin, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, NOT EXISTS (SELECT 1 FROM pg_auth_members membership WHERE membership.member = role.oid) FROM pg_roles role WHERE rolname = 'nc-gallery';")) {
		t.Fatalf("fixed role command = %q %#v %v", name, args, ok)
	}
	for _, test := range []struct {
		request  postgresRequest
		database string
		sql      string
	}{
		{postgresObserveServer, postgresAdministrationDB, "SELECT current_setting('server_version_num'), current_setting('data_directory');"},
		{postgresObserveRole, postgresAdministrationDB, "SELECT rolcanlogin, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, NOT EXISTS (SELECT 1 FROM pg_auth_members membership WHERE membership.member = role.oid) FROM pg_roles role WHERE rolname = 'nc-gallery';"},
		{postgresObserveDatabase, postgresAdministrationDB, "SELECT datallowconn, datistemplate, pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'carlina_gallery';"},
		{postgresObserveExtensions, postgresApplicationDB, "SELECT extname FROM pg_extension WHERE extname IN ('vector', 'postgis') ORDER BY extname;"},
		{postgresMutateRole, postgresAdministrationDB, "CREATE ROLE \"nc-gallery\" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;"},
		{postgresMutateDatabase, postgresAdministrationDB, "CREATE DATABASE \"carlina_gallery\" OWNER \"nc-gallery\" TEMPLATE template0 ENCODING 'UTF8';"},
		{postgresMutateVector, postgresApplicationDB, "CREATE EXTENSION vector;"},
		{postgresMutatePostGIS, postgresApplicationDB, "CREATE EXTENSION postgis;"},
	} {
		name, args, ok := fixedPostgresCommand(identity, test.request)
		if !ok || name != postgresPSQLCommand || !reflect.DeepEqual(args, expectedPostgresArgs(test.database, test.sql)) {
			t.Fatalf("fixed command request=%d name=%q args=%#v ok=%v", test.request, name, args, ok)
		}
	}
	_, extensionArgs, extensionOK := fixedPostgresCommand(identity, postgresMutatePostGIS)
	if !extensionOK || !containsPostgresArgument(extensionArgs, postgresApplicationDB) || !containsPostgresArgument(extensionArgs, "CREATE EXTENSION postgis;") {
		t.Fatalf("fixed extension command = %#v %v", extensionArgs, extensionOK)
	}
	if _, _, invalid := fixedPostgresCommand(postgresOSIdentity{}, postgresObserveRole); invalid {
		t.Fatal("zero postgres identity was accepted")
	}
	if _, _, invalid := fixedPostgresCommand(identity, postgresRequest(99)); invalid {
		t.Fatal("arbitrary postgres request was accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	command, stdout, stderr, err := newPostgresCommand(ctx, identity, postgresObserveRole)
	if err != nil || command.Path != postgresPSQLCommand || command.Dir != "/" || command.SysProcAttr == nil || command.SysProcAttr.Credential == nil ||
		command.SysProcAttr.Credential.Uid != uint32(identity.uid) || command.SysProcAttr.Credential.Gid != uint32(identity.gid) ||
		len(command.SysProcAttr.Credential.Groups) != 0 || strings.Join(command.Env, "\x00") != "LC_ALL=C\x00LANG=C\x00HOME=/nonexistent" ||
		stdout.limit != maximumPostgresOutputBytes || stderr.limit != maximumPostgresOutputBytes || postgresCommandTimeout != 30*time.Second {
		t.Fatalf("unsafe command boundary: cmd=%#v stdout=%#v stderr=%#v err=%v", command, stdout, stderr, err)
	}

	output := newPostgresBoundedOutput(3)
	if _, err := output.Write([]byte("abcd")); err != nil || !output.Truncated() || string(output.Bytes()) != "abc" {
		t.Fatalf("bounded output = %q %v %v", output.Bytes(), output.Truncated(), err)
	}
	role, err := parsePostgresRole([]byte("t\tf\tf\tf\tf\tf\tt\n"))
	if err != nil || !role.exists || role.membership || !role.login {
		t.Fatalf("role parse = %#v %v", role, err)
	}
	database, err := parsePostgresDatabase([]byte("t\tf\tnc-gallery\n"))
	if err != nil || !database.exists || !database.allowConnections || database.isTemplate || database.owner != postgresApplicationRole {
		t.Fatalf("database parse = %#v %v", database, err)
	}
	vector, postgis, err := parsePostgresExtensions([]byte("postgis\nvector\n"))
	if err != nil || !vector || !postgis {
		t.Fatalf("extension parse = %v %v %v", vector, postgis, err)
	}
	if _, err := parsePostgresRole([]byte("t\tf\n")); err == nil {
		t.Fatal("malformed role output was accepted")
	}
	version, directory, err := parsePostgresServer([]byte("160014\t/var/lib/postgresql/16/main\n"))
	if err != nil || version != 160014 || directory != postgresDataDirectory {
		t.Fatalf("server parse = %d %q %v", version, directory, err)
	}
	if _, _, err := parsePostgresServer([]byte("sixteen\t/private/other\n")); err == nil {
		t.Fatal("malformed server output was accepted")
	}
	if _, _, err := parsePostgresExtensions([]byte("vector\nprivate\n")); err == nil {
		t.Fatal("unknown extension output was accepted")
	}
}

func containsPostgresArgument(args []string, want string) bool {
	for _, value := range args {
		if value == want {
			return true
		}
	}
	return false
}

func expectedPostgresArgs(database, sql string) []string {
	return []string{
		"-X", "-w", "-v", "ON_ERROR_STOP=1", "-h", postgresSocketDirectory, "-p", postgresPort, "-U", postgresOSUser,
		"-d", database, "-A", "-t", "-F", "\t", "-q", "-c", sql,
	}
}

type fakePostgresClient struct {
	state      postgresCatalog
	operations []postgresOperation
	observeErr error
	mutateFn   func(postgresOperation) error
}

func (client *fakePostgresClient) observe(context.Context, postgresOSIdentity) (postgresCatalog, error) {
	if client.observeErr != nil {
		return postgresCatalog{}, client.observeErr
	}
	return client.state, nil
}

func (client *fakePostgresClient) mutate(_ context.Context, _ postgresOSIdentity, operation postgresOperation) error {
	client.operations = append(client.operations, operation)
	if client.mutateFn != nil {
		return client.mutateFn(operation)
	}
	client.apply(operation)
	return nil
}

func (client *fakePostgresClient) apply(operation postgresOperation) {
	switch operation {
	case postgresCreateRole:
		client.state.role = exactPostgresRole()
	case postgresCreateDatabase:
		client.state.database = exactPostgresDatabase()
	case postgresCreateVectorExtension:
		client.state.vector = true
	case postgresCreatePostGISExtension:
		client.state.postgis = true
	}
}

func exactPostgresRole() postgresRole {
	return postgresRole{exists: true, login: true}
}

func exactPostgresDatabase() postgresDatabase {
	return postgresDatabase{exists: true, allowConnections: true, owner: postgresApplicationRole}
}

func exactPostgresCatalog(state postgresCatalog) bool {
	return state.serverVersionNum == 160000 && state.dataDirectory == postgresDataDirectory &&
		state.role == exactPostgresRole() && state.database == exactPostgresDatabase() && state.vector && state.postgis
}

func newPostgresFixture(t *testing.T) (InitialPlan, postgresConfig, *fakePostgresClient) {
	t.Helper()
	input, _ := testInputAndConfigAt(t, t.TempDir())
	uid, gid := convergerTestIDs()
	service := userObservation{Exists: true, UID: uid, GID: gid, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}
	identity := &fakeIdentityObserver{}
	setExactIdentity(identity, service)
	client := &fakePostgresClient{state: postgresCatalog{serverVersionNum: 160000, dataDirectory: postgresDataDirectory}}
	return InitialPlan{Authority: input}, postgresConfig{
		isRoot:   func() bool { return true },
		identity: identity,
		postgres: func() (postgresOSIdentity, error) { return postgresOSIdentity{uid: 26, gid: 26}, nil },
		client:   client,
	}, client
}
