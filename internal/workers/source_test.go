package workers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestDecodeSourcePayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeSourcePayload(json.RawMessage(`{"materialization_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.MaterializationID == "" {
		t.Fatalf("decodeSourcePayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"materialization_id":"x","extra":true}`,
		`{"materialization_id":"x"}{"materialization_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeSourcePayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeSourcePayload(%s) error = nil", document)
		}
	}
}

func TestSourceWorkerProcessesMaterializationWithoutExposingSourceFacts(t *testing.T) {
	t.Parallel()

	body := io.NopCloser(strings.NewReader("source bytes"))
	modifiedAt := time.Date(2024, time.February, 29, 23, 59, 59, 0, time.FixedZone("source", 2*60*60))
	materializer := &sourceMaterializerTestDouble{original: gallerysource.MaterializationOriginal{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache",
		Name:              "carlina.jxl",
		MediaType:         "image/jxl",
		ETag:              `"version-1"`,
		Bytes:             12,
		SourceModifiedAt:  &modifiedAt,
		Body:              body,
	}}
	cacher := &sourceCacherTestDouble{}
	worker := &SourceWorker{
		materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	job := sourceWorkerTestJob("source.materialize")
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Succeeded != 1 || materializer.openID != materializer.original.MaterializationID {
		t.Fatalf("process summary = %+v, opened %q", summary, materializer.openID)
	}
	if cacher.request.MaterializationID != materializer.original.MaterializationID ||
		cacher.request.Filename != materializer.original.Name || cacher.body != "source bytes" ||
		cacher.request.SourceModifiedAt == nil ||
		!cacher.request.SourceModifiedAt.Equal(modifiedAt.UTC()) {
		t.Fatalf("source cache request = %+v, body=%q", cacher.request, cacher.body)
	}
	if cacher.request.Publication != nil {
		t.Fatal("local materialization unexpectedly supplied a publication")
	}
	if materializer.failure.Code != "" {
		t.Fatalf("unexpected durable failure = %+v", materializer.failure)
	}
}

func TestSourceWorkerRecordsClassifiedTerminalFailure(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{openErr: gallerysource.ErrChanged, failState: jobs.StateDead}
	worker := &SourceWorker{
		materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceWorkerTestJob("source.materialize"), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Dead != 1 || materializer.failure.Code != "source.version_changed" || materializer.failure.Retryable {
		t.Fatalf("terminal source failure = %+v, summary=%+v", materializer.failure, summary)
	}
}

func TestSourceWorkerCancelsMaterializationWhenCacheLosesSourceAuthority(t *testing.T) {
	t.Parallel()

	body := &sourceWorkerTestBody{Reader: strings.NewReader("source bytes")}
	materializer := &sourceMaterializerTestDouble{failState: jobs.StateCancelled, original: gallerysource.MaterializationOriginal{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache",
		Name:              "carlina.jxl",
		MediaType:         "image/jxl",
		ETag:              `"version-1"`,
		Bytes:             12,
		Body:              body,
	}}
	cacher := &sourceCacherTestDouble{err: catalog.ErrSourceAuthorityLost}
	jobRepository := &sourceJobRepositoryTestDouble{claimedJobs: []jobs.Job{sourceWorkerTestJob("source.materialize")}}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Claimed != 1 || summary.Cancelled != 1 || summary.Succeeded != 0 ||
		summary.Retried != 0 || summary.Dead != 0 {
		t.Fatalf("source authority cancellation summary = %+v", summary)
	}
	if cacher.calls != 1 || !body.closed || jobRepository.failCalls != 0 || jobRepository.acknowledged != 0 ||
		materializer.failCalls != 1 || materializer.failure.Code != "source.cancelled" ||
		materializer.failure.Message != "source materialization source authority was lost" || materializer.failure.Retryable {
		t.Fatalf("source authority cancellation cache=%d bodyClosed=%t jobFails=%d acknowledgements=%d materializationFails=%d failure=%+v",
			cacher.calls, body.closed, jobRepository.failCalls, jobRepository.acknowledged,
			materializer.failCalls, materializer.failure)
	}
}

func TestSourceWorkerDoesNotCacheInvalidPreOpenTarget(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{openErr: gallerysource.ErrNotFound, failState: jobs.StateDead}
	cacher := &sourceCacherTestDouble{}
	worker := &SourceWorker{
		materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceWorkerTestJob("source.materialize"), &summary); err != nil {
		t.Fatal(err)
	}
	if cacher.calls != 0 || materializer.failure.Code != "source.target_invalid" ||
		materializer.failure.Retryable || summary.Dead != 1 || summary.Retried != 0 {
		t.Fatalf("pre-open invalid target cache=%d failure=%+v summary=%+v",
			cacher.calls, materializer.failure, summary)
	}
}

func TestSourceWorkerRequeuesItsLeaseDuringGracefulStop(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{openErr: context.Canceled, failState: jobs.StateQueued}
	worker := &SourceWorker{
		materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(ctx, sourceWorkerTestJob("source.materialize"), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Retried != 1 || materializer.failure.Code != "source.worker_stopped" ||
		!materializer.failure.Retryable {
		t.Fatalf("interrupted source failure = %+v, summary=%+v", materializer.failure, summary)
	}
}

func TestDecodeReconcilePayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeReconcilePayload(json.RawMessage(`{
		"source_grant_id":"00000000-0000-4000-8000-000000000010",
		"grant_revision":2,"generation":3,"interval_seconds":900
	}`))
	if err != nil || payload.GrantRevision != 2 || payload.Generation != 3 || payload.IntervalSeconds != 900 {
		t.Fatalf("decodeReconcilePayload() = %+v, %v", payload, err)
	}
	payload, err = decodeReconcilePayload(json.RawMessage(`{
		"source_binding_id":"00000000-0000-4000-8000-000000000011",
		"authority_revision":4,"generation":3,"interval_seconds":900
	}`))
	if err != nil || payload.SourceBindingID == "" || payload.AuthorityRevision != 4 || payload.GrantID != "" {
		t.Fatalf("decodeReconcilePayload(generic) = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"source_grant_id":"x","grant_revision":1,"generation":1,"interval_seconds":60,"extra":true}`,
		`{"source_grant_id":"x","grant_revision":0,"generation":1,"interval_seconds":60}`,
		`{"source_grant_id":"x","grant_revision":1,"generation":1,"interval_seconds":60}{}`,
		`{"source_binding_id":"x","authority_revision":1,"source_grant_id":"y","grant_revision":1,"generation":1,"interval_seconds":60}`,
		`{"source_binding_id":"x","authority_revision":0,"generation":1,"interval_seconds":60}`,
		`[]`,
	} {
		if _, err := decodeReconcilePayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeReconcilePayload(%s) error = nil", document)
		}
	}
}

func TestSourceWorkerResumesScheduledReconciliationToCompletion(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{reconcileScans: []gallerysource.Scan{
		{ID: "00000000-0000-4000-8000-000000000020", GrantID: "00000000-0000-4000-8000-000000000010",
			State: "running", PendingDirectories: 3, DirectoriesProcessed: 8, ObjectsSeen: 17},
		{ID: "00000000-0000-4000-8000-000000000020", GrantID: "00000000-0000-4000-8000-000000000010",
			State: "completed", DirectoriesProcessed: 11, ObjectsSeen: 23, IgnoredSeen: 1},
	}}
	jobRepository := &sourceJobRepositoryTestDouble{}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceReconcileTestJob(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Succeeded != 1 || materializer.reconcileCalls != 2 || jobRepository.heartbeatCount != 2 {
		t.Fatalf("reconciliation summary=%+v calls=%d heartbeats=%d",
			summary, materializer.reconcileCalls, jobRepository.heartbeatCount)
	}
	if materializer.reconcileTarget.GrantID != "00000000-0000-4000-8000-000000000010" ||
		materializer.reconcileTarget.Generation != 3 {
		t.Fatalf("scheduled target = %+v", materializer.reconcileTarget)
	}
	var result map[string]any
	if err := json.Unmarshal(jobRepository.completion.Result, &result); err != nil || result["scan_id"] == "" ||
		len(result) != 4 {
		t.Fatalf("completion result = %s, %v", jobRepository.completion.Result, err)
	}
}

func TestSourceWorkerHonorsScheduledReconciliationCancellationBeforeDAV(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{}
	jobRepository := &sourceJobRepositoryTestDouble{cancelOnHeartbeat: true}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceReconcileTestJob(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Cancelled != 1 || materializer.reconcileCalls != 0 || jobRepository.acknowledged != 1 {
		t.Fatalf("cancelled summary=%+v calls=%d acknowledgements=%d",
			summary, materializer.reconcileCalls, jobRepository.acknowledged)
	}
}

func TestSourceWorkerDurablyRequeuesScheduledReconciliationOnJobDeadline(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{}
	jobRepository := &sourceJobRepositoryTestDouble{
		heartbeatWaitForContext: true,
		failState:               jobs.StateQueued,
	}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: 5 * time.Millisecond},
	}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceReconcileTestJob(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Retried != 1 || materializer.reconcileCalls != 0 ||
		jobRepository.failure.Code != "source.reconcile_timeout" || !jobRepository.failure.Retryable {
		t.Fatalf("deadline summary=%+v calls=%d failure=%+v",
			summary, materializer.reconcileCalls, jobRepository.failure)
	}
}

func TestClassifySourceFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err       error
		code      string
		retryable bool
	}{
		{gallerysource.ErrNotFound, "source.target_invalid", false},
		{catalog.ErrSourceVersionChanged, "source.version_changed", false},
		{storage.ErrObjectTooLarge, "source.object_too_large", false},
		{catalog.ErrInvalidMedia, "source.object_invalid", false},
		{catalog.ErrNotFound, "source.target_changed", false},
		{context.DeadlineExceeded, "source.timeout", true},
		{catalog.ErrStoreMismatch, "source.store_unavailable", true},
		{errors.New("remote failure"), "source.remote_unavailable", true},
	}
	for _, test := range tests {
		failure := classifySourceFailure(test.err)
		if failure.Code != test.code || failure.Retryable != test.retryable {
			t.Errorf("classifySourceFailure(%v) = %+v", test.err, failure)
		}
	}
}

func TestClassifyReconcileFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err       error
		code      string
		retryable bool
	}{
		{gallerysource.ErrInvalidInput, "source.reconcile_invalid", false},
		{gallerysource.ErrNotFound, "source.reconcile_target_invalid", false},
		{gallerysource.ErrConflict, "source.reconcile_conflict", false},
		{gallerysource.ErrBusy, "source.reconcile_busy", true},
		{context.DeadlineExceeded, "source.reconcile_timeout", true},
		{gallerysource.ErrRemote, "source.reconcile_remote", true},
		{errors.New("unexpected"), "source.reconcile_failed", true},
	}
	for _, test := range tests {
		failure := classifyReconcileFailure(test.err)
		if failure.Code != test.code || failure.Retryable != test.retryable {
			t.Errorf("classifyReconcileFailure(%v) = %+v", test.err, failure)
		}
	}
}

func sourceWorkerTestJob(kind string) jobs.Job {
	return jobs.Job{
		ID:         "00000000-0000-4000-8000-000000000005",
		Kind:       kind,
		Payload:    json.RawMessage(`{"materialization_id":"00000000-0000-4000-8000-000000000001"}`),
		State:      jobs.StateRunning,
		LeaseOwner: "source-test",
		LeaseToken: "00000000-0000-4000-8000-000000000006",
	}
}

func TestSourceWorkerRoutesBatchIssuanceAndClassifiesInvalidPayload(t *testing.T) {
	t.Parallel()

	success := &sourceMutationProcessorTestDouble{}
	worker := &SourceWorker{mutations: success, options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceWorkerTestJob(sourcemutation.BatchJobKind), &summary); err != nil {
		t.Fatal(err)
	}
	if success.processBatchCalls != 1 || success.failBatchCalls != 0 || summary.Succeeded != 1 {
		t.Fatalf("successful batch routing calls=(%d,%d) summary=%+v", success.processBatchCalls, success.failBatchCalls, summary)
	}

	invalid := &sourceMutationProcessorTestDouble{processBatchErr: sourcemutation.ErrInvalidPayload, failedBatchState: jobs.StateDead}
	worker.mutations = invalid
	summary = SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourceWorkerTestJob(sourcemutation.BatchJobKind), &summary); err != nil {
		t.Fatal(err)
	}
	if invalid.failBatchCalls != 1 || invalid.batchFailure.Code != "source.mutation_batch_invalid" || invalid.batchFailure.Retryable || summary.Dead != 1 {
		t.Fatalf("invalid batch routing calls=%d failure=%+v summary=%+v", invalid.failBatchCalls, invalid.batchFailure, summary)
	}
}

func TestSourceWorkerRunsBothMutationDomainReapers(t *testing.T) {
	t.Parallel()

	mutations := &sourceMutationProcessorTestDouble{
		reapSummary:      sourcemutation.ReapSummary{Retried: 1},
		batchReapSummary: sourcemutation.BatchReapSummary{Dead: 1, Cancelled: 1},
	}
	worker := &SourceWorker{
		jobs: &sourceJobRepositoryTestDouble{}, mutations: mutations,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if mutations.reapCalls != 1 || mutations.batchReapCalls != 1 || summary.Retried != 1 || summary.Dead != 1 || summary.Cancelled != 1 {
		t.Fatalf("domain reapers calls=(%d,%d) summary=%+v", mutations.reapCalls, mutations.batchReapCalls, summary)
	}
}

func sourceReconcileTestJob() jobs.Job {
	return jobs.Job{
		ID:    "00000000-0000-4000-8000-000000000005",
		Kind:  "source.reconcile",
		State: jobs.StateRunning,
		Payload: json.RawMessage(`{
			"source_grant_id":"00000000-0000-4000-8000-000000000010",
			"grant_revision":2,"generation":3,"interval_seconds":900
		}`),
		LeaseOwner: "source-test",
		LeaseToken: "00000000-0000-4000-8000-000000000006",
	}
}

func sourcePreparationTestJob() jobs.Job {
	return jobs.Job{
		ID: "00000000-0000-4000-8000-000000000007", Kind: "source.prepare", State: jobs.StateRunning,
		Payload:    json.RawMessage(`{"preparation_id":"00000000-0000-4000-8000-000000000008","run_revision":2,"sequence":3}`),
		LeaseOwner: "source-test", LeaseToken: "00000000-0000-4000-8000-000000000009",
	}
}

func TestSourceWorkerProcessesBoundedPreparationContinuation(t *testing.T) {
	t.Parallel()
	materializer := &sourceMaterializerTestDouble{preparationBatch: gallerysource.PreparationBatch{State: "queued"}}
	worker := &SourceWorker{materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), sourcePreparationTestJob(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Succeeded != 1 || materializer.preparationCalls != 1 || materializer.preparationPayload.Sequence != 3 ||
		materializer.failure.Code != "" {
		t.Fatalf("preparation summary=%+v calls=%d payload=%+v failure=%+v", summary,
			materializer.preparationCalls, materializer.preparationPayload, materializer.failure)
	}
}

func TestSourceWorkerRejectsInvalidPreparationPayload(t *testing.T) {
	t.Parallel()
	materializer := &sourceMaterializerTestDouble{failState: jobs.StateDead}
	worker := &SourceWorker{materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	job := sourcePreparationTestJob()
	job.Payload = json.RawMessage(`{"preparation_id":"x","run_revision":1,"sequence":1}`)
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if materializer.failure.Code != "source.prepare_invalid" || summary.Dead != 1 || materializer.preparationCalls != 0 {
		t.Fatalf("summary=%+v calls=%d failure=%+v", summary, materializer.preparationCalls, materializer.failure)
	}
}

func TestSourceWorkerPreparationTimeoutUsesBoundedCleanup(t *testing.T) {
	t.Parallel()
	materializer := &sourceMaterializerTestDouble{preparationErr: context.Canceled, failState: jobs.StateQueued}
	worker := &SourceWorker{materializer: materializer, cacher: &sourceCacherTestDouble{},
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(parent, sourcePreparationTestJob(), &summary); err != nil {
		t.Fatal(err)
	}
	deadline, ok := materializer.preparationFailureContext.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second ||
		materializer.failure.Code != "source.worker_stopped" || summary.Retried != 1 {
		t.Fatalf("timeout cleanup deadline=%v bounded=%t failure=%+v summary=%+v", deadline, ok,
			materializer.failure, summary)
	}
}

func TestSourceWorkerProcessesPreparationStageProjectionAndRejectsInvalidPayload(t *testing.T) {
	t.Parallel()
	projector := &sourceStageProjectionMaterializerTestDouble{sourceMaterializerTestDouble: sourceMaterializerTestDouble{}}
	worker := &SourceWorker{materializer: projector, cacher: &sourceCacherTestDouble{}, options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	job := sourcePreparationTestJob()
	job.Kind = "source.preparation_stage_projection"
	job.Payload = json.RawMessage(`{"preparation_id":"00000000-0000-4000-8000-000000000008","generation":2,"sequence":3}`)
	summary := SourceSummary{Claimed: 1}
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if projector.processCalls != 1 || projector.payload.Generation != 2 || projector.recoveryCalls != 0 || summary.Succeeded != 1 {
		t.Fatalf("projector calls=%d payload=%+v recovery=%d summary=%+v", projector.processCalls, projector.payload, projector.recoveryCalls, summary)
	}
	job.Payload = json.RawMessage(`{"preparation_id":"bad","generation":0,"sequence":0}`)
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	if projector.failure.Code != "source.preparation_stage_invalid" || summary.Dead != 1 {
		t.Fatalf("invalid projection failure=%+v summary=%+v", projector.failure, summary)
	}
}

func TestSourceWorkerPreparationStageProjectionCancellationUsesBoundedCleanup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		parentCanceled    bool
		jobTimeout        time.Duration
		waitForJobTimeout bool
		projectionErr     error
		wantProjectionErr error
	}{
		{
			name:              "parent cancellation",
			parentCanceled:    true,
			projectionErr:     context.Canceled,
			wantProjectionErr: context.Canceled,
		},
		{
			name:              "job timeout",
			jobTimeout:        10 * time.Millisecond,
			waitForJobTimeout: true,
			wantProjectionErr: context.DeadlineExceeded,
		},
		{
			name:          "job cancellation request",
			jobTimeout:    time.Second,
			projectionErr: jobs.ErrCancellationRequested,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			projector := &sourceStageProjectionMaterializerTestDouble{
				sourceMaterializerTestDouble: sourceMaterializerTestDouble{},
				projectionErr:                test.projectionErr,
				waitForProjectionContext:     test.waitForJobTimeout,
				failState:                    jobs.StateQueued,
			}
			jobTimeout := test.jobTimeout
			if jobTimeout == 0 {
				jobTimeout = time.Second
			}
			worker := &SourceWorker{materializer: projector, cacher: &sourceCacherTestDouble{},
				options: SourceOptions{WorkerID: "source-test", JobTimeout: jobTimeout}}
			parent := context.Background()
			if test.parentCanceled {
				canceledParent, cancel := context.WithCancel(parent)
				cancel()
				parent = canceledParent
			}
			job := sourcePreparationTestJob()
			job.Kind = "source.preparation_stage_projection"
			job.Payload = json.RawMessage(`{"preparation_id":"00000000-0000-4000-8000-000000000008","generation":2,"sequence":3}`)
			summary := SourceSummary{Claimed: 1}
			if err := worker.process(parent, job, &summary); err != nil {
				t.Fatal(err)
			}
			if projector.processCalls != 1 || projector.failure.Code != "source.worker_stopped" ||
				!projector.failure.Retryable || projector.failureContext == nil || projector.failureContextErr != nil {
				t.Fatalf("projection calls=%d failure=%+v cleanup context=%v", projector.processCalls,
					projector.failure, projector.failureContext)
			}
			if !projector.projectionContextHasDeadline {
				t.Fatal("projection context did not carry the configured job deadline")
			}
			deadline, hasDeadline := projector.failureContextDeadline, projector.failureContextHasDeadline
			if !hasDeadline || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
				t.Fatalf("cleanup deadline=%v bounded=%t", deadline, hasDeadline)
			}
			if test.wantProjectionErr != nil && !errors.Is(projector.projectionContextErr, test.wantProjectionErr) {
				t.Fatalf("projection context error=%v, want %v", projector.projectionContextErr, test.wantProjectionErr)
			}
			if summary.Retried != 1 || summary.Dead != 0 || summary.Succeeded != 0 {
				t.Fatalf("summary=%+v, want one queued retry and no terminal outcome", summary)
			}
		})
	}
}

func TestSourceWorkerRecoversPreparationStageProjectionsBeforeClaiming(t *testing.T) {
	t.Parallel()
	projector := &sourceStageProjectionMaterializerTestDouble{sourceMaterializerTestDouble: sourceMaterializerTestDouble{}}
	worker := &SourceWorker{jobs: &sourceJobRepositoryTestDouble{}, materializer: projector, options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	if _, err := worker.RunOnce(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if projector.recoveryCalls != 1 || projector.recoveryLimit != 2 {
		t.Fatalf("stage recovery calls=%d limit=%d", projector.recoveryCalls, projector.recoveryLimit)
	}
}

type sourceMaterializerTestDouble struct {
	original                  gallerysource.MaterializationOriginal
	openID                    string
	openErr                   error
	failState                 jobs.State
	failCalls                 int
	failure                   jobs.Failure
	reconcileScans            []gallerysource.Scan
	reconcileErr              error
	reconcileCalls            int
	reconcileTarget           gallerysource.ScheduledReconcile
	preparationBatch          gallerysource.PreparationBatch
	preparationErr            error
	preparationCalls          int
	preparationPayload        gallerysource.PreparationJob
	preparationFailureContext context.Context
}

type sourceStageProjectionMaterializerTestDouble struct {
	sourceMaterializerTestDouble
	recoveryCalls, recoveryLimit, processCalls int
	payload                                    gallerysource.PreparationStageProjectionJob
	failure                                    jobs.Failure
	projectionErr                              error
	projectionContextErr                       error
	projectionContext                          context.Context
	projectionContextDeadline                  time.Time
	projectionContextHasDeadline               bool
	waitForProjectionContext                   bool
	failureContext                             context.Context
	failureContextErr                          error
	failureContextDeadline                     time.Time
	failureContextHasDeadline                  bool
	failState                                  jobs.State
	failProjectionErr                          error
}

func (double *sourceStageProjectionMaterializerTestDouble) RecoverPreparationStageProjections(_ context.Context, limit int) (int, error) {
	double.recoveryCalls++
	double.recoveryLimit = limit
	return 0, nil
}

func (double *sourceStageProjectionMaterializerTestDouble) ProcessPreparationStageProjectionBatch(ctx context.Context, _ jobs.Lease, payload gallerysource.PreparationStageProjectionJob) (string, error) {
	double.processCalls++
	double.payload = payload
	double.projectionContext = ctx
	double.projectionContextDeadline, double.projectionContextHasDeadline = ctx.Deadline()
	if double.waitForProjectionContext {
		<-ctx.Done()
		double.projectionContextErr = ctx.Err()
		return "", ctx.Err()
	}
	double.projectionContextErr = ctx.Err()
	if double.projectionErr != nil {
		return "", double.projectionErr
	}
	return "clean", nil
}

func (double *sourceStageProjectionMaterializerTestDouble) FailPreparationStageProjection(ctx context.Context, _ jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	double.failureContext = ctx
	double.failureContextErr = ctx.Err()
	double.failureContextDeadline, double.failureContextHasDeadline = ctx.Deadline()
	double.failure = failure
	if double.failProjectionErr != nil {
		return jobs.Job{}, double.failProjectionErr
	}
	state := double.failState
	if state == "" {
		state = jobs.StateDead
	}
	return jobs.Job{State: state}, nil
}

func (double *sourceMaterializerTestDouble) ProcessPreparationBatch(_ context.Context, _ jobs.Lease,
	payload gallerysource.PreparationJob,
) (gallerysource.PreparationBatch, error) {
	double.preparationCalls++
	double.preparationPayload = payload
	return double.preparationBatch, double.preparationErr
}

func (double *sourceMaterializerTestDouble) FailPreparation(ctx context.Context, _ jobs.Lease,
	failure jobs.Failure,
) (jobs.Job, error) {
	double.failCalls++
	double.failure = failure
	double.preparationFailureContext = ctx
	state := double.failState
	if state == "" {
		state = jobs.StateDead
	}
	return jobs.Job{State: state}, nil
}

func (double *sourceMaterializerTestDouble) ReconcileScheduledBatch(_ context.Context, _ jobs.Lease,
	target gallerysource.ScheduledReconcile) (gallerysource.Scan, error) {
	double.reconcileTarget = target
	if double.reconcileErr != nil {
		return gallerysource.Scan{}, double.reconcileErr
	}
	if double.reconcileCalls >= len(double.reconcileScans) {
		return gallerysource.Scan{}, errors.New("unexpected scheduled reconciliation call")
	}
	scan := double.reconcileScans[double.reconcileCalls]
	double.reconcileCalls++
	return scan, nil
}

type sourceJobRepositoryTestDouble struct {
	claimedJobs             []jobs.Job
	claimIndex              int
	heartbeatCount          int
	cancelOnHeartbeat       bool
	heartbeatWaitForContext bool
	completion              jobs.Completion
	failure                 jobs.Failure
	failState               jobs.State
	failCalls               int
	acknowledged            int
}

type sourceMutationProcessorTestDouble struct {
	processErr                                                   error
	failCalls                                                    int
	processBatchErr                                              error
	failedBatchState                                             jobs.State
	batchFailure                                                 jobs.Failure
	reapSummary                                                  sourcemutation.ReapSummary
	batchReapSummary                                             sourcemutation.BatchReapSummary
	processBatchCalls, failBatchCalls, reapCalls, batchReapCalls int
}

func (double *sourceMutationProcessorTestDouble) ProcessSourceMutation(context.Context, jobs.Job) error {
	return double.processErr
}

func (double *sourceMutationProcessorTestDouble) FailSourceMutation(_ context.Context, job jobs.Job, _ jobs.Failure) (jobs.Job, error) {
	double.failCalls++
	return jobs.Job{ID: job.ID, State: jobs.StateDead}, nil
}

func (double *sourceMutationProcessorTestDouble) ReapExpiredSourceMutations(context.Context, int) (sourcemutation.ReapSummary, error) {
	double.reapCalls++
	return double.reapSummary, nil
}

func (double *sourceMutationProcessorTestDouble) ProcessSourceMutationBatch(context.Context, jobs.Job) error {
	double.processBatchCalls++
	return double.processBatchErr
}

func (double *sourceMutationProcessorTestDouble) FailSourceMutationBatch(_ context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	double.failBatchCalls++
	double.batchFailure = failure
	state := double.failedBatchState
	if state == "" {
		state = jobs.StateDead
	}
	return jobs.Job{ID: job.ID, State: state}, nil
}

func (double *sourceMutationProcessorTestDouble) ReapExpiredSourceMutationBatches(context.Context, int) (sourcemutation.BatchReapSummary, error) {
	double.batchReapCalls++
	return double.batchReapSummary, nil
}

func (double *sourceJobRepositoryTestDouble) Claim(_ context.Context, _ string, _ string) (jobs.Job, bool, error) {
	if double.claimIndex >= len(double.claimedJobs) {
		return jobs.Job{}, false, nil
	}
	job := double.claimedJobs[double.claimIndex]
	double.claimIndex++
	return job, true, nil
}

func (double *sourceJobRepositoryTestDouble) Heartbeat(ctx context.Context, lease jobs.Lease,
	_ json.RawMessage) (jobs.Job, error) {
	double.heartbeatCount++
	if double.heartbeatWaitForContext {
		<-ctx.Done()
		return jobs.Job{}, ctx.Err()
	}
	job := jobs.Job{ID: lease.JobID, State: jobs.StateRunning}
	if double.cancelOnHeartbeat {
		now := time.Now()
		job.CancelRequestedAt = &now
	}
	return job, nil
}

func (double *sourceJobRepositoryTestDouble) Complete(_ context.Context, lease jobs.Lease,
	completion jobs.Completion) (jobs.Job, error) {
	double.completion = completion
	return jobs.Job{ID: lease.JobID, State: jobs.StateSucceeded}, nil
}

func (double *sourceJobRepositoryTestDouble) Fail(_ context.Context, lease jobs.Lease,
	failure jobs.Failure) (jobs.Job, error) {
	double.failCalls++
	double.failure = failure
	state := double.failState
	if state == "" {
		state = jobs.StateDead
	}
	return jobs.Job{ID: lease.JobID, State: state}, nil
}

func (double *sourceJobRepositoryTestDouble) AcknowledgeCancellation(_ context.Context,
	lease jobs.Lease) (jobs.Job, error) {
	double.acknowledged++
	return jobs.Job{ID: lease.JobID, State: jobs.StateCancelled}, nil
}

func (double *sourceMaterializerTestDouble) OpenMaterialization(_ context.Context, _ jobs.Lease,
	materializationID string) (gallerysource.MaterializationOriginal, error) {
	double.openID = materializationID
	return double.original, double.openErr
}

func (double *sourceMaterializerTestDouble) FailMaterialization(_ context.Context, lease jobs.Lease,
	failure jobs.Failure) (jobs.Job, error) {
	double.failCalls++
	double.failure = failure
	state := double.failState
	if state == "" {
		state = jobs.StateDead
	}
	return jobs.Job{ID: lease.JobID, State: state}, nil
}

type sourceCacherTestDouble struct {
	request catalog.SourceCacheRequest
	body    string
	err     error
	calls   int
}

func (double *sourceCacherTestDouble) Cache(_ context.Context, _ jobs.Lease, request catalog.SourceCacheRequest,
	body io.ReadCloser) (catalog.SourceCacheResult, error) {
	double.calls++
	double.request = request
	if body != nil {
		content, _ := io.ReadAll(body)
		double.body = string(content)
		_ = body.Close()
	}
	return catalog.SourceCacheResult{}, double.err
}

type sourceWorkerTestBody struct {
	io.Reader
	closed bool
}

func (body *sourceWorkerTestBody) Close() error {
	body.closed = true
	return nil
}
