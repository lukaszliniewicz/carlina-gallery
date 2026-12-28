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
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"golang.org/x/sync/semaphore"
)

const defaultMediaJobTimeout = 15 * time.Minute

const defaultMediaDecodeBudgetBytes int64 = 4 << 30

// ErrMediaJobProcessing marks a failure while processing a claimed media job.
// Callers must not treat a batch containing this error as a clean stop.
var ErrMediaJobProcessing = errors.New("media job processing failed")

const (
	mediaInspectionJobKind      = "media.inspect"
	mediaInspectionPollInterval = 100 * time.Millisecond
)

type mediaInspector interface {
	Inspect(context.Context, media.InspectionSource) (media.Inspection, error)
}

type captureDateCandidateBackfillProcessor interface {
	ProcessCaptureDateCandidateBackfill(context.Context, jobs.Job) (jobs.State, error)
	FailCaptureDateCandidateBackfill(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
}

// DeepZoomRenderer makes all tiles of one photo.
type DeepZoomRenderer interface {
	BeginDeepZoom(context.Context, media.Original, media.DeepZoomPlan) (media.DeepZoomPyramid, error)
}

// MediaOptions bounds one explicit worker run. A service-mode polling loop can
// wrap this later without changing job semantics.
type MediaOptions struct {
	WorkerID                   string
	JobTimeout                 time.Duration
	MaximumConcurrentJobs      int
	DeepZoomRenderer           DeepZoomRenderer
	Previews                   *previews.Repository
	PreviewRenderer            PreviewRenderer
	MaximumTileBytes           int64
	MaximumDecodeBytes         int64
	MaximumSourcePixels        int64
	MaximumSourceDimension     int
	CaptureTimezoneReprocessor capturetime.MediaReprocessor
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
}

// MediaWorker consumes media.inspect jobs using configured opaque stores.
type MediaWorker struct {
	catalog                      *catalog.Repository
	jobs                         *jobs.Repository
	stores                       map[string]storage.ObjectStore
	inspector                    mediaInspector
	deepZoomRenderer             DeepZoomRenderer
	decodeBudget                 *semaphore.Weighted
	inspectionBudget             *semaphore.Weighted
	captureTimezone              capturetime.MediaReprocessor
	captureDateCandidateBackfill captureDateCandidateBackfillProcessor
	// genericFailure is injectable only for focused worker tests. Production
	// instances leave it nil and use the durable jobs repository below.
	genericFailure func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	options        MediaOptions
	upkeep         previewUpkeep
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
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultMediaJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return nil, fmt.Errorf("media job timeout must be between 1s and 23h")
	}
	if options.MaximumConcurrentJobs == 0 {
		options.MaximumConcurrentJobs = 1
	}
	if options.MaximumConcurrentJobs < 1 || options.MaximumConcurrentJobs > 8 {
		return nil, fmt.Errorf("maximum concurrent media jobs must be between 1 and 8")
	}
	if options.MaximumTileBytes == 0 {
		options.MaximumTileBytes = 512 << 20
	}
	if options.MaximumTileBytes < 1 || options.MaximumTileBytes > 2<<30 {
		return nil, fmt.Errorf("maximum tile bytes must be between 1 and 2147483648")
	}
	if options.MaximumDecodeBytes == 0 {
		options.MaximumDecodeBytes = defaultMediaDecodeBudgetBytes
	}
	if options.MaximumDecodeBytes < 512<<20 || options.MaximumDecodeBytes > 5<<30 {
		return nil, fmt.Errorf("maximum media decode bytes must be between 536870912 and 5368709120")
	}
	if (options.MaximumSourcePixels == 0) != (options.MaximumSourceDimension == 0) ||
		options.MaximumSourcePixels < 0 || options.MaximumSourcePixels > 2_000_000_000 ||
		options.MaximumSourceDimension < 0 || options.MaximumSourceDimension > 1_000_000 {
		return nil, fmt.Errorf("maximum media source dimensions are invalid")
	}
	if options.MaximumConcurrentJobs >= 2 &&
		options.MaximumDecodeBytes < inspectionDecodeReservationBytes+(512<<20) {
		return nil, fmt.Errorf("concurrent media decode budget must leave memory for an inspection and a preview")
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
	decodeBudget := semaphore.NewWeighted(options.MaximumDecodeBytes)
	inspectionBudget := decodeBudget
	if options.MaximumConcurrentJobs >= 2 {
		decodeBudget = semaphore.NewWeighted(options.MaximumDecodeBytes - inspectionDecodeReservationBytes)
		inspectionBudget = semaphore.NewWeighted(inspectionDecodeReservationBytes)
	}
	worker := &MediaWorker{
		catalog: catalogRepository, jobs: jobRepository, stores: storeMap,
		inspector: inspector, deepZoomRenderer: options.DeepZoomRenderer,
		decodeBudget: decodeBudget, inspectionBudget: inspectionBudget, options: options,
		captureTimezone:              options.CaptureTimezoneReprocessor,
		captureDateCandidateBackfill: catalogRepository,
	}
	return worker, nil
}

type mediaJobResult struct {
	summary    MediaSummary
	err        error
	inspection bool
}

func mergeMediaSummary(destination *MediaSummary, source MediaSummary) {
	destination.Succeeded += source.Succeeded
	destination.Retried += source.Retried
	destination.Dead += source.Dead
	destination.Cancelled += source.Cancelled
	destination.UnreferencedFiles += source.UnreferencedFiles
}

// RunOnce drains at most maximumJobs currently available jobs with explicitly
// bounded concurrency and returns when the queue is empty. Each claimed job
// owns a private summary, while native decode work additionally passes through
// the worker-wide weighted memory admission gate.
func (worker *MediaWorker) RunOnce(ctx context.Context, maximumJobs int) (MediaSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return MediaSummary{}, fmt.Errorf("media maximum jobs must be between 1 and 10000")
	}
	recoveryLimit := min(maximumJobs, 1000)
	if _, err := worker.catalog.ReapExpiredInspections(ctx, recoveryLimit); err != nil {
		return MediaSummary{}, fmt.Errorf("reap expired media inspections: %w", err)
	}
	return runMediaJobs(
		ctx,
		maximumJobs,
		worker.options.MaximumConcurrentJobs,
		func(claimContext context.Context, inspectionOnly bool) (job jobs.Job, found bool, resultErr error) {
			claimContext, finish := observability.Start(claimContext, observability.JobClaim)
			defer func() { finish(observability.OutcomeForError(resultErr)) }()

			if inspectionOnly {
				job, found, err := worker.jobs.ClaimKind(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID)
				if err != nil {
					return jobs.Job{}, false, fmt.Errorf("claim interactive media job: %w", err)
				}
				if found {
					return job, true, nil
				}
				// Previews of a photo take about a second, so a new photo does not
				// wait long for the lane.
				job, found, err = worker.jobs.ClaimKind(claimContext, "media", previews.JobKind, worker.options.WorkerID)
				if err != nil {
					return jobs.Job{}, false, fmt.Errorf("claim preview job in the lane for inspections: %w", err)
				}
				return job, found, nil
			}
			// The general lanes prefer every non-inspection class. If none is
			// available they borrow inspection work, keeping ingestion throughput
			// work-conserving without letting a large priority-1000 inspection
			// backlog starve the previews that somebody is waiting for.
			job, found, err := worker.jobs.ClaimExcludingKind(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID)
			if err != nil {
				return jobs.Job{}, false, fmt.Errorf("claim media job: %w", err)
			}
			if found {
				return job, true, nil
			}
			job, found, err = worker.jobs.ClaimKind(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID)
			if err != nil {
				return jobs.Job{}, false, fmt.Errorf("borrow media inspection job: %w", err)
			}
			return job, found, nil
		},
		worker.process,
	)
}

type mediaJobClaimer func(context.Context, bool) (jobs.Job, bool, error)

type mediaJobProcessor func(context.Context, jobs.Job, *MediaSummary) error

// runMediaJobs reserves one slot for inspection jobs whenever concurrency is
// at least two. Background work may occupy only the other slots, so a large
// photo waiting on decode admission cannot make a newly queued
// inspection wait for another photo to finish. The claimer may lend the
// slot to short work. While background work is active and there is neither, the
// unused inspection lane polls at a bounded cadence.
func runMediaJobs(
	ctx context.Context,
	maximumJobs int,
	maximumConcurrentJobs int,
	claim mediaJobClaimer,
	process mediaJobProcessor,
) (MediaSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return MediaSummary{}, fmt.Errorf("media maximum jobs must be between 1 and 10000")
	}
	if maximumConcurrentJobs < 1 {
		return MediaSummary{}, fmt.Errorf("media maximum concurrent jobs must be positive")
	}
	summary := MediaSummary{}
	results := make(chan mediaJobResult, maximumConcurrentJobs)
	active := 0
	activeGeneral := 0
	activeInspection := 0
	claimedGeneral := 0
	generalQueueEmpty := false
	var firstErr error
	var processingErr error
	generalLimit := maximumConcurrentJobs
	if maximumConcurrentJobs >= 2 {
		generalLimit--
	}
	generalClaimLimit := maximumJobs

	start := func(job jobs.Job) {
		inspection := job.Kind == mediaInspectionJobKind
		active++
		if inspection {
			activeInspection++
		} else {
			activeGeneral++
			claimedGeneral++
		}
		go func(claimed jobs.Job, isInspection bool) {
			local := MediaSummary{}
			err := process(ctx, claimed, &local)
			results <- mediaJobResult{summary: local, err: err, inspection: isInspection}
		}(job, inspection)
	}

	collect := func(result mediaJobResult) {
		active--
		if result.inspection {
			activeInspection--
		} else {
			activeGeneral--
		}
		mergeMediaSummary(&summary, result.summary)
		if result.err != nil {
			processingErr = errors.Join(processingErr, result.err)
		}
		// A completion is also a bounded opportunity to observe work that
		// arrived after an earlier empty general claim.
		generalQueueEmpty = false
	}

	for firstErr == nil && processingErr == nil && summary.Claimed < maximumJobs {
		if err := ctx.Err(); err != nil {
			firstErr = err
			break
		}

		// Leave one physical lane unclaimed for inspection work whenever
		// concurrency permits. Claim count is only a batch bound; reserving a
		// phantom claim as well made a two-job watch worker sleep after every
		// single background operation.
		if active < maximumConcurrentJobs && activeGeneral < generalLimit &&
			claimedGeneral < generalClaimLimit && !generalQueueEmpty {
			job, found, err := claim(ctx, false)
			if err != nil {
				firstErr = err
				break
			}
			if found {
				summary.Claimed++
				start(job)
				continue
			}
			generalQueueEmpty = true
		}

		// An active background job keeps one capacity slot for an inspection or
		// what the claimer lends it to. Poll rather than filling it with any job.
		shouldPollInspection := maximumConcurrentJobs >= 2 && activeGeneral > 0 &&
			activeInspection == 0 && active < maximumConcurrentJobs
		if shouldPollInspection {
			job, found, err := claim(ctx, true)
			if err != nil {
				firstErr = err
				break
			}
			if found {
				summary.Claimed++
				start(job)
				continue
			}
		}

		if active == 0 {
			break
		}

		if shouldPollInspection {
			timer := time.NewTimer(mediaInspectionPollInterval)
			select {
			case result := <-results:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				collect(result)
			case <-timer.C:
			case <-ctx.Done():
				firstErr = ctx.Err()
			}
			continue
		}

		select {
		case result := <-results:
			collect(result)
		case <-ctx.Done():
			firstErr = ctx.Err()
		}
	}
	for active > 0 {
		result := <-results
		collect(result)
	}
	if processingErr != nil {
		return summary, errors.Join(ErrMediaJobProcessing, firstErr, processingErr)
	}
	return summary, firstErr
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
	defer func() { finish(mediaJobOutcome(before, *summary, result)) }()

	switch job.Kind {
	case mediaInspectionJobKind:
		return worker.processInspection(jobContext, job, summary)
	case previews.JobKind:
		return worker.processPreview(jobContext, job, summary)
	case mediaDeepZoomPyramidJobKind:
		return worker.processDeepZoomPyramid(jobContext, job, summary)
	case mediaDeepZoomReclaimJobKind:
		return worker.processDeepZoomReclaim(jobContext, job, summary)
	case capturetime.ReprocessJobKind:
		return worker.processCaptureTimezoneReprocess(jobContext, job, summary)
	case catalog.CandidateBackfillJobKind:
		return worker.processCaptureDateCandidateBackfill(jobContext, job, summary)
	default:
		return worker.recordGenericFailure(jobContext, job.CurrentLease(), jobs.Failure{
			Code: "media.unsupported_job", Message: "unsupported media job kind", Retryable: false,
		}, summary)
	}
}

func (worker *MediaWorker) processCaptureDateCandidateBackfill(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.captureDateCandidateBackfill == nil {
		if worker.jobs == nil {
			return fmt.Errorf("capture date candidate backfill processor is unavailable")
		}
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "media.capture_date_candidate_backfill_unavailable", Message: "capture date candidate backfill processor is unavailable", Retryable: true,
		}, summary)
	}
	timeout := worker.options.JobTimeout
	if timeout == 0 {
		timeout = defaultMediaJobTimeout
	}
	jobContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := worker.captureDateCandidateBackfill.ProcessCaptureDateCandidateBackfill(jobContext, job)
	if err != nil {
		failure := jobs.Failure{
			Code: "media.capture_date_candidate_backfill_failed", Message: "capture date candidate backfill failed", Retryable: true,
		}
		if errors.Is(err, catalog.ErrCandidateBackfillInvalidInput) {
			return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
				Code: "media.capture_date_candidate_backfill_invalid", Message: "capture date candidate backfill payload is invalid", Retryable: false,
			}, summary)
		}
		failureContext := ctx
		if jobContext.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			failure = jobs.Failure{
				Code: "capture_date_candidate_backfill.timeout", Message: "capture date candidate backfill timed out", Retryable: true,
			}
			var cleanupCancel context.CancelFunc
			failureContext, cleanupCancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
		}
		return worker.recordCaptureDateCandidateBackfillFailure(failureContext, job, failure, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("capture date candidate backfill returned job state %q", state)
	}
	return nil
}

func (worker *MediaWorker) recordCaptureDateCandidateBackfillFailure(ctx context.Context, job jobs.Job, failure jobs.Failure, summary *MediaSummary) error {
	failed, err := worker.captureDateCandidateBackfill.FailCaptureDateCandidateBackfill(ctx, job, failure)
	if err != nil {
		if errors.Is(err, catalog.ErrCandidateBackfillInvalidInput) || errors.Is(err, catalog.ErrCandidateBackfillNoRun) {
			return worker.recordGenericFailure(ctx, job.CurrentLease(), failure, summary)
		}
		return fmt.Errorf("record capture date candidate backfill failure: %w", err)
	}
	return countMediaFailure(failed, summary)
}

func (worker *MediaWorker) processCaptureTimezoneReprocess(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.captureTimezone == nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "media.capture_timezone_unavailable", Message: "capture timezone reprocessor is unavailable", Retryable: true,
		}, summary)
	}
	timeout := worker.options.JobTimeout
	if timeout == 0 {
		timeout = defaultMediaJobTimeout
	}
	jobContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := worker.captureTimezone.ProcessCaptureTimezoneReprocess(jobContext, job)
	if err != nil {
		failure := jobs.Failure{Code: "media.capture_timezone_failed", Message: "capture timezone reprocess failed", Retryable: true}
		if errors.Is(err, capturetime.ErrInvalidInput) {
			failure = jobs.Failure{Code: "media.capture_timezone_invalid", Message: "capture timezone reprocess payload is invalid", Retryable: false}
		}
		failureContext := ctx
		if jobContext.Err() != nil {
			failure = jobs.Failure{Code: "capture_timezone.timeout", Message: "capture timezone reprocess timed out", Retryable: true}
			var cleanupCancel context.CancelFunc
			failureContext, cleanupCancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
		}
		return worker.recordCaptureTimezoneFailure(failureContext, job, failure, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("capture timezone reprocess returned job state %q", state)
	}
	return nil
}

func (worker *MediaWorker) recordCaptureTimezoneFailure(ctx context.Context, job jobs.Job, failure jobs.Failure, summary *MediaSummary) error {
	failed, err := worker.captureTimezone.FailCaptureTimezoneReprocess(ctx, job, failure)
	if err != nil {
		return fmt.Errorf("record capture timezone reprocess failure: %w", err)
	}
	return countMediaFailure(failed, summary)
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
	defer releaseMediaSourceInput(&result, worker.catalog, sourceInput.Hold)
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
	releaseDecode, err := worker.reserveInspectionDecode(jobContext)
	if err != nil {
		return worker.recordInspectionInterruption(ctx, lease, summary)
	}
	defer releaseDecode()

	object, err := store.Open(jobContext, target.ObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(ctx, lease, summary)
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
	inspectContext, finishInspect := observability.Start(jobContext, observability.MediaInspect)
	inspection, inspectErr := worker.inspector.Inspect(inspectContext, media.InspectionSource{
		Reader: object.Reader, Bytes: target.Bytes, SHA256: target.SHA256, Format: target.SourceFormat,
		Then: func(original media.Original) { pictures = worker.makeNewPreviews(jobContext, target, original) },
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
		code, message, retryable := media.ClassifyInspectionError(inspectErr)
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: code, Message: message, Retryable: retryable,
		}, summary)
	}
	if jobContext.Err() != nil {
		return worker.recordInspectionInterruption(ctx, lease, summary)
	}

	publishContext, finishPublish := observability.Start(jobContext, observability.MediaPublish)
	completed, err := worker.catalog.CompleteInspection(publishContext, lease, target, inspection, pictures)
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
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return fmt.Errorf("record media inspection failure returned state %q", job.State)
	}
	return nil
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
