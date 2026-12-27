//go:build !linux

package setupapply

import "context"

func uninstallDefault(context.Context) (UninstallResult, error) {
	return UninstallResult{}, ErrUnsupported
}
