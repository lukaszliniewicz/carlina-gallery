package workers

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestMediaWorkerDispatchesCaptureDateCandidateBackfillStates(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		state jobs.State
	}{
		{name: "succeeded", state: jobs.StateSucceeded},
		{name: "cancelled", state: jobs.StateCancelled},
		{name: "dead", state: jobs.StateDead},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			processor := &stubCaptureDateCandidateBackfillProcessor{state: test.state}
			worker := &MediaWorker{captureDateCandidateBackfill: processor}
			summary := &MediaSummary{}
			job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: catalog.CandidateBackfillJobKind}
			if err := worker.process(context.Background(), job, summary); err != nil || processor.processCalls != 1 {
				t.Fatalf("process() error=%v calls=%d", err, processor.processCalls)
			}
			switch test.state {
			case jobs.StateSucceeded:
				if summary.Succeeded != 1 {
					t.Fatalf("summary=%+v", summary)
				}
			case jobs.StateCancelled:
				if summary.Cancelled != 1 {
					t.Fatalf("summary=%+v", summary)
				}
			case jobs.StateDead:
				if summary.Dead != 1 {
					t.Fatalf("summary=%+v", summary)
				}
			}
		})
	}
}

func TestMediaWorkerCandidateBackfillInvalidPayloadUsesGenericFailure(t *testing.T) {
	for _, state := range []jobs.State{jobs.StateDead, jobs.StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			processor := &stubCaptureDateCandidateBackfillProcessor{
				processErr: catalog.ErrCandidateBackfillInvalidInput,
			}
			var genericCalls int
			var genericFailure jobs.Failure
			worker := &MediaWorker{
				captureDateCandidateBackfill: processor,
				genericFailure: func(_ context.Context, _ jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
					genericCalls++
					genericFailure = failure
					return jobs.Job{State: state}, nil
				},
			}
			summary := &MediaSummary{}
			job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: catalog.CandidateBackfillJobKind}
			if err := worker.process(context.Background(), job, summary); err != nil {
				t.Fatal(err)
			}
			if processor.failureCalls != 0 || genericCalls != 1 || genericFailure.Code != "media.capture_date_candidate_backfill_invalid" || genericFailure.Retryable {
				t.Fatalf("aggregate failure calls=%d generic calls=%d failure=%+v summary=%+v", processor.failureCalls, genericCalls, genericFailure, summary)
			}
			switch state {
			case jobs.StateDead:
				if summary.Dead != 1 {
					t.Fatalf("summary=%+v", summary)
				}
			case jobs.StateCancelled:
				if summary.Cancelled != 1 {
					t.Fatalf("summary=%+v", summary)
				}
			}
		})
	}
}

func TestMediaWorkerCandidateBackfillPreconditionFailureFallsBackToGeneric(t *testing.T) {
	processor := &stubCaptureDateCandidateBackfillProcessor{
		processErr: catalog.ErrCandidateBackfillGeneration,
		failErr:    catalog.ErrCandidateBackfillNoRun,
	}
	var genericCalls int
	worker := &MediaWorker{
		captureDateCandidateBackfill: processor,
		genericFailure: func(_ context.Context, _ jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
			genericCalls++
			if !failure.Retryable {
				t.Fatalf("fallback failure = %+v", failure)
			}
			return jobs.Job{State: jobs.StateCancelled}, nil
		},
	}
	summary := &MediaSummary{}
	job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: catalog.CandidateBackfillJobKind}
	if err := worker.process(context.Background(), job, summary); err != nil {
		t.Fatal(err)
	}
	if processor.failureCalls != 1 || genericCalls != 1 || summary.Cancelled != 1 {
		t.Fatalf("aggregate failure calls=%d generic calls=%d summary=%+v", processor.failureCalls, genericCalls, summary)
	}
}

func TestMediaWorkerCandidateBackfillTimeoutIsRetryable(t *testing.T) {
	processor := &stubCaptureDateCandidateBackfillProcessor{
		processErr:          context.DeadlineExceeded,
		waitForCancellation: true,
		failed:              jobs.Job{State: jobs.StateQueued},
	}
	worker := &MediaWorker{
		captureDateCandidateBackfill: processor,
		options:                      MediaOptions{JobTimeout: time.Millisecond},
	}
	summary := &MediaSummary{}
	job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: catalog.CandidateBackfillJobKind}
	if err := worker.process(context.Background(), job, summary); err != nil {
		t.Fatal(err)
	}
	if processor.failureCalls != 1 || processor.failure.Code != "capture_date_candidate_backfill.timeout" || !processor.failure.Retryable || summary.Retried != 1 || processor.failureContextErr != nil {
		t.Fatalf("failure calls=%d failure=%+v summary=%+v", processor.failureCalls, processor.failure, summary)
	}
}

type stubCaptureDateCandidateBackfillProcessor struct {
	state               jobs.State
	processErr          error
	waitForCancellation bool
	failed              jobs.Job
	failErr             error
	failure             jobs.Failure
	failureContextErr   error
	processCalls        int
	failureCalls        int
}

func (processor *stubCaptureDateCandidateBackfillProcessor) ProcessCaptureDateCandidateBackfill(ctx context.Context, _ jobs.Job) (jobs.State, error) {
	processor.processCalls++
	if processor.waitForCancellation {
		<-ctx.Done()
	}
	return processor.state, processor.processErr
}

func (processor *stubCaptureDateCandidateBackfillProcessor) FailCaptureDateCandidateBackfill(ctx context.Context, _ jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	processor.failureCalls++
	processor.failure = failure
	processor.failureContextErr = ctx.Err()
	return processor.failed, processor.failErr
}
