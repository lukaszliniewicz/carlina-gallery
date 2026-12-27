package setupapply

import (
	"context"
	"time"
)

// CandidateActivationStageStatus is the closed outcome of one activation
// stage. It deliberately carries no release identity, command output, URL,
// database value, filesystem path, or diagnostic.
type CandidateActivationStageStatus string

const (
	CandidateActivationStageNotApplicable CandidateActivationStageStatus = "not_applicable"
	CandidateActivationStageCompleted     CandidateActivationStageStatus = "completed"
)

// CandidateActivationResult records only closed activation-stage and durable
// state outcomes. It never reports private candidate, media, service, or
// readiness details.
type CandidateActivationResult struct {
	Link          ReleaseTransitionStatus
	Database      CandidateActivationStageStatus
	Media         CandidateActivationStageStatus
	Lifecycle     CandidateActivationStageStatus
	Readiness     CandidateActivationStageStatus
	ReadyState    ReleaseTransitionStatus
	AcceptedState ReleaseTransitionStatus
}

// ActivateInitialCandidate is the Linux/WSL root-held, crash-resumable
// composition for one exact prepared/switched/ready candidate. It holds the
// existing setup lock across switching, candidate-bound database work, the
// fixed initial baseline services, media qualification, readiness, and only
// the two adjacent release-state transitions. It never enables, starts, stops,
// or disables the source worker; source-authority reconciliation remains a
// distinct later composition.
func ActivateInitialCandidate(ctx context.Context, plan InitialPlan, operationID string, initializer ReleaseDatabaseInitializer) (CandidateActivationResult, error) {
	return activateInitialCandidate(ctx, plan, operationID, initializer)
}

// acceptedCandidateTime is intentionally private because callers may not
// provide an acceptance timestamp. Tests inject a validated UTC clock through
// the Linux activation configuration.
func acceptedCandidateTime(now func() time.Time) (time.Time, bool) {
	if now == nil {
		return time.Time{}, false
	}
	value := now()
	if value.IsZero() || value.Location() != time.UTC || value.Format(time.RFC3339Nano) != value.UTC().Format(time.RFC3339Nano) {
		return time.Time{}, false
	}
	return value, true
}
