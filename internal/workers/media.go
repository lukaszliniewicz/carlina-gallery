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

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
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

type derivativePreparationProcessor interface {
	ProcessDerivativePreparationRefinement(context.Context, jobs.Job) (jobs.State, error)
	FailDerivativePreparationRefinement(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ProcessDerivativePreparation(context.Context, jobs.Job) (jobs.State, error)
	FailDerivativePreparation(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ProcessDerivativePreparationExecutionProjection(context.Context, jobs.Job) (jobs.State, error)
	FailDerivativePreparationExecutionProjection(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ReapExpiredDerivativePreparationExecutionProjections(context.Context, int) (int, error)
	ReapExpiredBackgroundPregeneration(context.Context, int) (int, error)
	ProcessBackgroundPregeneration(context.Context, jobs.Job) (jobs.State, error)
}

// DerivativeTransformer is the narrow native-code boundary used by the media
// worker after catalog authorization and immutable source resolution.
type DerivativeTransformer interface {
	Transform(context.Context, media.DerivativeRequest) (media.DerivativeOutput, error)
}

// DerivativeBatchTransformer opens one verified display-oriented source for
// several ordered outputs. The legacy one-target interface remains separate
// so v1 and exact dependency behavior cannot be reinterpreted accidentally.
type DerivativeBatchTransformer interface {
	BeginBatch(context.Context, media.DerivativeSource, []media.DerivativeBatchTarget) (media.DerivativeBatch, error)
}

// DeepZoomTransformer is a sibling native boundary for a complete bounded
// IIIF3 pyramid. It intentionally does not alter ordinary derivative or
// batch-transform semantics.
type DeepZoomTransformer interface {
	BeginDeepZoom(context.Context, media.DerivativeSource, media.DeepZoomPlan) (media.DeepZoomPyramid, error)
}

// MediaOptions bounds one explicit worker run. A service-mode polling loop can
// wrap this later without changing job semantics.
type MediaOptions struct {
	WorkerID                   string
	JobTimeout                 time.Duration
	MaximumConcurrentJobs      int
	DerivativeTransformer      DerivativeTransformer
	DerivativeBatchTransformer DerivativeBatchTransformer
	DeepZoomTransformer        DeepZoomTransformer
	MaximumDerivativeBytes     int64
	MaximumDecodeBytes         int64
	MaximumSourcePixels        int64
	MaximumSourceDimension     int
	CaptureTimezoneReprocessor capturetime.MediaReprocessor
	// RuntimeSnapshot and RuntimeCheck are installed only by the production
	// media command after it has resolved one active installation authority.
	// Their closure is also injected into catalog publication transactions.
	// Focused pre-runtime worker tests deliberately leave both unset.
	RuntimeSnapshot mediaruntime.Snapshot
	RuntimeCheck    func(context.Context, pgx.Tx, mediaruntime.Snapshot) error
}

// MediaSummary reports only aggregate outcomes; it contains no media names,
// paths, payloads, or coordinates.
type MediaSummary struct {
	Claimed                         int `json:"claimed"`
	Succeeded                       int `json:"succeeded"`
	Retried                         int `json:"retried"`
	Dead                            int `json:"dead"`
	Cancelled                       int `json:"cancelled"`
	UnreferencedDerivativeArtifacts int `json:"unreferenced_derivative_artifacts"`
}

// MediaWorker consumes media.inspect jobs using configured opaque stores.
type MediaWorker struct {
	catalog                      *catalog.Repository
	jobs                         *jobs.Repository
	stores                       map[string]storage.ObjectStore
	inspector                    mediaInspector
	transformer                  DerivativeTransformer
	batchTransformer             DerivativeBatchTransformer
	deepZoomTransformer          DeepZoomTransformer
	decodeBudget                 *semaphore.Weighted
	inspectionBudget             *semaphore.Weighted
	captureTimezone              capturetime.MediaReprocessor
	captureDateCandidateBackfill captureDateCandidateBackfillProcessor
	derivativePreparation        derivativePreparationProcessor
	runtimeSnapshot              mediaruntime.Snapshot
	runtimeCheck                 func(context.Context, pgx.Tx, mediaruntime.Snapshot) error
	// genericFailure is injectable only for focused worker tests. Production
	// instances leave it nil and use the durable jobs repository below.
	genericFailure func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	options        MediaOptions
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
	if options.MaximumDerivativeBytes == 0 {
		options.MaximumDerivativeBytes = 512 << 20
	}
	if options.MaximumDerivativeBytes < 1 || options.MaximumDerivativeBytes > 2<<30 {
		return nil, fmt.Errorf("maximum derivative bytes must be between 1 and 2147483648")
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
		options.MaximumDecodeBytes < mediaruntime.InspectionDecodeReservationBytes+(512<<20) {
		return nil, fmt.Errorf("concurrent media decode budget must leave inspection headroom plus one derivative reservation")
	}
	if options.DerivativeBatchTransformer == nil {
		if transformer, ok := options.DerivativeTransformer.(DerivativeBatchTransformer); ok {
			options.DerivativeBatchTransformer = transformer
		}
	}
	if options.DeepZoomTransformer == nil {
		if transformer, ok := options.DerivativeTransformer.(DeepZoomTransformer); ok {
			options.DeepZoomTransformer = transformer
		}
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
		decodeBudget = semaphore.NewWeighted(options.MaximumDecodeBytes - mediaruntime.InspectionDecodeReservationBytes)
		inspectionBudget = semaphore.NewWeighted(mediaruntime.InspectionDecodeReservationBytes)
	}
	worker := &MediaWorker{
		catalog: catalogRepository, jobs: jobRepository, stores: storeMap,
		inspector: inspector, transformer: options.DerivativeTransformer,
		batchTransformer: options.DerivativeBatchTransformer, deepZoomTransformer: options.DeepZoomTransformer,
		decodeBudget: decodeBudget, inspectionBudget: inspectionBudget, options: options,
		captureTimezone:              options.CaptureTimezoneReprocessor,
		captureDateCandidateBackfill: catalogRepository,
		derivativePreparation:        catalogRepository,
		runtimeSnapshot:              options.RuntimeSnapshot,
		runtimeCheck:                 options.RuntimeCheck,
	}
	if worker.runtimeCheck != nil {
		catalogRepository.SetMediaRuntimeFence(worker.runtimeFence)
	}
	return worker, nil
}

func (worker *MediaWorker) runtimeFence(ctx context.Context, transaction pgx.Tx) error {
	if worker.runtimeCheck == nil {
		return nil
	}
	return worker.runtimeCheck(ctx, transaction, worker.runtimeSnapshot)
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
	destination.UnreferencedDerivativeArtifacts += source.UnreferencedDerivativeArtifacts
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
	if _, err := worker.derivativePreparation.ReapExpiredDerivativePreparationExecutionProjections(ctx, recoveryLimit); err != nil {
		return MediaSummary{}, fmt.Errorf("reap historical derivative preparation execution projections: %w", err)
	}
	if _, err := worker.derivativePreparation.ReapExpiredBackgroundPregeneration(ctx, recoveryLimit); err != nil {
		return MediaSummary{}, fmt.Errorf("reap expired background pregeneration: %w", err)
	}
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
				job, found, err := worker.jobs.ClaimKindWithFence(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID, worker.runtimeFence)
				if err != nil {
					return jobs.Job{}, false, fmt.Errorf("claim interactive media job: %w", err)
				}
				return job, found, nil
			}
			// The general lanes prefer every non-inspection class. If none is
			// available they borrow inspection work, keeping ingestion throughput
			// work-conserving without letting a large priority-1000 inspection
			// backlog starve visible or first-paint derivatives.
			job, found, err := worker.jobs.ClaimExcludingKindWithFence(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID, worker.runtimeFence)
			if err != nil {
				return jobs.Job{}, false, fmt.Errorf("claim media job: %w", err)
			}
			if found {
				return job, true, nil
			}
			job, found, err = worker.jobs.ClaimKindWithFence(claimContext, "media", mediaInspectionJobKind, worker.options.WorkerID, worker.runtimeFence)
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
// derivative waiting on decode admission cannot make a newly queued
// inspection wait for another derivative to finish. While background work is
// active, the unused inspection lane polls at a bounded cadence instead of
// claiming lower-priority work.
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

		// An active background job keeps one capacity slot exclusively for an
		// inspection. Poll rather than filling it with another automatic job.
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
	case "media.derivative":
		return worker.processDerivative(jobContext, job, summary)
	case "media.derivative_operation":
		return worker.processDerivativeOperation(jobContext, job, summary)
	case "media.derivative_backfill":
		return worker.processDerivativeBackfill(jobContext, job, summary)
	case mediaDeepZoomPyramidJobKind:
		return worker.processDeepZoomPyramid(jobContext, job, summary)
	case mediaDeepZoomReclaimJobKind:
		return worker.processDeepZoomReclaim(jobContext, job, summary)
	case capturetime.ReprocessJobKind:
		return worker.processCaptureTimezoneReprocess(jobContext, job, summary)
	case catalog.CandidateBackfillJobKind:
		return worker.processCaptureDateCandidateBackfill(jobContext, job, summary)
	case catalog.DerivativePreparationRefinementJobKind:
		return worker.processDerivativePreparationRefinement(jobContext, job, summary)
	case catalog.DerivativePreparationJobKind:
		return worker.processDerivativePreparation(jobContext, job, summary)
	case catalog.DerivativePreparationExecutionProjectionJobKind:
		return worker.processDerivativePreparationExecutionProjection(jobContext, job, summary)
	case catalog.BackgroundPregenerationJobKind:
		return worker.processBackgroundPregeneration(jobContext, job, summary)
	default:
		return worker.recordGenericFailure(jobContext, job.CurrentLease(), jobs.Failure{
			Code: "media.unsupported_job", Message: "unsupported media job kind", Retryable: false,
		}, summary)
	}
}

func (worker *MediaWorker) processBackgroundPregeneration(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.derivativePreparation == nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "media.background_pregeneration_unavailable", Message: "background pregeneration processor is unavailable", Retryable: true}, summary)
	}
	state, err := worker.derivativePreparation.ProcessBackgroundPregeneration(ctx, job)
	if err != nil {
		lease := job.CurrentLease()
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return worker.recordGenericFailure(cleanupContext, lease, jobs.Failure{
				Code: "media.worker_stopped", Message: "media worker stopped before background pregeneration completion", Retryable: true,
			}, summary)
		}
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "media.background_pregeneration_failed", Message: "background pregeneration failed", Retryable: true}, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("background pregeneration returned job state %q", state)
	}
	return nil
}

func (worker *MediaWorker) processDerivativePreparation(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.derivativePreparation == nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "media.derivative_preparation_unavailable", Message: "historical derivative preparation processor is unavailable", Retryable: true}, summary)
	}
	timeout := worker.options.JobTimeout
	if timeout == 0 {
		timeout = defaultMediaJobTimeout
	}
	jobContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := worker.derivativePreparation.ProcessDerivativePreparation(jobContext, job)
	if err != nil {
		failure := jobs.Failure{Code: "media.derivative_preparation_failed", Message: "historical derivative preparation failed", Retryable: true}
		if errors.Is(err, catalog.ErrDerivativePreparationInvalidInput) {
			failure = jobs.Failure{Code: "media.derivative_preparation_invalid", Message: "historical derivative preparation payload is invalid", Retryable: false}
		}
		failureContext := ctx
		if jobContext.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			failure = jobs.Failure{Code: "derivative_preparation.timeout", Message: "historical derivative preparation timed out", Retryable: true}
			var cleanup context.CancelFunc
			failureContext, cleanup = context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanup()
		}
		failed, failErr := worker.derivativePreparation.FailDerivativePreparation(failureContext, job, failure)
		if failErr != nil {
			return fmt.Errorf("record historical derivative preparation failure: %w", failErr)
		}
		return countMediaFailure(failed, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("historical derivative preparation returned job state %q", state)
	}
	return nil
}

func (worker *MediaWorker) processDerivativePreparationRefinement(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.derivativePreparation == nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "media.derivative_preparation_refinement_unavailable", Message: "finite derivative preparation processor is unavailable", Retryable: true}, summary)
	}
	timeout := worker.options.JobTimeout
	if timeout == 0 {
		timeout = defaultMediaJobTimeout
	}
	jobContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := worker.derivativePreparation.ProcessDerivativePreparationRefinement(jobContext, job)
	if err != nil {
		failure := jobs.Failure{Code: "media.derivative_preparation_refinement_failed", Message: "finite derivative preparation failed", Retryable: true}
		if errors.Is(err, catalog.ErrDerivativePreparationInvalidInput) {
			failure = jobs.Failure{Code: "media.derivative_preparation_refinement_invalid", Message: "finite derivative preparation payload is invalid", Retryable: false}
		}
		failureContext := ctx
		if jobContext.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			failure = jobs.Failure{Code: "derivative_preparation_refinement.timeout", Message: "finite derivative preparation timed out", Retryable: true}
			var cleanup context.CancelFunc
			failureContext, cleanup = context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanup()
		}
		failed, failErr := worker.derivativePreparation.FailDerivativePreparationRefinement(failureContext, job, failure)
		if failErr != nil {
			return fmt.Errorf("record finite derivative preparation failure: %w", failErr)
		}
		return countMediaFailure(failed, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("finite derivative preparation returned job state %q", state)
	}
	return nil
}

func (worker *MediaWorker) processDerivativePreparationExecutionProjection(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	if worker.derivativePreparation == nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "media.derivative_preparation_execution_projection_unavailable", Message: "historical derivative preparation execution projection processor is unavailable", Retryable: true}, summary)
	}
	timeout := worker.options.JobTimeout
	if timeout == 0 {
		timeout = defaultMediaJobTimeout
	}
	jobContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := worker.derivativePreparation.ProcessDerivativePreparationExecutionProjection(jobContext, job)
	if err != nil {
		failure := jobs.Failure{Code: "media.derivative_preparation_execution_projection_failed", Message: "historical derivative preparation execution projection failed", Retryable: true}
		if errors.Is(err, catalog.ErrDerivativePreparationInvalidInput) {
			failure = jobs.Failure{Code: "media.derivative_preparation_execution_projection_invalid", Message: "historical derivative preparation execution projection payload is invalid", Retryable: false}
		}
		failed, failErr := worker.derivativePreparation.FailDerivativePreparationExecutionProjection(ctx, job, failure)
		if failErr != nil {
			return fmt.Errorf("record historical derivative preparation execution projection failure: %w", failErr)
		}
		return countMediaFailure(failed, summary)
	}
	switch state {
	case jobs.StateSucceeded:
		summary.Succeeded++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateDead:
		summary.Dead++
	default:
		return fmt.Errorf("historical derivative preparation execution projection returned job state %q", state)
	}
	return nil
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

func (worker *MediaWorker) processDerivativeBackfill(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	lease := job.CurrentLease()
	payload, err := decodeDerivativeBackfillPayload(job.Payload)
	if err != nil {
		return worker.recordGenericFailure(ctx, lease, jobs.Failure{
			Code: "media.invalid_payload", Message: "media derivative backfill payload is invalid", Retryable: false,
		}, summary)
	}

	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	publishContext, finishPublish := observability.Start(jobContext, observability.MediaPublish)
	completion, err := worker.catalog.CompleteDerivativeBackfill(publishContext, lease, payload)
	finishPublish(observability.OutcomeForError(err))
	if errors.Is(err, jobs.ErrCancellationRequested) {
		cancelled, cancelErr := worker.jobs.AcknowledgeCancellation(ctx, lease)
		if cancelErr != nil {
			return fmt.Errorf("acknowledge media derivative backfill cancellation: %w", cancelErr)
		}
		if cancelled.State == jobs.StateCancelled {
			summary.Cancelled++
		}
		return nil
	}
	if err != nil && jobContext.Err() != nil {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		return worker.recordGenericFailure(cleanupContext, lease, jobs.Failure{
			Code: "media.worker_stopped", Message: "media worker stopped before backfill completion", Retryable: true,
		}, summary)
	}
	if errors.Is(err, catalog.ErrNotFound) {
		return worker.recordGenericFailure(ctx, lease, jobs.Failure{
			Code: "media.target_invalid", Message: "media derivative backfill target is invalid", Retryable: false,
		}, summary)
	}
	if err != nil {
		return fmt.Errorf("complete media derivative backfill: %w", err)
	}
	if completion.Job.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media derivative backfill returned state %q", completion.Job.State)
	}
	summary.Succeeded++
	return nil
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
			return worker.recordInspectionInterruption(lease, summary)
		}
		failure := jobs.Failure{Code: "media.target_unavailable", Message: "media inspection target is unavailable", Retryable: true}
		if errors.Is(err, catalog.ErrNotFound) {
			failure = jobs.Failure{Code: "media.target_invalid", Message: "media inspection target is invalid", Retryable: false}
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
			return worker.recordInspectionInterruption(lease, summary)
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
		return worker.recordInspectionInterruption(lease, summary)
	}
	defer releaseDecode()

	object, err := store.Open(jobContext, target.ObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(lease, summary)
		}
		failure := jobs.Failure{Code: "media.object_read", Message: "media source object could not be read", Retryable: true}
		if errors.Is(err, storage.ErrObjectNotFound) {
			failure = jobs.Failure{Code: "media.object_missing", Message: "media source object is missing", Retryable: false}
		}
		return worker.recordInspectionFailure(ctx, lease, failure, summary)
	}
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = object.Reader.Close()
		}
	}()
	inspectContext, finishInspect := observability.Start(jobContext, observability.MediaInspect)
	inspection, inspectErr := worker.inspector.Inspect(inspectContext, media.InspectionSource{
		Reader: object.Reader, Bytes: target.Bytes, SHA256: target.SHA256, Format: target.SourceFormat,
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
			return worker.recordInspectionInterruption(lease, summary)
		}
		code, message, retryable := media.ClassifyInspectionError(inspectErr)
		return worker.recordInspectionFailure(ctx, lease, jobs.Failure{
			Code: code, Message: message, Retryable: retryable,
		}, summary)
	}
	if jobContext.Err() != nil {
		return worker.recordInspectionInterruption(lease, summary)
	}

	publishContext, finishPublish := observability.Start(jobContext, observability.MediaPublish)
	completed, err := worker.catalog.CompleteInspection(publishContext, lease, target, inspection)
	finishPublish(observability.OutcomeForError(err))
	if isMediaRuntimeStale(err) {
		return worker.recordInspectionFailure(ctx, lease, mediaRuntimeStaleFailure(), summary)
	}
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
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordInspectionInterruption(lease, summary)
		}
		return fmt.Errorf("complete media inspection: %w", err)
	}
	if completed.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media inspection returned state %q", completed.State)
	}
	summary.Succeeded++
	return nil
}

func (worker *MediaWorker) processDerivative(ctx context.Context, job jobs.Job, summary *MediaSummary) (result error) {
	lease := job.CurrentLease()
	payload, err := decodeDerivativePayload(job.Payload)
	if err != nil {
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.invalid_payload", Message: "media derivative payload is invalid", Retryable: false,
		}, summary)
	}
	if worker.transformer == nil {
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.transformer_unavailable", Message: "media derivative transformer is unavailable", Retryable: true,
		}, summary)
	}

	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	target, err := worker.catalog.LoadDerivativeTarget(jobContext, lease, payload.DerivativeID)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceAuthorityLost) {
			return worker.cancelDerivativeForLostSourceAuthority(ctx, lease, summary)
		}
		failure := jobs.Failure{Code: "media.target_unavailable", Message: "media derivative target is unavailable", Retryable: true}
		if errors.Is(err, catalog.ErrNotFound) {
			failure = jobs.Failure{Code: "media.target_invalid", Message: "media derivative target is invalid", Retryable: false}
		} else if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
			failure = jobs.Failure{Code: "media.target_stale", Message: "media derivative target is no longer current", Retryable: false}
		}
		return worker.recordDerivativeFailure(ctx, lease, failure, summary)
	}
	if !worker.sourceWithinActiveRuntimeLimits(target.SourceWidth, target.SourceHeight) {
		return worker.recordDerivativeFailure(ctx, lease, activeRuntimeSourceLimitFailure(), summary)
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
			return worker.recordDerivativeInterruption(lease, summary)
		}
		return worker.recordMediaSourceInputAcquireError(ctx, lease, err, summary,
			func(failureContext context.Context, failure jobs.Failure) error {
				return worker.recordDerivativeFailure(failureContext, lease, failure, summary)
			})
	}
	defer releaseMediaSourceInput(&result, worker.catalog, sourceInput.Hold)
	if sourceInput.DeferredJob != nil {
		return countMediaFailure(*sourceInput.DeferredJob, summary)
	}
	target.SourceBackendKey, target.SourceObjectKey = sourceInput.BackendKey, sourceInput.ObjectKey
	sourceStore, exists := worker.stores[target.SourceBackendKey]
	if !exists {
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media source store is not configured on this worker", Retryable: true,
		}, summary)
	}
	destinationStore, exists := worker.stores[target.DestinationBackendKey]
	if !exists {
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media derivative store is not configured on this worker", Retryable: true,
		}, summary)
	}
	releaseDecode, err := worker.reserveDerivativeDecode(jobContext, target.SourceWidth, target.SourceHeight)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.memory_budget", Message: "media derivative exceeds the configured decode budget", Retryable: false,
		}, summary)
	}
	defer releaseDecode()
	object, err := sourceStore.Open(jobContext, target.SourceObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		failure := jobs.Failure{Code: "media.object_read", Message: "media source object could not be read", Retryable: true}
		if errors.Is(err, storage.ErrObjectNotFound) {
			failure = jobs.Failure{Code: "media.object_missing", Message: "media source object is missing", Retryable: false}
		}
		return worker.recordDerivativeFailure(ctx, lease, failure, summary)
	}
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = object.Reader.Close()
		}
	}()
	transformContext, finishTransform := observability.Start(jobContext, observability.MediaDerivative)
	output, transformErr := worker.transformer.Transform(transformContext, media.DerivativeRequest{
		Source: media.DerivativeSource{
			Reader: object.Reader, Bytes: target.SourceBytes, SHA256: target.SourceSHA256,
			Width: target.SourceWidth, Height: target.SourceHeight, Format: target.SourceFormat,
		},
		Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
	})
	finishTransform(observability.OutcomeForError(transformErr))
	sourceCloseErr := object.Reader.Close()
	readerClosed = true
	if transformErr == nil && sourceCloseErr != nil {
		transformErr = &media.DerivativeError{
			Code: "media.object_read", Message: "media source object could not be read", Retryable: true,
		}
	}
	if transformErr != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		code, message, retryable := media.ClassifyDerivativeError(transformErr)
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: code, Message: message, Retryable: retryable,
		}, summary)
	}
	stageContext, finishStage := observability.Start(jobContext, observability.MediaStage)
	staged, stageErr := destinationStore.Stage(stageContext, output.Reader, worker.options.MaximumDerivativeBytes)
	finishStage(observability.OutcomeForError(stageErr))
	outputCloseErr := output.Reader.Close()
	if stageErr == nil && outputCloseErr != nil {
		stageErr = outputCloseErr
	}
	if stageErr != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.derivative_store", Message: "media derivative could not be staged", Retryable: true,
		}, summary)
	}
	defer func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = destinationStore.Abort(cleanupContext, staged)
	}()
	objectKey, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, staged.SHA256)
	if err != nil {
		return fmt.Errorf("build media derivative object key: %w", err)
	}
	commitContext, finishCommit := observability.Start(jobContext, observability.MediaCommit)
	committed, err := destinationStore.Commit(commitContext, staged, objectKey)
	finishCommit(observability.OutcomeForError(err))
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeInterruption(lease, summary)
		}
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.derivative_store", Message: "media derivative could not be committed", Retryable: true,
		}, summary)
	}
	publishContext, finishPublish := observability.Start(jobContext, observability.MediaPublish)
	completed, err := worker.catalog.CompleteDerivative(publishContext, lease, target, catalog.DerivativeArtifact{
		BackendKey: destinationStore.BackendKey(), ObjectKey: committed.Key,
		SHA256: staged.SHA256, Bytes: staged.Bytes, MediaType: output.MediaType,
		Width: output.Width, Height: output.Height, Encoder: output.Encoder,
		EncoderVersion: output.EncoderVersion, ProfileSHA256: output.ProfileSHA256,
	})
	finishPublish(observability.OutcomeForError(err))
	if isMediaRuntimeStale(err) {
		// The immutable object was committed before the installation authority
		// rejected catalog publication. It remains unreferenced GC work.
		summary.UnreferencedDerivativeArtifacts++
		return worker.recordDerivativeFailure(ctx, lease, mediaRuntimeStaleFailure(), summary)
	}
	if errors.Is(err, catalog.ErrSourceAuthorityLost) {
		// The object is immutable and was committed before the catalog rejected
		// publication. It has no blob reference and is therefore residual GC
		// work, never a user-visible derivative.
		summary.UnreferencedDerivativeArtifacts++
		return worker.cancelDerivativeForLostSourceAuthority(ctx, lease, summary)
	}
	if errors.Is(err, jobs.ErrCancellationRequested) {
		cancelled, cancelErr := worker.jobs.AcknowledgeCancellation(ctx, lease)
		if cancelErr != nil {
			return fmt.Errorf("acknowledge media derivative cancellation: %w", cancelErr)
		}
		if cancelled.State == jobs.StateCancelled {
			summary.Cancelled++
		}
		return nil
	}
	if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
		return worker.recordDerivativeFailure(ctx, lease, jobs.Failure{
			Code: "media.target_stale", Message: "media derivative target is no longer current", Retryable: false,
		}, summary)
	}
	if err != nil {
		if jobContext.Err() != nil {
			summary.UnreferencedDerivativeArtifacts++
			return worker.recordDerivativeInterruption(lease, summary)
		}
		return fmt.Errorf("complete media derivative: %w", err)
	}
	if completed.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media derivative returned state %q", completed.State)
	}
	summary.Succeeded++
	return nil
}

func isMediaRuntimeStale(err error) bool {
	return errors.Is(err, mediaruntime.ErrInactive) || errors.Is(err, mediaruntime.ErrStale)
}

func mediaRuntimeStaleFailure() jobs.Failure {
	return jobs.Failure{
		Code: "media.runtime_stale", Message: "media runtime changed before catalog publication", Retryable: true,
	}
}

func (worker *MediaWorker) cancelDerivativeForLostSourceAuthority(
	ctx context.Context,
	lease jobs.Lease,
	summary *MediaSummary,
) error {
	requested, err := worker.jobs.RequestCancellation(ctx, lease.JobID)
	if err != nil {
		return fmt.Errorf("request media derivative cancellation after source authority loss: %w", err)
	}
	switch requested.State {
	case jobs.StateRunning:
		cancelled, acknowledgeErr := worker.jobs.AcknowledgeCancellation(ctx, lease)
		if acknowledgeErr != nil {
			return fmt.Errorf("acknowledge media derivative source-authority cancellation: %w", acknowledgeErr)
		}
		if cancelled.State != jobs.StateCancelled {
			return fmt.Errorf("media derivative source-authority cancellation returned state %q", cancelled.State)
		}
		summary.Cancelled++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateSucceeded, jobs.StateDead:
		// A concurrent terminal transition wins; cancellation is intentionally
		// idempotent and there is no live lease left to acknowledge.
	default:
		return fmt.Errorf("media derivative source-authority cancellation returned state %q", requested.State)
	}
	return nil
}

func (worker *MediaWorker) recordInspectionInterruption(lease jobs.Lease, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordInspectionFailure(cleanupContext, lease, jobs.Failure{
		Code: "media.worker_stopped", Message: "media worker stopped before completion", Retryable: true,
	}, summary)
}

func (worker *MediaWorker) recordInspectionFailure(
	ctx context.Context,
	lease jobs.Lease,
	failure jobs.Failure,
	summary *MediaSummary,
) error {
	job, err := worker.catalog.FailInspection(ctx, lease, media.InspectionVersion, failure)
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

func (worker *MediaWorker) recordDerivativeInterruption(lease jobs.Lease, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordDerivativeFailure(cleanupContext, lease, jobs.Failure{
		Code: "media.worker_stopped", Message: "media worker stopped before completion", Retryable: true,
	}, summary)
}

func (worker *MediaWorker) recordDerivativeFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure, summary *MediaSummary) error {
	job, err := worker.catalog.FailDerivative(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record media derivative failure: %w", err)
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

type derivativePayload struct {
	DerivativeID string `json:"derivative_id"`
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

func decodeDerivativePayload(document json.RawMessage) (derivativePayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload derivativePayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.DerivativeID) == "" {
		return derivativePayload{}, fmt.Errorf("invalid media derivative payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return derivativePayload{}, fmt.Errorf("invalid media derivative payload")
	}
	return payload, nil
}

func decodeDerivativeBackfillPayload(document json.RawMessage) (catalog.DerivativeBackfillRequest, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload catalog.DerivativeBackfillRequest
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.LibraryID) == "" ||
		strings.TrimSpace(payload.PolicyID) == "" {
		return catalog.DerivativeBackfillRequest{}, fmt.Errorf("invalid media derivative backfill payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return catalog.DerivativeBackfillRequest{}, fmt.Errorf("invalid media derivative backfill payload")
	}
	return payload, nil
}
