package workers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// photosForSpeed is how many photos say how fast this computer is.
const photosForSpeed = 50

// OwnModelOptions is what the model of the gallery needs to look at photos.
type OwnModelOptions struct {
	Directory string
	// Threads is asked before each batch.
	Threads func(context.Context) (int, error)
	Stores  []storage.ObjectStore
	Logger  *slog.Logger
}

// NewOwnModel makes the worker with the model that the gallery runs itself. It is a part
// of the media worker, because it shares the memory for photos: it only gets what they
// leave, and makes room as soon as one of them has to wait.
func (worker *MediaWorker) NewOwnModel(repository search.OwnModel, options OwnModelOptions) (*EmbeddingWorker, error) {
	return NewEmbedding(repository, nil, options.Stores, media.NewConverter(0), EmbeddingOptions{Begin: func(ctx context.Context) (*EmbeddingBatch, error) {
		threads, err := options.Threads(ctx)
		if err != nil {
			return nil, err
		}
		release := worker.reserveForModel(searchmodel.PicturesMemory)
		if release == nil {
			return nil, nil
		}
		pictures := searchmodel.PicturesIn(options.Directory, threads)
		return &EmbeddingBatch{
			Provider: ownPictures{pictures, options.Logger},
			// While the model looks at one picture, the next one is read.
			AtOnce:      2,
			Interrupted: func() bool { return worker.waiting.Load() > 0 },
			End: func(embedded int, took time.Duration) {
				pictures.Close()
				release()
				if embedded < photosForSpeed {
					return
				}
				if err := repository.SetSpeed(ctx, took.Seconds()/float64(embedded)); err != nil && ctx.Err() == nil {
					options.Logger.Warn("the speed of the search model is not saved", "error", err)
				}
			},
		}, nil
	}})
}

// ownPictures is the half of the model for pictures as a provider.
type ownPictures struct {
	searchmodel.Pictures
	logger *slog.Logger
}

func (pictures ownPictures) EmbedImage(ctx context.Context, _ search.Space, _ string, contents []byte) ([]float32, error) {
	vector, err := pictures.Embed(ctx, contents)
	switch {
	case err == nil:
		return vector, nil
	case errors.Is(err, searchmodel.ErrPicture):
		return nil, &providers.ProviderError{Code: "provider.picture_damaged", Err: err}
	case ctx.Err() == nil:
		pictures.logger.Warn("the model for search has failed", "error", observability.Cause(err), "cause", media.Cause(err))
	}
	return nil, &providers.ProviderError{Code: "provider.unavailable", Retryable: true, Err: err}
}
