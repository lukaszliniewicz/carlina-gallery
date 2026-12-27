//go:build !linux

package setupapply

import "context"

func applyInitialProduction(
	context.Context,
	InitialPlan,
	string,
	ReleaseDatabaseInitializer,
	BootstrapProofIssuer,
) (InitialApplyResult, error) {
	return newInitialApplyResult(), ErrUnsupported
}
