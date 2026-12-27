//go:build !linux

package setupapply

import "context"

func applyProduction(context.Context, Input) (Result, error) {
	return Result{}, ErrUnsupported
}
