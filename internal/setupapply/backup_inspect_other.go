//go:build !linux

package setupapply

import "context"

func inspectInstalledBackup(context.Context, string, string) (BackupInspection, error) {
	return BackupInspection{}, ErrUnsupported
}
