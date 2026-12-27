package catalog

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const stagedHeaderBytes = 4096

// Ingestor streams managed originals through the storage boundary and then
// attaches the committed immutable object to the catalog.
type Ingestor struct {
	repository   *Repository
	store        storage.ObjectStore
	maximumBytes int64
}

// BackendKey returns the non-secret configured store identity used for every
// publication. Browser destination discovery uses it to avoid advertising a
// different local store that this ingestor cannot serve.
func (ingestor *Ingestor) BackendKey() string {
	if ingestor == nil || ingestor.store == nil {
		return ""
	}
	return ingestor.store.BackendKey()
}

// NewIngestor validates dependencies and bounds each source stream.
func NewIngestor(repository *Repository, store storage.ObjectStore, maximumBytes int64) (*Ingestor, error) {
	if repository == nil {
		return nil, fmt.Errorf("managed ingestor requires a catalog repository")
	}
	if store == nil {
		return nil, fmt.Errorf("managed ingestor requires an object store")
	}
	if maximumBytes == 0 {
		maximumBytes = DefaultMaximumOriginalBytes
	}
	if maximumBytes < 1 {
		return nil, fmt.Errorf("managed ingest byte limit must be positive")
	}
	return &Ingestor{repository: repository, store: store, maximumBytes: maximumBytes}, nil
}

// Ingest validates caller metadata before writing, checks a bounded media
// signature in private staging, commits immutable bytes, and then commits the
// catalog effect and inspection job atomically. A database failure leaves an
// unreferenced committed object for reconciliation; it is never deleted on an
// uncertain commit result.
func (ingestor *Ingestor) Ingest(ctx context.Context, request UploadRequest, source io.Reader) (IngestResult, error) {
	request, err := normalizeUploadRequest(request)
	if err != nil {
		return IngestResult{}, err
	}
	staged, err := ingestor.store.Stage(ctx, source, ingestor.maximumBytes)
	if err != nil {
		return IngestResult{}, fmt.Errorf("stage managed original: %w", err)
	}
	defer func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = ingestor.store.Abort(cleanupContext, staged)
	}()
	header, err := ingestor.store.ReadStagedPrefix(ctx, staged, stagedHeaderBytes)
	if err != nil {
		return IngestResult{}, fmt.Errorf("read managed original header: %w", err)
	}
	descriptor, ok := imageformat.FromMediaType(request.MediaType)
	if !ok {
		return IngestResult{}, fmt.Errorf("normalized media type is unsupported")
	}
	if err := validateMediaHeader(descriptor.Format, header); err != nil {
		return IngestResult{}, fmt.Errorf("%w: %v", ErrInvalidMedia, err)
	}
	objectKey, err := storage.OriginalObjectKey(request.LibraryID, staged.SHA256)
	if err != nil {
		return IngestResult{}, err
	}
	object, err := ingestor.store.Commit(ctx, staged, objectKey)
	if err != nil {
		return IngestResult{}, fmt.Errorf("commit managed original: %w", err)
	}
	return ingestor.repository.AttachManagedOriginal(ctx, ManagedOriginal{
		IdempotencyKey: request.IdempotencyKey,
		LibraryID:      request.LibraryID,
		BackendKey:     ingestor.store.BackendKey(),
		ObjectKey:      object.Key,
		SHA256:         staged.SHA256,
		Bytes:          staged.Bytes,
		MediaType:      request.MediaType,
		Filename:       request.Filename,
	})
}
