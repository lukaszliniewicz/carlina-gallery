//go:build linux

package setupapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func installManagedCPU(ctx context.Context) (InitialApplyStageStatus, error) {
	result, err := cpuinstall.Install(ctx)
	if err != nil {
		return InitialApplyStageNotApplicable, ErrUnavailable
	}
	switch result.Status {
	case "installed":
		return InitialApplyStageCompleted, nil
	case "unchanged":
		return InitialApplyStageUnchanged, nil
	default:
		return InitialApplyStageNotApplicable, ErrUnavailable
	}
}

// The production document fixes this directory to /etc/carlina-gallery.
// Private descriptor fixtures remap the same configuration anchor.
func managedCPUKeyPath(document setup.InstallationDocument) string {
	return filepath.Join(filepath.Dir(document.ActiveKeyFile), filepath.Base(setup.ManagedCPUKeyFile))
}

func managedCPUBackupEntry(manifest BackupManifest) (BackupFile, bool) {
	var entry BackupFile
	for _, file := range manifest.Files {
		if file.Class == BackupFileLocalAIToken {
			if entry.Path != "" {
				return BackupFile{}, false
			}
			entry = file
		}
	}
	return entry, entry.Path != "" && validBackupFile(entry)
}

func verifyBackupManagedCPUKey(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrBackupConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFREG || stat.Mode&0o7777 != 0o600 || stat.Size < 48 || stat.Size > 512 {
		return ErrBackupConflict
	}
	contents, err := readExactFD(fd, int(stat.Size))
	defer wipeBackupBytes(contents)
	var after unix.Stat_t
	if err != nil || !validManagedCPUKey(contents) || unix.Fstat(fd, &after) != nil || !sameFileVersion(stat, after) {
		return ErrBackupConflict
	}
	return nil
}

func restoreManagedCPUKey(ctx context.Context, backup authenticatedBackup, publisher releasePublisherConfig) error {
	if !backup.plan.Authority.Installation.LocalAI {
		return nil
	}
	entry, ok := managedCPUBackupEntry(backup.manifest)
	if !ok {
		return ErrBackupConflict
	}
	identity, err := publishIdentityForFD(backup.root)
	if err != nil {
		return ErrBackupConflict
	}
	contents, err := readBackupSmallFile(ctx, publishSourceRoot{fd: backup.root, mountID: identity.mountID}, entry.Path, 512, publisher.root)
	if err != nil {
		return ErrBackupConflict
	}
	defer wipeBackupBytes(contents)
	digest := sha256.Sum256(contents)
	if !validManagedCPUKey(contents) || int64(len(contents)) != entry.Length || hex.EncodeToString(digest[:]) != entry.SHA256 {
		return ErrBackupConflict
	}
	key := productionKeyMaterialConfig()
	key.anchor = publisher.anchor
	key.root = publisher.root
	key.syncFile = publisher.syncFile
	key.syncDir = publisher.syncDirectory
	return convergeCleanRestoreKeyTarget(ctx, entry.RestorePath, contents, false, backup.service, cleanRestoreAuthorityConfig{key: key})
}

func managedCPUAbsent() error {
	if cpuinstall.VerifyRemoved(context.Background()) == nil {
		return nil
	}
	return ErrConflict
}

func verifyManagedCPUKey(document setup.InstallationDocument) error {
	config := productionKeyMaterialConfig()
	service, err := requireExistingServiceIdentity(config)
	if err != nil {
		return ErrUnavailable
	}
	parent, name, err := openParent(setup.ManagedCPUKeyFile, applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: configurationDirectoryMode})
	if err != nil {
		return ErrConflict
	}
	defer unix.Close(parent) //nolint:errcheck
	exists, err := inspectKeyMaterialTarget(parent, keyMaterialTarget{name: name, bearer: true}, service)
	if err != nil || !exists || managedCPUKeyPath(document) != setup.ManagedCPUKeyFile {
		return ErrConflict
	}
	return nil
}
