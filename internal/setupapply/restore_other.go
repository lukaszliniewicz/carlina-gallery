//go:build !linux

package setupapply

import "context"

// PrepareInstalledRestoreDatabase fails closed off Linux.
func PrepareInstalledRestoreDatabase(context.Context, string, string, BackupDatabaseRestorer) (RestoreDatabaseResult, error) {
	return RestoreDatabaseResult{}, ErrUnsupported
}

func restoreInstalled(context.Context, string, string, BackupDatabaseController) (RestoreResult, error) {
	return RestoreResult{}, ErrUnsupported
}

func restoreCleanHost(context.Context, string, string, string, CleanRestoreDatabaseController, BootstrapProofIssuer) (RestoreResult, error) {
	return RestoreResult{}, ErrUnsupported
}
