//go:build !linux

package setupapply

import "context"

func convergePreparedMediaStack(context.Context, InitialPlan, string) (MediaStackResult, error) {
	return MediaStackResult{}, ErrUnsupported
}

func convergeCurrentMediaStack(context.Context, InitialPlan) (MediaStackResult, error) {
	return MediaStackResult{}, ErrUnsupported
}
