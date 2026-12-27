package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

func TestMapConfigurationRequiresDatabaseAuthorityOutsideFixture(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	handler := New(Dependencies{
		Config: config.Config{Environment: "production", WebDirectory: t.TempDir(), MapProfile: "open-vector"},
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"code":"maps_unavailable"`) {
		t.Fatalf("nil map runtime status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if strings.Contains(response.Body.String(), "database") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("map authority failure leaked private detail: body=%s logs=%s", response.Body.String(), logs.String())
	}
}

func TestMapConfigurationRepositoryErrorFailsClosed(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	handler := New(Dependencies{
		Config:     config.Config{Environment: "production", WebDirectory: t.TempDir()},
		MapRuntime: stubMapRuntime{err: errors.New("secret database password")},
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"maps_unavailable"`) {
		t.Fatalf("map runtime error status=%d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "secret") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("map runtime error leaked private detail: body=%s logs=%s", response.Body.String(), logs.String())
	}
}

func TestMapConfigurationIsDisabledByDefault(t *testing.T) {
	t.Parallel()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil)
	handler := New(Dependencies{
		Config:     config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Readiness:  readyProvider{},
		MapRuntime: stubMapRuntime{public: mapruntime.PublicConfig{Profile: mapruntime.ProfileDisabled}},
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"enabled":false`) ||
		strings.Contains(response.Body.String(), `"profile"`) ||
		!strings.Contains(response.Body.String(), `"version":"6.4.1"`) {
		t.Fatalf("map config status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestOpenVectorMapProfileProjectsOnlySafeConfiguration(t *testing.T) {
	t.Parallel()
	bounds := [4]float64{14, 48, 25, 55}
	minZoom, maxZoom := 3.0, 18.0
	handler := New(Dependencies{
		Config: config.Config{
			Environment: "production", WebDirectory: t.TempDir(), MapProfile: "open-vector",
			MapOpenVector: &config.OpenVectorMapConfig{
				StylePath: "/maps/stale/style.json", Attribution: "Stale process configuration",
				AttributionURL: "https://stale.example.test/credits", Center: [2]float64{1, 2},
				InitialZoom: 2, Bounds: nil, MinZoom: nil, MaxZoom: nil,
			},
		},
		MapRuntime: stubMapRuntime{public: mapruntime.PublicConfig{
			Enabled: true, Profile: mapruntime.ProfileOpenVector,
			OpenVector: &config.OpenVectorMapConfig{
				StylePath: "/maps/open/style.json", Attribution: "Open data contributors",
				AttributionURL: "https://example.test/credits", Center: [2]float64{19.5, 50.1},
				InitialZoom: 6.5, Bounds: &bounds, MinZoom: &minZoom, MaxZoom: &maxZoom,
			},
		}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	var payload struct {
		Enabled bool `json:"enabled"`
		Profile *struct {
			ID             string      `json:"id"`
			StyleURL       string      `json:"style_url"`
			Attribution    string      `json:"attribution"`
			AttributionURL string      `json:"attribution_url"`
			Center         [2]float64  `json:"center"`
			InitialZoom    float64     `json:"initial_zoom"`
			Bounds         *[4]float64 `json:"bounds"`
			MinZoom        *float64    `json:"min_zoom"`
			MaxZoom        *float64    `json:"max_zoom"`
			Vector         bool        `json:"vector"`
			Satellite      bool        `json:"satellite"`
			Hybrid         bool        `json:"hybrid"`
			External       bool        `json:"external_requests"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	profile := payload.Profile
	if !payload.Enabled || profile == nil || profile.ID != "open-vector" || profile.StyleURL != "/maps/open/style.json" ||
		profile.Attribution != "Open data contributors" || profile.AttributionURL != "https://example.test/credits" ||
		profile.Center != [2]float64{19.5, 50.1} || profile.InitialZoom != 6.5 || profile.Bounds == nil || *profile.Bounds != bounds ||
		profile.MinZoom == nil || *profile.MinZoom != minZoom || profile.MaxZoom == nil || *profile.MaxZoom != maxZoom ||
		!profile.Vector || profile.Satellite || profile.Hybrid || profile.External {
		t.Fatalf("unexpected open-vector projection: %+v", profile)
	}
	if strings.Contains(response.Body.String(), "example.invalid") || strings.Contains(response.Body.String(), "token") {
		t.Fatalf("unexpected private configuration in projection: %s", response.Body.String())
	}

	styleResponse := httptest.NewRecorder()
	handler.ServeHTTP(styleResponse, httptest.NewRequest(http.MethodGet, "/api/v1/maps/style", nil))
	if styleResponse.Code != http.StatusNotFound {
		t.Fatalf("open-vector style endpoint status=%d body=%s", styleResponse.Code, styleResponse.Body.String())
	}
}

func TestOpenVectorMapProfileWithoutParsedConfigFailsClosed(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir(), MapProfile: "open-vector"},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"maps_unavailable"`) || strings.Contains(response.Body.String(), `"profile"`) {
		t.Fatalf("unsafe open-vector projection status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestLocalFixtureMapProfileIsSelfContained(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir(), MapProfile: "local-fixture"},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	for _, path := range []string{"/api/v1/maps/config", "/api/v1/maps/style"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "http://") || strings.Contains(response.Body.String(), "https://") {
			t.Fatalf("GET %s contains an external origin: %s", path, response.Body.String())
		}
		if path == "/api/v1/maps/config" && response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s cache=%q, want no-store", path, response.Header().Get("Cache-Control"))
		}
	}
}

func TestLocalFixtureMapProfileFailsClosedOutsideDevelopment(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{
		Config: config.Config{Environment: "production", WebDirectory: t.TempDir(), MapProfile: "local-fixture"},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"maps_unavailable"`) || strings.Contains(response.Body.String(), "local-fixture") {
		t.Fatalf("production fixture status=%d body=%s", response.Code, response.Body.String())
	}

	styleResponse := httptest.NewRecorder()
	handler.ServeHTTP(styleResponse, httptest.NewRequest(http.MethodGet, "/api/v1/maps/style", nil))
	if styleResponse.Code != http.StatusNotFound {
		t.Fatalf("production fixture style status=%d body=%s", styleResponse.Code, styleResponse.Body.String())
	}
}

func TestOpenVectorMapProfileWithInvalidFactsFailsClosed(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{
		Config: config.Config{
			Environment: "production", WebDirectory: t.TempDir(), MapProfile: "open-vector",
			MapOpenVector: &config.OpenVectorMapConfig{
				StylePath: "/maps/../unsafe.json", Attribution: "Open data contributors",
				Center: [2]float64{19.5, 50.1}, InitialZoom: 4,
			},
		},
		MapRuntime: stubMapRuntime{public: mapruntime.PublicConfig{
			Enabled: true, Profile: mapruntime.ProfileOpenVector,
			OpenVector: &config.OpenVectorMapConfig{StylePath: "/maps/../unsafe.json", Attribution: "Open data contributors", Center: [2]float64{19.5, 50.1}, InitialZoom: 4},
		}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/maps/config", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"maps_unavailable"`) || strings.Contains(response.Body.String(), "unsafe") {
		t.Fatalf("invalid open-vector projection status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAuthorizedMapViewport(t *testing.T) {
	t.Parallel()
	service := &stubViewportService{viewport: places.Viewport{
		Type: "FeatureCollection", ContractVersion: places.ContractVersion, Zoom: 8,
		Features: []places.Feature{{
			Type: "Feature", ID: "photo:test", Geometry: places.Geometry{Type: "Point", Coordinates: [2]float64{19.9, 50.1}},
			Properties: places.FeatureProperties{Kind: "photo", Count: 1, Precision: places.PrecisionExact, AssetID: "asset"},
		}},
	}}
	resolvedToken := ""
	resolver := stubAccessResolver{scope: places.Scope{
		CacheKey: "scope", Libraries: []places.LibraryAccess{{
			LibraryID: "0dff8b99-590b-420d-97e1-17b44721567f", Precision: places.PrecisionExact,
		}},
	}, token: &resolvedToken}
	handler := mapTestHandler(t, service, resolver)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", nil)
	request.Header.Set("X-Carlina-Map-Filter", "opaque-token")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	var payload places.Viewport
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || len(payload.Features) != 1 {
		t.Fatalf("viewport=%+v error=%v", payload, err)
	}
	if resolvedToken != "opaque-token" {
		t.Fatalf("resolver token = %q", resolvedToken)
	}
	if service.query.Zoom != 8 || service.scope.CacheKey != "scope" {
		t.Fatalf("service query=%+v scope=%+v", service.query, service.scope)
	}
}

func TestMapViewportFailsClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		path       string
		resolver   places.AccessResolver
		service    places.ViewportService
		wantStatus int
	}{
		{name: "invalid query", path: "/api/v1/maps/viewport?bbox=bad&zoom=8", wantStatus: http.StatusBadRequest},
		{name: "missing filter", path: "/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", wantStatus: http.StatusUnauthorized},
		{name: "no resolver", path: "/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", service: &stubViewportService{}, wantStatus: http.StatusUnauthorized},
		{name: "forbidden", path: "/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", resolver: stubAccessResolver{err: places.ErrForbidden}, service: &stubViewportService{}, wantStatus: http.StatusForbidden},
		{name: "resolver failure", path: "/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", resolver: stubAccessResolver{err: errors.New("broken")}, service: &stubViewportService{}, wantStatus: http.StatusInternalServerError},
		{name: "no service", path: "/api/v1/maps/viewport?bbox=19,49,21,51&zoom=8", resolver: stubAccessResolver{scope: places.Scope{}}, wantStatus: http.StatusServiceUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.name != "invalid query" && test.name != "missing filter" {
				request.Header.Set("X-Carlina-Map-Filter", "x")
			}
			mapTestHandler(t, test.service, test.resolver).ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.wantStatus, response.Body.String())
			}
		})
	}
}

type stubViewportService struct {
	viewport places.Viewport
	err      error
	scope    places.Scope
	query    places.ViewportQuery
}

func (service *stubViewportService) Viewport(_ context.Context, scope places.Scope, query places.ViewportQuery) (places.Viewport, error) {
	service.scope = scope
	service.query = query
	return service.viewport, service.err
}

type stubAccessResolver struct {
	scope places.Scope
	err   error
	token *string
}

type stubMapRuntime struct {
	public mapruntime.PublicConfig
	err    error
}

func (stub stubMapRuntime) CurrentPublic(context.Context) (mapruntime.PublicConfig, error) {
	return stub.public, stub.err
}

func (resolver stubAccessResolver) ResolveMapAccess(_ context.Context, token string) (places.Scope, error) {
	if resolver.token != nil {
		*resolver.token = token
	}
	return resolver.scope, resolver.err
}

func mapTestHandler(t *testing.T, service places.ViewportService, resolver places.AccessResolver) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Places: service, MapAccess: resolver,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}
