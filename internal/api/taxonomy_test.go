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

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func TestTaxonomyRoutesValidateAuthorityAndClosedBodies(t *testing.T) {
	t.Parallel()

	service := &stubTagsService{
		taxonomy: tags.TaxonomyStatus{LibraryID: authTestUUID(20), Generation: 2, VersionID: authTestUUID(21), Nodes: []tags.TaxonomyNode{}},
	}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Tags: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	getTaxonomy := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, getTaxonomy)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.taxonomyCalls != 1 {
		t.Fatalf("taxonomy GET status=%d calls=%d headers=%v body=%s", response.Code, service.taxonomyCalls, response.Header(), response.Body.String())
	}

	nodeID := authTestUUID(24)
	parentID := authTestUUID(25)
	create := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy/commands",
		`{"expected_generation":2,"operation":"create","parent_node_id":"`+parentID+`","label":"Outdoor"}`, true)
	create.Header.Set("Idempotency-Key", "taxonomy-command-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, create)
	if response.Code != http.StatusOK || service.taxonomyApplyCalls != 1 {
		t.Fatalf("taxonomy POST status=%d calls=%d body=%s", response.Code, service.taxonomyApplyCalls, response.Body.String())
	}
	if service.taxonomyInput.LibraryID != authTestUUID(20) || service.taxonomyInput.ParentNodeID != parentID ||
		service.taxonomyInput.Label != "Outdoor" || service.taxonomyInput.IdempotencyKey != "taxonomy-command-1" ||
		service.taxonomyActor.CSRFHash == "" || service.taxonomyActor.RequestID == "" {
		t.Fatalf("taxonomy input/actor = %+v / %+v", service.taxonomyInput, service.taxonomyActor)
	}

	for _, test := range []struct {
		name string
		body string
		key  func(*http.Request)
	}{
		{name: "missing idempotency", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `"`, key: func(*http.Request) {}},
		{name: "duplicate idempotency", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `"`, key: func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}},
		{name: "unknown field", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `","unknown":true}`, key: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "one")
		}},
		{name: "floating generation", body: `{"expected_generation":2.0,"operation":"deprecate","node_id":"` + nodeID + `"}`, key: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "one")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy/commands", test.body, true)
			test.key(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_taxonomy_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.taxonomyApplyCalls != 1 {
		t.Fatalf("invalid taxonomy requests reached service %d times", service.taxonomyApplyCalls)
	}

	missingCSRF := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy/commands",
		`{"expected_generation":2,"operation":"deprecate","node_id":"`+nodeID+`"}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "csrf")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, missingCSRF)
	if response.Code != http.StatusForbidden || service.taxonomyApplyCalls != 1 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", response.Code, service.taxonomyApplyCalls, response.Body.String())
	}
}

func TestTaxonomyRoutesMapClosedErrors(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	for _, test := range []struct {
		name string
		err  error
		code string
		want int
	}{
		{name: "taxonomy denied", err: tags.ErrAccessDenied, code: "taxonomy_forbidden", want: http.StatusForbidden},
		{name: "taxonomy missing", err: tags.ErrNotFound, code: "taxonomy_not_found", want: http.StatusNotFound},
		{name: "taxonomy conflict", err: tags.ErrGeneration, code: "taxonomy_conflict", want: http.StatusConflict},
		{name: "unexpected is redacted", err: errors.New("private source path /srv/photos"), code: "taxonomy_failed", want: http.StatusInternalServerError},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubTagsService{taxonomyErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, Tags: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			path := "/api/v1/libraries/" + authTestUUID(20) + "/taxonomy"
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestTaxonomyPublicConfigRequiresBothDependencies(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		id   identity.Service
		tags tags.Service
		want string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), tags: &stubTagsService{}, want: `"taxonomy_tags_enabled":true`},
		{name: "identity missing", tags: &stubTagsService{}, want: `"taxonomy_tags_enabled":false`},
		{name: "tags missing", id: authenticatedStub(identity.SystemRoleUser), want: `"taxonomy_tags_enabled":false`},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, Tags: test.tags, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubTagsService struct {
	taxonomy           tags.TaxonomyStatus
	taxonomyErr        error
	taxonomyCalls      int
	taxonomyApply      tags.TaxonomyStatus
	taxonomyApplyErr   error
	taxonomyApplyCalls int
	taxonomyActor      tags.Actor
	taxonomyInput      tags.TaxonomyInput
	takenBack          string
}

func (service *stubTagsService) TaxonomyStatus(_ context.Context, actor tags.Actor, _ string) (tags.TaxonomyStatus, error) {
	service.taxonomyCalls++
	service.taxonomyActor = actor
	return service.taxonomy, service.taxonomyErr
}

func (service *stubTagsService) ApplyTaxonomy(_ context.Context, actor tags.Actor, input tags.TaxonomyInput) (tags.TaxonomyStatus, error) {
	service.taxonomyApplyCalls++
	service.taxonomyActor, service.taxonomyInput = actor, input
	return service.taxonomyApply, service.taxonomyApplyErr
}
