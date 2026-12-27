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
	AuthorizeAssetEgress(context.Context, jobs.Lease, search.AssetPayload, string) error
	PictureLost(context.Context, string) error
	WakeReadyInputs(context.Context, int) (int64, error)
	CompleteAsset(context.Context, jobs.Lease, search.AssetPayload, search.EmbeddingInput, []float32) error
	TryReuseAsset(context.Context, jobs.Lease, search.AssetPayload) (bool, error)
	DeferAsset(context.Context, jobs.Lease, search.AssetPayload) (jobs.Job, error)
	DeferUnavailableAsset(context.Context, jobs.Lease, search.AssetPayload) (jobs.Job, error)
	SkipAsset(context.Context, jobs.Lease, search.AssetPayload, string) error
	FailAsset(context.Context, jobs.Lease, search.AssetPayload, jobs.Failure) (jobs.Job, error)
	FailRun(context.Context, jobs.Lease, search.RunPayload, jobs.Failure) (jobs.Job, error)
	PurgeChunk(context.Context, jobs.Lease, search.RunPayload, int) (bool, int64, error)
}

// EmbeddingProvider turns a photo into a vector of the given space. It refuses
// when the provider of the space has changed since the space was read.
type EmbeddingProvider interface {
	EmbedImage(context.Context, search.Space, string, []byte) ([]float32, error)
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
	provider   EmbeddingProvider
	stores     map[string]storage.ObjectStore
	options    EmbeddingOptions
	nextWake   time.Time
}

func NewEmbedding(repository embeddingWorkRepository, jobRepository embeddingJobRepository,
	provider EmbeddingProvider, stores []storage.ObjectStore, options EmbeddingOptions,
) (*EmbeddingWorker, error) {
	if repository == nil || jobRepository == nil || provider == nil {
		return nil, fmt.Errorf("embedding worker requires repository, jobs, and provider dependencies")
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
		repository: repository, jobs: jobRepository, provider: provider,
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
	// With 120,000 photos that wait for a preview, this takes a second. It then
	// happens less often, so that it never takes more than a tenth of the time.
	if started := time.Now(); !started.Before(worker.nextWake) {
		if _, err := worker.repository.WakeReadyInputs(ctx, min(maximumJobs, 1000)); err != nil {
			return summary, fmt.Errorf("reconcile ready embedding inputs: %w", err)
		}
		worker.nextWake = started.Add(10 * time.Since(started))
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
	reused, err := worker.repository.TryReuseAsset(jobContext, job.CurrentLease(), payload)
	if err == nil && !reused {
		err = worker.embedAsset(ctx, jobContext, job.CurrentLease(), payload)
	}
	if err != nil {
		return worker.endAsset(ctx, jobContext, job.CurrentLease(), payload, err, summary)
	}
	if reused {
		summary.Reused++
	}
	summary.Succeeded++
	return nil
}

// embeddingFailure is an error with the code that the job keeps.
type embeddingFailure struct{ jobs.Failure }

func (failure *embeddingFailure) Error() string { return failure.Code }

// embedAsset sends the picture of a photo to the provider and publishes the
// vector.
func (worker *EmbeddingWorker) embedAsset(ctx, jobContext context.Context, lease jobs.Lease, payload search.AssetPayload) error {
	input, data, err := worker.loadPicture(jobContext, lease, payload)
	if err != nil {
		return err
	}
	defer clearBytes(data)
	authorize := func(ctx context.Context) error {
		return worker.repository.AuthorizeAssetEgress(ctx, lease, payload, input.Space.ProviderConfigDigest)
	}
	if err := authorize(jobContext); err != nil {
		return err
	}
	vector, err := worker.provider.EmbedImage(providers.WithEmbeddingEgressAuthorization(jobContext, authorize),
		input.Space, "image/jpeg", data)
	if err != nil {
		return err
	}
	defer clearVector(vector)
	// The provider has done its work, so its result is kept even if the time for
	// the job is over by now.
	return worker.repository.CompleteAsset(ctx, lease, payload, input, vector)
}

// loadPicture reads the preview of a photo. A preview whose file is gone is made
// again, and the photo waits for it like for any other.
func (worker *EmbeddingWorker) loadPicture(ctx context.Context, lease jobs.Lease, payload search.AssetPayload) (search.EmbeddingInput, []byte, error) {
	for {
		input, err := worker.repository.BeginAsset(ctx, lease, payload)
		if err != nil {
			return search.EmbeddingInput{}, nil, err
		}
		data, err := worker.readPicture(ctx, input)
		if !errors.Is(err, storage.ErrObjectNotFound) {
			return input, data, err
		}
		if err := worker.repository.PictureLost(ctx, input.Picture.ID); err != nil {
			return search.EmbeddingInput{}, nil, err
		}
	}
}

func (worker *EmbeddingWorker) readPicture(ctx context.Context, input search.EmbeddingInput) ([]byte, error) {
	picture := input.Picture
	if picture.Bytes < 1 || picture.Bytes > worker.options.MaximumBytes {
		return nil, &embeddingFailure{jobs.Failure{Code: "embedding.input_size", Message: "embedding input exceeds worker size bounds"}}
	}
	store, exists := worker.stores[picture.BackendKey]
	if !exists {
		return nil, &embeddingFailure{jobs.Failure{Code: "embedding.store_unavailable", Message: "embedding input store is not configured", Retryable: true}}
	}
	object, err := store.Open(ctx, picture.ObjectKey, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return nil, err
	}
	var data []byte
	if err == nil {
		data, err = io.ReadAll(io.LimitReader(object.Reader, picture.Bytes+1))
		err = errors.Join(err, object.Reader.Close())
	}
	switch {
	case err != nil || int64(len(data)) != picture.Bytes:
		clearBytes(data)
		return nil, &embeddingFailure{jobs.Failure{Code: "embedding.object_read", Message: "embedding input could not be read completely", Retryable: true}}
	case !embeddingInputIntegrityValid(data, picture.SHA256):
		clearBytes(data)
		return nil, &embeddingFailure{jobs.Failure{Code: "embedding.object_integrity", Message: "embedding input object failed its integrity check"}}
	}
	return data, nil
}

// endAsset records why a photo got no vector. Only a real failure uses up an
// attempt: a photo that waits, was withdrawn or replaced, or belongs to a changed
// provider does not.
func (worker *EmbeddingWorker) endAsset(ctx, jobContext context.Context, lease jobs.Lease,
	payload search.AssetPayload, cause error, summary *EmbeddingSummary,
) error {
	var failure *embeddingFailure
	var providerError *providers.ProviderError
	switch {
	case errors.Is(cause, search.ErrPictureMissing):
		summary.Waiting++
		return nil
	case errors.Is(cause, search.ErrRunFenced), errors.Is(cause, jobs.ErrCancellationRequested), errors.Is(cause, jobs.ErrLeaseLost):
		return worker.acknowledgeCancellation(lease, summary)
	case errors.Is(cause, search.ErrEmbeddingTargetOld):
		return worker.skipAsset(ctx, lease, payload, "revision_changed", summary)
	case errors.Is(cause, search.ErrSourceAuthorityLost):
		return worker.skipAsset(ctx, lease, payload, "source_authority_lost", summary)
	case errors.Is(cause, search.ErrProviderConfigChanged), errors.Is(cause, providers.ErrProviderConfigMismatch), errors.Is(cause, providers.ErrProviderNotConfigured):
		return worker.deferProviderConfigChange(lease, payload, summary)
	case jobContext.Err() != nil:
		return worker.recordAssetInterruption(lease, payload, summary)
	case errors.Is(cause, search.ErrEmbeddingUnavailable):
		return worker.deferUnavailableAsset(lease, payload, summary)
	case errors.Is(cause, search.ErrEmbeddingRetired):
		failure = &embeddingFailure{jobs.Failure{Code: "embedding.space_retired", Message: "embedding provider or space is no longer configured"}}
	case errors.Is(cause, search.ErrPictureFailed):
		failure = &embeddingFailure{jobs.Failure{Code: search.PictureFailedCode, Message: "the preview of the photo could not be made"}}
	case errors.As(cause, &failure):
	case errors.As(cause, &providerError):
		failure = &embeddingFailure{classifyEmbeddingProviderError(cause)}
	default:
		failure = &embeddingFailure{jobs.Failure{Code: "embedding.target_unavailable", Message: "the photo could not be worked on", Retryable: true}}
	}
	return worker.recordAssetFailure(ctx, lease, payload, failure.Failure, summary)
}

// skipAsset leaves a photo out of the run. That is neither a failure nor a reason
// to try again.
func (worker *EmbeddingWorker) skipAsset(ctx context.Context, lease jobs.Lease,
	payload search.AssetPayload, reason string, summary *EmbeddingSummary,
) error {
	if err := worker.repository.SkipAsset(ctx, lease, payload, reason); err != nil {
		if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
			return worker.acknowledgeCancellation(lease, summary)
		}
		return fmt.Errorf("skip photo of an embedding run: %w", err)
	}
	summary.Succeeded++
	return nil
}

func (worker *EmbeddingWorker) deferProviderConfigChange(lease jobs.Lease,
	payload search.AssetPayload, summary *EmbeddingSummary,
) error {
	// A changed provider is not a failure. Use a bounded detached cleanup
	// context so process cancellation cannot turn the neutral handoff into lease
	// expiry, which would incorrectly consume failure budget.
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.repository.DeferAsset(cleanupContext, lease, payload)
	if err != nil {
		if errors.Is(err, search.ErrRunFenced) || errors.Is(err, jobs.ErrCancellationRequested) || errors.Is(err, jobs.ErrLeaseLost) {
			return worker.acknowledgeCancellation(lease, summary)
		}
		if errors.Is(err, search.ErrSourceAuthorityLost) {
			return worker.skipAsset(cleanupContext, lease, payload, "source_authority_lost", summary)
		}
		return fmt.Errorf("defer embedding work of a changed provider: %w", err)
	}
	if job.State != jobs.StateQueued {
		return fmt.Errorf("embedding work of a changed provider returned state %q", job.State)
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
			return worker.skipAsset(cleanup, lease, payload, "source_authority_lost", summary)
		}
		return fmt.Errorf("defer unavailable embedding provider: %w", err)
	}
	if job.State != jobs.StateQueued {
		return fmt.Errorf("embedding unavailable deferral returned state %q", job.State)
	}
	summary.Retried++
	return nil
}
