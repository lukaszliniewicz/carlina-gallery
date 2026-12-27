package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestInitializeSetupDatabaseOrdersOnlyRequiredStages(t *testing.T) {
	var calls []string
	dependencies := testSetupDatabaseInitializeDependencies(&calls)
	dependencies.synchronize = func(ctx context.Context, _ *pgxpool.Pool, activeKeyID string, origins []string) error {
		calls = append(calls, "synchronize")
		if activeKeyID != "active.key-1" {
			t.Fatal("synchronize received an uncontrolled key ID")
		}
		if len(origins) != 1 || origins[0] != "https://cloud.example.test" {
			t.Fatalf("synchronize received uncontrolled origins: %#v", origins)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > setupDatabaseInitializeSynchronizeTimeout+time.Second {
			t.Fatal("synchronize did not receive the bounded subdeadline")
		}
		return nil
	}
	dto, err := initializeSetupDatabaseWithDependencies(context.Background(), "active.key-1",
		[]string{"https://cloud.example.test"}, testSetupDatabaseInitializePolicy(), dependencies)
	if err != nil {
		t.Fatalf("initializeSetupDatabaseWithDependencies() error = %v", err)
	}
	if dto != successfulSetupDatabaseInitializeDTO() {
		t.Fatalf("DTO = %#v", dto)
	}
	if got, want := strings.Join(calls, ","), "open,topology,schema,migrations,current,synchronize,topology,inspect,close"; got != want {
		t.Fatalf("call order = %s, want %s", got, want)
	}
}

func TestInitializeSetupDatabasePreservesEmptyOriginAuthority(t *testing.T) {
	dependencies := testSetupDatabaseInitializeDependencies(nil)
	dependencies.synchronize = func(_ context.Context, _ *pgxpool.Pool, _ string, origins []string) error {
		if origins == nil || len(origins) != 0 {
			t.Fatalf("synchronize origins = %#v, want initialized empty list", origins)
		}
		return nil
	}
	if _, err := initializeSetupDatabaseWithDependencies(
		context.Background(),
		"active.key-1",
		[]string{},
		testSetupDatabaseInitializePolicy(),
		dependencies,
	); err != nil {
		t.Fatalf("initializeSetupDatabaseWithDependencies() error = %v", err)
	}
}

func TestInitializeSetupDatabasePassesExactInstallationMapProfile(t *testing.T) {
	var calls []string
	dependencies := testSetupDatabaseInitializeDependencies(&calls)
	input := mapruntime.DocumentInput{
		Profile: mapruntime.ProfileOpenVector,
		OpenVector: &config.OpenVectorMapConfig{
			StylePath: "/maps/open/style.json", Attribution: "Open data contributors",
			AttributionURL: "https://example.test/credits", Center: [2]float64{19.5, 50.1}, InitialZoom: 6.5,
		},
	}
	dependencies.mapRuntimeInput = &input
	dependencies.applyMigrationsWithInitialMapAuthority = func(_ context.Context, _ *pgxpool.Pool, _ []string, got mapruntime.DocumentInput) (database.MigrationRun, error) {
		calls = append(calls, "migrations-map")
		if got.Profile != input.Profile || got.OpenVector == nil || got.OpenVector.StylePath != input.OpenVector.StylePath || got.OpenVector.AttributionURL != input.OpenVector.AttributionURL {
			t.Fatalf("map input = %#v, want exact protected profile %#v", got, input)
		}
		return database.MigrationRun{Status: "ok"}, nil
	}
	if _, err := initializeSetupDatabaseWithDependencies(context.Background(), "active.key-1", nil, testSetupDatabaseInitializePolicy(), dependencies); err != nil {
		t.Fatalf("initializeSetupDatabaseWithDependencies() error = %v", err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,schema,migrations-map,current,synchronize,topology,inspect,close"; got != want {
		t.Fatalf("call order = %s, want %s", got, want)
	}
}

func TestInitializeSetupDatabaseFailureStops(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(*setupDatabaseInitializeDependencies, *[]string)
		want   string
		policy setupapply.ReleaseDatabaseSchemaPolicy
	}{
		{
			name: "open",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) {
					*calls = append(*calls, "open")
					return nil, errors.New("private pool failure")
				}
			},
			want: "open",
		},
		{
			name: "preflight topology",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.topology = func(ctx context.Context, pool *pgxpool.Pool) database.SetupTopologyReport {
					*calls = append(*calls, "topology")
					return database.SetupTopologyReport{Status: database.SetupTopologyStatusFail}
				}
			},
			want: "open,topology,close",
		},
		{
			name: "candidate latest mismatch",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
					*calls = append(*calls, "schema")
					return database.SchemaPlan{LatestVersion: 2}, nil
				}
			},
			want: "open,topology,schema,close",
		},
		{
			name: "incompatible update target",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
					*calls = append(*calls, "schema")
					return database.SchemaPlan{LatestVersion: 2}, nil
				}
			},
			want:   "open,topology,schema,close",
			policy: setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 2, CandidateMaximum: 2, HasAcceptedCurrent: true, CurrentMinimum: 1, CurrentMaximum: 1},
		},
		{
			name: "update current outside accepted range",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
					*calls = append(*calls, "schema")
					return database.SchemaPlan{CurrentVersion: 0, LatestVersion: 1}, nil
				}
			},
			want:   "open,topology,schema,close",
			policy: setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 1, CandidateMaximum: 1, HasAcceptedCurrent: true, CurrentMinimum: 1, CurrentMaximum: 1},
		},
		{
			name: "schema drift",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
					*calls = append(*calls, "schema")
					return database.SchemaPlan{}, errors.New("private schema drift")
				}
			},
			want: "open,topology,schema,close",
		},
		{
			name: "migrations",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.applyMigrations = func(context.Context, *pgxpool.Pool) (database.MigrationRun, error) {
					*calls = append(*calls, "migrations")
					return database.MigrationRun{}, errors.New("private migration failure")
				}
			},
			want: "open,topology,schema,migrations,close",
		},
		{
			name: "current schema",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.requireCurrent = func(context.Context, *pgxpool.Pool) error {
					*calls = append(*calls, "current")
					return errors.New("private current failure")
				}
			},
			want: "open,topology,schema,migrations,current,close",
		},
		{
			name: "credential authority",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.synchronize = func(context.Context, *pgxpool.Pool, string, []string) error {
					*calls = append(*calls, "synchronize")
					return errors.New("key-id=private path=/secret")
				}
			},
			want: "open,topology,schema,migrations,current,synchronize,close",
		},
		{
			name: "final topology",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				count := 0
				dependencies.topology = func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
					count++
					*calls = append(*calls, "topology")
					if count == 2 {
						return database.SetupTopologyReport{Status: database.SetupTopologyStatusFail}
					}
					return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
				}
			},
			want: "open,topology,schema,migrations,current,synchronize,topology,close",
		},
		{
			name: "final doctor",
			adjust: func(dependencies *setupDatabaseInitializeDependencies, calls *[]string) {
				dependencies.inspect = func(context.Context, *pgxpool.Pool) database.DoctorReport {
					*calls = append(*calls, "inspect")
					return database.DoctorReport{Status: "error"}
				}
			},
			want: "open,topology,schema,migrations,current,synchronize,topology,inspect,close",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			dependencies := testSetupDatabaseInitializeDependencies(&calls)
			test.adjust(&dependencies, &calls)
			policy := test.policy
			if !policy.Valid() {
				policy = testSetupDatabaseInitializePolicy()
			}
			dto, err := initializeSetupDatabaseWithDependencies(context.Background(), "active.key-1", nil, policy, dependencies)
			if !errors.Is(err, errSetupDatabaseInitializeUnavailable) || dto != (setupDatabaseInitializeDTO{}) {
				t.Fatalf("initialize error=%v dto=%#v", err, dto)
			}
			if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "key-id") || strings.Contains(err.Error(), "/secret") {
				t.Fatalf("error leaked protected failure: %v", err)
			}
			if got := strings.Join(calls, ","); got != test.want {
				t.Fatalf("call order = %s, want %s", got, test.want)
			}
		})
	}
}

func TestInitializeSetupDatabaseReportsClosedFailureCheckpoints(t *testing.T) {
	tests := []struct {
		name      string
		want      setupDatabaseInitializeCheckpoint
		adjust    func(*setupDatabaseInitializeDependencies)
		activeKey string
	}{
		{name: "admission", want: setupDatabaseInitializeCheckpointAdmission, activeKey: "bad key"},
		{name: "connect", want: setupDatabaseInitializeCheckpointDBConnect, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) { return nil, errors.New("private") }
		}},
		{name: "capabilities", want: setupDatabaseInitializeCheckpointDBCapabilities, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.topology = func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
				return database.SetupTopologyReport{Status: database.SetupTopologyStatusFail}
			}
		}},
		{name: "schema", want: setupDatabaseInitializeCheckpointSchemaPreflight, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
				return database.SchemaPlan{}, errors.New("private")
			}
		}},
		{name: "migration", want: setupDatabaseInitializeCheckpointMigrationApply, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.applyMigrations = func(context.Context, *pgxpool.Pool) (database.MigrationRun, error) {
				return database.MigrationRun{}, errors.New("private")
			}
		}},
		{name: "current", want: setupDatabaseInitializeCheckpointDatabaseCurrent, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.requireCurrent = func(context.Context, *pgxpool.Pool) error { return errors.New("private") }
		}},
		{name: "authority", want: setupDatabaseInitializeCheckpointAuthoritySync, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			dependencies.synchronize = func(context.Context, *pgxpool.Pool, string, []string) error { return errors.New("private") }
		}},
		{name: "doctor", want: setupDatabaseInitializeCheckpointFinalDoctor, adjust: func(dependencies *setupDatabaseInitializeDependencies) {
			calls := 0
			dependencies.topology = func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
				calls++
				if calls == 2 {
					return database.SetupTopologyReport{Status: database.SetupTopologyStatusFail}
				}
				return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dependencies := testSetupDatabaseInitializeDependencies(nil)
			if test.adjust != nil {
				test.adjust(&dependencies)
			}
			activeKey := test.activeKey
			if activeKey == "" {
				activeKey = "active.key-1"
			}
			_, diagnostic, err := initializeSetupDatabaseWithDependenciesDiagnostic(context.Background(), activeKey, nil, testSetupDatabaseInitializePolicy(), dependencies)
			if !errors.Is(err, errSetupDatabaseInitializeUnavailable) || diagnostic.Checkpoint != test.want || !diagnostic.valid() {
				t.Fatalf("diagnostic=%#v err=%v", diagnostic, err)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("diagnostic error leaked private detail: %v", err)
			}
		})
	}
}

func TestInitializeSetupDatabaseFirstInstallResumesPartialPrefix(t *testing.T) {
	var calls []string
	dependencies := testSetupDatabaseInitializeDependencies(&calls)
	dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
		calls = append(calls, "schema")
		return database.SchemaPlan{CurrentVersion: 1, LatestVersion: 3}, nil
	}
	dependencies.inspect = func(context.Context, *pgxpool.Pool) database.DoctorReport {
		calls = append(calls, "inspect")
		return database.DoctorReport{Status: "ok", Schema: database.SchemaReport{Status: "ok", CurrentVersion: 3, LatestVersion: 3, Pending: []int64{}}}
	}
	policy := setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 3, CandidateMaximum: 3}
	dto, err := initializeSetupDatabaseWithDependencies(context.Background(), "active.key-1", nil, policy, dependencies)
	if err != nil || dto.SchemaVersion != 3 {
		t.Fatalf("partial first-install resume dto=%#v err=%v", dto, err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,schema,migrations,current,synchronize,topology,inspect,close"; got != want {
		t.Fatalf("call order = %s, want %s", got, want)
	}
}

func TestInitializeSetupDatabaseUpdateAllowsRollbackCompatiblePrefix(t *testing.T) {
	var calls []string
	dependencies := testSetupDatabaseInitializeDependencies(&calls)
	dependencies.inspectSchema = func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
		calls = append(calls, "schema")
		return database.SchemaPlan{CurrentVersion: 1, LatestVersion: 2}, nil
	}
	dependencies.inspect = func(context.Context, *pgxpool.Pool) database.DoctorReport {
		calls = append(calls, "inspect")
		return database.DoctorReport{Status: "ok", Schema: database.SchemaReport{Status: "ok", CurrentVersion: 2, LatestVersion: 2, Pending: []int64{}}}
	}
	policy := setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 1, CandidateMaximum: 2, HasAcceptedCurrent: true, CurrentMinimum: 1, CurrentMaximum: 2}
	dto, err := initializeSetupDatabaseWithDependencies(context.Background(), "active.key-1", nil, policy, dependencies)
	if err != nil || dto.SchemaVersion != 2 {
		t.Fatalf("compatible update prefix dto=%#v err=%v", dto, err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,schema,migrations,current,synchronize,topology,inspect,close"; got != want {
		t.Fatalf("call order = %s, want %s", got, want)
	}
}

func TestInitializeSetupDatabaseRejectsInvalidInputBeforeOpening(t *testing.T) {
	for _, activeKeyID := range []string{"", "Bad Key", strings.Repeat("a", 101)} {
		called := false
		dependencies := testSetupDatabaseInitializeDependencies(nil)
		dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) {
			called = true
			return nil, nil
		}
		if _, err := initializeSetupDatabaseWithDependencies(context.Background(), activeKeyID, nil, testSetupDatabaseInitializePolicy(), dependencies); !errors.Is(err, errSetupDatabaseInitializeUnavailable) || called {
			t.Fatalf("active key ID %q error=%v opened=%v", activeKeyID, err, called)
		}
	}
}

func TestDecodeSetupDatabaseInitializeDTOStrict(t *testing.T) {
	valid := []byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`)
	dto, ok := decodeSetupDatabaseInitializeDTO(valid)
	if !ok || dto != successfulSetupDatabaseInitializeDTO() {
		t.Fatalf("decode valid = %#v, %v", dto, ok)
	}
	for _, value := range [][]byte{
		[]byte(`{"version":2,"migrations":false,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`),
		[]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true}`),
		[]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1,"status":"completed"}`),
		[]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1,"schema_version":1}`),
		[]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}{}`),
		append([]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`), 0),
		bytes.Repeat([]byte("x"), maxSetupDatabaseInitializeDTO+1),
	} {
		if _, ok := decodeSetupDatabaseInitializeDTO(value); ok {
			t.Fatalf("decoded invalid DTO %q", value)
		}
	}
}

func TestDecodeSetupDatabaseInitializeHistoricalV3SuccessCompatibility(t *testing.T) {
	dto, ok := decodeSetupDatabaseInitializeDTO([]byte(`{"version":3,"status":"completed","schema_version":1}`))
	if !ok || dto != successfulSetupDatabaseInitializeDTO() {
		t.Fatalf("historical v3 success = %#v, %v", dto, ok)
	}
}

func TestSetupDatabaseInitializeWritesExactLegacyV2Success(t *testing.T) {
	var output bytes.Buffer
	if err := writeSetupDatabaseInitializeSuccess(&output, successfulSetupDatabaseInitializeDTO()); err != nil {
		t.Fatalf("write success = %v", err)
	}
	want := []byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}` + "\n")
	if !bytes.Equal(output.Bytes(), want) {
		t.Fatalf("success wire = %q, want %q", output.String(), want)
	}
	if _, ok := decodeHistoricalSetupDatabaseInitializeV2DTO(output.Bytes()); !ok {
		t.Fatal("historical v2 decoder rejected current success wire")
	}
}

func TestSetupDatabaseInitializeLegacyV2DecoderCompatibility(t *testing.T) {
	var success bytes.Buffer
	if err := writeSetupDatabaseInitializeSuccess(&success, successfulSetupDatabaseInitializeDTO()); err != nil {
		t.Fatalf("write success = %v", err)
	}
	if _, ok := decodeHistoricalSetupDatabaseInitializeV2DTO(success.Bytes()); !ok {
		t.Fatal("historical v2 decoder rejected current child success")
	}
	failure := []byte(`{"version":3,"status":"failed","checkpoint":"db_connect"}`)
	if _, ok := decodeHistoricalSetupDatabaseInitializeV2DTO(failure); ok {
		t.Fatal("historical v2 decoder accepted current v3 failure")
	}
}

func TestDecodeSetupDatabaseInitializeFailureUnionAndBounds(t *testing.T) {
	migrations, err := database.LoadMigrations()
	if err != nil || len(migrations) == 0 {
		t.Fatalf("LoadMigrations(): %v", err)
	}
	unknownVersion, err := json.Marshal(map[string]any{
		"version": 3, "status": "failed", "checkpoint": "migration_apply",
		"migration_version": migrations[len(migrations)-1].Version + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	valid := []byte(`{"version":3,"status":"failed","checkpoint":"migration_apply","migration_version":60}`)
	dto, ok := decodeSetupDatabaseInitializeDTO(valid)
	if !ok || dto.Status != setupDatabaseInitializeStatusFailed || dto.Checkpoint != setupDatabaseInitializeCheckpointMigrationApply || dto.MigrationVersion != 60 {
		t.Fatalf("decode failure = %#v, %v", dto, ok)
	}
	for _, value := range [][]byte{
		[]byte(`{"version":3,"status":"failed","checkpoint":"db_connect","migration_version":1}`),
		[]byte(`{"version":3,"status":"failed","checkpoint":"migration_apply","migration_version":0}`),
		unknownVersion,
		[]byte(`{"version":3,"status":"failed","checkpoint":"migration_apply","migration_version":null}`),
		[]byte(`{"version":3,"status":"failed","checkpoint":"private"}`),
		[]byte(`{"version":3,"status":"failed","checkpoint":"db_connect","schema_version":1}`),
		[]byte(`{"version":3,"status":"completed","schema_version":1,"checkpoint":"db_connect"}`),
		[]byte(`{"version":3,"status":"completed","schema_version":1,"migration_version":1}`),
		[]byte(`{"version":3,"status":"completed"}`),
		[]byte(`{"version":3,"status":"failed","checkpoint":"migration_apply","checkpoint":"migration_apply"}`),
	} {
		if _, ok := decodeSetupDatabaseInitializeDTO(value); ok {
			t.Fatalf("decoded invalid failure DTO %q", value)
		}
	}
}

func TestRunSetupDatabaseInitializeRejectsArgumentsAndWrongIdentity(t *testing.T) {
	if err := runSetupDatabaseInitialize([]string{"private"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || err.Error() != "setup database-initialize accepts no arguments" {
		t.Fatalf("argument error = %v", err)
	}
	if runningAsSetupDatabaseServiceIdentity() {
		t.Skip("test process is the fixed service identity")
	}
	var stdout bytes.Buffer
	if err := runSetupDatabaseInitialize(nil, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("wrong identity error=%v stdout=%q", err, stdout.String())
	}
	dto, ok := decodeSetupDatabaseInitializeDTO(stdout.Bytes())
	if !ok || dto.Status != setupDatabaseInitializeStatusFailed || dto.Checkpoint != setupDatabaseInitializeCheckpointAdmission {
		t.Fatalf("wrong identity DTO=%q (%#v, %v)", stdout.String(), dto, ok)
	}
	if strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/etc") {
		t.Fatalf("wrong identity output leaked private detail: %q", stdout.String())
	}
}

func TestRunSetupDatabaseInitializeRejectsUntrustedAuthorityBeforeDatabase(t *testing.T) {
	called := false
	var stdout bytes.Buffer
	err := runSetupDatabaseInitializeWithAuthority(
		nil,
		&stdout,
		func() bool { return true },
		func() (setup.InstallationDocument, bool) { return setup.InstallationDocument{}, false },
		func() bool { return true },
		func() (setupapply.ReleaseDatabaseSchemaPolicy, bool) {
			return testSetupDatabaseInitializePolicy(), true
		},
		func(context.Context, setup.InstallationDocument, setupapply.ReleaseDatabaseSchemaPolicy) (setupDatabaseInitializeDTO, error) {
			called = true
			return successfulSetupDatabaseInitializeDTO(), nil
		},
	)
	if err != nil || called {
		t.Fatalf("untrusted authority error=%v database=%v", err, called)
	}
	dto, ok := decodeSetupDatabaseInitializeDTO(stdout.Bytes())
	if !ok || dto.Status != setupDatabaseInitializeStatusFailed || dto.Checkpoint != setupDatabaseInitializeCheckpointAdmission {
		t.Fatalf("untrusted authority DTO=%q (%#v, %v)", stdout.String(), dto, ok)
	}
	if strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/etc") {
		t.Fatalf("untrusted authority output leaked private detail: %q", stdout.String())
	}
}

func TestRunSetupDatabaseInitializeWritesClosedKnownFailure(t *testing.T) {
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test", ActiveKeyID: "active.key-1", AllowedNextcloudOrigins: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = runSetupDatabaseInitializeWithAuthority(
		nil, &output, func() bool { return true },
		func() (setup.InstallationDocument, bool) { return plan.Authority.Installation, true },
		func() bool { return true },
		func() (setupapply.ReleaseDatabaseSchemaPolicy, bool) {
			return testSetupDatabaseInitializePolicy(), true
		},
		func(context.Context, setup.InstallationDocument, setupapply.ReleaseDatabaseSchemaPolicy) (setupDatabaseInitializeDTO, error) {
			return setupDatabaseInitializeDTO{}, newSetupDatabaseInitializeFailure(setupDatabaseInitializeCheckpointDBConnect, 0)
		},
	)
	if err != nil {
		t.Fatalf("runSetupDatabaseInitializeWithAuthority() error = %v", err)
	}
	dto, ok := decodeSetupDatabaseInitializeDTO(output.Bytes())
	if !ok || dto.Status != setupDatabaseInitializeStatusFailed || dto.Checkpoint != setupDatabaseInitializeCheckpointDBConnect || dto.MigrationVersion != 0 {
		t.Fatalf("failure DTO = %q (%#v, %v)", output.String(), dto, ok)
	}
}

func TestRunSetupDatabaseInitializeRejectsCandidateAndPolicyBeforeDatabase(t *testing.T) {
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test", ActiveKeyID: "active.key-1", AllowedNextcloudOrigins: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		candidate func() bool
		policy    func() (setupapply.ReleaseDatabaseSchemaPolicy, bool)
	}{
		{
			name:      "candidate",
			candidate: func() bool { return false },
			policy: func() (setupapply.ReleaseDatabaseSchemaPolicy, bool) {
				return testSetupDatabaseInitializePolicy(), true
			},
		},
		{
			name:      "policy",
			candidate: func() bool { return true },
			policy: func() (setupapply.ReleaseDatabaseSchemaPolicy, bool) {
				return setupapply.ReleaseDatabaseSchemaPolicy{}, false
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			var stdout bytes.Buffer
			err := runSetupDatabaseInitializeWithAuthority(
				nil,
				&stdout,
				func() bool { return true },
				func() (setup.InstallationDocument, bool) { return plan.Authority.Installation, true },
				test.candidate,
				test.policy,
				func(context.Context, setup.InstallationDocument, setupapply.ReleaseDatabaseSchemaPolicy) (setupDatabaseInitializeDTO, error) {
					called = true
					return successfulSetupDatabaseInitializeDTO(), nil
				},
			)
			if err != nil || called {
				t.Fatalf("error=%v database=%v", err, called)
			}
			dto, ok := decodeSetupDatabaseInitializeDTO(stdout.Bytes())
			if !ok || dto.Status != setupDatabaseInitializeStatusFailed || dto.Checkpoint != setupDatabaseInitializeCheckpointAdmission {
				t.Fatalf("admission DTO=%q (%#v, %v)", stdout.String(), dto, ok)
			}
			if strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/etc") {
				t.Fatalf("admission output leaked private detail: %q", stdout.String())
			}
		})
	}
}

func TestSetupDatabaseInitializeSchemaPolicyEncodingIsStrict(t *testing.T) {
	policy := setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 2, CandidateMaximum: 4, HasAcceptedCurrent: true, CurrentMinimum: 1, CurrentMaximum: 4}
	encoded, ok := formatSetupDatabaseInitializeSchemaPolicy(policy)
	if !ok || encoded != "1:2:4:1:1:4" {
		t.Fatalf("encoded policy=%q ok=%v", encoded, ok)
	}
	t.Setenv(setupDatabaseInitializeSchemaPolicyEnv, encoded)
	decoded, ok := loadSetupDatabaseInitializeSchemaPolicy()
	if !ok || decoded != policy {
		t.Fatalf("decoded policy=%#v ok=%v", decoded, ok)
	}
	forward := policy
	forward.ForwardAware = true
	encodedForward, ok := formatSetupDatabaseInitializeSchemaPolicy(forward)
	if !ok || encodedForward != "2:2:4:1:1:4" {
		t.Fatalf("forward policy=%q ok=%v", encodedForward, ok)
	}
	t.Setenv(setupDatabaseInitializeSchemaPolicyEnv, encodedForward)
	decoded, ok = loadSetupDatabaseInitializeSchemaPolicy()
	if !ok || decoded != forward {
		t.Fatalf("decoded forward policy=%#v ok=%v", decoded, ok)
	}
	for _, value := range []string{"", "1:2:4:0:1:4", "1:02:4:1:1:4", "1:2:4:1:1", "1:4:2:1:1:4"} {
		t.Setenv(setupDatabaseInitializeSchemaPolicyEnv, value)
		if _, ok := loadSetupDatabaseInitializeSchemaPolicy(); ok {
			t.Fatalf("accepted noncanonical policy %q", value)
		}
	}
}

func successfulSetupDatabaseInitializeDTO() setupDatabaseInitializeDTO {
	return setupDatabaseInitializeDTO{
		Version: setupDatabaseInitializeVersion, Status: setupDatabaseInitializeStatusCompleted, SchemaVersion: 1,
	}
}

// decodeHistoricalSetupDatabaseInitializeV2DTO mirrors the strict decoder in
// the installed v2 parent. It is intentionally a test fixture rather than a
// production compatibility dependency: a v2 parent rejects the v3 failure
// union and reports only its generic unavailable result.
type historicalSetupDatabaseInitializeV2DTO struct {
	Version             int    `json:"version"`
	Migrations          bool   `json:"migrations"`
	CredentialAuthority bool   `json:"credential_authority"`
	Topology            bool   `json:"topology"`
	Capabilities        bool   `json:"capabilities"`
	Schema              bool   `json:"schema"`
	SchemaVersion       uint32 `json:"schema_version"`
}

const historicalSetupDatabaseInitializeVersion = 2

func decodeHistoricalSetupDatabaseInitializeV2DTO(data []byte) (historicalSetupDatabaseInitializeV2DTO, bool) {
	if len(data) == 0 || len(data) > maxSetupDatabaseInitializeDTO || bytes.IndexByte(data, 0) >= 0 {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	fields := make(map[string]json.RawMessage, 7)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return historicalSetupDatabaseInitializeV2DTO{}, false
		}
		if _, duplicate := fields[key]; duplicate {
			return historicalSetupDatabaseInitializeV2DTO{}, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return historicalSetupDatabaseInitializeV2DTO{}, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 7 {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	required := []string{"version", "migrations", "credential_authority", "topology", "capabilities", "schema", "schema_version"}
	for _, field := range required {
		if _, exists := fields[field]; !exists {
			return historicalSetupDatabaseInitializeV2DTO{}, false
		}
	}
	var dto historicalSetupDatabaseInitializeV2DTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["migrations"], &dto.Migrations) != nil ||
		json.Unmarshal(fields["credential_authority"], &dto.CredentialAuthority) != nil || json.Unmarshal(fields["topology"], &dto.Topology) != nil ||
		json.Unmarshal(fields["capabilities"], &dto.Capabilities) != nil || json.Unmarshal(fields["schema"], &dto.Schema) != nil ||
		json.Unmarshal(fields["schema_version"], &dto.SchemaVersion) != nil {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	if dto.Version != historicalSetupDatabaseInitializeVersion || !dto.Migrations || !dto.CredentialAuthority || !dto.Topology || !dto.Capabilities || !dto.Schema || dto.SchemaVersion == 0 {
		return historicalSetupDatabaseInitializeV2DTO{}, false
	}
	return dto, true
}

func testSetupDatabaseInitializeDependencies(calls *[]string) setupDatabaseInitializeDependencies {
	appendCall := func(value string) {
		if calls != nil {
			*calls = append(*calls, value)
		}
	}
	return setupDatabaseInitializeDependencies{
		openPool: func(context.Context) (*pgxpool.Pool, error) {
			appendCall("open")
			return new(pgxpool.Pool), nil
		},
		closePool: func(*pgxpool.Pool) { appendCall("close") },
		topology: func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
			appendCall("topology")
			return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
		},
		applyMigrations: func(context.Context, *pgxpool.Pool) (database.MigrationRun, error) {
			appendCall("migrations")
			return database.MigrationRun{Status: "ok"}, nil
		},
		requireCurrent: func(context.Context, *pgxpool.Pool) error {
			appendCall("current")
			return nil
		},
		inspectSchema: func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error) {
			appendCall("schema")
			return database.SchemaPlan{LatestVersion: 1}, nil
		},
		synchronize: func(context.Context, *pgxpool.Pool, string, []string) error {
			appendCall("synchronize")
			return nil
		},
		inspect: func(context.Context, *pgxpool.Pool) database.DoctorReport {
			appendCall("inspect")
			return database.DoctorReport{Status: "ok", Schema: database.SchemaReport{Status: "ok", CurrentVersion: 1, LatestVersion: 1, Pending: []int64{}}}
		},
	}
}

func testSetupDatabaseInitializePolicy() setupapply.ReleaseDatabaseSchemaPolicy {
	return setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 1, CandidateMaximum: 1}
}
