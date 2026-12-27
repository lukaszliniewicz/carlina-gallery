package setupcheck

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestInspectorSupportedDeterministicAndRedacted(t *testing.T) {
	input, probe := supportedInput(t)
	inspector := newTestInspector(probe)
	first := inspector.Inspect(input)
	second := inspector.Inspect(input)
	if !first.Supported {
		t.Fatalf("Inspect() supported = false, checks = %#v", first.Checks)
	}
	if len(first.Checks) != len(second.Checks) {
		t.Fatalf("check count differs: %d != %d", len(first.Checks), len(second.Checks))
	}
	for index := range first.Checks {
		if first.Checks[index] != second.Checks[index] || checkIndex(first.Checks[index].Code) != index {
			t.Fatalf("checks are not deterministic at %d: %#v %#v", index, first.Checks[index], second.Checks[index])
		}
	}
	var jsonFirst, jsonSecond bytes.Buffer
	if err := WriteJSON(&jsonFirst, first); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if err := WriteJSON(&jsonSecond, second); err != nil || jsonFirst.String() != jsonSecond.String() {
		t.Fatalf("WriteJSON() is not deterministic: %v\n%s\n%s", err, jsonFirst.String(), jsonSecond.String())
	}
	if strings.Contains(jsonFirst.String(), "/private") || strings.Contains(jsonFirst.String(), "cloud.private") || strings.Contains(jsonFirst.String(), "release-private") {
		t.Fatalf("JSON leaked authority: %s", jsonFirst.String())
	}
}

func TestNewFailsClosedForUntrustedFixtureKey(t *testing.T) {
	input, probe := supportedInput(t)
	report := New(probe).Inspect(input)
	requireStatus(t, report, CheckReleaseSignature, StatusFail)
}

func TestInspectContextBlocksReleaseTreeOnCancellation(t *testing.T) {
	input, probe := supportedInput(t)
	inspector := newTestInspector(probe)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report := inspector.InspectContext(ctx, input)
	requireStatus(t, report, CheckReleaseTree, StatusBlocked)

	copyProbe := probe.clone()
	ctx, cancel = context.WithCancel(context.Background())
	copyProbe.treeHook = func(context.Context) { cancel() }
	report = newTestInspector(&copyProbe).InspectContext(ctx, input)
	requireStatus(t, report, CheckReleaseTree, StatusBlocked)
}

func TestProtectedDirectoryAliasesRejectBackingSubtreeOverlap(t *testing.T) {
	makeObservation := func(inode, backingDevice uint64, backingPath string, backingKnown bool) PathObservation {
		return PathObservation{Exists: true, Kind: NodeDirectory, Device: 1, DeviceKnown: true, Inode: inode, BackingDevice: backingDevice, BackingPath: backingPath, BackingKnown: backingKnown}
	}
	for _, test := range []struct {
		name         string
		expectations []pathExpectation
		observations map[CheckCode]PathObservation
		wantAlias    bool
		wantBlocked  bool
	}{
		{
			name: "unobserved descendant bind overlaps disjoint declarations",
			expectations: []pathExpectation{
				{code: CheckReleaseRoot, path: "/declared/releases", kind: NodeDirectory},
				{code: CheckMediaStackRoot, path: "/declared/media", kind: NodeDirectory},
			},
			observations: map[CheckCode]PathObservation{
				CheckReleaseRoot:    makeObservation(11, 1, "/backing/releases", true),
				CheckMediaStackRoot: makeObservation(12, 1, "/backing/releases/private-child", true),
			},
			wantAlias: true,
		},
		{
			name: "declared lexical child remains valid",
			expectations: []pathExpectation{
				{code: CheckDataRoot, path: "/declared/data", kind: NodeDirectory},
				{code: CheckManagedOriginals, path: "/declared/data/managed-originals", kind: NodeDirectory},
			},
			observations: map[CheckCode]PathObservation{
				CheckDataRoot:         makeObservation(21, 1, "/backing/data", true),
				CheckManagedOriginals: makeObservation(22, 1, "/backing/data/managed-originals", true),
			},
		},
		{
			name: "same backing path on another device is unrelated",
			expectations: []pathExpectation{
				{code: CheckReleaseRoot, path: "/declared/releases", kind: NodeDirectory},
				{code: CheckMediaStackRoot, path: "/declared/media", kind: NodeDirectory},
			},
			observations: map[CheckCode]PathObservation{
				CheckReleaseRoot:    makeObservation(31, 1, "/backing/shared", true),
				CheckMediaStackRoot: makeObservation(32, 2, "/backing/shared", true),
			},
		},
		{
			name: "unknown backing blocks comparison",
			expectations: []pathExpectation{
				{code: CheckReleaseRoot, path: "/declared/releases", kind: NodeDirectory},
				{code: CheckMediaStackRoot, path: "/declared/media", kind: NodeDirectory},
			},
			observations: map[CheckCode]PathObservation{
				CheckReleaseRoot:    makeObservation(41, 1, "/backing/releases", true),
				CheckMediaStackRoot: makeObservation(42, 0, "", false),
			},
			wantBlocked: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			observed := make(map[CheckCode]bool, len(test.observations))
			for code := range test.observations {
				observed[code] = true
			}
			aliases, unavailable := protectedDirectoryAliases(test.expectations, test.observations, observed)
			for _, expectation := range test.expectations {
				if aliases[expectation.code] != test.wantAlias {
					t.Fatalf("%s alias = %v, want %v", expectation.code, aliases[expectation.code], test.wantAlias)
				}
				if unavailable[expectation.code] != test.wantBlocked {
					t.Fatalf("%s unavailable = %v, want %v", expectation.code, unavailable[expectation.code], test.wantBlocked)
				}
			}
		})
	}
}

func TestReportSanitizationBlocksDuplicateCheckCodes(t *testing.T) {
	for _, statuses := range [][2]Status{{StatusPass, StatusFail}, {StatusFail, StatusPass}} {
		report := completeCoreReportForSanitization(t)
		for index := range report.Checks {
			if report.Checks[index].Code == CheckInstallationDocument {
				report.Checks[index].Status = statuses[0]
				break
			}
		}
		report.Checks = append(report.Checks, Check{Code: CheckInstallationDocument, Status: statuses[1], Remediation: RemediationNone})
		projected := sanitizeReport(report)
		requireStatus(t, projected, CheckInstallationDocument, StatusBlocked)
		if projected.Supported {
			t.Fatal("duplicate code report was supported")
		}
		var output bytes.Buffer
		if err := WriteJSON(&output, report); err != nil {
			t.Fatal(err)
		}
		var written Report
		if err := json.Unmarshal(output.Bytes(), &written); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, written, CheckInstallationDocument, StatusBlocked)
	}
}

func completeCoreReportForSanitization(t *testing.T) Report {
	t.Helper()
	report := newReport(setup.ProfileUbuntu2404)
	for _, code := range checkOrder {
		report.add(code, StatusPass, "", RemediationNone)
	}
	report.finalize()
	return report
}

func TestInspectorClosedOutcomes(t *testing.T) {
	input, probe := supportedInput(t)
	t.Run("invalid installation authority", func(t *testing.T) {
		copy := input
		copy.Installation.Digest = strings.Repeat("0", 64)
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckInstallationDocument, StatusFail)
	})
	t.Run("host profile mismatch", func(t *testing.T) {
		copy := input
		document := copy.Installation
		document.Profile = setup.ProfileWSL2
		copy.Installation = sealInstallation(t, document)
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckProfile, StatusFail)
	})
	t.Run("container host is unsupported", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.host.Platform = PlatformContainer
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckProfile, StatusFail)
	})
	t.Run("service account mismatch", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.account.NoLoginShell = false
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckServiceAccount, StatusFail)
	})
	t.Run("root service identity is prohibited", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.account.UID, copyProbe.account.GID = 0, 0
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckServiceAccount, StatusFail)
	})
	t.Run("path metadata mismatch", func(t *testing.T) {
		copyProbe := probe.clone()
		observation := copyProbe.paths[input.Installation.DerivativesRoot]
		observation.Mode = 0o755
		copyProbe.paths[input.Installation.DerivativesRoot] = observation
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDerivatives, StatusFail)
		requireStatus(t, report, CheckDataFilesystem, StatusPass)
	})
	t.Run("account lookup failure preserves root metadata checks", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.accountErr = errors.New("private account lookup failure")
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckServiceAccount, StatusBlocked)
		requireStatus(t, report, CheckReleaseRoot, StatusPass)
		requireStatus(t, report, CheckBackupRoot, StatusPass)
		requireStatus(t, report, CheckDataRoot, StatusBlocked)
		requireStatus(t, report, CheckDerivatives, StatusBlocked)
		requireStatus(t, report, CheckDataFilesystem, StatusPass)
		wrongMode := copyProbe.paths[input.Installation.DerivativesRoot]
		wrongMode.Mode = 0o755
		copyProbe.paths[input.Installation.DerivativesRoot] = wrongMode
		report = newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDerivatives, StatusBlocked)
	})
	t.Run("proven missing account fails dependent metadata", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.account.Exists = false
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckServiceAccount, StatusFail)
		requireStatus(t, report, CheckReleaseRoot, StatusPass)
		requireStatus(t, report, CheckDataRoot, StatusFail)
		requireStatus(t, report, CheckDerivatives, StatusFail)
	})
	t.Run("missing or unknown data filesystem blocks", func(t *testing.T) {
		copyProbe := probe.clone()
		missing := copyProbe.paths[input.Installation.ManagedOriginalsRoot]
		missing.Exists = false
		copyProbe.paths[input.Installation.ManagedOriginalsRoot] = missing
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDataFilesystem, StatusBlocked)

		copyProbe = probe.clone()
		unknown := copyProbe.paths[input.Installation.DerivativesRoot]
		unknown.Filesystem = FilesystemUnknown
		copyProbe.paths[input.Installation.DerivativesRoot] = unknown
		report = newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDataFilesystem, StatusBlocked)
	})
	t.Run("data mount mismatch fails topology without changing filesystem", func(t *testing.T) {
		copyProbe := probe.clone()
		backup := copyProbe.paths[input.Installation.BackupRoot]
		backup.MountID = 2
		copyProbe.paths[input.Installation.BackupRoot] = backup
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDataFilesystem, StatusPass)
		requireStatus(t, report, CheckDataTopology, StatusFail)
	})
	t.Run("unknown data mount blocks topology", func(t *testing.T) {
		copyProbe := probe.clone()
		child := copyProbe.paths[input.Installation.StagingRoot]
		child.MountIDKnown = false
		copyProbe.paths[input.Installation.StagingRoot] = child
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDataTopology, StatusBlocked)
	})
	t.Run("physical protected-directory alias fails both declarations", func(t *testing.T) {
		copyProbe := probe.clone()
		release := copyProbe.paths[input.Installation.ReleaseRoot]
		media := copyProbe.paths[input.Installation.MediaStackRoot]
		media.Device, media.DeviceKnown, media.Inode = release.Device, release.DeviceKnown, release.Inode
		copyProbe.paths[input.Installation.MediaStackRoot] = media
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckReleaseRoot, StatusFail)
		requireStatus(t, report, CheckMediaStackRoot, StatusFail)
	})
	t.Run("same inode on a different device is not an alias", func(t *testing.T) {
		copyProbe := probe.clone()
		release := copyProbe.paths[input.Installation.ReleaseRoot]
		media := copyProbe.paths[input.Installation.MediaStackRoot]
		media.Device, media.DeviceKnown, media.Inode = release.Device+1, true, release.Inode
		copyProbe.paths[input.Installation.MediaStackRoot] = media
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckReleaseRoot, StatusPass)
		requireStatus(t, report, CheckMediaStackRoot, StatusPass)
	})
	t.Run("unknown physical directory identity blocks only that declaration", func(t *testing.T) {
		copyProbe := probe.clone()
		media := copyProbe.paths[input.Installation.MediaStackRoot]
		media.DeviceKnown = false
		copyProbe.paths[input.Installation.MediaStackRoot] = media
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckMediaStackRoot, StatusBlocked)
	})
	t.Run("unsupported data filesystem", func(t *testing.T) {
		copyProbe := probe.clone()
		for _, name := range []string{input.Installation.DataRoot, input.Installation.ManagedOriginalsRoot, input.Installation.DerivativesRoot, input.Installation.StagingRoot, input.Installation.QuarantineRoot, input.Installation.BackupRoot} {
			observation := copyProbe.paths[name]
			observation.Filesystem = Filesystem9P
			copyProbe.paths[name] = observation
		}
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDataFilesystem, StatusFail)
	})
	t.Run("unsupported data filesystem takes precedence over blocked observation", func(t *testing.T) {
		copyProbe := probe.clone()
		unsupported := copyProbe.paths[input.Installation.DataRoot]
		unsupported.Filesystem = Filesystem9P
		copyProbe.paths[input.Installation.DataRoot] = unsupported
		copyProbe.pathErrors[input.Installation.DerivativesRoot] = errors.New("private derivative probe failure")
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDerivatives, StatusBlocked)
		requireStatus(t, report, CheckDataFilesystem, StatusFail)
	})
	t.Run("wsl release and media roots require ext4", func(t *testing.T) {
		copy := input
		document := copy.Installation
		document.Profile = setup.ProfileWSL2
		copy.Installation = sealInstallation(t, document)
		copyProbe := probe.clone()
		for _, name := range []string{copy.Installation.ReleaseRoot, copy.Installation.MediaStackRoot} {
			observation := copyProbe.paths[name]
			observation.Filesystem = FilesystemXFS
			copyProbe.paths[name] = observation
		}
		report := newTestInspector(&copyProbe).Inspect(copy)
		requireStatus(t, report, CheckReleaseFilesystem, StatusFail)
	})
	t.Run("native release and media roots allow xfs", func(t *testing.T) {
		copyProbe := probe.clone()
		for _, name := range []string{input.Installation.ReleaseRoot, input.Installation.MediaStackRoot} {
			observation := copyProbe.paths[name]
			observation.Filesystem = FilesystemXFS
			copyProbe.paths[name] = observation
		}
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckReleaseFilesystem, StatusPass)
	})
	t.Run("unknown probe error is bounded", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.hostErr = errors.New("/private/host-error https://origin.private key-id-private")
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckRuntime, StatusBlocked)
		assertNoPrivateText(t, report, "/private", "origin.private", "key-id-private", "host-error")
	})
	t.Run("unsafe declared ancestor fails its path", func(t *testing.T) {
		copyProbe := probe.clone()
		observation := copyProbe.paths[input.Installation.DerivativesRoot]
		observation.AncestorsSafe = false
		copyProbe.paths[input.Installation.DerivativesRoot] = observation
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckDerivatives, StatusFail)
	})
}

func TestInspectorReleaseBindingsAndLocalRoots(t *testing.T) {
	input, probe := supportedInput(t)
	t.Run("pinned key signature failure", func(t *testing.T) {
		copy := input
		document := copy.Installation
		document.ReleaseTrustKeyID = "other-release-key"
		copy.Installation = sealInstallation(t, document)
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckReleaseSignature, StatusFail)
	})
	t.Run("current release binding mismatch", func(t *testing.T) {
		copy := input
		current := *copy.ReleaseState.Current
		current.Revision = strings.Repeat("b", 40)
		copy.ReleaseState = sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Current: &current})
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckReleaseBinding, StatusFail)
		requireStatus(t, report, CheckReleaseTree, StatusBlocked)
	})
	t.Run("initial candidate is exact but blocked", func(t *testing.T) {
		copy := input
		candidate := setup.CandidateRelease{
			Revision: copy.ReleaseManifest.Revision, ManifestSHA256: mustReleaseDigest(t, copy.ReleaseManifest), SchemaMin: copy.ReleaseManifest.SchemaMin, SchemaMax: copy.ReleaseManifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC), OperationID: "22222222-2222-4222-8222-222222222222", Phase: setup.CandidatePhasePrepared,
		}
		copy.ReleaseState = sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Candidate: &candidate})
		copy.ReleaseTarget = ReleaseTargetCandidate
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckReleaseBinding, StatusPass)
		requireStatus(t, report, CheckReleaseCandidate, StatusBlocked)
		requireStatus(t, report, CheckReleaseTree, StatusPass)
	})
	t.Run("nonempty local roots use the test-local backing proof seam", func(t *testing.T) {
		copy := input
		copy.LocalRootManifest = sealLocalRoots(t, setup.LocalRootManifestDocument{
			Version: setup.LocalRootManifestDocumentVersion, Generation: 1,
			Roots: []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: "/private/photo-source"}},
		})
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckLocalRootBacking, StatusPass)
		assertNoPrivateText(t, report, "/private/photo-source")
	})
}

func TestInspectorCurrentReleaseLinkBinding(t *testing.T) {
	input, probe := supportedInput(t)
	t.Run("current exact relative target", func(t *testing.T) {
		report := newTestInspector(probe).Inspect(input)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusPass)
	})
	t.Run("requires root owned stable link and safe parent", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			mutate func(*ReleaseLinkObservation)
		}{
			{name: "non-root owner", mutate: func(observation *ReleaseLinkObservation) { observation.UID = 1 }},
			{name: "non-root group", mutate: func(observation *ReleaseLinkObservation) { observation.GID = 1 }},
			{name: "zero inode", mutate: func(observation *ReleaseLinkObservation) { observation.Inode = 0 }},
			{name: "unsafe parent", mutate: func(observation *ReleaseLinkObservation) { observation.AncestorsSafe = false }},
		} {
			t.Run(test.name, func(t *testing.T) {
				copyProbe := probe.clone()
				test.mutate(&copyProbe.releaseLink)
				report := newTestInspector(&copyProbe).Inspect(input)
				requireStatus(t, report, CheckCurrentReleaseLink, StatusFail)
			})
		}
	})
	t.Run("wrong target", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.releaseLink.Target = "release-root/" + strings.Repeat("b", 40)
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusFail)
	})
	t.Run("link missing", func(t *testing.T) {
		copyProbe := probe.clone()
		copyProbe.releaseLink = ReleaseLinkObservation{}
		report := newTestInspector(&copyProbe).Inspect(input)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusFail)
	})
	t.Run("prepared candidate retains current target", func(t *testing.T) {
		copy := input
		current := *copy.ReleaseState.Current
		current.Revision, current.ManifestSHA256, current.OperationID = strings.Repeat("b", 40), strings.Repeat("b", 64), "22222222-2222-4222-8222-222222222222"
		candidate := setup.CandidateRelease{Revision: copy.ReleaseManifest.Revision, ManifestSHA256: mustReleaseDigest(t, copy.ReleaseManifest), SchemaMin: copy.ReleaseManifest.SchemaMin, SchemaMax: copy.ReleaseManifest.SchemaMax, PreparedAt: current.AcceptedAt.Add(time.Minute), OperationID: "33333333-3333-4333-8333-333333333333", Phase: setup.CandidatePhasePrepared}
		copy.ReleaseState = sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: &current, Candidate: &candidate})
		copy.ReleaseTarget = ReleaseTargetCandidate
		copyProbe := probe.clone()
		copyProbe.releaseLink.Target = "release-root/" + current.Revision
		report := newTestInspector(&copyProbe).Inspect(copy)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusPass)
	})
	t.Run("switched candidate requires candidate target", func(t *testing.T) {
		copy := input
		current := *copy.ReleaseState.Current
		current.Revision, current.ManifestSHA256, current.OperationID = strings.Repeat("b", 40), strings.Repeat("b", 64), "22222222-2222-4222-8222-222222222222"
		candidate := setup.CandidateRelease{Revision: copy.ReleaseManifest.Revision, ManifestSHA256: mustReleaseDigest(t, copy.ReleaseManifest), SchemaMin: copy.ReleaseManifest.SchemaMin, SchemaMax: copy.ReleaseManifest.SchemaMax, PreparedAt: current.AcceptedAt.Add(time.Minute), OperationID: "33333333-3333-4333-8333-333333333333", Phase: setup.CandidatePhaseSwitched}
		copy.ReleaseState = sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: &current, Candidate: &candidate})
		copy.ReleaseTarget = ReleaseTargetCandidate
		copyProbe := probe.clone()
		copyProbe.releaseLink.Target = "release-root/" + copy.ReleaseManifest.Revision
		report := newTestInspector(&copyProbe).Inspect(copy)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusPass)
		copy.ReleaseTarget = ReleaseTargetAuto
		report = newTestInspector(&copyProbe).Inspect(copy)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusPass)
	})
	t.Run("initial prepared candidate has no active link", func(t *testing.T) {
		copy := input
		candidate := setup.CandidateRelease{Revision: copy.ReleaseManifest.Revision, ManifestSHA256: mustReleaseDigest(t, copy.ReleaseManifest), SchemaMin: copy.ReleaseManifest.SchemaMin, SchemaMax: copy.ReleaseManifest.SchemaMax, PreparedAt: time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC), OperationID: "22222222-2222-4222-8222-222222222222", Phase: setup.CandidatePhasePrepared}
		copy.ReleaseState = sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Candidate: &candidate})
		copy.ReleaseTarget = ReleaseTargetCandidate
		report := newTestInspector(probe).Inspect(copy)
		requireStatus(t, report, CheckCurrentReleaseLink, StatusNotApplicable)
	})
}

func TestWritersRejectCallerText(t *testing.T) {
	report := Report{Version: 99, Profile: "/private/profile", Supported: true, Checks: []Check{{
		Code: CheckRuntime, Status: StatusFail, Fact: "/private/fact", Remediation: RemediationUseSupportedHost, Message: "/private/message",
	}, {Code: "private-code", Status: StatusPass, Fact: "private", Remediation: RemediationNone, Message: "private"}}}
	var jsonOutput, humanOutput bytes.Buffer
	if err := WriteJSON(&jsonOutput, report); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if err := WriteHuman(&humanOutput, report); err != nil {
		t.Fatalf("WriteHuman() error = %v", err)
	}
	for _, value := range []string{"/private", "private-code", "private/message"} {
		if strings.Contains(jsonOutput.String(), value) || strings.Contains(humanOutput.String(), value) {
			t.Fatalf("writer leaked %q: json=%q human=%q", value, jsonOutput.String(), humanOutput.String())
		}
	}
}

func TestWritersBlockMissingRequiredChecks(t *testing.T) {
	for _, report := range []Report{
		{},
		{Checks: []Check{{Code: "unknown", Status: StatusPass, Remediation: RemediationNone}}},
		{Profile: setup.ProfileUbuntu2404, Checks: []Check{{Code: CheckRuntime, Status: StatusPass, Remediation: RemediationNone}}},
	} {
		projected := sanitizeReport(report)
		if projected.Supported {
			t.Fatalf("sanitizeReport(%#v) reported supported", report)
		}
		if len(projected.Checks) != len(checkOrder) {
			t.Fatalf("sanitizeReport(%#v) checks = %d, want %d", report, len(projected.Checks), len(checkOrder))
		}
		requireStatus(t, projected, CheckInstallationDocument, StatusBlocked)
	}
}

type fakeProbe struct {
	host           HostObservation
	hostErr        error
	account        AccountObservation
	accountErr     error
	paths          map[string]PathObservation
	pathErr        error
	pathErrors     map[string]error
	releaseLink    ReleaseLinkObservation
	releaseLinkErr error
	tree           TreeObservation
	treeErr        error
	treeHook       func(context.Context)
	trustKeys      map[string]ed25519.PublicKey
}

func (probe *fakeProbe) clone() fakeProbe {
	result := *probe
	result.paths = make(map[string]PathObservation, len(probe.paths))
	for name, value := range probe.paths {
		result.paths[name] = value
	}
	result.pathErrors = make(map[string]error, len(probe.pathErrors))
	for name, err := range probe.pathErrors {
		result.pathErrors[name] = err
	}
	result.trustKeys = cloneTrustKeys(probe.trustKeys)
	return result
}

func (probe *fakeProbe) Host() (HostObservation, error) { return probe.host, probe.hostErr }
func (probe *fakeProbe) ServiceAccount(name string) (AccountObservation, error) {
	if name != fixedServiceIdentity {
		return AccountObservation{}, errors.New("unexpected account request")
	}
	return probe.account, probe.accountErr
}
func (probe *fakeProbe) Path(name string) (PathObservation, error) {
	if probe.pathErr != nil {
		return PathObservation{}, probe.pathErr
	}
	if err := probe.pathErrors[name]; err != nil {
		return PathObservation{}, err
	}
	value, found := probe.paths[name]
	if !found {
		return PathObservation{}, errors.New("private unexpected path: " + name)
	}
	return value, nil
}
func (probe *fakeProbe) ReleaseLink(string) (ReleaseLinkObservation, error) {
	return probe.releaseLink, probe.releaseLinkErr
}
func (probe *fakeProbe) ReleaseTree(ctx context.Context, _ string, _ []byte, _ []byte, _ setup.ReleaseManifest) (TreeObservation, error) {
	if probe.treeHook != nil {
		probe.treeHook(ctx)
	}
	return probe.tree, probe.treeErr
}

func supportedInput(t *testing.T) (Input, *fakeProbe) {
	t.Helper()
	document := sealInstallation(t, setup.InstallationDocument{
		Version: setup.InstallationDocumentVersion, Profile: setup.ProfileUbuntu2404,
		MapProfile:  "disabled",
		ServiceUser: "nc-gallery", ServiceGroup: "nc-gallery", PostgreSQLCluster: "16/main", PostgreSQLRole: "nc-gallery", PostgreSQLDatabase: "carlina_gallery",
		ReleaseRoot: "/private/release-root", ReleaseTrustKeyID: "release-private", ReleaseStateFile: "/private/recovery/release-state.json",
		DataRoot: "/private/data", ManagedOriginalsRoot: "/private/data/managed-originals", DerivativesRoot: "/private/data/derivatives", StagingRoot: "/private/data/staging", QuarantineRoot: "/private/data/quarantine", BackupRoot: "/private/data/backups",
		PublicOrigin: "https://gallery.private.test", ListenOrigin: "http://127.0.0.1:9080", AllowedNextcloudOrigins: []string{"https://cloud.private.test"},
		LocalRootManifestFile: "/private/config/local-roots.json", ActiveKeyID: "active-private", ActiveKeyFile: "/private/config/key", PreviousKeyManifestFile: "/private/config/previous-keys.json", EnvironmentFile: "/private/config/galleryd.env",
		UnitDirectory: "/private/units", CurrentReleaseLink: "/private/current", MediaStackRoot: "/private/media", RecoveryDirectory: "/private/recovery",
	})
	manifest := setup.ReleaseManifest{Version: setup.ReleaseManifestVersion, KeyID: document.ReleaseTrustKeyID, Revision: strings.Repeat("a", 40), SchemaMin: 1, SchemaMax: 3, MediaStackIdentity: runtimecontract.MediaStackIdentity, RuntimeContract: setup.ReleaseRuntimeContractV5, Files: inspectorReleaseFixtureEntries()}
	var err error
	manifest, err = setup.SealReleaseManifest(manifest)
	if err != nil {
		t.Fatalf("SealReleaseManifest() error = %v", err)
	}
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	privateKey := ed25519.NewKeyFromSeed(seed)
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatalf("MarshalReleaseManifest() error = %v", err)
	}
	signature := ed25519.Sign(privateKey, encoded)
	current := setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: mustReleaseDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax, AcceptedAt: time.Date(2026, 8, 11, 9, 0, 0, 0, time.UTC), OperationID: "11111111-1111-4111-8111-111111111111"}
	state := sealReleaseState(t, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Current: &current})
	input := Input{Installation: document, ReleaseState: state, LocalRootManifest: sealLocalRoots(t, setup.LocalRootManifestDocument{Version: setup.LocalRootManifestDocumentVersion, Generation: 0, Roots: []setup.LocalRootEntry{}}), ReleaseManifest: manifest, ReleaseSignature: signature}
	probe := &fakeProbe{host: HostObservation{GOOS: "linux", GOARCH: "amd64", Ubuntu2404: true, PID1Systemd: true, Platform: PlatformNative}, account: AccountObservation{Exists: true, UID: 123, GID: 456, NoLoginShell: true, NoOrdinaryHome: true}, paths: make(map[string]PathObservation), pathErrors: make(map[string]error), tree: TreeObservation{Valid: true}, trustKeys: map[string]ed25519.PublicKey{document.ReleaseTrustKeyID: privateKey.Public().(ed25519.PublicKey)}, releaseLink: ReleaseLinkObservation{Exists: true, AncestorsSafe: true, IsSymlink: true, Inode: 1, Target: "release-root/" + manifest.Revision}}
	for index, expectation := range pathExpectations(document) {
		uid, gid := 0, 0
		switch expectation.owner {
		case ownerService:
			uid, gid = probe.account.UID, probe.account.GID
		case ownerRootServiceGroup:
			gid = probe.account.GID
		}
		filesystem := FilesystemUnknown
		if expectation.dataFilesystem || expectation.releaseFilesystem {
			filesystem = FilesystemExt4
		}
		probe.paths[expectation.path] = PathObservation{Exists: true, AncestorsSafe: true, Kind: expectation.kind, UID: uid, GID: gid, Mode: expectation.mode, Filesystem: filesystem, MountID: 1, MountIDKnown: true, Device: 1, DeviceKnown: true, Inode: uint64(index + 1), BackingDevice: 1, BackingPath: expectation.path, BackingKnown: true, AvailableBytes: 1}
	}
	return input, probe
}

func inspectorReleaseFixtureEntries() []setup.ReleaseFileEntry {
	files := []struct {
		path string
		mode uint32
		data []byte
	}{
		{"galleryd", 0o755, []byte("gallery release payload\n")},
		{"scripts/build-media-stack.sh", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/carlina-vips", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/carlina-vipsheader", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/libraw-capabilities.cpp", 0o644, []byte("int main() { return 0; }\n")},
		{"web/index.html", 0o644, []byte("<!doctype html>\n")},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(files))
	for _, file := range files {
		digest := sha256.Sum256(file.data)
		entries = append(entries, setup.ReleaseFileEntry{Path: file.path, Mode: file.mode, Length: int64(len(file.data)), SHA256: fmtHex(digest[:])})
	}
	return entries
}

func newTestInspector(probe *fakeProbe) Inspector {
	return newInspectorForTest(probe, probe.trustKeys)
}

func sealInstallation(t *testing.T, document setup.InstallationDocument) setup.InstallationDocument {
	t.Helper()
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	return sealed
}

func sealReleaseState(t *testing.T, state setup.ReleaseState) setup.ReleaseState {
	t.Helper()
	sealed, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatalf("SealReleaseState() error = %v", err)
	}
	return sealed
}

func sealLocalRoots(t *testing.T, document setup.LocalRootManifestDocument) setup.LocalRootManifestDocument {
	t.Helper()
	sealed, err := setup.SealLocalRootManifestDocument(document)
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument() error = %v", err)
	}
	return sealed
}

func mustReleaseDigest(t *testing.T, manifest setup.ReleaseManifest) string {
	t.Helper()
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		t.Fatalf("ReleaseManifestDigest() error = %v", err)
	}
	return digest
}

func requireStatus(t *testing.T, report Report, code CheckCode, expected Status) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			if check.Status != expected {
				t.Fatalf("%s status = %s, want %s", code, check.Status, expected)
			}
			return
		}
	}
	t.Fatalf("missing check %s", code)
}

func assertNoPrivateText(t *testing.T, report Report, forbidden ...string) {
	t.Helper()
	var jsonOutput, humanOutput bytes.Buffer
	if err := WriteJSON(&jsonOutput, report); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if err := WriteHuman(&humanOutput, report); err != nil {
		t.Fatalf("WriteHuman() error = %v", err)
	}
	for _, value := range forbidden {
		if strings.Contains(jsonOutput.String(), value) || strings.Contains(humanOutput.String(), value) {
			t.Fatalf("report leaked %q: json=%q human=%q", value, jsonOutput.String(), humanOutput.String())
		}
	}
}

func fmtHex(value []byte) string {
	const alphabet = "0123456789abcdef"
	result := make([]byte, len(value)*2)
	for index, b := range value {
		result[index*2], result[index*2+1] = alphabet[b>>4], alphabet[b&15]
	}
	return string(result)
}
