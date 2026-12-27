// Package credentialkeys owns the redacted control-plane operations for the
// installation credential-key authority.
package credentialkeys

import (
	"errors"
	"time"
)

var (
	// ErrInvalidInput is returned for malformed operator input. It deliberately
	// does not identify the offending value.
	ErrInvalidInput = errors.New("credential key authority input is invalid")
	// ErrForbidden is returned when the sessionless operator is not an active
	// system administrator.
	ErrForbidden = errors.New("credential key authority operation is not permitted")
	// ErrUnavailable collapses absent or malformed authority state.
	ErrUnavailable = errors.New("credential key authority is unavailable")
	// ErrConfigurationMismatch means the configured active key and durable
	// authority cannot safely be used together.
	ErrConfigurationMismatch = errors.New("credential key authority does not match configured active key")
	// ErrReferencedKeyUnavailable means at least one retained envelope cannot
	// be opened by the configured keyring. Key identities are deliberately not
	// disclosed.
	ErrReferencedKeyUnavailable = errors.New("a retained credential key is unavailable")
	// ErrRetiredPreviousKey prevents a retired key from being retained in host
	// configuration.
	ErrRetiredPreviousKey = errors.New("a configured previous credential key is retired")
	// ErrAttestationInvalid means the durable authority proof is missing when it
	// must exist, duplicated, malformed, or fails authentication/canonical
	// payload validation.
	ErrAttestationInvalid = errors.New("credential key authority attestation is invalid")
	// ErrGenerationConflict rejects stale operator requests.
	ErrGenerationConflict = errors.New("credential key authority generation conflict")
	// ErrAlreadyCurrent rejects a rotation whose configured active key is
	// already durable authority.
	ErrAlreadyCurrent = errors.New("credential key authority already uses configured active key")
	// ErrSourceKeyUnavailable means the current durable authority is not a
	// retained configured previous key and so cannot safely be rewrapped.
	ErrSourceKeyUnavailable = errors.New("current credential key is not available as a configured previous key")
	// ErrTargetKeyRetired prevents retired key identifiers from becoming active.
	ErrTargetKeyRetired = errors.New("configured credential key cannot be activated")
	// ErrRetirementIncomplete prevents another authority advance until the
	// current generation has completed its required retirement protocol.
	ErrRetirementIncomplete = errors.New("credential key retirement is incomplete")
	// ErrRewrapInProgress prevents overlapping credential rewrap work.
	ErrRewrapInProgress = errors.New("credential key rewrap is still in progress")
)

// Status is a deliberately redacted credential-key authority projection. It
// contains no key identities, envelope data, paths, row identities, or job
// identities/payloads.
type Status struct {
	Initialized                bool          `json:"initialized"`
	Generation                 int64         `json:"generation"`
	ConfiguredAuthorityMatches bool          `json:"configured_authority_matches"`
	ReferencedKeyCount         int64         `json:"referenced_key_count"`
	MissingReferencedKeyCount  int64         `json:"missing_referenced_key_count"`
	RetiredPreviousKeyCount    int64         `json:"retired_previous_key_count"`
	AttestationReady           bool          `json:"attestation_ready"`
	CurrentRewrap              *RewrapStatus `json:"current_rewrap,omitempty"`
}

// RewrapStatus is the safe projection of the current generation's durable
// rewrap job. The job identity, payload, idempotency key, errors, progress,
// and result are intentionally excluded.
type RewrapStatus struct {
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Rotation is the redacted result of a successful credential-key authority
// rotation. Replayed reports whether an existing identical idempotent rewrap
// job was used; it never exposes that job's identity or idempotency key.
type Rotation struct {
	Generation int64        `json:"generation"`
	Rewrap     RewrapStatus `json:"rewrap"`
	Replayed   bool         `json:"replayed"`
}
