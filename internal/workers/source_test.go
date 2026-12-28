package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

func TestTheTrashWaitsWhileNextcloudIsOff(t *testing.T) {
	t.Parallel()
	queue := &sourceJobRepositoryTestDouble{}
	mutations := &sourceMutationProcessorTestDouble{
		processErr: fmt.Errorf("%w: %w", sourcemutation.ErrRemoteTruthUncertain, nextcloudsettings.ErrSwitchedOff)}
	worker := &SourceWorker{jobs: queue, mutations: mutations, options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second}}
	var summary SourceSummary
	if err := worker.process(t.Context(), sourceWorkerTestJob("source.mutation"), &summary); err != nil {
		t.Fatal(err)
	}
	if queue.deferDelay != nextcloudRetryDelay || queue.failCalls != 0 || mutations.failCalls != 0 || summary != (SourceSummary{Retried: 1}) {
		t.Fatalf("deferred for %s, failed %d and %d times, summary %+v",
			queue.deferDelay, queue.failCalls, mutations.failCalls, summary)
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
		jobs: &sourceJobRepositoryTestDouble{}, selections: &selectionActivationDouble{}, mutations: mutations,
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

type sourceJobRepositoryTestDouble struct {
	claimedJobs  []jobs.Job
	claimIndex   int
	failure      jobs.Failure
	failState    jobs.State
	failCalls    int
	acknowledged int
	deferDelay   time.Duration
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
