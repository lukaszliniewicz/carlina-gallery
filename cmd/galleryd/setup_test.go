package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupstate"
)

func TestRunArgsSetupDispatchesBeforeConfiguration(t *testing.T) {
	t.Setenv("CARLINA_ENVIRONMENT", "not-a-valid-environment")
	err := runArgs([]string{"setup"}, buildinfo.New("test", "none", "unknown"), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "setup requires a target") {
		t.Fatalf("runArgs(setup) error = %v", err)
	}
}

func TestRunSetupCheckValidatesFlagsBeforeAuthorityLoad(t *testing.T) {
	loadCalled := false
	probeCalls := 0
	dependencies := testSetupCheckDependencies(func(setupcheck.ReleaseTarget) setupstate.Result {
		loadCalled = true
		return setupstate.Result{}
	})
	dependencies.credentialAuthorityProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		probeCalls++
		return setupcheck.StatusPass
	}
	dependencies.httpReadinessProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		probeCalls++
		return setupcheck.StatusPass
	}
	for _, args := range [][]string{{"--target", "private"}, {"--timeout", "0s"}, {"unexpected"}} {
		if err := runSetupCheckWithDependencies(args, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err == nil {
			t.Fatalf("runSetupCheckWithDependencies(%q) error = nil", args)
		}
		if loadCalled || probeCalls != 0 {
			t.Fatalf("load/probes ran for invalid args %q: load=%t probes=%d", args, loadCalled, probeCalls)
		}
	}
}

func TestRunSetupCheckWritesCompleteUnsupportedReport(t *testing.T) {
	dependencies := testSetupCheckDependencies(func(target setupcheck.ReleaseTarget) setupstate.Result {
		if target != setupcheck.ReleaseTargetCandidate {
			t.Fatalf("target = %q", target)
		}
		return setupstate.Result{Code: setupstate.LoadInstallationUnavailable}
	})
	var stdout bytes.Buffer
	err := runSetupCheckWithDependencies([]string{"--json", "--target", "candidate", "--timeout", "1s"}, &stdout, &bytes.Buffer{}, dependencies)
	if err == nil || err.Error() != "setup check failed" {
		t.Fatalf("runSetupCheckWithDependencies() error = %v", err)
	}
	if !strings.Contains(stdout.String(), `"authority_load"`) || !strings.Contains(stdout.String(), `"supported":false`) {
		t.Fatalf("setup output missing complete report: %s", stdout.String())
	}
	if strings.Contains(stdout.String(), "CARLINA_") {
		t.Fatalf("setup output leaked configuration: %s", stdout.String())
	}
}

func TestRunSetupCheckDeadlineAfterAuthorityLoadSkipsInspectors(t *testing.T) {
	base, stop := context.WithCancel(context.Background())
	defer stop()
	inspected := false
	dependencies := setupCheckDependencies{
		load: func(setupcheck.ReleaseTarget) setupstate.Result {
			stop()
			return setupstate.Result{Code: setupstate.LoadInstallationUnavailable}
		},
		inspectCore: func(context.Context, setupcheck.Input) setupcheck.Report {
			inspected = true
			return setupcheck.Report{}
		},
		inspectInfra: func(context.Context, setupcheck.Input) setupcheck.InfrastructureReport {
			inspected = true
			return setupcheck.InfrastructureReport{}
		},
		databaseProbe: func(context.Context) setupcheck.DatabaseObservation {
			inspected = true
			return setupcheck.DatabaseObservation{}
		},
		credentialAuthorityProbe: func(context.Context, setupcheck.Input) setupcheck.Status {
			inspected = true
			return setupcheck.StatusBlocked
		},
		httpReadinessProbe: func(context.Context, setupcheck.Input) setupcheck.Status {
			inspected = true
			return setupcheck.StatusBlocked
		},
		newSignalScope: func() (context.Context, context.CancelFunc) { return base, func() {} },
	}
	var stdout bytes.Buffer
	err := runSetupCheckWithDependencies([]string{"--json", "--timeout", "1s"}, &stdout, &bytes.Buffer{}, dependencies)
	if err == nil || err.Error() != "setup check failed" {
		t.Fatalf("deadline result = %v", err)
	}
	if inspected {
		t.Fatal("inspector ran after authority-load deadline")
	}
	if !strings.Contains(stdout.String(), `"supported":false`) {
		t.Fatalf("deadline report missing: %s", stdout.String())
	}
}

func TestRunSetupCheckSkipsAuthorityBoundObservationsWhenAuthorityIsUnavailable(t *testing.T) {
	legacyCalls := 0
	authorityBoundCalls := 0
	dependencies := testSetupCheckDependencies(func(setupcheck.ReleaseTarget) setupstate.Result {
		return setupstate.Result{Code: setupstate.LoadReleaseStateUnavailable}
	})
	dependencies.inspectCore = func(context.Context, setupcheck.Input) setupcheck.Report { legacyCalls++; return setupcheck.Report{} }
	dependencies.inspectInfra = func(context.Context, setupcheck.Input) setupcheck.InfrastructureReport {
		legacyCalls++
		return setupcheck.InfrastructureReport{}
	}
	dependencies.databaseProbe = func(context.Context) setupcheck.DatabaseObservation {
		legacyCalls++
		return setupcheck.DatabaseObservation{}
	}
	dependencies.credentialAuthorityProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		authorityBoundCalls++
		return setupcheck.StatusPass
	}
	dependencies.httpReadinessProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		authorityBoundCalls++
		return setupcheck.StatusPass
	}
	if err := runSetupCheckWithDependencies([]string{"--json"}, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err == nil || err.Error() != "setup check failed" {
		t.Fatalf("unavailable authority check error = %v", err)
	}
	if legacyCalls != 3 || authorityBoundCalls != 0 {
		t.Fatalf("legacy/authority-bound inspection calls = %d/%d, want 3/0", legacyCalls, authorityBoundCalls)
	}
}

func TestRunSetupCheckProjectsCredentialAndHTTPObservationsAfterReadyLoad(t *testing.T) {
	var calls []string
	dependencies := testSetupCheckDependencies(func(target setupcheck.ReleaseTarget) setupstate.Result {
		calls = append(calls, "load:"+string(target))
		return setupstate.Result{Code: setupstate.LoadReady, Input: setupcheck.Input{}}
	})
	dependencies.inspectCore = func(context.Context, setupcheck.Input) setupcheck.Report {
		calls = append(calls, "core")
		return setupcheck.Report{}
	}
	dependencies.inspectInfra = func(context.Context, setupcheck.Input) setupcheck.InfrastructureReport {
		calls = append(calls, "infra")
		return setupcheck.InfrastructureReport{}
	}
	dependencies.databaseProbe = func(context.Context) setupcheck.DatabaseObservation {
		calls = append(calls, "database")
		return setupcheck.DatabaseObservation{}
	}
	dependencies.credentialAuthorityProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		calls = append(calls, "credential")
		return setupcheck.StatusPass
	}
	dependencies.httpReadinessProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		calls = append(calls, "readiness")
		return setupcheck.StatusFail
	}
	var stdout bytes.Buffer
	err := runSetupCheckWithDependencies([]string{"--json", "--target", "current"}, &stdout, &bytes.Buffer{}, dependencies)
	if err == nil || err.Error() != "setup check failed" {
		t.Fatalf("check error = %v", err)
	}
	if got, want := strings.Join(calls, ","), "load:current,core,infra,database,credential,readiness"; got != want {
		t.Fatalf("observation order = %q, want %q", got, want)
	}
	var report setupcheck.AggregateReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if status := setupCheckAggregateStatus(t, report, setupcheck.AggregateCheckKeyAuthority); status != setupcheck.StatusPass {
		t.Fatalf("credential authority status = %s", status)
	}
	if status := setupCheckAggregateStatus(t, report, setupcheck.AggregateCheckHTTPReadiness); status != setupcheck.StatusFail {
		t.Fatalf("HTTP readiness status = %s", status)
	}
}

func TestRunSetupCheckCancellationBetweenObservationsSkipsLaterProbe(t *testing.T) {
	base, stop := context.WithCancel(context.Background())
	defer stop()
	readinessCalls := 0
	dependencies := testSetupCheckDependencies(func(setupcheck.ReleaseTarget) setupstate.Result {
		return setupstate.Result{Code: setupstate.LoadReady}
	})
	dependencies.credentialAuthorityProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		stop()
		return setupcheck.StatusPass
	}
	dependencies.httpReadinessProbe = func(context.Context, setupcheck.Input) setupcheck.Status {
		readinessCalls++
		return setupcheck.StatusPass
	}
	dependencies.newSignalScope = func() (context.Context, context.CancelFunc) { return base, func() {} }
	if err := runSetupCheckWithDependencies([]string{"--json"}, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err == nil || err.Error() != "setup check failed" {
		t.Fatalf("cancelled check error = %v", err)
	}
	if readinessCalls != 0 {
		t.Fatalf("readiness probe ran after cancellation: %d", readinessCalls)
	}
}

func TestRunSetupCheckRejectsMissingObservationDependenciesBeforeLoad(t *testing.T) {
	loadCalls := 0
	dependencies := testSetupCheckDependencies(func(setupcheck.ReleaseTarget) setupstate.Result {
		loadCalls++
		return setupstate.Result{}
	})
	dependencies.credentialAuthorityProbe = nil
	if err := runSetupCheckWithDependencies(nil, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err == nil || err.Error() != "setup check dependencies unavailable" {
		t.Fatalf("missing dependency error = %v", err)
	}
	if loadCalls != 0 {
		t.Fatalf("authority load ran with missing dependency: %d", loadCalls)
	}
}

func TestObserveSetupHTTPReadinessUsesClosedReadinessMapping(t *testing.T) {
	const revision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	health := fmt.Sprintf(`{"status":"ready","checked_at":%q,"checks":[{"name":"derivative_store","status":"ok"},{"name":"database","status":"ok"}]}`,
		time.Now().UTC().Format(time.RFC3339Nano))
	version := func(commit string) string {
		return fmt.Sprintf(`{"name":"carlina-gallery","version":"test","commit":%q,"build_time":"2026-08-12T12:00:00Z"}`, commit)
	}
	servedVersion := version(revision)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/health/ready":
			_, _ = writer.Write([]byte(health))
		case "/api/v1/version":
			_, _ = writer.Write([]byte(servedVersion))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ListenOrigin: server.URL, AllowedNextcloudOrigins: []string{},
		ReleaseTrustKeyID: "release-test", ActiveKeyID: "active-key-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := setupcheck.Input{Installation: plan.Authority.Installation, ReleaseManifest: setup.ReleaseManifest{Revision: revision}}
	if got := observeSetupHTTPReadiness(context.Background(), input); got != setupcheck.StatusPass {
		t.Fatalf("ready mapping = %s", got)
	}
	servedVersion = version("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if got := observeSetupHTTPReadiness(context.Background(), input); got != setupcheck.StatusFail {
		t.Fatalf("revision conflict mapping = %s", got)
	}
	input.Installation.Digest = ""
	if got := observeSetupHTTPReadiness(context.Background(), input); got != setupcheck.StatusBlocked {
		t.Fatalf("invalid authority mapping = %s", got)
	}
}

func TestRunSetupRejectsDatabaseProbeArguments(t *testing.T) {
	err := runSetup([]string{"database-probe", "private"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "accepts no arguments") {
		t.Fatalf("runSetup(database-probe) error = %v", err)
	}
}

func TestRunSetupRejectsDatabaseInitializeArguments(t *testing.T) {
	err := runSetup([]string{"database-initialize", "private"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "accepts no arguments") {
		t.Fatalf("runSetup(database-initialize) error = %v", err)
	}
}

func testSetupCheckDependencies(load func(setupcheck.ReleaseTarget) setupstate.Result) setupCheckDependencies {
	return setupCheckDependencies{
		load: load,
		inspectCore: func(context.Context, setupcheck.Input) setupcheck.Report {
			return setupcheck.Report{}
		},
		inspectInfra: func(context.Context, setupcheck.Input) setupcheck.InfrastructureReport {
			return setupcheck.InfrastructureReport{}
		},
		databaseProbe: func(context.Context) setupcheck.DatabaseObservation {
			return setupcheck.DatabaseObservation{}
		},
		credentialAuthorityProbe: func(context.Context, setupcheck.Input) setupcheck.Status {
			return setupcheck.StatusBlocked
		},
		httpReadinessProbe: func(context.Context, setupcheck.Input) setupcheck.Status {
			return setupcheck.StatusBlocked
		},
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}
}

func setupCheckAggregateStatus(t *testing.T, report setupcheck.AggregateReport, code setupcheck.AggregateCheckCode) setupcheck.Status {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			return check.Status
		}
	}
	t.Fatalf("missing aggregate check %q", code)
	return ""
}

func TestDecodeSetupDatabaseProbeDTOStrict(t *testing.T) {
	valid := []byte(`{"version":1,"topology":"pass","capabilities":"fail","schema":"blocked"}`)
	observation, ok := decodeSetupDatabaseProbeDTO(valid)
	if !ok || observation.Topology != setupcheck.StatusPass || observation.Capabilities != setupcheck.StatusFail || observation.Schema != setupcheck.StatusBlocked {
		t.Fatalf("decode valid DTO = %#v, %v", observation, ok)
	}
	for _, value := range [][]byte{
		[]byte(`{"version":1,"topology":"pass","capabilities":"pass","schema":"not_applicable"}`),
		[]byte(`{"version":1,"topology":"pass","capabilities":"pass","schema":"pass","private":"x"}`),
		[]byte(`{"version":1,"topology":"pass","capabilities":"pass","schema":"pass"}{}`),
		[]byte(`{"version":1,"version":1,"topology":"pass","capabilities":"pass","schema":"pass"}`),
		bytes.Repeat([]byte("x"), maxSetupDatabaseProbeDTO+1),
	} {
		if _, ok := decodeSetupDatabaseProbeDTO(value); ok {
			t.Fatalf("decoded invalid DTO %q", value)
		}
	}
}

func TestDatabaseCapabilityProjectionNeverUsesMessages(t *testing.T) {
	if got := projectDatabaseSchema("private schema error"); got != setupcheck.StatusBlocked {
		t.Fatalf("schema projection = %s", got)
	}
	if got := projectDatabaseCapabilities(databaseDoctorWithConnectionFailure()); got != setupcheck.StatusBlocked {
		t.Fatalf("capability projection = %s", got)
	}
}

func databaseDoctorWithConnectionFailure() database.DoctorReport {
	return database.DoctorReport{Status: "error", Probes: []database.CapabilityProbe{{Name: "connection", Status: "error", Message: "private connection details"}}}
}
