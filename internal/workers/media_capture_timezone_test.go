package workers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestMediaWorkerDispatchesCaptureTimezoneReprocessInGeneralLane(t *testing.T) {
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
			processor := &stubCaptureTimezoneReprocessor{state: test.state}
			worker := &MediaWorker{captureTimezone: processor}
			summary := &MediaSummary{}
			job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: capturetime.ReprocessJobKind}
			if err := worker.process(context.Background(), job, summary); err != nil || processor.calls != 1 {
				t.Fatalf("process() error=%v calls=%d", err, processor.calls)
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

func TestMediaWorkerCaptureTimezoneTimeoutUsesDomainFailure(t *testing.T) {
	t.Parallel()
	processor := &stubCaptureTimezoneReprocessor{processErr: context.DeadlineExceeded, waitForCancellation: true, failed: jobs.Job{State: jobs.StateQueued}}
	worker := &MediaWorker{captureTimezone: processor, options: MediaOptions{JobTimeout: time.Millisecond}}
	summary := &MediaSummary{}
	job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: capturetime.ReprocessJobKind}
	if err := worker.process(context.Background(), job, summary); err != nil {
		t.Fatal(err)
	}
	if processor.failureCalls != 1 || processor.failure.Code != "capture_timezone.timeout" || !processor.failure.Retryable || summary.Retried != 1 {
		t.Fatalf("timeout failure calls=%d failure=%+v summary=%+v", processor.failureCalls, processor.failure, summary)
	}
}

func TestMediaWorkerCaptureTimezoneGenericFailureUsesDomainTerminalTransition(t *testing.T) {
	t.Parallel()
	processor := &stubCaptureTimezoneReprocessor{processErr: errors.New("database unavailable"), failed: jobs.Job{State: jobs.StateDead}}
	worker := &MediaWorker{captureTimezone: processor}
	summary := &MediaSummary{}
	job := jobs.Job{ID: "00000000-0000-4000-8000-000000000001", Kind: capturetime.ReprocessJobKind}
	if err := worker.process(context.Background(), job, summary); err != nil {
		t.Fatal(err)
	}
	if processor.failureCalls != 1 || processor.failure.Code != "media.capture_timezone_failed" || !processor.failure.Retryable || summary.Dead != 1 {
		t.Fatalf("generic failure calls=%d failure=%+v summary=%+v", processor.failureCalls, processor.failure, summary)
	}
}

type stubCaptureTimezoneReprocessor struct {
	state               jobs.State
	calls               int
	processErr          error
	waitForCancellation bool
	failed              jobs.Job
	failure             jobs.Failure
	failureCalls        int
}

func (processor *stubCaptureTimezoneReprocessor) ProcessCaptureTimezoneReprocess(ctx context.Context, _ jobs.Job) (jobs.State, error) {
	processor.calls++
	if processor.waitForCancellation {
		<-ctx.Done()
	}
	return processor.state, processor.processErr
}

func (processor *stubCaptureTimezoneReprocessor) FailCaptureTimezoneReprocess(_ context.Context, _ jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	processor.failureCalls++
	processor.failure = failure
	return processor.failed, nil
}
