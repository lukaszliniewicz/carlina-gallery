//go:build linux

package setupapply

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	backupDirectoryMode    = 0o700
	backupPayloadMode      = 0o600
	backupManifestName     = "manifest.json"
	backupSealName         = "manifest.seal.json"
	backupDatabaseName     = "database.dump"
	maximumBackupSmallFile = int64(1 << 20)
	maximumManagedOriginal = int64(64 << 30)
)

type backupLinuxConfig struct {
	publisher         releasePublisherConfig
	lifecycle         InitialBaselineServiceLifecycle
	observeReadiness  func(context.Context, InitialPlan, string) error
	now               func() time.Time
	newID             func() (string, error)
	loadKeyring       func(string, string, string) (*identity.CredentialKeyring, error)
	loadKeyReferences func(string, string, string) ([]identity.CredentialKeyReference, error)
	serviceIdentity   func() (userObservation, error)
}

func productionBackupLinuxConfig() backupLinuxConfig {
	return backupLinuxConfig{
		publisher: productionReleasePublisherConfig(), lifecycle: NewInitialBaselineServiceLifecycleController(),
		observeReadiness: func(ctx context.Context, plan InitialPlan, revision string) error {
			result, err := observeCandidateReadiness(ctx, plan, revision, productionCandidateReadinessConfig())
			if err != nil || result.Status != CandidateReadinessStatusReady {
				return ErrUnavailable
			}
			return nil
		},
		now:         time.Now,
		newID:       func() (string, error) { return newInitialApplyOperationID(rand.Reader) },
		loadKeyring: identity.LoadCredentialKeyring, loadKeyReferences: identity.LoadCredentialKeyReferences,
		serviceIdentity: func() (userObservation, error) {
			return requireExistingServiceIdentity(productionKeyMaterialConfig())
		},
	}
}

func backupInstalled(ctx context.Context, receiptPath string, archiver BackupDatabaseArchiver) (BackupResult, error) {
	return backupInstalledWithConfig(ctx, receiptPath, archiver, productionBackupLinuxConfig())
}

func backupInstalledWithConfig(ctx context.Context, receiptPath string, archiver BackupDatabaseArchiver, config backupLinuxConfig) (result BackupResult, returnedErr error) {
	result = BackupResult{Database: BackupStageNotApplicable, Files: BackupStageNotApplicable,
		Manifest: BackupStageNotApplicable, Receipt: BackupStageNotApplicable, Lifecycle: BackupStageNotApplicable}
	if ctx == nil || ctx.Err() != nil || archiver == nil || config.lifecycle == nil || config.observeReadiness == nil || config.now == nil || config.newID == nil ||
		config.loadKeyring == nil || config.loadKeyReferences == nil || config.serviceIdentity == nil || config.publisher.acquireLock == nil ||
		config.publisher.syncFile == nil || config.publisher.syncDirectory == nil || config.publisher.renameNoReplace == nil {
		return result, ErrUnavailable
	}
	if config.publisher.requireRoot && (config.publisher.isRoot == nil || !config.publisher.isRoot()) {
		return result, ErrUnavailable
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return result, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil || state.Current == nil || state.Candidate != nil {
		if err != nil {
			return result, normalizeInitialApplyError(err)
		}
		return result, ErrBackupConflict
	}
	document := plan.Authority.Installation
	if !validBackupReceiptPath(receiptPath, document) {
		return result, ErrInvalidInput
	}
	if err := preflightBackupReceipt(receiptPath, config.publisher); err != nil {
		return result, err
	}
	transition := releaseTransitionConfig{publisher: config.publisher}
	if err := verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), transition); err != nil ||
		verifyBootstrapProofCurrentLink(document, state.Current, transition) != nil {
		return result, ErrBackupConflict
	}
	executable, err := openVerifiedBootstrapProofExecutable(ctx, plan, state.Current, bootstrapProofConfig{publisher: config.publisher})
	if err != nil {
		return result, err
	}
	defer executable.Close() //nolint:errcheck
	backupID, err := config.newID()
	if err != nil || !backupUUIDPattern.MatchString(backupID) {
		return result, ErrUnavailable
	}
	result.BackupID = backupID

	service, err := config.serviceIdentity()
	if err != nil || !service.Exists {
		return result, ErrBackupConflict
	}
	backupRootFD, err := openBackupRoot(document, service, config.publisher)
	if err != nil {
		return result, err
	}
	defer unix.Close(backupRootFD) //nolint:errcheck
	if err := cleanupInterruptedBackupStages(ctx, backupRootFD, config.publisher); err != nil {
		return result, err
	}
	stageName := ".backup-" + backupID + ".stage"
	finalName := "backup-" + backupID
	stageFD, err := createBackupDirectory(backupRootFD, stageName, config.publisher)
	if err != nil {
		return result, err
	}
	stagePublished := false
	defer func() {
		if stagePublished {
			_ = unix.Close(stageFD)
			return
		}
		cleanupErr := cleanupBackupStage(backupRootFD, stageFD, stageName, config.publisher)
		if cleanupErr != nil && returnedErr != nil {
			returnedErr = ErrBackupPending
		}
	}()
	for _, name := range []string{"authority", "keys", "managed-originals"} {
		directory, err := createBackupDirectory(stageFD, name, config.publisher)
		if err != nil {
			return result, err
		}
		if err := unix.Close(directory); err != nil {
			return result, ErrUnavailable
		}
	}

	if _, err := config.lifecycle.StopInitialBaseline(ctx, plan.Authority.Installation); err != nil {
		return result, ErrUnavailable
	}
	servicesStopped := true
	defer func() {
		if !servicesStopped {
			return
		}
		if _, startErr := config.lifecycle.StartInitialBaseline(context.WithoutCancel(ctx), plan.Authority.Installation); startErr != nil && returnedErr == nil {
			returnedErr = ErrUnavailable
		}
	}()

	files := make([]BackupFile, 0, 16)
	databaseFile, err := createBackupPayload(stageFD, backupDatabaseName, config.publisher)
	if err != nil {
		return result, err
	}
	facts, archiveErr := archiver.ArchiveDatabase(ctx, document, executable, databaseFile)
	if archiveErr != nil || config.publisher.syncFile(int(databaseFile.Fd())) != nil {
		_ = databaseFile.Close()
		return result, ErrUnavailable
	}
	if err := databaseFile.Close(); err != nil {
		return result, ErrUnavailable
	}
	databaseEntry, err := inspectBackupPayload(stageFD, backupDatabaseName, "", BackupFileDatabase, "", config.publisher)
	if err != nil || databaseEntry.Length == 0 {
		return result, ErrUnavailable
	}
	files = append(files, databaseEntry)
	result.Database = BackupStageCompleted

	keyring, err := config.loadKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil {
		return result, ErrBackupConflict
	}
	references, err := config.loadKeyReferences(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil || !validBackupDatabaseFacts(facts, document, state.Current, keyring, references) {
		return result, ErrBackupConflict
	}
	files, err = copyBackupAuthorityFiles(ctx, stageFD, document, service, references, files, config)
	if err != nil {
		return result, err
	}
	if err := verifyCopiedBackupKeys(keyring, filepath.Join(document.BackupRoot, stageName), files); err != nil {
		return result, err
	}
	files, err = copyManagedOriginals(ctx, stageFD, document, service, files, config)
	if err != nil {
		return result, err
	}
	result.Files = BackupStageCompleted

	previousIDs := append([]string{}, keyring.PreviousKeyIDs()...)
	sort.Strings(previousIDs)
	extensions := append([]BackupExtension(nil), facts.Extensions...)
	sort.Slice(extensions, func(i, j int) bool { return extensions[i].Name < extensions[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	manifest := BackupManifest{
		Version: backupManifestVersion, BackupID: backupID, CreatedAt: config.now().UTC().Truncate(time.Microsecond),
		InstallationID: facts.InstallationID, SetupDigest: document.Digest,
		ReleaseRevision: state.Current.Revision, ReleaseManifestSHA256: state.Current.ManifestSHA256,
		ReleaseTrustKeyID: document.ReleaseTrustKeyID, RestoreProtocol: backupRestoreProtocol, DatabaseName: document.PostgreSQLDatabase,
		DatabaseRole: document.PostgreSQLRole, PostgreSQLMajor: database.SetupTopologyPostgreSQLMajor,
		SchemaVersion: facts.SchemaVersion, MigrationDigest: facts.MigrationDigest, Extensions: extensions,
		CredentialGeneration: facts.CredentialGeneration, ActiveKeyID: facts.ActiveKeyID, PreviousKeyIDs: previousIDs,
		DerivativesIncluded: false, Files: files,
	}
	manifestBytes, err := MarshalBackupManifest(manifest)
	if err != nil {
		return result, ErrBackupConflict
	}
	defer wipeBackupBytes(manifestBytes)
	seal, err := SealBackupManifest(keyring, manifest)
	if err != nil {
		return result, ErrBackupConflict
	}
	sealBytes, err := MarshalBackupSeal(seal)
	if err != nil {
		return result, ErrBackupConflict
	}
	defer wipeBackupBytes(sealBytes)
	if err := writeBackupDocument(stageFD, backupManifestName, manifestBytes, config.publisher); err != nil {
		return result, err
	}
	if err := writeBackupDocument(stageFD, backupSealName, sealBytes, config.publisher); err != nil {
		return result, err
	}
	if err := config.publisher.syncDirectory(stageFD); err != nil {
		return result, ErrUnavailable
	}
	result.Manifest = BackupStageCompleted

	if err := config.publisher.renameNoReplace(backupRootFD, stageName, backupRootFD, finalName); err != nil || config.publisher.syncDirectory(backupRootFD) != nil {
		return result, ErrBackupPending
	}
	stagePublished = true
	receipt, err := RecoveryReceiptForManifest(manifest, manifestBytes)
	if err != nil {
		return result, ErrBackupPending
	}
	receiptBytes, err := MarshalRecoveryReceipt(receipt)
	if err != nil {
		return result, ErrBackupPending
	}
	defer wipeBackupBytes(receiptBytes)
	if err := writeBackupReceipt(receiptPath, receiptBytes, config.publisher); err != nil {
		return result, ErrBackupPending
	}
	result.Receipt = BackupStageCompleted

	if _, err := config.lifecycle.StartInitialBaseline(ctx, plan.Authority.Installation); err != nil {
		return result, ErrUnavailable
	}
	servicesStopped = false
	if err := config.observeReadiness(ctx, plan, state.Current.Revision); err != nil {
		return result, ErrUnavailable
	}
	result.Lifecycle = BackupStageCompleted
	return result, nil
}

func validBackupReceiptPath(path string, document setup.InstallationDocument) bool {
	if path == "" || len(path) > 4096 || strings.TrimSpace(path) != path || !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return false
	}
	protected := []string{document.DataRoot, document.ReleaseRoot, document.RecoveryDirectory, filepath.Dir(document.EnvironmentFile), document.MediaStackRoot}
	for _, candidate := range protected {
		if lexicalPublishOverlap(path, candidate) {
			return false
		}
	}
	return true
}

func preflightBackupReceipt(path string, publisher releasePublisherConfig) error {
	parent, name, err := openParent(path, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false, parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err == nil {
		_ = unix.Close(fd)
		return ErrBackupConflict
	}
	return ErrUnsafe
}

func openBackupRoot(document setup.InstallationDocument, service userObservation, publisher releasePublisherConfig) (int, error) {
	return openBackupDataChild(document, service, publisher, document.BackupRoot,
		dataDirectoryContract{path: document.BackupRoot, uid: publisher.root.uid, gid: publisher.root.gid, mode: backupDirectoryMode})
}

func openBackupDataChild(document setup.InstallationDocument, service userObservation, publisher releasePublisherConfig, target string, contract dataDirectoryContract) (int, error) {
	if !exactDataDirectoryPaths(document) || !service.Exists || target == "" || filepath.Dir(target) != document.DataRoot || filepath.Base(target) == "." {
		return -1, ErrBackupConflict
	}
	converge := convergeConfig{anchor: publisher.anchor, root: publisher.root}
	parent, name, err := openExistingDataRootParent(document.DataRoot, converge)
	if err != nil {
		return -1, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	dataRoot, exists, err := openExactDirectoryAt(parent, name, dataDirectoryContract{path: document.DataRoot,
		uid: publisher.root.uid, gid: service.GID, mode: dataRootMode})
	if err != nil || !exists {
		if err != nil {
			return -1, normalizeError(err)
		}
		return -1, ErrBackupConflict
	}
	defer unix.Close(dataRoot) //nolint:errcheck
	child, exists, err := openExactDirectoryAt(dataRoot, filepath.Base(target), contract)
	if err != nil || !exists {
		if err != nil {
			return -1, normalizeError(err)
		}
		return -1, ErrBackupConflict
	}
	return child, nil
}

func createBackupDirectory(parent int, name string, publisher releasePublisherConfig) (int, error) {
	if name == "" || filepath.Base(name) != name || strings.Contains(name, "/") {
		return -1, ErrUnsafe
	}
	if err := unix.Mkdirat(parent, name, backupDirectoryMode); err != nil {
		return -1, ErrBackupConflict
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, ErrUnavailable
	}
	if unix.Fchown(fd, publisher.root.uid, publisher.root.gid) != nil || unix.Fchmod(fd, backupDirectoryMode) != nil {
		_ = unix.Close(fd)
		return -1, ErrUnavailable
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid || uint32(stat.Mode&0o7777) != backupDirectoryMode {
		_ = unix.Close(fd)
		return -1, ErrUnavailable
	}
	if publisher.syncDirectory(fd) != nil || publisher.syncDirectory(parent) != nil {
		_ = unix.Close(fd)
		return -1, ErrUnavailable
	}
	return fd, nil
}

func createBackupPayload(stageFD int, path string, publisher releasePublisherConfig) (*os.File, error) {
	parent, name, err := openPublishRelativeParent(stageFD, path)
	if err != nil {
		return nil, ErrUnsafe
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, backupPayloadMode)
	if err != nil {
		return nil, ErrBackupConflict
	}
	if unix.Fchown(fd, publisher.root.uid, publisher.root.gid) != nil || unix.Fchmod(fd, backupPayloadMode) != nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-backup-payload")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	return file, nil
}

func validBackupDatabaseFacts(facts BackupDatabaseFacts, document setup.InstallationDocument, current *setup.ReleaseRecord, keyring *identity.CredentialKeyring, references []identity.CredentialKeyReference) bool {
	if !backupUUIDPattern.MatchString(facts.InstallationID) || current == nil || facts.SchemaVersion < current.SchemaMin || facts.SchemaVersion > current.SchemaMax ||
		!validBackupDigest(facts.MigrationDigest) || facts.CredentialGeneration < 1 || facts.ActiveKeyID != document.ActiveKeyID ||
		keyring == nil || keyring.ActiveKeyID() != facts.ActiveKeyID || len(facts.Extensions) != 2 || len(references) != len(keyring.PreviousKeyIDs())+1 {
		return false
	}
	seen := map[string]bool{}
	for _, reference := range references {
		if !backupKeyIDPattern.MatchString(reference.KeyID) || !filepath.IsAbs(reference.File) || filepath.Clean(reference.File) != reference.File || seen[reference.KeyID] || !keyring.ContainsKey(reference.KeyID) {
			return false
		}
		seen[reference.KeyID] = true
	}
	return true
}

func copyBackupAuthorityFiles(ctx context.Context, stageFD int, document setup.InstallationDocument, service userObservation, references []identity.CredentialKeyReference, files []BackupFile, config backupLinuxConfig) ([]BackupFile, error) {
	sources := []struct {
		path, destination string
		class             BackupFileClass
		parentMode        uint32
		owner             owner
		keyID             string
	}{
		{config.publisher.installation, "authority/setup.json", BackupFileSetupAuthority, configurationDirectoryMode, config.publisher.root, ""},
		{document.ReleaseStateFile, "authority/release-state.json", BackupFileReleaseState, privateDirectoryMode, config.publisher.root, ""},
		{document.LocalRootManifestFile, "authority/local-roots.json", BackupFileLocalRoots, configurationDirectoryMode, config.publisher.root, ""},
		{document.PreviousKeyManifestFile, "keys/previous-keys.json", BackupFileKeyManifest, configurationDirectoryMode, owner{uid: service.UID, gid: service.GID}, ""},
	}
	if document.LocalAI {
		sources = append(sources, struct {
			path, destination string
			class             BackupFileClass
			parentMode        uint32
			owner             owner
			keyID             string
		}{managedCPUKeyPath(document), "keys/openclip-api.key", BackupFileLocalAIToken, configurationDirectoryMode, owner{uid: service.UID, gid: service.GID}, ""})
	}
	for _, source := range sources {
		maximum := maximumBackupSmallFile
		if source.class == BackupFileLocalAIToken {
			maximum = 512
		}
		entry, err := copyBackupProtectedFile(ctx, stageFD, source.path, source.destination, source.path, source.class, source.keyID,
			source.owner, source.parentMode, maximum, config.publisher)
		if err != nil {
			return nil, err
		}
		files = append(files, entry)
	}
	ordered := append([]identity.CredentialKeyReference(nil), references...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].KeyID < ordered[j].KeyID })
	for index, reference := range ordered {
		destination := fmt.Sprintf("keys/key-%02d.key", index+1)
		entry, err := copyBackupProtectedFile(ctx, stageFD, reference.File, destination, reference.File, BackupFileCredentialKey, reference.KeyID,
			owner{uid: service.UID, gid: service.GID}, configurationDirectoryMode, maximumBackupSmallFile, config.publisher)
		if err != nil {
			return nil, err
		}
		files = append(files, entry)
	}
	return files, nil
}

func verifyCopiedBackupKeys(keyring *identity.CredentialKeyring, stageRoot string, files []BackupFile) error {
	verified := 0
	for _, entry := range files {
		if entry.Class == BackupFileLocalAIToken {
			if err := verifyBackupManagedCPUKey(filepath.Join(stageRoot, filepath.FromSlash(entry.Path))); err != nil {
				return err
			}
			continue
		}
		if entry.Class != BackupFileCredentialKey {
			continue
		}
		if keyring.VerifyKeyReference(entry.KeyID, filepath.Join(stageRoot, filepath.FromSlash(entry.Path))) != nil {
			return ErrBackupConflict
		}
		verified++
	}
	if keyring == nil || verified != len(keyring.PreviousKeyIDs())+1 {
		return ErrBackupConflict
	}
	return nil
}

func copyBackupProtectedFile(ctx context.Context, stageFD int, sourcePath, destination, restorePath string, class BackupFileClass, keyID string,
	expected owner, parentMode uint32, maximum int64, publisher releasePublisherConfig) (BackupFile, error) {
	parent, name, err := openParent(sourcePath, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false,
		parentContract{owner: publisher.root, mode: parentMode})
	if err != nil {
		return BackupFile{}, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return BackupFile{}, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	return copyBackupOpenFile(ctx, stageFD, fd, destination, restorePath, class, keyID, expected, backupPayloadMode, maximum, publisher)
}

func copyBackupOpenFile(ctx context.Context, stageFD, sourceFD int, destination, restorePath string, class BackupFileClass, keyID string,
	expected owner, expectedMode uint32, maximum int64, publisher releasePublisherConfig) (BackupFile, error) {
	var before unix.Stat_t
	if unix.Fstat(sourceFD, &before) != nil || nodeType(before.Mode) != unix.S_IFREG || int(before.Uid) != expected.uid || int(before.Gid) != expected.gid ||
		uint32(before.Mode&0o7777) != expectedMode || before.Size < 0 || before.Size > maximum || before.Ino == 0 {
		return BackupFile{}, ErrBackupConflict
	}
	destinationFile, err := createBackupPayload(stageFD, destination, publisher)
	if err != nil {
		return BackupFile{}, err
	}
	hash := sha256.New()
	readerFD, err := unix.Dup(sourceFD)
	if err != nil {
		_ = destinationFile.Close()
		return BackupFile{}, ErrUnavailable
	}
	reader := os.NewFile(uintptr(readerFD), "carlina-setup-backup-source")
	if reader == nil {
		_ = unix.Close(readerFD)
		_ = destinationFile.Close()
		return BackupFile{}, ErrUnavailable
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		_ = reader.Close()
		_ = destinationFile.Close()
		return BackupFile{}, ErrUnavailable
	}
	written, copyErr := copyBackupBytes(ctx, io.MultiWriter(destinationFile, hash), reader, before.Size)
	closeReaderErr := reader.Close()
	if copyErr != nil || closeReaderErr != nil || written != before.Size || publisher.syncFile(int(destinationFile.Fd())) != nil || destinationFile.Close() != nil {
		return BackupFile{}, ErrUnavailable
	}
	var after unix.Stat_t
	if unix.Fstat(sourceFD, &after) != nil || !sameFileVersion(before, after) {
		return BackupFile{}, ErrBackupConflict
	}
	return BackupFile{Path: destination, RestorePath: restorePath, Class: class, Mode: backupPayloadMode,
		Length: written, SHA256: hex.EncodeToString(hash.Sum(nil)), KeyID: keyID}, nil
}

func copyBackupBytes(ctx context.Context, destination io.Writer, source io.Reader, expected int64) (int64, error) {
	if expected < 0 || expected > maximumBackupFileBytes {
		return 0, ErrBackupConflict
	}
	buffer := make([]byte, 128<<10)
	defer wipeBackupBytes(buffer)
	var copied int64
	for copied < expected {
		if ctx == nil || ctx.Err() != nil {
			return copied, ErrUnavailable
		}
		want := int64(len(buffer))
		if remaining := expected - copied; remaining < want {
			want = remaining
		}
		read, err := io.ReadFull(source, buffer[:want])
		if err != nil {
			return copied, ErrUnavailable
		}
		written, err := destination.Write(buffer[:read])
		if err != nil || written != read {
			return copied, ErrUnavailable
		}
		copied += int64(written)
	}
	var extra [1]byte
	if read, err := source.Read(extra[:]); read != 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return copied, ErrBackupConflict
	}
	return copied, nil
}

func copyManagedOriginals(ctx context.Context, stageFD int, document setup.InstallationDocument, service userObservation, files []BackupFile, config backupLinuxConfig) ([]BackupFile, error) {
	sourceRoot := document.ManagedOriginalsRoot
	parent, err := openBackupDataChild(document, service, config.publisher, sourceRoot,
		dataDirectoryContract{path: sourceRoot, uid: service.UID, gid: service.GID, mode: dataChildMode})
	if err != nil {
		return nil, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	rootIdentity, err := publishIdentityForFD(parent)
	if err != nil || rootIdentity.kind != unix.S_IFDIR {
		return nil, ErrBackupConflict
	}
	return copyManagedOriginalDirectory(ctx, parent, stageFD, "managed-originals", sourceRoot, "", rootIdentity.mountID, service, files, config)
}

func copyManagedOriginalDirectory(ctx context.Context, sourceFD, stageFD int, bundleBase, restoreRoot, relative string, mountID uint64,
	service userObservation, files []BackupFile, config backupLinuxConfig) ([]BackupFile, error) {
	if len(files) > maximumBackupFiles || ctx == nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	duplicate, err := unix.Dup(sourceFD)
	if err != nil {
		return nil, ErrUnavailable
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-managed-originals-backup")
	if directory == nil {
		_ = unix.Close(duplicate)
		return nil, ErrUnavailable
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return nil, ErrUnavailable
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if ctx.Err() != nil || entry.Name() == "" || filepath.Base(entry.Name()) != entry.Name() {
			return nil, ErrUnavailable
		}
		// The local-object store owns this transient namespace. Its contents are
		// incomplete publications, not managed originals, and are always
		// regenerable/reconciled separately after restart.
		if relative == "" && entry.Name() == ".staging" {
			continue
		}
		childFD, err := unix.Openat(sourceFD, entry.Name(), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, ErrBackupConflict
		}
		identityValue, err := publishIdentityForFD(childFD)
		var childStat unix.Stat_t
		if err != nil || unix.Fstat(childFD, &childStat) != nil || identityValue.mountID != mountID || int(childStat.Uid) != service.UID || int(childStat.Gid) != service.GID {
			_ = unix.Close(childFD)
			return nil, ErrBackupConflict
		}
		childRelative := filepath.Join(relative, entry.Name())
		switch identityValue.kind {
		case unix.S_IFDIR:
			if identityValue.mode != dataChildMode {
				_ = unix.Close(childFD)
				return nil, ErrBackupConflict
			}
			bundlePath := filepath.Join(bundleBase, childRelative)
			bundleParent, bundleName, openErr := openPublishRelativeParent(stageFD, bundlePath)
			if openErr != nil {
				_ = unix.Close(childFD)
				return nil, ErrUnsafe
			}
			createdFD, createErr := createBackupDirectory(bundleParent, bundleName, config.publisher)
			_ = unix.Close(bundleParent)
			if createErr != nil {
				_ = unix.Close(childFD)
				return nil, createErr
			}
			_ = unix.Close(createdFD)
			files, err = copyManagedOriginalDirectory(ctx, childFD, stageFD, bundleBase, restoreRoot, childRelative, mountID, service, files, config)
			_ = unix.Close(childFD)
			if err != nil {
				return nil, err
			}
		case unix.S_IFREG:
			if identityValue.mode != backupPayloadMode || identityValue.size < 0 || identityValue.size > maximumManagedOriginal {
				_ = unix.Close(childFD)
				return nil, ErrBackupConflict
			}
			backupPath := filepath.Join(bundleBase, childRelative)
			restorePath := filepath.Join(restoreRoot, childRelative)
			file, copyErr := copyBackupOpenFile(ctx, stageFD, childFD, backupPath, restorePath, BackupFileManagedOriginal, "",
				owner{uid: service.UID, gid: service.GID}, backupPayloadMode, maximumManagedOriginal, config.publisher)
			_ = unix.Close(childFD)
			if copyErr != nil {
				return nil, copyErr
			}
			files = append(files, file)
			if len(files) > maximumBackupFiles {
				return nil, ErrBackupConflict
			}
		default:
			_ = unix.Close(childFD)
			return nil, ErrBackupConflict
		}
	}
	return files, nil
}

func inspectBackupPayload(stageFD int, path, restorePath string, class BackupFileClass, keyID string, publisher releasePublisherConfig) (BackupFile, error) {
	parent, name, err := openPublishRelativeParent(stageFD, path)
	if err != nil {
		return BackupFile{}, ErrUnavailable
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return BackupFile{}, ErrUnavailable
	}
	defer unix.Close(fd) //nolint:errcheck
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil || nodeType(before.Mode) != unix.S_IFREG || int(before.Uid) != publisher.root.uid || int(before.Gid) != publisher.root.gid ||
		uint32(before.Mode&0o7777) != backupPayloadMode || before.Size < 0 || before.Size > maximumBackupFileBytes {
		return BackupFile{}, ErrBackupConflict
	}
	hash, err := hashBackupFD(fd, before.Size)
	if err != nil {
		return BackupFile{}, err
	}
	var after unix.Stat_t
	if unix.Fstat(fd, &after) != nil || !sameFileVersion(before, after) {
		return BackupFile{}, ErrBackupConflict
	}
	return BackupFile{Path: path, RestorePath: restorePath, Class: class, Mode: backupPayloadMode, Length: before.Size, SHA256: hash, KeyID: keyID}, nil
}

func hashBackupFD(fd int, expected int64) (string, error) {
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
	hash := sha256.New()
	written, err := copyBackupBytes(context.Background(), hash, file, expected)
	if err != nil || written != expected {
		return "", ErrUnavailable
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeBackupDocument(stageFD int, name string, contents []byte, publisher releasePublisherConfig) error {
	file, err := createBackupPayload(stageFD, name, publisher)
	if err != nil {
		return err
	}
	if err := writeAll(file, contents); err != nil || publisher.syncFile(int(file.Fd())) != nil || file.Close() != nil || publisher.syncDirectory(stageFD) != nil {
		return ErrUnavailable
	}
	return nil
}

func writeBackupReceipt(path string, contents []byte, publisher releasePublisherConfig) error {
	parent, name, err := openParent(path, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false,
		parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, backupPayloadMode)
	if err != nil {
		return ErrBackupConflict
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-recovery-receipt")
	if file == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if unix.Fchown(fd, publisher.root.uid, publisher.root.gid) != nil || unix.Fchmod(fd, backupPayloadMode) != nil ||
		writeAll(file, contents) != nil || publisher.syncFile(fd) != nil || file.Close() != nil || publisher.syncDirectory(parent) != nil {
		_ = unix.Unlinkat(parent, name, 0)
		return ErrUnavailable
	}
	return nil
}

func cleanupBackupStage(parent, stageFD int, stageName string, publisher releasePublisherConfig) error {
	if err := removeBackupDirectoryContents(stageFD); err != nil {
		_ = unix.Close(stageFD)
		return ErrBackupPending
	}
	if err := unix.Close(stageFD); err != nil {
		return ErrBackupPending
	}
	if err := unix.Unlinkat(parent, stageName, unix.AT_REMOVEDIR); err != nil || publisher.syncDirectory(parent) != nil {
		return ErrBackupPending
	}
	return nil
}

func cleanupInterruptedBackupStages(ctx context.Context, backupRoot int, publisher releasePublisherConfig) error {
	duplicate, err := unix.Dup(backupRoot)
	if err != nil {
		return ErrBackupPending
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-setup-backup-stage-scan")
	if directory == nil {
		_ = unix.Close(duplicate)
		return ErrBackupPending
	}
	defer directory.Close() //nolint:errcheck
	const maximumBackupRootEntries = 100_000
	seen := 0
	for {
		if ctx == nil || ctx.Err() != nil {
			return ErrUnavailable
		}
		entries, readErr := directory.ReadDir(128)
		for _, entry := range entries {
			seen++
			if seen > maximumBackupRootEntries {
				return ErrBackupPending
			}
			name := entry.Name()
			if !strings.HasPrefix(name, ".backup-") || !strings.HasSuffix(name, ".stage") {
				continue
			}
			identifier := strings.TrimSuffix(strings.TrimPrefix(name, ".backup-"), ".stage")
			if !backupUUIDPattern.MatchString(identifier) {
				continue
			}
			stage, openErr := unix.Openat(backupRoot, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if openErr != nil {
				return ErrBackupPending
			}
			var stat unix.Stat_t
			if unix.Fstat(stage, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid || uint32(stat.Mode&0o7777) != backupDirectoryMode {
				_ = unix.Close(stage)
				return ErrBackupPending
			}
			if err := cleanupBackupStage(backupRoot, stage, name, publisher); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return ErrBackupPending
		}
	}
}

func removeBackupDirectoryContents(fd int) error {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return err
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-setup-backup-cleanup")
	if directory == nil {
		_ = unix.Close(duplicate)
		return unix.EIO
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return unix.EIO
	}
	for _, entry := range entries {
		if entry.Name() == "" || filepath.Base(entry.Name()) != entry.Name() {
			return unix.EIO
		}
		child, err := unix.Openat(fd, entry.Name(), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		var stat unix.Stat_t
		if unix.Fstat(child, &stat) != nil {
			_ = unix.Close(child)
			return unix.EIO
		}
		if nodeType(stat.Mode) == unix.S_IFDIR {
			if err := removeBackupDirectoryContents(child); err != nil {
				_ = unix.Close(child)
				return err
			}
			_ = unix.Close(child)
			if err := unix.Unlinkat(fd, entry.Name(), unix.AT_REMOVEDIR); err != nil {
				return err
			}
		} else if nodeType(stat.Mode) == unix.S_IFREG {
			_ = unix.Close(child)
			if err := unix.Unlinkat(fd, entry.Name(), 0); err != nil {
				return err
			}
		} else {
			_ = unix.Close(child)
			return unix.EIO
		}
	}
	return unix.Fsync(fd)
}
