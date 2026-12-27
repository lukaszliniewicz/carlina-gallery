//go:build !linux

package setupapply

import "context"

func activateInitialCandidate(context.Context, InitialPlan, string, ReleaseDatabaseInitializer) (CandidateActivationResult, error) {
	return CandidateActivationResult{}, ErrUnsupported
}
