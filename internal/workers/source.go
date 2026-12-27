package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	defaultSourceJobTimeout = 15 * time.Minute
	// nextcloudRetryDelay is how soon work goes on after Nextcloud is on again.
	nextcloudRetryDelay = 5 * time.Minute
)

var (
	preparationPayloadUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	sourceInputPayloadUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type sourceMaterializer interface {
	OpenMaterialization(context.Context, jobs.Lease, string) (gallerysource.MaterializationOriginal, error)
	FailMaterialization(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	ReconcileScheduledBatch(context.Context, jobs.Lease, gallerysource.ScheduledReconcile) (gallerysource.Scan, error)
	ProcessPreparationBatch(context.Context, jobs.Lease, gallerysource.PreparationJob) (gallerysource.PreparationBatch, error)
	FailPreparation(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
}

// Narrow test doubles may omit stage projection work, but the production
// coordinator must always provide recovery, processing and failure handling.
type preparationStageProjectionProcessor interface {
	RecoverPreparationStageProjections(context.Context, int) (int, error)
	ProcessPreparationStageProjectionBatch(context.Context, jobs.Lease, gallerysource.PreparationStageProjectionJob) (string, error)
	FailPreparationStageProjection(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
}

var _ preparationStageProjectionProcessor = (*gallerysource.Coordinator)(nil)

// Optional to preserve existing narrow sourceMaterializer implementations.
type selectionActivationProcessor interface {
	ProcessSelectionActivationBatch(context.Context, jobs.Lease, gallerysource.SelectionActivationJob) (gallerysource.SelectionActivationBatch, error)
	FailSelectionActivation(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
}
type selectionActivationRecoverer interface {
	RecoverSelectionActivations(context.Context, int) (int, error)
}

var _ selectionActivationProcessor = (*gallerysource.Coordinator)(nil)

type sourceJobRepository interface {
	Claim(context.Context, string, string) (jobs.Job, bool, error)
	Heartbeat(context.Context, jobs.Lease, json.RawMessage) (jobs.Job, error)
	Complete(context.Context, jobs.Lease, jobs.Completion) (jobs.Job, error)
	Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error)
}

type sourceCacher interface {
	// Cache consumes and closes source on every return path.
	Cache(context.Context, jobs.Lease, catalog.SourceCacheRequest, io.ReadCloser) (catalog.SourceCacheResult, error)
}

type sourceInputOpener interface {
	OpenSourceInput(context.Context, jobs.Lease, string) (gallerysource.SourceInputOriginal, error)
}

type sourceInputReacquirer interface {
	// Reacquire consumes and closes source on every return path.
	Reacquire(context.Context, jobs.Lease, catalog.SourceInputRequest, io.ReadCloser) error
}

type sourceInputReclaimer interface {
	Reclaim(context.Context) (int, error)
}

type sourceJobDeferrer interface {
	DeferFor(context.Context, jobs.Lease, jobs.Failure, time.Duration) (jobs.Job, error)
}

// sourceMutationProcessor owns its complete durable transaction, including
// lifecycle publication and the claimed job completion fence.
type sourceMutationProcessor interface {
	ProcessSourceMutation(context.Context, jobs.Job) error
	FailSourceMutation(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ReapExpiredSourceMutations(context.Context, int) (sourcemutation.ReapSummary, error)
	ProcessSourceMutationBatch(context.Context, jobs.Job) error
	FailSourceMutationBatch(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ReapExpiredSourceMutationBatches(context.Context, int) (sourcemutation.BatchReapSummary, error)
}

// managedPurgeProcessor remains a separate authority from reversible source
// mutations: it is the only source-worker path allowed to delete configured
// local managed-original objects.
type managedPurgeProcessor interface {
	ProcessManagedPurge(context.Context, jobs.Job) error
	FailManagedPurge(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ReapExpiredManagedPurges(context.Context, int) (int, error)
}

type SourceOptions struct {
	WorkerID   string
	JobTimeout time.Duration
}

type SourceSummary struct {
	Claimed               int `json:"claimed"`
	Succeeded             int `json:"succeeded"`
	Retried               int `json:"retried"`
	Dead                  int `json:"dead"`
	Cancelled             int `json:"cancelled"`
	InputsReclaimed       int `json:"inputs_reclaimed"`
	InputCleanupFailed    int `json:"input_cleanup_failed"`
	InputCapacityDeferred int `json:"input_capacity_deferred"`
}

// SourceWorker consumes durable source.materialize and source.reconcile jobs.
// It reports only aggregate outcomes and never logs source paths, names,
// ETags, or credentials.
type SourceWorker struct {
	jobs         sourceJobRepository
	materializer sourceMaterializer
	cacher       sourceCacher
	mutations    sourceMutationProcessor
	purges       managedPurgeProcessor
	options      SourceOptions
}

// SetManagedPurgeProcessor adds the optional schema-51 irreversible worker
// authority without widening the stable source-worker constructor used by
// older test fixtures. A migrated runtime installs it explicitly.
func (worker *SourceWorker) SetManagedPurgeProcessor(processor managedPurgeProcessor) {
	worker.purges = processor
}

func NewSource(jobRepository *jobs.Repository, materializer sourceMaterializer, cacher sourceCacher,
	options SourceOptions, mutations sourceMutationProcessor) (*SourceWorker, error) {
	if jobRepository == nil || materializer == nil || cacher == nil || mutations == nil {
		return nil, fmt.Errorf("source worker requires jobs, materializer, cacher, and source mutation dependencies")
	}
	options.WorkerID = strings.TrimSpace(options.WorkerID)
	if options.WorkerID == "" || len(options.WorkerID) > 200 {
		return nil, fmt.Errorf("source worker ID must contain between 1 and 200 bytes")
	}
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultSourceJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return nil, fmt.Errorf("source job timeout must be between 1s and 23h")
	}
	return &SourceWorker{jobs: jobRepository, materializer: materializer, cacher: cacher, mutations: mutations, options: options}, nil
}

func (worker *SourceWorker) RunOnce(ctx context.Context, maximumJobs int) (SourceSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return SourceSummary{}, fmt.Errorf("source maximum jobs must be between 1 and 10000")
	}
	summary := SourceSummary{}
	if reclaimer, ok := worker.cacher.(sourceInputReclaimer); ok {
		reclaimed, err := reclaimer.Reclaim(ctx)
		summary.InputsReclaimed += reclaimed
		if err != nil {
			summary.InputCleanupFailed++
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
		} else if ctx.Err() != nil {
			return summary, ctx.Err()
		}
	}

	if recoverer, ok := worker.materializer.(selectionActivationRecoverer); ok {
		if _, err := recoverer.RecoverSelectionActivations(ctx, maximumJobs); err != nil {
			return summary, fmt.Errorf("recover source selection activations: %w", err)
		}
	}
	if projector, ok := worker.materializer.(preparationStageProjectionProcessor); ok {
		if _, err := projector.RecoverPreparationStageProjections(ctx, maximumJobs); err != nil {
			return summary, fmt.Errorf("recover source preparation stage projections: %w", err)
		}
	}
	// NewSource requires this dependency in production. Keeping the guard here
	// lets narrowly constructed legacy workers continue processing non-mutation
	// job kinds; such a worker can never claim a valid mutation in a migrated
	// deployment because construction is the production entry point.
	if worker.mutations != nil {
		recovered, err := worker.mutations.ReapExpiredSourceMutations(ctx, maximumJobs)
		if err != nil {
			return summary, fmt.Errorf("reap source mutation jobs: %w", err)
		}
		summary.Retried += recovered.Retried
		summary.Dead += recovered.Dead
		summary.Cancelled += recovered.Cancelled
		batchRecovered, err := worker.mutations.ReapExpiredSourceMutationBatches(ctx, maximumJobs)
		if err != nil {
			return summary, fmt.Errorf("reap source mutation batch jobs: %w", err)
		}
		summary.Retried += batchRecovered.Retried
		summary.Dead += batchRecovered.Dead
		summary.Cancelled += batchRecovered.Cancelled
	}
	if worker.purges != nil {
		recovered, err := worker.purges.ReapExpiredManagedPurges(ctx, maximumJobs)
		if err != nil {
			return summary, fmt.Errorf("reap managed purge jobs: %w", err)
		}
		summary.Retried += recovered
	}
	for summary.Claimed < maximumJobs {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		claimContext, finishClaim := observability.Start(ctx, observability.JobClaim)
		job, found, err := worker.jobs.Claim(claimContext, "source", worker.options.WorkerID)
		finishClaim(observability.OutcomeForError(err))
		if err != nil {
			return summary, fmt.Errorf("claim source job: %w", err)
		}
		if !found {
			return summary, nil
		}
		summary.Claimed++
		if err := worker.process(ctx, job, &summary); err != nil {
			return summary, err
		}
		if summary.InputCapacityDeferred > 0 {
			return summary, nil
		}
	}
	return summary, nil
}

func sourceJobOutcome(before, after SourceSummary, resultErr error) observability.Outcome {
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

func (worker *SourceWorker) process(ctx context.Context, job jobs.Job, summary *SourceSummary) (result error) {
	jobContext, finish := observability.Job(ctx, job.Kind, job.AvailableAt)
	before := *summary
	defer func() { finish(sourceJobOutcome(before, *summary, result)) }()

	lease := job.CurrentLease()
	switch job.Kind {
	case "source.materialize":
		return worker.processMaterialization(jobContext, job, summary)
	case "source.input":
		return worker.processSourceInput(jobContext, job, summary)
	case "source.reconcile":
		return worker.processReconciliation(jobContext, job, summary)
	case "source.selection_activate":
		return worker.processSelectionActivation(jobContext, job, summary)
	case "source.prepare":
		return worker.processPreparation(jobContext, job, summary)
	case "source.preparation_stage_projection":
		return worker.processPreparationStageProjection(jobContext, job, summary)
	case "source.mutation":
		return worker.processMutation(jobContext, job, summary)
	case sourcemutation.BatchJobKind:
		return worker.processMutationBatch(jobContext, job, summary)
	case "source.purge":
		return worker.processManagedPurge(jobContext, job, summary)
	default:
		return worker.recordJobFailure(jobContext, lease, jobs.Failure{
			Code: "source.unsupported_job", Message: "unsupported source job kind", Retryable: false,
		}, summary)
	}
}

func (worker *SourceWorker) processPreparationStageProjection(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	projector, ok := worker.materializer.(preparationStageProjectionProcessor)
	if !ok {
		return worker.recordJobFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "source.preparation_stage_unavailable", Message: "source preparation stage projection is unavailable", Retryable: true}, summary)
	}
	payload, err := decodePreparationStageProjectionPayload(job.Payload)
	if err != nil {
		return worker.recordPreparationStageProjectionFailure(ctx, projector, job.CurrentLease(), jobs.Failure{Code: "source.preparation_stage_invalid", Message: "source preparation stage payload is invalid", Retryable: false}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	state, err := projector.ProcessPreparationStageProjectionBatch(jobContext, job.CurrentLease(), payload)
	if err != nil {
		if ctx.Err() != nil || jobContext.Err() != nil || errors.Is(err, jobs.ErrCancellationRequested) {
			cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			return worker.recordPreparationStageProjectionFailure(cleanupContext, projector, job.CurrentLease(), jobs.Failure{
				Code: "source.worker_stopped", Message: "source worker stopped before preparation stage projection completed", Retryable: true,
			}, summary)
		}
		failure := jobs.Failure{Code: "source.preparation_stage_failed", Message: "source preparation stage projection failed", Retryable: true}
		if errors.Is(err, gallerysource.ErrInvalidInput) || errors.Is(err, gallerysource.ErrConflict) {
			failure = jobs.Failure{Code: "source.preparation_stage_stale", Message: "source preparation stage scope is no longer current", Retryable: false}
		}
		return worker.recordPreparationStageProjectionFailure(ctx, projector, job.CurrentLease(), failure, summary)
	}
	switch state {
	case "refreshing", "clean", "stale":
		summary.Succeeded++
		return nil
	default:
		return worker.recordPreparationStageProjectionFailure(ctx, projector, job.CurrentLease(), jobs.Failure{Code: "source.preparation_stage_invalid_state", Message: "source preparation stage projection returned an invalid state", Retryable: false}, summary)
	}
}

func (worker *SourceWorker) recordPreparationStageProjectionFailure(ctx context.Context, projector preparationStageProjectionProcessor, lease jobs.Lease, failure jobs.Failure, summary *SourceSummary) error {
	job, err := projector.FailPreparationStageProjection(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record source preparation stage projection failure: %w", err)
	}
	return recordSourceJobState(job, summary)
}

func (worker *SourceWorker) processManagedPurge(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	if worker.purges == nil {
		return worker.recordJobFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "source.purge_unavailable", Message: "managed purge authority is unavailable", Retryable: true}, summary)
	}
	if err := worker.purges.ProcessManagedPurge(ctx, job); err != nil {
		if errors.Is(err, managedpurge.ErrContinuation) {
			summary.Retried++
			return nil
		}
		failed, failureErr := worker.purges.FailManagedPurge(ctx, job, jobs.Failure{Code: "source.purge_failed", Message: "managed purge execution failed", Retryable: true})
		if failureErr != nil {
			return fmt.Errorf("record managed purge failure: %w", failureErr)
		}
		return recordSourceJobState(failed, summary)
	}
	summary.Succeeded++
	return nil
}

func (worker *SourceWorker) processMutationBatch(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	if worker.mutations == nil {
		return worker.recordJobFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "source.mutation_batch_unavailable", Message: "source mutation batch processor is unavailable", Retryable: true}, summary)
	}
	if err := worker.mutations.ProcessSourceMutationBatch(ctx, job); err != nil {
		failure := jobs.Failure{Code: "source.mutation_batch_failed", Message: "source mutation batch execution failed", Retryable: true}
		if errors.Is(err, sourcemutation.ErrInvalidPayload) {
			failure = jobs.Failure{Code: "source.mutation_batch_invalid", Message: "source mutation batch payload is invalid", Retryable: false}
		}
		failed, failErr := worker.mutations.FailSourceMutationBatch(ctx, job, failure)
		if failErr != nil {
			return fmt.Errorf("record source mutation batch failure: %w", failErr)
		}
		if failed.State == jobs.StateSucceeded {
			summary.Succeeded++
			return nil
		}
		return recordSourceJobState(failed, summary)
	}
	summary.Succeeded++
	return nil
}

func (worker *SourceWorker) processMutation(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	if worker.mutations == nil {
		return worker.recordJobFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "source.mutation_unavailable", Message: "source mutation processor is unavailable", Retryable: true}, summary)
	}
	if err := worker.mutations.ProcessSourceMutation(ctx, job); err != nil {
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return worker.deferUntilNextcloudIsOn(ctx, job.CurrentLease(), summary)
		}
		failure := jobs.Failure{Code: "source.mutation_failed", Message: "source mutation execution failed", Retryable: true}
		if errors.Is(err, sourcemutation.ErrInvalidPayload) {
			failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation payload is invalid", Retryable: false}
		}
		failed, failErr := worker.mutations.FailSourceMutation(ctx, job, failure)
		if failErr != nil {
			return fmt.Errorf("record source mutation failure: %w", failErr)
		}
		return recordSourceJobState(failed, summary)
	}
	summary.Succeeded++
	return nil
}

var _ sourceMutationProcessor = (*sourcemutation.Repository)(nil)

func (worker *SourceWorker) processPreparation(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	lease := job.CurrentLease()
	payload, err := decodePreparationPayload(job.Payload)
	if err != nil {
		return worker.recordPreparationFailure(ctx, lease, jobs.Failure{
			Code: "source.prepare_invalid", Message: "source preparation payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	batch, err := worker.materializer.ProcessPreparationBatch(jobContext, lease, payload)
	if err != nil {
		if ctx.Err() != nil || jobContext.Err() != nil || errors.Is(err, jobs.ErrCancellationRequested) {
			return worker.recordPreparationInterruption(lease, summary)
		}
		return worker.recordPreparationFailure(ctx, lease, classifyPreparationFailure(err), summary)
	}
	switch batch.State {
	case "queued", "enqueued":
		summary.Succeeded++
		return nil
	case "cancelled":
		summary.Cancelled++
		return nil
	default:
		return worker.recordPreparationFailure(ctx, lease, jobs.Failure{
			Code: "source.prepare_invalid_state", Message: "source preparation returned an invalid state", Retryable: false,
		}, summary)
	}
}

func (worker *SourceWorker) recordPreparationInterruption(lease jobs.Lease, summary *SourceSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordPreparationFailure(cleanupContext, lease, jobs.Failure{
		Code: "source.worker_stopped", Message: "source worker stopped before preparation completed", Retryable: true,
	}, summary)
}

func (worker *SourceWorker) recordPreparationFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure,
	summary *SourceSummary,
) error {
	job, err := worker.materializer.FailPreparation(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record source preparation failure: %w", err)
	}
	return recordSourceJobState(job, summary)
}

func (worker *SourceWorker) processMaterialization(ctx context.Context, job jobs.Job,
	summary *SourceSummary) error {
	lease := job.CurrentLease()
	payload, err := decodeSourcePayload(job.Payload)
	if err != nil {
		return worker.recordMaterializationFailure(ctx, lease, jobs.Failure{
			Code: "source.invalid_payload", Message: "source materialization payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	original, err := worker.materializer.OpenMaterialization(jobContext, lease, payload.MaterializationID)
	if err != nil {
		if ctx.Err() != nil || jobContext.Err() != nil {
			return worker.recordMaterializationInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceInputCapacity) {
			return worker.deferSourceInputCapacity(ctx, lease, summary)
		}
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return worker.deferUntilNextcloudIsOn(ctx, lease, summary)
		}
		return worker.recordMaterializationFailure(ctx, lease, classifySourceFailure(err), summary)
	}
	cacheRequest := catalog.SourceCacheRequest{
		MaterializationID: original.MaterializationID, SourceObjectID: original.SourceObjectID,
		AssetID: original.AssetID, LibraryID: original.LibraryID, BackendKey: original.BackendKey,
		ETag: original.ETag, Bytes: original.Bytes, MediaType: original.MediaType, Filename: original.Name,
		SourceModifiedAt: original.SourceModifiedAt,
	}
	// A zero source publication is the local-source representation. Do not
	// box it into the catalog interface: a non-nil interface would make local
	// materialization look like a remote publication whose validation failed.
	// Catalog independently rejects an absent witness once its durable binding
	// fence establishes that this is a Nextcloud materialization.
	if original.Publication.Valid() {
		cacheRequest.Publication = original.Publication
	}
	_, err = worker.cacher.Cache(jobContext, lease, cacheRequest, original.Body)
	if errors.Is(err, catalog.ErrSourceInputCapacity) {
		if ctx.Err() != nil || jobContext.Err() != nil {
			return worker.recordMaterializationInterruption(lease, summary)
		}
		return worker.deferSourceInputCapacity(ctx, lease, summary)
	}
	if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		return worker.deferUntilNextcloudIsOn(ctx, lease, summary)
	}
	if errors.Is(err, catalog.ErrSourceAuthorityLost) {
		// Cache publication revalidated source authority after consuming and
		// closing the stream. It may have left an unreferenced immutable cache
		// object for GC, but it must never produce a retry/dead materialization.
		return worker.cancelMaterializationForLostSourceAuthority(lease, summary)
	}
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.recordMaterializationFailure(ctx, lease, jobs.Failure{
			Code: "source.cancelled", Message: "source materialization was cancelled", Retryable: false,
		}, summary)
	}
	if err != nil {
		if ctx.Err() != nil {
			return worker.recordMaterializationInterruption(lease, summary)
		}
		return worker.recordMaterializationFailure(ctx, lease, classifySourceFailure(err), summary)
	}
	summary.Succeeded++
	return nil
}

type sourceInputPayload struct {
	RevisionID string `json:"revision_id"`
}

func decodeSourceInputPayload(document json.RawMessage) (sourceInputPayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload sourceInputPayload
	if err := decoder.Decode(&payload); err != nil || !sourceInputPayloadUUID.MatchString(payload.RevisionID) {
		return sourceInputPayload{}, fmt.Errorf("invalid source input payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return sourceInputPayload{}, fmt.Errorf("invalid source input payload")
	}
	return payload, nil
}

func (worker *SourceWorker) processSourceInput(ctx context.Context, job jobs.Job,
	summary *SourceSummary,
) error {
	lease := job.CurrentLease()
	payload, err := decodeSourceInputPayload(job.Payload)
	if err != nil {
		return worker.recordJobFailure(ctx, lease, jobs.Failure{
			Code: "source.input_invalid", Message: "source input payload is invalid", Retryable: false,
		}, summary)
	}
	opener, canOpen := worker.materializer.(sourceInputOpener)
	reacquirer, canReacquire := worker.cacher.(sourceInputReacquirer)
	if !canOpen || !canReacquire {
		return worker.recordJobFailure(ctx, lease, jobs.Failure{
			Code: "source.input_unavailable", Message: "source input processing is unavailable", Retryable: true,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	original, err := opener.OpenSourceInput(jobContext, lease, payload.RevisionID)
	if err != nil {
		if errors.Is(err, jobs.ErrCancellationRequested) {
			return worker.acknowledgeJobCancellation(lease, summary)
		}
		if ctx.Err() != nil || jobContext.Err() != nil {
			return worker.recordSourceInputInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceInputCapacity) {
			return worker.deferSourceInputCapacity(ctx, lease, summary)
		}
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return worker.deferUntilNextcloudIsOn(ctx, lease, summary)
		}
		return worker.recordJobFailure(ctx, lease, classifySourceInputFailure(err), summary)
	}
	if original.RevisionID != payload.RevisionID {
		if original.Body != nil {
			_ = original.Body.Close()
		}
		return worker.recordJobFailure(ctx, lease, jobs.Failure{
			Code: "source.input_stale", Message: "source input is no longer current", Retryable: false,
		}, summary)
	}
	request := catalog.SourceInputRequest{
		SourceCacheRequest:  sourceCacheRequestFromOriginal(original.MaterializationOriginal),
		RevisionID:          original.RevisionID,
		SHA256:              original.ExpectedSHA256,
		SelectionPolicyID:   original.SelectionPolicyID,
		SelectionGeneration: original.SelectionGeneration,
		SelectionDigest:     original.SelectionDigest,
	}
	if err := reacquirer.Reacquire(jobContext, lease, request, original.Body); err != nil {
		if errors.Is(err, jobs.ErrCancellationRequested) {
			return worker.acknowledgeJobCancellation(lease, summary)
		}
		if ctx.Err() != nil || jobContext.Err() != nil {
			return worker.recordSourceInputInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceInputCapacity) {
			return worker.deferSourceInputCapacity(ctx, lease, summary)
		}
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return worker.deferUntilNextcloudIsOn(ctx, lease, summary)
		}
		return worker.recordJobFailure(ctx, lease, classifySourceInputFailure(err), summary)
	}
	// The catalog publication atomically completed this lease with the exact
	// reacquired input. Do not attempt a second jobs.Complete transition here.
	summary.Succeeded++
	return nil
}

func sourceCacheRequestFromOriginal(original gallerysource.MaterializationOriginal) catalog.SourceCacheRequest {
	request := catalog.SourceCacheRequest{
		MaterializationID: original.MaterializationID,
		SourceObjectID:    original.SourceObjectID,
		AssetID:           original.AssetID,
		LibraryID:         original.LibraryID,
		BackendKey:        original.BackendKey,
		ETag:              original.ETag,
		Bytes:             original.Bytes,
		MediaType:         original.MediaType,
		Filename:          original.Name,
		SourceModifiedAt:  original.SourceModifiedAt,
	}
	if original.Publication.Valid() {
		request.Publication = original.Publication
	}
	return request
}

func (worker *SourceWorker) deferSourceInputCapacity(ctx context.Context, lease jobs.Lease,
	summary *SourceSummary,
) error {
	job, err := worker.deferJob(ctx, lease, jobs.Failure{
		Code: "source.input_capacity", Message: "temporary source input capacity is exhausted", Retryable: true,
	}, sourceInputRetryDelay, summary)
	if err == nil && job.State == jobs.StateQueued {
		summary.InputCapacityDeferred++
	}
	return err
}

// deferUntilNextcloudIsOn keeps work for the time after an administrator has
// saved an address again. It does not count as a failed attempt.
func (worker *SourceWorker) deferUntilNextcloudIsOn(ctx context.Context, lease jobs.Lease,
	summary *SourceSummary,
) error {
	_, err := worker.deferJob(ctx, lease, jobs.Failure{
		Code: "source.nextcloud_switched_off", Message: "Nextcloud is switched off", Retryable: true,
	}, nextcloudRetryDelay, summary)
	return err
}

func (worker *SourceWorker) deferJob(ctx context.Context, lease jobs.Lease, reason jobs.Failure,
	delay time.Duration, summary *SourceSummary,
) (jobs.Job, error) {
	deferrer, ok := worker.jobs.(sourceJobDeferrer)
	if !ok {
		return jobs.Job{}, fmt.Errorf("source job repository cannot defer a job")
	}
	job, err := deferrer.DeferFor(ctx, lease, reason, delay)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return jobs.Job{}, worker.acknowledgeJobCancellation(lease, summary)
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("defer source job: %w", err)
	}
	return job, recordSourceJobState(job, summary)
}

func (worker *SourceWorker) recordSourceInputInterruption(lease jobs.Lease, summary *SourceSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordJobFailure(cleanupContext, lease, jobs.Failure{
		Code: "source.worker_stopped", Message: "source worker stopped before input reacquisition completed", Retryable: true,
	}, summary)
}

func (worker *SourceWorker) cancelMaterializationForLostSourceAuthority(lease jobs.Lease,
	summary *SourceSummary,
) error {
	// The source domain repository atomically fences the materialization row
	// and cancels its job. Keeping the transition there prevents cancellation
	// from bypassing source accounting or leaving the row nonterminal.
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cancelled, err := worker.materializer.FailMaterialization(cleanupContext, lease, jobs.Failure{
		Code: "source.cancelled", Message: "source materialization source authority was lost", Retryable: false,
	})
	if err != nil {
		return fmt.Errorf("cancel source materialization after source authority loss: %w", err)
	}
	if cancelled.State != jobs.StateCancelled {
		return fmt.Errorf("source materialization source-authority cancellation returned state %q", cancelled.State)
	}
	summary.Cancelled++
	return nil
}

func (worker *SourceWorker) recordMaterializationInterruption(lease jobs.Lease, summary *SourceSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordMaterializationFailure(cleanupContext, lease, jobs.Failure{
		Code: "source.worker_stopped", Message: "source worker stopped before completion", Retryable: true,
	}, summary)
}

func (worker *SourceWorker) recordMaterializationFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure,
	summary *SourceSummary) error {
	job, err := worker.materializer.FailMaterialization(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record source materialization failure: %w", err)
	}
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return fmt.Errorf("record source materialization failure returned state %q", job.State)
	}
	return nil
}

func (worker *SourceWorker) processReconciliation(ctx context.Context, job jobs.Job,
	summary *SourceSummary) error {
	lease := job.CurrentLease()
	payload, err := decodeReconcilePayload(job.Payload)
	if err != nil {
		return worker.recordJobFailure(ctx, lease, jobs.Failure{
			Code: "source.invalid_reconcile_payload", Message: "source reconciliation payload is invalid",
			Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	current, err := worker.jobs.Heartbeat(jobContext, lease, nil)
	if err != nil {
		if ctx.Err() != nil || jobContext.Err() != nil {
			return worker.recordReconciliationInterruption(lease, ctx.Err(), jobContext.Err(), summary)
		}
		return fmt.Errorf("heartbeat source reconciliation: %w", err)
	}
	if current.CancelRequestedAt != nil {
		return worker.acknowledgeJobCancellation(lease, summary)
	}

	lastScanID := ""
	lastDirectories := -1
	for {
		scan, err := worker.materializer.ReconcileScheduledBatch(jobContext, lease, payload)
		if err != nil {
			if ctx.Err() != nil {
				return worker.recordReconciliationInterruption(lease, ctx.Err(), jobContext.Err(), summary)
			}
			if jobContext.Err() != nil {
				return worker.recordReconciliationInterruption(lease, nil, jobContext.Err(), summary)
			}
			if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
				return worker.deferUntilNextcloudIsOn(ctx, lease, summary)
			}
			failure := classifyReconcileFailure(err)
			return worker.recordJobFailure(ctx, lease, failure, summary)
		}
		if scan.State != "running" && scan.State != "completed" {
			return worker.recordJobFailure(ctx, lease, jobs.Failure{
				Code: "source.reconcile_invalid_state", Message: "source reconciliation returned an invalid state",
				Retryable: false,
			}, summary)
		}
		if scan.State == "completed" {
			result, err := json.Marshal(map[string]any{
				"scan_id": scan.ID, "directories_processed": scan.DirectoriesProcessed,
				"objects_seen": scan.ObjectsSeen, "ignored_seen": scan.IgnoredSeen,
			})
			if err != nil {
				return fmt.Errorf("encode source reconciliation result: %w", err)
			}
			if _, err := worker.jobs.Complete(jobContext, lease, jobs.Completion{Result: result}); err != nil {
				if errors.Is(err, jobs.ErrCancellationRequested) {
					return worker.acknowledgeJobCancellation(lease, summary)
				}
				if ctx.Err() != nil || jobContext.Err() != nil {
					return worker.recordReconciliationInterruption(lease, ctx.Err(), jobContext.Err(), summary)
				}
				return fmt.Errorf("complete source reconciliation: %w", err)
			}
			summary.Succeeded++
			return nil
		}
		if scan.ID == "" || scan.PendingDirectories < 1 || scan.DirectoriesProcessed < 1 ||
			(scan.ID == lastScanID && scan.DirectoriesProcessed <= lastDirectories) {
			return worker.recordJobFailure(ctx, lease, jobs.Failure{
				Code: "source.reconcile_stalled", Message: "source reconciliation made no durable progress",
				Retryable: true,
			}, summary)
		}
		lastScanID, lastDirectories = scan.ID, scan.DirectoriesProcessed
		progress, err := json.Marshal(map[string]any{
			"scan_id": scan.ID, "pending_directories": scan.PendingDirectories,
			"directories_processed": scan.DirectoriesProcessed,
		})
		if err != nil {
			return fmt.Errorf("encode source reconciliation progress: %w", err)
		}
		current, err = worker.jobs.Heartbeat(jobContext, lease, progress)
		if err != nil {
			if ctx.Err() != nil || jobContext.Err() != nil {
				return worker.recordReconciliationInterruption(lease, ctx.Err(), jobContext.Err(), summary)
			}
			return fmt.Errorf("heartbeat source reconciliation progress: %w", err)
		}
		if current.CancelRequestedAt != nil {
			return worker.acknowledgeJobCancellation(lease, summary)
		}
	}
}

func (worker *SourceWorker) recordReconciliationInterruption(lease jobs.Lease, parentErr, jobErr error,
	summary *SourceSummary) error {
	failure := jobs.Failure{
		Code: "source.worker_stopped", Message: "source worker stopped before completion", Retryable: true,
	}
	if parentErr == nil && errors.Is(jobErr, context.DeadlineExceeded) {
		failure = jobs.Failure{
			Code: "source.reconcile_timeout", Message: "source reconciliation exceeded its deadline",
			Retryable: true,
		}
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordJobFailure(cleanupContext, lease, failure, summary)
}

func (worker *SourceWorker) recordJobFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure,
	summary *SourceSummary) error {
	job, err := worker.jobs.Fail(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record source job failure: %w", err)
	}
	return recordSourceJobState(job, summary)
}

func (worker *SourceWorker) acknowledgeJobCancellation(lease jobs.Lease, summary *SourceSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.jobs.AcknowledgeCancellation(cleanupContext, lease)
	if err != nil {
		return fmt.Errorf("acknowledge source reconciliation cancellation: %w", err)
	}
	return recordSourceJobState(job, summary)
}

func recordSourceJobState(job jobs.Job, summary *SourceSummary) error {
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return fmt.Errorf("source failure transition returned state %q", job.State)
	}
	return nil
}

func classifySourceFailure(err error) jobs.Failure {
	switch {
	case errors.Is(err, gallerysource.ErrNotFound):
		return jobs.Failure{Code: "source.target_invalid", Message: "source materialization target is no longer available", Retryable: false}
	case errors.Is(err, gallerysource.ErrChanged), errors.Is(err, catalog.ErrSourceVersionChanged):
		return jobs.Failure{Code: "source.version_changed", Message: "source version changed during materialization", Retryable: false}
	case errors.Is(err, gallerysource.ErrTooLarge), errors.Is(err, storage.ErrObjectTooLarge):
		return jobs.Failure{Code: "source.object_too_large", Message: "source object exceeds the configured cache limit", Retryable: false}
	case errors.Is(err, gallerysource.ErrConflict), errors.Is(err, catalog.ErrInvalidMedia):
		return jobs.Failure{Code: "source.object_invalid", Message: "source object is not a supported immutable image", Retryable: false}
	case errors.Is(err, catalog.ErrNotFound):
		return jobs.Failure{Code: "source.target_changed", Message: "source authorization changed before catalog attachment", Retryable: false}
	case errors.Is(err, context.DeadlineExceeded):
		return jobs.Failure{Code: "source.timeout", Message: "source materialization exceeded its deadline", Retryable: true}
	case errors.Is(err, catalog.ErrStoreMismatch):
		return jobs.Failure{Code: "source.store_unavailable", Message: "source cache store configuration is unavailable", Retryable: true}
	default:
		return jobs.Failure{Code: "source.remote_unavailable", Message: "source materialization could not be completed", Retryable: true}
	}
}

func classifySourceInputFailure(err error) jobs.Failure {
	switch {
	case errors.Is(err, catalog.ErrSourceAuthorityLost), errors.Is(err, catalog.ErrSourceVersionChanged),
		errors.Is(err, catalog.ErrNotFound), errors.Is(err, gallerysource.ErrNotFound),
		errors.Is(err, gallerysource.ErrForbidden), errors.Is(err, gallerysource.ErrChanged):
		return jobs.Failure{Code: "source.input_stale", Message: "source input is no longer current", Retryable: false}
	case errors.Is(err, catalog.ErrSourceInputUnavailable):
		return jobs.Failure{Code: "source.input_unavailable", Message: "temporary source input is unavailable", Retryable: true}
	default:
		return classifySourceFailure(err)
	}
}

func classifyReconcileFailure(err error) jobs.Failure {
	switch {
	case errors.Is(err, gallerysource.ErrInvalidInput):
		return jobs.Failure{Code: "source.reconcile_invalid", Message: "source reconciliation input is invalid", Retryable: false}
	case errors.Is(err, gallerysource.ErrNotFound), errors.Is(err, gallerysource.ErrForbidden):
		return jobs.Failure{Code: "source.reconcile_target_invalid", Message: "source reconciliation target is no longer authorized", Retryable: false}
	case errors.Is(err, gallerysource.ErrConflict):
		return jobs.Failure{Code: "source.reconcile_conflict", Message: "source reconciliation was superseded", Retryable: false}
	case errors.Is(err, gallerysource.ErrBusy):
		return jobs.Failure{Code: "source.reconcile_busy", Message: "another source scan currently holds the grant", Retryable: true}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return jobs.Failure{Code: "source.reconcile_timeout", Message: "source reconciliation exceeded its deadline", Retryable: true}
	case errors.Is(err, gallerysource.ErrRemote):
		return jobs.Failure{Code: "source.reconcile_remote", Message: "source reconciliation is temporarily unavailable", Retryable: true}
	default:
		return jobs.Failure{Code: "source.reconcile_failed", Message: "source reconciliation could not be completed", Retryable: true}
	}
}

type sourcePayload struct {
	MaterializationID string `json:"materialization_id"`
}

func decodeSourcePayload(document json.RawMessage) (sourcePayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload sourcePayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.MaterializationID) == "" {
		return sourcePayload{}, fmt.Errorf("invalid source materialization payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return sourcePayload{}, fmt.Errorf("invalid source materialization payload")
	}
	return payload, nil
}

func decodeReconcilePayload(document json.RawMessage) (gallerysource.ScheduledReconcile, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload gallerysource.ScheduledReconcile
	if err := decoder.Decode(&payload); err != nil || payload.Generation < 1 || payload.IntervalSeconds < 1 {
		return gallerysource.ScheduledReconcile{}, fmt.Errorf("invalid source reconciliation payload")
	}
	newPayload := strings.TrimSpace(payload.SourceBindingID) != "" || payload.AuthorityRevision != 0
	legacyPayload := strings.TrimSpace(payload.GrantID) != "" || payload.GrantRevision != 0
	if newPayload == legacyPayload {
		return gallerysource.ScheduledReconcile{}, fmt.Errorf("invalid source reconciliation payload")
	}
	if newPayload {
		if strings.TrimSpace(payload.SourceBindingID) == "" || payload.AuthorityRevision < 1 ||
			strings.TrimSpace(payload.GrantID) != "" || payload.GrantRevision != 0 {
			return gallerysource.ScheduledReconcile{}, fmt.Errorf("invalid source reconciliation payload")
		}
	} else if strings.TrimSpace(payload.GrantID) == "" || payload.GrantRevision < 1 ||
		strings.TrimSpace(payload.SourceBindingID) != "" || payload.AuthorityRevision != 0 {
		return gallerysource.ScheduledReconcile{}, fmt.Errorf("invalid source reconciliation payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return gallerysource.ScheduledReconcile{}, fmt.Errorf("invalid source reconciliation payload")
	}
	return payload, nil
}

func decodePreparationPayload(document json.RawMessage) (gallerysource.PreparationJob, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload gallerysource.PreparationJob
	if err := decoder.Decode(&payload); err != nil || !preparationPayloadUUID.MatchString(payload.PreparationID) ||
		payload.RunRevision < 1 || payload.Sequence < 1 {
		return gallerysource.PreparationJob{}, fmt.Errorf("invalid source preparation payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return gallerysource.PreparationJob{}, fmt.Errorf("invalid source preparation payload")
	}
	return payload, nil
}

func decodePreparationStageProjectionPayload(document json.RawMessage) (gallerysource.PreparationStageProjectionJob, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var payload gallerysource.PreparationStageProjectionJob
	if err := decoder.Decode(&payload); err != nil || decoder.More() || !preparationPayloadUUID.MatchString(payload.PreparationID) || payload.Generation < 1 || payload.Sequence < 1 {
		return gallerysource.PreparationStageProjectionJob{}, fmt.Errorf("invalid source preparation stage payload")
	}
	return payload, nil
}

func classifyPreparationFailure(err error) jobs.Failure {
	switch {
	case errors.Is(err, gallerysource.ErrInvalidInput):
		return jobs.Failure{Code: "source.prepare_invalid", Message: "source preparation is invalid", Retryable: false}
	case errors.Is(err, gallerysource.ErrForbidden), errors.Is(err, gallerysource.ErrNotFound), errors.Is(err, gallerysource.ErrConflict):
		return jobs.Failure{Code: "source.prepare_snapshot_invalid", Message: "source preparation snapshot is no longer current", Retryable: false}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return jobs.Failure{Code: "source.prepare_timeout", Message: "source preparation exceeded its deadline", Retryable: true}
	default:
		return jobs.Failure{Code: "source.prepare_failed", Message: "source preparation could not be completed", Retryable: true}
	}
}

func decodeSelectionActivationPayload(document json.RawMessage) (gallerysource.SelectionActivationJob, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var payload gallerysource.SelectionActivationJob
	if err := decoder.Decode(&payload); err != nil || !preparationPayloadUUID.MatchString(payload.WorkID) || payload.Sequence < 1 {
		return payload, fmt.Errorf("invalid source selection activation payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return payload, fmt.Errorf("invalid source selection activation payload")
	}
	return payload, nil
}

func (worker *SourceWorker) processSelectionActivation(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	processor, ok := worker.materializer.(selectionActivationProcessor)
	if !ok {
		return worker.recordJobFailure(ctx, job.CurrentLease(), jobs.Failure{Code: "source.selection_activation_unavailable", Message: "source selection activation is unavailable", Retryable: true}, summary)
	}
	payload, err := decodeSelectionActivationPayload(job.Payload)
	failure := jobs.Failure{Code: "source.selection_activation_invalid", Message: "source selection activation payload is invalid", Retryable: false}
	if err == nil {
		jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
		defer cancel()
		batch, processErr := processor.ProcessSelectionActivationBatch(jobContext, job.CurrentLease(), payload)
		if processErr == nil {
			switch batch.State {
			case "running", "cleaning", "completed":
				summary.Succeeded++
				return nil
			}
			failure = jobs.Failure{Code: "source.selection_activation_invalid_state", Message: "source selection activation returned an invalid state", Retryable: false}
		} else {
			failure = jobs.Failure{Code: "source.selection_activation_failed", Message: "source selection activation failed", Retryable: true}
			if errors.Is(processErr, gallerysource.ErrInvalidInput) || errors.Is(processErr, gallerysource.ErrConflict) || errors.Is(processErr, gallerysource.ErrForbidden) || errors.Is(processErr, gallerysource.ErrNotFound) {
				failure = jobs.Failure{Code: "source.selection_activation_stale", Message: "source selection activation authority is no longer current", Retryable: false}
			}
			if ctx.Err() != nil || jobContext.Err() != nil || errors.Is(processErr, jobs.ErrCancellationRequested) {
				failure = jobs.Failure{Code: "source.worker_stopped", Message: "source worker stopped before selection activation completed", Retryable: true}
			}
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result, err := processor.FailSelectionActivation(cleanup, job.CurrentLease(), failure)
	if err != nil {
		return fmt.Errorf("record source selection activation failure: %w", err)
	}
	return recordSourceJobState(result, summary)
}
