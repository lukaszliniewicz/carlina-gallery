package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const (
	DefaultMaximumOriginalBytes int64 = 2 << 30
	maximumIdempotencyBytes           = 512
	maximumFilenameRunes              = 255
	maximumSourceFilenameRunes        = 1024
)

var (
	ErrNotFound              = errors.New("catalog record not found")
	ErrIdempotencyConflict   = errors.New("catalog idempotency key was reused with different input")
	ErrConfigurationConflict = errors.New("catalog configuration key was reused with different settings")
	ErrStoreMismatch         = errors.New("library is bound to a different original store")
	ErrDerivativeTargetStale = errors.New("media derivative target is no longer current")
	// ErrSourceAuthorityLost means the current asset's external source is no
	// longer authorized. Workers must cooperatively cancel rather than retry or
	// dead-letter work which would otherwise retain derived representations.
	ErrSourceAuthorityLost  = access.ErrSourceAuthorityLost
	ErrSourceVersionChanged = errors.New("source version changed while it was being cached")
	ErrInvalidMedia         = errors.New("source bytes do not match the declared image media type")

	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Library is the catalog and future authorization boundary. Store keys are
// non-secret configuration bindings, not paths or URLs.
type Library struct {
	ID                 string    `json:"id"`
	Key                string    `json:"key"`
	Name               string    `json:"name"`
	OriginalStoreKey   string    `json:"original_store_key"`
	DerivativeStoreKey string    `json:"derivative_store_key,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// ManagedOriginal contains verified committed-object facts. It is accepted
// only when ObjectKey is the canonical key derived from LibraryID and SHA256.
type ManagedOriginal struct {
	IdempotencyKey string
	LibraryID      string
	BackendKey     string
	ObjectKey      string
	SHA256         string
	Bytes          int64
	MediaType      string
	Filename       string
}

// UploadRequest is the caller-supplied portion of a managed ingest.
type UploadRequest struct {
	IdempotencyKey string
	LibraryID      string
	MediaType      string
	Filename       string
}

// IngestResult is the complete durable effect of one managed-original ingest.
type IngestResult struct {
	LibraryID  string    `json:"library_id"`
	AssetID    string    `json:"asset_id"`
	RevisionID string    `json:"revision_id"`
	BlobID     string    `json:"blob_id"`
	JobID      string    `json:"job_id"`
	ObjectKey  string    `json:"object_key"`
	SHA256     string    `json:"sha256"`
	Bytes      int64     `json:"bytes"`
	MediaType  string    `json:"media_type"`
	Filename   string    `json:"filename"`
	CreatedAt  time.Time `json:"created_at"`
	Created    bool      `json:"created"`
}

// SourceCachePublication is an opaque, server-only publication fence carried
// from a successfully completed remote-source read. It must be invoked in the
// caller-owned terminal transaction before any ordinary source/catalog locks
// or writes. It deliberately exposes no origin, credential, or client state.
//
// A nil publication is valid only for local source materialization.
type SourceCachePublication interface {
	Publish(context.Context, pgx.Tx) error
}

// SourceCacheRequest carries only a worker-revalidated immutable source
// version. Paths and connector credentials never enter catalog persistence.
type SourceCacheRequest struct {
	MaterializationID string
	SourceObjectID    string
	AssetID           string
	LibraryID         string
	BackendKey        string
	ETag              string
	Bytes             int64
	MediaType         string
	Filename          string
	// SourceModifiedAt is a nullable exact source-object snapshot carried from
	// a fenced source.materialize target. It never contains a source path.
	SourceModifiedAt *time.Time
	// Publication is an optional opaque remote-origin witness. It is
	// deliberately excluded from serialization and is neither normalized nor
	// reconstructed by retries. AttachSourceCache validates its presence again
	// against the durable binding kind before it writes catalog state.
	Publication SourceCachePublication `json:"-"`
}

type SourceCacheResult struct {
	MaterializationID string `json:"materialization_id"`
	SourceObjectID    string `json:"source_object_id"`
	AssetID           string `json:"asset_id"`
	LibraryID         string `json:"library_id"`
	BlobID            string `json:"blob_id"`
	RevisionID        string `json:"revision_id"`
	InspectionJobID   string `json:"inspection_job_id"`
	ObjectKey         string `json:"object_key"`
	SHA256            string `json:"sha256"`
	Bytes             int64  `json:"bytes"`
	MediaType         string `json:"media_type"`
}

func normalizeUploadRequest(request UploadRequest) (UploadRequest, error) {
	request.LibraryID = strings.ToLower(strings.TrimSpace(request.LibraryID))
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if !uuidPattern.MatchString(request.LibraryID) {
		return UploadRequest{}, fmt.Errorf("library ID is not a UUID")
	}
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > maximumIdempotencyBytes {
		return UploadRequest{}, fmt.Errorf("idempotency key must contain between 1 and %d bytes", maximumIdempotencyBytes)
	}
	filename, err := normalizeFilename(request.Filename)
	if err != nil {
		return UploadRequest{}, err
	}
	request.Filename = filename
	descriptor, err := imageformat.Resolve(request.Filename, request.MediaType)
	if err != nil {
		return UploadRequest{}, err
	}
	request.MediaType = descriptor.MIME
	return request, nil
}

func normalizeManagedOriginal(original ManagedOriginal) (ManagedOriginal, error) {
	upload, err := normalizeUploadRequest(UploadRequest{
		IdempotencyKey: original.IdempotencyKey,
		LibraryID:      original.LibraryID,
		MediaType:      original.MediaType,
		Filename:       original.Filename,
	})
	if err != nil {
		return ManagedOriginal{}, err
	}
	original.IdempotencyKey = upload.IdempotencyKey
	original.LibraryID = upload.LibraryID
	original.MediaType = upload.MediaType
	original.Filename = upload.Filename
	original.BackendKey = strings.TrimSpace(original.BackendKey)
	original.SHA256 = strings.ToLower(strings.TrimSpace(original.SHA256))
	original.ObjectKey = strings.TrimSpace(original.ObjectKey)
	if !identifierPattern.MatchString(original.BackendKey) {
		return ManagedOriginal{}, fmt.Errorf("storage backend key must match %s", identifierPattern.String())
	}
	if !digestPattern.MatchString(original.SHA256) {
		return ManagedOriginal{}, fmt.Errorf("SHA-256 must be 64 lowercase hexadecimal characters")
	}
	if original.Bytes < 1 {
		return ManagedOriginal{}, fmt.Errorf("managed original must contain at least one byte")
	}
	return original, nil
}

func normalizeFilename(value string) (string, error) {
	return normalizeFilenameBound(value, maximumFilenameRunes)
}

func normalizeSourceFilename(value string) (string, error) {
	return normalizeFilenameBound(value, maximumSourceFilenameRunes)
}

func normalizeFilenameBound(value string, maximumRunes int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len([]rune(value)) > maximumRunes || !utf8.ValidString(value) || strings.ContainsAny(value, "/\\\x00") {
		return "", fmt.Errorf("filename must be a basename of 1 to %d valid Unicode characters", maximumRunes)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return "", fmt.Errorf("filename must not contain control characters")
		}
	}
	return value, nil
}
