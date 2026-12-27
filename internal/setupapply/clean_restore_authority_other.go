//go:build !linux

package setupapply

import "context"

func bootstrapCleanRestoreAuthorityProduction(context.Context, string, string, string) error {
	return ErrUnsupported
}
