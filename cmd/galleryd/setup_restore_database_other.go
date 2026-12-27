//go:build !linux

package main

import (
	"context"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type unsupportedSetupRestoreDatabaseRunner struct{}

func newSetupRestoreDatabaseRunner() setupapply.BackupDatabaseController {
	return unsupportedSetupRestoreDatabaseRunner{}
}

func newSetupCleanRestoreDatabaseRunner() setupapply.CleanRestoreDatabaseController {
	return unsupportedSetupRestoreDatabaseRunner{}
}

func (unsupportedSetupRestoreDatabaseRunner) RestoreDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabaseResult, error) {
	return setupapply.RestoreDatabaseResult{}, setupapply.ErrUnsupported
}

func (unsupportedSetupRestoreDatabaseRunner) PromoteDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrUnsupported
}

func (unsupportedSetupRestoreDatabaseRunner) EnsureCleanRestoreRole(context.Context, setup.InstallationDocument) error {
	return setupapply.ErrUnsupported
}

func (unsupportedSetupRestoreDatabaseRunner) PromoteCleanDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrUnsupported
}

func loadSetupRestoreDatabaseArchive() (*os.File, bool) { return nil, false }

func loadSetupRestoreDatabaseInvocation() (string, bool, bool) { return "", false, false }

func runSetupRestorePGRestore(context.Context, *os.File, string) error {
	return errSetupRestoreDatabaseUnavailable
}

func validSetupRestoreDatabaseName(string) bool { return false }

func validSetupRestoreInspectionDatabaseName(string) bool { return false }

func verifySetupRestoreDatabaseIdentity(context.Context, *pgxpool.Pool, string) error {
	return errSetupRestoreDatabaseUnavailable
}
