//go:build !linux

package setupapply

import "context"

func authenticateCleanRestoreBundle(context.Context, string, string, string) (CleanRestoreAdmission, error) {
	return CleanRestoreAdmission{}, ErrUnsupported
}
