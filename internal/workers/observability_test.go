package workers

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"golang.org/x/sync/semaphore"
)

func TestMediaDurableJobOutcomeUsesSummaryDelta(t *testing.T) {
	for _, test := range []struct {
		name      string
		after     MediaSummary
		resultErr error
		want      observability.Outcome
	}{
		{name: "retry is deferred", after: MediaSummary{Retried: 1}, want: observability.Deferred},
		{name: "dead is failed", after: MediaSummary{Dead: 1}, want: observability.Failed},
		{name: "cancelled state", after: MediaSummary{Cancelled: 1}, want: observability.Cancelled},
		{name: "success state", after: MediaSummary{Succeeded: 1}, want: observability.OK},
		{name: "propagated cancellation", resultErr: context.Canceled, want: observability.Cancelled},
		{name: "propagated failure", resultErr: errors.New("private error canary"), want: observability.Failed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := mediaJobOutcome(MediaSummary{}, test.after, test.resultErr); got != test.want {
				t.Fatalf("mediaJobOutcome() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestInspectionAdmissionCancellationBalancesMetrics(t *testing.T) {
	registry, err := observability.New("media")
	if err != nil {
		t.Fatal(err)
	}

	capacity := mediaruntime.InspectionDecodeReservationBytes
	inspectionBudget := semaphore.NewWeighted(capacity)
	if err := inspectionBudget.Acquire(context.Background(), capacity); err != nil {
		t.Fatalf("occupy inspection decode budget: %v", err)
	}
	defer inspectionBudget.Release(capacity)

	worker := &MediaWorker{
		inspectionBudget: inspectionBudget,
		options: MediaOptions{
			MaximumConcurrentJobs: 2,
			MaximumDecodeBytes:    capacity,
		},
	}
	baseContext, cancel := context.WithCancel(observability.WithRegistry(context.Background(), registry))
	defer cancel()
	waitContext := &inspectionAdmissionWaitContext{
		Context:     baseContext,
		waitEntered: make(chan struct{}),
	}
	result := make(chan error, 1)
	go func() {
		_, err := worker.reserveInspectionDecode(waitContext)
		result <- err
	}()

	select {
	case <-waitContext.waitEntered:
	case <-time.After(time.Second):
		t.Fatal("inspection admission did not wait on the occupied budget")
	}
	cancel()
	select {
	case err := <-result:
		if err != context.Canceled {
			t.Fatalf("reserveInspectionDecode() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("inspection admission did not finish after cancellation")
	}

	metrics := scrapeObservabilityMetrics(t, registry)
	if value := observabilityMetricValue(metrics, "carlina_stage_duration_seconds_count",
		`role="media"`, `stage="media_admission"`, `outcome="cancelled"`); value != "1" {
		t.Fatalf("cancelled admission duration missing:\n%s", metrics)
	}
	if value := observabilityMetricValue(metrics, "carlina_stage_inflight",
		`role="media"`, `stage="media_admission"`); value != "0" {
		t.Fatalf("admission inflight gauge did not return to zero:\n%s", metrics)
	}
}

func TestSourceRecordedRetryProducesDeferredClosedLabel(t *testing.T) {
	registry, err := observability.New("source")
	if err != nil {
		t.Fatal(err)
	}
	worker := &SourceWorker{jobs: &sourceJobRepositoryTestDouble{failState: jobs.StateQueued}}
	summary := SourceSummary{}
	job := jobs.Job{ID: "private-job-canary", Kind: "private.source.canary", AvailableAt: time.Now().Add(-time.Second)}
	if err := worker.process(observability.WithRegistry(context.Background(), registry), job, &summary); err != nil {
		t.Fatalf("process() = %v", err)
	}
	if summary.Retried != 1 {
		t.Fatalf("summary.Retried = %d, want 1", summary.Retried)
	}

	metrics := scrapeObservabilityMetrics(t, registry)
	if value := observabilityMetricValue(metrics, "carlina_job_duration_seconds_count",
		`role="source"`, `kind="other"`, `outcome="deferred"`); value != "1" {
		t.Fatalf("deferred job metric missing:\n%s", metrics)
	}
	if value := observabilityMetricValue(metrics, "carlina_job_inflight",
		`role="source"`, `kind="other"`); value != "0" {
		t.Fatalf("job inflight gauge did not return to zero:\n%s", metrics)
	}
	if strings.Contains(metrics, "private-job-canary") || strings.Contains(metrics, "private.source.canary") {
		t.Fatalf("private canary appeared in metrics:\n%s", metrics)
	}
}

func observabilityMetricValue(metrics, name string, labels ...string) string {
	for _, line := range strings.Split(metrics, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[0], name+"{") {
			continue
		}
		found := true
		for _, label := range labels {
			if !strings.Contains(fields[0], label) {
				found = false
				break
			}
		}
		if found {
			return fields[1]
		}
	}
	return ""
}

func scrapeObservabilityMetrics(t *testing.T, registry *observability.Registry) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/metrics", nil)
	registry.Handler().ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("metrics handler status = %d, want 200", recorder.Code)
	}
	return recorder.Body.String()
}
