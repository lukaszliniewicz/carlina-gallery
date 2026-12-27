//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"golang.org/x/sys/unix"
)

const (
	setupBackupDatabaseDestinationFD = 5
	setupBackupPGDumpCommand         = "/usr/bin/pg_dump"
	setupBackupArchiveMode           = 0o600
)

type linuxSetupBackupDatabaseRunner struct{}

func newSetupBackupDatabaseRunner() setupapply.BackupDatabaseArchiver {
	return linuxSetupBackupDatabaseRunner{}
}

func (linuxSetupBackupDatabaseRunner) ArchiveDatabase(ctx context.Context, document setup.InstallationDocument, executable, destination *os.File) (setupapply.BackupDatabaseFacts, error) {
	if ctx == nil || ctx.Err() != nil || executable == nil || destination == nil || !validSetupDatabaseInitializeDocument(document) {
		return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
	}
	identity, ok := lookupSetupDatabaseServiceIdentity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
	}
	authority, ok := openSetupDatabaseInitializeAuthority(document)
	if !ok || authority == nil {
		return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupBackupDatabaseTimeout)
	defer cancel()
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupBackupDatabaseDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupBackupDatabaseDTO)
	command := exec.CommandContext(childContext, setupDatabaseInitializeCandidateExecutablePath, "setup", "backup-database")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority, executable, destination}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: identity.uid, Gid: identity.gid, Groups: []uint32{}}}
	if command.Run() != nil || childContext.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
	}
	dto, ok := decodeSetupBackupDatabaseDTO(stdout.Bytes())
	if !ok {
		return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
	}
	return setupapply.BackupDatabaseFacts{InstallationID: dto.InstallationID, SchemaVersion: dto.SchemaVersion,
		MigrationDigest: dto.MigrationDigest, CredentialGeneration: dto.CredentialGeneration,
		ActiveKeyID: dto.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), dto.Extensions...)}, nil
}

func loadSetupBackupDatabaseDestination() (*os.File, bool) {
	fd := setupBackupDatabaseDestinationFD
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 || flags&unix.O_ACCMODE == unix.O_RDONLY {
		return nil, false
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || uint32(stat.Mode)&unix.S_IFMT != unix.S_IFREG || stat.Uid != 0 || stat.Gid != 0 ||
		uint32(stat.Mode&0o7777) != setupBackupArchiveMode || stat.Size != 0 || stat.Ino == 0 {
		return nil, false
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-backup-database")
	return file, file != nil
}

func runSetupBackupPGDump(ctx context.Context, destination *os.File, snapshotID string) error {
	if ctx == nil || ctx.Err() != nil || destination == nil || !backupDatabaseSnapshotPattern.MatchString(snapshotID) {
		return errSetupBackupDatabaseUnavailable
	}
	if _, err := destination.Seek(0, io.SeekStart); err != nil || destination.Truncate(0) != nil {
		return errSetupBackupDatabaseUnavailable
	}
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupBackupDatabaseDTO)
	command := exec.CommandContext(ctx, setupBackupPGDumpCommand, setupBackupPGDumpArguments(snapshotID)...)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", "PGAPPNAME=carlina-setup-backup"}
	command.ExtraFiles = []*os.File{destination}
	command.Stdin = nil
	command.Stdout = destination
	command.Stderr = stderr
	if command.Run() != nil || ctx.Err() != nil || stderr.Truncated() || destination.Sync() != nil {
		return errSetupBackupDatabaseUnavailable
	}
	return nil
}

func setupBackupPGDumpArguments(snapshotID string) []string {
	return []string{
		"--format=custom", "--no-owner", "--no-acl", "--no-comments", "--no-publications", "--no-security-labels",
		"--no-subscriptions", "--no-tablespaces", "--schema=carlina", "--snapshot=" + snapshotID, setupDatabaseDSN,
	}
}
