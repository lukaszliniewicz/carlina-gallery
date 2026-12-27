package api

import (
	"context"
	"errors"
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

func TestMapFilmstripIsActorBoundReadOnlyAndPrivate(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub("admin")
	featureID := "photo:" + authTestUUID(11) + ":1"
	resolver := &stubFilmstripMapAccess{scope: places.Scope{CacheKey: "scope", UserID: identityService.session.User.ID, Libraries: []places.LibraryAccess{{LibraryID: authTestUUID(12), Precision: places.PrecisionExact}}}}
	service := &stubFilmstripService{frontier: places.Filmstrip{Kind: "points", ReleasedCount: 1, Members: []places.FilmstripMember{{FeatureID: featureID, AssetID: authTestUUID(11), RevisionID: authTestUUID(13), LibraryID: authTestUUID(12)}}}}
	catalogue := &stubFilmstripCatalog{items: []catalog.TimelineItem{{AssetID: authTestUUID(11), RevisionID: authTestUUID(13), LibraryID: authTestUUID(12), Filename: "private.jpg", Derivatives: []catalog.GalleryDerivative{}}}}
	handler := New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: identityService, MapAccess: resolver,
		PlacesFilmstrip: service, PlacesFilmstripPool: stubFilmstripPool{}, PlacesFilmstripCatalog: catalogue,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	request := authenticatedRequest(http.MethodPost, "/api/v1/maps/filmstrip", `{"kind":"points","bbox":[18,49,20,51],"zoom":18,"feature_ids":["`+featureID+`"]}`, false)
	request.Header.Set("X-Carlina-Map-Filter", "opaque-map-filter")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if resolver.calls != 1 || service.calls != 1 || catalogue.calls != 1 || !strings.Contains(response.Body.String(), `"contract_version":"places-filmstrip-v1"`) || !strings.Contains(response.Body.String(), `"feature_id":"`+featureID+`"`) {
		t.Fatalf("resolver=%d service=%d catalogue=%d body=%s", resolver.calls, service.calls, catalogue.calls, response.Body.String())
	}
}

func TestMapFilmstripRejectsInvalidUnionAndUnknownSelectionIndistinguishably(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub("admin")
	resolver := &stubFilmstripMapAccess{scope: places.Scope{CacheKey: "scope", UserID: identityService.session.User.ID, Libraries: []places.LibraryAccess{{LibraryID: authTestUUID(12), Precision: places.PrecisionExact}}}}
	service := &stubFilmstripService{err: places.ErrFilmstripUnavailable}
	handler := New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: identityService, MapAccess: resolver,
		PlacesFilmstrip: service, PlacesFilmstripPool: stubFilmstripPool{}, PlacesFilmstripCatalog: &stubFilmstripCatalog{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	tests := []struct {
		name, body string
		headers    []string
		status     int
	}{
		{"unknown field", `{"kind":"points","bbox":[18,49,20,51],"zoom":18,"feature_ids":["photo:` + authTestUUID(11) + `:1"],"sort":"bad"}`, []string{"opaque-map-filter"}, http.StatusBadRequest},
		{"duplicate header", `{"kind":"cluster","bbox":[18,49,20,51],"zoom":22,"feature_id":"cluster:0123456789abcdef0123456789abcdef"}`, []string{"one", "two"}, http.StatusBadRequest},
		{"unknown feature", `{"kind":"cluster","bbox":[18,49,20,51],"zoom":22,"feature_id":"cluster:0123456789abcdef0123456789abcdef"}`, []string{"opaque-map-filter"}, http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/maps/filmstrip", test.body, false)
			for _, value := range test.headers {
				request.Header.Add("X-Carlina-Map-Filter", value)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status || response.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestMapFilmstripReportsUnexpectedAccessResolverFailure(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub("admin")
	resolver := &stubFilmstripMapAccess{err: errors.New("database unavailable")}
	handler := New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: identityService, MapAccess: resolver,
		PlacesFilmstrip: &stubFilmstripService{}, PlacesFilmstripPool: stubFilmstripPool{}, PlacesFilmstripCatalog: &stubFilmstripCatalog{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	request := authenticatedRequest(http.MethodPost, "/api/v1/maps/filmstrip", `{"kind":"cluster","bbox":[18,49,20,51],"zoom":18,"feature_id":"cluster:0123456789abcdef0123456789abcdef"}`, false)
	request.Header.Set("X-Carlina-Map-Filter", "opaque-map-filter")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), `"code":"places_filmstrip_failed"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type stubFilmstripMapAccess struct {
	scope places.Scope
	err   error
	calls int
}

func (*stubFilmstripMapAccess) ResolveMapAccess(context.Context, string) (places.Scope, error) {
	return places.Scope{}, errors.New("not used")
}
func (resolver *stubFilmstripMapAccess) ResolveResultMapAccessInTransaction(_ context.Context, _ pgx.Tx, _ string, _, _ string) (places.Scope, error) {
	resolver.calls++
	return resolver.scope, resolver.err
}

type stubFilmstripService struct {
	frontier places.Filmstrip
	err      error
	calls    int
}

func (service *stubFilmstripService) FilmstripInTransaction(_ context.Context, _ pgx.Tx, _ places.Scope, _ places.FilmstripInput) (places.Filmstrip, error) {
	service.calls++
	return service.frontier, service.err
}

type stubFilmstripPool struct{}

func (stubFilmstripPool) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &stubFilmstripTx{}, nil
}

type stubFilmstripTx struct{ pgx.Tx }

func (*stubFilmstripTx) Commit(context.Context) error   { return nil }
func (*stubFilmstripTx) Rollback(context.Context) error { return nil }

type stubFilmstripCatalog struct {
	items []catalog.TimelineItem
	err   error
	calls int
}

func (service *stubFilmstripCatalog) FilmstripItemsInTransaction(_ context.Context, _ pgx.Tx, _ string, _ []places.FilmstripMember) ([]catalog.TimelineItem, error) {
	service.calls++
	return service.items, service.err
}
