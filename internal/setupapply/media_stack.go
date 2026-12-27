package setupapply

import "context"

// MediaStackResult contains only the closed outcome of a pinned media-stack
// convergence attempt. It deliberately carries no command, path, tool, or
// build diagnostic.
type MediaStackResult struct {
	Status Status
}

// ConvergePreparedMediaStack converges the one pinned native media stack for
// an exactly prepared ordinary release candidate. The operation ID is an
// authority fence: a different or restore-purpose candidate is never selected
// implicitly.
func ConvergePreparedMediaStack(ctx context.Context, plan InitialPlan, operationID string) (MediaStackResult, error) {
	return convergePreparedMediaStack(ctx, plan, operationID)
}

// ConvergeCurrentMediaStack repairs the media stack required by the accepted
// current release only. It cannot select a prepared candidate or an arbitrary
// revision supplied by a caller.
func ConvergeCurrentMediaStack(ctx context.Context, plan InitialPlan) (MediaStackResult, error) {
	return convergeCurrentMediaStack(ctx, plan)
}
