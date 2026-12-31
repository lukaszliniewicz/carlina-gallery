package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrObjectNotFound means an opaque key is not present in the store.
	ErrObjectNotFound = errors.New("storage object not found")
	// ErrObjectConflict means an immutable key already contains different bytes.
	ErrObjectConflict = errors.New("storage object key contains different bytes")
	// ErrObjectTooLarge means a staged stream exceeded its declared byte limit.
	ErrObjectTooLarge = errors.New("storage object exceeds byte limit")
	// ErrRangeNotSatisfiable means a requested byte offset is outside the object.
	ErrRangeNotSatisfiable = errors.New("storage byte range is not satisfiable")
	// ErrReadOnlyStore means a mutating operation was requested from a store
	// intentionally opened without write access.
	ErrReadOnlyStore = errors.New("storage store is read-only")
)

// StagedObject is a durable but unpublished upload. Its token is intentionally
// private so callers cannot manufacture paths or transfer a stage across
// stores.
type StagedObject struct {
	storeKey string
	token    string

	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ObjectInfo describes an immutable committed object without exposing a
// backend filesystem path or object-store URL.
type ObjectInfo struct {
	Key      string    `json:"key"`
	Bytes    int64     `json:"bytes"`
	SHA256   string    `json:"sha256,omitempty"`
	Modified time.Time `json:"modified"`
	Created  bool      `json:"created,omitempty"`
}

// ReadResult owns a bounded object reader and the exact byte interval it
// exposes. Length is the number of readable bytes after range normalization.
type ReadResult struct {
	Reader io.ReadCloser
	Object ObjectInfo
	Offset int64
	Length int64
}

// ObjectStore is the backend-neutral managed-blob contract. Stage and Commit
// are separate so media validation can happen before catalog attachment.
type ObjectStore interface {
	BackendKey() string
	Stage(context.Context, io.Reader, int64) (StagedObject, error)
	ReadStagedPrefix(context.Context, StagedObject, int) ([]byte, error)
	Commit(context.Context, StagedObject, string) (ObjectInfo, error)
	Abort(context.Context, StagedObject) error
	// Create writes a file whose key is new, such as that of a preview with a fresh ID.
	// Until Sync has returned for that key, a power cut can empty the file or take it
	// away, so nothing may count on it before. Several files need only one Sync.
	Create(ctx context.Context, key string, contents io.Reader, maximumBytes int64) (ObjectInfo, error)
	Sync(ctx context.Context, keys ...string) error
	Stat(context.Context, string) (ObjectInfo, error)
	Open(context.Context, string, int64, int64) (ReadResult, error)
	Delete(context.Context, string) error
	CleanupStaging(context.Context, time.Time, int) (int, error)
	Probe(context.Context) error
}
