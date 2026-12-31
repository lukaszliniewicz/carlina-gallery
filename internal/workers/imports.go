package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	importLanes = 8
	// lanesPerSource leaves lanes for the others when a source is slow.
	lanesPerSource = 2
	// outagePause is how long a source is left alone that does not answer.
	outagePause = time.Minute
	// longestWait is the most that a photo waits which the gallery has trouble with.
	longestWait = time.Hour
	// importTrouble is the reason in the job of such a photo.
	importTrouble = "import.trouble"
	// inputsPerReclaim is the most that inputStore.Reclaim deletes at once.
	inputsPerReclaim = 16
)

// importKinds are the jobs that fetch originals: for new content, and for photos
// whose temporary copy is gone.
var importKinds = []string{gallerysource.ImportJobKind, "source.input"}

type importer interface {
	TopUpImports(context.Context) (bool, error)
	OpenMaterialization(context.Context, jobs.Lease, string) (gallerysource.MaterializationOriginal, error)
	OpenSourceInput(context.Context, jobs.Lease, string) (gallerysource.SourceInputOriginal, error)
	SourceAnswers(context.Context, string) bool
	FailImport(ctx context.Context, lease jobs.Lease, etag string, failure jobs.Failure) (jobs.Job, error)
	CancelImport(context.Context, jobs.Lease) (jobs.Job, error)
}

type importQueue interface {
	ClaimChoice(context.Context, string, jobs.Choice, string) (jobs.Job, bool, error)
	DeferFor(context.Context, jobs.Lease, jobs.Failure, time.Duration) (jobs.Job, error)
}

type inputStore interface {
	// Cache and Reacquire close the stream in any case.
	Cache(context.Context, jobs.Lease, catalog.SourceCacheRequest, io.ReadCloser) (catalog.SourceCacheResult, error)
	Reacquire(context.Context, jobs.Lease, catalog.SourceInputRequest, io.ReadCloser) error
	Reclaim(context.Context) (int, error)
	RemoveLeftovers(context.Context) error
}

// ImportWorker fetches the originals of photos from their sources. Several
// sources work side by side, and one that does not answer holds up only itself.
type ImportWorker struct {
	jobs     importQueue
	importer importer
	inputs   inputStore
	options  SourceOptions

	// Only the loop of Run touches these.
	running   map[string]int       // jobs per source
	paused    map[string]time.Time // sources that do not answer
	full      time.Time            // until when there is no space for originals
	toppingUp chore
	clearing  chore
	trouble   string // the last one in the log
}

// chore is something that is due again and again.
type chore struct {
	next      time.Time
	complaint string
}

func NewImports(queue importQueue, importer importer, inputs inputStore, options SourceOptions) (*ImportWorker, error) {
	options, err := options.normalized()
	if err != nil {
		return nil, err
	}
	return &ImportWorker{jobs: queue, importer: importer, inputs: inputs, options: options,
		running: make(map[string]int), paused: make(map[string]time.Time)}, nil
}

// importResult is what a finished job means for the next ones.
type importResult struct {
	sourceID     string
	sourceSilent bool // the source does not answer
	noSpace      bool
	trouble      error // the gallery has a problem with this photo alone
	err          error
}

// Run imports photos until the context ends, or until there is nothing left to
// do if once is set. It looks for more after each poll, and as soon as one is urgent.
func (worker *ImportWorker) Run(ctx context.Context, poll time.Duration, urgent <-chan struct{}, once bool, errorOutput io.Writer) error {
	if err := worker.inputs.RemoveLeftovers(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(errorOutput, "temporary copies from before are still there: %s\n", observability.Cause(err)) //nolint:errcheck
	}
	results := make(chan importResult)
	var failure error
	for active := 0; ; {
		if ctx.Err() == nil {
			worker.upkeep(ctx, poll, errorOutput)
		}
		for active < importLanes && failure == nil && ctx.Err() == nil && time.Now().After(worker.full) {
			job, found, err := worker.claim(ctx)
			if !found {
				failure = err
				break
			}
			sourceID := importPayload(job).SourceID
			worker.running[sourceID]++
			active++
			go func() { results <- worker.process(ctx, job, sourceID) }()
		}
		if failure != nil || ctx.Err() != nil || (once && active == 0) {
			for ; active > 0; active-- {
				failure = errors.Join(failure, (<-results).err)
			}
			if ctx.Err() != nil {
				return nil
			}
			return failure
		}
		select {
		case result := <-results:
			active--
			failure = result.err
			if worker.running[result.sourceID]--; worker.running[result.sourceID] == 0 {
				delete(worker.running, result.sourceID)
			}
			if result.sourceSilent {
				worker.paused[result.sourceID] = time.Now().Add(outagePause)
			}
			if result.noSpace {
				worker.full = time.Now().Add(sourceInputRetryDelay)
			}
			if trouble := observability.Cause(result.trouble); trouble != "" && trouble != worker.trouble {
				fmt.Fprintf(errorOutput, "a photo has to wait: %s\n", trouble) //nolint:errcheck
				worker.trouble = trouble
			}
		case <-urgent:
		case <-time.After(poll):
		case <-ctx.Done():
		}
	}
}

// upkeep adds photos to the queue and deletes temporary originals that nobody
// needs any more.
func (worker *ImportWorker) upkeep(ctx context.Context, poll time.Duration, errorOutput io.Writer) {
	worker.toppingUp.do(ctx, errorOutput, func() (time.Duration, error) {
		started := time.Now()
		added, err := worker.importer.TopUpImports(ctx)
		if added {
			return poll, err
		}
		// Looking through many photos that are not selected takes a while. The
		// longer it took in vain, the longer the next time can wait.
		return max(poll, 50*time.Since(started)), err
	})
	worker.clearing.do(ctx, errorOutput, func() (time.Duration, error) {
		for {
			if reclaimed, err := worker.inputs.Reclaim(ctx); err != nil || reclaimed < inputsPerReclaim {
				return poll, err
			}
		}
	})
}

// do does the work if it is due. The work says how long the next time can wait. An
// error is reported once, until it is another one.
func (chore *chore) do(ctx context.Context, errorOutput io.Writer, work func() (time.Duration, error)) {
	if time.Now().Before(chore.next) {
		return
	}
	pause, err := work()
	chore.next = time.Now().Add(pause)
	complaint := ""
	if err != nil && ctx.Err() == nil {
		complaint = observability.Cause(err)
	}
	if complaint != "" && complaint != chore.complaint {
		fmt.Fprintf(errorOutput, "the upkeep of imports failed: %s\n", complaint) //nolint:errcheck
	}
	chore.complaint = complaint
}

func (worker *ImportWorker) claim(ctx context.Context) (jobs.Job, bool, error) {
	var busy []string
	for sourceID, count := range worker.running {
		if count >= lanesPerSource {
			busy = append(busy, sourceID)
		}
	}
	for sourceID, until := range worker.paused {
		if time.Now().Before(until) {
			busy = append(busy, sourceID)
		} else {
			delete(worker.paused, sourceID)
		}
	}
	ctx, finish := observability.Start(ctx, observability.JobClaim)
	job, found, err := worker.jobs.ClaimChoice(ctx, "source", jobs.Choice{Kinds: importKinds, NotSources: busy, Repeatable: true}, worker.options.WorkerID)
	finish(observability.OutcomeForError(err))
	return job, found, err
}

type importJobPayload struct {
	SourceID          string `json:"source_id"`
	MaterializationID string `json:"materialization_id"`
	RevisionID        string `json:"revision_id"`
}

// importPayload may be empty. The importer then finds nothing to do.
func importPayload(job jobs.Job) importJobPayload {
	var payload importJobPayload
	_ = json.Unmarshal(job.Payload, &payload)
	return payload
}

func (worker *ImportWorker) process(ctx context.Context, job jobs.Job, sourceID string) importResult {
	observed, finish := observability.Job(ctx, job.Kind, job.AvailableAt)
	jobContext, cancel := context.WithTimeout(observed, worker.options.JobTimeout)
	defer cancel()
	result := importResult{sourceID: sourceID}
	etag, cause := worker.fetch(jobContext, job)
	if cause == nil {
		finish(observability.OK)
		return result
	}
	// The result is written down even when the worker is stopping.
	endContext, cancelEnd := context.WithTimeout(context.WithoutCancel(observed), 30*time.Second)
	defer cancelEnd()
	ended, err := worker.end(endContext, job, etag, cause, ctx.Err() != nil, &result)
	switch {
	case err != nil && !errors.Is(err, jobs.ErrLeaseLost):
		result.err = fmt.Errorf("end import job: %w", err)
		finish(observability.Failed)
	case ended.State == jobs.StateDead:
		finish(observability.Failed)
	case ended.State == jobs.StateQueued:
		finish(observability.Deferred)
	default:
		finish(observability.Cancelled)
	}
	return result
}

// fetch also returns the ETag of the file that it tried.
func (worker *ImportWorker) fetch(ctx context.Context, job jobs.Job) (string, error) {
	payload := importPayload(job)
	lease := job.CurrentLease()
	if job.Kind == gallerysource.ImportJobKind {
		original, err := worker.importer.OpenMaterialization(ctx, lease, payload.MaterializationID)
		if err == nil {
			_, err = worker.inputs.Cache(ctx, lease, sourceCacheRequest(original), original.Body)
		}
		return original.ETag, err
	}
	original, err := worker.importer.OpenSourceInput(ctx, lease, payload.RevisionID)
	if err == nil {
		err = worker.inputs.Reacquire(ctx, lease, catalog.SourceInputRequest{
			SourceCacheRequest: sourceCacheRequest(original.MaterializationOriginal),
			RevisionID:         original.RevisionID, SHA256: original.ExpectedSHA256,
		}, original.Body)
	}
	return original.ETag, err
}

func sourceCacheRequest(original gallerysource.MaterializationOriginal) catalog.SourceCacheRequest {
	request := catalog.SourceCacheRequest{
		MaterializationID: original.MaterializationID, SourceObjectID: original.SourceObjectID,
		AssetID: original.AssetID, LibraryID: original.LibraryID, BackendKey: original.BackendKey,
		Version: original.Version, Bytes: original.Bytes, MediaType: original.MediaType, Filename: original.Name,
	}
	// An interface that holds the empty publication of a local file is not nil.
	if original.Publication.Valid() {
		request.Publication = original.Publication
	}
	return request
}

// end decides what an error means: the photo is not wanted any more, its file
// cannot be imported, or it has to wait for better times. Only a file that is to
// blame itself uses up attempts.
func (worker *ImportWorker) end(ctx context.Context, job jobs.Job, etag string, cause error, stopping bool,
	result *importResult) (jobs.Job, error) {
	lease := job.CurrentLease()
	var fault *gallerysource.ImportFault
	switch {
	case stopping:
		return worker.wait(ctx, lease, "source.worker_stopped", time.Second)
	case errors.Is(cause, catalog.ErrSourceInputCapacity):
		result.noSpace = true
		return worker.wait(ctx, lease, "source.input_capacity", sourceInputRetryDelay)
	case errors.As(cause, &fault):
		if !worker.importer.SourceAnswers(ctx, result.sourceID) {
			break
		}
		if fault.Code == "" {
			return worker.importer.FailImport(ctx, lease, etag, jobs.Failure{
				Code: gallerysource.FailedUnreadable, Message: "the source did not deliver the file", Retryable: true})
		}
		return worker.importer.FailImport(ctx, lease, etag, jobs.Failure{Code: fault.Code, Message: "the file cannot be fetched"})
	case errors.Is(cause, catalog.ErrInvalidMedia):
		return worker.importer.FailImport(ctx, lease, etag, jobs.Failure{
			Code: gallerysource.FailedBroken, Message: "the file is no photo of its kind"})
	case errors.Is(cause, catalog.ErrSourceVersionChanged):
		return worker.importer.FailImport(ctx, lease, etag, jobs.Failure{
			Code: gallerysource.FailedChanged, Message: "the file changed while it was fetched"})
	case errors.Is(cause, gallerysource.ErrNotFound), errors.Is(cause, gallerysource.ErrTooLarge),
		errors.Is(cause, storage.ErrObjectTooLarge), errors.Is(cause, catalog.ErrNotFound),
		errors.Is(cause, catalog.ErrSourceAuthorityLost), errors.Is(cause, jobs.ErrCancellationRequested):
		return worker.importer.CancelImport(ctx, lease)
	case worker.importer.SourceAnswers(ctx, result.sourceID):
		// The gallery itself has a problem. It may be with this photo only, so the
		// others go on, and this one waits longer each time. An attempt can also have
		// ended for want of space, so the first trouble says nothing about their number.
		result.trouble = cause
		delay := outagePause
		if job.LastErrorCode == importTrouble {
			delay = min(time.Duration(job.AttemptCount)*outagePause, longestWait)
		}
		return worker.wait(ctx, lease, importTrouble, delay)
	}
	result.sourceSilent = true
	return worker.wait(ctx, lease, "source.unavailable", outagePause)
}

func (worker *ImportWorker) wait(ctx context.Context, lease jobs.Lease, code string, delay time.Duration) (jobs.Job, error) {
	job, err := worker.jobs.DeferFor(ctx, lease, jobs.Failure{Code: code, Message: "the import waits", Retryable: true}, delay)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.importer.CancelImport(ctx, lease)
	}
	return job, err
}
