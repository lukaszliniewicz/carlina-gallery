//go:build linux

package setupapply

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

type restorePreparationConfig struct {
	inspection backupInspectionConfig
	restorer   BackupDatabaseRestorer
}

// PrepareInstalledRestoreDatabase authenticates one installed backup and
// restores its database into the deterministic staging database. It verifies
// the restored schema, authority and every retained credential envelope, but
// deliberately does not promote or delete any database.
func PrepareInstalledRestoreDatabase(ctx context.Context, bundlePath, receiptPath string, restorer BackupDatabaseRestorer) (RestoreDatabaseResult, error) {
	return prepareInstalledRestoreDatabaseWithConfig(ctx, bundlePath, receiptPath, restorePreparationConfig{
		inspection: productionBackupInspectionConfig(), restorer: restorer,
	})
}

func prepareInstalledRestoreDatabaseWithConfig(ctx context.Context, bundlePath, receiptPath string, config restorePreparationConfig) (RestoreDatabaseResult, error) {
	if config.restorer == nil {
		return RestoreDatabaseResult{}, ErrUnavailable
	}
	backup, cleanup, err := authenticateInstalledBackup(ctx, bundlePath, receiptPath, config.inspection)
	if err != nil {
		return RestoreDatabaseResult{}, err
	}
	defer cleanup()
	if backup.release == nil {
		return RestoreDatabaseResult{}, ErrRestoreConflict
	}
	executable, err := openVerifiedBootstrapProofExecutable(ctx, backup.plan, backup.release, bootstrapProofConfig{publisher: config.inspection.publisher})
	if err != nil {
		return RestoreDatabaseResult{}, ErrRestoreConflict
	}
	defer executable.Close() //nolint:errcheck
	archive, err := openAuthenticatedBackupDatabase(ctx, backup, config.inspection.publisher.root)
	if err != nil {
		return RestoreDatabaseResult{}, err
	}
	defer archive.Close() //nolint:errcheck
	result, err := config.restorer.RestoreDatabase(ctx, backup.plan.Authority.Installation, executable, archive, backup.manifest)
	if err != nil {
		return RestoreDatabaseResult{}, err
	}
	if (result.Status != RestoreDatabasePrepared && result.Status != RestoreDatabaseUnchanged) || !restoreFactsMatchBackup(result.Facts, backup.manifest) {
		return RestoreDatabaseResult{}, ErrRestorePending
	}
	return result, nil
}

func openAuthenticatedBackupDatabase(ctx context.Context, backup authenticatedBackup, expected owner) (*os.File, error) {
	return openAuthenticatedRestoreBackupDatabase(ctx, backup.root, 0, backup.manifest, expected)
}

// openAuthenticatedRestoreBackupDatabase is the descriptor-only archive
// opener shared by installed and clean-host recovery. Callers receive no path
// capability: the archive is resolved below the already authenticated bundle
// descriptor, and the exact manifest entry is re-hashed before it is handed to
// the database helper.
func openAuthenticatedRestoreBackupDatabase(ctx context.Context, rootFD int, rootMountID uint64, manifest BackupManifest, expected owner) (*os.File, error) {
	var entry *BackupFile
	for index := range manifest.Files {
		if manifest.Files[index].Class == BackupFileDatabase {
			entry = &manifest.Files[index]
			break
		}
	}
	if entry == nil {
		return nil, ErrRestoreConflict
	}
	if rootFD < 0 {
		return nil, ErrRestoreConflict
	}
	parent, name, err := openPublishRelativeParent(rootFD, entry.Path)
	if err != nil {
		return nil, ErrRestoreConflict
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrRestoreConflict
	}
	identityValue, err := publishIdentityForFD(fd)
	var stat unix.Stat_t
	if err != nil || unix.Fstat(fd, &stat) != nil || identityValue.kind != unix.S_IFREG || identityValue.mode != backupPayloadMode ||
		identityValue.size != entry.Length || (rootMountID != 0 && identityValue.mountID != rootMountID) || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		_ = unix.Close(fd)
		return nil, ErrRestoreConflict
	}
	digest, err := hashBackupFDContext(ctx, fd, entry.Length)
	if err != nil || digest != entry.SHA256 {
		_ = unix.Close(fd)
		return nil, ErrRestoreConflict
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-restore-archive")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	return file, nil
}

func restoreFactsMatchBackup(facts RestoreDatabaseFacts, manifest BackupManifest) bool {
	if facts.InstallationID != manifest.InstallationID || facts.SchemaVersion != manifest.SchemaVersion || facts.MigrationDigest != manifest.MigrationDigest ||
		facts.CredentialGeneration != manifest.CredentialGeneration || facts.ActiveKeyID != manifest.ActiveKeyID || facts.VerifiedEnvelopeCount < 0 ||
		len(facts.Extensions) != len(manifest.Extensions) {
		return false
	}
	for index := range facts.Extensions {
		if facts.Extensions[index] != manifest.Extensions[index] {
			return false
		}
	}
	return true
}
