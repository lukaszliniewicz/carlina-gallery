package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

func TestPlacesResultCreateAndTimelineAreActorBoundAndSafe(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubPlacesResultService{
		created: places.ResultScope{ID: authTestUUID(90), ExpiresAt: authTestNow.Add(5 * time.Minute)},
		page: catalog.TimelinePage{Items: []catalog.TimelineItem{{
			AssetID: authTestUUID(91), RevisionID: authTestUUID(92), Filename: "safe.jpg",
			CapturedLocal: "2026-08-04T10:00:00", DerivativeNegotiation: &catalog.DerivativeNegotiation{PolicyVersion: 3},
		}}, Sort: "filename_ascending"},
	}
	handler := placesResultTestHandler(t, identityService, service)

	create := authenticatedRequest(http.MethodPost, "/api/v1/places/results", `{"kind":"viewport","bbox":[19.1,49.9,20.1,50.9]}`, true)
	create.Header.Set("X-Carlina-Map-Filter", "opaque-map-token")
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, create)
	if created.Code != http.StatusCreated || created.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create status=%d cache=%q body=%s", created.Code, created.Header().Get("Cache-Control"), created.Body.String())
	}
	if created.Body.String() != "{\"result_id\":\""+authTestUUID(90)+"\"}\n" {
		t.Fatalf("create body=%q", created.Body.String())
	}
	if service.createInput.MapFilterToken != "opaque-map-token" || service.createInput.Actor.UserID != identityService.session.User.ID ||
		service.createInput.Actor.SessionID != identityService.session.ID || service.createInput.Bounds.West != 19.1 {
		t.Fatalf("create input=%+v", service.createInput)
	}

	query := authenticatedRequest(http.MethodGet, "/api/v1/places/results/"+authTestUUID(90)+"?limit=7", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, query)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.timelineCalls != 1 {
		t.Fatalf("timeline status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.timelineCalls, response.Body.String())
	}
	if service.timelineActor.UserID != identityService.session.User.ID || service.timelineActor.SessionID != identityService.session.ID ||
		service.timelineResultID != authTestUUID(90) || service.timelineOptions.Limit != 7 || service.timelineOptions.Sort != "capture_newest" || service.timelineOptions.Location != "" {
		t.Fatalf("timeline actor=%+v result=%q options=%+v", service.timelineActor, service.timelineResultID, service.timelineOptions)
	}
	if strings.Contains(response.Body.String(), "captured_local") || strings.Contains(response.Body.String(), "derivative_negotiation") {
		t.Fatalf("default safe timeline projection leaked negotiated fields: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"sort":"filename_ascending"`) {
		t.Fatalf("Places result omitted its sealed sort: %s", response.Body.String())
	}
}

func TestPlacesResultCreateStrictBoundaryAndCSRF(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		headers map[string][]string
		csrf    bool
		status  int
	}{
		{name: "missing csrf", body: `{"kind":"viewport","bbox":[19,49,20,50]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: false, status: http.StatusForbidden},
		{name: "duplicate map headers", body: `{"kind":"viewport","bbox":[19,49,20,50]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"one", "two"}}, csrf: true, status: http.StatusBadRequest},
		{name: "unknown body field", body: `{"kind":"viewport","bbox":[19,49,20,50],"extra":true}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: true, status: http.StatusBadRequest},
		{name: "duplicate body field", body: `{"kind":"viewport","kind":"viewport","bbox":[19,49,20,50]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: true, status: http.StatusBadRequest},
		{name: "wrong kind", body: `{"kind":"cluster","bbox":[19,49,20,50]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: true, status: http.StatusBadRequest},
		{name: "nonfinite", body: `{"kind":"viewport","bbox":[19,49,20,1e400]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: true, status: http.StatusBadRequest},
		{name: "out of bounds", body: `{"kind":"viewport","bbox":[-180,-85.05112878,180,86]}`, headers: map[string][]string{"X-Carlina-Map-Filter": {"opaque"}}, csrf: true, status: http.StatusBadRequest},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			identityService := authenticatedStub(identity.SystemRoleUser)
			service := &stubPlacesResultService{created: places.ResultScope{ID: authTestUUID(93)}}
			handler := placesResultTestHandler(t, identityService, service)
			request := authenticatedRequest(http.MethodPost, "/api/v1/places/results", test.body, test.csrf)
			for name, values := range test.headers {
				request.Header.Del(name)
				for _, value := range values {
					request.Header.Add(name, value)
				}
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status || service.createCalls != 0 {
				t.Fatalf("status=%d want=%d calls=%d body=%s", response.Code, test.status, service.createCalls, response.Body.String())
			}
		})
	}
}

func TestPlacesResultTimelineRejectsScopeOverridesAndHidesUnavailable(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		"library_id=" + authTestUUID(1), "source_kind=managed", "source_id=" + authTestUUID(2), "folder=%2F", "location=absent", "unknown=1",
	} {
		identityService := authenticatedStub(identity.SystemRoleUser)
		service := &stubPlacesResultService{}
		handler := placesResultTestHandler(t, identityService, service)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/places/results/"+authTestUUID(90)+"?"+query, "", false))
		if response.Code != http.StatusBadRequest || service.timelineCalls != 0 {
			t.Fatalf("query=%q status=%d calls=%d body=%s", query, response.Code, service.timelineCalls, response.Body.String())
		}
	}
	for _, malformedID := range []string{
		"aaaaaaaa-aaaa-0aaa-8aaa-aaaaaaaaaaaa",
		"aaaaaaaa-aaaa-4aaa-7aaa-aaaaaaaaaaaa",
		"AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA",
	} {
		identityService := authenticatedStub(identity.SystemRoleUser)
		service := &stubPlacesResultService{}
		handler := placesResultTestHandler(t, identityService, service)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/places/results/"+malformedID, "", false))
		if response.Code != http.StatusNotFound || service.timelineCalls != 0 {
			t.Fatalf("malformed result=%q status=%d calls=%d body=%s", malformedID, response.Code, service.timelineCalls, response.Body.String())
		}
	}

	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubPlacesResultService{timelineErr: places.ErrResultScopeUnavailable}
	handler := placesResultTestHandler(t, identityService, service)
	resultID := authTestUUID(90)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/places/results/"+resultID, "", false))
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), resultID) || strings.Contains(response.Body.String(), "unavailable") {
		t.Fatalf("unavailable result leaked status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestPlacesResultCapabilityRequiresIndependentDependency(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	for _, test := range []struct {
		name    string
		id      identity.Service
		mapView places.ViewportService
		view    places.ResultScopeService
		want    string
	}{
		{name: "enabled", id: identityService, mapView: &stubViewportService{}, view: &stubPlacesResultService{}, want: `"places_results_enabled":true`},
		{name: "identity missing", mapView: &stubViewportService{}, view: &stubPlacesResultService{}, want: `"places_results_enabled":false`},
		{name: "map service missing", id: identityService, view: &stubPlacesResultService{}, want: `"places_results_enabled":false`},
		{name: "result service missing", id: identityService, mapView: &stubViewportService{}, want: `"places_results_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dependencies := Dependencies{Config: config.Config{WebDirectory: t.TempDir()}, Identity: test.id, Places: test.mapView, PlacesResults: test.view, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if test.view != nil {
				dependencies.PlacesResultScopes = test.view.(PlacesResultScopeResolver)
				dependencies.PlacesResultPool = stubPlacesResultPool{}
				dependencies.PlacesResultCatalog = stubPlacesResultCatalog{}
			}
			handler := New(dependencies)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubPlacesResultService struct {
	created          places.ResultScope
	createErr        error
	createCalls      int
	createInput      places.ResultScopeCreateInput
	page             catalog.TimelinePage
	timelineErr      error
	timelineCalls    int
	timelineActor    places.ResultActor
	timelineResultID string
	timelineOptions  catalog.TimelineOptions
}

func (service *stubPlacesResultService) CreateResultScope(_ context.Context, input places.ResultScopeCreateInput) (places.ResultScope, error) {
	service.createCalls++
	service.createInput = input
	return service.created, service.createErr
}

func (*stubPlacesResultService) CleanupExpiredResultScopes(context.Context, int) (int, error) {
	return 0, nil
}

func (service *stubPlacesResultService) Timeline(_ context.Context, actor places.ResultActor, resultID string, options catalog.TimelineOptions) (catalog.TimelinePage, error) {
	service.timelineCalls++
	service.timelineActor = actor
	service.timelineResultID = resultID
	service.timelineOptions = options
	return service.page, service.timelineErr
}

func (service *stubPlacesResultService) ResolveTimelineScopeInTransaction(_ context.Context, _ pgx.Tx, actor places.ResultActor, resultID string) (places.TimelineScope, error) {
	if service.timelineErr != nil {
		return places.TimelineScope{}, service.timelineErr
	}
	service.timelineActor = actor
	service.timelineResultID = resultID
	return places.TimelineScope{ResultID: resultID, UserID: actor.UserID, LibraryIDs: []string{authTestUUID(1)}}, nil
}

type stubPlacesResultPool struct{}

func (stubPlacesResultPool) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &stubPlacesResultTx{}, nil
}

type stubPlacesResultTx struct {
	pgx.Tx
}

func (*stubPlacesResultTx) Commit(context.Context) error   { return nil }
func (*stubPlacesResultTx) Rollback(context.Context) error { return nil }

type stubPlacesResultCatalog struct{}

func (stubPlacesResultCatalog) TimelinePlacesResultInTransaction(_ context.Context, _ pgx.Tx, _ places.TimelineScope, options catalog.TimelineOptions) (catalog.TimelinePage, error) {
	return catalog.TimelinePage{Items: []catalog.TimelineItem{}}, nil
}

func placesResultTestHandler(t *testing.T, identityService identity.Service, service places.ResultScopeService) http.Handler {
	t.Helper()
	resultCatalog := PlacesResultTimelineCatalog(stubPlacesResultCatalog{})
	if concrete, ok := service.(*stubPlacesResultService); ok {
		resultCatalog = stubPlacesResultCatalogForService{service: concrete}
	}
	scopeResolver, ok := service.(PlacesResultScopeResolver)
	if !ok {
		t.Fatal("test service is not a Places result scope resolver")
	}
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: identityService, PlacesResults: service,
		PlacesResultScopes: scopeResolver, PlacesResultPool: stubPlacesResultPool{}, PlacesResultCatalog: resultCatalog,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}

type stubPlacesResultCatalogForService struct{ service *stubPlacesResultService }

func (catalogStub stubPlacesResultCatalogForService) TimelinePlacesResultInTransaction(_ context.Context, _ pgx.Tx, scope places.TimelineScope, options catalog.TimelineOptions) (catalog.TimelinePage, error) {
	catalogStub.service.timelineCalls++
	catalogStub.service.timelineResultID = scope.ResultID
	catalogStub.service.timelineOptions = options
	return catalogStub.service.page, catalogStub.service.timelineErr
}
