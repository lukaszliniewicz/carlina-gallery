package workers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type derivativeFailureContextKey struct{}

func TestRecordDerivativeOperationFailureSurvivesCancelledContext(t *testing.T) {
	t.Parallel()
	for _, state := range []jobs.State{jobs.StateQueued, jobs.StateDead, jobs.StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), derivativeFailureContextKey{}, "synthetic-value"))
			cancel()
			lease := jobs.Lease{JobID: "synthetic-job", WorkerID: "synthetic-worker", Token: "synthetic-token"}
			failure := jobs.Failure{Code: "media.object_read", Message: "synthetic source read failure", Retryable: state == jobs.StateQueued}
			summary := MediaSummary{Claimed: 1}
			calls := 0
			var cleanupContext context.Context
			err := recordDerivativeOperationFailureWith(ctx, lease, failure, &summary,
				func(receivedContext context.Context, receivedLease jobs.Lease, receivedFailure jobs.Failure) (jobs.Job, error) {
					calls++
					cleanupContext = receivedContext
					if receivedLease != lease || receivedFailure != failure {
						t.Errorf("failure arguments changed: lease=%+v failure=%+v", receivedLease, receivedFailure)
					}
					if receivedContext.Err() != nil {
						return jobs.Job{}, receivedContext.Err()
					}
					if receivedContext.Value(derivativeFailureContextKey{}) != "synthetic-value" {
						t.Error("cleanup context lost the supplied context value")
					}
					deadline, ok := receivedContext.Deadline()
					remaining := time.Until(deadline)
					if !ok || remaining <= 0 || remaining > 5*time.Second {
						t.Errorf("cleanup deadline remaining=%v, present=%v; want (0, 5s]", remaining, ok)
					}
					return jobs.Job{State: state}, nil
				})
			if err != nil {
				t.Fatalf("recordDerivativeOperationFailureWith() error=%v", err)
			}
			if calls != 1 {
				t.Fatalf("failure calls=%d, want 1", calls)
			}
			if !errors.Is(cleanupContext.Err(), context.Canceled) {
				t.Errorf("returned cleanup context error=%v, want canceled", cleanupContext.Err())
			}
			want := MediaSummary{Claimed: 1}
			switch state {
			case jobs.StateQueued:
				want.Retried = 1
			case jobs.StateDead:
				want.Dead = 1
			case jobs.StateCancelled:
				want.Cancelled = 1
			}
			if summary != want {
				t.Errorf("summary=%+v, want %+v", summary, want)
			}
		})
	}
}

func TestRecordDerivativeOperationFailureSurvivesCancellationDuringWrite(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	summary := MediaSummary{Claimed: 1}
	calls := 0
	go func() {
		done <- recordDerivativeOperationFailureWith(ctx, jobs.Lease{}, jobs.Failure{Code: "media.decode_failed"}, &summary,
			func(cleanupContext context.Context, _ jobs.Lease, _ jobs.Failure) (jobs.Job, error) {
				calls++
				close(entered)
				select {
				case <-release:
					if err := cleanupContext.Err(); err != nil {
						return jobs.Job{}, err
					}
					return jobs.Job{State: jobs.StateDead}, nil
				case <-cleanupContext.Done():
					return jobs.Job{}, cleanupContext.Err()
				}
			})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("failure callback did not start")
	}
	cancel()
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("recordDerivativeOperationFailureWith() after cancellation error=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("failure callback did not finish")
	}
	if calls != 1 || summary != (MediaSummary{Claimed: 1, Dead: 1}) {
		t.Errorf("calls=%d summary=%+v, want one dead outcome", calls, summary)
	}
}

func TestRecordDerivativeOperationFailureReplacesExpiredDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("original context error=%v, want deadline exceeded", ctx.Err())
	}
	summary := MediaSummary{}
	err := recordDerivativeOperationFailureWith(ctx, jobs.Lease{}, jobs.Failure{}, &summary,
		func(cleanupContext context.Context, _ jobs.Lease, _ jobs.Failure) (jobs.Job, error) {
			if err := cleanupContext.Err(); err != nil {
				return jobs.Job{}, err
			}
			deadline, ok := cleanupContext.Deadline()
			remaining := time.Until(deadline)
			if !ok || remaining <= 0 || remaining > 5*time.Second {
				t.Errorf("replacement deadline remaining=%v, present=%v; want (0, 5s]", remaining, ok)
			}
			return jobs.Job{State: jobs.StateQueued}, nil
		})
	if err != nil || summary != (MediaSummary{Retried: 1}) {
		t.Errorf("error=%v summary=%+v, want one retried outcome", err, summary)
	}
}

func TestRecordDerivativeOperationFailurePropagatesLeaseLossWithoutRetry(t *testing.T) {
	t.Parallel()
	summary := MediaSummary{Claimed: 1}
	calls := 0
	err := recordDerivativeOperationFailureWith(context.Background(), jobs.Lease{}, jobs.Failure{}, &summary,
		func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error) {
			calls++
			return jobs.Job{State: jobs.StateSucceeded}, jobs.ErrLeaseLost
		})
	if !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("recordDerivativeOperationFailureWith() error=%v, want lease lost", err)
	}
	if err.Error() != "record media derivative operation failure: "+jobs.ErrLeaseLost.Error() {
		t.Errorf("failure error wrapping changed: %v", err)
	}
	if calls != 1 || summary != (MediaSummary{Claimed: 1}) {
		t.Errorf("calls=%d summary=%+v, want one attempt and no counted outcome", calls, summary)
	}
}

func TestRecordDerivativeOperationFailureRejectsSuccessfulFailureResult(t *testing.T) {
	t.Parallel()
	summary := MediaSummary{Claimed: 1}
	calls := 0
	err := recordDerivativeOperationFailureWith(context.Background(), jobs.Lease{}, jobs.Failure{}, &summary,
		func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error) {
			calls++
			return jobs.Job{State: jobs.StateSucceeded}, nil
		})
	if err == nil || calls != 1 || summary != (MediaSummary{Claimed: 1}) {
		t.Errorf("error=%v calls=%d summary=%+v, want invalid-state error and no counted outcome", err, calls, summary)
	}
}
