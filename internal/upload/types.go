package upload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

var (
	// ErrInvalidInput is returned for malformed browser metadata. Its detail is
	// intentionally suitable for a browser boundary and contains no storage or
	// provider facts.
	ErrInvalidInput = errors.New("upload request is invalid")
	// ErrForbidden deliberately covers invalid, expired, revoked, and stale
	// browser sessions so callers cannot infer authentication state.
	ErrForbidden = errors.New("upload is not permitted")
	// ErrNotFound hides uploads belonging to another actor or no longer
	// authorized library.
	ErrNotFound = errors.New("upload was not found")
	// ErrConflict is used for actor-scoped idempotency reuse with different
	// immutable input or an incompatible durable state.
	ErrConflict = errors.New("upload conflicts with an existing request")
	// ErrUnsupported is used when a state cannot honestly be cancelled without
	// attempting to retract an already-published catalog effect.
	ErrUnsupported = errors.New("upload operation is not supported")
	// ErrTooLarge means the request exceeded the configured browser-upload
	// ceiling. The configured value is projected separately by the API.
	ErrTooLarge = errors.New("upload exceeds the configured byte limit")
	// ErrInvalidContent means the bounded source bytes do not match the declared
	// or filename-derived image format.
	ErrInvalidContent = errors.New("upload content is not a supported image")
	// ErrFailed comes with a cause for the log, which a browser does not get.
	ErrFailed = errors.New("upload could not be completed")
	// ErrInterrupted means that the browser stopped sending the file.
	ErrInterrupted = errors.New("the browser stopped sending the file")
)

func failed(cause error) error { return fmt.Errorf("%w: %w", ErrFailed, cause) }

// storedFailure returns the error for an upload that already failed, so that
// sending the same file again gives the same answer as the first time.
func storedFailure(code string) error {
	switch code {
	case "too_large":
		return ErrTooLarge
	case "invalid_content", "length_mismatch", "inspection_failed":
		return ErrInvalidContent
	default:
		return ErrFailed
	}
}

const (
	DestinationKindManagedOriginals = "managed_originals"
	DestinationKindNextcloudDAV     = "nextcloud_dav"
	DestinationKindLocalFolder      = "local_folder"

	StateReceiving   = "receiving"
	StatePublishing  = "publishing"
	StateInspecting  = "inspecting"
	StateReconciling = "reconciling"
	StateReady       = "ready"
	StateConflict    = "conflict"
	StateFailed      = "failed"
	StateCancelled   = "cancelled"
)

// Destination is a place where the person can put photos.
type Destination struct {
	Library string `json:"library"`
	// Folder is the chosen folder of a source, and empty where the gallery keeps
	// the files itself.
	Folder string `json:"folder,omitempty"`
	Name   string `json:"name,omitempty"`
	// Kind is "nextcloud" or "server" for a folder, as in the list of all folders.
	Kind string `json:"kind,omitempty"`

	libraryName string
}

// CreateRequest carries only immutable browser metadata. RelativeChild is
// interpreted by the selected server-side destination authority; the browser
// never supplies a storage root, provider URL, connector, or credential.
type CreateRequest struct {
	DestinationID  string
	RelativeChild  string
	Filename       string
	DeclaredMedia  string
	IdempotencyKey string
	RequestID      string
	ContentLength  int64
	// MaximumBytes is the largest file that was allowed when the upload began.
	MaximumBytes int64
}

// CreateManagedRequest is retained for the explicit managed-original
// repository primitive and its existing callers.
type CreateManagedRequest = CreateRequest

// Status is the complete browser projection of one upload. In particular it
// intentionally omits content hashes, object keys, staging paths, and the
// underlying catalog blob identity.
type Status struct {
	UploadID   string    `json:"upload_id"`
	State      string    `json:"state"`
	JobID      string    `json:"job_id,omitempty"`
	AssetID    string    `json:"asset_id,omitempty"`
	RevisionID string    `json:"revision_id,omitempty"`
	Bytes      int64     `json:"bytes,omitempty"`
	MediaType  string    `json:"media_type,omitempty"`
	Filename   string    `json:"filename"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Unreadable says that an upload failed because the gallery cannot read the
	// file, so sending it again does not help.
	Unreadable bool `json:"unreadable,omitempty"`
}

// Service is the browser-facing upload contract. It is deliberately closed:
// future Nextcloud publication can be added as another explicit method rather
// than accepting provider-specific paths or credentials in this API.
type Service interface {
	ListDestinations(context.Context, identity.Session) ([]Destination, error)
	// Locate finds the destination for a folder of the gallery, or for what the
	// gallery keeps itself if there is no folder.
	Locate(ctx context.Context, session identity.Session, libraryID, folderID string) (destinationID, relativeChild string, err error)
	Create(context.Context, identity.Session, CreateRequest, io.Reader) (Status, error)
	Get(context.Context, identity.Session, string) (Status, error)
	Cancel(context.Context, identity.Session, string, string) (Status, error)
}
