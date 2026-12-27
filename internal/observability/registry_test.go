package observability

import (
	"context"
	"errors"
	"github.com/prometheus/client_golang/prometheus"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	r, err := New("media")
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("scrape status %d", w.Code)
	}
	return w.Body.String()
}
func TestDisabledObservationsPreserveContext(t *testing.T) {
	ctx := context.Background()
	if WithRegistry(ctx, nil) != ctx {
		t.Fatal("nil registry changed context")
	}
	for _, ctx := range []context.Context{ctx, nil} {
		got, finish := Start(ctx, MediaInspect)
		if got != ctx {
			t.Fatal("disabled Start changed context")
		}
		finish(OK)
		finish(Failed)
		got, finish = Job(ctx, "media.inspect", time.Now())
		if got != ctx {
			t.Fatal("disabled Job changed context")
		}
		finish(OK)
		AddBytes(ctx, DAVRead, 100)
		ObserveDuration(ctx, DAVRead, time.Second, OK)
		ObserveNative(ctx, time.Second, time.Second, 0, nil)
	}
	if _, err := New("private-role"); err == nil {
		t.Fatal("unbounded role accepted")
	}
	//lint:ignore SA1012 Explicit nil-context no-op behavior is part of this API contract.
	if FromContext(nil) != nil {
		t.Fatal("nil context enabled")
	}
}
func TestConcurrentStagesFinishExactlyOnce(t *testing.T) {
	r := testRegistry(t)
	ctx := WithRegistry(context.Background(), r)
	var all sync.WaitGroup
	for range 40 {
		_, finish := Start(ctx, MediaDerivative)
		for range 3 {
			all.Go(func() { finish(OK) })
		}
	}
	all.Wait()
	families, err := r.gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var count uint64
	var inflight float64
	for _, family := range families {
		switch family.GetName() {
		case "carlina_stage_duration_seconds":
			for _, metric := range family.Metric {
				count += metric.GetHistogram().GetSampleCount()
			}
		case "carlina_stage_inflight":
			for _, metric := range family.Metric {
				inflight += metric.GetGauge().GetValue()
			}
		}
	}
	if count != 40 || inflight != 0 {
		t.Fatalf("completion count %d inflight %v", count, inflight)
	}
}
func TestClosedLabelsAndNativeParentDoNotExposePrivateValues(t *testing.T) {
	const canary = "private/path?secret=object-123"
	r := testRegistry(t)
	ctx := WithRegistry(context.Background(), r)
	parent, finish := Start(ctx, MediaDerivative)
	defer finish(OK)
	ObserveNative(parent, time.Second, 2*time.Second, time.Second, errors.New(canary))
	unknown, done := Start(ctx, Stage(canary))
	done(Outcome(canary))
	AddBytes(unknown, Stage(canary), 9)
	_, done = Job(ctx, canary, time.Now())
	done(OK)
	body := scrape(t, r)
	if !strings.Contains(body, "carlina_go_goroutines") || !strings.Contains(body, "carlina_process_cpu_seconds_total") {
		t.Fatal("prefixed runtime/process collectors missing")
	}
	if strings.Contains(body, canary) {
		t.Fatal("private value escaped closed labels")
	}
	for _, want := range []string{`stage="other"`, `kind="other"`, `outcome="other"`, `carlina_native_cpu_seconds_total{mode="user",role="media",stage="media_derivative"} 2`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing bounded observation %q", want)
		}
	}
}
func TestCancelledOutcomesAndEligibilityWait(t *testing.T) {
	r := testRegistry(t)
	ctx := WithRegistry(context.Background(), r)
	_, finish := Job(ctx, "media.inspect", time.Now().Add(-2*time.Second))
	finish(OutcomeForError(context.Canceled))
	finish(OK)
	_, finish = Job(ctx, "source.input", time.Now().Add(time.Hour))
	finish(Deferred)
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if OutcomeForError(err) != Cancelled {
			t.Fatal("cancellation not classified")
		}
	}
	if OutcomeForError(nil) != OK || OutcomeForError(errors.New("error")) != Failed {
		t.Fatal("wrong outcome")
	}
	families, err := r.gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	waits := map[string]float64{}
	for _, family := range families {
		if family.GetName() == "carlina_job_eligibility_wait_seconds" {
			for _, metric := range family.Metric {
				for _, label := range metric.Label {
					if label.GetName() == "kind" {
						waits[label.GetValue()] = metric.GetHistogram().GetSampleSum()
					}
				}
			}
		}
	}
	if waits["inspect"] < 2 || waits["inspect"] > 3 || waits["source_input"] != 0 {
		t.Fatalf("eligibility wait %v", waits)
	}
	if !strings.Contains(scrape(t, r), `outcome="cancelled"`) {
		t.Fatal("cancelled job missing")
	}
}
func TestMetricsHandlerMethodsAndQueries(t *testing.T) {
	r := testRegistry(t)
	for _, test := range []struct {
		method, path string
		status       int
	}{{"GET", "/metrics", 200}, {"POST", "/metrics", 405}, {"GET", "/metrics?private=canary", 400}} {
		w := httptest.NewRecorder()
		r.Handler().ServeHTTP(w, httptest.NewRequest(test.method, test.path, nil))
		if w.Code != test.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s status %d", test.method, test.path, w.Code)
		}
	}
}

type blockingCollector struct {
	entered chan struct{}
	release chan struct{}
	desc    *prometheus.Desc
}

func (collector blockingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- collector.desc }
func (collector blockingCollector) Collect(ch chan<- prometheus.Metric) {
	collector.entered <- struct{}{}
	<-collector.release
	ch <- prometheus.MustNewConstMetric(collector.desc, prometheus.GaugeValue, 1)
}
func TestMetricsScrapeConcurrencyAndTimeoutBounds(t *testing.T) {
	r := testRegistry(t)
	collector := blockingCollector{entered: make(chan struct{}, 2), release: make(chan struct{}), desc: prometheus.NewDesc("carlina_test_blocking", "Test-only bounded scrape witness.", nil, nil)}
	if err := r.registerer.Register(collector); err != nil {
		t.Fatal(err)
	}
	defer close(collector.release)
	handler := r.Handler()
	responses := make(chan int, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			responses <- w.Code
		}()
	}
	for range 2 {
		select {
		case <-collector.entered:
		case <-time.After(time.Second):
			t.Fatal("scrape did not enter collector")
		}
	}
	third := httptest.NewRecorder()
	handler.ServeHTTP(third, httptest.NewRequest("GET", "/metrics", nil))
	if third.Code != http.StatusServiceUnavailable {
		t.Fatalf("third scrape status %d", third.Code)
	}
	for range 2 {
		select {
		case status := <-responses:
			if status != http.StatusServiceUnavailable {
				t.Fatalf("timed scrape status %d", status)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("scrape timeout exceeded")
		}
	}
}
