//go:build !linux

package setupapply

import "context"

func convergeRuntimeFiles(context.Context, InitialPlan) (RuntimeFilesResult, error) {
	return RuntimeFilesResult{}, ErrUnsupported
}
