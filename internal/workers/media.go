// Package workers contains bounded durable-job orchestration. Native image
// decoding remains in the media package and catalog persistence remains in the
// catalog package.
package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"golang.org/x/sync/semaphore"
)

const defaultMediaJobTimeout = 15 * time.Minute

// ErrMediaJobProcessing marks a failure while processing a claimed media job.
// Callers must not treat a batch containing this error as a clean stop.
var ErrMediaJobProcessing = errors.New("media job processing failed")

const (
	mediaInspectionJobKind = "media.inspect"
	// mediaClaimInterval is the pause between two looks for jobs while others run.
	mediaClaimInterval = 100 * time.Millisecond
	// mediaPaceInterval is how long another pace takes to apply.
	mediaPaceInterval = 2 * time.Second
	// mediaRecoveryInterval is the pause between two looks for new photos whose worker
	// is gone.
	mediaRecoveryInterval = time.Minute
)

type mediaInspector interface {
	Inspect(context.Context, media.InspectionSource) (media.Inspection, error)
}

// DeepZoomRenderer makes all tiles of one photo.
type DeepZoomRenderer interface {
	BeginDeepZoom(context.Context, media.Original, media.DeepZoomPlan) (media.DeepZoomPyramid, error)
}

// MediaOptions bounds one explicit worker run. A service-mode polling loop can
// wrap this later without changing job semantics.
type MediaOptions struct {
	WorkerID string
	// Logger says why a photo could not be processed. Without it, nothing is logged.
	Logger     *slog.Logger
	JobTimeout time.Duration
	// AtOnce says how many jobs may run at a time, and is asked again while they do.
	// One that somebody waits for comes on top. Without it, there is one.
	AtOnce func(context.Context) (int, error)
	// Memory is for the photos that are read at a time.
	Memory                 importsettings.Memory
	DeepZoomRenderer       DeepZoomRenderer
	Previews               *previews.Repository
	PreviewRenderer        PreviewRenderer
	Faces                  *faces.Repository
	FaceFinder             FaceFinder
	MaximumTileBytes       int64
	MaximumSourcePixels    int64
	MaximumSourceDimension int
}

// MediaSummary reports only aggregate outcomes; it contains no media names,
// paths, payloads, or coordinates.
type MediaSummary struct {
	Claimed           int `json:"claimed"`
	Succeeded         int `json:"succeeded"`
	Retried           int `json:"retried"`
	Dead              int `json:"dead"`
	Cancelled         int `json:"cancelled"`
	UnreferencedFiles int `json:"unreferenced_files"`
	// code and cause describe the failure of the one job, for the log: the code
	// that the job keeps and what a tool said.
	code, cause string
}

// MediaWorker consumes media.inspect jobs using configured opaque stores.
type MediaWorker struct {
	catalog          *catalog.Repository
	jobs             *jobs.Repository
	stores           map[string]storage.ObjectStore
	inspector        mediaInspector
	deepZoomRenderer DeepZoomRenderer
	sharedMemory     *semaphore.Weighted
	waitedMemory     *semaphore.Weighted
	// waiting is how many photos wait for sharedMemory.
	waiting atomic.Int32
	// recoverEvery is mediaRecoveryInterval except in tests.
	recoverEvery time.Duration
	// genericFailure is injectable only for focused worker tests. Production
	// instances leave it nil and use the durable jobs repository below.
	genericFailure func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	options        MediaOptions
	upkeep         previewUpkeep
	// advanced says that a job for the rest of the library is done, so there may be
	// more to do.
	advanced atomic.Bool
}

// NewMedia validates the worker's bounded dependencies.
func NewMedia(
	catalogRepository *catalog.Repository,
	jobRepository *jobs.Repository,
	stores []storage.ObjectStore,
	inspector mediaInspector,
	options MediaOptions,
) (*MediaWorker, error) {
	if catalogRepository == nil || jobRepository == nil || inspector == nil {
		return nil, fmt.Errorf("media worker requires catalog, jobs, and inspector dependencies")
	}
	options.WorkerID = strings.TrimSpace(options.WorkerID)
	if options.WorkerID == "" || len(options.WorkerID) > 200 {
		return nil, fmt.Errorf("media worker ID must contain between 1 and 200 bytes")
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultMediaJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return nil, fmt.Errorf("media job timeout must be between 1s and 23h")
	}
	if options.AtOnce == nil {
		options.AtOnce = func(context.Context) (int, error) { return 1, nil }
	}
	if options.Memory == (importsettings.Memory{}) {
		options.Memory = importsettings.MemoryOn(computer.Computer{})
	}
	if options.MaximumTileBytes == 0 {
		options.MaximumTileBytes = 512 << 20
	}
	if options.MaximumTileBytes < 1 || options.MaximumTileBytes > 2<<30 {
		return nil, fmt.Errorf("maximum tile bytes must be between 1 and 2147483648")
	}
	if (options.MaximumSourcePixels == 0) != (options.MaximumSourceDimension == 0) ||
		options.MaximumSourcePixels < 0 || options.MaximumSourcePixels > 2_000_000_000 ||
		options.MaximumSourceDimension < 0 || options.MaximumSourceDimension > 1_000_000 {
		return nil, fmt.Errorf("maximum media source dimensions are invalid")
	}
	storeMap := make(map[string]storage.ObjectStore, len(stores))
	for _, store := range stores {
		if store == nil || strings.TrimSpace(store.BackendKey()) == "" {
			return nil, fmt.Errorf("media worker store is invalid")
		}
		if _, exists := storeMap[store.BackendKey()]; exists {
			return nil, fmt.Errorf("media worker store key %q is duplicated", store.BackendKey())
		}
		storeMap[store.BackendKey()] = store
	}
	if len(storeMap) == 0 {
		return nil, fmt.Errorf("media worker requires at least one object store")
	}
	worker := &MediaWorker{
		catalog: catalogRepository, jobs: jobRepository, stores: storeMap,
		inspector: inspector, deepZoomRenderer: options.DeepZoomRenderer,
		sharedMemory: semaphore.NewWeighted(options.Memory.Shared), waitedMemory: semaphore.NewWeighted(options.Memory.Waited),
		recoverEvery: mediaRecoveryInterval, options: options,
	}
	return worker, nil
}

type mediaJobResult struct {
	summary MediaSummary
	err     error
	waited  bool
}

func mergeMediaSummary(destination *MediaSummary, source MediaSummary) {
	destination.Succeeded += source.Succeeded
	destination.Retried += source.Retried
	destination.Dead += source.Dead
	destination.Cancelled += source.Cancelled
	destination.UnreferencedFiles += source.UnreferencedFiles
}

// RunOnce runs the jobs that are there or come in while it runs, up to maximumJobs of
// them. How many run at a time is up to the pace, and whether a photo of theirs is read
// also to the memory.
func (worker *MediaWorker) RunOnce(ctx context.Context, maximumJobs int) (MediaSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return MediaSummary{}, fmt.Errorf("media maximum jobs must be between 1 and 10000")
	}
	recovered := time.Time{}
	recoverInspections := func() error {
		if time.Since(recovered) < worker.recoverEvery {
			return nil
		}
		recovered = time.Now()
		if _, err := worker.catalog.ReapExpiredInspections(ctx, min(maximumJobs, 1000)); err != nil {
			return fmt.Errorf("reap expired media inspections: %w", err)
		}
		return nil
	}
	if err := recoverInspections(); err != nil {
		return MediaSummary{}, err
	}
	places, asked := 1, time.Time{}
	return runMediaJobs(ctx, maximumJobs, func() int {
		if time.Since(asked) > mediaPaceInterval {
			asked = time.Now()
			if found, err := worker.options.AtOnce(ctx); err == nil {
				places = found
			}
		}
		return places
	}, func(ctx context.Context, waited bool) (jobs.Job, bool, error) {
		// So many jobs can take hours.
		if err := recoverInspections(); err != nil {
			return jobs.Job{}, false, err
		}
		return worker.claim(ctx, waited)
	}, worker.process)
}

// claim takes the most urgent job, or only one that somebody waits for. New photos
// come before what goes over the whole library, but not before the pictures that
// other things need.
func (worker *MediaWorker) claim(ctx context.Context, waited bool) (job jobs.Job, found bool, err error) {
	ctx, finish := observability.Start(ctx, observability.JobClaim)
	defer func() { finish(observability.OutcomeForError(err)) }()

	choices := []jobs.Choice{{NotKinds: []string{mediaInspectionJobKind}, LeastPriority: previews.PriorityAI}, {}}
	if waited {
		choices = []jobs.Choice{{NotKinds: []string{mediaInspectionJobKind}, LeastPriority: previews.PriorityNext}}
	}
	for index := range choices {
		choices[index].Repeatable = true
	}
	for _, choice := range choices {
		if job, found, err = worker.jobs.ClaimChoice(ctx, "media", choice, worker.options.WorkerID); err != nil {
			return job, false, fmt.Errorf("claim media job: %w", err)
		}
		if found {
			break
		}
	}
	return job, found, nil
}

type mediaJobClaimer func(ctx context.Context, waited bool) (jobs.Job, bool, error)

type mediaJobProcessor func(context.Context, jobs.Job, *MediaSummary) error

// runMediaJobs runs as many jobs at a time as there are places, which can change
// meanwhile. When all are taken, there is one more for a job that somebody waits for.
func runMediaJobs(
	ctx context.Context, maximumJobs int, places func() int, claim mediaJobClaimer, process mediaJobProcessor,
) (MediaSummary, error) {
	summary, results := MediaSummary{}, make(chan mediaJobResult)
	running, waitedRunning := 0, 0
	var stopped, failed error
	collect := func(result mediaJobResult) {
		if result.waited {
			waitedRunning--
		} else {
			running--
		}
		mergeMediaSummary(&summary, result.summary)
		failed = errors.Join(failed, result.err)
	}
	for failed == nil && summary.Claimed < maximumJobs {
		if stopped = ctx.Err(); stopped != nil {
			break
		}
		waited := running >= places()
		if !waited || waitedRunning == 0 {
			var job jobs.Job
			var found bool
			if job, found, stopped = claim(ctx, waited); stopped != nil {
				break
			}
			if found {
				summary.Claimed++
				if waited {
					waitedRunning++
				} else {
					running++
				}
				go func() {
					result := mediaJobResult{waited: waited}
					result.err = process(ctx, job, &result.summary)
					results <- result
				}()
				continue
			}
		}
		if running+waitedRunning == 0 {
			break
		}
		select {
		case result := <-results:
			collect(result)
		case <-time.After(mediaClaimInterval):
		case <-ctx.Done():
		}
	}
	for running+waitedRunning > 0 {
		collect(<-results)
	}
	if failed != nil {
		return summary, errors.Join(ErrMediaJobProcessing, stopped, failed)
	}
	return summary, stopped
}

func mediaJobOutcome(before, after MediaSummary, resultErr error) observability.Outcome {
	if resultErr != nil {
		return observability.OutcomeForError(resultErr)
	}
	switch {
	case after.Dead > before.Dead:
		return observability.Failed
	case after.Cancelled > before.Cancelled:
		return observability.Cancelled
	case after.Retried > before.Retried:
		return observability.Deferred
	case after.Succeeded > before.Succeeded:
		return observability.OK
	default:
		return observability.OK
	}
}

func (worker *MediaWorker) process(ctx context.Context, job jobs.Job, summary *MediaSummary) (result error) {
	jobContext, finish := observability.Job(ctx, job.Kind, job.AvailableAt)
	before := *summary
	defer func() {
		finish(mediaJobOutcome(before, *summary, result))
		if summary.Dead > before.Dead {
			worker.options.Logger.Warn("a media job has failed for good",
				"job", job.ID, "kind", job.Kind, "code", summary.code, "cause", summary.cause)
		}
	}()

	switch job.Kind {
	case mediaInspectionJobKind:
		return worker.processInspection(jobContext, job, summary)
	case previews.JobKind:
		return worker.processPictures(jobContext, job, summary, worker.makePreviews)
	case faces.JobKind:
		return worker.processPictures(jobContext, job, summary, worker.useFaces)
	case media.FaceMarkJobKind:
		return worker.processPictures(jobContext, job, summary, worker.useMarkedFace)
	case people.JobKind:
		return worker.processPictures(jobContext, job, summary, worker.sortPeople)
	case mediaDeepZoomPyramidJobKind:
		return worker.processDeepZoomPyramid(jobContext, job, summary)
	case mediaDeepZoomReclaimJobKind:
		return worker.processDeepZoomReclaim(jobContext, job, summary)
	default:
		return worker.recordGenericFailure(jobContext, job.CurrentLease(), jobs.Failure{
			Code: "media.unsupported_job", Message: "unsupported media job kind", Retryable: false,
		}, summary)
	}
}

func (worker *MediaWorker) processInspection(ctx context.Context, job jobs.Job, summary *MediaSummary) (result error) {
	lease := job.CurrentLease()
	payload, err := decodeInspectionPayload(job.Payload)
	if err != nil {
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: "media.invalid_payload", Message: "media inspection payload is invalid", Retryable: false,
		}, summary)
	}

	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	target, err := worker.catalog.LoadInspectionTarget(jobContext, lease, payload.RevisionID)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
		}
		failure := jobs.Failure{Code: "media.target_unavailable", Message: "media inspection target is unavailable", Retryable: true}
		if errors.Is(err, catalog.ErrNotFound) {
			failure = inspectionNotWanted
		}
		return worker.recordInspectionFailure(ctx, lease, failure, summary)
	}
	holdContext, finishHold := observability.Start(jobContext, observability.InputHold)
	sourceInput, err := worker.catalog.AcquireRevisionSourceInput(holdContext, lease, target.RevisionID)
	holdOutcome := observability.OutcomeForError(err)
	if err == nil && sourceInput.DeferredJob != nil {
		holdOutcome = observability.Deferred
	}
	finishHold(holdOutcome)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
		}
		return worker.recordMediaSourceInputAcquireError(ctx, lease, err, summary,
			func(failureContext context.Context, failure jobs.Failure) error {
				return worker.recordInspectionFailure(failureContext, lease, failure, summary)
			})
	}
	finished := false
	defer func() { releaseMediaSourceInput(&result, worker.catalog, sourceInput.Hold, finished) }()
	if sourceInput.DeferredJob != nil {
		return countMediaFailure(*sourceInput.DeferredJob, summary)
	}
	target.BackendKey, target.ObjectKey = sourceInput.BackendKey, sourceInput.ObjectKey
	store, exists := worker.stores[target.BackendKey]
	if !exists {
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media source store is not configured on this worker", Retryable: true,
		}, summary)
	}
	object, err := store.Open(jobContext, target.ObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
		}
		if lost, err := worker.lostInput(jobContext, sourceInput.Hold, err); lost || err != nil {
			return worker.recordInspectionFailure(ctx, lease, inputLost, summary)
		}
		if errors.Is(err, storage.ErrObjectNotFound) {
			return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
				Code: "media.object_missing", Message: "media source object is missing", Retryable: false,
			}, summary)
		}
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: "media.object_read", Message: "media source object could not be read", Retryable: true,
		}, summary)
	}
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = object.Reader.Close()
		}
	}()
	var pictures previews.Finished
	var found faces.Finished
	searchFaces := worker.searchesFaces(jobContext)
	wanted := worker.newPreviews(jobContext, target)
	inspectContext, finishInspect := observability.Start(jobContext, observability.MediaInspect)
	inspection, inspectErr := worker.inspector.Inspect(inspectContext, media.InspectionSource{
		Reader: object.Reader, Bytes: target.Bytes, SHA256: target.SHA256, Format: target.SourceFormat, KeepPixels: searchFaces, Previews: wanted.Sizes,
		Reserve: func(bytes int64) (func(), error) { return worker.reserveMemory(jobContext, job, bytes) },
		Then: func(original media.Original) {
			pictures, found = worker.useNewPhoto(jobContext, wanted, original, searchFaces)
		},
	})
	finishInspect(observability.OutcomeForError(inspectErr))
	closeErr := object.Reader.Close()
	readerClosed = true
	if inspectErr == nil && closeErr != nil {
		inspectErr = &media.InspectionError{
			Code: "media.object_read", Message: "media source object could not be read", Retryable: true,
		}
	}
	if inspectErr != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
		}
		if lost, err := worker.lostInput(jobContext, sourceInput.Hold, inspectErr); lost || err != nil {
			return worker.recordInspectionFailure(ctx, lease, inputLost, summary)
		}
		code, message, retryable := media.ClassifyInspectionError(inspectErr)
		summary.cause = media.Cause(inspectErr)
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: code, Message: message, Retryable: retryable,
		}, summary)
	}
	if jobContext.Err() != nil {
		return worker.recordInspectionInterruption(ctx, lease, summary)
	}

	publishContext, finishPublish := observability.Start(jobContext, observability.MediaPublish)
	completed, err := worker.catalog.CompleteInspection(publishContext, lease, target, inspection, pictures, found)
	finishPublish(observability.OutcomeForError(err))
	if errors.Is(err, jobs.ErrCancellationRequested) {
		cancelled, cancelErr := worker.jobs.AcknowledgeCancellation(ctx, lease)
		if cancelErr != nil {
			return fmt.Errorf("acknowledge media cancellation: %w", cancelErr)
		}
		if cancelled.State == jobs.StateCancelled {
			summary.Cancelled++
		}
		return nil
	}
	if errors.Is(err, catalog.ErrTargetStale) || errors.Is(err, catalog.ErrSourceAuthorityLost) {
		return worker.recordInspectionFailure(ctx, lease, inspectionNotWanted, summary)
	}
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
		}
		return fmt.Errorf("complete media inspection: %w", err)
	}
	if completed.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media inspection returned state %q", completed.State)
	}
	summary.Succeeded++
	finished = len(pictures.Pictures) > 0 && found.Searched == searchFaces // Otherwise a job makes them.
	return nil
}

var inspectionNotWanted = jobs.Failure{
	Code: catalog.InspectionTargetInvalid, Message: "media inspection target is invalid", Retryable: false,
}

// recordInspectionInterruption ends an attempt whose time is over: ctx is that of
// the worker, which may be stopping.
func (worker *MediaWorker) recordInspectionInterruption(ctx context.Context, lease jobs.Lease, summary *MediaSummary) error {
	failure := jobs.Failure{Code: "media.timeout", Message: "media inspection timed out", Retryable: true}
	if ctx.Err() != nil {
		failure = jobs.Failure{Code: codeWorkerStopped, Message: "media worker stopped before completion", Retryable: true}
	}
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return worker.recordInspectionFailure(cleanupContext, lease, failure, summary)
}

// inspectionOutage says that the photo is not to blame for a failure. The job
// then waits and keeps its attempts.
func inspectionOutage(code string) bool {
	switch code {
	case codeWorkerStopped, "media.target_unavailable", "media.source_input_unavailable",
		"media.store_unavailable", "media.object_read":
		return true
	}
	return media.IsOutage(code)
}

func (worker *MediaWorker) recordInspectionFailure(
	ctx context.Context,
	lease jobs.Lease,
	failure jobs.Failure,
	summary *MediaSummary,
) error {
	var job jobs.Job
	var err error
	if inspectionOutage(failure.Code) {
		job, err = worker.postpone(ctx, lease, failure)
	} else {
		job, err = worker.catalog.FailInspection(ctx, lease, media.InspectionVersion, failure)
	}
	if err != nil {
		return fmt.Errorf("record media inspection failure: %w", err)
	}
	return countMediaFailure(job, summary)
}

func (worker *MediaWorker) recordGenericFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure, summary *MediaSummary) error {
	var (
		job jobs.Job
		err error
	)
	if worker.genericFailure != nil {
		job, err = worker.genericFailure(ctx, lease, failure)
	} else {
		job, err = worker.jobs.Fail(ctx, lease, failure)
	}
	if err != nil {
		return fmt.Errorf("record media job failure: %w", err)
	}
	return countMediaFailure(job, summary)
}

func countMediaFailure(job jobs.Job, summary *MediaSummary) error {
	summary.code = job.LastErrorCode
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return fmt.Errorf("record media failure returned state %q", job.State)
	}
	return nil
}

type inspectionPayload struct {
	RevisionID string `json:"revision_id"`
}

func decodeInspectionPayload(document json.RawMessage) (inspectionPayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload inspectionPayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.RevisionID) == "" {
		return inspectionPayload{}, fmt.Errorf("invalid media inspection payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return inspectionPayload{}, fmt.Errorf("invalid media inspection payload")
	}
	return payload, nil
}
