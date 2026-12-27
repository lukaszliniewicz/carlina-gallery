package setupapply

import (
	"context"
	"errors"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

var (
	ErrBackupConflict = errors.New("setup backup conflicts with installed state")
	ErrBackupPending  = errors.New("setup backup requires recovery")
)

type BackupDatabaseFacts struct {
	InstallationID       string
	SchemaVersion        uint32
	MigrationDigest      string
	CredentialGeneration int64
	ActiveKeyID          string
	Extensions           []BackupExtension
}

// BackupDatabaseArchiver is the one service-identity bridge used by root-held
// setup backup. Implementations must bind themselves to the installed authority
// and verified executable, write one PostgreSQL custom archive to destination,
// and return only the fixed facts needed by the authenticated manifest.
type BackupDatabaseArchiver interface {
	ArchiveDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File) (BackupDatabaseFacts, error)
}

type BackupStageStatus string

const (
	BackupStageNotApplicable BackupStageStatus = "not_applicable"
	BackupStageCompleted     BackupStageStatus = "completed"
)

// BackupResult is deliberately path-free. The caller already supplied the
// receipt destination; BackupID names the fixed bundle below protected
// BackupRoot without disclosing host layout through an API-like projection.
type BackupResult struct {
	BackupID  string
	Database  BackupStageStatus
	Files     BackupStageStatus
	Manifest  BackupStageStatus
	Receipt   BackupStageStatus
	Lifecycle BackupStageStatus
}

// BackupInstalled creates one authenticated, no-clobber protected backup of
// the accepted installation. It never includes derivatives or mutates release,
// database, key, source, or user authority.
func BackupInstalled(ctx context.Context, receiptPath string, archiver BackupDatabaseArchiver) (BackupResult, error) {
	return backupInstalled(ctx, receiptPath, archiver)
}
