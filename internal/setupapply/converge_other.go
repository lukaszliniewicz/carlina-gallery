//go:build !linux

package setupapply

import "context"

func convergeIdentityAndData(context.Context, InitialPlan) (HostResult, error) {
	return HostResult{}, ErrUnsupported
}
