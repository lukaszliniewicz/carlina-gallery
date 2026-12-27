//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func localAIKeyFixture(t *testing.T) (InitialPlan, keyMaterialConfig, userObservation) {
	t.Helper()
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x42}, 64)))
	document := plan.Authority.Installation
	document.LocalAI = true
	var err error
	plan.Authority.Installation, err = setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(document.RecoveryDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(plan.Authority.ReleaseState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(document.ReleaseStateFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	return plan, config, service
}

func TestManagedCPUKeyCreationPreservationAndPublishedMissingRefusal(t *testing.T) {
	plan, config, _ := localAIKeyFixture(t)
	if _, err := convergeKeyMaterialWithConfig(context.Background(), plan, config); err != nil {
		t.Fatal(err)
	}
	tokenPath := managedCPUKeyPath(plan.Authority.Installation)
	token, err := os.ReadFile(tokenPath)
	if err != nil || len(token) != 64 || !validManagedCPUKey(token) {
		t.Fatal("generated token contract failed")
	}
	defer wipeKeyMaterial(token)
	info, err := os.Stat(tokenPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("token mode invalid")
	}
	config.random = bytes.NewReader(nil)
	if _, err := convergeKeyMaterialWithConfig(context.Background(), plan, config); err != nil {
		t.Fatal("rerun replaced or regenerated token")
	}
	again, err := os.ReadFile(tokenPath)
	if err != nil || !bytes.Equal(token, again) {
		t.Fatal("token changed")
	}
	wipeKeyMaterial(again)
	state, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: &setup.ReleaseRecord{Revision: strings.Repeat("a", 40), ManifestSHA256: strings.Repeat("b", 64), SchemaMin: 1, SchemaMax: 1, AcceptedAt: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan.Authority.Installation.ReleaseStateFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}
	_, err = convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if !errors.Is(err, ErrConflict) {
		t.Fatal("advanced missing token did not fail closed")
	}
	if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing advanced token was recreated")
	}
}

func TestManagedCPUKeyRejectsUnsafeExistingAndPreservesEnvelope(t *testing.T) {
	for _, kind := range []string{"short", "newline", "mode", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			plan, config, service := localAIKeyFixture(t)
			envelope := bytes.Repeat([]byte{0x41}, 32)
			if err := writeExistingKeyMaterial(plan.Authority.Installation.ActiveKeyFile, envelope, service); err != nil {
				t.Fatal(err)
			}
			path := managedCPUKeyPath(plan.Authority.Installation)
			contents := []byte(strings.Repeat("x", 64))
			if kind == "short" {
				contents = []byte("private")
			}
			if kind == "newline" {
				contents[20] = '\n'
			}
			if kind == "symlink" {
				if err := os.Symlink(plan.Authority.Installation.ActiveKeyFile, path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := writeExistingKeyMaterial(path, contents, service); err != nil {
					t.Fatal(err)
				}
				if kind == "mode" {
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := convergeKeyMaterialWithConfig(context.Background(), plan, config); err == nil || strings.Contains(err.Error(), "private") {
				t.Fatal("unsafe token accepted or disclosed")
			}
			after, err := os.ReadFile(plan.Authority.Installation.ActiveKeyFile)
			if err != nil || !bytes.Equal(after, envelope) {
				t.Fatal("envelope changed after token rejection")
			}
		})
	}
}

func TestManagedCPUBackupClassRestoresSeparateASCIISecretExactly(t *testing.T) {
	plan, key, service := localAIKeyFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	token := []byte(strings.Repeat("a", 64))
	digest := sha256.Sum256(token)
	entry := BackupFile{Path: "keys/openclip-api.key", RestorePath: managedCPUKeyPath(plan.Authority.Installation), Class: BackupFileLocalAIToken, Mode: 0o600, Length: 64, SHA256: hex.EncodeToString(digest[:])}
	if !validBackupFile(entry) {
		t.Fatal("ASCII token class rejected")
	}
	if err := os.WriteFile(filepath.Join(root, entry.Path), token, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd) //nolint:errcheck
	backup := authenticatedBackup{root: fd, plan: plan, service: service, manifest: BackupManifest{Files: []BackupFile{entry}}}
	publisher := releasePublisherConfig{anchor: key.anchor, root: key.root, syncFile: unix.Fsync, syncDirectory: unix.Fsync}
	for range 2 {
		if err := restoreManagedCPUKey(context.Background(), backup, publisher); err != nil {
			t.Fatal(err)
		}
	}
	actual, err := os.ReadFile(entry.RestorePath)
	if err != nil || !bytes.Equal(token, actual) {
		t.Fatal("restored token changed")
	}
	wipeKeyMaterial(actual)
	if err := os.WriteFile(entry.RestorePath, []byte(strings.Repeat("b", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreManagedCPUKey(context.Background(), backup, publisher); err == nil {
		t.Fatal("conflicting live token overwritten")
	}
	actual, err = os.ReadFile(entry.RestorePath)
	if err != nil || !bytes.Equal(actual, []byte(strings.Repeat("b", 64))) {
		t.Fatal("conflicting token changed")
	}
	wipeKeyMaterial(actual)
}

func TestSelectedLifecycleUnitsAndMalformedAuthorityRefusal(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		plan, err := BuildInitialPlan(InitialOptions{LocalAI: enabled, PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test-key", ActiveKeyID: "credential-test-key"})
		if err != nil {
			t.Fatal(err)
		}
		var selected []string
		controller := newInitialBaselineServiceLifecycleForConfig(initialBaselineServiceLifecycle{isRoot: func() bool { return true }, runFor: func(_ context.Context, doc setup.InstallationDocument, _ initialBaselineLifecycleAction) error {
			selected, _ = runtimecontract.UnitNamesFor(doc)
			return nil
		}})
		if _, err := controller.StartInitialBaseline(context.Background(), plan.Authority.Installation); err != nil {
			t.Fatal(err)
		}
		want, err := runtimecontract.UnitNamesFor(plan.Authority.Installation)
		if err != nil || !reflect.DeepEqual(want, selected) {
			t.Fatal("lifecycle selected wrong units")
		}
		invalid := plan.Authority.Installation
		invalid.LocalAI = !enabled
		selected = nil
		if _, err := controller.StopInitialBaseline(context.Background(), invalid); err == nil || selected != nil {
			t.Fatal("malformed authority reached lifecycle")
		}
	}
}

func TestManagedCPUBackupInventoryFollowsSealedChoice(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		plan, publisher, _, _, _ := newReleasePublisherFixture(t)
		document := plan.Authority.Installation
		document.LocalAI = enabled
		var err error
		document, err = setup.SealInstallationDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		plan.Authority.Installation = document
		encoded, err := setup.MarshalInstallationDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(publisher.installation, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
		prepareBackupFixtureFiles(t, plan, service)
		token := []byte(strings.Repeat("x", 64))
		if err := writeExistingKeyMaterial(managedCPUKeyPath(document), token, service); err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		if err := os.Chmod(stage, 0o700); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.Open(stage, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd) //nolint:errcheck
		// The locked backup coordinator creates these protected destinations
		// before invoking the copy primitive; this fixture calls it directly.
		for _, name := range []string{"authority", "keys"} {
			directory, err := createBackupDirectory(fd, name, publisher)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Close(directory); err != nil {
				t.Fatal(err)
			}
		}
		files, err := copyBackupAuthorityFiles(context.Background(), fd, document, service, nil, nil, backupLinuxConfig{publisher: publisher})
		if err != nil {
			t.Fatal(err)
		}
		entry, present := managedCPUBackupEntry(BackupManifest{Files: files})
		if present != enabled {
			t.Fatal("backup token inventory ignored sealed choice")
		}
		if enabled {
			if entry.Class == BackupFileCredentialKey || entry.KeyID != "" {
				t.Fatal("token was treated as envelope key")
			}
			actual, err := os.ReadFile(filepath.Join(stage, entry.Path))
			if err != nil || !bytes.Equal(actual, token) {
				t.Fatal("backup changed token")
			}
			wipeKeyMaterial(actual)
		}
	}
}

func TestManagedCPUKeyOwnerIsExact(t *testing.T) {
	plan, _, service := localAIKeyFixture(t)
	tokenPath := managedCPUKeyPath(plan.Authority.Installation)
	if err := writeExistingKeyMaterial(tokenPath, []byte(strings.Repeat("x", 64)), service); err != nil {
		t.Fatal(err)
	}
	parent, err := unix.Open(filepath.Dir(tokenPath), unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	wrong := service
	wrong.UID++
	if _, err := inspectKeyMaterialTarget(parent, keyMaterialTarget{name: filepath.Base(tokenPath), bearer: true}, wrong); err == nil {
		t.Fatal("wrong token owner accepted")
	}
}

func enableLocalAIRecoveryPlan(t *testing.T, plan *InitialPlan, publisher releasePublisherConfig) string {
	t.Helper()
	document := plan.Authority.Installation
	document.LocalAI = true
	var err error
	document, err = setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	plan.Authority.Installation = document
	encoded, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(publisher.installation, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	path := managedCPUKeyPath(document)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("r", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertRecoveryTokenPreserved(t *testing.T, path string, before os.FileInfo) {
	t.Helper()
	after, err := os.Stat(path)
	contents, readErr := os.ReadFile(path)
	defer wipeKeyMaterial(contents)
	if err != nil || readErr != nil || !os.SameFile(before, after) || !bytes.Equal(contents, []byte(strings.Repeat("r", 64))) {
		t.Fatal("recovery changed managed CPU credential")
	}
}

// Preserve the real authenticated-backup path while selecting the optional
// component in this private fixture. No live key or model installation exists.
func enableCleanRestoreLocalAI(t *testing.T, fixture *cleanRestoreAuthorityFixture) {
	t.Helper()
	fd, err := unix.Open(fixture.bundlePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd) //nolint:errcheck
	rootIdentity, err := publishIdentityForFD(fd)
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := loadCleanRestoreKeyring(context.Background(), publishSourceRoot{fd: fd, mountID: rootIdentity.mountID}, fixture.manifest, fixture.publisher.root, fixture.config.admission.decodeCipher)
	if err != nil {
		t.Fatal(err)
	}
	document := fixture.plan.Authority.Installation
	document.LocalAI = true
	document, err = setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	fixture.plan.Authority.Installation = document
	encoded, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	setupDigest := sha256.Sum256(encoded)
	manifest := fixture.manifest
	manifest.SetupDigest = document.Digest
	for index := range manifest.Files {
		if manifest.Files[index].Class == BackupFileSetupAuthority {
			manifest.Files[index].Length = int64(len(encoded))
			manifest.Files[index].SHA256 = hex.EncodeToString(setupDigest[:])
			if err := os.WriteFile(filepath.Join(fixture.bundlePath, manifest.Files[index].Path), encoded, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	token := []byte(strings.Repeat("r", 64))
	tokenDigest := sha256.Sum256(token)
	tokenEntry := BackupFile{Path: "keys/openclip-api.key", RestorePath: managedCPUKeyPath(document), Class: BackupFileLocalAIToken, Mode: 0o600, Length: 64, SHA256: hex.EncodeToString(tokenDigest[:])}
	if err := os.WriteFile(filepath.Join(fixture.bundlePath, tokenEntry.Path), token, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest.Files = append(manifest.Files, tokenEntry)
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	manifestBytes, err := MarshalBackupManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	seal, err := SealBackupManifest(keyring, manifest)
	if err != nil {
		t.Fatal(err)
	}
	sealBytes, err := MarshalBackupSeal(seal)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := RecoveryReceiptForManifest(manifest, manifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	receiptBytes, err := MarshalRecoveryReceipt(receipt)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct {
		path string
		data []byte
	}{{filepath.Join(fixture.bundlePath, backupManifestName), manifestBytes}, {filepath.Join(fixture.bundlePath, backupSealName), sealBytes}, {fixture.receiptPath, receiptBytes}} {
		if err := os.WriteFile(file.path, file.data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture.manifest = manifest
}
