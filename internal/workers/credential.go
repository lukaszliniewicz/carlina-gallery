package workers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	credentialQueue             = "credential"
	credentialRewrapKind        = "credential.rewrap"
	defaultCredentialJobTimeout = 15 * time.Minute
)

// credentialRewrapProcessor owns the fenced, transactional unit of rewrap
// work. Every successful call extends the supplied job's lease and commits its
// batch before returning.
type credentialRewrapProcessor interface {
	ProcessRewrap(context.Context, jobs.Job, int) (credentialkeys.RewrapBatchResult, error)
}

type credentialJobRepository interface {
	Claim(context.Context, string, string) (jobs.Job, bool, error)
	Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error)
}

// CredentialOptions bounds the work performed while one credential job lease
// is held.
type CredentialOptions struct {
	WorkerID   string
	JobTimeout time.Duration
	BatchSize  int
}

// CredentialSummary contains only aggregate, non-sensitive worker outcomes.
type CredentialSummary struct {
	Claimed   int `json:"claimed"`
	Succeeded int `json:"succeeded"`
	Retried   int `json:"retried"`
	Dead      int `json:"dead"`
	Cancelled int `json:"cancelled"`
	Batches   int `json:"batches"`
	Envelopes int `json:"envelopes"`
}

// CredentialWorker consumes credential.rewrap jobs. The credential-key service
// intentionally owns payload validation and all rewrap transaction details, so
// this worker never decodes or reports credential/key/envelope identifiers.
type CredentialWorker struct {
	processor credentialRewrapProcessor
	jobs      credentialJobRepository
	options   CredentialOptions
}

// NewCredential validates the dependencies and local worker bounds.
func NewCredential(processor credentialRewrapProcessor, jobRepository credentialJobRepository,
	options CredentialOptions,
) (*CredentialWorker, error) {
	if processor == nil || jobRepository == nil {
		return nil, fmt.Errorf("credential worker requires rewrap processor and jobs dependencies")
	}
	options.WorkerID = strings.TrimSpace(options.WorkerID)
	if options.WorkerID == "" || len(options.WorkerID) > 200 {
		return nil, fmt.Errorf("credential worker ID must contain between 1 and 200 bytes")
	}
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultCredentialJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return nil, fmt.Errorf("credential job timeout must be between 1s and 23h")
	}
	if options.BatchSize < 1 || options.BatchSize > 500 {
		return nil, fmt.Errorf("credential batch size must be between 1 and 500")
	}
	return &CredentialWorker{processor: processor, jobs: jobRepository, options: options}, nil
}

// RunOnce claims and processes at most maximumJobs credential jobs.
func (worker *CredentialWorker) RunOnce(ctx context.Context, maximumJobs int) (CredentialSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return CredentialSummary{}, fmt.Errorf("credential maximum jobs must be between 1 and 10000")
	}

	summary := CredentialSummary{}
	for summary.Claimed < maximumJobs {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		job, found, err := worker.jobs.Claim(ctx, credentialQueue, worker.options.WorkerID)
		if err != nil {
			return summary, errors.New("claim credential job")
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

func (worker *CredentialWorker) process(ctx context.Context, job jobs.Job, summary *CredentialSummary) error {
	if job.Kind != credentialRewrapKind {
		return worker.recordFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "credential.unsupported_job", Message: "unsupported credential job kind", Retryable: false,
		}, summary)
	}

	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()

	var previousRemaining int64
	havePreviousRemaining := false
	for {
		result, err := worker.processor.ProcessRewrap(jobContext, job, worker.options.BatchSize)
		if err != nil {
			switch {
			case errors.Is(err, jobs.ErrCancellationRequested):
				return worker.acknowledgeCancellation(job.CurrentLease(), summary)
			case errors.Is(err, jobs.ErrLeaseLost):
				// The lease token may already belong to another attempt. Do not
				// attempt any transition with it.
				return fmt.Errorf("credential rewrap lease lost: %w", jobs.ErrLeaseLost)
			case ctx.Err() != nil || jobContext.Err() != nil:
				return worker.recordInterruption(job.CurrentLease(), summary)
			default:
				return worker.recordFailure(ctx, job.CurrentLease(), classifyCredentialFailure(err), summary)
			}
		}

		if invalidCredentialRewrapResult(result, worker.options.BatchSize, previousRemaining, havePreviousRemaining) {
			return worker.recordFailure(ctx, job.CurrentLease(), jobs.Failure{
				Code: "credential.rewrap_nonprogress", Message: "credential rewrap made no progress", Retryable: true,
			}, summary)
		}
		summary.Batches++
		summary.Envelopes += result.Processed
		if result.Completed {
			summary.Succeeded++
			return nil
		}
		previousRemaining = result.Remaining
		havePreviousRemaining = true
	}
}

func invalidCredentialRewrapResult(result credentialkeys.RewrapBatchResult, batchSize int,
	previousRemaining int64, havePreviousRemaining bool,
) bool {
	if result.Processed < 0 || result.Processed > batchSize || result.Remaining < 0 {
		return true
	}
	if result.Completed {
		return result.Remaining != 0
	}
	if result.Processed == 0 {
		return true
	}
	return havePreviousRemaining && result.Remaining >= previousRemaining
}

func (worker *CredentialWorker) recordInterruption(lease jobs.Lease, summary *CredentialSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordFailure(cleanupContext, lease, jobs.Failure{
		Code: "credential.worker_stopped", Message: "credential worker stopped before completion", Retryable: true,
	}, summary)
}

func (worker *CredentialWorker) recordFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure,
	summary *CredentialSummary,
) error {
	job, err := worker.jobs.Fail(ctx, lease, failure)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeCancellation(lease, summary)
	}
	if errors.Is(err, jobs.ErrLeaseLost) {
		return fmt.Errorf("credential failure lease lost: %w", jobs.ErrLeaseLost)
	}
	if err != nil {
		return errors.New("record credential job failure")
	}
	return countCredentialFailure(job, summary)
}

func (worker *CredentialWorker) acknowledgeCancellation(lease jobs.Lease, summary *CredentialSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.jobs.AcknowledgeCancellation(cleanupContext, lease)
	if errors.Is(err, jobs.ErrLeaseLost) {
		return fmt.Errorf("credential cancellation lease lost: %w", jobs.ErrLeaseLost)
	}
	if err != nil {
		return errors.New("acknowledge credential cancellation")
	}
	if job.State != jobs.StateCancelled {
		return errors.New("credential cancellation did not produce a cancelled job")
	}
	summary.Cancelled++
	return nil
}

func countCredentialFailure(job jobs.Job, summary *CredentialSummary) error {
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return errors.New("credential failure did not produce a terminal or queued job")
	}
	return nil
}

func classifyCredentialFailure(err error) jobs.Failure {
	switch {
	case errors.Is(err, credentialkeys.ErrRewrapJobInvalid):
		return jobs.Failure{Code: "credential.invalid_job", Message: "credential rewrap job is invalid", Retryable: false}
	case errors.Is(err, credentialkeys.ErrRewrapEnvelopeInvalid):
		return jobs.Failure{Code: "credential.envelope_invalid", Message: "credential rewrap envelope is invalid", Retryable: false}
	case errors.Is(err, credentialkeys.ErrAttestationInvalid):
		return jobs.Failure{Code: "credential.authority_invalid", Message: "credential rewrap authority data is invalid", Retryable: false}
	case errors.Is(err, credentialkeys.ErrGenerationConflict):
		return jobs.Failure{Code: "credential.generation_changed", Message: "credential rewrap was superseded by a generation change", Retryable: false}
	case errors.Is(err, credentialkeys.ErrConfigurationMismatch):
		return jobs.Failure{Code: "credential.configuration_changed", Message: "credential rewrap was superseded by a configuration change", Retryable: false}
	case errors.Is(err, credentialkeys.ErrSourceKeyUnavailable):
		return jobs.Failure{Code: "credential.source_key_unavailable", Message: "credential rewrap source key is unavailable", Retryable: true}
	case errors.Is(err, credentialkeys.ErrReferencedKeyUnavailable):
		return jobs.Failure{Code: "credential.referenced_key_unavailable", Message: "credential rewrap key material is unavailable", Retryable: true}
	case errors.Is(err, credentialkeys.ErrUnavailable):
		return jobs.Failure{Code: "credential.unavailable", Message: "credential rewrap service is unavailable", Retryable: true}
	case errors.Is(err, credentialkeys.ErrRewrapConflict):
		return jobs.Failure{Code: "credential.rewrap_conflict", Message: "credential rewrap conflicted with concurrent work", Retryable: true}
	default:
		return jobs.Failure{Code: "credential.rewrap_failed", Message: "credential rewrap could not be completed", Retryable: true}
	}
}
