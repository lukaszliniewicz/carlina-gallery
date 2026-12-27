//go:build !linux

package setupapply

import "context"

func provisionBootstrapProof(context.Context, InitialPlan, string, BootstrapProofIssuer) (BootstrapProofResult, error) {
	return BootstrapProofResult{}, ErrUnsupported
}

func rotateInstalledBootstrapProof(context.Context, BootstrapProofRotator) (BootstrapProofResult, error) {
	return BootstrapProofResult{}, ErrUnsupported
}
