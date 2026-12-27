package setupapply

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

var (
	ErrRestoreConflict = errors.New("setup restore conflicts with installed state")
	ErrRestorePending  = errors.New("setup restore requires recovery")
)

type RestoreDatabaseFacts struct {
	InstallationID        string
	SchemaVersion         uint32
	MigrationDigest       string
	CredentialGeneration  int64
	ActiveKeyID           string
	Extensions            []BackupExtension
	VerifiedEnvelopeCount int64
}

type RestoreDatabaseStatus string

const (
	RestoreDatabasePrepared  RestoreDatabaseStatus = "prepared"
	RestoreDatabaseUnchanged RestoreDatabaseStatus = "unchanged"
)

type RestoreDatabaseResult struct {
	Status RestoreDatabaseStatus
	Facts  RestoreDatabaseFacts
}

type RestoreDatabasePromotionStatus string

const (
	RestoreDatabasePromoted  RestoreDatabasePromotionStatus = "promoted"
	RestoreDatabaseActivated RestoreDatabasePromotionStatus = "unchanged"
)

type RestoreDatabasePromotionResult struct {
	Status RestoreDatabasePromotionStatus
	Facts  RestoreDatabaseFacts
}

type RestoreStageStatus string

const (
	RestoreStageNotApplicable RestoreStageStatus = "not_applicable"
	RestoreStageCompleted     RestoreStageStatus = "completed"
)

// RestoreResult is path-free and contains only coarse completion state. A
// pending result deliberately requires rerunning the same backup/receipt pair.
type RestoreResult struct {
	BackupID  string
	Database  RestoreStageStatus
	Files     RestoreStageStatus
	Release   RestoreStageStatus
	Lifecycle RestoreStageStatus
}

// BackupDatabaseRestorer owns the fixed PostgreSQL-administrator plus
// service-identity boundary for restoring one authenticated custom archive to
// its deterministic staging database. It never promotes or drops a database.
type BackupDatabaseRestorer interface {
	RestoreDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, BackupManifest) (RestoreDatabaseResult, error)
}

// BackupDatabaseController adds the no-drop promotion step. Implementations
// retain the previous canonical database under RestoreRetainedDatabaseName,
// promote only the deterministic verified staging database, and must reconcile
// either completed rename after an interrupted call.
type BackupDatabaseController interface {
	BackupDatabaseRestorer
	PromoteDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, BackupManifest) (RestoreDatabasePromotionResult, error)
}

// CleanRestoreDatabaseController is the deliberately narrower database seam
// for protocol-2 recovery onto a host with no canonical application database.
// EnsureCleanRestoreRole may establish or verify only the fixed application
// role; it must never create the canonical database. RestoreDatabase then
// operates exclusively on RestoreStagingDatabaseName. Promotion is retained in
// this interface for the later, separately ordered clean-host hand-off.
//
// This is intentionally distinct from BackupDatabaseController so installed
// restore callers cannot accidentally opt into the clean no-retain topology.
type CleanRestoreDatabaseController interface {
	EnsureCleanRestoreRole(context.Context, setup.InstallationDocument) error
	BackupDatabaseRestorer
	PromoteCleanDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, BackupManifest) (RestoreDatabasePromotionResult, error)
}

// RestoreInstalled restores an authenticated backup into an existing exact
// installation. It supports same-release restore and protocol-2 historical
// restore through a purpose-bound candidate whose media stack is converged
// before database, managed-original, current-link, or service mutation. Clean-
// host restore remains closed rather than partially applied.
func RestoreInstalled(ctx context.Context, bundlePath, receiptPath string, controller BackupDatabaseController) (RestoreResult, error) {
	return restoreInstalled(ctx, bundlePath, receiptPath, controller)
}

// RestoreCleanHost completes protocol-2 recovery onto a host with no accepted
// gallery release. It authenticates the bundle, receipt, and signed release
// once, then serializes authority, staging, activation, and acceptance under
// the fixed setup lock. The controller owns only the fixed PostgreSQL role and
// deterministic staging/promote operations; paths, commands, lock, trust, and
// service choices remain internal.
//
// issuer is optional because a restored database can already contain an
// administrator. A supplied issuer may report a closed proof as success; an
// ambiguous proof remains ErrBootstrapPending for a same-input retry.
func RestoreCleanHost(ctx context.Context, bundlePath, receiptPath, releaseDirectory string,
	controller CleanRestoreDatabaseController, issuer BootstrapProofIssuer,
) (RestoreResult, error) {
	return restoreCleanHost(ctx, bundlePath, receiptPath, releaseDirectory, controller, issuer)
}

// RestoreStagingDatabaseName derives the sole staging name for one canonical
// backup ID. It is exported only so the fixed command adapter can bind its
// PostgreSQL operations to the same closed name.
func RestoreStagingDatabaseName(backupID string) (string, error) {
	if !backupUUIDPattern.MatchString(backupID) {
		return "", ErrInvalidInput
	}
	return "carlina_restore_" + strings.ReplaceAll(backupID, "-", ""), nil
}

// RestoreRetainedDatabaseName derives the sole no-drop rollback name for the
// canonical database displaced by one restore.
func RestoreRetainedDatabaseName(backupID string) (string, error) {
	if !backupUUIDPattern.MatchString(backupID) {
		return "", ErrInvalidInput
	}
	return "carlina_retained_" + strings.ReplaceAll(backupID, "-", ""), nil
}
