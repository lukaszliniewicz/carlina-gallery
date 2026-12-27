package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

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
