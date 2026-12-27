package setupapply

import (
	"context"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// ReleaseDatabaseSchemaPolicy is the complete, closed compatibility policy
// derived from one sealed switched candidate and, for an update, the accepted
// current release. It contains no caller-selected database or filesystem
// values. A first installation has HasAcceptedCurrent false and zero current
// bounds.
type ReleaseDatabaseSchemaPolicy struct {
	CandidateMinimum   uint32
	CandidateMaximum   uint32
	HasAcceptedCurrent bool
	CurrentMinimum     uint32
	CurrentMaximum     uint32
	// ForwardAware is set only by a forward-capable installed coordinator. It
	// authorizes the candidate child to continue after the migration ledger has
	// crossed the accepted predecessor range. Legacy v1 policies leave it false
	// and therefore retain the historical intersection-only behavior.
	ForwardAware bool
}

// Valid reports whether policy is a canonical closed schema policy.
func (policy ReleaseDatabaseSchemaPolicy) Valid() bool {
	if policy.CandidateMinimum == 0 || policy.CandidateMaximum < policy.CandidateMinimum {
		return false
	}
	if !policy.HasAcceptedCurrent {
		return policy.CurrentMinimum == 0 && policy.CurrentMaximum == 0
	}
	return policy.CurrentMinimum > 0 && policy.CurrentMaximum >= policy.CurrentMinimum
}

func (policy ReleaseDatabaseSchemaPolicy) acceptsCandidate(version int64) bool {
	if !policy.Valid() || version < 1 || version > int64(^uint32(0)) {
		return false
	}
	value := uint32(version)
	return value >= policy.CandidateMinimum && value <= policy.CandidateMaximum
}

// AcceptsPredecessorSafeStart reports whether a live schema is accepted by
// both releases. It is the only admission predicate before a forward-capable
// coordinator has durably established forward migration authority.
func (policy ReleaseDatabaseSchemaPolicy) AcceptsPredecessorSafeStart(version int64) bool {
	if !policy.acceptsCandidate(version) {
		return false
	}
	return !policy.HasAcceptedCurrent || (uint32(version) >= policy.CurrentMinimum && uint32(version) <= policy.CurrentMaximum)
}

// AcceptsCandidateTarget reports whether a candidate's embedded head or final
// ledger version is within the exact candidate release range. For a legacy
// policy this intentionally remains intersection-bound, preserving the old
// parent/child contract while allowing a schema-45 bridge to install.
func (policy ReleaseDatabaseSchemaPolicy) AcceptsCandidateTarget(version int64) bool {
	if !policy.acceptsCandidate(version) {
		return false
	}
	return policy.ForwardAware || !policy.HasAcceptedCurrent ||
		(uint32(version) >= policy.CurrentMinimum && uint32(version) <= policy.CurrentMaximum)
}

// AcceptsForwardResume reports whether a candidate-bound probe or retry may
// continue after forward progress. It is deliberately unavailable to legacy
// policy encodings.
func (policy ReleaseDatabaseSchemaPolicy) AcceptsForwardResume(version int64) bool {
	return policy.ForwardAware && policy.acceptsCandidate(version)
}

// Accepts is retained for callers compiled against the original policy. New
// setup code must choose one of the explicit predicates above.
func (policy ReleaseDatabaseSchemaPolicy) Accepts(version int64) bool {
	return policy.AcceptsPredecessorSafeStart(version)
}

// ReleaseDatabaseResult is the complete redacted outcome of candidate-bound
// database initialization. It exposes only the final migration version.
type ReleaseDatabaseResult struct {
	SchemaVersion uint32
}

// ReleaseDatabaseInitializer is the narrow bridge from root-held release
// verification to the existing service-identity initializer. The bridge owns
// candidateExecutable and closes it after InitializeReleaseDatabase returns;
// implementations must not close it or reopen any candidate path.
type ReleaseDatabaseInitializer interface {
	InitializeReleaseDatabase(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)
}

// ReleaseDatabaseProbe is the read-only companion to ReleaseDatabaseInitializer.
// The verified candidate descriptor is the only executable authority; callers
// cannot choose a path, DSN, or database identity.
type ReleaseDatabaseProbe interface {
	ProbeReleaseDatabase(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)
}

// InitializeSwitchedReleaseDatabase re-observes one already switched or ready
// candidate under the shared setup lock and initializes only its verified
// database compatibility range. It never changes the release link or state,
// so a migration crash can be retried against the same candidate.
func InitializeSwitchedReleaseDatabase(ctx context.Context, plan InitialPlan, operationID string, initializer ReleaseDatabaseInitializer) (ReleaseDatabaseResult, error) {
	return initializeSwitchedReleaseDatabase(ctx, plan, operationID, initializer)
}
