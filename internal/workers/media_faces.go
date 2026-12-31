package workers

import (
	"bytes"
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
	CutOutAgain(context.Context, media.Original, []media.Face, func([]media.Face) error) error
	RefineMarked(context.Context, media.Original, media.Box, bool, func(media.MarkedFace) error) error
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
		if waiting, err := worker.searchPhoto(ctx, job, work); err != nil {
			return work.Work, jobs.Job{}, err
		} else if waiting != nil {
			return work.Work, *waiting, nil
		}
	}
	for _, model := range work.Models {
		if waiting, err := worker.describeFaces(ctx, job, work.Work, model); err != nil {
			return work.Work, jobs.Job{}, err
		} else if waiting != nil {
			return work.Work, *waiting, nil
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
func (worker *MediaWorker) searchPhoto(ctx context.Context, job jobs.Job, work faces.Work) (waiting *jobs.Job, err error) {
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
		format := imageformat.FormatJPEG
		if work.Preview.Format == media.PreviewJXL {
			format = imageformat.FormatJXL
		}
		err = worker.withPicture(ctx, job, store, work.Preview.ObjectKey, media.Original{
			SHA256: work.Preview.SHA256, Bytes: work.Preview.Bytes, Format: format,
			Width: work.Preview.Width, Height: work.Preview.Height,
		}, search)
		for index := range found { // The size counts in pixels of the original.
			found[index].Pixels = int(math.Round(float64(found[index].Pixels) * float64(work.Source.Width) / float64(work.Preview.Width)))
		}
	}
	if errors.Is(err, storage.ErrObjectNotFound) {
		waiting, err = worker.withOriginal(ctx, job, work.Work, search)
	}
	if err != nil || waiting != nil {
		return waiting, err
	}
	ctx, finish := observability.Start(ctx, observability.MediaPublish)
	err = worker.options.Faces.Publish(ctx, job.CurrentLease(), work.Work, found)
	finish(observability.OutcomeForError(err))
	return nil, err
}

// useMarkedFace makes the cut-out of a face that somebody marked, looks for its
// points in that part of the photo and makes their vectors when it finds them.
func (worker *MediaWorker) useMarkedFace(ctx context.Context, job jobs.Job) (previews.Work, jobs.Job, error) {
	if worker.options.Faces == nil || worker.options.FaceFinder == nil {
		return previews.Work{}, jobs.Job{}, previewOutage("media.renderer_unavailable", "the search for faces is not available on this worker")
	}
	mark, err := worker.options.Faces.LoadMark(ctx, job)
	if err != nil {
		return mark.Work, jobs.Job{}, err
	}
	destination, err := worker.pictureStore(mark.Work)
	if err != nil {
		return mark.Work, jobs.Job{}, err
	}
	var marked media.MarkedFace
	var cutOut []byte
	refine := func(picture media.Original) error {
		return worker.options.FaceFinder.RefineMarked(ctx, picture, mark.Area, !mark.SkipPoints, func(found media.MarkedFace) error {
			contents, err := os.ReadFile(found.Face.Path)
			if err != nil {
				return previewOutage("media.temporary_storage", "a cut-out could not be read")
			}
			marked, cutOut = found, contents
			return nil
		})
	}
	usedPreview := false
	err = storage.ErrObjectNotFound
	if mark.Preview.BackendKey != "" {
		if store, exists := worker.stores[mark.Preview.BackendKey]; exists {
			format := imageformat.FormatJPEG
			if mark.Preview.Format == media.PreviewJXL {
				format = imageformat.FormatJXL
			}
			err = worker.withPicture(ctx, job, store, mark.Preview.ObjectKey, media.Original{
				SHA256: mark.Preview.SHA256, Bytes: mark.Preview.Bytes, Format: format,
				Width: mark.Preview.Width, Height: mark.Preview.Height,
			}, refine)
			if err == nil {
				usedPreview = true
			}
		}
	}
	if errors.Is(err, storage.ErrObjectNotFound) {
		var waiting *jobs.Job
		waiting, err = worker.withOriginal(ctx, job, mark.Work, refine)
		if err != nil {
			return mark.Work, jobs.Job{}, err
		}
		if waiting != nil {
			return mark.Work, *waiting, nil
		}
	} else if err != nil {
		return mark.Work, jobs.Job{}, err
	}
	if usedPreview && mark.Preview.Width > 0 && marked.Found {
		marked.Face.Pixels = int(math.Round(float64(marked.Face.Pixels) * float64(mark.Source.Width) / float64(mark.Preview.Width)))
	}
	if err := worker.options.Faces.PrepareMarkCutout(ctx, job.CurrentLease(), mark.Work, mark.FaceID); err != nil {
		return mark.Work, jobs.Job{}, err
	}
	key, err := storage.FaceObjectKey(mark.FaceID)
	if err != nil {
		return mark.Work, jobs.Job{}, err
	}
	if err := destination.Delete(ctx, key); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
		return mark.Work, jobs.Job{}, previewOutage("media.object_delete", "a cut-out could not be replaced")
	}
	staged, err := storeFile(ctx, destination, key, bytes.NewReader(cutOut))
	if err != nil {
		return mark.Work, jobs.Job{}, err
	}
	vectors := map[string][]float32{}
	if marked.Found {
		cut := media.CutOut{JPEG: cutOut, Area: marked.Face.CutOut, Landmarks: marked.Face.Landmarks}
		for _, model := range mark.Models {
			described, err := worker.options.FaceFinder.DescribeFaces(ctx, model, []media.CutOut{cut})
			if err != nil {
				return mark.Work, jobs.Job{}, err
			}
			if len(described) != 1 {
				return mark.Work, jobs.Job{}, errors.New("a model has not described the marked face")
			}
			vectors[model] = described[0]
		}
	}
	if err := worker.options.Faces.PublishMark(ctx, job.CurrentLease(), mark.Work, mark.FaceID, marked, staged.Bytes, staged.SHA256, vectors); err != nil {
		return mark.Work, jobs.Job{}, err
	}
	ended, err := worker.options.Faces.Complete(ctx, job.CurrentLease(), mark.Work)
	return mark.Work, ended, err
}

// describeFaces makes the vectors that a model lacks, from the cut-outs. If some of
// those are lost and the original has to be fetched for new ones, the job is already
// back in the queue and comes as the result.
func (worker *MediaWorker) describeFaces(ctx context.Context, job jobs.Job, work previews.Work, model string) (waiting *jobs.Job, err error) {
	unknown, err := worker.options.Faces.Unknown(ctx, work, model)
	if err != nil || len(unknown) == 0 {
		return nil, err
	}
	if waiting, err := worker.readCutOuts(ctx, job, work, unknown); err != nil || waiting != nil {
		return waiting, err
	}
	ctx, finish := observability.Start(ctx, observability.MediaFaceVectors)
	defer func() { finish(observability.OutcomeForError(err)) }()
	cutOuts := make([]media.CutOut, len(unknown))
	for index, face := range unknown {
		cutOuts[index] = face.CutOut
	}
	vectors, err := worker.options.FaceFinder.DescribeFaces(ctx, model, cutOuts)
	if err != nil {
		return nil, err
	}
	return nil, worker.options.Faces.PublishVectors(ctx, job.CurrentLease(), work, model, unknown, vectors)
}

// readCutOuts fills in the pictures of faces. Those that are gone are cut out again
// from the original. A new search would find other faces, and nobody would know any
// more whose they are.
func (worker *MediaWorker) readCutOuts(ctx context.Context, job jobs.Job, work previews.Work, wanted []faces.Unknown) (waiting *jobs.Job, err error) {
	var lost []media.Face
	var places []int
	for index := range wanted {
		face := &wanted[index]
		face.CutOut.JPEG, err = worker.readCutOut(ctx, *face)
		if errors.Is(err, storage.ErrObjectNotFound) {
			lost, places = append(lost, media.Face{CutOut: face.CutOut.Area, Pixels: face.Pixels}), append(places, index)
		} else if err != nil {
			return nil, err
		}
	}
	if len(lost) == 0 {
		return nil, nil
	}
	var made []faces.Face
	waiting, err = worker.withOriginal(ctx, job, work, func(original media.Original) error {
		return worker.options.FaceFinder.CutOutAgain(ctx, original, lost, func(again []media.Face) error {
			for index, face := range again {
				place := &wanted[places[index]]
				staged, err := storeCutOut(ctx, worker.stores[place.BackendKey], place.ID, face.Path)
				if err != nil {
					return err
				}
				made = append(made, faces.Face{Face: face, ID: place.ID, Bytes: staged.Bytes, SHA256: staged.SHA256})
				if place.CutOut.JPEG, err = worker.readCutOut(ctx, *place); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil || waiting != nil {
		return waiting, err
	}
	return nil, worker.options.Faces.Renew(ctx, job.CurrentLease(), work, made)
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
		return nil, err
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
		written := newFiles{store: destination}
		for index, face := range seen {
			stored, err := addCutOut(ctx, &written, ids[index], face.Path)
			if err != nil {
				return err
			}
			found = append(found, faces.Face{Face: face, ID: ids[index], Bytes: stored.Bytes, SHA256: stored.SHA256})
		}
		return written.sync(ctx)
	})
	return found, err
}

func addCutOut(ctx context.Context, written *newFiles, id, path string) (storage.ObjectInfo, error) {
	key, err := storage.FaceObjectKey(id)
	if err != nil {
		return storage.ObjectInfo{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return storage.ObjectInfo{}, previewOutage("media.temporary_storage", "a cut-out could not be read")
	}
	defer file.Close() //nolint:errcheck // Only read.
	return written.add(ctx, key, file)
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
