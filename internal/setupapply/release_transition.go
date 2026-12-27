package setupapply

import "context"

// ReleaseTransitionStatus is the closed outcome of one durable activation
// boundary. It deliberately carries neither a release identity nor a host
// diagnostic.
type ReleaseTransitionStatus string

const (
	ReleaseTransitionStatusUpdated   ReleaseTransitionStatus = "updated"
	ReleaseTransitionStatusUnchanged ReleaseTransitionStatus = "unchanged"
)

// ReleaseTransitionResult reports the separately durable current-link and
// release-state outcomes. Switching only makes a prepared candidate current
// at the filesystem boundary; it never marks it ready or accepted, starts a
// service, changes the database, or performs readiness checks.
type ReleaseTransitionResult struct {
	Link  ReleaseTransitionStatus
	State ReleaseTransitionStatus
}

// SwitchPreparedRelease atomically points CurrentReleaseLink at one exact
// published prepared candidate and durably advances only that candidate to
// switched. It is a Linux/WSL-only, root-held branch primitive. Composition
// must perform read-only setup qualification before and after this operation.
func SwitchPreparedRelease(ctx context.Context, plan InitialPlan, operationID string) (ReleaseTransitionResult, error) {
	return switchPreparedRelease(ctx, plan, operationID)
}

// RecoverSwitchedRelease restores the already accepted current release for a
// switched or ready candidate: it stops only the fixed initial baseline,
// restores CurrentReleaseLink, reloads/enables/starts and verifies that
// baseline, then clears only the candidate through the separate recovery
// successor predicate. The operation authority is derived from sealed state,
// not supplied by a caller. It is a Linux/WSL-only, root-held branch primitive.
func RecoverSwitchedRelease(ctx context.Context, plan InitialPlan) (ReleaseTransitionResult, error) {
	return recoverSwitchedRelease(ctx, plan)
}
