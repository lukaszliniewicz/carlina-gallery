//go:build !linux

package main

import (
	"context"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type unsupportedSetupBackupDatabaseRunner struct{}

func newSetupBackupDatabaseRunner() setupapply.BackupDatabaseArchiver {
	return unsupportedSetupBackupDatabaseRunner{}
}

func (unsupportedSetupBackupDatabaseRunner) ArchiveDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File) (setupapply.BackupDatabaseFacts, error) {
	return setupapply.BackupDatabaseFacts{}, errSetupBackupDatabaseUnavailable
}

func loadSetupBackupDatabaseDestination() (*os.File, bool) {
	return nil, false
}

func runSetupBackupPGDump(context.Context, *os.File, string) error {
	return errSetupBackupDatabaseUnavailable
}
