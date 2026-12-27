//go:build !linux

package setupapply

import "context"

func backupInstalled(context.Context, string, BackupDatabaseArchiver) (BackupResult, error) {
	return BackupResult{}, ErrUnsupported
}
