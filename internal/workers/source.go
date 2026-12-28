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

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const (
	defaultSourceJobTimeout = 15 * time.Minute
	// nextcloudRetryDelay is how soon work goes on after Nextcloud is on again.
	nextcloudRetryDelay = 5 * time.Minute
)

var (
	selectionPayloadUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type selectionActivator interface {
	RecoverSelectionActivations(context.Context, int) (int, error)
	ProcessSelectionActivationBatch(context.Context, jobs.Lease, gallerysource.SelectionActivationJob) (gallerysource.SelectionActivationBatch, error)
	FailSelectionActivation(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
}

type sourceJobRepository interface {
	ClaimChoice(context.Context, string, jobs.Choice, string) (jobs.Job, bool, error)
	DeferFor(context.Context, jobs.Lease, jobs.Failure, time.Duration) (jobs.Job, error)
	Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error)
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
	Claimed   int `json:"claimed"`
	Succeeded int `json:"succeeded"`
	Retried   int `json:"retried"`
	Dead      int `json:"dead"`
	Cancelled int `json:"cancelled"`
}

// SourceWorker consumes the jobs of the source queue except imports, which have
// lanes of their own. It reports only aggregate outcomes and never logs source
// paths, names, ETags, or credentials.
type SourceWorker struct {
	jobs       sourceJobRepository
	selections selectionActivator
	mutations  sourceMutationProcessor
	purges     managedPurgeProcessor
	options    SourceOptions
}

// SetManagedPurgeProcessor adds the optional schema-51 irreversible worker
// authority without widening the stable source-worker constructor used by
// older test fixtures. A migrated runtime installs it explicitly.
func (worker *SourceWorker) SetManagedPurgeProcessor(processor managedPurgeProcessor) {
	worker.purges = processor
}

func NewSource(jobRepository *jobs.Repository, selections selectionActivator,
	options SourceOptions, mutations sourceMutationProcessor) (*SourceWorker, error) {
	if jobRepository == nil || selections == nil || mutations == nil {
		return nil, fmt.Errorf("source worker requires jobs, selections, and source mutation dependencies")
	}
	options, err := options.normalized()
	if err != nil {
		return nil, err
	}
	return &SourceWorker{jobs: jobRepository, selections: selections, mutations: mutations, options: options}, nil
}

func (options SourceOptions) normalized() (SourceOptions, error) {
	options.WorkerID = strings.TrimSpace(options.WorkerID)
	if options.WorkerID == "" || len(options.WorkerID) > 200 {
		return options, fmt.Errorf("source worker ID must contain between 1 and 200 bytes")
	}
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultSourceJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return options, fmt.Errorf("source job timeout must be between 1s and 23h")
	}
	return options, nil
}

func (worker *SourceWorker) RunOnce(ctx context.Context, maximumJobs int) (SourceSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return SourceSummary{}, fmt.Errorf("source maximum jobs must be between 1 and 10000")
	}
	summary := SourceSummary{}
	if _, err := worker.selections.RecoverSelectionActivations(ctx, maximumJobs); err != nil {
		return summary, fmt.Errorf("recover source selection activations: %w", err)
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
		job, found, err := worker.jobs.ClaimChoice(claimContext, "source", jobs.Choice{NotKinds: importKinds}, worker.options.WorkerID)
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
	case "source.selection_activate":
		return worker.processSelectionActivation(jobContext, job, summary)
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

// deferUntilNextcloudIsOn keeps work for the time after an administrator has
// saved an address again. It does not count as a failed attempt.
func (worker *SourceWorker) deferUntilNextcloudIsOn(ctx context.Context, lease jobs.Lease,
	summary *SourceSummary,
) error {
	job, err := worker.jobs.DeferFor(ctx, lease, jobs.Failure{
		Code: "source.nextcloud_switched_off", Message: "Nextcloud is switched off", Retryable: true,
	}, nextcloudRetryDelay)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		job, err = worker.jobs.AcknowledgeCancellation(cleanup, lease)
	}
	if err != nil {
		return fmt.Errorf("defer source job: %w", err)
	}
	return recordSourceJobState(job, summary)
}

func (worker *SourceWorker) recordJobFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure,
	summary *SourceSummary) error {
	job, err := worker.jobs.Fail(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record source job failure: %w", err)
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

func decodeSelectionActivationPayload(document json.RawMessage) (gallerysource.SelectionActivationJob, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var payload gallerysource.SelectionActivationJob
	if err := decoder.Decode(&payload); err != nil || !selectionPayloadUUID.MatchString(payload.WorkID) || payload.Sequence < 1 {
		return payload, fmt.Errorf("invalid source selection activation payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return payload, fmt.Errorf("invalid source selection activation payload")
	}
	return payload, nil
}

func (worker *SourceWorker) processSelectionActivation(ctx context.Context, job jobs.Job, summary *SourceSummary) error {
	payload, err := decodeSelectionActivationPayload(job.Payload)
	failure := jobs.Failure{Code: "source.selection_activation_invalid", Message: "source selection activation payload is invalid", Retryable: false}
	if err == nil {
		jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
		defer cancel()
		batch, processErr := worker.selections.ProcessSelectionActivationBatch(jobContext, job.CurrentLease(), payload)
		if processErr == nil {
			switch batch.State {
			case "running", "completed":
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
	result, err := worker.selections.FailSelectionActivation(cleanup, job.CurrentLease(), failure)
	if err != nil {
		return fmt.Errorf("record source selection activation failure: %w", err)
	}
	return recordSourceJobState(result, summary)
}
