package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestEmbeddingInputIntegrityValidation(t *testing.T) {
	t.Parallel()
	data := []byte("the bytes of a preview")
	digest := sha256.Sum256(data)
	encoded := hex.EncodeToString(digest[:])
	if !embeddingInputIntegrityValid(data, encoded) {
		t.Fatal("valid embedding input digest was rejected")
	}
	for _, invalid := range []string{"", "not-a-digest", strings.Repeat("0", 64)} {
		if embeddingInputIntegrityValid(data, invalid) {
			t.Fatalf("invalid embedding input digest %q was accepted", invalid)
		}
	}
}

func TestEmbeddingProviderErrorClassificationPreservesRetryability(t *testing.T) {
	t.Parallel()
	failure := classifyEmbeddingProviderError(&providers.ProviderError{
		Code: "provider.space_mismatch", Retryable: false, Err: providers.ErrSpaceMismatch,
	})
	if failure.Code != "embedding.provider_space_mismatch" || failure.Retryable {
		t.Fatalf("classified failure = %+v", failure)
	}
}

func TestDecodeEmbeddingPayloadIsStrict(t *testing.T) {
	t.Parallel()
	var payload map[string]string
	if err := decodeEmbeddingPayload(json.RawMessage(`{"run_id":"one"}`), &payload); err != nil || payload["run_id"] != "one" {
		t.Fatalf("decodeEmbeddingPayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{"run_id":"one"}{"run_id":"two"}`,
		`[]`,
	} {
		if err := decodeEmbeddingPayload(json.RawMessage(document), &payload); err == nil {
			t.Fatalf("decodeEmbeddingPayload(%s) error = nil", document)
		}
	}
}

func TestEmbeddingCompletionConfigMismatchIsNeutrallyDeferred(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatalf("processAsset() error = %v", err)
	}
	if provider.calls != 1 || repository.completedDigest != repository.input.Space.ProviderConfigDigest {
		t.Fatalf("handoff = provider calls %d, completion digest %q", provider.calls, repository.completedDigest)
	}
	if repository.deferred != 1 || repository.failure.Code != "" ||
		summary.Retried != 1 || summary.Dead != 0 || summary.Succeeded != 0 {
		t.Fatalf("neutral mismatch = deferred %d failure %+v summary %+v",
			repository.deferred, repository.failure, summary)
	}
}

func TestEmbeddingWorkOfAChangedProviderIsPutOff(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*configMismatchEmbeddingRepository, *countingEmbeddingProvider){
		"before the photo is sent": func(repository *configMismatchEmbeddingRepository, _ *countingEmbeddingProvider) {
			repository.egressErr = search.ErrProviderConfigChanged
		},
		"while the request is prepared": func(_ *configMismatchEmbeddingRepository, provider *countingEmbeddingProvider) {
			provider.err = fmt.Errorf("final HTTP authorization: %w", search.ErrProviderConfigChanged)
		},
		"another key or address": func(_ *configMismatchEmbeddingRepository, provider *countingEmbeddingProvider) {
			provider.err = &providers.ProviderError{Code: "provider.config_mismatch", Err: providers.ErrProviderConfigMismatch}
		},
		"no key or removed": func(_ *configMismatchEmbeddingRepository, provider *countingEmbeddingProvider) {
			provider.err = &providers.ProviderError{Code: "provider.not_configured", Err: providers.ErrProviderNotConfigured}
		},
		"settings that cannot be read": func(_ *configMismatchEmbeddingRepository, provider *countingEmbeddingProvider) {
			provider.err = fmt.Errorf("%w: connection lost", search.ErrEmbeddingUnavailable)
		},
	} {
		t.Run(name, func(t *testing.T) {
			worker, repository, provider, job := configMismatchWorkerFixture(t)
			prepare(repository, provider)
			var summary EmbeddingSummary
			if err := worker.processAsset(context.Background(), job, &summary); err != nil {
				t.Fatal(err)
			}
			if repository.deferred != 1 || repository.failure.Code != "" || repository.completedDigest != "" ||
				summary.Retried != 1 || summary.Dead != 0 {
				t.Fatalf("deferred %d failure %+v completed %q summary %+v",
					repository.deferred, repository.failure, repository.completedDigest, summary)
			}
			if repository.egressErr != nil && provider.calls != 0 {
				t.Fatal("the photo went to the changed provider")
			}
			if repository.egressDigest != repository.input.Space.ProviderConfigDigest {
				t.Fatalf("the destination that was checked = %q", repository.egressDigest)
			}
		})
	}
}

func TestEmbeddingConfigDeferralHonorsCancellationFence(t *testing.T) {
	t.Parallel()
	for _, deferErr := range []error{jobs.ErrCancellationRequested, search.ErrRunFenced} {
		worker, repository, provider, job := configMismatchWorkerFixture(t)
		provider.err = &providers.ProviderError{
			Code: "provider.config_mismatch", Retryable: false, Err: providers.ErrProviderConfigMismatch,
		}
		repository.deferErr = deferErr
		jobRepository := &acknowledgingEmbeddingJobs{}
		worker.jobs = jobRepository
		var summary EmbeddingSummary
		if err := worker.processAsset(context.Background(), job, &summary); err != nil {
			t.Fatalf("processAsset(%v) error = %v", deferErr, err)
		}
		if repository.deferred != 1 || repository.failure.Code != "" ||
			jobRepository.acknowledged != 1 || summary.Cancelled != 1 || summary.Retried != 0 {
			t.Fatalf("defer fence %v = deferred %d failure %+v acknowledged %d summary %+v",
				deferErr, repository.deferred, repository.failure, jobRepository.acknowledged, summary)
		}
	}
}

func configMismatchWorkerFixture(t *testing.T) (*EmbeddingWorker,
	*configMismatchEmbeddingRepository, *countingEmbeddingProvider, jobs.Job,
) {
	t.Helper()
	ctx := context.Background()
	data := []byte("a preview")
	digest := sha256.Sum256(data)
	store, err := storage.NewLocalStore("previews.test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	staged, err := store.Stage(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	objectKey, err := storage.OriginalObjectKey("00000000-0000-4000-8000-000000000001", staged.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(ctx, staged, objectKey); err != nil {
		t.Fatal(err)
	}
	providerDigest := strings.Repeat("a", 64)
	repository := &configMismatchEmbeddingRepository{input: search.EmbeddingInput{
		Picture: previews.File{
			ID: "00000000-0000-4000-8000-000000000014", BackendKey: store.BackendKey(), ObjectKey: objectKey,
			Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]),
		},
		Space: search.Space{Dimension: 128, ProviderConfigDigest: providerDigest},
	}}
	provider := &countingEmbeddingProvider{}
	worker := &EmbeddingWorker{
		repository: repository, provider: provider,
		stores:  map[string]storage.ObjectStore{store.BackendKey(): store},
		options: EmbeddingOptions{JobTimeout: time.Second, MaximumBytes: 1 << 20},
	}
	payload := search.AssetPayload{
		RunID:           "00000000-0000-4000-8000-000000000010",
		GenerationToken: "00000000-0000-4000-8000-000000000011",
		AssetID:         "00000000-0000-4000-8000-000000000012",
		RevisionID:      "00000000-0000-4000-8000-000000000013",
	}
	payloadDocument, _ := json.Marshal(payload)
	job := jobs.Job{
		ID: "00000000-0000-4000-8000-000000000020", Kind: search.JobKindEmbedAsset,
		Payload: payloadDocument, State: jobs.StateRunning,
		LeaseOwner: "worker", LeaseToken: "00000000-0000-4000-8000-000000000021",
	}
	return worker, repository, provider, job
}

func TestEmbeddingRevocationFenceSkipsProviderAndAcknowledgesCancellation(t *testing.T) {
	t.Parallel()
	repository := &configMismatchEmbeddingRepository{beginErr: search.ErrRunFenced}
	provider := &countingEmbeddingProvider{}
	jobRepository := &acknowledgingEmbeddingJobs{}
	worker := &EmbeddingWorker{
		repository: repository, jobs: jobRepository, provider: provider,
		options: EmbeddingOptions{JobTimeout: time.Second, MaximumBytes: 1 << 20},
	}
	payload := search.AssetPayload{
		RunID:           "00000000-0000-4000-8000-000000000030",
		GenerationToken: "00000000-0000-4000-8000-000000000031",
		AssetID:         "00000000-0000-4000-8000-000000000032",
		RevisionID:      "00000000-0000-4000-8000-000000000033",
	}
	document, _ := json.Marshal(payload)
	job := jobs.Job{
		ID: "00000000-0000-4000-8000-000000000034", Kind: search.JobKindEmbedAsset,
		Payload: document, State: jobs.StateRunning, LeaseOwner: "worker",
		LeaseToken: "00000000-0000-4000-8000-000000000035",
	}
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatalf("processAsset(revoked) error = %v", err)
	}
	if provider.calls != 0 || repository.completedDigest != "" ||
		jobRepository.acknowledged != 1 || summary.Cancelled != 1 {
		t.Fatalf("revoked handoff = provider %d digest %q acknowledged %d summary %+v",
			provider.calls, repository.completedDigest, jobRepository.acknowledged, summary)
	}
}

func TestEmbeddingSourceAuthorityLossBeforeProviderIsNeutralSkip(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.egressErr = search.ErrSourceAuthorityLost
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatalf("processAsset() error = %v", err)
	}
	if provider.calls != 0 || repository.egressCalls != 1 || repository.completedDigest != "" {
		t.Fatalf("pre-egress source fence = provider %d egress %d completion %q",
			provider.calls, repository.egressCalls, repository.completedDigest)
	}
	if repository.skipped != 1 || repository.skipReason != "source_authority_lost" ||
		repository.failure.Code != "" || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 {
		t.Fatalf("pre-egress source skip = skipped %d reason %q failure %+v summary %+v",
			repository.skipped, repository.skipReason, repository.failure, summary)
	}
}

func TestEmbeddingSourceAuthorityLossAfterProviderDiscardsVectorAndSkips(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.completeErr = search.ErrSourceAuthorityLost
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatalf("processAsset() error = %v", err)
	}
	if provider.calls != 1 || repository.egressCalls != 1 || repository.completedDigest == "" {
		t.Fatalf("completion source fence = provider %d egress %d completion %q",
			provider.calls, repository.egressCalls, repository.completedDigest)
	}
	if len(provider.lastVector) != 128 || provider.lastVector[0] != 0 ||
		len(provider.lastData) == 0 || provider.lastData[0] != 0 {
		t.Fatalf("completion source fence retained bytes/vector = bytes %q vector %v",
			provider.lastData, provider.lastVector)
	}
	if repository.skipped != 1 || repository.skipReason != "source_authority_lost" ||
		repository.failure.Code != "" || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 {
		t.Fatalf("completion source skip = skipped %d reason %q failure %+v summary %+v",
			repository.skipped, repository.skipReason, repository.failure, summary)
	}
}

func TestEmbeddingSourceAuthorityLossAtBeginIsNeutralSkip(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.beginErr = search.ErrSourceAuthorityLost
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatalf("processAsset() error = %v", err)
	}
	if provider.calls != 0 || repository.egressCalls != 0 || repository.completedDigest != "" {
		t.Fatalf("begin source fence = provider %d egress %d completion %q",
			provider.calls, repository.egressCalls, repository.completedDigest)
	}
	if repository.skipped != 1 || repository.skipReason != "source_authority_lost" ||
		repository.failure.Code != "" || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 {
		t.Fatalf("begin source skip = skipped %d reason %q failure %+v summary %+v",
			repository.skipped, repository.skipReason, repository.failure, summary)
	}
}

type configMismatchEmbeddingRepository struct {
	expansion       *search.ExpansionResult
	expansionErr    error
	input           search.EmbeddingInput
	beginErr        error
	beginCalls      int
	lost            []string
	egressErr       error
	egressCalls     int
	egressDigest    string
	reused          bool
	reuseErr        error
	reuseCalls      int
	completedDigest string
	completeErr     error
	completeOK      bool
	deferred        int
	deferErr        error
	skipped         int
	skipReason      string
	skipErr         error
	failure         jobs.Failure
}

func (repository *configMismatchEmbeddingRepository) ExpandRun(context.Context, jobs.Lease,
	search.RunPayload, int,
) (search.ExpansionResult, error) {
	if repository.expansionErr != nil {
		return search.ExpansionResult{}, repository.expansionErr
	}
	if repository.expansion != nil {
		return *repository.expansion, nil
	}
	return search.ExpansionResult{}, errors.New("unexpected ExpandRun call")
}

func (repository *configMismatchEmbeddingRepository) BeginAsset(context.Context, jobs.Lease,
	search.AssetPayload,
) (search.EmbeddingInput, error) {
	repository.beginCalls++
	return repository.input, repository.beginErr
}

func (repository *configMismatchEmbeddingRepository) TryReuseAsset(_ context.Context, _ jobs.Lease,
	_ search.AssetPayload,
) (bool, error) {
	repository.reuseCalls++
	return repository.reused, repository.reuseErr
}

func (repository *configMismatchEmbeddingRepository) AuthorizeAssetEgress(_ context.Context, _ jobs.Lease,
	_ search.AssetPayload, digest string,
) error {
	repository.egressCalls++
	repository.egressDigest = digest
	return repository.egressErr
}

func (repository *configMismatchEmbeddingRepository) PictureLost(_ context.Context, previewID string) error {
	repository.lost = append(repository.lost, previewID)
	repository.beginErr = search.ErrPictureMissing
	return nil
}

func (repository *configMismatchEmbeddingRepository) WakeReadyInputs(context.Context, int) (int64, error) {
	return 0, nil
}

func (repository *configMismatchEmbeddingRepository) CompleteAsset(_ context.Context, _ jobs.Lease,
	_ search.AssetPayload, input search.EmbeddingInput, _ []float32,
) error {
	repository.completedDigest = input.Space.ProviderConfigDigest
	if repository.completeErr != nil {
		return repository.completeErr
	}
	if repository.completeOK {
		return nil
	}
	return search.ErrProviderConfigChanged
}

func (repository *configMismatchEmbeddingRepository) DeferAsset(context.Context, jobs.Lease,
	search.AssetPayload,
) (jobs.Job, error) {
	repository.deferred++
	if repository.deferErr != nil {
		return jobs.Job{}, repository.deferErr
	}
	return jobs.Job{State: jobs.StateQueued}, nil
}

func (repository *configMismatchEmbeddingRepository) SkipAsset(_ context.Context, _ jobs.Lease,
	_ search.AssetPayload, reason string,
) error {
	repository.skipped++
	repository.skipReason = reason
	return repository.skipErr
}

func (repository *configMismatchEmbeddingRepository) FailAsset(_ context.Context, _ jobs.Lease,
	_ search.AssetPayload, failure jobs.Failure,
) (jobs.Job, error) {
	repository.failure = failure
	return jobs.Job{State: jobs.StateDead}, nil
}

func (repository *configMismatchEmbeddingRepository) FailRun(context.Context, jobs.Lease,
	search.RunPayload, jobs.Failure,
) (jobs.Job, error) {
	return jobs.Job{}, errors.New("unexpected FailRun call")
}

func (repository *configMismatchEmbeddingRepository) PurgeChunk(context.Context, jobs.Lease,
	search.RunPayload, int,
) (bool, int64, error) {
	return false, 0, errors.New("unexpected PurgeChunk call")
}

type countingEmbeddingProvider struct {
	calls      int
	err        error
	lastData   []byte
	lastVector []float32
}

func (provider *countingEmbeddingProvider) EmbedImage(_ context.Context, _ search.Space, _ string,
	data []byte,
) ([]float32, error) {
	provider.calls++
	provider.lastData = data
	if provider.err != nil {
		return nil, provider.err
	}
	vector := make([]float32, 128)
	vector[0] = 1
	provider.lastVector = vector
	return vector, nil
}

type acknowledgingEmbeddingJobs struct{ acknowledged int }

func (*acknowledgingEmbeddingJobs) Claim(context.Context, string, string) (jobs.Job, bool, error) {
	return jobs.Job{}, false, errors.New("unexpected Claim call")
}

func (*acknowledgingEmbeddingJobs) Fail(context.Context, jobs.Lease,
	jobs.Failure,
) (jobs.Job, error) {
	return jobs.Job{}, errors.New("unexpected Fail call")
}

func (repository *acknowledgingEmbeddingJobs) AcknowledgeCancellation(context.Context,
	jobs.Lease,
) (jobs.Job, error) {
	repository.acknowledged++
	return jobs.Job{State: jobs.StateCancelled}, nil
}

func TestEmbeddingFinalSendAuthorityDenialIsNeutral(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		denial error
		reason string
	}{
		{"source", search.ErrSourceAuthorityLost, "source_authority_lost"},
		{"revision", search.ErrEmbeddingTargetOld, "revision_changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker, repository, provider, job := configMismatchWorkerFixture(t)
			// A provider returns the final HTTP authorization failure unchanged. The
			// adapter tests separately prove no HTTP send follows this callback error.
			provider.err = fmt.Errorf("final HTTP authorization: %w", test.denial)
			var summary EmbeddingSummary
			if err := worker.processAsset(context.Background(), job, &summary); err != nil {
				t.Fatal(err)
			}
			if repository.egressCalls != 1 || provider.calls != 1 || repository.completedDigest != "" || repository.deferred != 0 || repository.failure.Code != "" {
				t.Fatalf("final-send refusal retried/published: egress=%d provider=%d completed=%q deferred=%d failure=%+v", repository.egressCalls, provider.calls, repository.completedDigest, repository.deferred, repository.failure)
			}
			if repository.skipped != 1 || repository.skipReason != test.reason || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 {
				t.Fatalf("neutral final-send skip: reason=%q summary=%+v", repository.skipReason, summary)
			}
			for _, value := range provider.lastData {
				if value != 0 {
					t.Fatal("denied image bytes retained")
				}
			}
		})
	}
}

func TestAKnownVectorNeedsNeitherPreviewNorProvider(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.reused = true
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if repository.reuseCalls != 1 || repository.beginCalls != 0 || provider.calls != 0 || repository.egressCalls != 0 || repository.completedDigest != "" || summary.Succeeded != 1 || summary.Reused != 1 {
		t.Fatalf("reuse: repository=%+v provider=%d summary=%+v", repository, provider.calls, summary)
	}
}

func TestAnUnknownVectorCallsTheProviderOnce(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.completeOK = true
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if repository.reuseCalls != 1 || provider.calls != 1 || repository.egressCalls != 1 || summary.Reused != 0 || summary.Succeeded != 1 {
		t.Fatalf("miss: reuse=%d provider=%d egress=%d summary=%+v", repository.reuseCalls, provider.calls, repository.egressCalls, summary)
	}
}

func TestADamagedPreviewIsNotSent(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*previews.File){
		func(picture *previews.File) { picture.SHA256 = strings.Repeat("0", 64) },
		func(picture *previews.File) { picture.Bytes++ },
	} {
		worker, repository, provider, job := configMismatchWorkerFixture(t)
		change(&repository.input.Picture)
		var summary EmbeddingSummary
		if err := worker.processAsset(context.Background(), job, &summary); err != nil {
			t.Fatal(err)
		}
		if provider.calls != 0 || repository.egressCalls != 0 || repository.failure.Code == "" {
			t.Fatalf("damaged preview: provider=%d failure=%+v summary=%+v", provider.calls, repository.failure, summary)
		}
	}
}

func TestAPhotoWaitsForItsPreview(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*configMismatchEmbeddingRepository){
		"that is not there yet": func(repository *configMismatchEmbeddingRepository) { repository.beginErr = search.ErrPictureMissing },
		"whose file is gone": func(repository *configMismatchEmbeddingRepository) {
			repository.input.Picture.ObjectKey = "previews/00/gone.jpg"
		},
	} {
		t.Run(name, func(t *testing.T) {
			worker, repository, provider, job := configMismatchWorkerFixture(t)
			prepare(repository)
			wantLost := repository.beginErr == nil
			var summary EmbeddingSummary
			if err := worker.processAsset(context.Background(), job, &summary); err != nil {
				t.Fatal(err)
			}
			if summary != (EmbeddingSummary{Waiting: 1}) || provider.calls != 0 || repository.failure.Code != "" ||
				wantLost != slices.Equal(repository.lost, []string{repository.input.Picture.ID}) {
				t.Fatalf("summary=%+v provider=%d failure=%+v lost=%v", summary, provider.calls, repository.failure, repository.lost)
			}
		})
	}
}

func TestEmbeddingReuseFailureNeverFallsThroughToProvider(t *testing.T) {
	t.Parallel()
	for _, reuseErr := range []error{search.ErrProviderConfigChanged, search.ErrSourceAuthorityLost,
		search.ErrEmbeddingTargetOld, search.ErrRunFenced, jobs.ErrCancellationRequested, jobs.ErrLeaseLost, errors.New("reuse unavailable")} {
		worker, repository, provider, job := configMismatchWorkerFixture(t)
		repository.reuseErr = reuseErr
		jobRepository := &acknowledgingEmbeddingJobs{}
		worker.jobs = jobRepository
		var summary EmbeddingSummary
		err := worker.processAsset(context.Background(), job, &summary)
		if repository.reuseCalls != 1 || provider.calls != 0 || repository.egressCalls != 0 || summary.Reused != 0 {
			t.Fatalf("reuse failure %v: reuse=%d provider=%d egress=%d summary=%+v", reuseErr, repository.reuseCalls, provider.calls, repository.egressCalls, summary)
		}
		switch reuseErr {
		case search.ErrProviderConfigChanged:
			if err != nil || repository.deferred != 1 || summary.Retried != 1 {
				t.Fatalf("provider drift: %v %+v", err, summary)
			}
		case search.ErrSourceAuthorityLost, search.ErrEmbeddingTargetOld:
			if err != nil || repository.skipped != 1 || summary.Succeeded != 1 {
				t.Fatalf("stale target: %v %+v", err, summary)
			}
		case search.ErrRunFenced, jobs.ErrCancellationRequested, jobs.ErrLeaseLost:
			if err != nil || summary.Cancelled != 1 || jobRepository.acknowledged != 1 {
				t.Fatalf("fence: %v %+v", err, summary)
			}
		default:
			if err != nil || !repository.failure.Retryable || repository.failure.Code != "embedding.target_unavailable" {
				t.Fatalf("reuse failure = %v %+v", err, repository.failure)
			}
		}
	}
}

func (repository *configMismatchEmbeddingRepository) DeferUnavailableAsset(ctx context.Context, lease jobs.Lease, payload search.AssetPayload) (jobs.Job, error) {
	return repository.DeferAsset(ctx, lease, payload)
}

func TestEmbeddingUnavailableHealthDefersWithoutProvider(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.beginErr = search.ErrEmbeddingUnavailable
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if repository.deferred != 1 || repository.failure.Code != "" || provider.calls != 0 || summary.Retried != 1 || summary.Dead != 0 {
		t.Fatalf("unavailable: deferred=%d failure=%+v provider=%d summary=%+v", repository.deferred, repository.failure, provider.calls, summary)
	}
}

type maintenanceEmbeddingRepository struct {
	*configMismatchEmbeddingRepository
	reconcileCalls, reconcileLimit int
	reconcileErr                   error
}

func (repository *maintenanceEmbeddingRepository) ReconcileCPUMaintenance(_ context.Context, limit int) (int, error) {
	repository.reconcileCalls++
	repository.reconcileLimit = limit
	return 0, repository.reconcileErr
}
func TestEmbeddingRunOnceReconcilesOptionalMaintenanceBoundedly(t *testing.T) {
	t.Parallel()
	worker, base, _, _ := configMismatchWorkerFixture(t)
	repository := &maintenanceEmbeddingRepository{configMismatchEmbeddingRepository: base, reconcileErr: errors.New("maintenance stopped")}
	worker.repository = repository
	if _, err := worker.RunOnce(context.Background(), 500); !errors.Is(err, repository.reconcileErr) {
		t.Fatalf("reconcile error=%v", err)
	}
	if repository.reconcileCalls != 1 || repository.reconcileLimit != 100 {
		t.Fatalf("reconcile calls=%d limit=%d", repository.reconcileCalls, repository.reconcileLimit)
	}
}

func TestEmbeddingDeferralAfterSourceLossSkipsNeutrally(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.beginErr = search.ErrEmbeddingUnavailable
	repository.deferErr = search.ErrSourceAuthorityLost
	var summary EmbeddingSummary
	if err := worker.processAsset(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if repository.beginCalls != 1 || repository.deferred != 1 || repository.skipped != 1 || repository.skipReason != "source_authority_lost" || provider.calls != 0 || repository.failure.Code != "" || summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 {
		t.Fatalf("withdrawal: repository=%+v provider=%d summary=%+v", repository, provider.calls, summary)
	}
}

func TestEmbeddingBuildSummaryCountsRootReuseWithoutInputOrProvider(t *testing.T) {
	t.Parallel()
	worker, repository, provider, job := configMismatchWorkerFixture(t)
	repository.expansion = &search.ExpansionResult{ReusedItems: 2, EnumerationComplete: true}
	payload, _ := json.Marshal(search.RunPayload{RunID: "run", GenerationToken: "token"})
	job.Kind = search.JobKindBuildRun
	job.Payload = payload
	var summary EmbeddingSummary
	if err := worker.processBuild(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Reused != 2 || summary.Succeeded != 1 || repository.beginCalls != 0 || repository.egressCalls != 0 || provider.calls != 0 {
		t.Fatalf("root reuse summary=%+v begin=%d egress=%d provider=%d", summary, repository.beginCalls, repository.egressCalls, provider.calls)
	}
}

type staleEmbeddingJobs struct {
	job      jobs.Job
	claimed  bool
	ackErr   error
	failures int
}

func (repository *staleEmbeddingJobs) Claim(context.Context, string, string) (jobs.Job, bool, error) {
	if repository.claimed {
		return jobs.Job{}, false, nil
	}
	repository.claimed = true
	return repository.job, true, nil
}
func (repository *staleEmbeddingJobs) Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error) {
	repository.failures++
	return jobs.Job{}, errors.New("unexpected stale attempt failure")
}
func (repository *staleEmbeddingJobs) AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error) {
	return jobs.Job{}, repository.ackErr
}
func TestEmbeddingStaleBuildLeaseDoesNotStopRunOnceOrSpendFailureBudget(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"missing header", "expired build lease"} {
		t.Run(stage, func(t *testing.T) {
			worker, repository, provider, job := configMismatchWorkerFixture(t)
			repository.expansionErr = search.ErrRunFenced
			if stage == "expired build lease" {
				repository.expansionErr = jobs.ErrLeaseLost
			}
			job.Kind = search.JobKindBuildRun
			job.Payload = json.RawMessage(`{"run_id":"old","generation_token":"old"}`)
			queue := &staleEmbeddingJobs{job: job, ackErr: jobs.ErrLeaseLost}
			worker.jobs = queue
			summary, err := worker.RunOnce(context.Background(), 1)
			if err != nil || summary.Cancelled != 1 || summary.Claimed != 1 || summary.Succeeded != 0 || queue.failures != 0 || provider.calls != 0 {
				t.Fatalf("stale build summary=%+v failures=%d provider=%d err=%v", summary, queue.failures, provider.calls, err)
			}
		})
	}
}
func TestEmbeddingCancellationDatabaseErrorStillPropagates(t *testing.T) {
	t.Parallel()
	worker, _, _, job := configMismatchWorkerFixture(t)
	sentinel := errors.New("database unavailable")
	worker.jobs = &staleEmbeddingJobs{ackErr: sentinel}
	var summary EmbeddingSummary
	if err := worker.acknowledgeCancellation(job.CurrentLease(), &summary); !errors.Is(err, sentinel) || summary.Cancelled != 0 {
		t.Fatalf("ack error=%v summary=%+v", err, summary)
	}
}

func TestEmbeddingMixedRootReuseAndOneNewAssetCallsProviderOnce(t *testing.T) {
	t.Parallel()
	worker, repository, provider, asset := configMismatchWorkerFixture(t)
	repository.expansion = &search.ExpansionResult{ReusedItems: 2, CreatedItems: 1, EnumerationComplete: true}
	root := asset
	root.Kind = search.JobKindBuildRun
	root.Payload = json.RawMessage(`{"run_id":"mixed","generation_token":"current"}`)
	repository.completeOK = true
	var summary EmbeddingSummary
	if err := worker.processBuild(context.Background(), root, &summary); err != nil {
		t.Fatal(err)
	}
	if err := worker.processAsset(context.Background(), asset, &summary); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 1 || repository.beginCalls != 1 || repository.egressCalls != 1 || summary.Reused != 2 || summary.Succeeded != 2 {
		t.Fatalf("mixed provider=%d begin=%d egress=%d summary=%+v", provider.calls, repository.beginCalls, repository.egressCalls, summary)
	}
}
