//go:build !linux

package setupapply

import "context"

func initializeSwitchedReleaseDatabase(context.Context, InitialPlan, string, ReleaseDatabaseInitializer) (ReleaseDatabaseResult, error) {
	return ReleaseDatabaseResult{}, ErrUnsupported
}
