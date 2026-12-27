//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

// cleanRestoreAdmissionConfig keeps the read-only primitive testable without
// making authority, trust, key, or filesystem policy caller-selectable in the
// public API. Production fixes every value through the existing publisher
// contract.
type cleanRestoreAdmissionConfig struct {
	publisher    releasePublisherConfig
	decodeCipher func(string, []byte) (*identity.CredentialCipher, error)
}

// authenticatedCleanRestore is intentionally private. It retains the exact
// backed authority documents and verified release source only for a future
// clean-host coordinator; callers receive the redacted projection instead.
type authenticatedCleanRestore struct {
	manifest    BackupManifest
	root        int
	rootMountID uint64
	// rootPath is retained only for the private clean managed-originals
	// adapter. The descriptor above remains the authority for every read; this
	// lexical value solely proves the admitted source remains external to the
	// restored data root before the installed-host guards are bypassed.
	rootPath                 string
	plan                     InitialPlan
	authority                Input
	setupBytes               []byte
	localRootManifestBytes   []byte
	previousKeyManifestBytes []byte
	release                  preparedPublishBundle
}

func productionCleanRestoreAdmissionConfig() cleanRestoreAdmissionConfig {
	return cleanRestoreAdmissionConfig{
		publisher:    productionReleasePublisherConfig(),
		decodeCipher: identity.NewCredentialCipherFromEncoded,
	}
}

func authenticateCleanRestoreBundle(ctx context.Context, bundlePath, receiptPath, releaseDirectory string) (CleanRestoreAdmission, error) {
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, productionCleanRestoreAdmissionConfig())
	if err != nil {
		return CleanRestoreAdmission{}, err
	}
	defer cleanup()
	return cleanRestoreAdmissionProjection(backup.manifest)
}

func authenticateCleanRestoreBundleWithConfig(ctx context.Context, bundlePath, receiptPath, releaseDirectory string,
	config cleanRestoreAdmissionConfig,
) (authenticatedCleanRestore, func(), error) {
	emptyCleanup := func() {}
	if ctx == nil || ctx.Err() != nil || config.decodeCipher == nil || !validCleanRestorePublisher(config.publisher) {
		return authenticatedCleanRestore{}, emptyCleanup, ErrUnavailable
	}
	if config.publisher.requireRoot && (config.publisher.isRoot == nil || !config.publisher.isRoot()) {
		return authenticatedCleanRestore{}, emptyCleanup, ErrUnavailable
	}
	if !validCleanRestoreInputPaths(bundlePath, receiptPath, releaseDirectory) {
		return authenticatedCleanRestore{}, emptyCleanup, ErrInvalidInput
	}

	// Receipt-first is intentional. Do not open a candidate key file, or even
	// a candidate key-manifest file, until this independently transported
	// receipt has authenticated the manifest digest below.
	receiptBytes, _, err := readPublishProtectedFile(receiptPath, privateDirectoryMode, config.publisher)
	if err != nil {
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	defer wipeBackupBytes(receiptBytes)
	receipt, err := ParseRecoveryReceipt(receiptBytes)
	if err != nil {
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}

	root, err := openCleanRestoreDirectory(bundlePath, config.publisher)
	if err != nil {
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	closeRoot := func() { _ = unix.Close(root.fd) }
	if filepath.Base(bundlePath) != "backup-"+receipt.BackupID {
		closeRoot()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	manifestBytes, err := readBackupSmallFile(ctx, root, backupManifestName, maximumBackupManifestBytes, config.publisher.root)
	if err != nil {
		closeRoot()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	manifest, err := ParseBackupManifest(manifestBytes)
	if err != nil || !cleanRestoreReceiptMatchesManifest(receipt, manifest, manifestBytes) || manifest.RestoreProtocol != backupRestoreProtocol {
		wipeBackupBytes(manifestBytes)
		closeRoot()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}

	cleanup := func() {
		wipeBackupBytes(manifestBytes)
		closeRoot()
	}

	setupEntry, stateEntry, rootsEntry, keyManifestEntry, ok := cleanRestoreAuthorityEntries(manifest)
	if !ok {
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	setupBytes, err := readBackupSmallFile(ctx, root, setupEntry.Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	// The parser proves that this is the one canonical persisted encoding. Keep
	// these authenticated bytes—not a reconstructed document—until the later
	// lock-held bootstrap can no-clobber publish the exact backed authority.
	// If this admission fails, the small deferred wipe below owns them.
	retainAuthorityBytes := false
	var retainedSetupBytes, retainedLocalRootManifestBytes, retainedPreviousKeyManifestBytes []byte
	defer func() {
		if !retainAuthorityBytes {
			wipeBackupBytes(retainedSetupBytes)
			wipeBackupBytes(retainedLocalRootManifestBytes)
			wipeBackupBytes(retainedPreviousKeyManifestBytes)
		}
	}()
	document, parseErr := setup.ParseInstallationDocument(setupBytes)
	if parseErr != nil || !validCleanRestoreDocument(manifest, document, setupEntry, config.publisher) ||
		!validCleanRestoreSourcesAgainstDocument(bundlePath, receiptPath, releaseDirectory, document, config.publisher) {
		wipeBackupBytes(setupBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	retainedSetupBytes = setupBytes

	stateBytes, err := readBackupSmallFile(ctx, root, stateEntry.Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	state, parseErr := setup.ParseReleaseState(stateBytes)
	if parseErr != nil || !validCleanRestoreReleaseState(manifest, state) {
		wipeBackupBytes(stateBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}

	rootsBytes, err := readBackupSmallFile(ctx, root, rootsEntry.Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		wipeBackupBytes(stateBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	localRoots, parseErr := setup.ParseLocalRootManifestDocument(rootsBytes)
	if parseErr != nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	retainedLocalRootManifestBytes = rootsBytes

	// This genesis-shaped plan exists only to reuse the pure signed-release
	// runtime contract. The exact backed state and local-root documents remain
	// separately retained for the eventual recovery coordinator.
	plan, err := updatePlanFromInstalledDocument(document)
	if err != nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}

	keyManifestBytes, err := readBackupSmallFile(ctx, root, keyManifestEntry.Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	keyReferences, keyManifestOK := parseCleanRestoreKeyManifest(keyManifestBytes, document.ActiveKeyID)
	if !keyManifestOK || !validCleanRestoreKeyManifestReferences(keyReferences, manifest, document) {
		wipeBackupBytes(keyManifestBytes)
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	retainedPreviousKeyManifestBytes = keyManifestBytes

	// Candidate key reads begin only after the receipt/manifest binding above.
	keyring, err := loadCleanRestoreKeyring(ctx, root, manifest, config.publisher.root, config.decodeCipher)
	restoredKeyFiles, restoredKeysOK := cleanRestoreKeyDestinationReferences(manifest)
	if err != nil || !restoredKeysOK || !validInstalledBackupAuthority(manifest, document, keyring, restoredKeyFiles) ||
		keyring == nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	sealBytes, err := readBackupSmallFile(ctx, root, backupSealName, 64<<10, config.publisher.root)
	if err != nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	opened, openErr := OpenBackupManifest(keyring, manifestBytes, sealBytes)
	if openErr != nil || opened.BackupID != manifest.BackupID ||
		verifyInstalledBackupInventory(ctx, root, manifest, manifestBytes, sealBytes, config.publisher.root) != nil ||
		!validInstalledBackupDestinations(manifest, document, config.publisher.installation, restoredKeyFiles) {
		wipeBackupBytes(sealBytes)
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}
	wipeBackupBytes(sealBytes)

	if err := assertCleanRestoreProtectedDirectory(releaseDirectory, config.publisher); err != nil {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, err
	}
	release, err := preparePublishSignedRelease(ctx, plan, releaseDirectory, config.publisher)
	if err != nil || !validCleanRestoreRelease(manifest, state, release) {
		if err == nil {
			release.close()
		}
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(rootsBytes)
		cleanup()
		return authenticatedCleanRestore{}, emptyCleanup, ErrBackupConflict
	}

	authority := Input{Installation: document, ReleaseState: state, LocalRootManifest: localRoots}
	finalCleanup := func() {
		wipeBackupBytes(stateBytes)
		wipeBackupBytes(retainedSetupBytes)
		wipeBackupBytes(retainedLocalRootManifestBytes)
		wipeBackupBytes(retainedPreviousKeyManifestBytes)
		wipeBackupBytes(release.manifestBytes)
		wipeBackupBytes(release.signature)
		release.close()
		cleanup()
	}
	retainAuthorityBytes = true
	return authenticatedCleanRestore{manifest: manifest, root: root.fd, rootMountID: root.mountID, rootPath: bundlePath, plan: plan, authority: authority,
		setupBytes: retainedSetupBytes, localRootManifestBytes: retainedLocalRootManifestBytes,
		previousKeyManifestBytes: retainedPreviousKeyManifestBytes, release: release}, finalCleanup, nil
}

func cleanRestoreAdmissionProjection(manifest BackupManifest) (CleanRestoreAdmission, error) {
	var total int64
	for _, entry := range manifest.Files {
		if entry.Length > maximumBackupTotalBytes-total {
			return CleanRestoreAdmission{}, ErrBackupConflict
		}
		total += entry.Length
	}
	return CleanRestoreAdmission{BackupID: manifest.BackupID, SchemaVersion: manifest.SchemaVersion, FileCount: len(manifest.Files), TotalBytes: total}, nil
}

func validCleanRestorePublisher(config releasePublisherConfig) bool {
	return config.anchor != "" && config.installation != "" && config.lockPath != "" && config.isRoot != nil &&
		config.now != nil && config.acquireLock != nil && config.syncFile != nil && config.syncDirectory != nil &&
		config.mkdirDirectory != nil && config.renameNoReplace != nil && config.renameReplace != nil && config.stagingName != nil &&
		config.verifyTree != nil && len(config.trustKeys) != 0
}

func validCleanRestoreInputPaths(bundlePath, receiptPath, releaseDirectory string) bool {
	paths := []string{bundlePath, receiptPath, releaseDirectory}
	for _, value := range paths {
		if value == "" || len(value) > 4096 || strings.TrimSpace(value) != value || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
			return false
		}
	}
	for first := range paths {
		for second := first + 1; second < len(paths); second++ {
			if lexicalPublishOverlap(paths[first], paths[second]) {
				return false
			}
		}
	}
	return true
}

func cleanRestoreReceiptMatchesManifest(receipt RecoveryReceipt, manifest BackupManifest, manifestBytes []byte) bool {
	digest := sha256.Sum256(manifestBytes)
	return manifest.BackupID == receipt.BackupID && manifest.SetupDigest == receipt.SetupDigest &&
		manifest.InstallationID == receipt.InstallationID && manifest.ReleaseTrustKeyID == receipt.ReleaseTrustKeyID &&
		hex.EncodeToString(digest[:]) == receipt.ManifestSHA256
}

func openCleanRestoreDirectory(target string, publisher releasePublisherConfig) (publishSourceRoot, error) {
	parent, name, err := openParent(target, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false,
		parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return publishSourceRoot{}, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return publishSourceRoot{}, ErrBackupConflict
	}
	var stat unix.Stat_t
	identityValue, identityErr := publishIdentityForFD(fd)
	if identityErr != nil || unix.Fstat(fd, &stat) != nil || identityValue.kind != unix.S_IFDIR || !identityValue.mountKnown ||
		int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid || uint32(stat.Mode&0o7777) != backupDirectoryMode {
		_ = unix.Close(fd)
		return publishSourceRoot{}, ErrBackupConflict
	}
	return publishSourceRoot{fd: fd, mountID: identityValue.mountID}, nil
}

func assertCleanRestoreProtectedDirectory(target string, publisher releasePublisherConfig) error {
	directory, err := openCleanRestoreDirectory(target, publisher)
	if err != nil {
		return err
	}
	return unix.Close(directory.fd)
}

func cleanRestoreAuthorityEntries(manifest BackupManifest) (BackupFile, BackupFile, BackupFile, BackupFile, bool) {
	entries := make(map[BackupFileClass]BackupFile, 4)
	for _, entry := range manifest.Files {
		switch entry.Class {
		case BackupFileSetupAuthority, BackupFileReleaseState, BackupFileLocalRoots, BackupFileKeyManifest:
			if _, exists := entries[entry.Class]; exists {
				return BackupFile{}, BackupFile{}, BackupFile{}, BackupFile{}, false
			}
			entries[entry.Class] = entry
		}
	}
	setupEntry, setupOK := entries[BackupFileSetupAuthority]
	stateEntry, stateOK := entries[BackupFileReleaseState]
	rootsEntry, rootsOK := entries[BackupFileLocalRoots]
	keyManifestEntry, keysOK := entries[BackupFileKeyManifest]
	return setupEntry, stateEntry, rootsEntry, keyManifestEntry, setupOK && stateOK && rootsOK && keysOK
}

func validCleanRestoreDocument(manifest BackupManifest, document setup.InstallationDocument, setupEntry BackupFile,
	publisher releasePublisherConfig,
) bool {
	return document.Digest == manifest.SetupDigest && document.ReleaseTrustKeyID == manifest.ReleaseTrustKeyID &&
		document.PostgreSQLDatabase == manifest.DatabaseName && document.PostgreSQLRole == manifest.DatabaseRole &&
		setupEntry.RestorePath == publisher.installation
}

func validCleanRestoreReleaseState(manifest BackupManifest, state setup.ReleaseState) bool {
	return state.Generation > 0 && state.Current != nil && state.Candidate == nil &&
		state.Current.Revision == manifest.ReleaseRevision && state.Current.ManifestSHA256 == manifest.ReleaseManifestSHA256 &&
		state.Current.SchemaMin <= manifest.SchemaVersion && state.Current.SchemaMax >= manifest.SchemaVersion
}

func validCleanRestoreSourcesAgainstDocument(bundlePath, receiptPath, releaseDirectory string, document setup.InstallationDocument,
	publisher releasePublisherConfig,
) bool {
	protected := []string{
		publisher.installation, publisher.lockPath, installationAuthorityPath, setupLockPath,
		document.ReleaseRoot, document.ReleaseStateFile, document.CurrentReleaseLink,
		document.DataRoot, document.ManagedOriginalsRoot, document.DerivativesRoot, document.StagingRoot,
		document.QuarantineRoot, document.BackupRoot, document.LocalRootManifestFile, document.ActiveKeyFile,
		document.PreviousKeyManifestFile, document.EnvironmentFile, document.UnitDirectory, document.MediaStackRoot,
		document.RecoveryDirectory,
	}
	for _, source := range []string{bundlePath, receiptPath, releaseDirectory} {
		for _, target := range protected {
			if target == "" || lexicalPublishOverlap(source, target) {
				return false
			}
		}
	}
	return true
}

type cleanRestoreKeyReference struct {
	keyID string
	file  string
}

func parseCleanRestoreKeyManifest(encoded []byte, activeKeyID string) ([]cleanRestoreKeyReference, bool) {
	if len(encoded) == 0 || int64(len(encoded)) > maximumBackupSmallFile {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	seenFields := map[string]bool{}
	version, versionSet := 0, false
	entries := []cleanRestoreKeyReference(nil)
	entriesSet := false
	for decoder.More() {
		token, tokenErr := decoder.Token()
		field, valid := token.(string)
		if tokenErr != nil || !valid || seenFields[field] {
			return nil, false
		}
		seenFields[field] = true
		switch field {
		case "version":
			if decoder.Decode(&version) != nil {
				return nil, false
			}
			versionSet = true
		case "keys":
			parsed, valid := decodeCleanRestoreKeyEntries(decoder, activeKeyID)
			if !valid {
				return nil, false
			}
			entries = parsed
			entriesSet = true
		default:
			return nil, false
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || !versionSet || !entriesSet || version != 1 {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	seenIDs := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !backupKeyIDPattern.MatchString(entry.keyID) || seenIDs[entry.keyID] {
			return nil, false
		}
		seenIDs[entry.keyID] = true
	}
	return entries, true
}

func decodeCleanRestoreKeyEntries(decoder *json.Decoder, activeKeyID string) ([]cleanRestoreKeyReference, bool) {
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, false
	}
	entries := make([]cleanRestoreKeyReference, 0, 4)
	for decoder.More() {
		if len(entries) == 4 {
			return nil, false
		}
		entry, valid := decodeCleanRestoreKeyEntry(decoder, activeKeyID)
		if !valid {
			return nil, false
		}
		entries = append(entries, entry)
	}
	end, err := decoder.Token()
	return entries, err == nil && end == json.Delim(']')
}

func decodeCleanRestoreKeyEntry(decoder *json.Decoder, activeKeyID string) (cleanRestoreKeyReference, bool) {
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return cleanRestoreKeyReference{}, false
	}
	entry := cleanRestoreKeyReference{}
	seen := map[string]bool{}
	for decoder.More() {
		token, tokenErr := decoder.Token()
		field, valid := token.(string)
		if tokenErr != nil || !valid || seen[field] {
			return cleanRestoreKeyReference{}, false
		}
		seen[field] = true
		switch field {
		case "key_id":
			if decoder.Decode(&entry.keyID) != nil {
				return cleanRestoreKeyReference{}, false
			}
		case "file":
			if decoder.Decode(&entry.file) != nil {
				return cleanRestoreKeyReference{}, false
			}
		default:
			return cleanRestoreKeyReference{}, false
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || len(seen) != 2 || !seen["key_id"] || !seen["file"] ||
		!backupKeyIDPattern.MatchString(entry.keyID) || entry.keyID == activeKeyID || entry.file == "" ||
		!filepath.IsAbs(entry.file) || filepath.Clean(entry.file) != entry.file || strings.TrimSpace(entry.file) != entry.file {
		return cleanRestoreKeyReference{}, false
	}
	return entry, true
}

func validCleanRestoreKeyManifestReferences(references []cleanRestoreKeyReference, manifest BackupManifest,
	document setup.InstallationDocument,
) bool {
	if len(references) != len(manifest.PreviousKeyIDs) {
		return false
	}
	files := make(map[string]string, len(manifest.PreviousKeyIDs))
	for _, entry := range manifest.Files {
		if entry.Class == BackupFileCredentialKey {
			files[entry.KeyID] = entry.RestorePath
		}
	}
	seen := make(map[string]string, len(references))
	for _, reference := range references {
		if _, exists := seen[reference.keyID]; exists {
			return false
		}
		seen[reference.keyID] = reference.file
	}
	for _, keyID := range manifest.PreviousKeyIDs {
		if seen[keyID] != files[keyID] || seen[keyID] == document.ActiveKeyFile {
			return false
		}
	}
	return files[manifest.ActiveKeyID] == document.ActiveKeyFile
}

func cleanRestoreKeyDestinationReferences(manifest BackupManifest) ([]identity.CredentialKeyReference, bool) {
	references := make([]identity.CredentialKeyReference, 0, len(manifest.PreviousKeyIDs)+1)
	seen := make(map[string]bool, len(manifest.PreviousKeyIDs)+1)
	seenPaths := make(map[string]bool, len(manifest.PreviousKeyIDs)+1)
	for _, entry := range manifest.Files {
		if entry.Class != BackupFileCredentialKey {
			continue
		}
		if seen[entry.KeyID] || seenPaths[entry.RestorePath] {
			return nil, false
		}
		seen[entry.KeyID] = true
		seenPaths[entry.RestorePath] = true
		references = append(references, identity.CredentialKeyReference{KeyID: entry.KeyID, File: entry.RestorePath})
	}
	if len(references) != len(manifest.PreviousKeyIDs)+1 || !seen[manifest.ActiveKeyID] {
		return nil, false
	}
	return references, true
}

func loadCleanRestoreKeyring(ctx context.Context, root publishSourceRoot, manifest BackupManifest, expected owner,
	decodeCipher func(string, []byte) (*identity.CredentialCipher, error),
) (*identity.CredentialKeyring, error) {
	if decodeCipher == nil {
		return nil, ErrUnavailable
	}
	entries := make(map[string]BackupFile, len(manifest.PreviousKeyIDs)+1)
	for _, entry := range manifest.Files {
		if entry.Class != BackupFileCredentialKey || entries[entry.KeyID].Path != "" {
			continue
		}
		entries[entry.KeyID] = entry
	}
	activeEntry, activeOK := entries[manifest.ActiveKeyID]
	if !activeOK || len(entries) != len(manifest.PreviousKeyIDs)+1 {
		return nil, ErrBackupConflict
	}
	load := func(entry BackupFile) (*identity.CredentialCipher, error) {
		if entry.Path == "" {
			return nil, ErrBackupConflict
		}
		encoded, err := readBackupSmallFile(ctx, root, entry.Path, 4096, expected)
		if err != nil {
			return nil, err
		}
		defer wipeBackupBytes(encoded)
		digest := sha256.Sum256(encoded)
		if int64(len(encoded)) != entry.Length || hex.EncodeToString(digest[:]) != entry.SHA256 {
			return nil, ErrBackupConflict
		}
		cipher, err := decodeCipher(entry.KeyID, encoded)
		if err != nil || cipher == nil {
			return nil, ErrBackupConflict
		}
		return cipher, nil
	}
	active, err := load(activeEntry)
	if err != nil {
		return nil, err
	}
	previous := make([]*identity.CredentialCipher, 0, len(manifest.PreviousKeyIDs))
	for _, keyID := range manifest.PreviousKeyIDs {
		cipher, loadErr := load(entries[keyID])
		if loadErr != nil {
			return nil, loadErr
		}
		previous = append(previous, cipher)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous...)
	if err != nil {
		return nil, ErrBackupConflict
	}
	return keyring, nil
}

func validCleanRestoreRelease(manifest BackupManifest, state setup.ReleaseState, release preparedPublishBundle) bool {
	return state.Current != nil && release.digest == manifest.ReleaseManifestSHA256 &&
		release.manifest.Revision == manifest.ReleaseRevision &&
		state.Current.SchemaMin == release.manifest.SchemaMin && state.Current.SchemaMax == release.manifest.SchemaMax &&
		release.manifest.SchemaMin <= manifest.SchemaVersion && release.manifest.SchemaMax >= manifest.SchemaVersion
}
