package workers

import (
	"context"
	"errors"
	"math"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// FaceFinder finds the faces in one picture.
type FaceFinder interface {
	FindFaces(context.Context, media.Original, func([]media.Face) error) error
}

// searchesFaces says whether a photo that is read now is searched on the way.
func (worker *MediaWorker) searchesFaces(ctx context.Context) bool {
	if worker.options.Faces == nil || worker.options.FaceFinder == nil {
		return false
	}
	enabled, err := worker.options.Faces.Enabled(ctx)
	return enabled && err == nil
}

// searchPhoto finds the faces in a photo that was read before, in the large preview
// if there is one.
func (worker *MediaWorker) searchPhoto(ctx context.Context, job jobs.Job) (previews.Work, jobs.Job, error) {
	if worker.options.Faces == nil || worker.options.FaceFinder == nil {
		return previews.Work{}, jobs.Job{}, previewOutage("media.renderer_unavailable", "the search for faces is not available on this worker")
	}
	work, err := worker.options.Faces.Load(ctx, job)
	if err != nil {
		return work.Work, jobs.Job{}, err
	}
	destination, err := worker.pictureStore(work.Work)
	if err != nil {
		return work.Work, jobs.Job{}, err
	}
	var found []faces.Face
	search := func(picture media.Original) (err error) {
		found, err = worker.findFaces(ctx, destination, work.Work, picture)
		return err
	}
	err = storage.ErrObjectNotFound
	if store, exists := worker.stores[work.Preview.BackendKey]; exists {
		err = worker.withPicture(ctx, store, work.Preview.ObjectKey, media.Original{
			SHA256: work.Preview.SHA256, Bytes: work.Preview.Bytes, Format: imageformat.FormatJPEG,
			Width: work.Preview.Width, Height: work.Preview.Height,
		}, search)
		for index := range found { // The size counts in pixels of the original.
			found[index].Pixels = int(math.Round(float64(found[index].Pixels) * float64(work.Source.Width) / float64(work.Preview.Width)))
		}
	}
	if errors.Is(err, storage.ErrObjectNotFound) {
		var waiting *jobs.Job
		if waiting, err = worker.withOriginal(ctx, job.CurrentLease(), work.Work, search); waiting != nil {
			return work.Work, *waiting, err
		}
	}
	if err != nil {
		return work.Work, jobs.Job{}, err
	}
	ctx, finish := observability.Start(ctx, observability.MediaPublish)
	ended, err := worker.options.Faces.Publish(ctx, job.CurrentLease(), work.Work, found)
	finish(observability.OutcomeForError(err))
	return work.Work, ended, err
}

// findFaces searches a picture and writes the files of the cut-outs.
func (worker *MediaWorker) findFaces(
	ctx context.Context, destination storage.ObjectStore, work previews.Work, picture media.Original,
) (found []faces.Face, err error) {
	searchContext, finish := observability.Start(ctx, observability.MediaFaces)
	defer func() { finish(observability.OutcomeForError(err)) }()
	err = worker.options.FaceFinder.FindFaces(searchContext, picture, func(seen []media.Face) error {
		if len(seen) == 0 {
			return nil
		}
		ids, err := worker.options.Faces.Reserve(ctx, work.StoreID, len(seen))
		if err != nil {
			return err
		}
		for index, face := range seen {
			staged, err := storeCutOut(ctx, destination, ids[index], face.Path)
			if err != nil {
				return err
			}
			found = append(found, faces.Face{Face: face, ID: ids[index], Bytes: staged.Bytes, SHA256: staged.SHA256})
		}
		return nil
	})
	return found, err
}

func storeCutOut(ctx context.Context, store storage.ObjectStore, id, path string) (storage.StagedObject, error) {
	key, err := storage.FaceObjectKey(id)
	if err != nil {
		return storage.StagedObject{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return storage.StagedObject{}, previewOutage("media.temporary_storage", "a cut-out could not be read")
	}
	defer file.Close() //nolint:errcheck // Only read.
	return storeFile(ctx, store, key, file)
}
