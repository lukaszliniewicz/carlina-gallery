package workers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type selectionActivationMaterializerDouble struct {
	sourceMaterializerTestDouble
	calls      int
	state      string
	processErr error
	failure    jobs.Failure
	cleanupErr error
	lease      jobs.Lease
	payload    gallerysource.SelectionActivationJob
}

func (double *selectionActivationMaterializerDouble) ProcessSelectionActivationBatch(_ context.Context, lease jobs.Lease, payload gallerysource.SelectionActivationJob) (gallerysource.SelectionActivationBatch, error) {
	double.calls++
	double.lease = lease
	double.payload = payload
	return gallerysource.SelectionActivationBatch{State: double.state}, double.processErr
}
func (double *selectionActivationMaterializerDouble) FailSelectionActivation(ctx context.Context, _ jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	double.failure = failure
	double.cleanupErr = ctx.Err()
	state := jobs.StateDead
	if failure.Retryable {
		state = jobs.StateQueued
	}
	return jobs.Job{State: state}, nil
}

func TestSelectionActivationPayloadStrict(t *testing.T) {
	t.Parallel()
	for _, document := range []string{`{}`, `null`, `[]`, `{"work_id":"invalid","sequence":1}`,
		`{"work_id":"00000000-0000-4000-8000-000000000008","sequence":0}`,
		`{"work_id":"00000000-0000-4000-8000-000000000008","sequence":1,"path":"private"}`,
		`{"work_id":"00000000-0000-4000-8000-000000000008","sequence":1}{}`} {
		if _, err := decodeSelectionActivationPayload(json.RawMessage(document)); err == nil {
			t.Fatalf("accepted %s", document)
		}
	}
}

func TestSourceSelectionActivationDispatch(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, state string
		processErr  error
		wantCode    string
		retry       bool
	}{
		{name: "page", state: "running"}, {name: "cleanup", state: "cleaning"}, {name: "complete", state: "completed"},
		{name: "invalid result", state: "queued", wantCode: "source.selection_activation_invalid_state"},
		{name: "authority drift", processErr: gallerysource.ErrConflict, wantCode: "source.selection_activation_stale"},
		{name: "lost session", processErr: gallerysource.ErrForbidden, wantCode: "source.selection_activation_stale"},
		{name: "transient", processErr: errors.New("database failure"), wantCode: "source.selection_activation_failed", retry: true},
		{name: "cancel request", processErr: jobs.ErrCancellationRequested, wantCode: "source.worker_stopped", retry: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			double := &selectionActivationMaterializerDouble{state: test.state, processErr: test.processErr}
			worker := &SourceWorker{materializer: double, options: SourceOptions{JobTimeout: time.Second}}
			job := sourceWorkerTestJob("source.selection_activate")
			job.Payload = json.RawMessage(`{"work_id":"00000000-0000-4000-8000-000000000008","sequence":3}`)
			summary := SourceSummary{}
			if err := worker.process(context.Background(), job, &summary); err != nil {
				t.Fatal(err)
			}
			if double.calls != 1 || double.payload.Sequence != 3 || double.lease != job.CurrentLease() {
				t.Fatalf("dispatch calls=%d payload=%+v", double.calls, double.payload)
			}
			if test.wantCode == "" {
				if summary.Succeeded != 1 {
					t.Fatalf("summary=%+v", summary)
				}
				return
			}
			if double.failure.Code != test.wantCode || double.failure.Retryable != test.retry || double.cleanupErr != nil {
				t.Fatalf("failure=%+v cleanup=%v", double.failure, double.cleanupErr)
			}
		})
	}
}
