//go:build !linux

package setupapply

import "context"

func switchPreparedRelease(context.Context, InitialPlan, string) (ReleaseTransitionResult, error) {
	return ReleaseTransitionResult{}, ErrUnsupported
}

func recoverSwitchedRelease(context.Context, InitialPlan) (ReleaseTransitionResult, error) {
	return ReleaseTransitionResult{}, ErrUnsupported
}
