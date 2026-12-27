// Package sourcemutation moves photos to the trash and back, also those in
// Nextcloud. Who may do that is decided by photochanges, which begins a move. A
// worker finishes it, and checks again whether the person still may.
package sourcemutation

import (
	"errors"
)

var (
	ErrNotFound       = errors.New("source mutation target was not found")
	ErrGeneration     = errors.New("source mutation generation does not match")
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
