package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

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
		jobs: jobRepository, materializer: materializer,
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

func TestWorkWaitsWhileNextcloudIsOff(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                    string
		job                     jobs.Job
		reconcileErr, mutateErr error
	}{
		{name: "look for new photos", job: sourceReconcileTestJob(),
			reconcileErr: fmt.Errorf("%w: %w", gallerysource.ErrRemote, nextcloudsettings.ErrSwitchedOff)},
		{name: "trash a photo", job: sourceWorkerTestJob("source.mutation"),
			mutateErr: fmt.Errorf("%w: %w", sourcemutation.ErrRemoteTruthUncertain, nextcloudsettings.ErrSwitchedOff)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			queue := &sourceJobRepositoryTestDouble{}
			mutations := &sourceMutationProcessorTestDouble{processErr: test.mutateErr}
			worker := &SourceWorker{
				jobs: queue, materializer: &sourceMaterializerTestDouble{reconcileErr: test.reconcileErr}, mutations: mutations,
				options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
			}
			var summary SourceSummary
			if err := worker.process(t.Context(), test.job, &summary); err != nil {
				t.Fatal(err)
			}
			if queue.deferDelay != nextcloudRetryDelay || queue.failCalls != 0 || mutations.failCalls != 0 || summary != (SourceSummary{Retried: 1}) {
				t.Fatalf("deferred for %s, failed %d and %d times, summary %+v",
					queue.deferDelay, queue.failCalls, mutations.failCalls, summary)
			}
		})
	}
}

func TestSourceWorkerHonorsScheduledReconciliationCancellationBeforeDAV(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{}
	jobRepository := &sourceJobRepositoryTestDouble{cancelOnHeartbeat: true}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer,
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
		jobs: jobRepository, materializer: materializer,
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

type sourceMaterializerTestDouble struct {
	reconcileScans  []gallerysource.Scan
	reconcileErr    error
	reconcileCalls  int
	reconcileTarget gallerysource.ScheduledReconcile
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
	deferDelay              time.Duration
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

func (double *sourceJobRepositoryTestDouble) ClaimChoice(context.Context, string, jobs.Choice, string) (jobs.Job, bool, error) {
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

func (double *sourceJobRepositoryTestDouble) DeferFor(_ context.Context, lease jobs.Lease, _ jobs.Failure,
	delay time.Duration) (jobs.Job, error) {
	double.deferDelay = delay
	return jobs.Job{ID: lease.JobID, State: jobs.StateQueued}, nil
}

func (double *sourceJobRepositoryTestDouble) AcknowledgeCancellation(_ context.Context,
	lease jobs.Lease) (jobs.Job, error) {
	double.acknowledged++
	return jobs.Job{ID: lease.JobID, State: jobs.StateCancelled}, nil
}
