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
	"os"
	"path/filepath"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	cleanRestoreAuthorityMarkerVersion = 1
	cleanRestoreAuthorityMarkerName    = "clean-restore.json"
	maximumCleanRestoreParentEntries   = 16
)

// cleanRestoreAuthorityConfig deliberately composes already-fixed protected
// adapters. It exists only for focused descriptor tests and never reaches a
// public caller, so a recovery invocation cannot select its anchor, lock,
// host identity, key paths, or persistence policy.
type cleanRestoreAuthorityConfig struct {
	admission cleanRestoreAdmissionConfig
	authority applyConfig
	identity  convergeConfig
	key       keyMaterialConfig
}

type cleanRestoreAuthorityMarker struct {
	Version               int    `json:"version"`
	BackupID              string `json:"backup_id"`
	ManifestSHA256        string `json:"manifest_sha256"`
	SetupDigest           string `json:"setup_digest"`
	InstallationID        string `json:"installation_id"`
	ReleaseRevision       string `json:"release_revision"`
	ReleaseManifestSHA256 string `json:"release_manifest_sha256"`
}

type cleanRestoreAuthorityPreflightPath struct {
	path          string
	contract      parentContract
	allowOnResume bool
}

func bootstrapCleanRestoreAuthorityProduction(ctx context.Context, bundlePath, receiptPath, releaseDirectory string) error {
	return bootstrapCleanRestoreAuthorityWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, productionCleanRestoreAuthorityConfig())
}

func productionCleanRestoreAuthorityConfig() cleanRestoreAuthorityConfig {
	return cleanRestoreAuthorityConfig{
		admission: productionCleanRestoreAdmissionConfig(),
		authority: productionApplyConfig(),
		identity:  productionConvergeConfig(),
		key:       productionKeyMaterialConfig(),
	}
}

// bootstrapCleanRestoreAuthorityWithConfig authenticates all operator input
// before acquiring the one common setup lock. The private locked primitive is
// intentionally reusable by the eventual recovery coordinator, which can
// authenticate once and keep the trusted backup descriptor open across later
// database/files/release stages.
func bootstrapCleanRestoreAuthorityWithConfig(
	ctx context.Context,
	bundlePath, receiptPath, releaseDirectory string,
	config cleanRestoreAuthorityConfig,
) error {
	if !validCleanRestoreAuthorityConfig(config) {
		return ErrUnavailable
	}
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, config.admission)
	if err != nil {
		return normalizeError(err)
	}
	defer cleanup()

	lock, err := config.admission.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	return bootstrapCleanRestoreAuthorityLocked(ctx, backup, config)
}

// bootstrapCleanRestoreAuthorityLocked persists the minimal authenticated
// recovery foundation while its caller owns the exact setup lock. It never
// writes release-state.json: the later release coordinator must establish its
// own restore candidate only after database and managed-original convergence.
func bootstrapCleanRestoreAuthorityLocked(ctx context.Context, backup authenticatedCleanRestore, config cleanRestoreAuthorityConfig) error {
	if !validCleanRestoreAuthorityConfig(config) || !validCleanRestoreAuthorityBackup(backup, config) {
		return ErrConflict
	}
	if err := checkConvergeContext(ctx); err != nil {
		return err
	}

	markerBytes, err := marshalCleanRestoreAuthorityMarker(backup.manifest)
	if err != nil {
		return ErrConflict
	}
	marker := target{stage: StageReleaseState,
		path:  filepath.Join(backup.authority.Installation.RecoveryDirectory, cleanRestoreAuthorityMarkerName),
		bytes: markerBytes,
	}
	markerExists, markerErr := inspectTarget(marker, config.authority)
	if markerErr != nil {
		return markerErr
	}
	if markerExists {
		if err := preflightResumableCleanRestoreAuthority(backup, marker, config); err != nil {
			return err
		}
	} else if err := preflightFreshCleanRestoreAuthority(backup, marker, config); err != nil {
		return err
	}
	if _, err := convergeCleanRestoreAuthorityTarget(ctx, marker, config.authority); err != nil {
		return err
	}

	// The immutable setup document comes before host mutation: on an
	// interruption the marker proves exactly which authenticated recovery is
	// allowed to fill the remaining durable stages.
	installation := target{stage: StageInstallation, path: config.authority.installationPath, bytes: backup.setupBytes}
	if _, err := convergeCleanRestoreAuthorityTarget(ctx, installation, config.authority); err != nil {
		return err
	}
	localRoots := target{stage: StageLocalRoots, path: backup.authority.Installation.LocalRootManifestFile, bytes: backup.localRootManifestBytes}
	if _, err := convergeCleanRestoreAuthorityTarget(ctx, localRoots, config.authority); err != nil {
		return err
	}

	service, err := convergeCleanRestoreIdentityAndData(ctx, backup.authority.Installation, config.identity)
	if err != nil {
		return err
	}
	if err := convergeCleanRestoreKeyring(ctx, backup, service, config); err != nil {
		return err
	}
	return nil
}

// verifyCleanRestoreAuthorityLocked is the no-create counterpart to the
// bootstrap primitive. A coordinator uses it once release-state.json exists:
// bootstrapping again would correctly reject that state as non-pristine, while
// this verifier proves the marker and every authority prerequisite still bind
// to the same admitted recovery without relaxing the fresh-host contract.
func verifyCleanRestoreAuthorityLocked(ctx context.Context, backup authenticatedCleanRestore, config cleanRestoreAuthorityConfig) (userObservation, error) {
	return verifyCleanRestoreAuthorityLockedWithAllowed(ctx, backup, config, nil)
}

// verifyCleanRestoreAuthorityLockedWithAllowed keeps the foundation inventory
// closed while letting the recovery coordinator name a small, separately
// exact-verified set of later runtime artifacts. It is not a general allowlist:
// callers can only pass paths derived from the sealed document and every name
// remains confined to its protected parent.
func verifyCleanRestoreAuthorityLockedWithAllowed(ctx context.Context, backup authenticatedCleanRestore,
	config cleanRestoreAuthorityConfig, allowedLater []cleanRestoreAuthorityPreflightPath,
) (userObservation, error) {
	if !validCleanRestoreAuthorityConfig(config) || !validCleanRestoreAuthorityBackup(backup, config) {
		return userObservation{}, ErrConflict
	}
	if err := checkConvergeContext(ctx); err != nil {
		return userObservation{}, err
	}
	markerBytes, err := marshalCleanRestoreAuthorityMarker(backup.manifest)
	if err != nil {
		return userObservation{}, ErrConflict
	}
	marker := target{stage: StageReleaseState,
		path: filepath.Join(backup.authority.Installation.RecoveryDirectory, cleanRestoreAuthorityMarkerName), bytes: markerBytes}
	paths, err := cleanRestoreAuthorityPreflightPaths(backup, marker, config.authority)
	if err != nil {
		return userObservation{}, err
	}
	paths = append(paths, allowedLater...)
	if err := verifyCleanRestoreAuthorityParentContents(paths, backup.authority.Installation.ReleaseStateFile, config.authority); err != nil {
		return userObservation{}, err
	}
	for _, item := range []target{
		marker,
		{stage: StageInstallation, path: config.authority.installationPath, bytes: backup.setupBytes},
		{stage: StageLocalRoots, path: backup.authority.Installation.LocalRootManifestFile, bytes: backup.localRootManifestBytes},
	} {
		exists, inspectErr := inspectTarget(item, config.authority)
		if inspectErr != nil || !exists {
			if inspectErr != nil {
				return userObservation{}, inspectErr
			}
			return userObservation{}, ErrConflict
		}
	}
	observed, err := observeIdentity(config.identity)
	if err != nil || !validExactIdentity(observed) {
		if err != nil {
			return userObservation{}, err
		}
		return userObservation{}, ErrConflict
	}
	if err := verifyCleanRestoreDataDirectories(backup.authority.Installation, observed.User, config.identity); err != nil {
		return userObservation{}, err
	}
	entries, valid := orderedCleanRestoreKeyEntries(backup.manifest)
	if !valid {
		return userObservation{}, ErrConflict
	}
	if err := verifyCleanRestorePersistedKeyring(ctx, backup, entries, observed.User, config); err != nil {
		return userObservation{}, err
	}
	return observed.User, nil
}

func validCleanRestoreAuthorityConfig(config cleanRestoreAuthorityConfig) bool {
	publisher := config.admission.publisher
	if !validCleanRestorePublisher(publisher) || config.authority.installationPath != publisher.installation ||
		config.authority.lockPath != publisher.lockPath || config.authority.anchor != publisher.anchor || config.authority.owner != publisher.root ||
		config.authority.syncFile == nil || config.authority.syncDirectory == nil || config.authority.renameNoReplace == nil || config.authority.now == nil ||
		config.identity.isRoot == nil || config.identity.anchor != publisher.anchor || config.identity.root != publisher.root ||
		config.identity.identity == nil || config.identity.syncDir == nil || config.key.isRoot == nil || config.key.anchor != publisher.anchor ||
		config.key.root != publisher.root || config.key.write == nil || config.key.syncFile == nil || config.key.syncDir == nil ||
		config.key.renameNoReplace == nil || config.key.temporaryName == nil {
		return false
	}
	if config.authority.production != publisher.production || config.identity.requireRoot != publisher.requireRoot || config.key.requireRoot != publisher.requireRoot {
		return false
	}
	if publisher.requireRoot && (!config.identity.isRoot() || !config.key.isRoot()) {
		return false
	}
	return true
}

func validCleanRestoreAuthorityBackup(backup authenticatedCleanRestore, config cleanRestoreAuthorityConfig) bool {
	if backup.root < 0 || backup.manifest.RestoreProtocol != backupRestoreProtocol ||
		len(backup.setupBytes) == 0 || len(backup.localRootManifestBytes) == 0 || len(backup.previousKeyManifestBytes) == 0 {
		return false
	}
	document, setupErr := setup.ParseInstallationDocument(backup.setupBytes)
	localRoots, rootsErr := setup.ParseLocalRootManifestDocument(backup.localRootManifestBytes)
	if setupErr != nil || rootsErr != nil || !cleanRestoreInstallationDocumentsEqual(document, backup.authority.Installation) ||
		!cleanRestoreAuthorityDocumentsEqual(localRoots, backup.authority.LocalRootManifest) ||
		!validCleanRestoreDocument(backup.manifest, document, BackupFile{RestorePath: config.authority.installationPath}, config.admission.publisher) {
		return false
	}
	keyReferences, keyManifestOK := parseCleanRestoreKeyManifest(backup.previousKeyManifestBytes, document.ActiveKeyID)
	_, _, _, _, authorityEntries := cleanRestoreAuthorityEntries(backup.manifest)
	return keyManifestOK && authorityEntries && validCleanRestoreKeyManifestReferences(keyReferences, backup.manifest, document)
}

func cleanRestoreAuthorityDocumentsEqual(first, second setup.LocalRootManifestDocument) bool {
	firstBytes, firstErr := setup.MarshalLocalRootManifestDocument(first)
	secondBytes, secondErr := setup.MarshalLocalRootManifestDocument(second)
	if firstErr != nil || secondErr != nil {
		return false
	}
	defer wipeBackupBytes(firstBytes)
	defer wipeBackupBytes(secondBytes)
	return bytes.Equal(firstBytes, secondBytes)
}

func cleanRestoreInstallationDocumentsEqual(first, second setup.InstallationDocument) bool {
	firstBytes, firstErr := setup.MarshalInstallationDocument(first)
	secondBytes, secondErr := setup.MarshalInstallationDocument(second)
	if firstErr != nil || secondErr != nil {
		return false
	}
	defer wipeBackupBytes(firstBytes)
	defer wipeBackupBytes(secondBytes)
	return bytes.Equal(firstBytes, secondBytes)
}

func preflightFreshCleanRestoreAuthority(backup authenticatedCleanRestore, marker target, config cleanRestoreAuthorityConfig) error {
	if err := preflightCleanRestoreServiceIdentity(config.identity); err != nil {
		return err
	}
	paths, err := cleanRestoreAuthorityPreflightPaths(backup, marker, config.authority)
	if err != nil {
		return err
	}
	if err := preflightCleanRestoreAuthorityPaths(paths, true, config.authority); err != nil {
		return err
	}
	if err := preflightCleanRestoreRuntimeUnitsAbsent(backup.authority.Installation, config.authority); err != nil {
		return err
	}
	return preflightCleanRestoreDataRootAbsent(backup.authority.Installation, config.identity)
}

func preflightResumableCleanRestoreAuthority(backup authenticatedCleanRestore, marker target, config cleanRestoreAuthorityConfig) error {
	paths, err := cleanRestoreAuthorityPreflightPaths(backup, marker, config.authority)
	if err != nil {
		return err
	}
	if err := preflightCleanRestoreAuthorityPaths(paths, false, config.authority); err != nil {
		return err
	}
	return preflightCleanRestoreRuntimeUnitsAbsent(backup.authority.Installation, config.authority)
}

// preflightCleanRestoreRuntimeUnitsAbsent checks only the four fixed Carlina
// unit names. The shared systemd directory may legitimately contain unrelated
// services, so it must never be treated as a clean-restore-owned inventory.
func preflightCleanRestoreRuntimeUnitsAbsent(document setup.InstallationDocument, config applyConfig) error {
	if document.UnitDirectory == "" || !validPathWithinAnchor(document.UnitDirectory, config.anchor) {
		return ErrConflict
	}
	names, err := runtimecontract.UnitNamesFor(document)
	if err != nil {
		return ErrConflict
	}
	for _, name := range names {
		path := filepath.Join(document.UnitDirectory, name)
		if filepath.Dir(path) != document.UnitDirectory || filepath.Base(path) != name {
			return ErrConflict
		}
		parent, targetName, err := openParent(path, config, false,
			parentContract{owner: config.owner, mode: configurationDirectoryMode})
		if errors.Is(err, syscall.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		absentErr := requireCleanRestorePathAbsentOrAllowed(parent, targetName, true)
		closeErr := unix.Close(parent)
		if absentErr != nil {
			return absentErr
		}
		if closeErr != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func cleanRestoreAuthorityPreflightPaths(
	backup authenticatedCleanRestore,
	marker target,
	config applyConfig,
) ([]cleanRestoreAuthorityPreflightPath, error) {
	entries, valid := orderedCleanRestoreKeyEntries(backup.manifest)
	if !valid {
		return nil, ErrConflict
	}
	document := backup.authority.Installation
	paths := []cleanRestoreAuthorityPreflightPath{
		{path: marker.path, contract: targetParentContract(marker, config), allowOnResume: true},
		{path: config.installationPath, contract: targetParentContract(target{stage: StageInstallation}, config), allowOnResume: true},
		{path: document.ReleaseStateFile, contract: targetParentContract(target{stage: StageReleaseState}, config)},
		{path: document.LocalRootManifestFile, contract: targetParentContract(target{stage: StageLocalRoots}, config), allowOnResume: true},
		{path: document.PreviousKeyManifestFile, contract: parentContract{owner: config.owner, mode: configurationDirectoryMode}, allowOnResume: true},
	}
	for _, entry := range entries {
		paths = append(paths, cleanRestoreAuthorityPreflightPath{path: entry.RestorePath,
			contract: parentContract{owner: config.owner, mode: configurationDirectoryMode}, allowOnResume: true})
	}
	if document.LocalAI {
		paths = append(paths, cleanRestoreAuthorityPreflightPath{path: managedCPUKeyPath(document), contract: parentContract{owner: config.owner, mode: configurationDirectoryMode}, allowOnResume: true})
	}
	return paths, nil
}

func preflightCleanRestoreServiceIdentity(config convergeConfig) error {
	if config.isRoot == nil || config.identity == nil {
		return ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return ErrUnavailable
	}
	observed, err := observeIdentity(config)
	if err != nil {
		return err
	}
	return validateExistingIdentity(observed)
}

// preflightCleanRestoreAuthorityPaths checks every initial durable target
// before marker publication. With no marker, every target and every protected
// target parent must be empty; this prevents a fresh recovery from publishing
// authority only to discover an incompatible setup/key/data layout later. On
// a matching marker rerun, known final names may be present or absent, while
// any stray entry (including a crash-left key temporary) is fail-closed.
func preflightCleanRestoreAuthorityPaths(paths []cleanRestoreAuthorityPreflightPath, fresh bool, config applyConfig) error {
	if len(paths) == 0 {
		return ErrConflict
	}
	allowed := make(map[string]map[string]bool, len(paths))
	for _, item := range paths {
		if item.path == "" || !validPathWithinAnchor(item.path, config.anchor) {
			return ErrConflict
		}
		if !fresh && item.allowOnResume {
			parent := filepath.Dir(item.path)
			if allowed[parent] == nil {
				allowed[parent] = make(map[string]bool)
			}
			allowed[parent][filepath.Base(item.path)] = true
		}
	}
	for _, item := range paths {
		parent, name, err := openParent(item.path, config, false, item.contract)
		if errors.Is(err, syscall.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		if absentErr := requireCleanRestorePathAbsentOrAllowed(parent, name, fresh || !item.allowOnResume); absentErr != nil {
			_ = unix.Close(parent)
			return absentErr
		}
		names, readErr := readCleanRestoreParentEntries(parent)
		closeErr := unix.Close(parent)
		if readErr != nil || closeErr != nil {
			return ErrUnavailable
		}
		for _, entry := range names {
			if fresh || !allowed[filepath.Dir(item.path)][entry] {
				return ErrConflict
			}
		}
	}
	return nil
}

// verifyCleanRestoreAuthorityParentContents accepts only the durable names
// owned by the authority foundation plus release-state.json. It deliberately
// does not attempt cleanup: a crash-left authority/key temporary is evidence
// of ambiguous mutation and remains a conflict.
func verifyCleanRestoreAuthorityParentContents(paths []cleanRestoreAuthorityPreflightPath, releaseStatePath string, config applyConfig) error {
	if releaseStatePath == "" || !validPathWithinAnchor(releaseStatePath, config.anchor) {
		return ErrConflict
	}
	allowed := make(map[string]map[string]bool, len(paths)+1)
	contracts := make(map[string]parentContract, len(paths)+1)
	for _, item := range paths {
		if item.path == "" || !validPathWithinAnchor(item.path, config.anchor) {
			return ErrConflict
		}
		parent := filepath.Dir(item.path)
		if allowed[parent] == nil {
			allowed[parent] = make(map[string]bool)
			contracts[parent] = item.contract
		} else if contracts[parent] != item.contract {
			return ErrConflict
		}
		allowed[parent][filepath.Base(item.path)] = true
	}
	stateParent := filepath.Dir(releaseStatePath)
	if allowed[stateParent] == nil {
		allowed[stateParent] = make(map[string]bool)
		contracts[stateParent] = parentContract{owner: config.owner, mode: privateDirectoryMode}
	} else if contracts[stateParent] != (parentContract{owner: config.owner, mode: privateDirectoryMode}) {
		return ErrConflict
	}
	allowed[stateParent][filepath.Base(releaseStatePath)] = true
	for parentPath, namesAllowed := range allowed {
		parent, _, err := openParent(filepath.Join(parentPath, ".authority-sentinel"), config, false,
			contracts[parentPath])
		if err != nil {
			// The recovery marker's parent is private; every other authority
			// parent is configuration-mode. The following exact targets prove
			// their individual parent contracts, so a missing parent is just a
			// non-resumable conflict rather than an implicit creation request.
			return ErrConflict
		}
		names, readErr := readCleanRestoreParentEntries(parent)
		closeErr := unix.Close(parent)
		if readErr != nil || closeErr != nil {
			return ErrUnavailable
		}
		for _, name := range names {
			if !namesAllowed[name] {
				return ErrConflict
			}
		}
	}
	return nil
}

func verifyCleanRestoreDataDirectories(document setup.InstallationDocument, service userObservation, config convergeConfig) error {
	if !exactDataDirectoryPaths(document) {
		return ErrConflict
	}
	contracts := dataDirectoryContracts(document, service, config.root)
	parent, name, err := openExistingDataRootParent(document.DataRoot, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	root, exists, err := openExactDirectoryAt(parent, name, contracts[0])
	if err != nil || !exists {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	defer unix.Close(root) //nolint:errcheck
	for _, contract := range contracts[1:] {
		fd, present, openErr := openExactDirectoryAt(root, filepath.Base(contract.path), contract)
		if openErr != nil || !present {
			if openErr != nil {
				return openErr
			}
			return ErrConflict
		}
		if closeErr := unix.Close(fd); closeErr != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func requireCleanRestorePathAbsentOrAllowed(parent int, name string, requireAbsent bool) error {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnsafe
	}
	if closeErr := unix.Close(fd); closeErr != nil {
		return ErrUnavailable
	}
	if requireAbsent {
		return ErrConflict
	}
	return nil
}

func readCleanRestoreParentEntries(fd int) ([]string, error) {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return nil, ErrUnavailable
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-clean-restore-parent")
	if directory == nil {
		_ = unix.Close(duplicate)
		return nil, ErrUnavailable
	}
	names, readErr := directory.Readdirnames(maximumCleanRestoreParentEntries + 1)
	closeErr := directory.Close()
	if closeErr != nil || (readErr != nil && !errors.Is(readErr, io.EOF)) || len(names) > maximumCleanRestoreParentEntries {
		return nil, ErrUnavailable
	}
	return names, nil
}

func preflightCleanRestoreDataRootAbsent(document setup.InstallationDocument, config convergeConfig) error {
	if !exactDataDirectoryPaths(document) {
		return ErrConflict
	}
	parent, name, err := openExistingDataRootParent(document.DataRoot, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	return requireCleanRestorePathAbsentOrAllowed(parent, name, true)
}

func marshalCleanRestoreAuthorityMarker(manifest BackupManifest) ([]byte, error) {
	encodedManifest, err := MarshalBackupManifest(manifest)
	if err != nil {
		return nil, err
	}
	defer wipeBackupBytes(encodedManifest)
	digest := sha256.Sum256(encodedManifest)
	marker := cleanRestoreAuthorityMarker{
		Version: cleanRestoreAuthorityMarkerVersion, BackupID: manifest.BackupID,
		ManifestSHA256: hex.EncodeToString(digest[:]), SetupDigest: manifest.SetupDigest,
		InstallationID: manifest.InstallationID, ReleaseRevision: manifest.ReleaseRevision,
		ReleaseManifestSHA256: manifest.ReleaseManifestSHA256,
	}
	encoded, err := json.Marshal(marker)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func convergeCleanRestoreAuthorityTarget(ctx context.Context, item target, config applyConfig) (Status, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return "", err
	}
	exists, err := inspectTarget(item, config)
	if err != nil {
		return "", err
	}
	if !exists {
		if err := persistAbsentTarget(item, config); err != nil {
			return "", err
		}
		return StatusCreated, nil
	}
	if err := resyncExactCleanRestoreAuthorityTarget(item, config); err != nil {
		return "", err
	}
	return StatusUnchanged, nil
}

func resyncExactCleanRestoreAuthorityTarget(item target, config applyConfig) error {
	parent, name, err := openParent(item.path, config, false, targetParentContract(item, config))
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	if err := checkAuthorityFile(fd, int64(len(item.bytes)), config.owner); err != nil {
		return ErrConflict
	}
	contents, err := readExactFD(fd, len(item.bytes))
	if err != nil || !bytes.Equal(contents, item.bytes) {
		return ErrConflict
	}
	if err := config.syncFile(fd); err != nil {
		return ErrUnavailable
	}
	if err := config.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func convergeCleanRestoreIdentityAndData(ctx context.Context, document setup.InstallationDocument, config convergeConfig) (userObservation, error) {
	if _, err := setup.MarshalInstallationDocument(document); err != nil || config.isRoot == nil || config.anchor == "" || config.identity == nil || config.syncDir == nil {
		return userObservation{}, ErrInvalidInput
	}
	if config.requireRoot && !config.isRoot() {
		return userObservation{}, ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		return userObservation{}, err
	}
	_, _, service, err := convergeServiceIdentity(ctx, config)
	if err != nil {
		return userObservation{}, err
	}
	if _, err := convergeDataDirectories(ctx, document, service, config); err != nil {
		return userObservation{}, err
	}
	return service, nil
}

func convergeCleanRestoreKeyring(ctx context.Context, backup authenticatedCleanRestore, service userObservation, config cleanRestoreAuthorityConfig) error {
	entries, valid := orderedCleanRestoreKeyEntries(backup.manifest)
	if !valid {
		return ErrConflict
	}
	for _, entry := range entries {
		contents, err := readCleanRestoreBackupKey(ctx, backup, entry, config.admission.publisher.root)
		if err != nil {
			return err
		}
		targetErr := convergeCleanRestoreKeyTarget(ctx, entry.RestorePath, contents, true, service, config)
		wipeBackupBytes(contents)
		if targetErr != nil {
			return targetErr
		}
	}
	if err := convergeCleanRestoreKeyTarget(ctx, backup.authority.Installation.PreviousKeyManifestFile,
		backup.previousKeyManifestBytes, false, service, config); err != nil {
		return err
	}
	if backup.authority.Installation.LocalAI {
		entry, ok := managedCPUBackupEntry(backup.manifest)
		if !ok {
			return ErrConflict
		}
		contents, err := readCleanRestoreBackupKey(ctx, backup, entry, config.admission.publisher.root)
		if err != nil {
			return err
		}
		targetErr := convergeCleanRestoreKeyTarget(ctx, entry.RestorePath, contents, false, service, config)
		wipeBackupBytes(contents)
		if targetErr != nil {
			return targetErr
		}
	}
	return verifyCleanRestorePersistedKeyring(ctx, backup, entries, service, config)
}

func orderedCleanRestoreKeyEntries(manifest BackupManifest) ([]BackupFile, bool) {
	byID := make(map[string]BackupFile, len(manifest.PreviousKeyIDs)+1)
	for _, entry := range manifest.Files {
		if entry.Class != BackupFileCredentialKey {
			continue
		}
		if _, exists := byID[entry.KeyID]; exists {
			return nil, false
		}
		byID[entry.KeyID] = entry
	}
	entries := make([]BackupFile, 0, len(manifest.PreviousKeyIDs)+1)
	active, activeOK := byID[manifest.ActiveKeyID]
	if !activeOK {
		return nil, false
	}
	entries = append(entries, active)
	seenPaths := map[string]bool{active.RestorePath: true}
	for _, keyID := range manifest.PreviousKeyIDs {
		entry, exists := byID[keyID]
		if !exists || seenPaths[entry.RestorePath] {
			return nil, false
		}
		seenPaths[entry.RestorePath] = true
		entries = append(entries, entry)
	}
	return entries, len(entries) == len(byID)
}

func readCleanRestoreBackupKey(ctx context.Context, backup authenticatedCleanRestore, entry BackupFile, expected owner) ([]byte, error) {
	if (entry.Class != BackupFileCredentialKey && entry.Class != BackupFileLocalAIToken) || entry.Path == "" || entry.Length < 1 || backup.root < 0 {
		return nil, ErrConflict
	}
	maximum := maximumBackupSmallFile
	if entry.Class == BackupFileLocalAIToken {
		maximum = 512
	}
	contents, err := readBackupSmallFile(ctx, publishSourceRoot{fd: backup.root, mountID: backup.rootMountID}, entry.Path, maximum, expected)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(contents)
	if int64(len(contents)) != entry.Length || hex.EncodeToString(digest[:]) != entry.SHA256 || (entry.Class == BackupFileLocalAIToken && !validManagedCPUKey(contents)) {
		wipeBackupBytes(contents)
		return nil, ErrConflict
	}
	return contents, nil
}

func convergeCleanRestoreKeyTarget(ctx context.Context, path string, contents []byte, key bool, service userObservation, config cleanRestoreAuthorityConfig) error {
	if err := checkConvergeContext(ctx); err != nil {
		return err
	}
	if path == "" || !validPathWithinAnchor(path, config.key.anchor) || len(contents) == 0 {
		return ErrConflict
	}
	parent, name, err := openParent(path, applyConfig{anchor: config.key.anchor, owner: config.key.root, syncDirectory: config.key.syncDir}, true,
		parentContract{owner: config.key.root, mode: configurationDirectoryMode})
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	target := keyMaterialTarget{name: name, contents: contents, key: key, exactContents: key}
	exists, err := inspectKeyMaterialTarget(parent, target, service)
	if err != nil {
		return err
	}
	if exists {
		return resyncExactKeyMaterialTarget(parent, target, service, config.key)
	}
	_, err = persistKeyMaterialTarget(ctx, parent, target, service, config.key)
	return err
}

func verifyCleanRestorePersistedKeyring(
	ctx context.Context,
	backup authenticatedCleanRestore,
	entries []BackupFile,
	service userObservation,
	config cleanRestoreAuthorityConfig,
) error {
	for _, entry := range entries {
		contents, err := readCleanRestoreBackupKey(ctx, backup, entry, config.admission.publisher.root)
		if err != nil {
			return err
		}
		verifyErr := verifyExactCleanRestoreKeyTarget(entry.RestorePath, contents, true, service, config)
		wipeBackupBytes(contents)
		if verifyErr != nil {
			return verifyErr
		}
	}
	if err := verifyExactCleanRestoreKeyTarget(backup.authority.Installation.PreviousKeyManifestFile,
		backup.previousKeyManifestBytes, false, service, config); err != nil {
		return err
	}
	document := backup.authority.Installation
	if document.LocalAI {
		entry, ok := managedCPUBackupEntry(backup.manifest)
		if !ok {
			return ErrConflict
		}
		contents, err := readCleanRestoreBackupKey(ctx, backup, entry, config.admission.publisher.root)
		if err != nil {
			return err
		}
		verifyErr := verifyExactCleanRestoreKeyTarget(entry.RestorePath, contents, false, service, config)
		wipeBackupBytes(contents)
		if verifyErr != nil {
			return verifyErr
		}
	}
	keyring, err := identity.LoadCredentialKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != backup.manifest.ActiveKeyID ||
		!equalBackupStrings(keyring.PreviousKeyIDs(), backup.manifest.PreviousKeyIDs) {
		return ErrConflict
	}
	references, err := identity.LoadCredentialKeyReferences(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil || len(references) != len(entries) {
		return ErrConflict
	}
	for index := range entries {
		if references[index].KeyID != entries[index].KeyID || references[index].File != entries[index].RestorePath ||
			keyring.VerifyKeyReference(entries[index].KeyID, entries[index].RestorePath) != nil {
			return ErrConflict
		}
	}
	return nil
}

func verifyExactCleanRestoreKeyTarget(path string, contents []byte, key bool, service userObservation, config cleanRestoreAuthorityConfig) error {
	parent, name, err := openParent(path, applyConfig{anchor: config.key.anchor, owner: config.key.root, syncDirectory: config.key.syncDir}, false,
		parentContract{owner: config.key.root, mode: configurationDirectoryMode})
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, exists, err := openExactKeyMaterialTarget(parent, keyMaterialTarget{name: name, contents: contents, key: key, exactContents: key}, service)
	if err != nil || !exists {
		if err == nil {
			return ErrConflict
		}
		return err
	}
	return unix.Close(fd)
}
