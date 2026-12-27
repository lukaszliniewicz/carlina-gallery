//go:build !linux

package setupapply

import "context"

func applyUpdateProduction(context.Context, string, ReleaseDatabaseInitializer) (UpdateResult, error) {
	return newUpdateResult(), ErrUnsupported
}

func recoverUpdateProduction(context.Context, ReleaseDatabaseInitializer) (ReleaseTransitionResult, error) {
	return ReleaseTransitionResult{}, ErrUnsupported
}

func applyRollbackProduction(context.Context, ReleaseDatabaseInitializer) (UpdateResult, error) {
	return newUpdateResult(), ErrUnsupported
}
