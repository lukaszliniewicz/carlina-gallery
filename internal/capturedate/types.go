// Package capturedate owns append-only, reviewer-authored capture-date
// corrections. Corrections are separate from immutable media observations and
// remain effective when an asset receives a replacement revision.
package capturedate

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("capture date correction access is not permitted")
	ErrNotFound       = errors.New("capture date correction asset was not found")
	ErrInvalidInput   = errors.New("capture date correction input is invalid")
	ErrGeneration     = errors.New("capture date correction generation does not match")
	ErrRevision       = errors.New("capture date correction revision does not match")
	ErrReplayConflict = errors.New("capture date correction idempotency replay conflicts")
)

// Actor is constructed from a validated browser session. CSRFHash is the
// stored hash, never the raw browser token; the repository fences it again in
// the mutation/read transaction.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

type Operation string

const (
	OperationSet     Operation = "set"
	OperationClear   Operation = "clear"
	OperationRestore Operation = "restore"
)

// Input is the exact optimistic command accepted by the service. captured_local
// is a civil timestamp with no implicit timezone. The service derives UTC from
// it and the explicit fixed offset.
type Input struct {
	AssetID              string
	RevisionID           string
	ExpectedGeneration   int64
	Operation            Operation
	CapturedLocal        string
	OffsetMinutes        int
	CorrectionRevisionID string
	IdempotencyKey       string
}

// Correction is the safe browser projection of one immutable correction row.
type Correction struct {
	CorrectionRevisionID string     `json:"correction_revision_id"`
	Generation           int64      `json:"generation"`
	Operation            Operation  `json:"operation"`
	ObservedRevisionID   string     `json:"observed_revision_id"`
	CapturedLocal        *string    `json:"captured_local,omitempty"`
	CapturedAt           *time.Time `json:"captured_at,omitempty"`
	OffsetMinutes        *int16     `json:"offset_minutes,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	CreatedBy            string     `json:"created_by"`
}

// Status is the browser-safe status/history document for one asset.
type Status struct {
	AssetID    string       `json:"asset_id"`
	RevisionID string       `json:"revision_id"`
	Generation int64        `json:"generation"`
	Active     *Correction  `json:"active,omitempty"`
	History    []Correction `json:"history"`
	Replayed   bool         `json:"replayed,omitempty"`
}

// Service is the narrow HTTP-facing contract.
type Service interface {
	Status(context.Context, Actor, string) (Status, error)
	Apply(context.Context, Actor, Input) (Status, error)
}
