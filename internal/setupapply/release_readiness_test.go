package setupapply

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const candidateReadinessTestRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var candidateReadinessTestNow = time.Date(2026, time.August, 12, 12, 0, 0, 0, time.UTC)

func TestObserveCandidateReadinessFixedLoopbackSuccessAndRepeat(t *testing.T) {
	var mu sync.Mutex
	requests := make(map[string]int)
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.Header.Get("Accept") != "application/json" || request.Header.Get("Authorization") != "" ||
			request.Header.Get("Cookie") != "" || len(request.Cookies()) != 0 {
			t.Errorf("unexpected request method=%q headers=%v cookies=%v", request.Method, request.Header, request.Cookies())
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests[request.URL.Path]++
		mu.Unlock()
		writer.Header().Add("Set-Cookie", "test-only=must-not-return")
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			_, _ = writer.Write([]byte(health))
		case candidateReadinessVersionPath:
			_, _ = writer.Write([]byte(version))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	plan := candidateReadinessTestPlan(t, server.URL)
	config := candidateReadinessTestConfig(server.Client(), candidateReadinessTestNow)
	for attempt := 0; attempt < 2; attempt++ {
		result, err := observeCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision, config)
		if err != nil || result != (CandidateReadinessResult{Status: CandidateReadinessStatusReady}) {
			t.Fatalf("attempt %d result=%#v err=%v", attempt, result, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests[candidateReadinessHealthPath] != 2 || requests[candidateReadinessVersionPath] != 2 || len(requests) != 2 {
		t.Fatalf("requests=%v", requests)
	}
}

func TestObserveInstalledReadinessUsesExactSealedDocumentAndRevision(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	server := httptest.NewServer(candidateReadinessResponseHandler(health, version))
	defer server.Close()
	plan := candidateReadinessTestPlan(t, server.URL)
	result, err := observeInstalledReadiness(context.Background(), plan.Authority.Installation, candidateReadinessTestRevision, candidateReadinessTestConfig(server.Client(), candidateReadinessTestNow))
	if err != nil || result.Status != CandidateReadinessStatusReady {
		t.Fatalf("installed readiness result=%#v error=%v", result, err)
	}
	invalid := plan.Authority.Installation
	invalid.CurrentReleaseLink = "/private/current"
	if _, err := observeInstalledReadiness(context.Background(), invalid, candidateReadinessTestRevision, candidateReadinessTestConfig(candidateReadinessDoFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("HTTP ran for invalid installed authority")
		return nil, nil
	}), candidateReadinessTestNow)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid installed authority error=%v", err)
	}
	if _, err := observeInstalledReadiness(context.Background(), plan.Authority.Installation, "private revision", candidateReadinessTestConfig(candidateReadinessDoFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("HTTP ran for invalid revision")
		return nil, nil
	}), candidateReadinessTestNow)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid selected revision error=%v", err)
	}
}

func TestObserveCandidateReadinessRetriesTransientStartupUnavailability(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	var healthCalls, versionCalls atomic.Int32
	client := candidateReadinessDoFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			if healthCalls.Add(1) == 1 {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}
			return candidateReadinessTestHTTPResponse(health), nil
		case candidateReadinessVersionPath:
			versionCalls.Add(1)
			return candidateReadinessTestHTTPResponse(version), nil
		default:
			t.Fatalf("unexpected endpoint %q", request.URL.Path)
			return nil, nil
		}
	})
	config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
	config.retryInterval = time.Millisecond
	result, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config)
	if err != nil || result != (CandidateReadinessResult{Status: CandidateReadinessStatusReady}) {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if healthCalls.Load() != 2 || versionCalls.Load() != 1 {
		t.Fatalf("health_calls=%d version_calls=%d", healthCalls.Load(), versionCalls.Load())
	}
}

func TestObserveCandidateReadinessRetriesNotReadyHealthStatus(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	notReady := strings.Replace(health, `"status":"ready"`, `"status":"not_ready"`, 1)
	var healthCalls, versionCalls atomic.Int32
	client := candidateReadinessDoFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			if healthCalls.Add(1) == 1 {
				return candidateReadinessTestHTTPResponse(notReady), nil
			}
			return candidateReadinessTestHTTPResponse(health), nil
		case candidateReadinessVersionPath:
			versionCalls.Add(1)
			return candidateReadinessTestHTTPResponse(version), nil
		default:
			t.Fatalf("unexpected endpoint %q", request.URL.Path)
			return nil, nil
		}
	})
	config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
	config.retryInterval = time.Millisecond
	result, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config)
	if err != nil || result != (CandidateReadinessResult{Status: CandidateReadinessStatusReady}) {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if healthCalls.Load() != 2 || versionCalls.Load() != 1 {
		t.Fatalf("health_calls=%d version_calls=%d", healthCalls.Load(), versionCalls.Load())
	}
}

func TestObserveCandidateReadinessRetriesServiceUnavailableHealthResponse(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	var healthCalls, versionCalls atomic.Int32
	client := candidateReadinessDoFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			if healthCalls.Add(1) == 1 {
				return candidateReadinessTestHTTPResponseWithStatus(http.StatusServiceUnavailable, `{"code":"readiness_unavailable"}`), nil
			}
			return candidateReadinessTestHTTPResponse(health), nil
		case candidateReadinessVersionPath:
			versionCalls.Add(1)
			return candidateReadinessTestHTTPResponse(version), nil
		default:
			t.Fatalf("unexpected endpoint %q", request.URL.Path)
			return nil, nil
		}
	})
	config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
	config.retryInterval = time.Millisecond
	result, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config)
	if err != nil || result != (CandidateReadinessResult{Status: CandidateReadinessStatusReady}) {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if healthCalls.Load() != 2 || versionCalls.Load() != 1 {
		t.Fatalf("health_calls=%d version_calls=%d", healthCalls.Load(), versionCalls.Load())
	}
}

func TestObserveCandidateReadinessStopsRetryingAtTimeoutOrCancellation(t *testing.T) {
	t.Run("overall timeout", func(t *testing.T) {
		var calls atomic.Int32
		client := candidateReadinessDoFunc(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-request.Context().Done()
			return nil, request.Context().Err()
		})
		config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
		config.requestTimeout = 5 * time.Millisecond
		config.overallTimeout = 30 * time.Millisecond
		config.retryInterval = time.Millisecond
		if _, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("error=%v", err)
		}
		if calls.Load() < 2 {
			t.Fatalf("calls=%d, want at least 2", calls.Load())
		}
	})

	t.Run("parent cancellation", func(t *testing.T) {
		context, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		client := candidateReadinessDoFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			cancel()
			return nil, errors.New("connection refused")
		})
		config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
		config.retryInterval = time.Millisecond
		if _, err := observeCandidateReadiness(context, candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("error=%v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls=%d, want one cancelled attempt", calls.Load())
		}
	})
}

func TestObserveCandidateReadinessDoesNotRetryConflict(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, strings.Repeat("b", 40))
	var healthCalls, versionCalls atomic.Int32
	client := candidateReadinessDoFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			healthCalls.Add(1)
			return candidateReadinessTestHTTPResponse(health), nil
		case candidateReadinessVersionPath:
			versionCalls.Add(1)
			return candidateReadinessTestHTTPResponse(version), nil
		default:
			t.Fatalf("unexpected endpoint %q", request.URL.Path)
			return nil, nil
		}
	})
	config := candidateReadinessTestConfig(client, candidateReadinessTestNow)
	config.retryInterval = time.Millisecond
	result, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, "http://127.0.0.1:8088"), candidateReadinessTestRevision, config)
	if result != (CandidateReadinessResult{}) || !errors.Is(err, ErrConflict) {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if healthCalls.Load() != 1 || versionCalls.Load() != 1 {
		t.Fatalf("health_calls=%d version_calls=%d", healthCalls.Load(), versionCalls.Load())
	}
}

func TestObserveCandidateReadinessIPv6Loopback(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	server := httptest.NewUnstartedServer(candidateReadinessResponseHandler(health, version))
	server.Listener = listener
	server.Start()
	defer server.Close()

	plan := candidateReadinessTestPlan(t, server.URL)
	result, err := observeCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision, candidateReadinessTestConfig(server.Client(), candidateReadinessTestNow))
	if err != nil || result.Status != CandidateReadinessStatusReady {
		t.Fatalf("IPv6 result=%#v err=%v", result, err)
	}
}

func TestObserveCandidateReadinessFreshnessUsesHealthReceiptTime(t *testing.T) {
	start := candidateReadinessTestNow
	observedAt := start.Add(2 * time.Second)
	clock := &candidateReadinessTestClock{value: start}
	health, version := candidateReadinessTestBodies(observedAt, candidateReadinessTestRevision)
	healthStarted := make(chan struct{})
	allowHealthResponse := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			close(healthStarted)
			<-allowHealthResponse
			_, _ = writer.Write([]byte(health))
		case candidateReadinessVersionPath:
			_, _ = writer.Write([]byte(version))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	plan := candidateReadinessTestPlan(t, server.URL)
	config := candidateReadinessTestConfig(server.Client(), start)
	config.now = clock.Now
	resultChannel := make(chan struct {
		result CandidateReadinessResult
		err    error
	}, 1)
	go func() {
		result, err := observeCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision, config)
		resultChannel <- struct {
			result CandidateReadinessResult
			err    error
		}{result: result, err: err}
	}()
	<-healthStarted
	clock.Set(observedAt)
	close(allowHealthResponse)
	select {
	case outcome := <-resultChannel:
		if outcome.err != nil || outcome.result.Status != CandidateReadinessStatusReady {
			t.Fatalf("delayed health result=%#v err=%v", outcome.result, outcome.err)
		}
	case <-time.After(time.Second):
		t.Fatal("delayed health request did not finish within its configured timeout")
	}
}

func TestObserveCandidateReadinessClockFailsClosed(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	server := httptest.NewServer(candidateReadinessResponseHandler(health, version))
	defer server.Close()
	plan := candidateReadinessTestPlan(t, server.URL)
	for _, test := range []struct {
		name string
		now  func() time.Time
	}{
		{name: "zero", now: func() time.Time { return time.Time{} }},
		{name: "backward", now: candidateReadinessBackwardClock(candidateReadinessTestNow)},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := candidateReadinessTestConfig(server.Client(), candidateReadinessTestNow)
			config.now = test.now
			if _, err := observeCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision, config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("clock error=%v", err)
			}
		})
	}
}

func TestObserveCandidateReadinessRejectsInvalidPlanAndRevisionBeforeHTTP(t *testing.T) {
	plan := candidateReadinessTestPlan(t, "http://127.0.0.1:8088")
	config := candidateReadinessTestConfig(candidateReadinessDoFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("HTTP must not run for invalid input")
		return nil, nil
	}), candidateReadinessTestNow)
	for _, test := range []struct {
		name     string
		listen   string
		revision string
	}{
		{name: "nonloopback", listen: "http://192.0.2.10:8088", revision: candidateReadinessTestRevision},
		{name: "hostname", listen: "http://localhost:8088", revision: candidateReadinessTestRevision},
		{name: "https", listen: "https://127.0.0.1:8088", revision: candidateReadinessTestRevision},
		{name: "path", listen: "http://127.0.0.1:8088/path", revision: candidateReadinessTestRevision},
		{name: "query", listen: "http://127.0.0.1:8088?x=1", revision: candidateReadinessTestRevision},
		{name: "userinfo", listen: "http://name@127.0.0.1:8088", revision: candidateReadinessTestRevision},
		{name: "default port", listen: "http://127.0.0.1:80", revision: candidateReadinessTestRevision},
		{name: "bad revision", listen: "http://127.0.0.1:8088", revision: "not-a-full-revision"},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := candidateReadinessPlanWithListen(t, plan, test.listen)
			if _, err := observeCandidateReadiness(context.Background(), candidate, test.revision, config); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestObserveCandidateReadinessIgnoresProxyEnvironment(t *testing.T) {
	health, version := candidateReadinessTestBodies(time.Now().UTC(), candidateReadinessTestRevision)
	server := httptest.NewServer(candidateReadinessResponseHandler(health, version))
	defer server.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	plan := candidateReadinessTestPlan(t, server.URL)
	if result, err := ObserveCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision); err != nil || result.Status != CandidateReadinessStatusReady {
		t.Fatalf("proxy-free result=%#v err=%v", result, err)
	}
}

func TestObserveCandidateReadinessRefusesRedirectAndTimeoutOrCancellation(t *testing.T) {
	var redirected atomic.Bool
	redirectServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == candidateReadinessVersionPath {
			redirected.Store(true)
		}
		http.Redirect(writer, request, candidateReadinessVersionPath, http.StatusFound)
	}))
	defer redirectServer.Close()
	plan := candidateReadinessTestPlan(t, redirectServer.URL)
	if _, err := ObserveCandidateReadiness(context.Background(), plan, candidateReadinessTestRevision); !errors.Is(err, ErrUnavailable) || redirected.Load() {
		t.Fatalf("redirect error=%v version_requested=%v", err, redirected.Load())
	}

	slowServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	defer slowServer.Close()
	timeoutConfig := candidateReadinessTestConfig(slowServer.Client(), candidateReadinessTestNow)
	timeoutConfig.requestTimeout = 10 * time.Millisecond
	timeoutConfig.overallTimeout = 100 * time.Millisecond
	timeoutConfig.retryInterval = time.Millisecond
	if _, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, slowServer.URL), candidateReadinessTestRevision, timeoutConfig); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("timeout error=%v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := observeCandidateReadiness(cancelled, plan, candidateReadinessTestRevision, candidateReadinessTestConfig(redirectServer.Client(), candidateReadinessTestNow)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancel error=%v", err)
	}
}

func TestObserveCandidateReadinessRejectsResponseFailures(t *testing.T) {
	health, version := candidateReadinessTestBodies(candidateReadinessTestNow, candidateReadinessTestRevision)
	oversized := strings.Repeat("x", int(maximumCandidateReadinessResponseBytes)+1)
	for _, test := range []struct {
		name    string
		health  string
		version string
		status  int
		want    error
	}{
		{name: "health status", health: health, version: version, status: http.StatusServiceUnavailable, want: ErrUnavailable},
		{name: "oversized health", health: oversized, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "malformed health", health: "{", version: version, status: http.StatusOK, want: ErrConflict},
		{name: "non JSON health", health: "not-json", version: version, status: http.StatusOK, want: ErrConflict},
		{name: "trailing health", health: health + "{}", version: version, status: http.StatusOK, want: ErrConflict},
		{name: "unknown health field", health: strings.Replace(health, "}", ",\"private\":true}", 1), version: version, status: http.StatusOK, want: ErrConflict},
		{name: "duplicate health field", health: strings.Replace(health, "{", "{\"status\":\"ready\",", 1), version: version, status: http.StatusOK, want: ErrConflict},
		{name: "missing health field", health: `{"status":"ready","checks":[{"name":"database","status":"ok"},{"name":"derivative_store","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "missing health check", health: `{"status":"ready","checked_at":"2026-08-12T12:00:00Z","checks":[{"name":"database","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "unknown health check", health: `{"status":"ready","checked_at":"2026-08-12T12:00:00Z","checks":[{"name":"derivative_store","status":"ok"},{"name":"other","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "duplicate health check", health: `{"status":"ready","checked_at":"2026-08-12T12:00:00Z","checks":[{"name":"database","status":"ok"},{"name":"database","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "health check message", health: `{"status":"ready","checked_at":"2026-08-12T12:00:00Z","checks":[{"name":"database","status":"ok","message":"private"},{"name":"derivative_store","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "health check not ok", health: `{"status":"ready","checked_at":"2026-08-12T12:00:00Z","checks":[{"name":"database","status":"error"},{"name":"derivative_store","status":"ok"}]}`, version: version, status: http.StatusOK, want: ErrConflict},
		{name: "not ready", health: strings.Replace(health, `"status":"ready"`, `"status":"not_ready"`, 1), version: version, status: http.StatusOK, want: ErrUnavailable},
		{name: "non UTC timestamp", health: strings.Replace(health, "2026-08-12T12:00:00Z", "2026-08-12T13:00:00+01:00", 1), version: version, status: http.StatusOK, want: ErrConflict},
		{name: "stale timestamp", health: strings.Replace(health, "2026-08-12T12:00:00Z", "2026-08-12T11:59:49Z", 1), version: version, status: http.StatusOK, want: ErrConflict},
		{name: "future timestamp", health: strings.Replace(health, "2026-08-12T12:00:00Z", "2026-08-12T12:00:02Z", 1), version: version, status: http.StatusOK, want: ErrConflict},
		{name: "wrong version commit", health: health, version: strings.Replace(version, candidateReadinessTestRevision, strings.Repeat("b", 40), 1), status: http.StatusOK, want: ErrConflict},
		{name: "wrong version name", health: health, version: strings.Replace(version, "carlina-gallery", "other", 1), status: http.StatusOK, want: ErrConflict},
		{name: "unknown version field", health: health, version: strings.Replace(version, "}", ",\"private\":true}", 1), status: http.StatusOK, want: ErrConflict},
		{name: "missing version field", health: health, version: `{"name":"carlina-gallery","version":"test","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, status: http.StatusOK, want: ErrConflict},
		{name: "trailing version", health: health, version: version + "{}", status: http.StatusOK, want: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if test.status != http.StatusOK {
					writer.WriteHeader(test.status)
					return
				}
				switch request.URL.Path {
				case candidateReadinessHealthPath:
					_, _ = writer.Write([]byte(test.health))
				case candidateReadinessVersionPath:
					_, _ = writer.Write([]byte(test.version))
				default:
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			config := candidateReadinessTestConfig(server.Client(), candidateReadinessTestNow)
			config.requestTimeout = 10 * time.Millisecond
			config.overallTimeout = 30 * time.Millisecond
			config.retryInterval = time.Millisecond
			result, err := observeCandidateReadiness(context.Background(), candidateReadinessTestPlan(t, server.URL), candidateReadinessTestRevision, config)
			if result != (CandidateReadinessResult{}) || !errors.Is(err, test.want) {
				t.Fatalf("result=%#v error=%v want=%v", result, err, test.want)
			}
		})
	}
}

func candidateReadinessResponseHandler(health, version string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case candidateReadinessHealthPath:
			_, _ = writer.Write([]byte(health))
		case candidateReadinessVersionPath:
			_, _ = writer.Write([]byte(version))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	})
}

func candidateReadinessTestHTTPResponse(body string) *http.Response {
	return candidateReadinessTestHTTPResponseWithStatus(http.StatusOK, body)
}

func candidateReadinessTestHTTPResponseWithStatus(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func candidateReadinessTestBodies(checkedAt time.Time, revision string) (string, string) {
	health := fmt.Sprintf(`{"status":"ready","checked_at":%q,"checks":[{"name":"derivative_store","status":"ok"},{"name":"database","status":"ok"}]}`,
		checkedAt.UTC().Format(time.RFC3339Nano))
	version := fmt.Sprintf(`{"name":"carlina-gallery","version":"test","commit":%q,"build_time":"2026-08-12T12:00:00Z"}`, revision)
	return health, version
}

func candidateReadinessTestPlan(t *testing.T, listenOrigin string) InitialPlan {
	t.Helper()
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin: "https://gallery.example.test", ListenOrigin: listenOrigin, AllowedNextcloudOrigins: []string{},
		ReleaseTrustKeyID: "release-test", ActiveKeyID: "active-key-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func candidateReadinessPlanWithListen(t *testing.T, plan InitialPlan, listenOrigin string) InitialPlan {
	t.Helper()
	document := plan.Authority.Installation
	document.ListenOrigin = listenOrigin
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		// A document seal rejecting the hostile origin still means the observer
		// has no valid sealed authority; preserve that condition for its API.
		document.Digest = ""
		plan.Authority.Installation = document
		return plan
	}
	plan.Authority.Installation = sealed
	return plan
}

func candidateReadinessTestConfig(client candidateReadinessHTTPClient, now time.Time) candidateReadinessConfig {
	return candidateReadinessConfig{
		client:          client,
		now:             func() time.Time { return now },
		overallTimeout:  candidateReadinessOverallTimeout,
		requestTimeout:  candidateReadinessRequestTimeout,
		retryInterval:   candidateReadinessRetryInterval,
		futureSkew:      candidateReadinessFutureSkew,
		maximumResponse: maximumCandidateReadinessResponseBytes,
	}
}

type candidateReadinessDoFunc func(*http.Request) (*http.Response, error)

func (function candidateReadinessDoFunc) Do(request *http.Request) (*http.Response, error) {
	return function(request)
}

type candidateReadinessTestClock struct {
	mu    sync.Mutex
	value time.Time
}

func (clock *candidateReadinessTestClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.value
}

func (clock *candidateReadinessTestClock) Set(value time.Time) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.value = value
}

func candidateReadinessBackwardClock(start time.Time) func() time.Time {
	calls := 0
	return func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		return start.Add(-time.Second)
	}
}
