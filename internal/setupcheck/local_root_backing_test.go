package setupcheck

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestInspectorComposesCanonicalLocalRootBackingProof(t *testing.T) {
	input, probe := supportedInput(t)
	input.LocalRootManifest = sealLocalRoots(t, setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 1,
		Roots: []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: "/private/photo-source"}},
	})
	called := 0
	inspector := newInspectorWithTrustKeysAndLocalRoots(probe, probe.trustKeys, func(document setup.LocalRootManifestDocument, managedPaths []string) error {
		called++
		if !reflect.DeepEqual(document, input.LocalRootManifest) {
			t.Fatalf("validator received a different local-root authority: %#v", document)
		}
		want := expectedLocalRootManagedPaths(input.Installation)
		if !reflect.DeepEqual(managedPaths, want) {
			t.Fatalf("managed paths = %#v, want %#v", managedPaths, want)
		}
		assertUniqueManagedPaths(t, managedPaths)
		return nil
	})
	report := inspector.Inspect(input)
	if called != 1 {
		t.Fatalf("local backing proof calls = %d, want 1", called)
	}
	requireStatus(t, report, CheckLocalRootBacking, StatusPass)
	assertNoPrivateText(t, report, "/private/photo-source")
}

func TestInspectorDefaultLocalRootBackingUsesSourceProof(t *testing.T) {
	input, probe := supportedInput(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "photo.jpg"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	input.LocalRootManifest = sealLocalRoots(t, setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 1,
		Roots: []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: root}},
	})
	report := newInspectorWithTrustKeys(probe, probe.trustKeys).Inspect(input)
	requireStatus(t, report, CheckLocalRootBacking, StatusPass)
}

func TestInspectorLocalRootBackingClosedOutcomesAndRedaction(t *testing.T) {
	input, probe := supportedInput(t)
	input.LocalRootManifest = sealLocalRoots(t, setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 1,
		Roots: []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: "/private/photo-source"}},
	})
	for _, test := range []struct {
		name            string
		proofErr        error
		wantStatus      Status
		wantRemediation RemediationCode
	}{
		{name: "unsafe backing fails", proofErr: source.ErrLocalUnsafe, wantStatus: StatusFail, wantRemediation: RemediationValidateLocalBacking},
		{name: "unavailable backing blocks", proofErr: errors.New("private /source mount 12345"), wantStatus: StatusBlocked, wantRemediation: RemediationRetryInspection},
	} {
		t.Run(test.name, func(t *testing.T) {
			inspector := newInspectorWithTrustKeysAndLocalRoots(probe, probe.trustKeys, func(setup.LocalRootManifestDocument, []string) error {
				return test.proofErr
			})
			report := inspector.Inspect(input)
			requireStatus(t, report, CheckLocalRootBacking, test.wantStatus)
			check := localRootBackingCheck(t, report)
			if check.Remediation != test.wantRemediation {
				t.Fatalf("remediation = %s, want %s", check.Remediation, test.wantRemediation)
			}
			assertNoPrivateText(t, report, "/private/photo-source", "/source", "12345", "photos", "Photos")
		})
	}
}

func TestInspectorLocalRootBackingEmptyAndInvalidAuthorityDoNotCallProof(t *testing.T) {
	input, probe := supportedInput(t)
	calls := 0
	inspector := newInspectorWithTrustKeysAndLocalRoots(probe, probe.trustKeys, func(setup.LocalRootManifestDocument, []string) error {
		calls++
		return nil
	})
	report := inspector.Inspect(input)
	requireStatus(t, report, CheckLocalRootBacking, StatusNotApplicable)
	if calls != 0 {
		t.Fatalf("empty generation-zero manifest invoked proof %d times", calls)
	}

	invalid := input
	invalid.LocalRootManifest.Digest = "0000000000000000000000000000000000000000000000000000000000000000"
	report = inspector.Inspect(invalid)
	requireStatus(t, report, CheckLocalRootBacking, StatusBlocked)
	if calls != 0 {
		t.Fatalf("invalid authority invoked proof %d times", calls)
	}
}

func TestLocalRootManagedPathsIncludesEveryProtectedLocationOnce(t *testing.T) {
	document := setup.InstallationDocument{
		ReleaseRoot: "/release", MediaStackRoot: "/media", UnitDirectory: "/units",
		DataRoot: "/data", ManagedOriginalsRoot: "/data/managed-originals", DerivativesRoot: "/data/derivatives",
		StagingRoot: "/data/staging", QuarantineRoot: "/data/quarantine", BackupRoot: "/data/backups",
		RecoveryDirectory: "/recovery", ReleaseStateFile: "/state/release-state.json",
		LocalRootManifestFile: "/config/local-roots.json", EnvironmentFile: "/environment/gallery.env",
		ActiveKeyFile: "/keys/active.key", PreviousKeyManifestFile: "/previous/keys.json",
		CurrentReleaseLink: "/activation/current",
	}
	want := []string{
		"/etc/carlina-gallery", "/var/lib/postgresql/16/main",
		"/release", "/media", "/units", "/data", "/data/managed-originals", "/data/derivatives",
		"/data/staging", "/data/quarantine", "/data/backups", "/recovery", "/state", "/config",
		"/environment", "/keys", "/previous", "/activation",
	}
	got := localRootManagedPaths(document)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("localRootManagedPaths() = %#v, want %#v", got, want)
	}
	assertUniqueManagedPaths(t, got)
}

func expectedLocalRootManagedPaths(document setup.InstallationDocument) []string {
	return []string{
		"/etc/carlina-gallery",
		"/var/lib/postgresql/16/main",
		document.ReleaseRoot,
		document.MediaStackRoot,
		document.UnitDirectory,
		document.DataRoot,
		document.ManagedOriginalsRoot,
		document.DerivativesRoot,
		document.StagingRoot,
		document.QuarantineRoot,
		document.BackupRoot,
		document.RecoveryDirectory,
		filepath.Dir(document.LocalRootManifestFile),
		filepath.Dir(document.CurrentReleaseLink),
	}
}

func assertUniqueManagedPaths(t *testing.T, paths []string) {
	t.Helper()
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" || !filepath.IsAbs(path) {
			t.Fatalf("managed path is not absolute: %q", path)
		}
		if _, duplicate := seen[path]; duplicate {
			t.Fatalf("managed path appears more than once: %q", path)
		}
		seen[path] = struct{}{}
	}
}

func localRootBackingCheck(t *testing.T, report Report) Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == CheckLocalRootBacking {
			return check
		}
	}
	t.Fatalf("local root backing check is missing")
	return Check{}
}
