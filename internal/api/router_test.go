package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
)

func TestHealthAndMetadataEndpoints(t *testing.T) {
	t.Parallel()

	handler := testHandler(t, readyProvider{report: readiness.Report{Status: "ready"}})
	tests := []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{path: "/api/v1/health/live", wantStatus: http.StatusOK, wantBody: `"status":"ok"`},
		{path: "/api/v1/health/ready", wantStatus: http.StatusOK, wantBody: `"status":"ready"`},
		{path: "/api/v1/version", wantStatus: http.StatusOK, wantBody: `"version":"0.0.0-test"`},
		{path: "/api/v1/config/public", wantStatus: http.StatusOK, wantBody: `"product_name":"Carlina Gallery"`},
	}

	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", response.Code, test.wantStatus, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), test.wantBody) {
				t.Errorf("body = %s, want containing %s", response.Body.String(), test.wantBody)
			}
			if response.Header().Get("X-Request-ID") == "" {
				t.Error("X-Request-ID is empty")
			}
			if response.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Error("security headers not set")
			}
			csp := response.Header().Get("Content-Security-Policy")
			if !strings.Contains(csp, "frame-ancestors 'none'") {
				t.Errorf("CSP = %q, want frame-ancestors protection", csp)
			}
			if strings.Contains(csp, "default-src") {
				t.Errorf("CSP = %q; resource policy must remain in SvelteKit's hash-based meta policy", csp)
			}
		})
	}
}

func TestReadinessFailureUsesServiceUnavailable(t *testing.T) {
	t.Parallel()

	report := readiness.Report{
		Status: "not_ready",
		Checks: []readiness.Check{{Name: "derivative_store", Status: "error"}},
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
	response := httptest.NewRecorder()
	testHandler(t, readyProvider{report: report}).ServeHTTP(response, request)

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
}

func TestWebHandlerServesAssetsAndSPAFallback(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "index.html"), []byte("<h1>Carlina</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "app.js"), []byte("export {}"), 0o600); err != nil {
		t.Fatal(err)
	}

	handler := New(Dependencies{
		Config:    config.Config{Environment: "test", WebDirectory: directory},
		Build:     buildinfo.New("test", "none", "unknown"),
		Readiness: readyProvider{report: readiness.Report{Status: "ready"}},
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	for _, requestedPath := range []string{"/", "/albums/summer", "/app.js"} {
		request := httptest.NewRequest(http.MethodGet, requestedPath, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body=%s", requestedPath, response.Code, response.Body.String())
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/setup?proof=must-not-enter-the-spa", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(response.Body.String(), `"code":"clean_setup_url_required"`) ||
		strings.Contains(response.Body.String(), "must-not-enter-the-spa") {
		t.Fatalf("queried setup status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
}

func TestUnknownAPIRouteReturnsJSONError(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodGet, "/api/v1/unknown", nil)
	response := httptest.NewRecorder()
	testHandler(t, readyProvider{report: readiness.Report{Status: "ready"}}).ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
}

type readyProvider struct {
	report readiness.Report
}

func (provider readyProvider) Check(context.Context) readiness.Report {
	return provider.report
}

func testHandler(t *testing.T, provider readiness.Provider) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config:    config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Build:     buildinfo.New("0.0.0-test", "test-commit", time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)),
		Readiness: provider,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC) },
	})
}
