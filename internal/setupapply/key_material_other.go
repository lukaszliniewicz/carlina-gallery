//go:build !linux

package setupapply

import "context"

func convergeKeyMaterial(context.Context, InitialPlan) (KeyMaterialResult, error) {
	return KeyMaterialResult{}, ErrUnsupported
}
