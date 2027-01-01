package workers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	// outageDelay is how long a job waits when a disk is full or a source does not
	// answer. For previews, a page that shows the photo ends the wait.
	outageDelay = time.Minute
	// codeWorkerStopped is the failure of a job whose worker stops. Another one can
	// take it at once.
	codeWorkerStopped = "media.worker_stopped"
	// maximumPreviewBytes is far above the largest picture, which has 64 megapixels.
	maximumPreviewBytes = 128 << 20
	// cleanUpTime is how long the deletion of old files may keep the queue from getting
	// more photos.
	cleanUpTime = 2 * time.Second
)

// previewUpkeep says when the preview tasks without a job are due again.
type previewUpkeep struct {
	topUp   time.Time
	cleanUp time.Time
}

// MaintainPreviews gives a nearly empty queue more photos and deletes files that
// are due. It is called every few seconds, and most calls return at once.
func (worker *MediaWorker) MaintainPreviews(ctx context.Context) error {
	now := time.Now()
	var topUpErr, cleanUpErr error
	if worker.advanced.Swap(false) || now.After(worker.upkeep.topUp) {
		worker.upkeep.topUp = now.Add(30 * time.Second)
		var complete bool
		if complete, topUpErr = worker.options.Previews.TopUp(ctx); topUpErr == nil && worker.options.Faces != nil {
			var searched bool
			searched, topUpErr = worker.options.Faces.TopUp(ctx)
			complete = complete && searched
		}
		if complete {
			worker.upkeep.topUp = now.Add(10 * time.Minute)
		}
	}
	if now.After(worker.upkeep.cleanUp) {
		var complete bool
		complete, cleanUpErr = worker.options.Previews.CleanUp(ctx, time.Now().Add(cleanUpTime), worker.deletePreviewFile)
		worker.upkeep.cleanUp = now.Add(10 * time.Second)
		if complete {
			worker.upkeep.cleanUp = now.Add(time.Hour)
		}
	}
	return errors.Join(topUpErr, cleanUpErr)
}

func (worker *MediaWorker) deletePreviewFile(ctx context.Context, storeKey, objectKey string) error {
	store, exists := worker.stores[storeKey]
	if !exists {
		return errors.New("the store is not available on this worker")
	}
	if err := store.Delete(ctx, objectKey); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
		return err
	}
	return nil
}

// PreviewRenderer makes the pictures of one original.
type PreviewRenderer interface {
	RenderPreviews(context.Context, media.Original, []media.PreviewSize, media.PreviewEncoding, func(media.PreviewFile) error) error
}

// previewFailure is an error with the short code that the job keeps.
type previewFailure struct {
	jobs.Failure
	// outage says that the photo is not to blame. The job then waits and keeps
	// its attempts.
	outage bool
}

func (failure *previewFailure) Error() string { return failure.Code }

func previewOutage(code, message string) error {
	return &previewFailure{Failure: jobs.Failure{Code: code, Message: message, Retryable: true}, outage: true}
}

// processPictures runs a job that needs the picture of one photo: for the previews
// that are missing, or for its faces.
func (worker *MediaWorker) processPictures(
	ctx context.Context, job jobs.Job, summary *MediaSummary,
	run func(context.Context, jobs.Job) (previews.Work, jobs.Job, error),
) error {
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	work, ended, err := run(jobContext, job)
	if err != nil {
		if ctx.Err() != nil {
			err = previewOutage(codeWorkerStopped, "media worker stopped before completion")
		}
		summary.cause = media.Cause(err)
		// The result is written down even when the worker is stopping.
		endContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		ended, err = worker.endPreviewJob(endContext, job, work, err)
	}
	if errors.Is(err, jobs.ErrLeaseLost) {
		return nil // Another worker has the job now.
	}
	if err != nil {
		return fmt.Errorf("end %s job: %w", job.Kind, err)
	}
	// A job that waits or was cancelled would lead to the same photos again.
	if ended.Priority <= previews.PriorityRest && (ended.State == jobs.StateSucceeded || ended.State == jobs.StateDead) {
		worker.advanced.Store(true)
	}
	if ended.State == jobs.StateSucceeded {
		summary.Succeeded++
		return nil
	}
	return countMediaFailure(ended, summary)
}

func (worker *MediaWorker) makePreviews(ctx context.Context, job jobs.Job) (work previews.Work, ended jobs.Job, err error) {
	if worker.options.Previews == nil || worker.options.PreviewRenderer == nil {
		return work, ended, previewOutage("media.renderer_unavailable", "previews are not available on this worker")
	}
	if work, err = worker.options.Previews.Load(ctx, job); err != nil {
		return work, ended, err
	}
	var pictures []previews.Picture
	if len(work.Sizes) > 0 {
		destination, err := worker.pictureStore(work)
		if err != nil {
			return work, ended, err
		}
		waiting, err := worker.withOriginal(ctx, job, work, func(original media.Original) error {
			pictures, err = worker.makePictures(ctx, destination, work, original)
			return err
		})
		if err != nil {
			return work, ended, err
		}
		if waiting != nil {
			return work, *waiting, nil
		}
	}
	ctx, finish := observability.Start(ctx, observability.MediaPublish)
	ended, err = worker.options.Previews.Publish(ctx, job.CurrentLease(), work, pictures)
	finish(observability.OutcomeForError(err))
	return work, ended, err
}

func (worker *MediaWorker) pictureStore(work previews.Work) (storage.ObjectStore, error) {
	store, exists := worker.stores[work.BackendKey]
	if !exists {
		return nil, previewOutage("media.store_unavailable", "the store for previews is not available on this worker")
	}
	return store, nil
}

// withOriginal hands the original of a photo to use. The original and the memory
// are free again when it returns. If the original has to be fetched first, the job
// is already back in the queue and comes as the result.
func (worker *MediaWorker) withOriginal(
	ctx context.Context, job jobs.Job, work previews.Work, use func(media.Original) error,
) (waiting *jobs.Job, err error) {
	if !worker.sourceWithinActiveRuntimeLimits(work.Source.Width, work.Source.Height) {
		return nil, &previewFailure{Failure: activeRuntimeSourceLimitFailure()}
	}
	holdContext, finishHold := observability.Start(ctx, observability.InputHold)
	input, err := worker.catalog.AcquireRevisionSourceInput(holdContext, job.CurrentLease(), work.RevisionID)
	finishHold(observability.OutcomeForError(err))
	if err != nil || input.DeferredJob != nil {
		return input.DeferredJob, err
	}
	defer func() { releaseMediaSourceInput(&err, worker.catalog, input.Hold, false) }()
	store, exists := worker.stores[input.BackendKey]
	if !exists {
		return nil, previewOutage("media.store_unavailable", "the store of the original is not available on this worker")
	}
	err = worker.withPicture(ctx, job, store, input.ObjectKey, work.Source, use)
	if lost, discardErr := worker.lostInput(ctx, input.Hold, err); lost || discardErr != nil {
		return nil, errors.Join(&previewFailure{Failure: inputLost}, discardErr)
	}
	if errors.Is(err, storage.ErrObjectNotFound) {
		return nil, &previewFailure{Failure: jobs.Failure{Code: "media.object_missing", Message: "the original is missing in its store"}}
	}
	return nil, err
}

// withPicture opens a file and hands it to use as soon as there is memory for it.
func (worker *MediaWorker) withPicture(
	ctx context.Context, job jobs.Job, store storage.ObjectStore, key string, picture media.Original, use func(media.Original) error,
) error {
	releaseMemory, err := worker.reserveMemory(ctx, job, media.PhotoMemory(picture.Format, picture.Width, picture.Height, false))
	if err != nil {
		return err
	}
	defer releaseMemory()
	opened, err := store.Open(ctx, key, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return err
	}
	if err != nil {
		return previewOutage("media.object_read", "the original could not be read")
	}
	defer opened.Reader.Close() //nolint:errcheck // Only read.
	picture.Reader = opened.Reader
	return use(picture)
}

// newPreviews says what a photo gets that is about to be read. Without sizes, a job
// makes its previews later.
func (worker *MediaWorker) newPreviews(ctx context.Context, target catalog.InspectionTarget) previews.Work {
	if worker.options.Previews == nil || worker.options.PreviewRenderer == nil {
		return previews.Work{}
	}
	work, err := worker.options.Previews.LoadNew(ctx, target.AssetID, target.LibraryID, target.RevisionID)
	if _, exists := worker.stores[work.BackendKey]; err != nil || !exists {
		return previews.Work{}
	}
	return work
}

// useNewPhoto makes the previews of a photo while it is read, and searches it for
// faces. If one of that does not work, the photo is shown all the same, and a job
// tries again. The search comes first and leaves a smaller picture for the previews.
func (worker *MediaWorker) useNewPhoto(
	ctx context.Context, work previews.Work, original media.Original, searchFaces bool,
) (made previews.Finished, found faces.Finished) {
	destination, exists := worker.stores[work.BackendKey]
	if !exists {
		return made, found
	}
	// What has been read still has to be written down, so not all the time is for this.
	if deadline, limited := ctx.Deadline(); limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(deadline)*3/4)
		defer cancel()
	}
	if searchFaces {
		if seen, err := worker.findFaces(ctx, destination, work, original); err == nil {
			found = faces.Finished{Searched: true, Work: work, Faces: seen}
		}
	}
	if pictures, err := worker.makePictures(ctx, destination, work, original); err == nil {
		made = previews.Finished{Work: work, Pictures: pictures}
	}
	return made, found
}

// makePictures writes the files of the wanted pictures. They are on the disk when it
// returns.
func (worker *MediaWorker) makePictures(
	ctx context.Context, destination storage.ObjectStore, work previews.Work, original media.Original,
) (pictures []previews.Picture, err error) {
	// The names have to be on the list of files to delete, and that on the disk, before
	// there are files. The pictures take longer than that, so nobody waits for it.
	reserve := sync.OnceValues(func() ([]string, error) { return worker.options.Previews.Reserve(ctx, work) })
	go reserve()    //nolint:errcheck // Whoever needs a name gets the error.
	defer reserve() //nolint:errcheck // It must not go on without this job.
	renderContext, finish := observability.Start(ctx, observability.MediaRender)
	defer func() { finish(observability.OutcomeForError(err)) }()
	written := newFiles{store: destination}
	err = worker.options.PreviewRenderer.RenderPreviews(renderContext, original, work.Sizes, work.Encoding, func(file media.PreviewFile) error {
		ids, err := reserve()
		if err != nil {
			return err
		}
		// The largest comes first, but the ending of each name belongs to its size.
		id := ids[slices.Index(work.Sizes, file.Size)]
		key, err := storage.PreviewObjectKey(id, work.Encoding.For(file.Size).Format.Ending())
		if err != nil {
			return err
		}
		stored, err := written.add(ctx, key, file.Reader)
		pictures = append(pictures, previews.Picture{
			ID: id, Size: file.Size, Width: file.Width, Height: file.Height, Bytes: stored.Bytes, SHA256: stored.SHA256,
			Fingerprint: file.Fingerprint,
		})
		return err
	})
	if err == nil {
		err = written.sync(ctx)
	}
	return pictures, err
}

// newFiles are the files that a photo gets. Waiting for the disk once for all of them
// is several times as fast as doing it for each.
type newFiles struct {
	store storage.ObjectStore
	keys  []string
}

func (files *newFiles) add(ctx context.Context, key string, contents io.Reader) (storage.ObjectInfo, error) {
	stored, err := files.store.Create(ctx, key, contents, maximumPreviewBytes)
	files.keys = append(files.keys, key)
	return stored, storeFailure(ctx, err)
}

func (files *newFiles) sync(ctx context.Context) error {
	if len(files.keys) == 0 {
		return nil
	}
	return storeFailure(ctx, files.store.Sync(ctx, files.keys...))
}

func storeFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return previewOutage("media.preview_store", "the preview could not be written to its store")
	}
	return nil
}

// storeFile writes one file that can take the place of a lost one, so it must not be
// there before it is complete.
func storeFile(ctx context.Context, store storage.ObjectStore, key string, contents io.Reader) (storage.StagedObject, error) {
	staged, err := store.Stage(ctx, contents, maximumPreviewBytes)
	if err == nil {
		if _, err = store.Commit(ctx, staged, key); err != nil {
			_ = store.Abort(context.WithoutCancel(ctx), staged)
		}
	}
	if err := storeFailure(ctx, err); err != nil {
		return storage.StagedObject{}, err
	}
	return staged, nil
}

// endPreviewJob decides what an error means for the job: there is nothing to do
// for the photo any more, the job waits for better times, or it uses up an attempt.
func (worker *MediaWorker) endPreviewJob(ctx context.Context, job jobs.Job, work previews.Work, cause error) (jobs.Job, error) {
	if errors.Is(cause, previews.ErrGone) || errors.Is(cause, catalog.ErrSourceAuthorityLost) ||
		errors.Is(cause, catalog.ErrNotFound) || errors.Is(cause, jobs.ErrCancellationRequested) {
		return worker.options.Previews.Cancel(ctx, job)
	}
	failure := classifyPreviewFailure(cause)
	if failure.outage {
		return worker.postpone(ctx, job.CurrentLease(), failure.Failure)
	}
	if work.AssetID == "" { // It is not known which version it was.
		return worker.jobs.Fail(ctx, job.CurrentLease(), failure.Failure)
	}
	return worker.options.Previews.Fail(ctx, job, work, failure.Failure)
}

// postpone puts a job off that has failed through no fault of the photo. It keeps
// its attempts.
func (worker *MediaWorker) postpone(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	var job jobs.Job
	var err error
	switch failure.Code {
	case media.CodeToolResources:
		// The photo may be too much for this machine, so the job waits longer
		// every time.
		job, err = worker.jobs.Defer(ctx, lease, failure)
	case codeWorkerStopped:
		job, err = worker.jobs.DeferFor(ctx, lease, failure, time.Second)
	default:
		job, err = worker.jobs.DeferFor(ctx, lease, failure, outageDelay)
	}
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.jobs.AcknowledgeCancellation(ctx, lease)
	}
	return job, err
}

func classifyPreviewFailure(cause error) previewFailure {
	var failure *previewFailure
	switch {
	case errors.As(cause, &failure):
		return *failure
	case errors.Is(cause, catalog.ErrSourceInputUnavailable):
		return previewFailure{outage: true, Failure: jobs.Failure{
			Code: "media.source_input_unavailable", Message: "temporary source input is unavailable", Retryable: true,
		}}
	case errors.Is(cause, catalog.ErrSourceInputCapacity):
		return previewFailure{outage: true, Failure: jobs.Failure{
			Code: "media.source_input_capacity", Message: "temporary source input capacity is exhausted", Retryable: true,
		}}
	}
	code, message, retryable := media.ClassifyRenderError(cause)
	return previewFailure{
		Failure: jobs.Failure{Code: code, Message: message, Retryable: retryable},
		outage:  media.IsOutage(code),
	}
}
