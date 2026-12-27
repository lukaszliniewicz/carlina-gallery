package setupapply

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const (
	backupManifestVersion = 1
	// Protocol 2 binds backups to a release whose setup binary understands
	// historical candidate purpose and can resume the complete release/database/
	// managed-original restore after a crash. Protocol 1 authenticated the
	// backup shape but did not yet provide that historical convergence contract.
	backupRestoreProtocol  = 2
	backupSealVersion      = 1
	recoveryReceiptVersion = 1

	maximumBackupManifestBytes = 32 << 20
	maximumBackupFiles         = 1_000_000
	maximumBackupFileBytes     = int64(2 << 40)
	maximumBackupTotalBytes    = int64(8 << 40)
)

var (
	backupUUIDPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	backupKeyIDPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

	ErrBackupManifestInvalid  = errors.New("setup backup manifest is invalid")
	ErrBackupSealInvalid      = errors.New("setup backup authentication is invalid")
	ErrRecoveryReceiptInvalid = errors.New("setup backup recovery receipt is invalid")
)

// BackupFileClass is the closed restore treatment for one payload file.
type BackupFileClass string

const (
	BackupFileDatabase        BackupFileClass = "database"
	BackupFileSetupAuthority  BackupFileClass = "setup_authority"
	BackupFileReleaseState    BackupFileClass = "release_state"
	BackupFileLocalRoots      BackupFileClass = "local_roots"
	BackupFileLocalAIToken    BackupFileClass = "local_ai_token"
	BackupFileCredentialKey   BackupFileClass = "credential_key"
	BackupFileKeyManifest     BackupFileClass = "credential_key_manifest"
	BackupFileManagedOriginal BackupFileClass = "managed_original"
)

// BackupFile records one ordinary payload file. Path is bundle-relative;
// RestorePath is either the exact protected absolute destination or empty for
// the database archive. Manifest and seal documents are deliberately outside
// this payload inventory so the manifest is not self-referential.
type BackupFile struct {
	Path        string          `json:"path"`
	RestorePath string          `json:"restore_path"`
	Class       BackupFileClass `json:"class"`
	Mode        uint32          `json:"mode"`
	Length      int64           `json:"length"`
	SHA256      string          `json:"sha256"`
	KeyID       string          `json:"key_id,omitempty"`
}

type BackupExtension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// BackupManifest is the sole authenticated bundle description. It contains no
// plaintext credential material or database row identities.
type BackupManifest struct {
	Version               int               `json:"version"`
	BackupID              string            `json:"backup_id"`
	CreatedAt             time.Time         `json:"created_at"`
	InstallationID        string            `json:"installation_id"`
	SetupDigest           string            `json:"setup_digest"`
	ReleaseRevision       string            `json:"release_revision"`
	ReleaseManifestSHA256 string            `json:"release_manifest_sha256"`
	ReleaseTrustKeyID     string            `json:"release_trust_key_id"`
	RestoreProtocol       uint32            `json:"restore_protocol,omitempty"`
	DatabaseName          string            `json:"database_name"`
	DatabaseRole          string            `json:"database_role"`
	PostgreSQLMajor       uint32            `json:"postgresql_major"`
	SchemaVersion         uint32            `json:"schema_version"`
	MigrationDigest       string            `json:"migration_digest"`
	Extensions            []BackupExtension `json:"extensions"`
	CredentialGeneration  int64             `json:"credential_generation"`
	ActiveKeyID           string            `json:"active_key_id"`
	PreviousKeyIDs        []string          `json:"previous_key_ids"`
	DerivativesIncluded   bool              `json:"derivatives_included"`
	Files                 []BackupFile      `json:"files"`
}

// BackupSeal is the serialized active-key envelope authenticating the exact
// canonical manifest bytes.
type BackupSeal struct {
	Version    int    `json:"version"`
	KeyID      string `json:"key_id"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// RecoveryReceipt is deliberately small enough for an independent protected
// channel. It contains no key material and is invalid when stored inside the
// backup bundle it identifies.
type RecoveryReceipt struct {
	Version           int    `json:"version"`
	BackupID          string `json:"backup_id"`
	ManifestSHA256    string `json:"manifest_sha256"`
	InstallationID    string `json:"installation_id"`
	SetupDigest       string `json:"setup_digest"`
	ReleaseTrustKeyID string `json:"release_trust_key_id"`
}

func MarshalBackupManifest(value BackupManifest) ([]byte, error) {
	if !validBackupManifest(value) {
		return nil, ErrBackupManifestInvalid
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maximumBackupManifestBytes {
		return nil, ErrBackupManifestInvalid
	}
	return encoded, nil
}

func ParseBackupManifest(encoded []byte) (BackupManifest, error) {
	var value BackupManifest
	if !strictBackupJSON(encoded, &value, maximumBackupManifestBytes) || !validBackupManifest(value) {
		return BackupManifest{}, ErrBackupManifestInvalid
	}
	canonical, err := MarshalBackupManifest(value)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return BackupManifest{}, ErrBackupManifestInvalid
	}
	return value, nil
}

func SealBackupManifest(keyring *identity.CredentialKeyring, value BackupManifest) (BackupSeal, error) {
	if keyring == nil || keyring.ActiveKeyID() != value.ActiveKeyID {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	plaintext, err := MarshalBackupManifest(value)
	if err != nil {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	defer wipeBackupBytes(plaintext)
	purpose, err := credentialpurpose.BackupManifest(value.InstallationID, value.BackupID, value.CredentialGeneration, value.ActiveKeyID)
	if err != nil {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	envelope, err := keyring.Seal(purpose, plaintext)
	if err != nil {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	defer envelope.Wipe()
	return BackupSeal{Version: backupSealVersion, KeyID: envelope.KeyID,
		Nonce:      base64.RawURLEncoding.EncodeToString(envelope.Nonce),
		Ciphertext: base64.RawURLEncoding.EncodeToString(envelope.Ciphertext)}, nil
}

func MarshalBackupSeal(value BackupSeal) ([]byte, error) {
	if !validBackupSeal(value) {
		return nil, ErrBackupSealInvalid
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > 64<<10 {
		return nil, ErrBackupSealInvalid
	}
	return encoded, nil
}

func ParseBackupSeal(encoded []byte) (BackupSeal, error) {
	var value BackupSeal
	if !strictBackupJSON(encoded, &value, 64<<10) || !validBackupSeal(value) {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	canonical, err := MarshalBackupSeal(value)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return BackupSeal{}, ErrBackupSealInvalid
	}
	return value, nil
}

func OpenBackupManifest(keyring *identity.CredentialKeyring, manifestBytes, sealBytes []byte) (BackupManifest, error) {
	manifest, err := ParseBackupManifest(manifestBytes)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != manifest.ActiveKeyID {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	seal, err := ParseBackupSeal(sealBytes)
	if err != nil || seal.KeyID != manifest.ActiveKeyID {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	nonce, err := base64.RawURLEncoding.DecodeString(seal.Nonce)
	if err != nil {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	defer wipeBackupBytes(nonce)
	ciphertext, err := base64.RawURLEncoding.DecodeString(seal.Ciphertext)
	if err != nil {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	defer wipeBackupBytes(ciphertext)
	purpose, err := credentialpurpose.BackupManifest(manifest.InstallationID, manifest.BackupID, manifest.CredentialGeneration, manifest.ActiveKeyID)
	if err != nil {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	plaintext, err := keyring.Open(purpose, seal.KeyID, nonce, ciphertext)
	if err != nil {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	defer wipeBackupBytes(plaintext)
	if !bytes.Equal(plaintext, manifestBytes) {
		return BackupManifest{}, ErrBackupSealInvalid
	}
	return manifest, nil
}

func MarshalRecoveryReceipt(value RecoveryReceipt) ([]byte, error) {
	if !validRecoveryReceipt(value) {
		return nil, ErrRecoveryReceiptInvalid
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > 8<<10 {
		return nil, ErrRecoveryReceiptInvalid
	}
	return encoded, nil
}

func ParseRecoveryReceipt(encoded []byte) (RecoveryReceipt, error) {
	var value RecoveryReceipt
	if !strictBackupJSON(encoded, &value, 8<<10) || !validRecoveryReceipt(value) {
		return RecoveryReceipt{}, ErrRecoveryReceiptInvalid
	}
	canonical, err := MarshalRecoveryReceipt(value)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return RecoveryReceipt{}, ErrRecoveryReceiptInvalid
	}
	return value, nil
}

func RecoveryReceiptForManifest(value BackupManifest, manifestBytes []byte) (RecoveryReceipt, error) {
	canonical, err := MarshalBackupManifest(value)
	if err != nil || !bytes.Equal(canonical, manifestBytes) {
		return RecoveryReceipt{}, ErrRecoveryReceiptInvalid
	}
	digest := sha256.Sum256(manifestBytes)
	return RecoveryReceipt{Version: recoveryReceiptVersion, BackupID: value.BackupID,
		ManifestSHA256: hex.EncodeToString(digest[:]), InstallationID: value.InstallationID,
		SetupDigest: value.SetupDigest, ReleaseTrustKeyID: value.ReleaseTrustKeyID}, nil
}

func validBackupManifest(value BackupManifest) bool {
	if value.Version != backupManifestVersion || !backupUUIDPattern.MatchString(value.BackupID) || !backupUUIDPattern.MatchString(value.InstallationID) ||
		!validBackupTimestamp(value.CreatedAt) || !validBackupDigest(value.SetupDigest) || !validBackupRevision(value.ReleaseRevision) ||
		!validBackupDigest(value.ReleaseManifestSHA256) || !backupKeyIDPattern.MatchString(value.ReleaseTrustKeyID) ||
		value.DatabaseName != database.SetupTopologyApplicationDatabase || value.DatabaseRole != database.SetupTopologyApplicationRole || value.PostgreSQLMajor != database.SetupTopologyPostgreSQLMajor ||
		value.RestoreProtocol > backupRestoreProtocol || value.SchemaVersion == 0 || !validBackupDigest(value.MigrationDigest) || value.CredentialGeneration < 1 ||
		!backupKeyIDPattern.MatchString(value.ActiveKeyID) || value.DerivativesIncluded || value.Files == nil || len(value.Files) == 0 || len(value.Files) > maximumBackupFiles ||
		value.Extensions == nil || len(value.Extensions) != 2 || value.PreviousKeyIDs == nil || len(value.PreviousKeyIDs) > 4 {
		return false
	}
	for index, previous := range value.PreviousKeyIDs {
		if !backupKeyIDPattern.MatchString(previous) || previous == value.ActiveKeyID || (index > 0 && value.PreviousKeyIDs[index-1] >= previous) {
			return false
		}
	}
	if value.Extensions[0].Name != "postgis" || value.Extensions[0].Version == "" || value.Extensions[1].Name != "vector" || value.Extensions[1].Version == "" {
		return false
	}
	var total int64
	classes := map[BackupFileClass]int{}
	for index, file := range value.Files {
		if !validBackupFile(file) || (index > 0 && value.Files[index-1].Path >= file.Path) || file.Length > maximumBackupTotalBytes-total {
			return false
		}
		total += file.Length
		classes[file.Class]++
	}
	return total <= maximumBackupTotalBytes && classes[BackupFileDatabase] == 1 && classes[BackupFileSetupAuthority] == 1 &&
		classes[BackupFileReleaseState] == 1 && classes[BackupFileLocalRoots] == 1 && classes[BackupFileKeyManifest] == 1 &&
		classes[BackupFileCredentialKey] == len(value.PreviousKeyIDs)+1 && classes[BackupFileLocalAIToken] <= 1
}

func validBackupFile(value BackupFile) bool {
	if !validBackupRelativePath(value.Path) || value.Length < 0 || value.Length > maximumBackupFileBytes || !validBackupDigest(value.SHA256) || value.Mode > 0o777 {
		return false
	}
	switch value.Class {
	case BackupFileDatabase:
		return value.Path == "database.dump" && value.RestorePath == "" && value.KeyID == "" && value.Mode == 0o600
	case BackupFileSetupAuthority, BackupFileReleaseState, BackupFileLocalRoots, BackupFileKeyManifest, BackupFileManagedOriginal:
		return validBackupRestorePath(value.RestorePath) && value.KeyID == "" && value.Mode == 0o600
	case BackupFileLocalAIToken:
		return value.Path == "keys/openclip-api.key" && validBackupRestorePath(value.RestorePath) && value.KeyID == "" && value.Mode == 0o600 && value.Length >= 48 && value.Length <= 512
	case BackupFileCredentialKey:
		return validBackupRestorePath(value.RestorePath) && backupKeyIDPattern.MatchString(value.KeyID) && value.Mode == 0o600
	default:
		return false
	}
}

func validBackupSeal(value BackupSeal) bool {
	if value.Version != backupSealVersion || !backupKeyIDPattern.MatchString(value.KeyID) {
		return false
	}
	nonce, nonceErr := base64.RawURLEncoding.DecodeString(value.Nonce)
	ciphertext, ciphertextErr := base64.RawURLEncoding.DecodeString(value.Ciphertext)
	valid := nonceErr == nil && ciphertextErr == nil && len(nonce) == 12 && len(ciphertext) >= 17 && len(ciphertext) <= maximumBackupManifestBytes+32
	wipeBackupBytes(nonce)
	wipeBackupBytes(ciphertext)
	return valid
}

func validRecoveryReceipt(value RecoveryReceipt) bool {
	return value.Version == recoveryReceiptVersion && backupUUIDPattern.MatchString(value.BackupID) && validBackupDigest(value.ManifestSHA256) &&
		backupUUIDPattern.MatchString(value.InstallationID) && validBackupDigest(value.SetupDigest) && backupKeyIDPattern.MatchString(value.ReleaseTrustKeyID)
}

func validBackupRelativePath(value string) bool {
	return value != "" && len(value) <= 4096 && utf8.ValidString(value) && strings.TrimSpace(value) == value && !filepath.IsAbs(value) &&
		filepath.Clean(value) == value && value != "." && !strings.HasPrefix(value, "../") && !strings.ContainsRune(value, '\\')
}

func validBackupRestorePath(value string) bool {
	return value != "" && len(value) <= 4096 && utf8.ValidString(value) && strings.TrimSpace(value) == value && filepath.IsAbs(value) && filepath.Clean(value) == value
}

func validBackupDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func validBackupRevision(value string) bool {
	return len(value) == 40 && validBackupHex(value)
}

func validBackupHex(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded)*2 == len(value) && value == strings.ToLower(value)
}

func validBackupTimestamp(value time.Time) bool {
	return !value.IsZero() && value.Location() == time.UTC && value.Nanosecond()%1000 == 0
}

func strictBackupJSON(encoded []byte, target any, maximum int) bool {
	if len(encoded) == 0 || len(encoded) > maximum || !utf8.Valid(encoded) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return false
	}
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

func wipeBackupBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
