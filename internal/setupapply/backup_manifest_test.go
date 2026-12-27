package setupapply

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestBackupManifestSealReceiptRoundTrip(t *testing.T) {
	manifest := testBackupManifest()
	manifestBytes, err := MarshalBackupManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	active, err := identity.NewCredentialCipher(manifest.ActiveKeyID, bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := identity.NewCredentialCipher(manifest.PreviousKeyIDs[0], bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous)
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
	opened, err := OpenBackupManifest(keyring, manifestBytes, sealBytes)
	if err != nil || opened.BackupID != manifest.BackupID || opened.RestoreProtocol != backupRestoreProtocol {
		t.Fatalf("OpenBackupManifest() = %#v, %v", opened, err)
	}
	legacy := manifest
	legacy.RestoreProtocol = 0
	legacyBytes, err := MarshalBackupManifest(legacy)
	if err != nil || bytes.Contains(legacyBytes, []byte("restore_protocol")) {
		t.Fatalf("legacy manifest = %q, %v", legacyBytes, err)
	}
	parsedLegacy, err := ParseBackupManifest(legacyBytes)
	if err != nil || parsedLegacy.RestoreProtocol != 0 {
		t.Fatalf("ParseBackupManifest(legacy) = %#v, %v", parsedLegacy, err)
	}
	protocolOne := manifest
	protocolOne.RestoreProtocol = 1
	protocolOneBytes, err := MarshalBackupManifest(protocolOne)
	if err != nil {
		t.Fatal(err)
	}
	parsedProtocolOne, err := ParseBackupManifest(protocolOneBytes)
	if err != nil || parsedProtocolOne.RestoreProtocol != 1 {
		t.Fatalf("ParseBackupManifest(protocol 1) = %#v, %v", parsedProtocolOne, err)
	}
	receipt, err := RecoveryReceiptForManifest(manifest, manifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	receiptBytes, err := MarshalRecoveryReceipt(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRecoveryReceipt(receiptBytes); err != nil {
		t.Fatal(err)
	}

	tampered := append([]byte(nil), manifestBytes...)
	tampered[len(tampered)-2] ^= 1
	if _, err := OpenBackupManifest(keyring, tampered, sealBytes); !errors.Is(err, ErrBackupSealInvalid) {
		t.Fatalf("tampered OpenBackupManifest() error = %v", err)
	}
}

func TestBackupDocumentsRejectNonCanonicalAndUnsafeValues(t *testing.T) {
	manifest := testBackupManifest()
	manifestBytes, err := MarshalBackupManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for name, document := range map[string][]byte{
		"trailing": append(append([]byte(nil), manifestBytes...), '\n'),
		"unknown":  []byte(`{"version":1,"unknown":true}`),
	} {
		if _, err := ParseBackupManifest(document); !errors.Is(err, ErrBackupManifestInvalid) {
			t.Fatalf("ParseBackupManifest(%s) error = %v", name, err)
		}
	}
	for name, mutate := range map[string]func(*BackupManifest){
		"database":      func(value *BackupManifest) { value.DatabaseName = "other" },
		"derivatives":   func(value *BackupManifest) { value.DerivativesIncluded = true },
		"unsafe path":   func(value *BackupManifest) { value.Files[0].Path = "../database.dump" },
		"unsorted":      func(value *BackupManifest) { value.Files[0], value.Files[1] = value.Files[1], value.Files[0] },
		"duplicate key": func(value *BackupManifest) { value.PreviousKeyIDs[0] = value.ActiveKeyID },
		"protocol":      func(value *BackupManifest) { value.RestoreProtocol = backupRestoreProtocol + 1 },
	} {
		candidate := testBackupManifest()
		mutate(&candidate)
		if _, err := MarshalBackupManifest(candidate); !errors.Is(err, ErrBackupManifestInvalid) {
			t.Fatalf("MarshalBackupManifest(%s) error = %v", name, err)
		}
	}
}

func testBackupManifest() BackupManifest {
	digest := hex.EncodeToString(sha256.New().Sum(nil))
	files := []BackupFile{
		{Path: "authority/local-roots.json", RestorePath: "/etc/carlina-gallery/local-roots.json", Class: BackupFileLocalRoots, Mode: 0o600, Length: 2, SHA256: digest},
		{Path: "authority/release-state.json", RestorePath: "/var/lib/carlina-gallery/setup/release-state.json", Class: BackupFileReleaseState, Mode: 0o600, Length: 2, SHA256: digest},
		{Path: "authority/setup.json", RestorePath: "/etc/carlina-gallery/setup.json", Class: BackupFileSetupAuthority, Mode: 0o600, Length: 2, SHA256: digest},
		{Path: "database.dump", Class: BackupFileDatabase, Mode: 0o600, Length: 1, SHA256: digest},
		{Path: "keys/active.key", RestorePath: "/etc/carlina-gallery/credential.key", Class: BackupFileCredentialKey, Mode: 0o600, Length: 32, SHA256: digest, KeyID: "credential-2026"},
		{Path: "keys/previous-key-1.key", RestorePath: "/etc/carlina-gallery/credential-old.key", Class: BackupFileCredentialKey, Mode: 0o600, Length: 32, SHA256: digest, KeyID: "credential-2025"},
		{Path: "keys/previous-keys.json", RestorePath: "/etc/carlina-gallery/credential-previous-keys.json", Class: BackupFileKeyManifest, Mode: 0o600, Length: 2, SHA256: digest},
	}
	return BackupManifest{Version: backupManifestVersion, BackupID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		CreatedAt: time.Date(2026, 8, 13, 3, 0, 0, 0, time.UTC), InstallationID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		SetupDigest: digest, ReleaseRevision: "0123456789abcdef0123456789abcdef01234567", ReleaseManifestSHA256: digest,
		ReleaseTrustKeyID: "release-dev-2026-08-27", RestoreProtocol: backupRestoreProtocol,
		DatabaseName: database.SetupTopologyApplicationDatabase, DatabaseRole: database.SetupTopologyApplicationRole,
		PostgreSQLMajor: database.SetupTopologyPostgreSQLMajor, SchemaVersion: 16, MigrationDigest: digest,
		Extensions:           []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}},
		CredentialGeneration: 2, ActiveKeyID: "credential-2026", PreviousKeyIDs: []string{"credential-2025"},
		DerivativesIncluded: false, Files: files}
}
