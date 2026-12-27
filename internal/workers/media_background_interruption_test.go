package workers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestMediaWorkerBackgroundPregenerationFailureHandling(t *testing.T) {
	for _, test := range []struct {
		name          string
		processErr    error
		cancelParent  bool
		failureCode   string
		failureState  jobs.State
		cleanup       bool
		wantCancelled bool
	}{
		{
			name:          "cancelled parent uses live cleanup context",
			processErr:    context.Canceled,
			cancelParent:  true,
			failureCode:   "media.worker_stopped",
			failureState:  jobs.StateQueued,
			cleanup:       true,
			wantCancelled: false,
		},
		{
			name:          "deadline error uses live cleanup context",
			processErr:    context.DeadlineExceeded,
			failureCode:   "media.worker_stopped",
			failureState:  jobs.StateQueued,
			cleanup:       true,
			wantCancelled: false,
		},
		{
			name:         "ordinary processor error keeps caller context",
			processErr:   errors.New("processor failed"),
			failureCode:  "media.background_pregeneration_failed",
			failureState: jobs.StateQueued,
		},
		{
			name:          "cancellation request remains cancellable",
			processErr:    jobs.ErrCancellationRequested,
			failureCode:   "media.background_pregeneration_failed",
			failureState:  jobs.StateCancelled,
			wantCancelled: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parentContext := context.Background()
			if test.cancelParent {
				var cancel context.CancelFunc
				parentContext, cancel = context.WithCancel(parentContext)
				cancel()
			}

			processor := &backgroundPregenerationProcessorFixture{
				stubBackgroundPregenerationProcessor: &stubBackgroundPregenerationProcessor{},
				processErr:                           test.processErr,
			}
			failure := &backgroundPregenerationFailureFixture{state: test.failureState}
			worker := &MediaWorker{
				backgroundPregeneration: processor,
				genericFailure:          failure.record,
			}
			job := jobs.Job{
				ID:         "00000000-0000-4000-8000-000000000099",
				Kind:       catalog.BackgroundPregenerationJobKind,
				LeaseOwner: "media-test-worker",
				LeaseToken: "00000000-0000-4000-8000-000000000099",
			}
			summary := &MediaSummary{}

			if err := worker.processBackgroundPregeneration(parentContext, job, summary); err != nil {
				t.Fatalf("processBackgroundPregeneration() error = %v", err)
			}
			if failure.calls != 1 {
				t.Fatalf("generic failure calls = %d, want 1", failure.calls)
			}
			if failure.lease != job.CurrentLease() {
				t.Fatalf("failure lease = %+v, want current lease %+v", failure.lease, job.CurrentLease())
			}
			if failure.failure.Code != test.failureCode || !failure.failure.Retryable {
				t.Fatalf("failure = %+v, want retryable %q", failure.failure, test.failureCode)
			}
			if test.cleanup {
				if failure.ctx == parentContext || failure.contextErr != nil {
					t.Fatalf("cleanup context = %v, want distinct live context", failure.ctx)
				}
				if !failure.deadlineSet || failure.deadlineRemaining <= 0 || failure.deadlineRemaining > 5*time.Second {
					t.Fatalf("cleanup context deadline remaining = %s, present=%t", failure.deadlineRemaining, failure.deadlineSet)
				}
			} else if failure.ctx != parentContext || failure.contextErr != nil || failure.deadlineSet {
				t.Fatalf("failure context = %v, want original caller context", failure.ctx)
			}
			if test.wantCancelled && summary.Cancelled != 1 {
				t.Fatalf("cancelled count = %d, want 1", summary.Cancelled)
			}
			if !test.wantCancelled && summary.Retried != 1 {
				t.Fatalf("retried count = %d, want 1", summary.Retried)
			}
		})
	}
}

type backgroundPregenerationProcessorFixture struct {
	*stubBackgroundPregenerationProcessor
	processErr error
}

func (fixture *backgroundPregenerationProcessorFixture) ProcessBackgroundPregeneration(context.Context, jobs.Job) (jobs.State, error) {
	return "", fixture.processErr
}

type backgroundPregenerationFailureFixture struct {
	calls             int
	ctx               context.Context
	contextErr        error
	deadline          time.Time
	deadlineSet       bool
	deadlineRemaining time.Duration
	lease             jobs.Lease
	failure           jobs.Failure
	state             jobs.State
}

func (fixture *backgroundPregenerationFailureFixture) record(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	fixture.calls++
	fixture.ctx = ctx
	fixture.contextErr = ctx.Err()
	fixture.deadline, fixture.deadlineSet = ctx.Deadline()
	if fixture.deadlineSet {
		fixture.deadlineRemaining = time.Until(fixture.deadline)
	}
	fixture.lease = lease
	fixture.failure = failure
	if err := ctx.Err(); err != nil {
		return jobs.Job{}, err
	}
	return jobs.Job{State: fixture.state}, nil
}
