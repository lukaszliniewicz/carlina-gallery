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
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type cleanRestoreAdmissionFixture struct {
	plan             InitialPlan
	publisher        releasePublisherConfig
	bundlePath       string
	receiptPath      string
	releaseDirectory string
	manifest         BackupManifest
}

func TestAuthenticateCleanRestoreBundleAdmitsProtocol2InputsWithoutMutation(t *testing.T) {
	fixture := newCleanRestoreAdmissionFixture(t)
	config := cleanRestoreAdmissionConfig{publisher: fixture.publisher, decodeCipher: identity.NewCredentialCipherFromEncoded}
	want := CleanRestoreAdmission{BackupID: fixture.manifest.BackupID, SchemaVersion: fixture.manifest.SchemaVersion,
		FileCount: len(fixture.manifest.Files), TotalBytes: backupManifestTotalBytes(fixture.manifest)}

	for attempt := 0; attempt < 2; attempt++ {
		backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
			fixture.releaseDirectory, config)
		if err != nil {
			t.Fatalf("attempt %d admission error = %v", attempt, err)
		}
		got, projectionErr := cleanRestoreAdmissionProjection(backup.manifest)
		cleanup()
		if projectionErr != nil || got != want {
			t.Fatalf("attempt %d admission = %#v projection error=%v, want %#v", attempt, got, projectionErr, want)
		}
	}

	if state := readTransitionFixtureState(t, fixture.plan); state.Current == nil || state.Current.Revision != fixture.manifest.ReleaseRevision ||
		state.Current.ManifestSHA256 != fixture.manifest.ReleaseManifestSHA256 || state.Candidate != nil {
		t.Fatalf("read-only admission changed release state: %#v", state)
	}
}

func TestAuthenticateCleanRestoreBundleAdmitsCopiedPreviousKeyring(t *testing.T) {
	fixture := newCleanRestoreAdmissionFixtureWithPreviousKey(t)
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
		fixture.releaseDirectory, cleanRestoreAdmissionConfig{publisher: fixture.publisher, decodeCipher: identity.NewCredentialCipherFromEncoded})
	if err != nil {
		t.Fatalf("admission error = %v", err)
	}
	defer cleanup()
	if len(backup.manifest.PreviousKeyIDs) != 1 || backup.manifest.PreviousKeyIDs[0] != "previous.key-1" {
		t.Fatalf("authenticated previous key IDs = %#v", backup.manifest.PreviousKeyIDs)
	}
}

func TestAuthenticateCleanRestoreBundleRejectsTamperingAndUnsafeInputs(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *cleanRestoreAdmissionFixture)
		want   error
	}{
		{
			name: "protocol one",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				resealCleanRestoreManifest(t, fixture, func(manifest *BackupManifest) { manifest.RestoreProtocol = 1 })
			},
			want: ErrBackupConflict,
		},
		{
			name: "manifest",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(fixture.bundlePath, backupManifestName), []byte(`{}`), backupPayloadMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "seal",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(fixture.bundlePath, backupSealName), []byte(`{}`), backupPayloadMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "setup trust mismatch",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				entry := cleanRestoreTestBackupEntry(t, fixture.manifest, BackupFileSetupAuthority)
				encoded, err := os.ReadFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)))
				if err != nil {
					t.Fatal(err)
				}
				document, err := setup.ParseInstallationDocument(encoded)
				if err != nil {
					t.Fatal(err)
				}
				document.ReleaseTrustKeyID = "other-trust"
				document, err = setup.SealInstallationDocument(document)
				if err != nil {
					t.Fatal(err)
				}
				replacement, err := setup.MarshalInstallationDocument(document)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)), replacement, backupPayloadMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "setup active key mismatch",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				entry := cleanRestoreTestBackupEntry(t, fixture.manifest, BackupFileSetupAuthority)
				encoded, err := os.ReadFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)))
				if err != nil {
					t.Fatal(err)
				}
				document, err := setup.ParseInstallationDocument(encoded)
				if err != nil {
					t.Fatal(err)
				}
				document.ActiveKeyID = "other-key"
				document, err = setup.SealInstallationDocument(document)
				if err != nil {
					t.Fatal(err)
				}
				replacement, err := setup.MarshalInstallationDocument(document)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)), replacement, backupPayloadMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "active key destination mismatch",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				resealCleanRestoreManifest(t, fixture, func(manifest *BackupManifest) {
					for index := range manifest.Files {
						if manifest.Files[index].Class == BackupFileCredentialKey && manifest.Files[index].KeyID == manifest.ActiveKeyID {
							manifest.Files[index].RestorePath = filepath.Join(filepath.Dir(manifest.Files[index].RestorePath), "wrong-active.key")
							return
						}
					}
					t.Fatal("missing active credential-key entry")
				})
			},
			want: ErrBackupConflict,
		},
		{
			name: "copied key",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				for _, entry := range fixture.manifest.Files {
					if entry.Class != BackupFileCredentialKey {
						continue
					}
					if err := os.WriteFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)), bytes.Repeat([]byte{0x42}, 32), backupPayloadMode); err != nil {
						t.Fatal(err)
					}
					return
				}
				t.Fatal("missing copied key")
			},
			want: ErrBackupConflict,
		},
		{
			name: "copied key manifest",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				entry := cleanRestoreTestBackupEntry(t, fixture.manifest, BackupFileKeyManifest)
				if err := os.WriteFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)), []byte(`{"version":1,"keys":[{}]}`), backupPayloadMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "release tree",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(fixture.releaseDirectory, releaseGallerydPath), []byte("tampered\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrBackupConflict,
		},
		{
			name: "receipt inside bundle",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				fixture.receiptPath = filepath.Join(fixture.bundlePath, "receipt.json")
			},
			want: ErrInvalidInput,
		},
		{
			name: "release source overlaps restored data root",
			mutate: func(t *testing.T, fixture *cleanRestoreAdmissionFixture) {
				t.Helper()
				fixture.releaseDirectory = fixture.plan.Authority.Installation.DataRoot
			},
			want: ErrBackupConflict,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreAdmissionFixture(t)
			test.mutate(t, &fixture)
			_, _, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
				fixture.releaseDirectory, cleanRestoreAdmissionConfig{publisher: fixture.publisher, decodeCipher: identity.NewCredentialCipherFromEncoded})
			if !errors.Is(err, test.want) {
				t.Fatalf("admission error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestAuthenticateCleanRestoreBundleRejectsReceiptBeforeReadingCandidateKeys(t *testing.T) {
	fixture := newCleanRestoreAdmissionFixture(t)
	receiptBytes, err := os.ReadFile(fixture.receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := ParseRecoveryReceipt(receiptBytes)
	if err != nil {
		t.Fatal(err)
	}
	receipt.ManifestSHA256 = strings.Repeat("0", sha256.Size*2)
	replacement, err := MarshalRecoveryReceipt(receipt)
	if err != nil || os.WriteFile(fixture.receiptPath, replacement, backupPayloadMode) != nil {
		t.Fatalf("write receipt: %v", err)
	}
	keyReads := 0
	_, _, err = authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreAdmissionConfig{publisher: fixture.publisher, decodeCipher: func(string, []byte) (*identity.CredentialCipher, error) {
			keyReads++
			return nil, errors.New("candidate key must remain unread")
		}})
	if !errors.Is(err, ErrBackupConflict) || keyReads != 0 {
		t.Fatalf("receipt-first result/error reads = %v/%d, want conflict/0", err, keyReads)
	}
}

func TestAuthenticateCleanRestoreBundleRejectsIntermediateKeySymlinkBeforeDecoding(t *testing.T) {
	fixture := newCleanRestoreAdmissionFixture(t)
	entry := cleanRestoreTestBackupEntry(t, fixture.manifest, BackupFileCredentialKey)
	relativeDirectory := filepath.Dir(entry.Path)
	keyDirectory := filepath.Join(fixture.bundlePath, filepath.FromSlash(relativeDirectory))
	externalDirectory := filepath.Join(filepath.Dir(fixture.bundlePath), "external-candidate-keys")
	if err := os.Mkdir(externalDirectory, backupDirectoryMode); err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(externalDirectory, filepath.Base(entry.Path)), encoded, backupPayloadMode); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(keyDirectory); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDirectory, keyDirectory); err != nil {
		t.Fatal(err)
	}
	decodeCalls := 0
	_, _, err = authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
		fixture.releaseDirectory, cleanRestoreAdmissionConfig{publisher: fixture.publisher,
			decodeCipher: func(string, []byte) (*identity.CredentialCipher, error) {
				decodeCalls++
				return nil, errors.New("escaped key must not be decoded")
			}})
	if !errors.Is(err, ErrBackupConflict) || decodeCalls != 0 {
		t.Fatalf("intermediate-symlink result/error decodes = %v/%d, want conflict/0", err, decodeCalls)
	}
}

func TestValidCleanRestoreReleaseRequiresExactStateSchemaContract(t *testing.T) {
	manifest := BackupManifest{ReleaseRevision: strings.Repeat("a", 40), ReleaseManifestSHA256: strings.Repeat("b", 64), SchemaVersion: 2}
	release := preparedPublishBundle{digest: manifest.ReleaseManifestSHA256, manifest: setup.ReleaseManifest{
		Revision: manifest.ReleaseRevision, SchemaMin: 1, SchemaMax: 3,
	}}
	state := setup.ReleaseState{Current: &setup.ReleaseRecord{SchemaMin: 1, SchemaMax: 3}}
	if !validCleanRestoreRelease(manifest, state, release) {
		t.Fatal("exact backed and signed schema contract was rejected")
	}
	state.Current.SchemaMax = 4
	if validCleanRestoreRelease(manifest, state, release) {
		t.Fatal("mismatched backed and signed schema contract was accepted")
	}
}

func newCleanRestoreAdmissionFixture(t *testing.T) cleanRestoreAdmissionFixture {
	return newCleanRestoreAdmissionFixtureWithKeyring(t, false)
}

func newCleanRestoreAdmissionFixtureWithPreviousKey(t *testing.T) cleanRestoreAdmissionFixture {
	return newCleanRestoreAdmissionFixtureWithKeyring(t, true)
}

func newCleanRestoreAdmissionFixtureWithKeyring(t *testing.T, includePreviousKey bool) cleanRestoreAdmissionFixture {
	t.Helper()
	plan, publisher, releaseDirectory, releaseManifest, _ := newReleasePublisherFixture(t)
	if err := os.Chmod(releaseDirectory, backupDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, releaseDirectory, testReleaseOperationID, publisher); err != nil {
		t.Fatal(err)
	}
	digest, err := setup.ReleaseManifestDigest(releaseManifest)
	if err != nil {
		t.Fatal(err)
	}
	current := &setup.ReleaseRecord{Revision: releaseManifest.Revision, ManifestSHA256: digest, SchemaMin: releaseManifest.SchemaMin,
		SchemaMax: releaseManifest.SchemaMax, AcceptedAt: time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: current})
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	prepareBackupFixtureFiles(t, plan, service)
	if includePreviousKey {
		previousPath := filepath.Join(filepath.Dir(plan.Authority.Installation.ActiveKeyFile), "previous.key")
		if err := writeExistingKeyMaterial(previousPath, bytes.Repeat([]byte{0x43}, 32), service); err != nil {
			t.Fatal(err)
		}
		previousManifest := []byte(`{"version":1,"keys":[{"key_id":"previous.key-1","file":"` + previousPath + `"}]}`)
		if err := writeExistingKeyMaterial(plan.Authority.Installation.PreviousKeyManifestFile, previousManifest, service); err != nil {
			t.Fatal(err)
		}
	}
	receiptDirectory := filepath.Join(publisher.anchor, "recovery-receipts")
	if err := os.Mkdir(receiptDirectory, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(receiptDirectory, "receipt.json")
	migration := sha256.Sum256([]byte("schema-1"))
	result, err := backupInstalledWithConfig(context.Background(), receiptPath, &backupArchiverFake{facts: BackupDatabaseFacts{
		InstallationID: testInstallationID, SchemaVersion: 1, MigrationDigest: hex.EncodeToString(migration[:]), CredentialGeneration: 1,
		ActiveKeyID: plan.Authority.Installation.ActiveKeyID,
		Extensions:  []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}},
	}}, backupLinuxConfig{
		publisher: publisher, lifecycle: recoveryLifecycleFake{events: &[]string{}, fail: make(map[string]error)},
		observeReadiness: func(context.Context, InitialPlan, string) error { return nil },
		now:              func() time.Time { return time.Date(2026, 8, 13, 9, 30, 0, 0, time.UTC) },
		newID:            func() (string, error) { return testBackupID, nil },
		loadKeyring:      identity.LoadCredentialKeyring, loadKeyReferences: identity.LoadCredentialKeyReferences,
		serviceIdentity: func() (userObservation, error) { return service, nil },
	})
	if err != nil || result.BackupID != testBackupID {
		t.Fatalf("fixture backup=%#v error=%v", result, err)
	}
	installedBundle := filepath.Join(plan.Authority.Installation.BackupRoot, "backup-"+testBackupID)
	externalRoot := filepath.Join(publisher.anchor, "recovery-input")
	if err := os.Mkdir(externalRoot, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(externalRoot, filepath.Base(installedBundle))
	if err := os.Rename(installedBundle, bundlePath); err != nil {
		t.Fatal(err)
	}
	releaseInputRoot := filepath.Join(publisher.anchor, "release-input")
	if err := os.Mkdir(releaseInputRoot, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	protectedReleaseDirectory := filepath.Join(releaseInputRoot, "release")
	if err := os.Rename(releaseDirectory, protectedReleaseDirectory); err != nil {
		t.Fatal(err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(bundlePath, backupManifestName))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ParseBackupManifest(manifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	return cleanRestoreAdmissionFixture{plan: plan, publisher: publisher, bundlePath: bundlePath, receiptPath: receiptPath,
		releaseDirectory: protectedReleaseDirectory, manifest: manifest}
}

func resealCleanRestoreManifest(t *testing.T, fixture *cleanRestoreAdmissionFixture, mutate func(*BackupManifest)) {
	t.Helper()
	encoded, err := os.ReadFile(filepath.Join(fixture.bundlePath, backupManifestName))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ParseBackupManifest(encoded)
	if err != nil {
		t.Fatal(err)
	}
	mutate(&manifest)
	encoded, err = MarshalBackupManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.LoadCredentialKeyring(fixture.plan.Authority.Installation.ActiveKeyFile, fixture.plan.Authority.Installation.ActiveKeyID,
		fixture.plan.Authority.Installation.PreviousKeyManifestFile)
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
	receipt, err := RecoveryReceiptForManifest(manifest, encoded)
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
	}{
		{path: filepath.Join(fixture.bundlePath, backupManifestName), data: encoded},
		{path: filepath.Join(fixture.bundlePath, backupSealName), data: sealBytes},
		{path: fixture.receiptPath, data: receiptBytes},
	} {
		if err := os.WriteFile(file.path, file.data, backupPayloadMode); err != nil {
			t.Fatal(err)
		}
	}
	fixture.manifest = manifest
}

func cleanRestoreTestBackupEntry(t *testing.T, manifest BackupManifest, class BackupFileClass) BackupFile {
	t.Helper()
	for _, entry := range manifest.Files {
		if entry.Class == class {
			return entry
		}
	}
	t.Fatalf("missing %s entry", class)
	return BackupFile{}
}
