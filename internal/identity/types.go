// Package identity owns Carlina Gallery principals, browser sessions,
// membership authorization, and protected external connector credentials.
package identity

import (
	"context"
	"errors"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

var (
	// ErrUnauthenticated deliberately covers absent, invalid, expired, revoked,
	// and stale sessions so callers do not disclose credential state.
	ErrUnauthenticated     = errors.New("authentication required")
	ErrInvalidCredentials  = errors.New("invalid username or password")
	ErrForbidden           = errors.New("operation is not permitted")
	ErrAlreadyBootstrapped = errors.New("an administrator already exists")
	ErrConflict            = errors.New("identity already exists")
	ErrInvalidInput        = errors.New("identity input is invalid")
	// ErrOnboardingUnavailable hides invalid or absent local-store runtime
	// configuration from browser callers. Store keys are operational details and
	// must not become part of the onboarding API contract.
	ErrOnboardingUnavailable = errors.New("onboarding is unavailable")
	ErrRateLimited           = errors.New("identity operation is rate limited")
	ErrFlowExpired           = errors.New("identity flow has expired")
	ErrUnlinkedIdentity      = errors.New("external identity is not linked")
	// ErrBootstrapUnavailable deliberately covers an unknown, expired,
	// consumed, cross-wired, or attempt-exhausted proof/session. Bootstrap
	// tokens are bearer credentials, so callers must not learn which case
	// matched.
	ErrBootstrapUnavailable = errors.New("bootstrap credential is unavailable")
	// ErrBootstrapPending tells the local operator that a live proof already
	// exists and must be explicitly rotated. It contains no proof identifier.
	ErrBootstrapPending = errors.New("a bootstrap proof is already pending")
)

const (
	SystemRoleUser  = "user"
	SystemRoleAdmin = "admin"

	MembershipRoleOwner       = "owner"
	MembershipRoleManager     = "manager"
	MembershipRoleContributor = "contributor"
	MembershipRoleViewer      = "viewer"
)

// User is the non-secret projection of one Carlina principal.
type User struct {
	ID           string     `json:"id"`
	Username     *string    `json:"username,omitempty"`
	DisplayName  string     `json:"display_name"`
	Email        *string    `json:"email,omitempty"`
	State        string     `json:"state"`
	SystemRole   string     `json:"system_role"`
	AuthRevision int64      `json:"-"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	DisabledAt   *time.Time `json:"disabled_at,omitempty"`
}

// Membership is the current authorization a user has in one library.
type Membership struct {
	LibraryID         string           `json:"library_id"`
	LibraryKey        string           `json:"library_key"`
	LibraryName       string           `json:"library_name"`
	Role              string           `json:"role"`
	LocationPrecision places.Precision `json:"location_precision"`
	Revision          int64            `json:"revision"`
}

// LibraryDirectory is the administrator-facing membership projection. It
// contains no credential or connector secret material.
type LibraryDirectory struct {
	LibraryID  string          `json:"library_id"`
	LibraryKey string          `json:"library_key"`
	Name       string          `json:"name"`
	Members    []LibraryMember `json:"members"`
}

type LibraryMember struct {
	UserID            string           `json:"user_id"`
	Username          *string          `json:"username,omitempty"`
	DisplayName       string           `json:"display_name"`
	UserState         string           `json:"user_state"`
	Role              string           `json:"role"`
	LocationPrecision places.Precision `json:"location_precision"`
	Revision          int64            `json:"revision"`
}

type SetMembershipInput struct {
	Role              string
	LocationPrecision places.Precision
}

// AdministrationService isolates system-administrator mutations from the
// ordinary browser identity contract.
type AdministrationService interface {
	ListLibraryDirectory(context.Context, string) ([]LibraryDirectory, error)
	SetMembership(context.Context, string, string, string, SetMembershipInput, string) (Membership, error)
	RevokeMembership(context.Context, string, string, string, string) error
}

// DerivativePolicySelection is the closed current first-library policy input. Its
// JSON shape is enforced by the API; the policy builder derives the immutable
// canonical definition, key, and digest without accepting arbitrary rows.
type DerivativePolicySelection = derivativepolicy.Selection

// CreateInitialLibraryInput is intentionally limited to the two user-facing
// initial-library choices. Its key and storage bindings are fixed by trusted
// process configuration, not by a browser request.
type CreateInitialLibraryInput struct {
	Name             string
	DerivativePolicy DerivativePolicySelection
}

// OnboardingLibraryResult returns the member-visible result of creating the
// first library. Storage configuration is deliberately not included.
type OnboardingLibraryResult struct {
	Membership Membership `json:"membership"`
	Created    bool       `json:"created"`
}

// InitialOnboardingStatus is the closed, non-secret progress projection for
// the fixed first Photos library. AI completion is always a server-derived
// runtime fact; the only durable browser choice is an explicit skip.
type InitialOnboardingStatus struct {
	AIActive  bool `json:"ai_active"`
	AISkipped bool `json:"ai_skipped"`
}

// OnboardingService contains only the fixed first-library mutations and
// status needed by Phase 1C. It prevents the ordinary identity and
// administration contracts from becoming a generic onboarding state machine.
type OnboardingService interface {
	CreateInitialLibrary(context.Context, Session, CreateInitialLibraryInput, string) (OnboardingLibraryResult, error)
	InitialOnboardingStatus(context.Context, Session) (InitialOnboardingStatus, error)
	SkipInitialLibraryAI(context.Context, Session, string) (InitialOnboardingStatus, error)
}

// Session is a validated browser session. CSRFHash is kept server-side and is
// intentionally excluded from JSON responses.
type Session struct {
	ID                string    `json:"id"`
	User              User      `json:"user"`
	CSRFHash          string    `json:"-"`
	CreatedAt         time.Time `json:"created_at"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	IdleExpiresAt     time.Time `json:"idle_expires_at"`
	AbsoluteExpiresAt time.Time `json:"absolute_expires_at"`
}

// IssuedSession contains secrets only at the instant a new browser session is
// created. Callers must place them in protected cookies and never log them.
type IssuedSession struct {
	Session   Session
	Token     string
	CSRFToken string
}

type BootstrapInput struct {
	Username    string
	DisplayName string
	Email       string
	Password    []byte
}

// BootstrapState is the non-secret browser projection of a bootstrap claim.
// It intentionally never includes a proof or cookie identifier.
type BootstrapState string

const (
	BootstrapStateClaimed BootstrapState = "claimed"
	BootstrapStateExpired BootstrapState = "expired"
	BootstrapStateClosed  BootstrapState = "closed"
)

// IssuedBootstrapProof contains the one-time proof shown only to the local
// operator when it is first issued or explicitly rotated. Proof must never be
// stored, logged, or returned again after this call.
type IssuedBootstrapProof struct {
	Proof     string
	ExpiresAt time.Time
}

// BootstrapProofVerificationState is the closed, local-service projection of
// a protected bootstrap-proof artifact. It deliberately omits the proof,
// proof hash, identifier, and ledger history.
type BootstrapProofVerificationState string

const (
	BootstrapProofVerificationUsable  BootstrapProofVerificationState = "usable"
	BootstrapProofVerificationPending BootstrapProofVerificationState = "pending"
	BootstrapProofVerificationClosed  BootstrapProofVerificationState = "closed"
)

// BootstrapProofVerification is used only by the protected setup recovery
// bridge to decide whether an already-written local artifact remains usable.
// It is not a browser or general status API.
type BootstrapProofVerification struct {
	State BootstrapProofVerificationState
}

// BootstrapClaim contains the one-time browser cookie minted after a proof is
// claimed. Cookie must be put directly into a protected cookie and never be
// written to a log, URL, or browser storage.
type BootstrapClaim struct {
	Cookie    string
	ExpiresAt time.Time
}

// BootstrapStatus lets the HTTP layer resume a claimed bootstrap flow after a
// process restart without exposing token or database state.
type BootstrapStatus struct {
	State     BootstrapState
	ExpiresAt *time.Time
}

// BootstrapService is the narrow pre-authentication authority consumed by the
// setup HTTP surface. The ordinary Service contract deliberately remains
// post-authentication only.
type BootstrapService interface {
	IssueBootstrapProof(context.Context, string) (IssuedBootstrapProof, error)
	RotateBootstrapProof(context.Context, string) (IssuedBootstrapProof, error)
	ClaimBootstrapProof(context.Context, string, string) (BootstrapClaim, error)
	BootstrapStatus(context.Context, string) (BootstrapStatus, error)
	CreateBootstrapAdmin(context.Context, string, BootstrapInput, string, string) (IssuedSession, error)
}

type CreateLocalUserInput struct {
	Username    string
	DisplayName string
	Email       string
	SystemRole  string
	Password    []byte
}

// SessionPolicy controls server-side expiry and online guessing resistance.
type SessionPolicy struct {
	IdleTimeout         time.Duration
	AbsoluteTimeout     time.Duration
	MapFilterTTL        time.Duration
	PasswordConcurrency int
	LoginFailureLimit   int
	LoginLockDuration   time.Duration
}

func DefaultSessionPolicy() SessionPolicy {
	return SessionPolicy{
		IdleTimeout:         30 * time.Minute,
		AbsoluteTimeout:     24 * time.Hour,
		MapFilterTTL:        5 * time.Minute,
		PasswordConcurrency: 2,
		LoginFailureLimit:   5,
		LoginLockDuration:   15 * time.Minute,
	}
}

// Service is the identity contract consumed by the HTTP layer. Repository
// implements this interface against PostgreSQL.
type Service interface {
	AuthenticateLocal(context.Context, string, []byte, string, string) (IssuedSession, error)
	ResolveSession(context.Context, string) (Session, error)
	RefreshCSRF(context.Context, Session) (string, error)
	RevokeSession(context.Context, Session, string, string) error
	ListMemberships(context.Context, string) ([]Membership, error)
	ListUsers(context.Context, string) ([]User, error)
	CreateLocalUser(context.Context, string, CreateLocalUserInput, string) (User, error)
	DisableUser(context.Context, string, string, string) error
	IssueMapFilter(context.Context, Session, []string) (string, time.Time, error)
	IssueMapFilterWithSelector(context.Context, Session, []string, catalogpredicate.Selector) (string, time.Time, error)
	places.AccessResolver
}
