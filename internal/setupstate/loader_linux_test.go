//go:build linux

package setupstate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
	"golang.org/x/sys/unix"
)

func TestLoadAtExactInstalledState(t *testing.T) {
	fixture := newStateFixture(t)
	result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto)
	if result.Code != LoadReady || !result.Ready() {
		t.Fatalf("loadAt() code/ready = %q/%v, want ready/true", result.Code, result.Ready())
	}
	if result.Input.Installation.Digest != fixture.installation.Digest || result.Input.ReleaseState.Digest != fixture.state.Digest ||
		result.Input.LocalRootManifest.Digest != fixture.localRoots.Digest || result.Input.ReleaseManifest.Revision != fixture.currentRevision ||
		!bytes.Equal(result.Input.ReleaseSignature, fixture.signatures[fixture.currentRevision]) {
		t.Fatalf("loadAt() input = %#v, want exact installed authority", result.Input)
	}
}

func TestLoadAtSelectsOnlyStateBoundTarget(t *testing.T) {
	fixture := newStateFixture(t)
	for _, test := range []struct {
		name     string
		target   setupcheck.ReleaseTarget
		revision string
		code     LoadCode
	}{
		{name: "auto chooses current", target: setupcheck.ReleaseTargetAuto, revision: fixture.currentRevision, code: LoadReady},
		{name: "current", target: setupcheck.ReleaseTargetCurrent, revision: fixture.currentRevision, code: LoadReady},
		{name: "candidate", target: setupcheck.ReleaseTargetCandidate, revision: fixture.candidateRevision, code: LoadReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := loadAt(fixture.setupPath, test.target)
			if result.Code != test.code || result.Input.ReleaseManifest.Revision != test.revision {
				t.Fatalf("loadAt(%q) = code %q, revision %q; want %q, %q", test.target, result.Code, result.Input.ReleaseManifest.Revision, test.code, test.revision)
			}
		})
	}

	initial := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Candidate: fixture.state.Candidate}
	fixture.writeState(t, sealReleaseState(t, initial))
	result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto)
	if result.Code != LoadReady || result.Input.ReleaseManifest.Revision != fixture.candidateRevision {
		t.Fatalf("initial auto = code %q, revision %q; want ready candidate %q", result.Code, result.Input.ReleaseManifest.Revision, fixture.candidateRevision)
	}
	result = loadAt(fixture.setupPath, setupcheck.ReleaseTargetCurrent)
	if result.Code != LoadReleaseEnvelopeUnavailable {
		t.Fatalf("initial current code = %q, want %q", result.Code, LoadReleaseEnvelopeUnavailable)
	}
	result = loadAt(fixture.setupPath, setupcheck.ReleaseTarget("directory-name"))
	if result.Code != LoadReleaseEnvelopeUnavailable {
		t.Fatalf("unrecognized target code = %q, want %q", result.Code, LoadReleaseEnvelopeUnavailable)
	}
}

func TestLoadAtRejectsMalformedAndTamperedCanonicalDocuments(t *testing.T) {
	for _, test := range []struct {
		name   string
		file   func(*stateFixture) string
		code   LoadCode
		tamper func([]byte) []byte
	}{
		{
			name: "installation", file: func(fixture *stateFixture) string { return fixture.setupPath }, code: LoadInstallationUnavailable,
			tamper: func(value []byte) []byte {
				return bytes.Replace(value, []byte(`"map_profile":"disabled"`), []byte(`"map_profile":"open-vector"`), 1)
			},
		},
		{
			name: "release state", file: func(fixture *stateFixture) string { return fixture.statePath }, code: LoadReleaseStateUnavailable,
			tamper: func(value []byte) []byte {
				return bytes.Replace(value, []byte(`"generation":2`), []byte(`"generation":3`), 1)
			},
		},
		{
			name: "local roots", file: func(fixture *stateFixture) string { return fixture.localRootsPath }, code: LoadLocalRootsUnavailable,
			tamper: func(value []byte) []byte {
				return bytes.Replace(value, []byte(`"generation":1`), []byte(`"generation":2`), 1)
			},
		},
		{
			name: "release manifest", file: func(fixture *stateFixture) string { return fixture.manifestPaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable,
			tamper: func(value []byte) []byte {
				return bytes.Replace(value, []byte(`"version":2`), []byte(`"version":1`), 1)
			},
		},
	} {
		t.Run(test.name+" canonical tamper", func(t *testing.T) {
			fixture := newStateFixture(t)
			name := test.file(fixture)
			original, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			writeFixtureFile(t, name, test.tamper(original), fixtureMode(name))
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != test.code {
				t.Fatalf("canonical tamper code = %q, want %q", result.Code, test.code)
			}
		})
		t.Run(test.name+" malformed", func(t *testing.T) {
			fixture := newStateFixture(t)
			name := test.file(fixture)
			writeFixtureFile(t, name, []byte(`{}`), fixtureMode(name))
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != test.code {
				t.Fatalf("malformed code = %q, want %q", result.Code, test.code)
			}
		})
	}
}

func TestLoadAtRejectsUnsafeFinalNodesAndModes(t *testing.T) {
	for _, test := range []struct {
		name string
		path func(*stateFixture) string
		code LoadCode
		mode os.FileMode
	}{
		{name: "setup symlink", path: func(fixture *stateFixture) string { return fixture.setupPath }, code: LoadInstallationUnavailable, mode: 0o600},
		{name: "release state symlink", path: func(fixture *stateFixture) string { return fixture.statePath }, code: LoadReleaseStateUnavailable, mode: 0o600},
		{name: "local roots symlink", path: func(fixture *stateFixture) string { return fixture.localRootsPath }, code: LoadLocalRootsUnavailable, mode: 0o600},
		{name: "manifest symlink", path: func(fixture *stateFixture) string { return fixture.manifestPaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, mode: 0o644},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStateFixture(t)
			name := test.path(fixture)
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", name); err != nil {
				t.Fatal(err)
			}
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != test.code {
				t.Fatalf("symlink code = %q, want %q", result.Code, test.code)
			}
		})
	}

	t.Run("fifo is never opened for reading", func(t *testing.T) {
		fixture := newStateFixture(t)
		if err := os.Remove(fixture.setupPath); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(fixture.setupPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != LoadInstallationUnavailable {
			t.Fatalf("fifo code = %q, want %q", result.Code, LoadInstallationUnavailable)
		}
	})

	t.Run("socket is rejected as a special final node", func(t *testing.T) {
		placeholder, err := os.CreateTemp("/tmp", "csg-setupstate-")
		if err != nil {
			t.Fatal(err)
		}
		name := placeholder.Name()
		if err := placeholder.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = listener.Close()
			_ = os.Remove(name)
		})
		owner := expectedOwner{uid: os.Geteuid(), gid: os.Getegid()}
		if _, ok := readProtectedFile(name, 0o600, maxStateDocumentBytes, owner, false, nil); ok {
			t.Fatal("socket special node was accepted")
		}
	})

	for _, test := range []struct {
		name string
		path func(*stateFixture) string
		code LoadCode
		mode os.FileMode
	}{
		{name: "setup mode", path: func(fixture *stateFixture) string { return fixture.setupPath }, code: LoadInstallationUnavailable, mode: 0o644},
		{name: "release state mode", path: func(fixture *stateFixture) string { return fixture.statePath }, code: LoadReleaseStateUnavailable, mode: 0o644},
		{name: "local roots mode", path: func(fixture *stateFixture) string { return fixture.localRootsPath }, code: LoadLocalRootsUnavailable, mode: 0o644},
		{name: "manifest mode", path: func(fixture *stateFixture) string { return fixture.manifestPaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, mode: 0o600},
		{name: "signature mode", path: func(fixture *stateFixture) string { return fixture.signaturePaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, mode: 0o600},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStateFixture(t)
			if err := os.Chmod(test.path(fixture), test.mode); err != nil {
				t.Fatal(err)
			}
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != test.code {
				t.Fatalf("wrong mode code = %q, want %q", result.Code, test.code)
			}
		})
	}
}

func TestLoadAtRejectsOversizeAndIncompleteEnvelope(t *testing.T) {
	for _, test := range []struct {
		name string
		path func(*stateFixture) string
		code LoadCode
		size int
		mode os.FileMode
	}{
		{name: "setup", path: func(fixture *stateFixture) string { return fixture.setupPath }, code: LoadInstallationUnavailable, size: maxStateDocumentBytes + 1, mode: 0o600},
		{name: "release state", path: func(fixture *stateFixture) string { return fixture.statePath }, code: LoadReleaseStateUnavailable, size: maxStateDocumentBytes + 1, mode: 0o600},
		{name: "local roots", path: func(fixture *stateFixture) string { return fixture.localRootsPath }, code: LoadLocalRootsUnavailable, size: maxStateDocumentBytes + 1, mode: 0o600},
		{name: "manifest", path: func(fixture *stateFixture) string { return fixture.manifestPaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, size: maxReleaseManifestBytes + 1, mode: 0o644},
		{name: "signature", path: func(fixture *stateFixture) string { return fixture.signaturePaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, size: ed25519.SignatureSize + 1, mode: 0o644},
		{name: "short signature", path: func(fixture *stateFixture) string { return fixture.signaturePaths[fixture.currentRevision] }, code: LoadReleaseEnvelopeUnavailable, size: ed25519.SignatureSize - 1, mode: 0o644},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStateFixture(t)
			writeFixtureFile(t, test.path(fixture), bytes.Repeat([]byte{'x'}, test.size), test.mode)
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != test.code {
				t.Fatalf("oversize code = %q, want %q", result.Code, test.code)
			}
		})
	}

	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *stateFixture)
	}{
		{
			name: "missing manifest",
			prepare: func(t *testing.T, fixture *stateFixture) {
				t.Helper()
				if err := os.Remove(fixture.manifestPaths[fixture.currentRevision]); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing signature",
			prepare: func(t *testing.T, fixture *stateFixture) {
				t.Helper()
				if err := os.Remove(fixture.signaturePaths[fixture.currentRevision]); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "alternative sidecar name is ignored",
			prepare: func(t *testing.T, fixture *stateFixture) {
				t.Helper()
				contents, err := os.ReadFile(fixture.manifestPaths[fixture.currentRevision])
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(fixture.manifestPaths[fixture.currentRevision]); err != nil {
					t.Fatal(err)
				}
				writeFixtureFile(t, filepath.Join(filepath.Dir(fixture.manifestPaths[fixture.currentRevision]), "manifest.json"), contents, 0o644)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStateFixture(t)
			test.prepare(t, fixture)
			if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != LoadReleaseEnvelopeUnavailable {
				t.Fatalf("incomplete envelope code = %q, want %q", result.Code, LoadReleaseEnvelopeUnavailable)
			}
		})
	}
}

func TestProtectedReaderRejectsMutationAndUnsafeMetadata(t *testing.T) {
	name := filepath.Join(t.TempDir(), "state.json")
	writeFixtureFile(t, name, []byte("immutable"), 0o600)
	owner := expectedOwner{uid: os.Geteuid(), gid: os.Getegid()}
	if _, ok := readProtectedFile(name, 0o600, maxStateDocumentBytes, owner, false, func() {
		writeFixtureFile(t, name, []byte("mutated!!!"), 0o600)
	}); ok {
		t.Fatal("reader accepted a mutation between metadata checks")
	}

	if safeProtectedDirectory(protectedFileIdentity{mode: unix.S_IFDIR | 0o777, uid: 0}, expectedOwner{}) {
		t.Fatal("world-writable ancestor passed")
	}
	if safeProtectedDirectory(protectedFileIdentity{mode: unix.S_IFDIR | 0o755, uid: 1}, expectedOwner{}) {
		t.Fatal("non-root ancestor passed")
	}
	if !safeProtectedDirectory(protectedFileIdentity{mode: unix.S_IFDIR | 0o750, uid: 0}, expectedOwner{}) {
		t.Fatal("root-owned non-shared ancestor failed")
	}

	if os.Geteuid() != 0 {
		return
	}
	fixture := newStateFixture(t)
	if err := os.Chown(fixture.statePath, 1, 1); err != nil {
		t.Fatal(err)
	}
	if result := loadAt(fixture.setupPath, setupcheck.ReleaseTargetAuto); result.Code != LoadReleaseStateUnavailable {
		t.Fatalf("wrong owner code = %q, want %q", result.Code, LoadReleaseStateUnavailable)
	}
}

func TestResultHasOnlyClosedStatusAndInput(t *testing.T) {
	result := loadAt(filepath.Join(t.TempDir(), "missing", "setup.json"), setupcheck.ReleaseTargetAuto)
	if result.Code != LoadInstallationUnavailable || result.Ready() {
		t.Fatalf("missing setup result = %#v", result)
	}
	typeOfResult := reflect.TypeOf(Result{})
	if typeOfResult.NumField() != 2 || typeOfResult.Field(0).Name != "Input" || typeOfResult.Field(1).Name != "Code" {
		t.Fatalf("Result fields = %#v, want only Input and Code", typeOfResult)
	}
	for _, code := range []LoadCode{LoadInstallationUnavailable, LoadReleaseStateUnavailable, LoadLocalRootsUnavailable, LoadReleaseEnvelopeUnavailable, LoadReady} {
		if !strings.Contains(string(code), "_") && code != LoadReady {
			t.Fatalf("load code %q is not a closed identifier", code)
		}
	}
}

type stateFixture struct {
	root              string
	setupPath         string
	statePath         string
	localRootsPath    string
	releaseRoot       string
	currentRevision   string
	candidateRevision string
	installation      setup.InstallationDocument
	state             setup.ReleaseState
	localRoots        setup.LocalRootManifestDocument
	manifestPaths     map[string]string
	signaturePaths    map[string]string
	signatures        map[string][]byte
}

func newStateFixture(t *testing.T) *stateFixture {
	t.Helper()
	root := t.TempDir()
	fixture := &stateFixture{
		root: root, setupPath: filepath.Join(root, "etc", "carlina-gallery", "setup.json"),
		statePath:       filepath.Join(root, "var", "lib", "carlina-gallery", "setup", "release-state.json"),
		localRootsPath:  filepath.Join(root, "etc", "carlina", "local-roots.json"),
		releaseRoot:     filepath.Join(root, "opt", "carlina", "releases"),
		currentRevision: strings.Repeat("a", 40), candidateRevision: strings.Repeat("b", 40),
		manifestPaths: make(map[string]string), signaturePaths: make(map[string]string), signatures: make(map[string][]byte),
	}
	current := fixture.writeRelease(t, fixture.currentRevision)
	candidate := fixture.writeRelease(t, fixture.candidateRevision)

	currentDigest := releaseManifestDigest(t, current)
	candidateDigest := releaseManifestDigest(t, candidate)
	acceptedAt := time.Date(2026, time.August, 11, 9, 0, 0, 0, time.UTC)
	fixture.state = sealReleaseState(t, setup.ReleaseState{
		Version: setup.ReleaseStateVersion, Generation: 2,
		Current: &setup.ReleaseRecord{
			Revision: fixture.currentRevision, ManifestSHA256: currentDigest, SchemaMin: 1, SchemaMax: 1,
			AcceptedAt: acceptedAt, OperationID: "11111111-1111-4111-8111-111111111111",
		},
		Candidate: &setup.CandidateRelease{
			Revision: fixture.candidateRevision, ManifestSHA256: candidateDigest, SchemaMin: 1, SchemaMax: 1,
			PreparedAt: acceptedAt.Add(time.Minute), OperationID: "22222222-2222-4222-8222-222222222222", Phase: setup.CandidatePhasePrepared,
		},
	})
	fixture.localRoots = sealLocalRoots(t, setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 1,
		Roots: []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: filepath.Join(root, "mnt", "photos")}},
	})
	recovery := filepath.Dir(fixture.statePath)
	dataRoot := filepath.Join(root, "srv", "carlina", "data")
	fixture.installation = sealInstallation(t, setup.InstallationDocument{
		Version: setup.InstallationDocumentVersion, Profile: setup.ProfileUbuntu2404,
		MapProfile:  "disabled",
		ServiceUser: "nc-gallery", ServiceGroup: "nc-gallery",
		PostgreSQLCluster: "16/main", PostgreSQLRole: "nc-gallery", PostgreSQLDatabase: "carlina_gallery",
		ReleaseRoot: fixture.releaseRoot, ReleaseTrustKeyID: "release-test", ReleaseStateFile: fixture.statePath,
		DataRoot: dataRoot, ManagedOriginalsRoot: filepath.Join(dataRoot, "managed-originals"), DerivativesRoot: filepath.Join(dataRoot, "derivatives"),
		StagingRoot: filepath.Join(dataRoot, "staging"), QuarantineRoot: filepath.Join(dataRoot, "quarantine"), BackupRoot: filepath.Join(dataRoot, "backups"),
		PublicOrigin: "https://gallery.example.test", ListenOrigin: "http://127.0.0.1:8080", AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		LocalRootManifestFile: fixture.localRootsPath, ActiveKeyID: "active-key", ActiveKeyFile: filepath.Join(root, "etc", "carlina", "credential.key"),
		PreviousKeyManifestFile: filepath.Join(root, "etc", "carlina", "previous-keys.json"), EnvironmentFile: filepath.Join(root, "etc", "carlina", "environment"),
		UnitDirectory: filepath.Join(root, "etc", "systemd", "system"), CurrentReleaseLink: filepath.Join(root, "opt", "carlina", "current"),
		MediaStackRoot: filepath.Join(root, "opt", "carlina", "media"), RecoveryDirectory: recovery,
	})
	fixture.writeState(t, fixture.state)
	localRootsBytes, err := setup.MarshalLocalRootManifestDocument(fixture.localRoots)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, fixture.localRootsPath, localRootsBytes, 0o600)
	installationBytes, err := setup.MarshalInstallationDocument(fixture.installation)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, fixture.setupPath, installationBytes, 0o600)
	return fixture
}

func (fixture *stateFixture) writeRelease(t *testing.T, revision string) setup.ReleaseManifest {
	t.Helper()
	files := []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{"galleryd", []byte("payload for " + revision), 0o755},
		{"scripts/build-media-stack.sh", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/carlina-vips", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/carlina-vipsheader", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/libraw-capabilities.cpp", []byte("int main() { return 0; }\n"), 0o644},
		{"web/index.html", []byte("<!doctype html>\n"), 0o644},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(files))
	for _, file := range files {
		digest := sha256.Sum256(file.data)
		entries = append(entries, setup.ReleaseFileEntry{Path: file.path, Mode: uint32(file.mode), Length: int64(len(file.data)), SHA256: fmt.Sprintf("%x", digest)})
	}
	manifest := sealReleaseManifest(t, setup.ReleaseManifest{
		Version: setup.ReleaseManifestVersion, KeyID: "release-test", Revision: revision, SchemaMin: 1, SchemaMax: 1, MediaStackIdentity: "libvips-test",
		RuntimeContract: setup.ReleaseRuntimeContractV5,
		Files:           entries,
	})
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(fixture.releaseRoot, revision)
	for _, file := range files {
		writeFixtureFile(t, filepath.Join(directory, filepath.FromSlash(file.path)), file.data, file.mode)
	}
	manifestPath := filepath.Join(directory, setup.ReleaseManifestFilename)
	signaturePath := filepath.Join(directory, setup.ReleaseManifestSignatureFilename)
	signature := bytes.Repeat([]byte{byte(len(revision))}, ed25519.SignatureSize)
	writeFixtureFile(t, manifestPath, encoded, 0o644)
	writeFixtureFile(t, signaturePath, signature, 0o644)
	fixture.manifestPaths[revision] = manifestPath
	fixture.signaturePaths[revision] = signaturePath
	fixture.signatures[revision] = signature
	return manifest
}

func (fixture *stateFixture) writeState(t *testing.T, state setup.ReleaseState) {
	t.Helper()
	encoded, err := setup.MarshalReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, fixture.statePath, encoded, 0o600)
	fixture.state = state
}

func sealInstallation(t *testing.T, document setup.InstallationDocument) setup.InstallationDocument {
	t.Helper()
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func sealReleaseState(t *testing.T, state setup.ReleaseState) setup.ReleaseState {
	t.Helper()
	sealed, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func sealLocalRoots(t *testing.T, document setup.LocalRootManifestDocument) setup.LocalRootManifestDocument {
	t.Helper()
	sealed, err := setup.SealLocalRootManifestDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func sealReleaseManifest(t *testing.T, manifest setup.ReleaseManifest) setup.ReleaseManifest {
	t.Helper()
	sealed, err := setup.SealReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func releaseManifestDigest(t *testing.T, manifest setup.ReleaseManifest) string {
	t.Helper()
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func writeFixtureFile(t *testing.T, name string, contents []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, contents, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func fixtureMode(name string) os.FileMode {
	if filepath.Base(name) == setup.ReleaseManifestFilename || filepath.Base(name) == setup.ReleaseManifestSignatureFilename {
		return 0o644
	}
	return 0o600
}
