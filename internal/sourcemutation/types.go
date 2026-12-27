// Package sourcemutation owns the durable, audited authority for mutations of
// source originals. It intentionally exposes no source path, object key,
// credential, blob identity, or connector witness to browser callers.
package sourcemutation

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("source mutation access is not permitted")
	ErrNotFound       = errors.New("source mutation target was not found")
	ErrInvalidInput   = errors.New("source mutation input is invalid")
	ErrGeneration     = errors.New("source mutation generation does not match")
	ErrRevision       = errors.New("source mutation revision does not match")
	ErrReplayConflict = errors.New("source mutation idempotency replay conflicts")
	ErrUnsupported    = errors.New("source mutation target is not supported")
	ErrInvalidPayload = errors.New("source mutation durable payload is invalid")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }
type Operation string

const (
	Trash   Operation = "trash"
	Restore Operation = "restore"
)

type LifecycleState string

const (
	Active         LifecycleState = "active"
	TrashPending   LifecycleState = "trash_pending"
	Trashed        LifecycleState = "trashed"
	RestorePending LifecycleState = "restore_pending"
)

// RetentionState is a redacted Trash-only summary. It is not a deletion
// authority and intentionally contains no deadline, reason, or source detail.
type RetentionState string

const (
	RetentionRestorable        RetentionState = "restorable"
	RetentionHeld              RetentionState = "held"
	RetentionEligible          RetentionState = "retention_eligible"
	RetentionExternalRetention RetentionState = "external_retention"
)

type Input struct {
	AssetID, ExpectedRevisionID string
	ExpectedGeneration          int64
	Operation                   Operation
	IdempotencyKey              string
}

// Mutation and History are safe browser projections. Their identifiers are
// opaque command/lifecycle identities, not source or storage identities.
type Mutation struct {
	MutationID          string    `json:"mutation_id"`
	Operation           Operation `json:"operation"`
	ExecutionGeneration int64     `json:"execution_generation"`
	CreatedAt           time.Time `json:"created_at"`
}
type History struct {
	LifecycleEventID string         `json:"lifecycle_event_id"`
	MutationID       string         `json:"mutation_id"`
	Operation        Operation      `json:"operation"`
	Transition       string         `json:"transition"`
	State            LifecycleState `json:"state"`
	FailureCode      string         `json:"failure_code,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	CreatedBy        string         `json:"created_by"`
}
type Status struct {
	AssetID, CurrentRevisionID, LibraryID string
	Generation                            int64
	LifecycleState                        LifecycleState
	Editable                              bool
	AllowedOperations                     []Operation
	ActiveMutation                        *Mutation
	History                               []History
	Replayed                              bool
}

// TrashOptions intentionally admits only library scope and keyset paging.  A
// Trash list is metadata-only: it must not become an accidental media lookup.
type TrashOptions struct {
	LibraryIDs []string
	Cursor     string
	Limit      int
}

type TrashItem struct {
	AssetID, CurrentRevisionID, LibraryID, LibraryName, Filename string
	Width, Height                                                *int
	TrashedAt                                                    time.Time
	LifecycleState                                               LifecycleState
	RetentionState                                               RetentionState
	Generation                                                   int64
}

type TrashPage struct {
	Items      []TrashItem
	NextCursor string
}

// BatchItemInput is an immutable user selection.  It deliberately carries no
// filename, library, source, or media reference.
type BatchItemInput struct {
	AssetID, ExpectedRevisionID string
}

type BatchInput struct {
	Items          []BatchItemInput
	IdempotencyKey string
}

type BatchOperation string

const (
	BatchCancel BatchOperation = "cancel"
	BatchRetry  BatchOperation = "retry"
)

type BatchCommandInput struct {
	BatchID            string
	ExpectedGeneration int64
	Operation          BatchOperation
	IdempotencyKey     string
}

// BatchItemStatus has no asset identifier. The ordinal is only meaningful to
// the current authorized creator and is intentionally omitted on authority
// loss by BatchStatus.
type BatchItemStatus struct {
	Ordinal int64  `json:"ordinal"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
}

type BatchStatus struct {
	BatchID    string            `json:"batch_id,omitempty"`
	State      string            `json:"state"`
	Generation int64             `json:"generation"`
	Total      int64             `json:"total"`
	Queued     int64             `json:"queued"`
	Issued     int64             `json:"issued"`
	Failed     int64             `json:"failed"`
	Cancelled  int64             `json:"cancelled"`
	Items      []BatchItemStatus `json:"items,omitempty"`
	Replayed   bool              `json:"replayed,omitempty"`
}

type Service interface {
	Status(context.Context, Actor, string) (Status, error)
	Apply(context.Context, Actor, Input) (Status, error)
	Trash(context.Context, Actor, TrashOptions) (TrashPage, error)
	StartBatch(context.Context, Actor, BatchInput) (BatchStatus, error)
	BatchStatus(context.Context, Actor, string) (BatchStatus, error)
	ApplyBatchCommand(context.Context, Actor, BatchCommandInput) (BatchStatus, error)
}
