//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type backupInspectionConfig struct {
	publisher       releasePublisherConfig
	loadKeyring     func(string, string, string) (*identity.CredentialKeyring, error)
	loadReferences  func(string, string, string) ([]identity.CredentialKeyReference, error)
	serviceIdentity func() (userObservation, error)
}

type authenticatedBackup struct {
	manifest      BackupManifest
	manifestBytes []byte
	root          int
	rootPath      string
	plan          InitialPlan
	release       *setup.ReleaseRecord
	liveState     setup.ReleaseState
	service       userObservation
	// authenticateInstalledBackup retains this one publisher flock until its
	// cleanup callback runs.  Installed restore reuses it for every mutation;
	// taking a second fd-lock here would self-deadlock on the same flock.
	lock *os.File
}

func productionBackupInspectionConfig() backupInspectionConfig {
	return backupInspectionConfig{
		publisher: productionReleasePublisherConfig(), loadKeyring: identity.LoadCredentialKeyring,
		loadReferences: identity.LoadCredentialKeyReferences,
		serviceIdentity: func() (userObservation, error) {
			return requireExistingServiceIdentity(productionKeyMaterialConfig())
		},
	}
}

func inspectInstalledBackup(ctx context.Context, bundlePath, receiptPath string) (BackupInspection, error) {
	return inspectInstalledBackupWithConfig(ctx, bundlePath, receiptPath, productionBackupInspectionConfig())
}

func inspectInstalledBackupWithConfig(ctx context.Context, bundlePath, receiptPath string, config backupInspectionConfig) (BackupInspection, error) {
	backup, cleanup, err := authenticateInstalledBackup(ctx, bundlePath, receiptPath, config)
	if err != nil {
		return BackupInspection{}, err
	}
	defer cleanup()
	var total int64
	for _, entry := range backup.manifest.Files {
		if entry.Length > maximumBackupTotalBytes-total {
			return BackupInspection{}, ErrBackupConflict
		}
		total += entry.Length
	}
	return BackupInspection{BackupID: backup.manifest.BackupID, SchemaVersion: backup.manifest.SchemaVersion,
		FileCount: len(backup.manifest.Files), TotalBytes: total}, nil
}

func authenticateInstalledBackup(ctx context.Context, bundlePath, receiptPath string, config backupInspectionConfig) (authenticatedBackup, func(), error) {
	emptyCleanup := func() {}
	if ctx == nil || ctx.Err() != nil || config.publisher.acquireLock == nil || config.loadKeyring == nil || config.loadReferences == nil || config.serviceIdentity == nil {
		return authenticatedBackup{}, emptyCleanup, ErrUnavailable
	}
	if config.publisher.requireRoot && (config.publisher.isRoot == nil || !config.publisher.isRoot()) {
		return authenticatedBackup{}, emptyCleanup, ErrUnavailable
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return authenticatedBackup{}, emptyCleanup, ErrLockUnavailable
	}
	cleanup := func() { _ = lock.Close() }
	plan, liveState, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, normalizeInitialApplyError(err)
	}
	document := plan.Authority.Installation
	if !validInstalledBackupPaths(bundlePath, receiptPath, document) {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, ErrInvalidInput
	}
	receiptBytes, _, err := readPublishProtectedFile(receiptPath, privateDirectoryMode, config.publisher)
	if err != nil {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	receipt, err := ParseRecoveryReceipt(receiptBytes)
	if err != nil {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	service, err := config.serviceIdentity()
	if err != nil || !service.Exists {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	root, rootPath, err := openInstalledBackupBundle(document, service, bundlePath, receipt.BackupID, config.publisher)
	if err != nil {
		cleanup()
		return authenticatedBackup{}, emptyCleanup, err
	}
	closeAll := func() {
		_ = unix.Close(root.fd)
		cleanup()
	}
	manifestBytes, err := readBackupSmallFile(ctx, root, backupManifestName, maximumBackupManifestBytes, config.publisher.root)
	if err != nil {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, err
	}
	manifest, err := ParseBackupManifest(manifestBytes)
	if err != nil || manifest.BackupID != receipt.BackupID || manifest.SetupDigest != receipt.SetupDigest ||
		manifest.InstallationID != receipt.InstallationID || manifest.ReleaseTrustKeyID != receipt.ReleaseTrustKeyID {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	digest := sha256.Sum256(manifestBytes)
	if hex.EncodeToString(digest[:]) != receipt.ManifestSHA256 {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	// The independent receipt has authenticated the manifest digest. Candidate
	// key material is not opened before this point.
	keyring, err := config.loadKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	references, err := config.loadReferences(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil || !validInstalledBackupAuthority(manifest, document, keyring, references) {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	sealBytes, err := readBackupSmallFile(ctx, root, backupSealName, 64<<10, config.publisher.root)
	if err != nil {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, err
	}
	opened, err := OpenBackupManifest(keyring, manifestBytes, sealBytes)
	if err != nil || opened.BackupID != manifest.BackupID {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	if err := verifyInstalledBackupInventory(ctx, root, manifest, manifestBytes, sealBytes, config.publisher.root); err != nil ||
		!validInstalledBackupDestinations(manifest, document, config.publisher.installation, references) ||
		verifyCopiedBackupKeys(keyring, rootPath, manifest.Files) != nil {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	release, err := verifyInstalledBackupDocuments(ctx, root, manifest, plan, references, config)
	if err != nil {
		closeAll()
		return authenticatedBackup{}, emptyCleanup, ErrBackupConflict
	}
	return authenticatedBackup{manifest: manifest, manifestBytes: manifestBytes, root: root.fd, rootPath: rootPath, plan: plan, release: release,
			liveState: liveState, service: service, lock: lock}, func() {
			wipeBackupBytes(manifestBytes)
			closeAll()
		}, nil
}

func validInstalledBackupPaths(bundlePath, receiptPath string, document setup.InstallationDocument) bool {
	if bundlePath == "" || !filepath.IsAbs(bundlePath) || filepath.Clean(bundlePath) != bundlePath || filepath.Dir(bundlePath) != document.BackupRoot ||
		!strings.HasPrefix(filepath.Base(bundlePath), "backup-") || !backupUUIDPattern.MatchString(strings.TrimPrefix(filepath.Base(bundlePath), "backup-")) {
		return false
	}
	return validBackupReceiptPath(receiptPath, document)
}

func openInstalledBackupBundle(document setup.InstallationDocument, service userObservation, bundlePath, backupID string, publisher releasePublisherConfig) (publishSourceRoot, string, error) {
	if filepath.Base(bundlePath) != "backup-"+backupID {
		return publishSourceRoot{}, "", ErrBackupConflict
	}
	backupRoot, err := openBackupRoot(document, service, publisher)
	if err != nil {
		return publishSourceRoot{}, "", err
	}
	defer unix.Close(backupRoot) //nolint:errcheck
	bundle, exists, err := openExactDirectoryAt(backupRoot, filepath.Base(bundlePath), dataDirectoryContract{path: bundlePath,
		uid: publisher.root.uid, gid: publisher.root.gid, mode: backupDirectoryMode})
	if err != nil || !exists {
		if err != nil {
			return publishSourceRoot{}, "", normalizeError(err)
		}
		return publishSourceRoot{}, "", ErrBackupConflict
	}
	identityValue, err := publishIdentityForFD(bundle)
	if err != nil || identityValue.kind != unix.S_IFDIR || !identityValue.mountKnown {
		_ = unix.Close(bundle)
		return publishSourceRoot{}, "", ErrBackupConflict
	}
	return publishSourceRoot{fd: bundle, mountID: identityValue.mountID}, bundlePath, nil
}

func readBackupSmallFile(ctx context.Context, root publishSourceRoot, relative string, maximum int64, expected owner) ([]byte, error) {
	if maximum < 1 {
		return nil, ErrBackupConflict
	}
	fd, err := openPublishRelative(root.fd, relative)
	if err != nil {
		return nil, ErrBackupConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	before, err := publishIdentityForFD(fd)
	if err != nil || before.kind != unix.S_IFREG || before.mountID != root.mountID || before.mode != backupPayloadMode || before.size < 0 || before.size > int64(maximum) {
		return nil, ErrBackupConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		return nil, ErrBackupConflict
	}
	readerFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	file := os.NewFile(uintptr(readerFD), "carlina-setup-backup-small-file")
	if file == nil {
		_ = unix.Close(readerFD)
		return nil, ErrUnavailable
	}
	contents, readErr := readPublishContents(ctx, file, before.size)
	closeErr := file.Close()
	after, statErr := publishIdentityForFD(fd)
	if readErr != nil || closeErr != nil || statErr != nil || !samePublishIdentity(before, after) {
		wipeBackupBytes(contents)
		return nil, ErrBackupConflict
	}
	return contents, nil
}

func validInstalledBackupAuthority(manifest BackupManifest, document setup.InstallationDocument, keyring *identity.CredentialKeyring, references []identity.CredentialKeyReference) bool {
	previous := append([]string{}, keyring.PreviousKeyIDs()...)
	sort.Strings(previous)
	return manifest.SetupDigest == document.Digest && manifest.ReleaseTrustKeyID == document.ReleaseTrustKeyID &&
		manifest.DatabaseName == document.PostgreSQLDatabase && manifest.DatabaseRole == document.PostgreSQLRole &&
		manifest.ActiveKeyID == document.ActiveKeyID && keyring.ActiveKeyID() == document.ActiveKeyID &&
		equalBackupStrings(previous, manifest.PreviousKeyIDs) && len(references) == len(previous)+1
}

func equalBackupStrings(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}

func validInstalledBackupDestinations(manifest BackupManifest, document setup.InstallationDocument, installationPath string, references []identity.CredentialKeyReference) bool {
	wantKeys := make(map[string]string, len(references))
	for _, reference := range references {
		wantKeys[reference.KeyID] = reference.File
	}
	seenToken := false
	seenKeys := make(map[string]bool, len(references))
	for _, entry := range manifest.Files {
		switch entry.Class {
		case BackupFileDatabase:
			if entry.RestorePath != "" {
				return false
			}
		case BackupFileSetupAuthority:
			if entry.RestorePath != installationPath {
				return false
			}
		case BackupFileReleaseState:
			if entry.RestorePath != document.ReleaseStateFile {
				return false
			}
		case BackupFileLocalRoots:
			if entry.RestorePath != document.LocalRootManifestFile {
				return false
			}
		case BackupFileKeyManifest:
			if entry.RestorePath != document.PreviousKeyManifestFile {
				return false
			}
		case BackupFileCredentialKey:
			if wantKeys[entry.KeyID] != entry.RestorePath || seenKeys[entry.KeyID] {
				return false
			}
			seenKeys[entry.KeyID] = true
		case BackupFileLocalAIToken:
			if !document.LocalAI || seenToken || entry.RestorePath != managedCPUKeyPath(document) {
				return false
			}
			seenToken = true
		case BackupFileManagedOriginal:
			if entry.RestorePath == document.ManagedOriginalsRoot || !strings.HasPrefix(entry.RestorePath, document.ManagedOriginalsRoot+string(filepath.Separator)) {
				return false
			}
		default:
			return false
		}
	}
	return len(seenKeys) == len(wantKeys) && seenToken == document.LocalAI
}

func verifyInstalledBackupDocuments(ctx context.Context, root publishSourceRoot, manifest BackupManifest, plan InitialPlan,
	references []identity.CredentialKeyReference, config backupInspectionConfig) (*setup.ReleaseRecord, error) {
	byClass := make(map[BackupFileClass]BackupFile)
	for _, entry := range manifest.Files {
		if entry.Class != BackupFileCredentialKey && entry.Class != BackupFileManagedOriginal {
			byClass[entry.Class] = entry
		}
	}
	setupBytes, err := readBackupSmallFile(ctx, root, byClass[BackupFileSetupAuthority].Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		return nil, err
	}
	defer wipeBackupBytes(setupBytes)
	wantSetup, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil || !bytes.Equal(setupBytes, wantSetup) {
		return nil, ErrBackupConflict
	}
	stateBytes, err := readBackupSmallFile(ctx, root, byClass[BackupFileReleaseState].Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		return nil, err
	}
	state, err := setup.ParseReleaseState(stateBytes)
	if err != nil || state.Current == nil || state.Candidate != nil || state.Current.Revision != manifest.ReleaseRevision || state.Current.ManifestSHA256 != manifest.ReleaseManifestSHA256 ||
		state.Current.SchemaMin > manifest.SchemaVersion || state.Current.SchemaMax < manifest.SchemaVersion {
		return nil, ErrBackupConflict
	}
	if verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: config.publisher}) != nil {
		return nil, ErrBackupConflict
	}
	keyManifestBytes, err := readBackupSmallFile(ctx, root, byClass[BackupFileKeyManifest].Path, maximumBackupSmallFile, config.publisher.root)
	if err != nil {
		return nil, err
	}
	defer wipeBackupBytes(keyManifestBytes)
	liveKeyManifest, err := identity.ReadProtectedArtifact(plan.Authority.Installation.PreviousKeyManifestFile, maximumBackupSmallFile)
	if err != nil {
		return nil, ErrBackupConflict
	}
	defer wipeBackupBytes(liveKeyManifest)
	if !bytes.Equal(keyManifestBytes, liveKeyManifest) || len(references) == 0 {
		return nil, ErrBackupConflict
	}
	copy := *state.Current
	return &copy, nil
}

func verifyInstalledBackupInventory(ctx context.Context, root publishSourceRoot, manifest BackupManifest, manifestBytes, sealBytes []byte, expected owner) error {
	files := make(map[string]BackupFile, len(manifest.Files))
	// The writer always publishes this empty container even when the backup has
	// no managed originals. Treat the fixed container as inventory, not as an
	// unmanifested payload.
	directories := map[string]struct{}{"managed-originals": {}}
	// Backups produced by the first authenticated writer may contain this fixed
	// empty transient container. It carries no manifest file and no restore
	// data; accept only the exact empty directory during admission.
	directories["managed-originals/.staging"] = struct{}{}
	for _, entry := range manifest.Files {
		files[entry.Path] = entry
		for parent := path.Dir(entry.Path); parent != "."; parent = path.Dir(parent) {
			directories[parent] = struct{}{}
		}
	}
	seen := make(map[string]bool, len(files)+2)
	if err := verifyInstalledBackupDirectory(ctx, root.fd, "", root.mountID, files, directories, seen, manifestBytes, sealBytes, expected); err != nil {
		return err
	}
	wantSeen := len(files) + len(directories) + 2
	if !seen["managed-originals/.staging"] {
		wantSeen--
	}
	if len(seen) != wantSeen {
		return ErrBackupConflict
	}
	return nil
}

func verifyInstalledBackupDirectory(ctx context.Context, directoryFD int, relative string, mountID uint64, files map[string]BackupFile,
	directories map[string]struct{}, seen map[string]bool, manifestBytes, sealBytes []byte, expected owner) error {
	identityValue, err := publishIdentityForFD(directoryFD)
	if err != nil || identityValue.kind != unix.S_IFDIR || identityValue.mountID != mountID || identityValue.mode != backupDirectoryMode {
		return ErrBackupConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(directoryFD, &stat) != nil || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		return ErrBackupConflict
	}
	duplicate, err := unix.Dup(directoryFD)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-setup-backup-inventory")
	if directory == nil {
		_ = unix.Close(duplicate)
		return ErrUnavailable
	}
	defer directory.Close() //nolint:errcheck
	for {
		if ctx == nil || ctx.Err() != nil {
			return ErrUnavailable
		}
		entries, readErr := directory.ReadDir(128)
		for _, entry := range entries {
			name := entry.Name()
			if name == "" || path.Base(name) != name {
				return ErrBackupConflict
			}
			childPath := name
			if relative != "" {
				childPath = path.Join(relative, name)
			}
			child, openErr := unix.Openat(directoryFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if openErr != nil {
				return ErrBackupConflict
			}
			childIdentity, identityErr := publishIdentityForFD(child)
			if identityErr != nil || childIdentity.mountID != mountID {
				_ = unix.Close(child)
				return ErrBackupConflict
			}
			switch childIdentity.kind {
			case unix.S_IFDIR:
				if _, ok := directories[childPath]; !ok || seen[childPath] {
					_ = unix.Close(child)
					return ErrBackupConflict
				}
				seen[childPath] = true
				if err := verifyInstalledBackupDirectory(ctx, child, childPath, mountID, files, directories, seen, manifestBytes, sealBytes, expected); err != nil {
					_ = unix.Close(child)
					return err
				}
			case unix.S_IFREG:
				if seen[childPath] {
					_ = unix.Close(child)
					return ErrBackupConflict
				}
				seen[childPath] = true
				if err := verifyInstalledBackupFile(ctx, child, childPath, mountID, files, manifestBytes, sealBytes, expected); err != nil {
					_ = unix.Close(child)
					return err
				}
			default:
				_ = unix.Close(child)
				return ErrBackupConflict
			}
			_ = unix.Close(child)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func verifyInstalledBackupFile(ctx context.Context, fd int, relative string, mountID uint64, files map[string]BackupFile,
	manifestBytes, sealBytes []byte, expected owner) error {
	identityValue, err := publishIdentityForFD(fd)
	if err != nil || identityValue.kind != unix.S_IFREG || identityValue.mountID != mountID || identityValue.mode != backupPayloadMode {
		return ErrBackupConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		return ErrBackupConflict
	}
	if relative == backupManifestName {
		if identityValue.size != int64(len(manifestBytes)) {
			return ErrBackupConflict
		}
		return verifyBackupOpenBytes(ctx, fd, manifestBytes)
	}
	if relative == backupSealName {
		if identityValue.size != int64(len(sealBytes)) {
			return ErrBackupConflict
		}
		return verifyBackupOpenBytes(ctx, fd, sealBytes)
	}
	entry, ok := files[relative]
	if !ok || entry.Length != identityValue.size {
		return ErrBackupConflict
	}
	digest, err := hashBackupFDContext(ctx, fd, identityValue.size)
	if err != nil || digest != entry.SHA256 {
		return ErrBackupConflict
	}
	return nil
}

func verifyBackupOpenBytes(ctx context.Context, fd int, expected []byte) error {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return ErrUnavailable
	}
	file := os.NewFile(uintptr(duplicate), "carlina-setup-backup-verify")
	if file == nil {
		_ = unix.Close(duplicate)
		return ErrUnavailable
	}
	defer file.Close() //nolint:errcheck
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return ErrUnavailable
	}
	contents, err := readPublishContents(ctx, file, int64(len(expected)))
	if err != nil {
		return err
	}
	defer wipeBackupBytes(contents)
	if !bytes.Equal(contents, expected) {
		return ErrBackupConflict
	}
	return nil
}

func hashBackupFDContext(ctx context.Context, fd int, expected int64) (string, error) {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return "", ErrUnavailable
	}
	file := os.NewFile(uintptr(duplicate), "carlina-setup-backup-hash")
	if file == nil {
		_ = unix.Close(duplicate)
		return "", ErrUnavailable
	}
	defer file.Close() //nolint:errcheck
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", ErrUnavailable
	}
	digest := sha256.New()
	written, err := copyBackupBytes(ctx, digest, file, expected)
	if err != nil || written != expected {
		return "", ErrUnavailable
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
