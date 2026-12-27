package setupcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestInfrastructureInspectorClosedOutcomes(t *testing.T) {
	input := infrastructureInput(t)
	document := input.Installation
	t.Run("captured noble happy shapes", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		for _, code := range []InfrastructureCheckCode{
			InfrastructureCheckAuthority, InfrastructureCheckPackages, InfrastructureCheckICCProfile, InfrastructureCheckPostgresCluster,
			InfrastructureCheckPostgresUnit, InfrastructureCheckUnitFiles, InfrastructureCheckUnitVerify,
			InfrastructureCheckUnitState, InfrastructureCheckEnvironmentContent,
		} {
			requireInfrastructureStatus(t, report, code, StatusPass)
		}
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckSourceWorkerState, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckOptionalUnits, StatusNotApplicable)
		if report.Version != InfrastructureReportVersion {
			t.Fatalf("infrastructure report version = %d, want %d", report.Version, InfrastructureReportVersion)
		}
		if len(report.Checks) != len(infrastructureCheckOrder) {
			t.Fatalf("infrastructure check count = %d, want %d", len(report.Checks), len(infrastructureCheckOrder))
		}
		for index, code := range infrastructureCheckOrder {
			if report.Checks[index].Code != code {
				t.Fatalf("infrastructure check %d = %q, want %q", index, report.Checks[index].Code, code)
			}
		}
		if !report.Supported {
			t.Fatal("complete matching infrastructure reported unsupported")
		}
		assertInfrastructureRedacted(t, report, document.UnitDirectory, "16.11-0ubuntu0.24.04.1")
	})
	t.Run("missing package is mismatch", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: infrastructurePackages[0].name}, []byte("not-installed\t16.11-0ubuntu0.24.04.1\n"), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusFail)
	})
	t.Run("ICC profile mismatch is fail", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.systemICC = false
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckICCProfile, StatusFail)
	})
	t.Run("ICC profile observation error blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.systemICCError = errors.New("private ICC observation failure")
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckICCProfile, StatusBlocked)
		assertInfrastructureRedacted(t, report, "private ICC observation failure")
	})
	t.Run("documented dpkg absent outcome is mismatch", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: infrastructurePackages[0].name}, nil, errInfrastructurePackageAbsent)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusFail)
	})
	t.Run("malformed apt output blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, []byte("private malformed https://origin.invalid\n"), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusBlocked)
		assertInfrastructureRedacted(t, report, "origin.invalid")
	})
	t.Run("oversized output blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, bytes.Repeat([]byte("x"), maxInfrastructureCommandOutput+1), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusBlocked)
	})
	t.Run("third party source fails", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, []byte(capturedThirdPartyGlobalPolicy), nil)
		runner.set(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: infrastructurePackages[0].name}, []byte(capturedThirdPartyPackagePolicy(infrastructurePackages[0].name)), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusFail)
	})
	t.Run("two compatible installed sources pass", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, []byte(capturedNobleRealisticGlobalPolicy), nil)
		runner.set(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: infrastructurePackages[0].name}, []byte(capturedNobleTwoSourcePackagePolicy(infrastructurePackages[0].name)), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusPass)
	})
	t.Run("duplicate systemctl property blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: postgresClusterUnit}, []byte("LoadState=loaded\nLoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled-runtime\nFragmentPath=/lib/systemd/system/postgresql@.service\nDropInPaths=\n"), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPostgresUnit, StatusBlocked)
	})
	t.Run("timeout and nonzero block", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructurePGClusters}, nil, context.DeadlineExceeded)
		runner.set(infrastructureRequest{kind: infrastructureSystemdAnalyzeVerify, unitPaths: unitPathsFor(document.UnitDirectory)}, nil, errors.New("private nonzero /etc/carlina"))
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPostgresCluster, StatusBlocked)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitVerify, StatusBlocked)
		assertInfrastructureRedacted(t, report, "/etc/carlina", "nonzero")
	})
	t.Run("malformed cluster blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructurePGClusters}, []byte(`{"version":16}`), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPostgresCluster, StatusBlocked)
	})
	t.Run("duplicate matching cluster fails", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructurePGClusters}, []byte("["+capturedNobleClusterRecord+","+capturedNobleClusterRecord+"]"), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckPostgresCluster, StatusFail)
	})
	t.Run("missing unit file fails and verification blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.matches[unitPathsFor(document.UnitDirectory)[0]] = false
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitFiles, StatusFail)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitVerify, StatusBlocked)
	})
	t.Run("unit content mismatch fails", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.contentActual[unitPathsFor(document.UnitDirectory)[0]] = []byte("drift\n")
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusFail)
	})
	t.Run("unit content observation error blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.errors[unitPathsFor(document.UnitDirectory)[0]] = errors.New("private read failure")
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusBlocked)
		assertInfrastructureRedacted(t, report, "private read failure")
	})
	t.Run("environment content drift fails", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.contentActual[document.EnvironmentFile] = []byte("drift\n")
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckEnvironmentContent, StatusFail)
	})
	t.Run("environment content observation error blocks", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		files.errors[document.EnvironmentFile] = errors.New("private environment read failure")
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckEnvironmentContent, StatusBlocked)
		assertInfrastructureRedacted(t, report, "private environment read failure")
	})
	t.Run("legacy signed runtime contract blocks", func(t *testing.T) {
		missing := input
		missing.ReleaseManifest.RuntimeContract = setup.ReleaseRuntimeContractV1
		runner, observer := happyInfrastructureFakes(document)
		report := newInfrastructureInspectorForTest(runner, observer).InspectInfrastructure(context.Background(), missing)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusBlocked)
	})
	t.Run("sealed mismatched media identity fails runtime support and aggregate", func(t *testing.T) {
		mismatch := input
		manifest := mismatch.ReleaseManifest
		manifest.MediaStackIdentity = "vips-8.18.4-jxl-0.12.0-libraw-0.22.2-tiff-v1"
		sealed, err := setup.SealReleaseManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
		mismatch.ReleaseManifest = sealed
		runner, files := happyInfrastructureFakes(document)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), mismatch)
		requireInfrastructureStatus(t, report, InfrastructureCheckEnvironmentContent, StatusFail)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusFail)
		if report.Supported {
			t.Fatal("mismatched media identity reported supported infrastructure")
		}
		aggregate := ComposeAggregate(AggregateInput{
			Authority: AuthorityLoadReady, Core: completeCoreReport(), Infrastructure: report,
			Database: DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
		})
		requireAggregateStatus(t, aggregate, AggregateCheckEnvironmentContent, StatusFail)
		requireAggregateStatus(t, aggregate, AggregateCheckUnitContent, StatusFail)
		if aggregate.Supported {
			t.Fatal("mismatched media identity reported supported aggregate")
		}
	})
	for _, unit := range runtimecontract.InitialBaselineLifecycleUnits() {
		t.Run("initial lifecycle service must be enabled and active: "+unit, func(t *testing.T) {
			runner, files := happyInfrastructureFakes(document)
			runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: unit}, []byte(capturedNobleClusterShow), nil)
			report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
			requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusFail)
		})
	}
	t.Run("source lifecycle is required with its exact fragment", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: runtimecontract.SourceWorkerUnitName}, []byte(capturedNobleInactiveAppShowAt(filepath.Join(document.UnitDirectory, runtimecontract.SourceWorkerUnitName))), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusFail)
		requireInfrastructureStatus(t, report, InfrastructureCheckSourceWorkerState, StatusFail)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusPass)
		if report.Supported {
			t.Fatal("inactive source worker reported supported")
		}
	})
	t.Run("source rejects an effective fragment override", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: runtimecontract.SourceWorkerUnitName}, []byte(capturedNobleAppShowAt("/private/other-source.service")), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckSourceWorkerState, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusFail)
	})
	t.Run("effective unit fragment mismatch fails signed identity", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: requiredCarlinaUnits[0]}, []byte(capturedNobleAppShowAt("/private/other.service")), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusFail)
		assertInfrastructureRedacted(t, report, "/private/other.service")
	})
	t.Run("effective unit drop-in fails signed identity", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		value := strings.Replace(capturedNobleAppShowAt(filepath.Join(document.UnitDirectory, requiredCarlinaUnits[0])), "DropInPaths=", "DropInPaths=/private/override.conf", 1)
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: requiredCarlinaUnits[0]}, []byte(value), nil)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusPass)
		requireInfrastructureStatus(t, report, InfrastructureCheckUnitContent, StatusFail)
		assertInfrastructureRedacted(t, report, "/private/override.conf")
	})
	t.Run("invalid authority does not invoke adapters", func(t *testing.T) {
		runner, files := happyInfrastructureFakes(document)
		invalid := input
		invalid.Installation.ReleaseRoot = "/"
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), invalid)
		requireInfrastructureStatus(t, report, InfrastructureCheckAuthority, StatusFail)
		if len(runner.calls) != 0 || len(files.calls) != 0 {
			t.Fatalf("invalid authority invoked adapters: %#v %#v", runner.calls, files.calls)
		}
	})
}

func TestInfrastructurePackageContractIncludesMediaBuilderPrerequisites(t *testing.T) {
	want := []string{
		"postgresql-16:main",
		"postgresql-client-16:main",
		"postgresql-16-pgvector:universe",
		"postgresql-16-postgis-3:universe",
		"postgresql-common:main",
		"libjson-perl:main",
		"systemd:main",
		"adduser:main",
		"ca-certificates:main",
		"icc-profiles-free:main",
		"bash:main",
		"build-essential:main",
		"binutils:main",
		"curl:main",
		"meson:universe",
		"ninja-build:universe",
		"pkg-config:main",
		"python3:main",
		"tar:main",
		"dpkg:main",
		"coreutils:main",
		"findutils:main",
		"grep:main",
		"sed:main",
		"mawk:main",
		"gzip:main",
		"xz-utils:main",
		"libglib2.0-dev:main",
		"libexpat1-dev:main",
		"libbrotli-dev:main",
		"libarchive-dev:main",
		"libexif-dev:main",
		"libheif-dev:universe",
		"libhwy-dev:universe",
		"libjpeg-dev:main",
		"liblcms2-dev:main",
		"libpng-dev:main",
		"libtiff-dev:main",
		"libwebp-dev:main",
		"zlib1g-dev:main",
	}
	got := make([]string, 0, len(infrastructurePackages))
	for _, packageSpec := range infrastructurePackages {
		got = append(got, packageSpec.name+":"+packageSpec.component)
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("infrastructure package contract = %q, want %q", got, want)
	}
}

func TestInfrastructureInspectorRejectsEachExtendedPrerequisiteMismatch(t *testing.T) {
	input := infrastructureInput(t)
	document := input.Installation
	for _, packageSpec := range infrastructurePackages[infrastructureCorePackageCount:] {
		t.Run("missing "+packageSpec.name, func(t *testing.T) {
			runner, files := happyInfrastructureFakes(document)
			runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: packageSpec.name}, []byte("not-installed\t16.11-0ubuntu0.24.04.1\n"), nil)
			report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
			requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusFail)
		})
		t.Run("wrong source "+packageSpec.name, func(t *testing.T) {
			runner, files := happyInfrastructureFakes(document)
			wrongComponent := "main"
			if packageSpec.component == wrongComponent {
				wrongComponent = "universe"
			}
			runner.set(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: packageSpec.name}, []byte(capturedNoblePackagePolicy(packageSpec.name, wrongComponent)), nil)
			report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
			requireInfrastructureStatus(t, report, InfrastructureCheckPackages, StatusFail)
		})
	}
}

func TestInfrastructureRuntimeContractUsesEachSealedInstallation(t *testing.T) {
	first := infrastructureInput(t)
	second := first
	secondDocument := second.Installation
	secondDocument.DataRoot = "/private/other-data"
	secondDocument.ManagedOriginalsRoot = "/private/other-data/managed-originals"
	secondDocument.DerivativesRoot = "/private/other-data/derivatives"
	secondDocument.StagingRoot = "/private/other-data/staging"
	secondDocument.QuarantineRoot = "/private/other-data/quarantine"
	secondDocument.BackupRoot = "/private/other-data/backups"
	sealed, err := setup.SealInstallationDocument(secondDocument)
	if err != nil {
		t.Fatal(err)
	}
	second.Installation = sealed

	firstRendered, err := runtimecontract.Render(first.Installation)
	if err != nil {
		t.Fatal(err)
	}
	secondRendered, err := runtimecontract.Render(second.Installation)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstRendered.Environment, secondRendered.Environment) || bytes.Equal(firstRendered.Units[0].Contents, secondRendered.Units[0].Contents) {
		t.Fatal("different sealed data roots rendered identical runtime files")
	}
	runner, observer := happyInfrastructureFakes(first.Installation)
	setFakeRuntimeContents(observer, first.Installation, firstRendered)
	firstReport := newInfrastructureInspectorForTest(runner, observer).InspectInfrastructure(context.Background(), first)
	requireInfrastructureStatus(t, firstReport, InfrastructureCheckEnvironmentContent, StatusPass)
	requireInfrastructureStatus(t, firstReport, InfrastructureCheckUnitContent, StatusPass)
	runner, _ = happyInfrastructureFakes(second.Installation)
	secondReport := newInfrastructureInspectorForTest(runner, observer).InspectInfrastructure(context.Background(), second)
	requireInfrastructureStatus(t, secondReport, InfrastructureCheckEnvironmentContent, StatusFail)
	requireInfrastructureStatus(t, secondReport, InfrastructureCheckUnitContent, StatusFail)
	setFakeRuntimeContents(observer, second.Installation, secondRendered)
	runner, _ = happyInfrastructureFakes(second.Installation)
	secondReport = newInfrastructureInspectorForTest(runner, observer).InspectInfrastructure(context.Background(), second)
	requireInfrastructureStatus(t, secondReport, InfrastructureCheckEnvironmentContent, StatusPass)
	requireInfrastructureStatus(t, secondReport, InfrastructureCheckUnitContent, StatusPass)
	runtimeFileCount := len(requiredCarlinaUnits) + 1
	if len(observer.contentExpected) != 3*runtimeFileCount {
		t.Fatalf("runtime expectations = %d", len(observer.contentExpected))
	}
	if !bytes.Equal(observer.contentExpected[0], firstRendered.Environment) ||
		!bytes.Equal(observer.contentExpected[runtimeFileCount], secondRendered.Environment) ||
		!bytes.Equal(observer.contentExpected[2*runtimeFileCount], secondRendered.Environment) {
		t.Fatal("environment was not rendered from its own sealed installation")
	}
	for index, unit := range firstRendered.Units {
		if !bytes.Equal(observer.contentExpected[index+1], unit.Contents) ||
			!bytes.Equal(observer.contentExpected[index+runtimeFileCount+1], secondRendered.Units[index].Contents) ||
			!bytes.Equal(observer.contentExpected[index+2*runtimeFileCount+1], secondRendered.Units[index].Contents) {
			t.Fatalf("unit %s was not rendered from its own sealed installation", unit.Name)
		}
	}
}

func TestInfrastructureParsersCapturedNobleShapes(t *testing.T) {
	for _, packageSpec := range infrastructurePackages {
		sources, offered, parsed := parseInstalledAPTSources([]byte(capturedNoblePackagePolicy(packageSpec.name, packageSpec.component)), packageSpec.name, "16.11-0ubuntu0.24.04.1")
		if !parsed || !offered || len(sources) != 1 || sources[0].component != packageSpec.component {
			t.Fatalf("parseInstalledAPTSources(%s) = %#v, %v, %v", packageSpec.name, sources, offered, parsed)
		}
	}
	sources, parsed := parseGlobalAPTPackagePolicy([]byte(capturedNobleGlobalPolicy))
	if !parsed || len(sources) != 2 {
		t.Fatalf("parseGlobalAPTPackagePolicy() = %#v, %v", sources, parsed)
	}
	twoSources, offered, parsed := parseInstalledAPTSources([]byte(capturedNobleTwoSourcePackagePolicy("postgresql-16")), "postgresql-16", "16.11-0ubuntu0.24.04.1")
	if !parsed || !offered || len(twoSources) != 2 {
		t.Fatalf("two-source package policy = %#v, %v, %v", twoSources, offered, parsed)
	}
	realisticSources, parsed := parseGlobalAPTPackagePolicy([]byte(capturedNobleRealisticGlobalPolicy))
	if !parsed || len(realisticSources) != 7 {
		t.Fatalf("realistic global policy = %#v, %v", realisticSources, parsed)
	}
	for _, source := range twoSources {
		release, found := realisticSources[source.key]
		if !found || !compatibleUbuntuNobleSource(source, release, "main") {
			t.Fatalf("compatible source not accepted: %#v %#v", source, release)
		}
	}
	policy := capturedNoblePackagePolicy("postgresql-16", "main")
	caSources, offered, parsed := parseInstalledAPTSources([]byte(capturedNobleCACertificatesPolicy), "ca-certificates", "20260601~24.04.1")
	if !parsed || !offered || len(caSources) != 2 {
		t.Fatalf("real ca-certificates policy = %#v, %v, %v", caSources, offered, parsed)
	}
	if _, _, parsed := parseInstalledAPTSources([]byte(strings.Replace(policy, "  Installed: 16.11-0ubuntu0.24.04.1\n", "", 1)), "postgresql-16", "16.11-0ubuntu0.24.04.1"); parsed {
		t.Fatal("package policy without Installed header parsed")
	}
	if _, offered, parsed := parseInstalledAPTSources([]byte(strings.Replace(policy, "Installed: 16.11-0ubuntu0.24.04.1", "Installed: 16.10-0ubuntu0.24.04.1", 1)), "postgresql-16", "16.11-0ubuntu0.24.04.1"); !parsed || offered {
		t.Fatalf("mismatched Installed header = offered=%v parsed=%v", offered, parsed)
	}
	if _, _, parsed := parseInstalledAPTSources([]byte(strings.Replace(policy, "  Candidate:", "  Installed: 16.11-0ubuntu0.24.04.1\n  Candidate:", 1)), "postgresql-16", "16.11-0ubuntu0.24.04.1"); parsed {
		t.Fatal("duplicate Installed header parsed")
	}
	if _, _, parsed := parseInstalledAPTSources([]byte(strings.Replace(policy, "        100 /var/lib/dpkg/status", "        500 http://archive.ubuntu.com/ubuntu noble/main amd64 Packages\n        100 /var/lib/dpkg/status", 1)), "postgresql-16", "16.11-0ubuntu0.24.04.1"); parsed {
		t.Fatal("duplicate package source parsed")
	}
	if matches, parsed := parsePostgres16MainCluster([]byte("[" + capturedNobleClusterRecord + `,{"version":15,"cluster":"other"}]`)); !parsed || !matches {
		t.Fatalf("parsePostgres16MainCluster() = %v, %v", matches, parsed)
	}
	show, parsed := parseSystemctlShow([]byte(capturedNobleClusterShow))
	if !parsed || !show.matchesState(true) || show.matchesState(false) {
		t.Fatalf("parseSystemctlShow(cluster) = %#v, %v", show, parsed)
	}
	show, parsed = parseSystemctlShow([]byte(capturedNobleAppShowAt("/private/units/carlina-gallery.service")))
	if !parsed || !show.matchesState(false) || !show.matchesCarlinaUnit("/private/units/carlina-gallery.service") {
		t.Fatalf("parseSystemctlShow(app) = %#v, %v", show, parsed)
	}
}

func TestParsePostgres16MainClusterVersionShapes(t *testing.T) {
	tests := []struct {
		name    string
		version string
		matches bool
		parsed  bool
	}{
		{name: "canonical JSON string", version: `"16"`, matches: true, parsed: true},
		{name: "bare JSON number", version: `16`, matches: true, parsed: true},
		{name: "empty string", version: `""`},
		{name: "signed string", version: `"+16"`},
		{name: "negative string", version: `"-16"`},
		{name: "decimal string", version: `"16.0"`},
		{name: "leading zero string", version: `"016"`},
		{name: "whitespace string", version: `" 16"`},
		{name: "escaped digits", version: `"\\u0031\\u0036"`},
		{name: "bare decimal", version: `16.0`},
		{name: "bare exponent", version: `1.6e1`},
		{name: "wrong string version", version: `"15"`, parsed: true},
		{name: "wrong bare version", version: `15`, parsed: true},
		{name: "malformed string", version: `"16`},
		{name: "null", version: `null`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := strings.Replace(capturedNobleClusterRecord, `"version":16`, `"version":`+test.version, 1)
			matches, parsed := parsePostgres16MainCluster([]byte("[" + record + "]"))
			if matches != test.matches || parsed != test.parsed {
				t.Fatalf("parsePostgres16MainCluster(version=%s) = %v, %v; want %v, %v", test.version, matches, parsed, test.matches, test.parsed)
			}
		})
	}
}

type fakeInfrastructureRunner struct {
	results map[string]fakeInfrastructureResult
	calls   []infrastructureRequest
}

type fakeInfrastructureResult struct {
	output []byte
	err    error
}

func (runner *fakeInfrastructureRunner) run(_ context.Context, request infrastructureRequest) ([]byte, error) {
	runner.calls = append(runner.calls, copyInfrastructureRequest(request))
	result, found := runner.results[infrastructureRequestKey(request)]
	if !found {
		return nil, errors.New("private unexpected command")
	}
	return append([]byte(nil), result.output...), result.err
}

func (runner *fakeInfrastructureRunner) set(request infrastructureRequest, output []byte, err error) {
	runner.results[infrastructureRequestKey(request)] = fakeInfrastructureResult{output: append([]byte(nil), output...), err: err}
}

func copyInfrastructureRequest(request infrastructureRequest) infrastructureRequest {
	request.unitPaths = append([]string(nil), request.unitPaths...)
	return request
}

func infrastructureRequestKey(request infrastructureRequest) string {
	return fmt.Sprintf("%d|%s|%s|%s", request.kind, request.packageID, request.unit, strings.Join(request.unitPaths, "\x00"))
}

type fakeUnitFileObserver struct {
	matches         map[string]bool
	contentMatches  map[string]bool
	contentActual   map[string][]byte
	contentExpected [][]byte
	errors          map[string]error
	calls           []string
	systemICC       bool
	systemICCError  error
}

func (observer *fakeUnitFileObserver) inspectUnitFile(path string) (bool, error) {
	observer.calls = append(observer.calls, path)
	if err := observer.errors[path]; err != nil {
		return false, err
	}
	match, found := observer.matches[path]
	if !found {
		return false, errors.New("private unexpected unit path")
	}
	return match, nil
}

func (observer *fakeUnitFileObserver) inspectRuntimeContent(path string, expected []byte, _ uint32) (bool, error) {
	observer.calls = append(observer.calls, path)
	observer.contentExpected = append(observer.contentExpected, append([]byte(nil), expected...))
	if err := observer.errors[path]; err != nil {
		return false, err
	}
	if actual, found := observer.contentActual[path]; found {
		return bytes.Equal(actual, expected), nil
	}
	match, found := observer.contentMatches[path]
	if !found {
		return false, errors.New("private unexpected unit content path")
	}
	return match, nil
}

func (observer *fakeUnitFileObserver) inspectSystemICCProfile() (bool, error) {
	return observer.systemICC, observer.systemICCError
}

func infrastructureInput(t *testing.T) Input {
	t.Helper()
	input, _ := supportedInput(t)
	return input
}

func setFakeRuntimeContents(observer *fakeUnitFileObserver, document setup.InstallationDocument, rendered runtimecontract.Files) {
	observer.contentActual[document.EnvironmentFile] = append([]byte(nil), rendered.Environment...)
	for _, unit := range rendered.Units {
		observer.contentActual[filepath.Join(document.UnitDirectory, unit.Name)] = append([]byte(nil), unit.Contents...)
	}
}

func happyInfrastructureFakes(document setup.InstallationDocument) (*fakeInfrastructureRunner, *fakeUnitFileObserver) {
	rendered, err := runtimecontract.Render(document)
	if err != nil {
		panic("invalid infrastructure test authority")
	}
	unitDirectory := document.UnitDirectory
	runner := &fakeInfrastructureRunner{results: make(map[string]fakeInfrastructureResult)}
	runner.set(infrastructureRequest{kind: infrastructureAPTGlobalPolicy}, []byte(capturedNobleGlobalPolicy), nil)
	for _, packageSpec := range infrastructurePackages {
		runner.set(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: packageSpec.name}, []byte("installed\t16.11-0ubuntu0.24.04.1\n"), nil)
		runner.set(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: packageSpec.name}, []byte(capturedNoblePackagePolicy(packageSpec.name, packageSpec.component)), nil)
	}
	runner.set(infrastructureRequest{kind: infrastructurePGClusters}, []byte("["+capturedNobleClusterRecord+"]"), nil)
	runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: postgresClusterUnit}, []byte(capturedNobleClusterShow), nil)
	selectedNames, namesErr := runtimecontract.UnitNamesFor(document)
	if namesErr != nil {
		panic("invalid infrastructure test authority")
	}
	for _, unit := range selectedNames {
		runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: unit}, []byte(capturedNobleAppShowAt(filepath.Join(unitDirectory, unit))), nil)
	}
	paths := make([]string, 0, len(selectedNames))
	for _, name := range selectedNames {
		paths = append(paths, filepath.Join(unitDirectory, name))
	}
	runner.set(infrastructureRequest{kind: infrastructureSystemdAnalyzeVerify, unitPaths: paths}, nil, nil)
	files := &fakeUnitFileObserver{matches: make(map[string]bool), contentMatches: make(map[string]bool), contentActual: make(map[string][]byte), errors: make(map[string]error), systemICC: true}
	for _, path := range paths {
		files.matches[path] = true
		files.contentMatches[path] = true
	}
	setFakeRuntimeContents(files, document, rendered)
	return runner, files
}

func unitPathsFor(unitDirectory string) []string {
	paths := make([]string, 0, len(requiredCarlinaUnits))
	for _, unit := range requiredCarlinaUnits {
		paths = append(paths, unitDirectory+"/"+unit)
	}
	return paths
}

func capturedNoblePackagePolicy(name, component string) string {
	return name + `:
  Installed: 16.11-0ubuntu0.24.04.1
  Candidate: 16.11-0ubuntu0.24.04.1
  Version table:
 *** 16.11-0ubuntu0.24.04.1 500
        500 http://archive.ubuntu.com/ubuntu noble/` + component + ` amd64 Packages
        100 /var/lib/dpkg/status
`
}

const capturedNobleGlobalPolicy = `Package files:
 100 /var/lib/dpkg/status
     release a=now
 500 http://archive.ubuntu.com/ubuntu noble/main amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=main,b=amd64
     origin archive.ubuntu.com
 500 http://archive.ubuntu.com/ubuntu noble/universe amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=universe,b=amd64
     origin archive.ubuntu.com
Pinned packages:
`

const capturedNobleCACertificatesPolicy = `ca-certificates:
  Installed: 20260601~24.04.1
  Candidate: 20260601~24.04.1
  Version table:
 *** 20260601~24.04.1 500
        500 http://archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages
        500 http://security.ubuntu.com/ubuntu noble-security/main amd64 Packages
        100 /var/lib/dpkg/status
     20240203 500
        500 http://archive.ubuntu.com/ubuntu noble/main amd64 Packages
`

const capturedThirdPartyGlobalPolicy = `Package files:
 100 /var/lib/dpkg/status
     release a=now
 500 http://archive.ubuntu.com/ubuntu noble/main amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=main,b=amd64
 500 https://third-party.invalid/ubuntu noble/main amd64 Packages
     release o=ThirdParty,n=noble,l=ThirdParty,c=main,b=amd64
 500 http://archive.ubuntu.com/ubuntu noble/universe amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=universe,b=amd64
Pinned packages:
`

func capturedThirdPartyPackagePolicy(name string) string {
	return name + `:
  Installed: 16.11-0ubuntu0.24.04.1
  Candidate: 16.11-0ubuntu0.24.04.1
  Version table:
 *** 16.11-0ubuntu0.24.04.1 500
        500 https://third-party.invalid/ubuntu noble/main amd64 Packages
        100 /var/lib/dpkg/status
`
}

func capturedNobleTwoSourcePackagePolicy(name string) string {
	return name + `:
  Installed: 16.11-0ubuntu0.24.04.1
  Candidate: 16.11-0ubuntu0.24.04.1
  Version table:
 *** 16.11-0ubuntu0.24.04.1 500
        500 http://archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages
        500 http://security.ubuntu.com/ubuntu noble-security/main amd64 Packages
        100 /var/lib/dpkg/status
`
}

const capturedNobleRealisticGlobalPolicy = `Package files:
 100 /var/lib/dpkg/status
     release a=now
 500 http://archive.ubuntu.com/ubuntu noble/main amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=main,b=amd64
 500 http://archive.ubuntu.com/ubuntu noble/universe amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=universe,b=amd64
 500 http://archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages
     release v=24.04,o=Ubuntu,a=noble-updates,n=noble,l=Ubuntu,c=main,b=amd64
 500 http://security.ubuntu.com/ubuntu noble-security/main amd64 Packages
     release v=24.04,o=Ubuntu,a=noble-security,n=noble,l=Ubuntu,c=main,b=amd64
 500 http://archive.ubuntu.com/ubuntu noble/multiverse amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=multiverse,b=amd64
 500 http://archive.ubuntu.com/ubuntu noble/restricted amd64 Packages
     release v=24.04,o=Ubuntu,a=noble,n=noble,l=Ubuntu,c=restricted,b=amd64
 500 https://packages.vendor.invalid/ubuntu noble/main amd64 Packages
     release o=Vendor,n=noble,l=Vendor,c=main,b=amd64
 500 https://deb.nodesource.com/node_24.x nodistro/main amd64 Packages
     release o=. nodistro,a=nodistro,n=nodistro,l=. nodistro,c=main,b=amd64
 500 https://example.invalid/flat ./ Packages
     release c=
Pinned packages:
`

const capturedNobleClusterRecord = `{"version":16,"cluster":"main","port":"5432","status":"online","owneruid":121,"ownergid":128,"running":1,"configdir":"/etc/postgresql/16/main","pgdata":"/var/lib/postgresql/16/main","start":"auto","logfile":"/var/log/postgresql/postgresql-16-main.log"}`

const capturedNobleClusterShow = `LoadState=loaded
ActiveState=active
SubState=running
UnitFileState=enabled-runtime
FragmentPath=/lib/systemd/system/postgresql@.service
DropInPaths=
`

func capturedNobleAppShowAt(fragment string) string {
	return "LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nFragmentPath=" + fragment + "\nDropInPaths=\n"
}

func capturedNobleInactiveAppShowAt(fragment string) string {
	return "LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=disabled\nFragmentPath=" + fragment + "\nDropInPaths=\n"
}

func requireInfrastructureStatus(t *testing.T, report InfrastructureReport, code InfrastructureCheckCode, expected Status) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			if check.Status != expected {
				t.Fatalf("%s status = %s, want %s", code, check.Status, expected)
			}
			return
		}
	}
	t.Fatalf("missing infrastructure check %s", code)
}

func assertInfrastructureRedacted(t *testing.T, report InfrastructureReport, forbidden ...string) {
	t.Helper()
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range forbidden {
		if strings.Contains(string(encoded), value) {
			t.Fatalf("infrastructure report leaked %q: %s", value, encoded)
		}
	}
}

func TestInfrastructureOptionalCPUUnitsFollowSealedChoice(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		input := infrastructureInput(t)
		document := input.Installation
		document.LocalAI = enabled
		var err error
		document, err = setup.SealInstallationDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		input.Installation = document
		runner, files := happyInfrastructureFakes(document)
		report := newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
		for _, code := range []InfrastructureCheckCode{InfrastructureCheckUnitFiles, InfrastructureCheckUnitVerify, InfrastructureCheckUnitState, InfrastructureCheckEnvironmentContent, InfrastructureCheckUnitContent} {
			requireInfrastructureStatus(t, report, code, StatusPass)
		}
		if enabled {
			runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: runtimecontract.ModelUnitName}, []byte(capturedNobleClusterShow), nil)
			report = newInfrastructureInspectorForTest(runner, files).InspectInfrastructure(context.Background(), input)
			requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, StatusFail)
		}
	}
}
