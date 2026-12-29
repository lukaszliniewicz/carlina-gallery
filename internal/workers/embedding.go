package workers

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	defaultEmbeddingTimeout = 3 * time.Minute
	// embeddingBatch is how many photos the worker lists at once.
	embeddingBatch = 500
	// embeddingFailuresInARow end the work with a model for the moment. The cause
	// is then probably not the photos.
	embeddingFailuresInARow = 3
	deletedVectorsBatch     = 5000
)

type embeddingRepository interface {
	Alone(context.Context, func(context.Context) error) error
	WorkingModels(context.Context) ([]search.Space, error)
	Missing(context.Context, search.Space, int) ([]search.Photo, error)
	Open(context.Context, search.Space, search.Photo) (previews.File, error)
	Authorize(context.Context, search.Space, search.Photo) error
	Store(context.Context, search.Space, search.Photo, []float32) error
	Fail(ctx context.Context, space search.Space, photo search.Photo, code string, again bool) error
	PictureLost(context.Context, string) error
	FinishChange(context.Context) (bool, error)
	DeleteUnusedVectors(context.Context, int) (int64, error)
}

// EmbeddingProvider turns a photo into a vector of the given space. It refuses
// when the provider of the space has changed since the space was read.
type EmbeddingProvider interface {
	EmbedImage(context.Context, search.Space, string, []byte) ([]float32, error)
}

type EmbeddingOptions struct {
	// Timeout limits the work on one photo.
	Timeout      time.Duration
	MaximumBytes int64
	// Begin prepares a batch of photos. It returns nothing if the batch has to wait.
	// Without it, the provider gets one photo after the other.
	Begin func(context.Context) (*EmbeddingBatch, error)
}

// EmbeddingBatch is how the photos of a batch become vectors.
type EmbeddingBatch struct {
	Provider EmbeddingProvider
	AtOnce   int
	// Interrupted says that the rest of the batch has to wait.
	Interrupted func() bool
	// End comes after the batch, with the number of new vectors and the time for them.
	End func(embedded int, took time.Duration)
}

type EmbeddingSummary struct {
	Embedded int `json:"embedded"`
	Failed   int `json:"failed"`
	// Skipped photos were changed or withdrawn after they had been listed.
	Skipped int `json:"skipped"`
	// More means that there is something left to do at once.
	More bool `json:"more"`
}

// EmbeddingWorker makes the vectors for search by meaning. It has no queue: what
// is missing follows from the photos and the models.
type EmbeddingWorker struct {
	repository embeddingRepository
	stores     map[string]storage.ObjectStore
	converter  *media.Converter
	options    EmbeddingOptions
}

func NewEmbedding(repository embeddingRepository, provider EmbeddingProvider, stores []storage.ObjectStore,
	converter *media.Converter, options EmbeddingOptions,
) (*EmbeddingWorker, error) {
	if repository == nil || (provider == nil) == (options.Begin == nil) {
		return nil, fmt.Errorf("embedding worker requires repository and provider dependencies")
	}
	if options.Begin == nil {
		options.Begin = func(context.Context) (*EmbeddingBatch, error) {
			return &EmbeddingBatch{
				Provider: provider, AtOnce: 1, Interrupted: func() bool { return false }, End: func(int, time.Duration) {},
			}, nil
		}
	}
	if options.Timeout == 0 {
		options.Timeout = defaultEmbeddingTimeout
	}
	if options.MaximumBytes == 0 {
		options.MaximumBytes = 64 << 20
	}
	if options.MaximumBytes < 64<<10 || options.MaximumBytes > 64<<20 {
		return nil, fmt.Errorf("embedding maximum bytes must be between 64 KiB and 64 MiB")
	}
	storeMap := make(map[string]storage.ObjectStore, len(stores))
	for _, store := range stores {
		if store == nil || strings.TrimSpace(store.BackendKey()) == "" {
			return nil, fmt.Errorf("embedding worker store is invalid")
		}
		if _, duplicate := storeMap[store.BackendKey()]; duplicate {
			return nil, fmt.Errorf("embedding worker store key %q is duplicated", store.BackendKey())
		}
		storeMap[store.BackendKey()] = store
	}
	if len(storeMap) == 0 {
		return nil, fmt.Errorf("embedding worker requires at least one object store")
	}
	return &EmbeddingWorker{repository: repository, stores: storeMap, converter: converter, options: options}, nil
}

// RunOnce sends some of the missing photos to every model in use, and follows up
// on a change of the model.
func (worker *EmbeddingWorker) RunOnce(ctx context.Context) (EmbeddingSummary, error) {
	var summary EmbeddingSummary
	err := worker.repository.Alone(ctx, func(ctx context.Context) error {
		models, err := worker.repository.WorkingModels(ctx)
		if err != nil {
			return err
		}
		for _, model := range models {
			if err := worker.catchUp(ctx, model, &summary); err != nil {
				return err
			}
		}
		finished, err := worker.repository.FinishChange(ctx)
		if err != nil {
			return err
		}
		deleted, err := worker.repository.DeleteUnusedVectors(ctx, deletedVectorsBatch)
		summary.More = summary.More || finished || deleted == deletedVectorsBatch
		return err
	})
	return summary, err
}

// catchUp goes through a batch of photos that a model does not know.
func (worker *EmbeddingWorker) catchUp(ctx context.Context, model search.Space, summary *EmbeddingSummary) error {
	photos, err := worker.repository.Missing(ctx, model, embeddingBatch)
	if err != nil || len(photos) == 0 {
		return err
	}
	batch, err := worker.options.Begin(ctx)
	if err != nil || batch == nil {
		return err
	}
	began, before := time.Now(), summary.Embedded
	defer func() { batch.End(summary.Embedded-before, time.Since(began)) }()
	var mutex sync.Mutex // for the summary and what follows
	failures, stopped := 0, false
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(batch.AtOnce)
	for _, photo := range photos {
		group.Go(func() error {
			mutex.Lock()
			stopped = stopped || batch.Interrupted()
			stop := stopped
			mutex.Unlock()
			if stop {
				return nil
			}
			err := worker.embed(groupContext, batch, model, photo)
			mutex.Lock()
			defer mutex.Unlock()
			var failure *embeddingFailure
			switch {
			case err == nil:
				summary.Embedded++
				failures = 0
			case groupContext.Err() != nil:
				return groupContext.Err()
			case errors.Is(err, search.ErrNotPermitted):
				summary.Skipped++
			case errors.Is(err, search.ErrProviderConfigChanged), errors.Is(err, search.ErrEmbeddingUnavailable),
				errors.Is(err, providers.ErrProviderConfigMismatch), errors.Is(err, providers.ErrProviderNotConfigured),
				errors.Is(err, providers.ErrSpaceMismatch):
				// That says nothing about the photo. The next look finds the model as
				// it is then.
				stopped = true
			case errors.As(err, &failure):
				if err := worker.repository.Fail(groupContext, model, photo, failure.code, failure.again); err != nil {
					return err
				}
				summary.Failed++
				failures++
				stopped = stopped || failure.again || failures == embeddingFailuresInARow
			default:
				return err
			}
			return nil
		})
	}
	err = group.Wait()
	summary.More = summary.More || len(photos) == embeddingBatch && !stopped
	return err
}

// embeddingFailure is why there is no vector of a photo. With again, the cause is
// probably not the photo, and it is worth another try.
type embeddingFailure struct {
	code  string
	again bool
}

func (failure *embeddingFailure) Error() string { return failure.code }

// embed sends the picture of a photo to the provider and stores the vector.
func (worker *EmbeddingWorker) embed(ctx context.Context, batch *EmbeddingBatch, model search.Space, photo search.Photo) error {
	limited, cancel := context.WithTimeout(ctx, worker.options.Timeout)
	defer cancel()
	vector, err := worker.send(limited, batch, model, photo)
	if err != nil {
		if limited.Err() != nil {
			// The error only says what was cut off.
			return &embeddingFailure{code: "embedding.timeout", again: true}
		}
		return err
	}
	defer clear(vector)
	// The provider has done its work, so its result is kept even if the time for
	// the photo is over by now.
	return worker.repository.Store(ctx, model, photo, vector)
}

// send returns what the provider makes of the picture of a photo.
func (worker *EmbeddingWorker) send(ctx context.Context, batch *EmbeddingBatch, model search.Space, photo search.Photo) ([]float32, error) {
	data, err := worker.loadPicture(ctx, model, photo)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	authorize := func(ctx context.Context) error { return worker.repository.Authorize(ctx, model, photo) }
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	vector, err := batch.Provider.EmbedImage(providers.WithEmbeddingEgressAuthorization(ctx, authorize), model, "image/jpeg", data)
	var refused *providers.ProviderError
	if errors.As(err, &refused) && !errors.Is(err, providers.ErrProviderConfigMismatch) &&
		!errors.Is(err, providers.ErrProviderNotConfigured) && !errors.Is(err, providers.ErrSpaceMismatch) {
		return nil, providerFailure(refused)
	}
	return vector, err
}

func providerFailure(refused *providers.ProviderError) *embeddingFailure {
	failure := &embeddingFailure{code: "embedding.provider_unavailable", again: refused.Retryable || refused.Code == "provider.authentication"}
	if code := strings.TrimPrefix(refused.Code, "provider."); code != "" && len(code) <= 80 {
		failure.code = "embedding.provider_" + code
	}
	return failure
}

// loadPicture reads the preview of a photo. If its file is gone, a new preview
// is made, and the photo turns up again when that is ready.
func (worker *EmbeddingWorker) loadPicture(ctx context.Context, model search.Space, photo search.Photo) ([]byte, error) {
	picture, err := worker.repository.Open(ctx, model, photo)
	if err != nil {
		return nil, err
	}
	data, err := readPicture(ctx, worker.stores, worker.converter, picture, worker.options.MaximumBytes)
	if errors.Is(err, storage.ErrObjectNotFound) {
		if err := worker.repository.PictureLost(ctx, picture.ID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: its preview is gone", search.ErrNotPermitted)
	}
	return data, err
}

// readPicture reads a preview as a JPEG, whatever its file is. The error is
// storage.ErrObjectNotFound if it is gone, and otherwise an embeddingFailure.
func readPicture(
	ctx context.Context, stores map[string]storage.ObjectStore, converter *media.Converter, picture previews.File, maximum int64,
) ([]byte, error) {
	if picture.Bytes < 1 || picture.Bytes > maximum {
		return nil, &embeddingFailure{code: "embedding.input_size"}
	}
	store, exists := stores[picture.BackendKey]
	if !exists {
		return nil, &embeddingFailure{code: "embedding.store_unavailable", again: true}
	}
	object, err := store.Open(ctx, picture.ObjectKey, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return nil, err
	}
	var data []byte
	if err == nil {
		data, err = io.ReadAll(io.LimitReader(object.Reader, picture.Bytes+1))
		err = errors.Join(err, object.Reader.Close())
	}
	switch {
	case err != nil || int64(len(data)) != picture.Bytes:
		clear(data)
		return nil, &embeddingFailure{code: "embedding.object_read", again: true}
	case !embeddingInputIntegrityValid(data, picture.SHA256):
		clear(data)
		return nil, &embeddingFailure{code: "embedding.object_integrity"}
	}
	if picture.Format != media.PreviewJXL {
		return data, nil
	}
	defer clear(data)
	converted, err := converter.JPEG(ctx, picture.ID, func(context.Context) ([]byte, error) { return data, nil })
	if err != nil {
		return nil, &embeddingFailure{code: "embedding.object_conversion", again: true}
	}
	if int64(len(converted)) > maximum { // A JPEG is larger.
		clear(converted)
		return nil, &embeddingFailure{code: "embedding.input_size"}
	}
	return converted, nil
}

func embeddingInputIntegrityValid(data []byte, expected string) bool {
	decoded, err := hex.DecodeString(expected)
	if err != nil || len(decoded) != sha256.Size {
		return false
	}
	digest := sha256.Sum256(data)
	return subtle.ConstantTimeCompare(digest[:], decoded) == 1
}
