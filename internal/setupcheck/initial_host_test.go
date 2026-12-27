package setupcheck

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestInitialHostInspectorAcceptsCleanAbsentFirstInstallState(t *testing.T) {
	document, probe, runner, files := initialHostFixture(t)
	beforePaths := cloneInitialHostPaths(probe.paths)
	status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
	if status != InitialHostPreflightPass {
		t.Fatalf("clean initial preflight = %q", status)
	}
	if !reflect.DeepEqual(probe.paths, beforePaths) || len(files.calls) != 0 {
		t.Fatalf("preflight mutated observations or inspected later runtime files: paths=%#v calls=%#v", probe.paths, files.calls)
	}
	if len(runner.calls) == 0 {
		t.Fatal("preflight skipped fixed infrastructure observations")
	}
}

func TestInitialHostInspectorPermitsMissingServiceAccountAndLaterObjects(t *testing.T) {
	document, probe, runner, files := initialHostFixture(t)
	probe.account = AccountObservation{}
	status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
	if status != InitialHostPreflightPass {
		t.Fatalf("missing account/later objects preflight = %q", status)
	}
}

func TestInitialHostInspectorFailsClosedForHostAndFilesystemMatrix(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(setup.InstallationDocument, *fakeProbe)
		want   InitialHostPreflightStatus
	}{
		{name: "wrong architecture", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) { probe.host.GOARCH = "arm64" }, want: InitialHostPreflightUnsupported},
		{name: "wrong release", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) { probe.host.Ubuntu2404 = false }, want: InitialHostPreflightUnsupported},
		{name: "no systemd", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) { probe.host.PID1Systemd = false }, want: InitialHostPreflightUnsupported},
		{name: "container", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) { probe.host.Platform = PlatformContainer }, want: InitialHostPreflightUnsupported},
		{name: "profile platform mismatch", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.host.Platform = PlatformWSL2
			if document.Profile != setup.ProfileUbuntu2404 {
				t.Fatal("fixture profile changed")
			}
		}, want: InitialHostPreflightUnsupported},
		{name: "unknown storage filesystem", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.paths[document.DataRoot] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeDirectory, UID: 0, GID: probe.account.GID, Mode: 0o750, Filesystem: FilesystemUnknown}
		}, want: InitialHostPreflightUnavailable},
		{name: "unsupported storage filesystem", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.paths[document.ReleaseRoot] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeDirectory, UID: 0, GID: 0, Mode: 0o755, Filesystem: Filesystem9P}
		}, want: InitialHostPreflightUnsupported},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			test.adjust(document, probe)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
			if status != test.want {
				t.Fatalf("preflight = %q, want %q", status, test.want)
			}
		})
	}
}

func TestInitialHostInspectorRejectsUnsafeAndConflictingProtectedObjects(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(setup.InstallationDocument, *fakeProbe)
		want   InitialHostPreflightStatus
	}{
		{name: "unsafe ancestor for missing target", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) {
			observation := probe.paths["/private"]
			observation.AncestorsSafe = false
			probe.paths["/private"] = observation
		}, want: InitialHostPreflightUnsafe},
		{name: "symlink final", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.paths[document.ReleaseRoot] = PathObservation{Exists: true, Kind: NodeSymlink}
		}, want: InitialHostPreflightUnsafe},
		{name: "special final", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.paths[document.ReleaseRoot] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeSpecial}
		}, want: InitialHostPreflightUnsafe},
		{name: "wrong root metadata", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.paths[document.RecoveryDirectory] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeDirectory, UID: 0, GID: 0, Mode: 0o755}
		}, want: InitialHostPreflightConflict},
		{name: "service object before service account", adjust: func(document setup.InstallationDocument, probe *fakeProbe) {
			probe.account = AccountObservation{}
			probe.paths[document.ActiveKeyFile] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeFile, UID: 42, GID: 42, Mode: 0o600}
		}, want: InitialHostPreflightConflict},
		{name: "malformed service account", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) {
			probe.account = AccountObservation{Exists: true, UID: 0, GID: 42, NoLoginShell: true, NoOrdinaryHome: true}
		}, want: InitialHostPreflightConflict},
		{name: "unsafe current release link", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) {
			probe.releaseLink = ReleaseLinkObservation{Exists: true, IsSymlink: true, UID: 0, GID: 0, Inode: 1, Target: "releases/a"}
		}, want: InitialHostPreflightUnsafe},
		{name: "conflicting current release object", adjust: func(_ setup.InstallationDocument, probe *fakeProbe) {
			probe.releaseLink = ReleaseLinkObservation{Exists: true, AncestorsSafe: true, UID: 0, GID: 0, Inode: 1}
		}, want: InitialHostPreflightConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			test.adjust(document, probe)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
			if status != test.want {
				t.Fatalf("preflight = %q, want %q", status, test.want)
			}
		})
	}
}

func TestInitialHostInspectorFailsClosedForInfrastructureAndCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		adjust  func(*fakeInfrastructureRunner)
		context func() context.Context
		want    InitialHostPreflightStatus
	}{
		{name: "missing required package", adjust: func(runner *fakeInfrastructureRunner) {
			runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: infrastructurePackages[0].name}, nil, errInfrastructurePackageAbsent)
		}, context: context.Background, want: InitialHostPreflightConflict},
		{name: "malformed package evidence", adjust: func(runner *fakeInfrastructureRunner) {
			runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, []byte("malformed"), nil)
		}, context: context.Background, want: InitialHostPreflightUnavailable},
		{name: "unhealthy exact cluster", adjust: func(runner *fakeInfrastructureRunner) {
			runner.set(infrastructureRequest{kind: infrastructurePGClusters}, []byte("[]"), nil)
		}, context: context.Background, want: InitialHostPreflightConflict},
		{name: "unhealthy exact cluster unit", adjust: func(runner *fakeInfrastructureRunner) {
			runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: postgresClusterUnit}, []byte("LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=enabled\nFragmentPath=/lib/systemd/system/postgresql@.service\nDropInPaths=\n"), nil)
		}, context: context.Background, want: InitialHostPreflightConflict},
		{name: "cancelled", adjust: func(*fakeInfrastructureRunner) {}, context: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, want: InitialHostPreflightUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			test.adjust(runner)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(test.context(), document)
			if status != test.want {
				t.Fatalf("preflight = %q, want %q", status, test.want)
			}
		})
	}
}

func TestInitialHostInspectorFailsClosedForICCProfileObservation(t *testing.T) {
	for _, test := range []struct {
		name      string
		configure func(*fakeUnitFileObserver)
		want      InitialHostPreflightStatus
	}{
		{name: "missing or invalid profile", configure: func(observer *fakeUnitFileObserver) { observer.systemICC = false }, want: InitialHostPreflightConflict},
		{name: "unexpected observation failure", configure: func(observer *fakeUnitFileObserver) {
			observer.systemICCError = errors.New("private ICC observation failure")
		}, want: InitialHostPreflightUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			test.configure(files)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
			if status != test.want {
				t.Fatalf("ICC preflight = %q, want %q", status, test.want)
			}
		})
	}
}

func TestInitialHostInspectorRejectsEachExtendedPrerequisiteMismatch(t *testing.T) {
	for _, packageSpec := range infrastructurePackages[infrastructureCorePackageCount:] {
		t.Run("missing "+packageSpec.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: packageSpec.name}, []byte("not-installed\t16.11-0ubuntu0.24.04.1\n"), nil)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
			if status != InitialHostPreflightConflict {
				t.Fatalf("missing %s preflight = %q, want %q", packageSpec.name, status, InitialHostPreflightConflict)
			}
		})
		t.Run("wrong source "+packageSpec.name, func(t *testing.T) {
			document, probe, runner, files := initialHostFixture(t)
			wrongComponent := "main"
			if packageSpec.component == wrongComponent {
				wrongComponent = "universe"
			}
			runner.set(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: packageSpec.name}, []byte(capturedNoblePackagePolicy(packageSpec.name, wrongComponent)), nil)
			status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
			if status != InitialHostPreflightConflict {
				t.Fatalf("wrong source %s preflight = %q, want %q", packageSpec.name, status, InitialHostPreflightConflict)
			}
		})
	}
}

func initialHostFixture(t *testing.T) (setup.InstallationDocument, *fakeProbe, *fakeInfrastructureRunner, *fakeUnitFileObserver) {
	t.Helper()
	input, probe := supportedInput(t)
	for _, expectation := range initialHostPathExpectations(input.Installation) {
		probe.paths[expectation.path] = PathObservation{Exists: false, AncestorsSafe: true}
	}
	probe.paths["/private"] = PathObservation{Exists: true, AncestorsSafe: true, Kind: NodeDirectory, UID: 0, GID: 0, Mode: 0o755, Filesystem: FilesystemExt4}
	probe.paths["/private/config"] = PathObservation{Exists: false, AncestorsSafe: true}
	probe.releaseLink = ReleaseLinkObservation{Exists: false, AncestorsSafe: true}
	runner, files := happyInfrastructureFakes(input.Installation)
	return input.Installation, probe, runner, files
}

func cloneInitialHostPaths(paths map[string]PathObservation) map[string]PathObservation {
	result := make(map[string]PathObservation, len(paths))
	for path, observation := range paths {
		result[path] = observation
	}
	return result
}

func TestInitialHostInspectorHostProbeFailureIsClosed(t *testing.T) {
	document, probe, runner, files := initialHostFixture(t)
	probe.hostErr = errors.New("private host failure")
	status := newInitialHostInspectorForTest(probe, newInfrastructureInspectorForTest(runner, files)).InspectInitialHost(context.Background(), document)
	if status != InitialHostPreflightUnavailable {
		t.Fatalf("host probe failure = %q", status)
	}
}
