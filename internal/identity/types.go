// Package identity owns Carlina Gallery principals, browser sessions,
// membership authorization, and protected external connector credentials.
package identity

import (
	"context"
	"errors"
	"time"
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
	ID          string  `json:"id"`
	Username    *string `json:"username,omitempty"`
	DisplayName string  `json:"display_name"`
	Email       *string `json:"email,omitempty"`
	State       string  `json:"state"`
	SystemRole  string  `json:"system_role"`
	// Programs says whether this person may connect programs.
	Programs     bool       `json:"programs"`
	AuthRevision int64      `json:"-"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	DisabledAt   *time.Time `json:"disabled_at,omitempty"`
}

// LocationPrecision is how exactly a member may know where photos were taken.
type LocationPrecision string

const (
	LocationExact  LocationPrecision = "exact"
	LocationCoarse LocationPrecision = "coarse"
	LocationHidden LocationPrecision = "hidden"
)

// Membership is the current authorization a user has in one library.
type Membership struct {
	LibraryID         string            `json:"library_id"`
	LibraryKey        string            `json:"library_key"`
	LibraryName       string            `json:"library_name"`
	Role              string            `json:"role"`
	LocationPrecision LocationPrecision `json:"location_precision"`
	Revision          int64             `json:"revision"`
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
	UserID            string            `json:"user_id"`
	Username          *string           `json:"username,omitempty"`
	DisplayName       string            `json:"display_name"`
	UserState         string            `json:"user_state"`
	Role              string            `json:"role"`
	LocationPrecision LocationPrecision `json:"location_precision"`
	Revision          int64             `json:"revision"`
}

type SetMembershipInput struct {
	Role              string
	LocationPrecision LocationPrecision
	// Seen is the revision of the membership that somebody has looked at, or 0 if there
	// was none. If it is another one by now, the answer is ErrAccessChanged.
	Seen *int64
}

// AdministrationService isolates system-administrator mutations from the
// ordinary browser identity contract.
type AdministrationService interface {
	ListLibraryDirectory(context.Context, string) ([]LibraryDirectory, error)
	SetMembership(ctx context.Context, session Session, libraryID, userID string, input SetMembershipInput, requestID string) (Membership, error)
	RevokeMembership(ctx context.Context, session Session, libraryID, userID, requestID string) error
	CreateLibrary(ctx context.Context, session Session, library NewLibrary, ownerID, requestID string) (id string, err error)
	RenameLibrary(ctx context.Context, session Session, libraryID, name, requestID string) error
}

// NewLibrary holds what somebody may choose. The key and the stores come from the
// configuration.
type NewLibrary struct {
	Name string `json:"name"`
	// Language is that of the tags with which the library begins, such as "pl". Without
	// one, they are in English.
	Language string `json:"language"`
}

// OnboardingLibraryResult returns the member-visible result of creating the
// first library. Storage configuration is deliberately not included.
type OnboardingLibraryResult struct {
	Membership Membership `json:"membership"`
	Created    bool       `json:"created"`
}

// OnboardingService creates the first library.
type OnboardingService interface {
	CreateInitialLibrary(context.Context, Session, NewLibrary, string) (OnboardingLibraryResult, error)
}

// Session is a validated session of a browser or of a program. CSRFHash is kept
// server-side and is intentionally excluded from JSON responses.
type Session struct {
	ID   string `json:"id"`
	User User   `json:"user"`
	// Program has the name and the scopes, and is nil for a browser.
	Program           *Program  `json:"-"`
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
	PasswordConcurrency int
	LoginFailureLimit   int
	LoginLockDuration   time.Duration
}

// Service is the identity contract consumed by the HTTP layer. Repository
// implements this interface against PostgreSQL.
type Service interface {
	Accounts
	Programs
	AuthenticateLocal(context.Context, string, []byte, string, string) (IssuedSession, error)
	ResolveSession(context.Context, string) (Session, error)
	RefreshCSRF(context.Context, Session) (string, error)
	RevokeSession(context.Context, Session, string, string) error
	ListMemberships(context.Context, string) ([]Membership, error)
	ListUsers(context.Context, string) ([]User, error)
	CreateLocalUser(context.Context, Session, CreateLocalUserInput, string) (User, error)
	DisableUser(context.Context, Session, string, string) error
}
