package workers

import (
	"context"
	"errors"
	"io"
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

// FaceFinder finds the faces in one picture, and has a vector of a model for each.
type FaceFinder interface {
	FindFaces(context.Context, media.Original, func([]media.Face) error) error
	DescribeFaces(ctx context.Context, model string, cutOuts []media.CutOut) ([][]float32, error)
}

// searchesFaces says whether a photo that is read now is searched on the way.
func (worker *MediaWorker) searchesFaces(ctx context.Context) bool {
	if worker.options.Faces == nil || worker.options.FaceFinder == nil {
		return false
	}
	enabled, err := worker.options.Faces.Enabled(ctx)
	return enabled && err == nil
}

// useFaces does what a photo lacks: the search for its faces, and their vectors.
// Every step is kept, so another try goes on after the last one that worked.
func (worker *MediaWorker) useFaces(ctx context.Context, job jobs.Job) (previews.Work, jobs.Job, error) {
	if worker.options.Faces == nil || worker.options.FaceFinder == nil {
		return previews.Work{}, jobs.Job{}, previewOutage("media.renderer_unavailable", "the search for faces is not available on this worker")
	}
	work, err := worker.options.Faces.Load(ctx, job)
	if err != nil {
		return work.Work, jobs.Job{}, err
	}
	if !work.Searched {
		if waiting, err := worker.searchPhoto(ctx, job.CurrentLease(), work); err != nil {
			return work.Work, jobs.Job{}, err
		} else if waiting != nil {
			return work.Work, *waiting, nil
		}
	}
	for _, model := range work.Models {
		if err := worker.describeFaces(ctx, job.CurrentLease(), work.Work, model); err != nil {
			return work.Work, jobs.Job{}, err
		}
	}
	ended, err := worker.options.Faces.Complete(ctx, job.CurrentLease(), work.Work)
	return work.Work, ended, err
}

// sortPeople gives new faces to people. It needs the database only.
func (worker *MediaWorker) sortPeople(ctx context.Context, job jobs.Job) (previews.Work, jobs.Job, error) {
	if worker.options.Faces == nil {
		return previews.Work{}, jobs.Job{}, previewOutage("media.renderer_unavailable", "the search for faces is not available on this worker")
	}
	ended, err := worker.options.Faces.SortPeople(ctx, job)
	return previews.Work{}, ended, err
}

// searchPhoto finds the faces in a photo that was read before, in the large preview
// if there is one. If the original has to be fetched first, the job is already back
// in the queue and comes as the result.
func (worker *MediaWorker) searchPhoto(ctx context.Context, lease jobs.Lease, work faces.Work) (waiting *jobs.Job, err error) {
	destination, err := worker.pictureStore(work.Work)
	if err != nil {
		return nil, err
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
		waiting, err = worker.withOriginal(ctx, lease, work.Work, search)
	}
	if err != nil || waiting != nil {
		return waiting, err
	}
	ctx, finish := observability.Start(ctx, observability.MediaPublish)
	err = worker.options.Faces.Publish(ctx, lease, work.Work, found)
	finish(observability.OutcomeForError(err))
	return nil, err
}

// describeFaces makes the vectors that a model lacks, from the cut-outs.
func (worker *MediaWorker) describeFaces(ctx context.Context, lease jobs.Lease, work previews.Work, model string) (err error) {
	unknown, err := worker.options.Faces.Unknown(ctx, work, model)
	if err != nil || len(unknown) == 0 {
		return err
	}
	ctx, finish := observability.Start(ctx, observability.MediaFaceVectors)
	defer func() { finish(observability.OutcomeForError(err)) }()
	cutOuts := make([]media.CutOut, len(unknown))
	for index, face := range unknown {
		if face.CutOut.JPEG, err = worker.readCutOut(ctx, face); err != nil {
			return err
		}
		cutOuts[index] = face.CutOut
	}
	vectors, err := worker.options.FaceFinder.DescribeFaces(ctx, model, cutOuts)
	if err != nil {
		return err
	}
	return worker.options.Faces.PublishVectors(ctx, lease, work, model, unknown, vectors)
}

func (worker *MediaWorker) readCutOut(ctx context.Context, face faces.Unknown) ([]byte, error) {
	store, exists := worker.stores[face.BackendKey]
	if !exists {
		return nil, previewOutage("media.store_unavailable", "the store of a cut-out is not available on this worker")
	}
	key, err := storage.FaceObjectKey(face.ID)
	if err != nil {
		return nil, err
	}
	opened, err := store.Open(ctx, key, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return nil, &previewFailure{Failure: jobs.Failure{Code: "media.object_missing", Message: "the cut-out of a face is missing in its store"}}
	}
	if err != nil {
		return nil, previewOutage("media.object_read", "a cut-out could not be read")
	}
	defer opened.Reader.Close() //nolint:errcheck // Only read.
	contents, err := io.ReadAll(io.LimitReader(opened.Reader, maximumPreviewBytes))
	if err != nil {
		return nil, previewOutage("media.object_read", "a cut-out could not be read")
	}
	return contents, nil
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
