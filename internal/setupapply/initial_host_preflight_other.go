//go:build !linux

package setupapply

import "context"

type unsupportedInitialHostPreflight struct{}

// NewInitialHostPreflight fails closed on platforms without the Linux
// descriptor and infrastructure contract.
func NewInitialHostPreflight() InitialHostPreflight { return unsupportedInitialHostPreflight{} }

func (unsupportedInitialHostPreflight) PreflightInitialHost(context.Context, InitialPlan) error {
	return ErrUnsupported
}
