//go:build !linux

package setupapply

import "context"

func publishSignedRelease(context.Context, InitialPlan, string, string) (ReleasePublishResult, error) {
	return ReleasePublishResult{}, ErrUnsupported
}
