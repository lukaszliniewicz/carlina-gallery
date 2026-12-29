// Package managedpurge owns the irreversible, owner-confirmed deletion of
// managed-original bytes. Public values intentionally exclude all storage and
// source identities; those remain in the private frozen worker plan.
package managedpurge

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied = errors.New("managed purge access is not permitted")
	ErrNotFound     = errors.New("managed purge target was not found")
	ErrInvalidInput = errors.New("managed purge input is invalid")
	ErrStale        = errors.New("managed purge target has changed")
	// ErrConfirmation intentionally collapses unknown, foreign, expired and
	// already-consumed confirmation tokens without making them enumerable.
	ErrConfirmation = errors.New("managed purge confirmation is unavailable")
	// ErrNotEligible means the caller may see the logical asset but it is not a
	// currently purgeable managed-original plan (policy/hold/age/shared guard).
	ErrNotEligible    = errors.New("managed purge target is not eligible")
	ErrUnavailable    = errors.New("managed purge dependency is unavailable")
	ErrReplayConflict = errors.New("managed purge idempotency replay conflicts")
	// ErrContinuation is a successful, durable bounded worker handoff.  The
	// source worker records it as neutral queued progress, never as a failure.
	ErrContinuation = errors.New("managed purge continuation queued")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }

type ConfirmationInput struct {
	AssetID, ExpectedRevisionID                                                   string
	ExpectedLifecycleGeneration, ExpectedPolicyGeneration, ExpectedHoldGeneration int64
}

type Confirmation struct {
	Token     string
	ExpiresAt time.Time
}

type CommandInput struct {
	AssetID, ConfirmationToken, Acknowledgement, IdempotencyKey string
}

type State string

const (
	StatePending           State = "pending"
	StateCompleted         State = "completed"
	StateReconcileRequired State = "reconcile_required"
	StateRolledBack        State = "rolled_back"
)

type FailureCode string

const (
	FailureNone             FailureCode = ""
	FailureAuthorityLost    FailureCode = "authority_lost"
	FailurePlanBlocked      FailureCode = "plan_blocked"
	FailureStoreAmbiguous   FailureCode = "store_ambiguous"
	FailureStoreUnavailable FailureCode = "store_unavailable"
	FailureLeaseRecovered   FailureCode = "lease_recovered"
	// FailureFileChanged means that another file is where that of the photo was.
	FailureFileChanged FailureCode = "file_changed"
)

type Status struct {
	AssetID, CurrentRevisionID, LibraryID string
	LifecycleGeneration                   int64
	State                                 State
	FailureCode                           FailureCode
	Replayed                              bool
}

// Service is the narrow API-facing owner-confirmation and command surface.
// Physical plan/item details and worker store witnesses stay private.
type Service interface {
	CreateConfirmation(context.Context, Actor, ConfirmationInput) (Confirmation, error)
	Apply(context.Context, Actor, CommandInput) (Status, error)
	Status(context.Context, Actor, string) (Status, error)
	CleanupExpiredConfirmations(context.Context, int) (int, error)
}
