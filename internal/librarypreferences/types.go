// Package librarypreferences owns collaborative, library-scoped preference snapshots.
package librarypreferences

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("library asset preference access is not permitted")
	ErrNotFound       = errors.New("library asset preference target was not found")
	ErrInvalidInput   = errors.New("library asset preference input is invalid")
	ErrGeneration     = errors.New("library asset preference generation does not match")
	ErrRevision       = errors.New("library asset preference revision does not match")
	ErrReplayConflict = errors.New("library asset preference idempotency replay conflicts")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }
type Operation string

const (
	Set     Operation = "set"
	Clear   Operation = "clear"
	Restore Operation = "restore"
)

type PreferenceInput struct {
	AssetID                     string
	ExpectedRevisionID          string
	ExpectedGeneration          int64
	Operation                   Operation
	Favorite                    bool
	Rating                      *int
	RestorePreferenceRevisionID string
	IdempotencyKey              string
}
type PreferenceHistory struct {
	PreferenceRevisionID string    `json:"preference_revision_id"`
	Generation           int64     `json:"generation"`
	Operation            Operation `json:"operation"`
	Favorite             bool      `json:"favorite"`
	Rating               *int      `json:"rating,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
	CreatedBy            string    `json:"created_by"`
}
type PreferenceStatus struct {
	AssetID              string              `json:"asset_id"`
	CurrentRevisionID    string              `json:"current_revision_id"`
	LibraryID            string              `json:"library_id"`
	Generation           int64               `json:"generation"`
	PreferenceRevisionID string              `json:"preference_revision_id,omitempty"`
	Favorite             bool                `json:"favorite"`
	Rating               *int                `json:"rating,omitempty"`
	Editable             bool                `json:"editable"`
	History              []PreferenceHistory `json:"history"`
	Replayed             bool                `json:"replayed,omitempty"`
}
type Service interface {
	PreferenceStatus(context.Context, Actor, string) (PreferenceStatus, error)
	ApplyPreference(context.Context, Actor, PreferenceInput) (PreferenceStatus, error)
}
