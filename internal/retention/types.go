// Package retention owns eligibility-policy and logical-asset hold authority.
// It has no purge, worker, remote, or blob-deletion capability.
package retention

import (
	"context"
	"errors"
)

var (
	ErrAccessDenied   = errors.New("retention access is not permitted")
	ErrNotFound       = errors.New("retention target was not found")
	ErrInvalidInput   = errors.New("retention input is invalid")
	ErrGeneration     = errors.New("retention generation does not match")
	ErrRevision       = errors.New("retention revision does not match")
	ErrReplayConflict = errors.New("retention idempotency replay conflicts")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }

// State is the only retention projection safe for an ordinary browser view.
// It intentionally carries no date, reason, provider, source, or purge claim.
type State string

const (
	Restorable        State = "restorable"
	Held              State = "held"
	RetentionEligible State = "retention_eligible"
	ExternalRetention State = "external_retention"
)

type HoldOperation string

const (
	ApplyHold   HoldOperation = "apply"
	ReleaseHold HoldOperation = "release"
)

type ClosedReasonCategory string

const ClosedReasonAdministrative ClosedReasonCategory = "administrative"

// ManagedEligibilityAfterDays is a fixed managed-original policy fact, not an
// asset deadline, deletion guarantee, or configurable duration.
const ManagedEligibilityAfterDays = 30

type PolicyInput struct {
	LibraryID          string
	ExpectedGeneration int64
	EligibilityEnabled bool
	IdempotencyKey     string
}

type HoldInput struct {
	AssetID, ExpectedRevisionID string
	ExpectedGeneration          int64
	Operation                   HoldOperation
	ClosedReasonCategory        ClosedReasonCategory
	IdempotencyKey              string
}

type LibraryPolicy struct {
	LibraryID                   string
	Generation                  int64
	EligibilityEnabled          bool
	ManagedEligibilityAfterDays int
	Replayed                    bool
}

type HoldStatus struct {
	AssetID, CurrentRevisionID, LibraryID string
	Generation                            int64
	Held                                  bool
	State                                 State
	Replayed                              bool
	external, eligible                    bool
}

type Service interface {
	LibraryPolicy(context.Context, Actor, string) (LibraryPolicy, error)
	SetLibraryPolicy(context.Context, Actor, PolicyInput) (LibraryPolicy, error)
	HoldStatus(context.Context, Actor, string) (HoldStatus, error)
	ApplyHold(context.Context, Actor, HoldInput) (HoldStatus, error)
}
