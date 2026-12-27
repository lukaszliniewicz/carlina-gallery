package nextcloud

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

type delayedDAVReadCloser struct {
	data       []byte
	readErr    error
	closeErr   error
	delay      time.Duration
	read       bool
	closeCalls int
	readStart  chan struct{}
	startOnce  sync.Once
}

func (body *delayedDAVReadCloser) Read(buffer []byte) (int, error) {
	body.startOnce.Do(func() {
		if body.readStart != nil {
			close(body.readStart)
		}
	})
	time.Sleep(body.delay)
	if body.read {
		return 0, io.EOF
	}
	body.read = true
	return copy(buffer, body.data), body.readErr
}

func (body *delayedDAVReadCloser) Close() error {
	body.closeCalls++
	return body.closeErr
}

func TestObservedDAVBodyCountsPartialFailedReadAndClosesOnce(t *testing.T) {
	registry, err := observability.New("source")
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("private-dav-read-canary")
	closeErr := errors.New("private-dav-close-canary")
	original := &delayedDAVReadCloser{
		data: []byte("partial"), readErr: readErr, closeErr: closeErr, delay: 25 * time.Millisecond,
		readStart: make(chan struct{}),
	}
	body := observedDAVBody(observability.WithRegistry(context.Background(), registry), original, int64(len(original.data)))
	buffer := make([]byte, 64)
	type readResult struct {
		count int
		err   error
	}
	readComplete := make(chan readResult, 1)
	go func() {
		count, err := body.Read(buffer)
		readComplete <- readResult{count: count, err: err}
	}()
	<-original.readStart
	closeComplete := make(chan error, 1)
	go func() { closeComplete <- body.Close() }()
	read := <-readComplete
	count, gotErr := read.count, read.err
	if count != len(original.data) || gotErr != readErr || string(buffer[:count]) != "partial" {
		t.Fatalf("Read() = (%d, %q, %v), want partial bytes and original error", count, buffer[:count], gotErr)
	}
	if gotErr := <-closeComplete; gotErr != closeErr {
		t.Fatalf("first Close() = %v, want original close error", gotErr)
	}
	if gotErr := body.Close(); gotErr != closeErr {
		t.Fatalf("second Close() = %v, want preserved close error", gotErr)
	}
	if original.closeCalls != 1 {
		t.Fatalf("underlying Close calls = %d, want 1", original.closeCalls)
	}

	metrics := scrapeDAVObservabilityMetrics(t, registry)
	if value := davObservabilityMetricValue(metrics, "carlina_stage_bytes_total",
		`role="source"`, `stage="dav_read"`); value != "7" {
		t.Fatalf("partial byte count missing:\n%s", metrics)
	}
	if value := davObservabilityMetricValue(metrics, "carlina_stage_duration_seconds_count",
		`role="source"`, `stage="dav_read"`, `outcome="failed"`); value != "1" {
		t.Fatalf("failed read duration missing:\n%s", metrics)
	}
	readDurationText := davObservabilityMetricValue(metrics, "carlina_stage_duration_seconds_sum",
		`role="source"`, `stage="dav_read"`, `outcome="failed"`)
	readDuration, err := strconv.ParseFloat(readDurationText, 64)
	if err != nil {
		t.Fatalf("parse DAV read duration %q: %v", readDurationText, err)
	}
	if readDuration < 0.01 {
		t.Fatalf("observed DAV read duration = %f, want at least 0.01s", readDuration)
	}
	for _, canary := range []string{"private-dav-read-canary", "private-dav-close-canary", "partial"} {
		if strings.Contains(metrics, canary) {
			t.Fatalf("private response data appeared in metrics (%q):\n%s", canary, metrics)
		}
	}
}

func TestObservedDAVBodyWithoutRegistryPreservesOriginalReadAndClose(t *testing.T) {
	readErr := errors.New("private-read-error")
	closeErr := errors.New("private-close-error")
	original := &delayedDAVReadCloser{data: []byte("source"), readErr: readErr, closeErr: closeErr}
	body := observedDAVBody(context.Background(), original, int64(len(original.data)))
	if body != original {
		t.Fatal("body was wrapped without an observability registry")
	}
	buffer := make([]byte, 16)
	count, gotErr := body.Read(buffer)
	if count != len(original.data) || gotErr != readErr || string(buffer[:count]) != "source" {
		t.Fatalf("Read() = (%d, %q, %v), want original bytes and error", count, buffer[:count], gotErr)
	}
	if gotErr := body.Close(); gotErr != closeErr {
		t.Fatalf("Close() = %v, want original close error", gotErr)
	}
	if original.closeCalls != 1 {
		t.Fatalf("underlying Close calls = %d, want 1", original.closeCalls)
	}
}

func TestObservedDAVBodyCompletionAndEarlyAbandonment(t *testing.T) {
	for _, test := range []struct {
		name          string
		expectedBytes int64
		wantOutcome   string
	}{
		{name: "exact content length without EOF", expectedBytes: 6, wantOutcome: "ok"},
		{name: "early consumer close", expectedBytes: 8, wantOutcome: "deferred"},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry, err := observability.New("source")
			if err != nil {
				t.Fatal(err)
			}
			original := &delayedDAVReadCloser{data: []byte("source")}
			body := observedDAVBody(observability.WithRegistry(context.Background(), registry), original, test.expectedBytes)
			buffer := make([]byte, len(original.data))
			count, err := body.Read(buffer)
			if err != nil || count != len(original.data) {
				t.Fatalf("Read() = (%d, %v), want complete source bytes without EOF", count, err)
			}
			if err := body.Close(); err != nil {
				t.Fatalf("Close() = %v", err)
			}
			metrics := scrapeDAVObservabilityMetrics(t, registry)
			if value := davObservabilityMetricValue(metrics, "carlina_stage_duration_seconds_count",
				`role="source"`, `stage="dav_read"`, `outcome="`+test.wantOutcome+`"`); value != "1" {
				t.Fatalf("DAV read outcome %q missing:\n%s", test.wantOutcome, metrics)
			}
		})
	}
}

func TestOpenDAVFileObservesHeadersAndBodyWithoutPrivateLabels(t *testing.T) {
	const (
		userID  = "private-user-canary"
		login   = "private-login-canary"
		path    = "/Private-Original-Canary.jpg"
		etag    = `"private-etag-canary"`
		content = "source"
	)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("ETag", etag)
		writer.Header().Set("Content-Type", "image/jpeg")
		writer.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = io.WriteString(writer, content)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := observability.New("source")
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.OpenDAVFile(observability.WithRegistry(context.Background(), registry), userID, login,
		[]byte("private-password-canary-long-enough"), DAVFileRequest{
			Method: "GET", Path: path, ExpectedETag: etag, ExpectedBytes: int64(len(content)),
		})
	if err != nil {
		t.Fatalf("OpenDAVFile() = %v", err)
	}
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
	if string(read) != content {
		t.Fatalf("response body = %q, want %q", read, content)
	}

	metrics := scrapeDAVObservabilityMetrics(t, registry)
	if value := davObservabilityMetricValue(metrics, "carlina_stage_duration_seconds_count",
		`role="source"`, `stage="source_fetch_headers"`, `outcome="ok"`); value != "1" {
		t.Fatalf("header validation duration missing:\n%s", metrics)
	}
	if value := davObservabilityMetricValue(metrics, "carlina_stage_duration_seconds_count",
		`role="source"`, `stage="dav_read"`, `outcome="ok"`); value != "1" {
		t.Fatalf("successful DAV read duration missing:\n%s", metrics)
	}
	if value := davObservabilityMetricValue(metrics, "carlina_stage_bytes_total",
		`role="source"`, `stage="dav_read"`); value != strconv.Itoa(len(content)) {
		t.Fatalf("DAV read byte count = %q, want %d:\n%s", value, len(content), metrics)
	}
	for _, canary := range []string{userID, login, path, etag, "private-password-canary-long-enough"} {
		if strings.Contains(metrics, canary) {
			t.Fatalf("private request data appeared in metrics (%q):\n%s", canary, metrics)
		}
	}
}

func scrapeDAVObservabilityMetrics(t *testing.T, registry *observability.Registry) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/metrics", nil)
	registry.Handler().ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("metrics handler status = %d, want 200", recorder.Code)
	}
	return recorder.Body.String()
}

func davObservabilityMetricValue(metrics, name string, labels ...string) string {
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
