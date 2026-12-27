// Package locationauthority owns the private, append-only per-photo location
// and release-policy authority. It deliberately does not expose ordinary map
// data or mutate source metadata.
package locationauthority

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("location authority access is not permitted")
	ErrNotFound       = errors.New("location authority asset was not found")
	ErrInvalidInput   = errors.New("location authority input is invalid")
	ErrGeneration     = errors.New("location authority generation does not match")
	ErrRevision       = errors.New("location authority revision does not match")
	ErrReplayConflict = errors.New("location authority idempotency replay conflicts")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }
type Operation string

const (
	OperationSet     Operation = "set"
	OperationSource  Operation = "source"
	OperationRestore Operation = "restore"
)

type CoordinateMode string

const (
	CoordinateModeSource CoordinateMode = "source"
	CoordinateModeManual CoordinateMode = "manual"
)

type ReleasePolicy string

const (
	ReleaseExact  ReleasePolicy = "exact"
	ReleaseCoarse ReleasePolicy = "coarse"
	ReleaseHidden ReleasePolicy = "hidden"
)

type Point struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}
type Input struct {
	AssetID                    string
	RevisionID                 string
	ExpectedGeneration         int64
	Operation                  Operation
	Latitude                   *float64
	Longitude                  *float64
	ReleasePolicy              ReleasePolicy
	RestoreAuthorityRevisionID string
	IdempotencyKey             string
}
type AuthorityRevision struct {
	AuthorityRevisionID string         `json:"authority_revision_id"`
	Generation          int64          `json:"generation"`
	Operation           Operation      `json:"operation"`
	CoordinateMode      CoordinateMode `json:"coordinate_mode"`
	ReleasePolicy       ReleasePolicy  `json:"release_policy"`
	ObservedRevisionID  string         `json:"observed_revision_id"`
	Manual              *Point         `json:"manual,omitempty"`
	CreatedBy           string         `json:"created_by"`
	CreatedAt           time.Time      `json:"created_at"`
}
type Status struct {
	AssetID                    string              `json:"asset_id"`
	RevisionID                 string              `json:"revision_id"`
	LibraryID                  string              `json:"library_id"`
	Generation                 int64               `json:"generation"`
	CurrentAuthorityRevisionID *string             `json:"current_authority_revision_id"`
	CoordinateMode             CoordinateMode      `json:"coordinate_mode"`
	ReleasePolicy              ReleasePolicy       `json:"release_policy"`
	Source                     *Point              `json:"source,omitempty"`
	Manual                     *Point              `json:"manual,omitempty"`
	Effective                  *Point              `json:"effective,omitempty"`
	History                    []AuthorityRevision `json:"history"`
	Replayed                   bool                `json:"replayed,omitempty"`
}
type Service interface {
	Status(context.Context, Actor, string) (Status, error)
	Apply(context.Context, Actor, Input) (Status, error)
}
