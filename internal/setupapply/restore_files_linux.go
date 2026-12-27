//go:build linux

package setupapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

type restoreManagedOriginals struct {
	dataRoot int
	stage    string
	retained string
	files    []BackupFile
}

func prepareRestoreManagedOriginals(ctx context.Context, backup authenticatedBackup, publisher releasePublisherConfig) (restoreManagedOriginals, error) {
	if !validInstalledRestoreManagedSource(backup.rootPath, backup.plan.Authority.Installation.DataRoot) {
		return restoreManagedOriginals{dataRoot: -1}, ErrRestoreConflict
	}
	return prepareRestoreManagedOriginalsWithMode(ctx, backup, publisher, false)
}

// prepareCleanRestoreManagedOriginals is private to the explicit clean-host
// coordinator. It is intentionally a separate entry point so installed-host
// restore cannot opt into direct promotion through bundle-path coincidence.
func prepareCleanRestoreManagedOriginals(ctx context.Context, backup authenticatedBackup, publisher releasePublisherConfig) (restoreManagedOriginals, error) {
	if backup.manifest.RestoreProtocol != backupRestoreProtocol ||
		!validCleanRestoreManagedSource(backup.rootPath, backup.plan.Authority.Installation.DataRoot) {
		return restoreManagedOriginals{dataRoot: -1}, ErrRestoreConflict
	}
	return prepareRestoreManagedOriginalsWithMode(ctx, backup, publisher, true)
}

func prepareRestoreManagedOriginalsWithMode(ctx context.Context, backup authenticatedBackup, publisher releasePublisherConfig,
	cleanHost bool,
) (restoreManagedOriginals, error) {
	result := restoreManagedOriginals{dataRoot: -1}
	if ctx == nil || ctx.Err() != nil || !backup.service.Exists {
		return result, ErrUnavailable
	}
	document := backup.plan.Authority.Installation
	hexID := strings.ReplaceAll(backup.manifest.BackupID, "-", "")
	result.stage = ".managed-originals.restore-" + hexID
	result.retained = "managed-originals.retained-" + hexID
	if !validRestoreManagedName(result.stage, ".managed-originals.restore-") || !validRestoreManagedName(result.retained, "managed-originals.retained-") {
		return result, ErrRestoreConflict
	}
	for _, entry := range backup.manifest.Files {
		if entry.Class == BackupFileManagedOriginal {
			result.files = append(result.files, entry)
		}
	}
	sort.Slice(result.files, func(i, j int) bool { return result.files[i].Path < result.files[j].Path })
	parent, name, err := openExistingDataRootParent(document.DataRoot, convergeConfig{anchor: publisher.anchor, root: publisher.root})
	if err != nil {
		return result, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	dataRoot, exists, err := openExactDirectoryAt(parent, name, dataDirectoryContract{path: document.DataRoot,
		uid: publisher.root.uid, gid: backup.service.GID, mode: dataRootMode})
	if err != nil || !exists {
		return result, ErrRestoreConflict
	}
	result.dataRoot = dataRoot
	stage, stageExists, err := openRestoreManagedStageDirectory(dataRoot, result.stage, backup.service, publisher)
	if err != nil {
		result.close()
		return result, err
	}
	current, currentExists, currentErr := openRestoreManagedDirectory(dataRoot, filepath.Base(document.ManagedOriginalsRoot), backup.service)
	retained, retainedExists, retainedErr := openRestoreManagedDirectory(dataRoot, result.retained, backup.service)
	if currentErr != nil || retainedErr != nil {
		closeRestoreManaged(stage, current, retained)
		result.close()
		return result, ErrRestoreConflict
	}
	switch {
	case stageExists && currentExists && !retainedExists:
		if cleanHost {
			empty, emptyErr := restoreManagedDirectoryEmpty(current)
			if emptyErr != nil {
				closeRestoreManaged(stage, current, retained)
				result.close()
				return result, emptyErr
			}
			if !empty {
				closeRestoreManaged(stage, current, retained)
				result.close()
				return result, ErrRestoreConflict
			}
		}
		// The installed-host stage is always kept beside the still-live current
		// tree until promotion can first retain that tree.
		closeRestoreManaged(current, retained)
		defer unix.Close(stage) //nolint:errcheck
		if err := readyRestoreManagedStage(ctx, backup, result.files, stage, dataRoot, publisher); err != nil {
			result.close()
			return result, err
		}
		return result, nil
	case stageExists && !currentExists && !retainedExists && cleanHost:
		// A clean host has neither a current nor retained tree. Its deterministic
		// stage is prepared exactly like the installed-host stage, but it will be
		// promoted directly below. The current-present shape remains the existing
		// host's no-loss path.
		closeRestoreManaged(current, retained)
		defer unix.Close(stage) //nolint:errcheck
		if err := readyRestoreManagedStage(ctx, backup, result.files, stage, dataRoot, publisher); err != nil {
			result.close()
			return result, err
		}
		return result, nil
	case stageExists && !currentExists && retainedExists && !cleanHost:
		// An installed-host retry has already moved current aside. Only this
		// topology may finish the staged replacement into the retained slot.
		closeRestoreManaged(current, retained)
		defer unix.Close(stage) //nolint:errcheck
		if err := readyRestoreManagedStage(ctx, backup, result.files, stage, dataRoot, publisher); err != nil {
			result.close()
			return result, err
		}
		return result, nil
	case !stageExists && currentExists && retainedExists && !cleanHost:
		defer closeRestoreManaged(current, retained)
		if verifyRestoreManagedTree(ctx, current, result.files, backup.service, true) != nil ||
			publisher.syncDirectory(current) != nil || publisher.syncDirectory(dataRoot) != nil {
			result.close()
			return result, ErrRestorePending
		}
		return result, nil
	case !stageExists && currentExists && !retainedExists && cleanHost:
		// A clean-host promotion finishes with current only. Recognise it only
		// when the exact manifest-bound tree is present; a different installed
		// tree still follows the legacy current -> retained -> stage sequence.
		verifyErr := verifyRestoreManagedTree(ctx, current, result.files, backup.service, true)
		if verifyErr == nil {
			defer unix.Close(current) //nolint:errcheck
			closeRestoreManaged(stage, retained)
			if publisher.syncDirectory(current) != nil || publisher.syncDirectory(dataRoot) != nil {
				result.close()
				return result, ErrRestorePending
			}
			return result, nil
		}
		if errors.Is(verifyErr, ErrUnavailable) {
			closeRestoreManaged(current, stage, retained)
			result.close()
			return result, ErrRestorePending
		}
		empty, emptyErr := restoreManagedDirectoryEmpty(current)
		closeRestoreManaged(current, stage, retained)
		if emptyErr != nil {
			result.close()
			return result, emptyErr
		}
		if !empty {
			result.close()
			return result, ErrRestoreConflict
		}
	case stageExists || retainedExists || (!currentExists && !cleanHost):
		closeRestoreManaged(stage, current, retained)
		result.close()
		return result, ErrRestoreConflict
	}
	closeRestoreManaged(stage, current, retained)
	if err := unix.Mkdirat(dataRoot, result.stage, dataChildMode); err != nil {
		result.close()
		return result, ErrRestorePending
	}
	stage, err = unix.Openat(dataRoot, result.stage, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		result.close()
		return result, ErrRestorePending
	}
	defer unix.Close(stage) //nolint:errcheck
	if unix.Fchown(stage, backup.service.UID, backup.service.GID) != nil || unix.Fchmod(stage, dataChildMode) != nil ||
		publisher.syncDirectory(stage) != nil || publisher.syncDirectory(dataRoot) != nil {
		result.close()
		return result, ErrRestorePending
	}
	if err := convergeRestoreManagedStage(ctx, backup, stage, result.files, backup.service, publisher); err != nil {
		result.close()
		return result, err
	}
	if publisher.syncDirectory(stage) != nil || publisher.syncDirectory(dataRoot) != nil {
		result.close()
		return result, ErrRestorePending
	}
	return result, nil
}

func promoteRestoreManagedOriginals(ctx context.Context, backup authenticatedBackup, prepared restoreManagedOriginals, publisher releasePublisherConfig) error {
	if !validInstalledRestoreManagedSource(backup.rootPath, backup.plan.Authority.Installation.DataRoot) {
		prepared.close()
		return ErrRestoreConflict
	}
	return promoteRestoreManagedOriginalsWithMode(ctx, backup, prepared, publisher, false)
}

// promoteCleanRestoreManagedOriginals is private to the explicit clean-host
// coordinator and only accepts a protocol-2, externally transported source.
func promoteCleanRestoreManagedOriginals(ctx context.Context, backup authenticatedBackup, prepared restoreManagedOriginals,
	publisher releasePublisherConfig,
) error {
	if backup.manifest.RestoreProtocol != backupRestoreProtocol ||
		!validCleanRestoreManagedSource(backup.rootPath, backup.plan.Authority.Installation.DataRoot) {
		prepared.close()
		return ErrRestoreConflict
	}
	return promoteRestoreManagedOriginalsWithMode(ctx, backup, prepared, publisher, true)
}

func promoteRestoreManagedOriginalsWithMode(ctx context.Context, backup authenticatedBackup, prepared restoreManagedOriginals,
	publisher releasePublisherConfig, cleanHost bool,
) error {
	defer prepared.close()
	if ctx == nil || ctx.Err() != nil || prepared.dataRoot < 0 {
		return ErrUnavailable
	}
	currentName := filepath.Base(backup.plan.Authority.Installation.ManagedOriginalsRoot)
	for step := 0; step < 3; step++ {
		current, currentExists, err := openRestoreManagedDirectory(prepared.dataRoot, currentName, backup.service)
		if err != nil {
			return err
		}
		stage, stageExists, err := openRestoreManagedDirectory(prepared.dataRoot, prepared.stage, backup.service)
		if err != nil {
			closeRestoreManaged(current)
			return err
		}
		retained, retainedExists, err := openRestoreManagedDirectory(prepared.dataRoot, prepared.retained, backup.service)
		if err != nil {
			closeRestoreManaged(current, stage)
			return err
		}
		switch {
		case currentExists && stageExists && !retainedExists:
			if cleanHost {
				empty, emptyErr := restoreManagedDirectoryEmpty(current)
				if emptyErr != nil {
					closeRestoreManaged(current, stage, retained)
					return emptyErr
				}
				if !empty {
					closeRestoreManaged(current, stage, retained)
					return ErrRestoreConflict
				}
				if err := promoteCleanRestoreManagedStage(ctx, stage, prepared, backup.service, publisher); err != nil {
					closeRestoreManaged(current, stage, retained)
					return err
				}
				closeRestoreManaged(current, stage, retained)
				if publisher.renameReplace(prepared.dataRoot, prepared.stage, prepared.dataRoot, currentName) != nil ||
					publisher.syncDirectory(prepared.dataRoot) != nil {
					return ErrRestorePending
				}
				continue
			}
			closeRestoreManaged(current, stage, retained)
			if publisher.renameReplace(prepared.dataRoot, currentName, prepared.dataRoot, prepared.retained) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
				return ErrRestorePending
			}
			continue
		case !currentExists && stageExists && !retainedExists && cleanHost:
			// Clean hosts have no live tree to preserve. Do not create a retained
			// directory merely to resemble the installed-host recovery topology:
			// verify the deterministic stage immediately before publication, then
			// make its rename durable and verify the resulting canonical tree on
			// the next loop iteration.
			if err := promoteCleanRestoreManagedStage(ctx, stage, prepared, backup.service, publisher); err != nil {
				closeRestoreManaged(current, stage, retained)
				return err
			}
			closeRestoreManaged(current, stage, retained)
			if publisher.renameReplace(prepared.dataRoot, prepared.stage, prepared.dataRoot, currentName) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
				return ErrRestorePending
			}
			continue
		case !currentExists && stageExists && retainedExists && !cleanHost:
			closeRestoreManaged(current, stage, retained)
			if publisher.renameReplace(prepared.dataRoot, prepared.stage, prepared.dataRoot, currentName) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
				return ErrRestorePending
			}
			continue
		case currentExists && !stageExists && retainedExists && !cleanHost:
			closeRestoreManaged(stage, retained)
			defer unix.Close(current) //nolint:errcheck
			if err := verifyRestoreManagedTree(ctx, current, prepared.files, backup.service, true); err != nil || publisher.syncDirectory(current) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
				return ErrRestorePending
			}
			return nil
		case currentExists && !stageExists && !retainedExists && cleanHost:
			closeRestoreManaged(stage, retained)
			defer unix.Close(current) //nolint:errcheck
			if err := verifyRestoreManagedTree(ctx, current, prepared.files, backup.service, true); err != nil {
				return err
			}
			if publisher.syncDirectory(current) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
				return ErrRestorePending
			}
			return nil
		default:
			closeRestoreManaged(current, stage, retained)
			return ErrRestoreConflict
		}
	}
	return ErrRestorePending
}

func validInstalledRestoreManagedSource(rootPath, dataRoot string) bool {
	return rootPath != "" && dataRoot != "" && filepath.IsAbs(rootPath) && filepath.IsAbs(dataRoot) &&
		filepath.Clean(rootPath) == rootPath && filepath.Clean(dataRoot) == dataRoot &&
		lexicalPublishOverlap(rootPath, dataRoot)
}

func validCleanRestoreManagedSource(rootPath, dataRoot string) bool {
	return rootPath != "" && dataRoot != "" && filepath.IsAbs(rootPath) && filepath.IsAbs(dataRoot) &&
		filepath.Clean(rootPath) == rootPath && filepath.Clean(dataRoot) == dataRoot &&
		!lexicalPublishOverlap(rootPath, dataRoot)
}

func readyRestoreManagedStage(ctx context.Context, backup authenticatedBackup, files []BackupFile, stage, dataRoot int,
	publisher releasePublisherConfig,
) error {
	if err := convergeRestoreManagedDirectoryMetadata(stage, dataRoot, backup.service, publisher); err != nil {
		return err
	}
	if err := convergeRestoreManagedStage(ctx, backup, stage, files, backup.service, publisher); err != nil {
		return err
	}
	if publisher.syncDirectory(stage) != nil || publisher.syncDirectory(dataRoot) != nil {
		return ErrRestorePending
	}
	return nil
}

func promoteCleanRestoreManagedStage(ctx context.Context, stage int, prepared restoreManagedOriginals, service userObservation,
	publisher releasePublisherConfig,
) error {
	if err := verifyRestoreManagedTree(ctx, stage, prepared.files, service, true); err != nil {
		return err
	}
	if publisher.syncDirectory(stage) != nil || publisher.syncDirectory(prepared.dataRoot) != nil {
		return ErrRestorePending
	}
	return nil
}

func restoreManagedDirectoryEmpty(root int) (bool, error) {
	duplicate, err := unix.Openat(root, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, ErrUnavailable
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-restore-managed-empty")
	if directory == nil {
		_ = unix.Close(duplicate)
		return false, ErrUnavailable
	}
	defer directory.Close() //nolint:errcheck
	entries, readErr := directory.ReadDir(1)
	if errors.Is(readErr, io.EOF) && len(entries) == 0 {
		return true, nil
	}
	if readErr == nil && len(entries) > 0 {
		return false, nil
	}
	return false, ErrUnavailable
}

func (value *restoreManagedOriginals) close() {
	if value != nil && value.dataRoot >= 0 {
		_ = unix.Close(value.dataRoot)
		value.dataRoot = -1
	}
}

func openRestoreManagedDirectory(parent int, name string, service userObservation) (int, bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, ErrRestoreConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != service.UID || int(stat.Gid) != service.GID ||
		uint32(stat.Mode&0o7777) != dataChildMode {
		_ = unix.Close(fd)
		return -1, false, ErrRestoreConflict
	}
	return fd, true, nil
}

func openRestoreManagedStageDirectory(parent int, name string, service userObservation, publisher releasePublisherConfig) (int, bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, ErrRestoreConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR ||
		!restoreManagedOwnerAllowed(stat, service, publisher.root) {
		_ = unix.Close(fd)
		return -1, false, ErrRestoreConflict
	}
	return fd, true, nil
}

func convergeRestoreManagedDirectoryMetadata(fd, parent int, service userObservation, publisher releasePublisherConfig) error {
	if unix.Fchown(fd, service.UID, service.GID) != nil || unix.Fchmod(fd, dataChildMode) != nil ||
		publisher.syncDirectory(fd) != nil || publisher.syncDirectory(parent) != nil {
		return ErrRestorePending
	}
	return nil
}

func restoreManagedOwnerAllowed(stat unix.Stat_t, service userObservation, root owner) bool {
	return (int(stat.Uid) == service.UID && int(stat.Gid) == service.GID) ||
		(int(stat.Uid) == root.uid && int(stat.Gid) == root.gid)
}

func createRestoreManagedDirectory(root int, relative string, service userObservation, publisher releasePublisherConfig) error {
	components := strings.Split(relative, "/")
	current, err := unix.Dup(root)
	if err != nil {
		return ErrUnavailable
	}
	for _, component := range components {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(current)
			return ErrRestoreConflict
		}
		next, openErr := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(openErr, unix.ENOENT) {
			if unix.Mkdirat(current, component, dataChildMode) != nil {
				_ = unix.Close(current)
				return ErrRestorePending
			}
			next, openErr = unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if openErr != nil || unix.Fchown(next, service.UID, service.GID) != nil || unix.Fchmod(next, dataChildMode) != nil ||
				publisher.syncDirectory(next) != nil || publisher.syncDirectory(current) != nil {
				if next >= 0 {
					_ = unix.Close(next)
				}
				_ = unix.Close(current)
				return ErrRestorePending
			}
		} else if openErr != nil {
			_ = unix.Close(current)
			return ErrRestoreConflict
		}
		var stat unix.Stat_t
		if unix.Fstat(next, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR || !restoreManagedOwnerAllowed(stat, service, publisher.root) {
			_ = unix.Close(next)
			_ = unix.Close(current)
			return ErrRestoreConflict
		}
		if unix.Fchown(next, service.UID, service.GID) != nil || unix.Fchmod(next, dataChildMode) != nil {
			_ = unix.Close(next)
			_ = unix.Close(current)
			return ErrRestorePending
		}
		// Re-sync exact existing nodes as well as newly created ones. This makes a
		// retry close any ambiguity from a prior child- or parent-fsync failure.
		if publisher.syncDirectory(next) != nil || publisher.syncDirectory(current) != nil {
			_ = unix.Close(next)
			_ = unix.Close(current)
			return ErrRestorePending
		}
		_ = unix.Close(current)
		current = next
	}
	if err := unix.Close(current); err != nil {
		return ErrUnavailable
	}
	return nil
}

func convergeRestoreManagedStage(ctx context.Context, backup authenticatedBackup, stage int, files []BackupFile, service userObservation,
	publisher releasePublisherConfig) error {
	if err := createRestoreManagedDirectory(stage, ".staging", service, publisher); err != nil {
		return err
	}
	for _, entry := range files {
		if err := copyRestoreManagedFile(ctx, backup, stage, entry, service, publisher); err != nil {
			return err
		}
	}
	return verifyRestoreManagedTree(ctx, stage, files, service, true)
}

func copyRestoreManagedFile(ctx context.Context, backup authenticatedBackup, stage int, entry BackupFile, service userObservation,
	publisher releasePublisherConfig) error {
	const prefix = "managed-originals/"
	if !strings.HasPrefix(entry.Path, prefix) || entry.Length < 0 || entry.Length > maximumManagedOriginal {
		return ErrRestoreConflict
	}
	relative := strings.TrimPrefix(entry.Path, prefix)
	if path.Clean(relative) != relative || path.IsAbs(relative) || relative == ".staging" || strings.HasPrefix(relative, ".staging/") {
		return ErrRestoreConflict
	}
	if parent := path.Dir(relative); parent != "." {
		if err := createRestoreManagedDirectory(stage, parent, service, publisher); err != nil {
			return err
		}
	}
	sourceParent, sourceName, err := openPublishRelativeParent(backup.root, entry.Path)
	if err != nil {
		return ErrRestoreConflict
	}
	defer unix.Close(sourceParent) //nolint:errcheck
	sourceRead, err := unix.Openat(sourceParent, sourceName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrRestoreConflict
	}
	sourceFile := os.NewFile(uintptr(sourceRead), "carlina-restore-managed-source")
	if sourceFile == nil {
		_ = unix.Close(sourceRead)
		return ErrUnavailable
	}
	defer sourceFile.Close() //nolint:errcheck
	var sourceStat unix.Stat_t
	if unix.Fstat(sourceRead, &sourceStat) != nil || nodeType(sourceStat.Mode) != unix.S_IFREG || int(sourceStat.Uid) != publisher.root.uid ||
		int(sourceStat.Gid) != publisher.root.gid || uint32(sourceStat.Mode&0o7777) != backupPayloadMode || sourceStat.Size != entry.Length {
		return ErrRestoreConflict
	}
	parent, name, err := openPublishRelativeParent(stage, relative)
	if err != nil {
		return ErrRestoreConflict
	}
	defer unix.Close(parent) //nolint:errcheck
	exact, err := reconcileRestoreManagedDestination(ctx, parent, name, entry, service, publisher)
	if err != nil {
		return err
	}
	if exact {
		return nil
	}
	destination, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, backupPayloadMode)
	if err != nil {
		return ErrRestorePending
	}
	destinationFile := os.NewFile(uintptr(destination), "carlina-restore-managed-original")
	if destinationFile == nil {
		_ = unix.Close(destination)
		return ErrUnavailable
	}
	defer destinationFile.Close() //nolint:errcheck
	if unix.Fchown(destination, service.UID, service.GID) != nil || unix.Fchmod(destination, backupPayloadMode) != nil {
		return ErrRestorePending
	}
	digest := sha256.New()
	written, err := copyBackupBytes(ctx, io.MultiWriter(destinationFile, digest), sourceFile, entry.Length)
	if err != nil || written != entry.Length || hex.EncodeToString(digest.Sum(nil)) != entry.SHA256 || publisher.syncFile(destination) != nil ||
		publisher.syncDirectory(parent) != nil {
		return ErrRestorePending
	}
	return nil
}

func reconcileRestoreManagedDestination(ctx context.Context, parent int, name string, entry BackupFile, service userObservation,
	publisher releasePublisherConfig) (bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, ErrRestoreConflict
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	if statErr == nil && nodeType(stat.Mode) == unix.S_IFREG && int(stat.Uid) == service.UID && int(stat.Gid) == service.GID &&
		uint32(stat.Mode&0o7777) == backupPayloadMode && stat.Size == entry.Length {
		digest, digestErr := hashBackupFDContext(ctx, fd, entry.Length)
		if digestErr == nil && digest == entry.SHA256 {
			syncErr := publisher.syncFile(fd)
			_ = unix.Close(fd)
			if syncErr != nil || publisher.syncDirectory(parent) != nil {
				return false, ErrRestorePending
			}
			return true, nil
		}
	}
	removable := statErr == nil && nodeType(stat.Mode) == unix.S_IFREG &&
		((int(stat.Uid) == service.UID && int(stat.Gid) == service.GID) || (int(stat.Uid) == publisher.root.uid && int(stat.Gid) == publisher.root.gid))
	_ = unix.Close(fd)
	if !removable {
		return false, ErrRestoreConflict
	}
	// The deterministic stage is private restore scratch space. Removing only
	// this manifest-bound regular-file path is safe and lets a retry repair a
	// crash or I/O failure that left a partial publication.
	if unix.Unlinkat(parent, name, 0) != nil || publisher.syncDirectory(parent) != nil {
		return false, ErrRestorePending
	}
	return false, nil
}

func verifyRestoreManagedTree(ctx context.Context, root int, files []BackupFile, service userObservation, requireStaging bool) error {
	wantFiles := make(map[string]BackupFile, len(files))
	wantDirs := map[string]bool{}
	if requireStaging {
		wantDirs[".staging"] = false
	}
	for _, entry := range files {
		relative := strings.TrimPrefix(entry.Path, "managed-originals/")
		wantFiles[relative] = entry
		for parent := path.Dir(relative); parent != "."; parent = path.Dir(parent) {
			wantDirs[parent] = false
		}
	}
	seenFiles := make(map[string]bool, len(files))
	if err := walkRestoreManagedTree(ctx, root, "", wantFiles, wantDirs, seenFiles, service); err != nil {
		return err
	}
	if len(seenFiles) != len(wantFiles) {
		return ErrRestoreConflict
	}
	for _, seen := range wantDirs {
		if !seen {
			return ErrRestoreConflict
		}
	}
	return nil
}

func walkRestoreManagedTree(ctx context.Context, root int, relative string, wantFiles map[string]BackupFile, wantDirs map[string]bool,
	seenFiles map[string]bool, service userObservation) error {
	// Dup shares a directory's seek offset with the original descriptor. The
	// restore builder has just created children through root, so a shared offset
	// can make a subsequent verification appear empty. Open a fresh file
	// description instead so every verification starts at offset zero.
	duplicate, err := unix.Openat(root, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(duplicate), "carlina-restore-managed-verify")
	if directory == nil {
		_ = unix.Close(duplicate)
		return ErrUnavailable
	}
	defer directory.Close() //nolint:errcheck
	for {
		entries, readErr := directory.ReadDir(128)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return ErrUnavailable
		}
		for _, entry := range entries {
			if ctx == nil || ctx.Err() != nil {
				return ErrUnavailable
			}
			childPath := entry.Name()
			if relative != "" {
				childPath = path.Join(relative, entry.Name())
			}
			fd, err := unix.Openat(root, entry.Name(), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if err != nil {
				return ErrRestoreConflict
			}
			var stat unix.Stat_t
			if unix.Fstat(fd, &stat) != nil || int(stat.Uid) != service.UID || int(stat.Gid) != service.GID {
				_ = unix.Close(fd)
				return ErrRestoreConflict
			}
			switch nodeType(stat.Mode) {
			case unix.S_IFDIR:
				if _, ok := wantDirs[childPath]; !ok || uint32(stat.Mode&0o7777) != dataChildMode {
					_ = unix.Close(fd)
					return ErrRestoreConflict
				}
				wantDirs[childPath] = true
				if err := walkRestoreManagedTree(ctx, fd, childPath, wantFiles, wantDirs, seenFiles, service); err != nil {
					_ = unix.Close(fd)
					return err
				}
			case unix.S_IFREG:
				want, ok := wantFiles[childPath]
				if !ok || seenFiles[childPath] || uint32(stat.Mode&0o7777) != backupPayloadMode || stat.Size != want.Length {
					_ = unix.Close(fd)
					return ErrRestoreConflict
				}
				digest, digestErr := hashBackupFDContext(ctx, fd, want.Length)
				if digestErr != nil || digest != want.SHA256 {
					_ = unix.Close(fd)
					return ErrRestoreConflict
				}
				seenFiles[childPath] = true
			default:
				_ = unix.Close(fd)
				return ErrRestoreConflict
			}
			_ = unix.Close(fd)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return nil
}

func validRestoreManagedName(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+32 || filepath.Base(value) != value {
		return false
	}
	for _, character := range strings.TrimPrefix(value, prefix) {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func closeRestoreManaged(files ...int) {
	for _, file := range files {
		if file >= 0 {
			_ = unix.Close(file)
		}
	}
}
