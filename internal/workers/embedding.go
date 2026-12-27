package workers

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const defaultEmbeddingJobTimeout = 3 * time.Minute

type embeddingWorkRepository interface {
	ExpandRun(context.Context, jobs.Lease, search.RunPayload, int) (search.ExpansionResult, error)
	BeginAsset(context.Context, jobs.Lease, search.AssetPayload) (search.EmbeddingInput, error)
	AuthorizeAssetEgress(context.Context, jobs.Lease, search.AssetPayload) error
	WaitAsset(context.Context, jobs.Lease, search.AssetPayload) (jobs.Job, bool, error)
	WakeReadyInputs(context.Context, int) (int64, error)
	CompleteAsset(context.Context, jobs.Lease, search.AssetPayload, int64, string, []float32) error
	TryReuseAsset(context.Context, jobs.Lease, search.AssetPayload, int64, string) (bool, error)
	DeferAsset(context.Context, jobs.Lease, search.AssetPayload) (jobs.Job, error)
	DeferUnavailableAsset(context.Context, jobs.Lease, search.AssetPayload) (jobs.Job, error)
	SkipAsset(context.Context, jobs.Lease, search.AssetPayload, string) error
	FailAsset(context.Context, jobs.Lease, search.AssetPayload, jobs.Failure) (jobs.Job, error)
	FailRun(context.Context, jobs.Lease, search.RunPayload, jobs.Failure) (jobs.Job, error)
	PurgeChunk(context.Context, jobs.Lease, search.RunPayload, int) (bool, int64, error)
}

// EmbeddingProvider is the provider-neutral image embedding contract held by
// one immutable runtime snapshot.
type EmbeddingProvider interface {
	EmbedImage(context.Context, search.Space, string, []byte) ([]float32, error)
}

// EmbeddingRuntime is acquired once for each provider-consuming asset job and
// is never retained by the worker across jobs.
type EmbeddingRuntime struct {
	ActivationGeneration int64
	Provider             EmbeddingProvider
}

// EmbeddingRuntimeResolver supplies the current immutable provider runtime.
// Implementations must fail closed when the active adapter-build identity does
// not match the running process.
type EmbeddingRuntimeResolver interface {
	ResolveEmbeddingRuntime(context.Context) (EmbeddingRuntime, error)
}

type embeddingJobRepository interface {
	Claim(context.Context, string, string) (jobs.Job, bool, error)
	Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error)
	AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error)
}

type EmbeddingOptions struct {
	WorkerID      string
	JobTimeout    time.Duration
	ExpansionSize int
	PurgeSize     int
	MaximumBytes  int64
}

type EmbeddingSummary struct {
	Claimed   int `json:"claimed"`
	Succeeded int `json:"succeeded"`
	Reused    int `json:"reused"`
	Retried   int `json:"retried"`
	Waiting   int `json:"waiting"`
	Dead      int `json:"dead"`
	Cancelled int `json:"cancelled"`
}

type EmbeddingWorker struct {
	repository embeddingWorkRepository
	jobs       embeddingJobRepository
	runtime    EmbeddingRuntimeResolver
	stores     map[string]storage.ObjectStore
	options    EmbeddingOptions
}

func NewEmbedding(repository embeddingWorkRepository, jobRepository embeddingJobRepository,
	runtime EmbeddingRuntimeResolver, stores []storage.ObjectStore, options EmbeddingOptions,
) (*EmbeddingWorker, error) {
	if repository == nil || jobRepository == nil || runtime == nil {
		return nil, fmt.Errorf("embedding worker requires repository, jobs, and runtime resolver dependencies")
	}
	options.WorkerID = strings.TrimSpace(options.WorkerID)
	if options.WorkerID == "" || len(options.WorkerID) > 200 {
		return nil, fmt.Errorf("embedding worker ID must contain between 1 and 200 bytes")
	}
	if options.JobTimeout == 0 {
		options.JobTimeout = defaultEmbeddingJobTimeout
	}
	if options.JobTimeout < time.Second || options.JobTimeout > 23*time.Hour {
		return nil, fmt.Errorf("embedding job timeout must be between 1s and 23h")
	}
	if options.ExpansionSize == 0 {
		options.ExpansionSize = search.DefaultExpansionLimit
	}
	if options.ExpansionSize < 1 || options.ExpansionSize > 1000 {
		return nil, fmt.Errorf("embedding expansion size must be between 1 and 1000")
	}
	if options.PurgeSize == 0 {
		options.PurgeSize = 1000
	}
	if options.PurgeSize < 1 || options.PurgeSize > 10_000 {
		return nil, fmt.Errorf("embedding purge size must be between 1 and 10000")
	}
	if options.MaximumBytes == 0 {
		options.MaximumBytes = 64 << 20
	}
	if options.MaximumBytes < 64<<10 || options.MaximumBytes > 64<<20 {
		return nil, fmt.Errorf("embedding maximum bytes must be between 64 KiB and 64 MiB")
	}
	storeMap := make(map[string]storage.ObjectStore, len(stores))
	for _, store := range stores {
		if store == nil || strings.TrimSpace(store.BackendKey()) == "" {
			return nil, fmt.Errorf("embedding worker store is invalid")
		}
		if _, duplicate := storeMap[store.BackendKey()]; duplicate {
			return nil, fmt.Errorf("embedding worker store key %q is duplicated", store.BackendKey())
		}
		storeMap[store.BackendKey()] = store
	}
	if len(storeMap) == 0 {
		return nil, fmt.Errorf("embedding worker requires at least one object store")
	}
	return &EmbeddingWorker{
		repository: repository, jobs: jobRepository, runtime: runtime,
		stores: storeMap, options: options,
	}, nil
}

func (worker *EmbeddingWorker) RunOnce(ctx context.Context, maximumJobs int) (EmbeddingSummary, error) {
	if maximumJobs < 1 || maximumJobs > 10_000 {
		return EmbeddingSummary{}, fmt.Errorf("embedding maximum jobs must be between 1 and 10000")
	}
	summary := EmbeddingSummary{}
	if maintenance, ok := worker.repository.(interface {
		ReconcileCPUMaintenance(context.Context, int) (int, error)
	}); ok {
		if _, err := maintenance.ReconcileCPUMaintenance(ctx, min(maximumJobs, 100)); err != nil {
			return summary, fmt.Errorf("reconcile CPU embedding maintenance: %w", err)
		}
	}
	if _, err := worker.repository.WakeReadyInputs(ctx, min(maximumJobs, 1000)); err != nil {
		return summary, fmt.Errorf("reconcile ready embedding inputs: %w", err)
	}
	for summary.Claimed < maximumJobs {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		job, found, err := worker.jobs.Claim(ctx, search.Queue, worker.options.WorkerID)
		if err != nil {
			return summary, fmt.Errorf("claim embedding job: %w", err)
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

func (worker *EmbeddingWorker) process(ctx context.Context, job jobs.Job,
	summary *EmbeddingSummary,
) error {
	switch job.Kind {
	case search.JobKindBuildRun:
		return worker.processBuild(ctx, job, summary)
	case search.JobKindEmbedAsset:
		return worker.processAsset(ctx, job, summary)
	case search.JobKindPurgeRun:
		return worker.processPurge(ctx, job, summary)
	default:
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "embedding.unsupported_job", Message: "unsupported embedding job kind", Retryable: false,
		}, summary)
	}
}

func (worker *EmbeddingWorker) processBuild(ctx context.Context, job jobs.Job,
	summary *EmbeddingSummary,
) error {
	var payload search.RunPayload
	if err := decodeEmbeddingPayload(job.Payload, &payload); err != nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "embedding.invalid_payload", Message: "embedding run payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	result, err := worker.repository.ExpandRun(jobContext, job.CurrentLease(), payload, worker.options.ExpansionSize)
	if err == nil {
		summary.Reused += result.ReusedItems
		summary.Succeeded++
		return nil
	}
	if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
		return worker.acknowledgeCancellation(job.CurrentLease(), summary)
	}
	if jobContext.Err() != nil {
		return worker.recordRunInterruption(job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.worker_stopped", Message: "embedding run expansion was interrupted", Retryable: true,
		}, summary)
	}
	return worker.recordRunFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
		Code: "embedding.run_expand", Message: "embedding run could not be expanded", Retryable: true,
	}, summary)
}

func (worker *EmbeddingWorker) processAsset(ctx context.Context, job jobs.Job,
	summary *EmbeddingSummary,
) error {
	var payload search.AssetPayload
	if err := decodeEmbeddingPayload(job.Payload, &payload); err != nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "embedding.invalid_payload", Message: "embedding asset payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	runtime, err := worker.runtime.ResolveEmbeddingRuntime(jobContext)
	if err != nil || runtime.ActivationGeneration < 1 || runtime.Provider == nil {
		if jobContext.Err() != nil {
			return worker.recordAssetInterruption(job.CurrentLease(), payload, summary)
		}
		return worker.deferProviderConfigChange(job.CurrentLease(), payload, summary)
	}
	input, err := worker.repository.BeginAsset(jobContext, job.CurrentLease(), payload)
	if errors.Is(err, search.ErrInputUnavailable) {
		waitingJob, waiting, waitErr := worker.repository.WaitAsset(jobContext, job.CurrentLease(), payload)
		if waitErr != nil {
			switch {
			case errors.Is(waitErr, search.ErrRunFenced), errors.Is(waitErr, jobs.ErrCancellationRequested), errors.Is(waitErr, jobs.ErrLeaseLost):
				return worker.acknowledgeCancellation(job.CurrentLease(), summary)
			case errors.Is(waitErr, search.ErrEmbeddingTargetOld):
				if skipErr := worker.repository.SkipAsset(ctx, job.CurrentLease(), payload, "revision_changed"); skipErr != nil {
					if errors.Is(skipErr, search.ErrRunFenced) || errors.Is(skipErr, jobs.ErrCancellationRequested) || errors.Is(skipErr, jobs.ErrLeaseLost) {
						return worker.acknowledgeCancellation(job.CurrentLease(), summary)
					}
					return fmt.Errorf("skip stale waiting embedding target: %w", skipErr)
				}
				summary.Succeeded++
				return nil
			case errors.Is(waitErr, search.ErrSourceAuthorityLost):
				return worker.skipSourceAuthority(jobContext, job.CurrentLease(), payload, summary)
			case errors.Is(waitErr, search.ErrInputConfiguration), errors.Is(waitErr, search.ErrEmbeddingRetired):
				return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
					Code: "embedding.input_unproducible", Message: "embedding input derivative cannot be produced", Retryable: false,
				}, summary)
			}
			return fmt.Errorf("park pending embedding input: %w", waitErr)
		}
		if waiting {
			if waitingJob.State != jobs.StateWaiting {
				return fmt.Errorf("embedding input wait returned state %q", waitingJob.State)
			}
			summary.Waiting++
			return nil
		}
		// The derivative became ready between the initial lookup and the
		// serialized wait check; retry once while this lease remains live.
		input, err = worker.repository.BeginAsset(jobContext, job.CurrentLease(), payload)
	}
	switch {
	case err == nil:
	case errors.Is(err, search.ErrSourceAuthorityLost):
		return worker.skipSourceAuthority(jobContext, job.CurrentLease(), payload, summary)
	case errors.Is(err, search.ErrEmbeddingTargetOld):
		if err := worker.repository.SkipAsset(ctx, job.CurrentLease(), payload, "revision_changed"); err != nil {
			if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
				return worker.acknowledgeCancellation(job.CurrentLease(), summary)
			}
			return fmt.Errorf("skip stale embedding target: %w", err)
		}
		summary.Succeeded++
		return nil
	case errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost):
		return worker.acknowledgeCancellation(job.CurrentLease(), summary)
	case errors.Is(err, search.ErrEmbeddingUnavailable):
		return worker.deferUnavailableAsset(job.CurrentLease(), payload, summary)
	case errors.Is(err, search.ErrEmbeddingRetired):
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.space_retired", Message: "embedding provider or space is no longer configured", Retryable: false,
		}, summary)
	case errors.Is(err, search.ErrInputUnavailable):
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.input_race", Message: "embedding input readiness changed during handoff", Retryable: true,
		}, summary)
	case jobContext.Err() != nil:
		return worker.recordAssetInterruption(job.CurrentLease(), payload, summary)
	default:
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.target_unavailable", Message: "embedding target could not be loaded", Retryable: true,
		}, summary)
	}
	if input.ByteLength < 1 || input.ByteLength > worker.options.MaximumBytes {
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.input_size", Message: "embedding input exceeds worker size bounds", Retryable: false,
		}, summary)
	}
	store, exists := worker.stores[input.BackendKey]
	if !exists {
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.store_unavailable", Message: "embedding input store is not configured", Retryable: true,
		}, summary)
	}
	object, err := store.Open(jobContext, input.ObjectKey, 0, -1)
	if err != nil {
		failure := jobs.Failure{Code: "embedding.object_read", Message: "embedding input could not be read", Retryable: true}
		if errors.Is(err, storage.ErrObjectNotFound) {
			failure = jobs.Failure{Code: "embedding.object_missing", Message: "embedding input object is missing", Retryable: false}
		}
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, failure, summary)
	}
	data, readErr := io.ReadAll(io.LimitReader(object.Reader, worker.options.MaximumBytes+1))
	closeErr := object.Reader.Close()
	if readErr == nil && closeErr != nil {
		readErr = closeErr
	}
	if readErr != nil || int64(len(data)) != input.ByteLength || int64(len(data)) > worker.options.MaximumBytes {
		clearBytes(data)
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.object_read", Message: "embedding input could not be read completely", Retryable: true,
		}, summary)
	}
	if !embeddingInputIntegrityValid(data, input.SHA256) {
		clearBytes(data)
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.object_integrity", Message: "embedding input object failed its integrity check", Retryable: false,
		}, summary)
	}
	reused, reuseErr := worker.repository.TryReuseAsset(jobContext, job.CurrentLease(), payload,
		runtime.ActivationGeneration, input.Space.ProviderConfigDigest)
	if reuseErr != nil {
		clearBytes(data)
		return worker.handleAssetCompletionError(ctx, jobContext, job.CurrentLease(), payload, reuseErr, summary)
	}
	if reused {
		clearBytes(data)
		summary.Succeeded++
		summary.Reused++
		return nil
	}
	if err := worker.repository.AuthorizeAssetEgress(jobContext, job.CurrentLease(), payload); err != nil {
		clearBytes(data)
		switch {
		case errors.Is(err, search.ErrSourceAuthorityLost):
			return worker.skipSourceAuthority(jobContext, job.CurrentLease(), payload, summary)
		case errors.Is(err, search.ErrEmbeddingTargetOld):
			if skipErr := worker.repository.SkipAsset(ctx, job.CurrentLease(), payload, "revision_changed"); skipErr != nil {
				if errors.Is(skipErr, search.ErrRunFenced) || errors.Is(skipErr, jobs.ErrCancellationRequested) || errors.Is(skipErr, jobs.ErrLeaseLost) {
					return worker.acknowledgeCancellation(job.CurrentLease(), summary)
				}
				return fmt.Errorf("skip stale pre-egress embedding target: %w", skipErr)
			}
			summary.Succeeded++
			return nil
		case errors.Is(err, search.ErrRunFenced), errors.Is(err, jobs.ErrCancellationRequested), errors.Is(err, jobs.ErrLeaseLost):
			return worker.acknowledgeCancellation(job.CurrentLease(), summary)
		case jobContext.Err() != nil:
			return worker.recordAssetInterruption(job.CurrentLease(), payload, summary)
		default:
			return fmt.Errorf("authorize embedding provider egress: %w", err)
		}
	}
	egressContext := providers.WithEmbeddingEgressAuthorization(jobContext, func(ctx context.Context) error {
		return worker.repository.AuthorizeAssetEgress(ctx, job.CurrentLease(), payload)
	})
	vector, embedErr := runtime.Provider.EmbedImage(egressContext, input.Space, input.MediaType, data)
	clearBytes(data)
	if embedErr != nil {
		switch {
		case errors.Is(embedErr, search.ErrSourceAuthorityLost):
			return worker.skipSourceAuthority(jobContext, job.CurrentLease(), payload, summary)
		case errors.Is(embedErr, search.ErrEmbeddingTargetOld):
			if err := worker.repository.SkipAsset(ctx, job.CurrentLease(), payload, "revision_changed"); err != nil {
				if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
					return worker.acknowledgeCancellation(job.CurrentLease(), summary)
				}
				return fmt.Errorf("skip changed final-send embedding target: %w", err)
			}
			summary.Succeeded++
			return nil
		case errors.Is(embedErr, search.ErrRunFenced), errors.Is(embedErr, jobs.ErrCancellationRequested):
			return worker.acknowledgeCancellation(job.CurrentLease(), summary)
		case errors.Is(embedErr, jobs.ErrLeaseLost):
			return worker.acknowledgeCancellation(job.CurrentLease(), summary)
		}
		if errors.Is(embedErr, providers.ErrProviderConfigMismatch) {
			return worker.deferProviderConfigChange(job.CurrentLease(), payload, summary)
		}
		if jobContext.Err() != nil {
			return worker.recordAssetInterruption(job.CurrentLease(), payload, summary)
		}
		return worker.recordAssetFailure(ctx, job.CurrentLease(), payload,
			classifyEmbeddingProviderError(embedErr), summary)
	}
	if err := worker.repository.CompleteAsset(ctx, job.CurrentLease(), payload,
		runtime.ActivationGeneration, input.Space.ProviderConfigDigest, vector); err != nil {
		clearVector(vector)
		return worker.handleAssetCompletionError(ctx, jobContext, job.CurrentLease(), payload, err, summary)
	}
	clearVector(vector)
	summary.Succeeded++
	return nil
}

// handleAssetCompletionError keeps local reuse and provider completion under
// the same terminal, handoff and lease-fencing behavior.
func (worker *EmbeddingWorker) handleAssetCompletionError(ctx, jobContext context.Context, lease jobs.Lease,
	payload search.AssetPayload, err error, summary *EmbeddingSummary,
) error {
	if errors.Is(err, search.ErrProviderConfigChanged) {
		return worker.deferProviderConfigChange(lease, payload, summary)
	}
	if errors.Is(err, search.ErrSourceAuthorityLost) {
		return worker.skipSourceAuthority(jobContext, lease, payload, summary)
	}
	if errors.Is(err, search.ErrEmbeddingTargetOld) {
		if skipErr := worker.repository.SkipAsset(ctx, lease, payload, "revision_changed"); skipErr != nil {
			if errors.Is(skipErr, jobs.ErrCancellationRequested) || errors.Is(skipErr, jobs.ErrLeaseLost) || errors.Is(skipErr, search.ErrRunFenced) {
				return worker.acknowledgeCancellation(lease, summary)
			}
			return fmt.Errorf("skip changed embedding target: %w", skipErr)
		}
		summary.Succeeded++
		return nil
	}
	if errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, search.ErrRunFenced) {
		return worker.acknowledgeCancellation(lease, summary)
	}
	return fmt.Errorf("complete asset embedding: %w", err)
}

// skipSourceAuthority records a neutral terminal outcome. Source revocation is
// neither an embedding failure nor a provider retry: no remote call may follow
// it and the run remains valid with a visible skipped-item count.
func (worker *EmbeddingWorker) skipSourceAuthority(ctx context.Context, lease jobs.Lease,
	payload search.AssetPayload, summary *EmbeddingSummary,
) error {
	if err := worker.repository.SkipAsset(ctx, lease, payload, "source_authority_lost"); err != nil {
		if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
			return worker.acknowledgeCancellation(lease, summary)
		}
		return fmt.Errorf("skip source-revoked embedding target: %w", err)
	}
	summary.Succeeded++
	return nil
}

func (worker *EmbeddingWorker) deferProviderConfigChange(lease jobs.Lease,
	payload search.AssetPayload, summary *EmbeddingSummary,
) error {
	// A generation handoff is not a provider failure. Use a bounded detached
	// cleanup context so process cancellation cannot turn the neutral handoff
	// into lease expiry, which would incorrectly consume failure budget.
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.repository.DeferAsset(cleanupContext, lease, payload)
	if err != nil {
		if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
			return worker.acknowledgeCancellation(lease, summary)
		}
		if errors.Is(err, search.ErrSourceAuthorityLost) {
			return worker.skipSourceAuthority(cleanupContext, lease, payload, summary)
		}
		return fmt.Errorf("defer embedding provider generation handoff: %w", err)
	}
	if job.State != jobs.StateQueued {
		return fmt.Errorf("embedding provider generation handoff returned state %q", job.State)
	}
	summary.Retried++
	return nil
}

func (worker *EmbeddingWorker) processPurge(ctx context.Context, job jobs.Job,
	summary *EmbeddingSummary,
) error {
	var payload search.RunPayload
	if err := decodeEmbeddingPayload(job.Payload, &payload); err != nil {
		return worker.recordGenericFailure(ctx, job.CurrentLease(), jobs.Failure{
			Code: "embedding.invalid_payload", Message: "embedding purge payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	_, _, err := worker.repository.PurgeChunk(jobContext, job.CurrentLease(), payload, worker.options.PurgeSize)
	if err == nil {
		summary.Succeeded++
		return nil
	}
	if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
		return worker.acknowledgeCancellation(job.CurrentLease(), summary)
	}
	if jobContext.Err() != nil {
		return worker.recordRunInterruption(job.CurrentLease(), payload, jobs.Failure{
			Code: "embedding.worker_stopped", Message: "embedding purge was interrupted", Retryable: true,
		}, summary)
	}
	return worker.recordRunFailure(ctx, job.CurrentLease(), payload, jobs.Failure{
		Code: "embedding.purge_failed", Message: "embedding vector purge failed", Retryable: true,
	}, summary)
}

func (worker *EmbeddingWorker) recordAssetInterruption(lease jobs.Lease, payload search.AssetPayload,
	summary *EmbeddingSummary,
) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordAssetFailure(cleanupContext, lease, payload, jobs.Failure{
		Code: "embedding.worker_stopped", Message: "embedding worker stopped before completion", Retryable: true,
	}, summary)
}

func (worker *EmbeddingWorker) recordRunInterruption(lease jobs.Lease, payload search.RunPayload,
	failure jobs.Failure, summary *EmbeddingSummary,
) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordRunFailure(cleanupContext, lease, payload, failure, summary)
}

func (worker *EmbeddingWorker) recordAssetFailure(ctx context.Context, lease jobs.Lease,
	payload search.AssetPayload, failure jobs.Failure, summary *EmbeddingSummary,
) error {
	job, err := worker.repository.FailAsset(ctx, lease, payload, failure)
	if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeCancellation(lease, summary)
	}
	if err != nil {
		return fmt.Errorf("record embedding asset failure: %w", err)
	}
	return countEmbeddingFailure(job, summary)
}

func (worker *EmbeddingWorker) recordRunFailure(ctx context.Context, lease jobs.Lease,
	payload search.RunPayload, failure jobs.Failure, summary *EmbeddingSummary,
) error {
	job, err := worker.repository.FailRun(ctx, lease, payload, failure)
	if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeCancellation(lease, summary)
	}
	if err != nil {
		return fmt.Errorf("record embedding run failure: %w", err)
	}
	return countEmbeddingFailure(job, summary)
}

func (worker *EmbeddingWorker) recordGenericFailure(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure, summary *EmbeddingSummary,
) error {
	job, err := worker.jobs.Fail(ctx, lease, failure)
	if errors.Is(err, jobs.ErrLeaseLost) {
		return worker.acknowledgeCancellation(lease, summary)
	}
	if err != nil {
		return fmt.Errorf("record embedding job failure: %w", err)
	}
	return countEmbeddingFailure(job, summary)
}

func (worker *EmbeddingWorker) acknowledgeCancellation(lease jobs.Lease,
	summary *EmbeddingSummary,
) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.jobs.AcknowledgeCancellation(cleanupContext, lease)
	if errors.Is(err, jobs.ErrLeaseLost) {
		summary.Cancelled++
		return nil
	}
	if err != nil {
		return fmt.Errorf("acknowledge embedding cancellation: %w", err)
	}
	if job.State != jobs.StateCancelled {
		return fmt.Errorf("embedding cancellation returned state %q", job.State)
	}
	summary.Cancelled++
	return nil
}

func countEmbeddingFailure(job jobs.Job, summary *EmbeddingSummary) error {
	switch job.State {
	case jobs.StateQueued:
		summary.Retried++
	case jobs.StateDead:
		summary.Dead++
	case jobs.StateCancelled:
		summary.Cancelled++
	default:
		return fmt.Errorf("embedding failure returned state %q", job.State)
	}
	return nil
}

func classifyEmbeddingProviderError(err error) jobs.Failure {
	failure := jobs.Failure{
		Code: "embedding.provider_unavailable", Message: "embedding provider request failed", Retryable: true,
	}
	var providerError *providers.ProviderError
	if errors.As(err, &providerError) {
		code := strings.TrimPrefix(providerError.Code, "provider.")
		if code != "" && len(code) <= 80 {
			failure.Code = "embedding.provider_" + code
		}
		failure.Retryable = providerError.Retryable
	}
	return failure
}

func decodeEmbeddingPayload(document json.RawMessage, target any) error {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("payload must contain one JSON object")
	}
	return nil
}

func clearBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func clearVector(value []float32) {
	for index := range value {
		value[index] = 0
	}
}

func embeddingInputIntegrityValid(data []byte, expected string) bool {
	decoded, err := hex.DecodeString(expected)
	if err != nil || len(decoded) != sha256.Size {
		return false
	}
	digest := sha256.Sum256(data)
	return subtle.ConstantTimeCompare(digest[:], decoded) == 1
}

func (worker *EmbeddingWorker) deferUnavailableAsset(lease jobs.Lease, payload search.AssetPayload, summary *EmbeddingSummary) error {
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.repository.DeferUnavailableAsset(cleanup, lease, payload)
	if err != nil {
		if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
			return worker.acknowledgeCancellation(lease, summary)
		}
		if errors.Is(err, search.ErrSourceAuthorityLost) {
			return worker.skipSourceAuthority(cleanup, lease, payload, summary)
		}
		return fmt.Errorf("defer unavailable embedding provider: %w", err)
	}
	if job.State != jobs.StateQueued {
		return fmt.Errorf("embedding unavailable deferral returned state %q", job.State)
	}
	summary.Retried++
	return nil
}
