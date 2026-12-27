// Package mapruntime owns the immutable, installation-wide map-profile
// authority. It stores only the public same-origin open-vector configuration;
// style documents, provider credentials and validator diagnostics are out of
// scope by design.
package mapruntime

import (
	"errors"
	"regexp"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

const (
	DocumentVersion    = 1
	ValidationContract = "map-profile-validator-v1"
	ProfileDisabled    = "disabled"
	ProfileOpenVector  = "open-vector"
)

var (
	ErrInvalidInput = errors.New("map runtime input is invalid")
	ErrForbidden    = errors.New("map runtime authority is forbidden")
	ErrConflict     = errors.New("map runtime authority conflicts")
	ErrInactive     = errors.New("map runtime is inactive")
	ErrUnavailable  = errors.New("map runtime authority is unavailable")

	uuidPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Actor struct {
	UserID    string
	SessionID string
	RequestID string
}

// DocumentInput stages exactly one supported map profile. OpenVector is
// required only for open-vector and is copied before persistence.
type DocumentInput struct {
	Profile    string
	OpenVector *config.OpenVectorMapConfig
}

type Document struct {
	DocumentID      string
	DocumentVersion int
	DocumentDigest  string
	Profile         string
	OpenVector      *config.OpenVectorMapConfig
	CreatedAt       time.Time
}

// ValidationInput is the deliberately closed result from a future map
// validator. The scope digest binds the validator's bounded configured
// observation set without retaining raw style, DNS or HTTP evidence.
type ValidationInput struct {
	DocumentID           string
	ValidatorScopeDigest string
	State                string // succeeded or failed
}

type Validation struct {
	ValidationID         int64
	DocumentID           string
	DocumentVersion      int
	DocumentDigest       string
	State                string
	ValidatorScopeDigest string
	ObservationDigest    string
	CreatedAt            time.Time
}

type ActivateInput struct {
	ExpectedGeneration int64
	DocumentID         string
	ValidationID       int64
	IdempotencyKey     string
}

type Snapshot struct {
	ActivationGeneration int64
	Document             Document
	Validation           Validation
}

// Status is administrator-safe: it intentionally omits document and
// validation digests and all validator implementation evidence.
type Status struct {
	State                string `json:"state"`
	ActivationGeneration int64  `json:"activation_generation"`
	DocumentID           string `json:"document_id,omitempty"`
	Profile              string `json:"profile,omitempty"`
	ValidationID         int64  `json:"validation_id,omitempty"`
	ValidationState      string `json:"validation_state,omitempty"`
	CanActivate          bool   `json:"can_activate"`
}

// AdministratorStatus is the coherent, read-only Settings projection. Status
// and Candidates are read from the same repeatable-read snapshot so an
// administrator cannot observe a candidate list from a different authority
// generation than the status fields.
type AdministratorStatus struct {
	Status     Status
	Candidates []Candidate
}

// PublicConfig is the only data intended for the unauthenticated map-config
// route. It returns a deep copy of the exact validated active profile.
type PublicConfig struct {
	Enabled    bool
	Profile    string
	OpenVector *config.OpenVectorMapConfig
}

// Candidate is an authenticated, bounded Settings projection. The latest
// validation wins: a later failed result deliberately withdraws activation
// eligibility until a later successful validation is published again.
type Candidate struct {
	DocumentID        string
	Profile           string
	OpenVector        *config.OpenVectorMapConfig
	ValidationID      int64
	ValidationState   string
	ActivationAllowed bool
}

func validUUID(value string) bool   { return uuidPattern.MatchString(value) }
func validDigest(value string) bool { return digestPattern.MatchString(value) }

func (input DocumentInput) valid() bool {
	if input.Profile == ProfileDisabled {
		return input.OpenVector == nil
	}
	return input.Profile == ProfileOpenVector && input.OpenVector != nil && input.OpenVector.Validate() == nil
}
