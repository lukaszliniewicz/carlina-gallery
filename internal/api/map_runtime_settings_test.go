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
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
)

func TestMapRuntimeSettingsRoutesProjectSafeValuesAndForwardActor(t *testing.T) {
	admin := &mapRuntimeAdminStub{
		status: mapruntime.AdministratorStatus{
			Status: mapruntime.Status{State: "active", ActivationGeneration: 7, DocumentID: authTestUUID(2), Profile: mapruntime.ProfileOpenVector, ValidationID: 14, ValidationState: "succeeded", CanActivate: true},
			Candidates: []mapruntime.Candidate{{
				DocumentID: authTestUUID(3), Profile: mapruntime.ProfileOpenVector, OpenVector: testMapRuntimeOpenVector(),
				ValidationID: 15, ValidationState: "succeeded", ActivationAllowed: true,
			}},
		},
		stageDocument: mapruntime.Document{DocumentID: authTestUUID(4), DocumentDigest: strings.Repeat("a", 64), Profile: mapruntime.ProfileOpenVector, OpenVector: testMapRuntimeOpenVector()},
		activation: mapruntime.Snapshot{
			ActivationGeneration: 8,
			Document:             mapruntime.Document{DocumentID: authTestUUID(3), DocumentDigest: strings.Repeat("b", 64), Profile: mapruntime.ProfileOpenVector},
			Validation:           mapruntime.Validation{ValidationID: 15, ValidatorScopeDigest: strings.Repeat("c", 64), ObservationDigest: strings.Repeat("d", 64)},
		},
	}
	validation := &mapRuntimeValidationStub{result: mapruntime.Validation{ValidationID: 15, DocumentID: authTestUUID(3), State: "succeeded", ValidatorScopeDigest: strings.Repeat("e", 64), ObservationDigest: strings.Repeat("f", 64)}}
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	handler := mapRuntimeSettingsTestHandler(identityService, admin, validation)

	statusResponse := httptest.NewRecorder()
	statusRequest := authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/map-profile", "", false)
	handler.ServeHTTP(statusResponse, statusRequest)
	if statusResponse.Code != http.StatusOK || statusResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status response status=%d cache=%q body=%s", statusResponse.Code, statusResponse.Header().Get("Cache-Control"), statusResponse.Body.String())
	}
	if admin.statusActor.RequestID != statusResponse.Header().Get("X-Request-ID") || admin.statusActor.UserID != identityService.session.User.ID || admin.statusActor.SessionID != identityService.session.ID {
		t.Fatalf("status actor=%+v response request id=%q", admin.statusActor, statusResponse.Header().Get("X-Request-ID"))
	}
	statusBody := statusResponse.Body.String()
	for _, forbidden := range []string{"document_digest", "validator_scope_digest", "observation_digest", "created_at"} {
		if strings.Contains(statusBody, forbidden) {
			t.Fatalf("status leaked %q: %s", forbidden, statusBody)
		}
	}
	if !strings.Contains(statusBody, `"candidates":[{"document_id":"`+authTestUUID(3)+`"`) || !strings.Contains(statusBody, `"style_path":"/maps/open/style.json"`) {
		t.Fatalf("status projection missing safe candidate: %s", statusBody)
	}

	stageKey := "map-stage-1"
	stageResponse := httptest.NewRecorder()
	stageRequest := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/map-profile", testMapRuntimeOpenVectorBody(), true)
	stageRequest.Header.Set("Idempotency-Key", stageKey)
	handler.ServeHTTP(stageResponse, stageRequest)
	if stageResponse.Code != http.StatusCreated || admin.stageCalls != 1 || admin.stageKey != stageKey {
		t.Fatalf("stage status=%d calls=%d key=%q body=%s", stageResponse.Code, admin.stageCalls, admin.stageKey, stageResponse.Body.String())
	}
	if admin.stageActor.UserID != identityService.session.User.ID || admin.stageActor.SessionID != identityService.session.ID || admin.stageActor.RequestID != stageKey ||
		admin.stageInput.Profile != mapruntime.ProfileOpenVector || admin.stageInput.OpenVector == nil || admin.stageInput.OpenVector.StylePath != "/maps/open/style.json" || admin.stageInput.OpenVector.MinZoom == nil || *admin.stageInput.OpenVector.MinZoom != 1.5 {
		t.Fatalf("stage forwarding actor=%+v input=%+v", admin.stageActor, admin.stageInput)
	}
	if body := stageResponse.Body.String(); strings.Contains(body, "document_digest") || strings.Contains(body, strings.Repeat("a", 64)) || !strings.Contains(body, `"document_id":"`+authTestUUID(4)+`"`) {
		t.Fatalf("stage projection leaked or omitted values: %s", body)
	}

	validationKey := "map-validate-1"
	validationResponse := httptest.NewRecorder()
	validationRequest := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/map-profile/"+authTestUUID(3)+"/validation", "", true)
	validationRequest.Header.Set("Idempotency-Key", validationKey)
	handler.ServeHTTP(validationResponse, validationRequest)
	if validationResponse.Code != http.StatusOK || validation.calls != 1 || validation.actor.RequestID != validationKey || validation.key != validationKey || validation.documentID != authTestUUID(3) {
		t.Fatalf("validation status=%d calls=%d actor=%+v key=%q document=%q body=%s", validationResponse.Code, validation.calls, validation.actor, validation.key, validation.documentID, validationResponse.Body.String())
	}
	if body := validationResponse.Body.String(); strings.Contains(body, "validator_scope_digest") || strings.Contains(body, "observation_digest") || strings.Contains(body, strings.Repeat("e", 64)) || !strings.Contains(body, `"validation_id":15`) {
		t.Fatalf("validation projection leaked or omitted values: %s", body)
	}

	activationKey := "map-activate-1"
	activationResponse := httptest.NewRecorder()
	activationRequest := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/map-profile/"+authTestUUID(3)+"/activate", `{"expected_activation_generation":7,"validation_id":15}`, true)
	activationRequest.Header.Set("Idempotency-Key", activationKey)
	handler.ServeHTTP(activationResponse, activationRequest)
	if activationResponse.Code != http.StatusOK || admin.activateCalls != 1 || admin.activateActor.RequestID != activationKey || admin.activateInput.IdempotencyKey != activationKey || admin.activateInput.DocumentID != authTestUUID(3) || admin.activateInput.ExpectedGeneration != 7 || admin.activateInput.ValidationID != 15 {
		t.Fatalf("activation status=%d calls=%d actor=%+v input=%+v body=%s", activationResponse.Code, admin.activateCalls, admin.activateActor, admin.activateInput, activationResponse.Body.String())
	}
	if body := activationResponse.Body.String(); strings.Contains(body, "document_digest") || strings.Contains(body, "validator_scope_digest") || strings.Contains(body, strings.Repeat("c", 64)) || !strings.Contains(body, `"activation_generation":8`) {
		t.Fatalf("activation projection leaked or omitted values: %s", body)
	}
}

func TestMapRuntimeSettingsDisabledProjectionKeepsCandidatesNonNil(t *testing.T) {
	admin := &mapRuntimeAdminStub{status: mapruntime.AdministratorStatus{Status: mapruntime.Status{State: "inactive"}}}
	response := httptest.NewRecorder()
	mapRuntimeSettingsTestHandler(authenticatedStub(identity.SystemRoleAdmin), admin, &mapRuntimeValidationStub{}).ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/map-profile", "", false))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"candidates":[]`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestMapRuntimeSettingsRoutesRejectStrictRequestsBeforeService(t *testing.T) {
	admin := &mapRuntimeAdminStub{}
	validation := &mapRuntimeValidationStub{}
	handler := mapRuntimeSettingsTestHandler(authenticatedStub(identity.SystemRoleAdmin), admin, validation)
	validStage := testMapRuntimeOpenVectorBody()
	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
		setup  func(*http.Request)
		want   int
	}{
		{name: "base method", method: http.MethodDelete, path: "/api/v1/admin/settings/map-profile", want: http.StatusMethodNotAllowed},
		{name: "base query", method: http.MethodGet, path: "/api/v1/admin/settings/map-profile?unexpected=1", want: http.StatusBadRequest},
		{name: "base body", method: http.MethodGet, path: "/api/v1/admin/settings/map-profile", body: "{}", want: http.StatusBadRequest},
		{name: "unknown field", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage[:len(validStage)-1] + `,"unknown":true}`, setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "unknown nested field", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: strings.Replace(validStage, `,"initial_zoom":5`, `,"initial_zoom":5,"unknown":"closed"`, 1), setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "duplicate nested field", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: strings.Replace(validStage, `,"initial_zoom":5`, `,"initial_zoom":5,"initial_zoom":6`, 1), setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "trailing value", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage + " {}", setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "null numeric", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: strings.Replace(validStage, `"initial_zoom":5`, `"initial_zoom":null`, 1), setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "wrong array shape", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: strings.Replace(validStage, `"center":[19.5,50.1]`, `"center":[19.5]`, 1), setup: mapRuntimeRequestCSRF, want: http.StatusBadRequest},
		{name: "wrong content type", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage, setup: func(request *http.Request) {
			mapRuntimeRequestCSRF(request)
			request.Header.Set("Content-Type", "text/plain")
		}, want: http.StatusUnsupportedMediaType},
		{name: "missing idempotency", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage, setup: mapRuntimeRequestCSRFWithoutKey, want: http.StatusBadRequest},
		{name: "duplicate idempotency", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage, setup: func(request *http.Request) {
			mapRuntimeRequestCSRF(request)
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}, want: http.StatusBadRequest},
		{name: "bad idempotency", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile", body: validStage, setup: func(request *http.Request) {
			mapRuntimeRequestCSRF(request)
			request.Header.Set("Idempotency-Key", "bad/key")
		}, want: http.StatusBadRequest},
		{name: "validation body", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/" + authTestUUID(3) + "/validation", body: "{}", setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
		{name: "validation uppercase path", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA/validation", setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
		{name: "validation method", method: http.MethodGet, path: "/api/v1/admin/settings/map-profile/" + authTestUUID(3) + "/validation", want: http.StatusMethodNotAllowed},
		{name: "activation unknown", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/" + authTestUUID(3) + "/activate", body: `{"expected_activation_generation":7,"validation_id":15,"extra":true}`, setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
		{name: "activation duplicate", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/" + authTestUUID(3) + "/activate", body: `{"expected_activation_generation":7,"validation_id":15,"validation_id":16}`, setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
		{name: "activation trailing", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/" + authTestUUID(3) + "/activate", body: `{"expected_activation_generation":7,"validation_id":15} {}`, setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
		{name: "activation invalid path", method: http.MethodPost, path: "/api/v1/admin/settings/map-profile/not-a-uuid/activate", body: `{"expected_activation_generation":7,"validation_id":15}`, setup: mapRuntimeRequestCSRFWithKey, want: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(test.method, test.path, test.body, false)
			if test.setup != nil {
				test.setup(request)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
	if admin.stageCalls != 0 || admin.activateCalls != 0 || validation.calls != 0 {
		t.Fatalf("strict rejections reached service: stage=%d activate=%d validate=%d", admin.stageCalls, admin.activateCalls, validation.calls)
	}
}

func TestMapRuntimeSettingsRoutesRequireAdministratorCSRFAndCapability(t *testing.T) {
	path := "/api/v1/admin/settings/map-profile"
	stageBody := testMapRuntimeOpenVectorBody()
	for _, test := range []struct {
		name     string
		identity identity.Service
		request  func() *http.Request
		want     int
	}{
		{name: "unauthenticated", identity: &stubIdentityService{resolveErr: identity.ErrUnauthenticated}, request: func() *http.Request { return authenticatedRequest(http.MethodGet, path, "", false) }, want: http.StatusUnauthorized},
		{name: "ordinary user", identity: authenticatedStub(identity.SystemRoleUser), request: func() *http.Request { return authenticatedRequest(http.MethodGet, path, "", false) }, want: http.StatusForbidden},
		{name: "missing csrf", identity: authenticatedStub(identity.SystemRoleAdmin), request: func() *http.Request {
			request := authenticatedRequest(http.MethodPost, path, stageBody, false)
			request.Header.Set("Idempotency-Key", "map-key")
			return request
		}, want: http.StatusForbidden},
		{name: "cross origin", identity: authenticatedStub(identity.SystemRoleAdmin), request: func() *http.Request {
			request := authenticatedRequest(http.MethodPost, path, stageBody, true)
			request.Header.Set("Idempotency-Key", "map-key")
			request.Header.Set("Origin", "https://attacker.example.test")
			return request
		}, want: http.StatusForbidden},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			admin := &mapRuntimeAdminStub{}
			response := httptest.NewRecorder()
			mapRuntimeSettingsTestHandler(test.identity, admin, &mapRuntimeValidationStub{}).ServeHTTP(response, test.request())
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || admin.totalCalls() != 0 {
				t.Fatalf("status=%d want=%d cache=%q calls=%d body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), admin.totalCalls(), response.Body.String())
			}
		})
	}

	for _, test := range []struct {
		name       string
		admin      MapRuntimeAdminService
		validation MapRuntimeValidationService
		want       string
	}{
		{name: "both", admin: &mapRuntimeAdminStub{}, validation: &mapRuntimeValidationStub{}, want: "true"},
		{name: "admin missing", validation: &mapRuntimeValidationStub{}, want: "false"},
		{name: "validation missing", admin: &mapRuntimeAdminStub{}, want: "false"},
		{name: "identity missing", admin: &mapRuntimeAdminStub{}, validation: &mapRuntimeValidationStub{}, want: "false"},
	} {
		test := test
		t.Run("capability "+test.name, func(t *testing.T) {
			identityService := identity.Service(authenticatedStub(identity.SystemRoleAdmin))
			if test.name == "identity missing" {
				identityService = nil
			}
			response := httptest.NewRecorder()
			New(Dependencies{Config: config.Config{Environment: "test"}, Identity: identityService, MapRuntimeAdmin: test.admin, MapRuntimeValidation: test.validation, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"map_profile_settings_enabled":`+test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestMapRuntimeSettingsRoutesMapErrorsWithoutLeakingDetails(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		retry      string
	}{
		{name: "invalid", err: mapruntime.ErrInvalidInput, wantStatus: http.StatusBadRequest, wantCode: "invalid_map_profile_request"},
		{name: "forbidden", err: mapruntime.ErrForbidden, wantStatus: http.StatusForbidden, wantCode: "map_profile_forbidden"},
		{name: "conflict", err: mapruntime.ErrConflict, wantStatus: http.StatusConflict, wantCode: "map_profile_conflict"},
		{name: "inactive", err: mapruntime.ErrInactive, wantStatus: http.StatusConflict, wantCode: "map_profile_conflict"},
		{name: "unavailable", err: mapruntime.ErrUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "map_profile_unavailable", retry: "5"},
		{name: "unknown", err: errors.New("database password /private/map/style.json"), wantStatus: http.StatusInternalServerError, wantCode: "map_profile_failed"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			admin := &mapRuntimeAdminStub{stageErr: test.err}
			response := httptest.NewRecorder()
			request := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/map-profile", testMapRuntimeOpenVectorBody(), true)
			request.Header.Set("Idempotency-Key", "map-error-key")
			mapRuntimeSettingsTestHandler(authenticatedStub(identity.SystemRoleAdmin), admin, &mapRuntimeValidationStub{}).ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != test.wantStatus || !strings.Contains(body, `"code":"`+test.wantCode+`"`) || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(body, "password") || strings.Contains(body, "/private/map/style.json") {
				t.Fatalf("status=%d want=%d retry=%q body=%s", response.Code, test.wantStatus, response.Header().Get("Retry-After"), body)
			}
			if response.Header().Get("Retry-After") != test.retry {
				t.Fatalf("retry=%q want=%q", response.Header().Get("Retry-After"), test.retry)
			}
		})
	}

	response := httptest.NewRecorder()
	mapRuntimeSettingsTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil, nil).ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/map-profile", "", false))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "5" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing dependency status=%d retry=%q cache=%q body=%s", response.Code, response.Header().Get("Retry-After"), response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func mapRuntimeRequestCSRF(request *http.Request) {
	request.AddCookie(&http.Cookie{Name: "carlina-csrf", Value: authTestSecret(1)})
	request.Header.Set("X-CSRF-Token", authTestSecret(1))
	request.Header.Set("Idempotency-Key", "map-strict-key")
}

func mapRuntimeRequestCSRFWithoutKey(request *http.Request) {
	request.AddCookie(&http.Cookie{Name: "carlina-csrf", Value: authTestSecret(1)})
	request.Header.Set("X-CSRF-Token", authTestSecret(1))
}

func mapRuntimeRequestCSRFWithKey(request *http.Request) {
	mapRuntimeRequestCSRF(request)
	request.Header.Set("Idempotency-Key", "map-strict-key")
}

func mapRuntimeSettingsTestHandler(identityService identity.Service, admin MapRuntimeAdminService, validation MapRuntimeValidationService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test", PublicURL: "https://gallery.example.test"}, Identity: identityService,
		MapRuntimeAdmin: admin, MapRuntimeValidation: validation, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func testMapRuntimeOpenVector() *config.OpenVectorMapConfig {
	minZoom, maxZoom := 1.5, 12.0
	bounds := [4]float64{18, 49, 21, 52}
	return &config.OpenVectorMapConfig{StylePath: "/maps/open/style.json", Attribution: "Open map", AttributionURL: "https://maps.example.test/about", Center: [2]float64{19.5, 50.1}, InitialZoom: 5, Bounds: &bounds, MinZoom: &minZoom, MaxZoom: &maxZoom}
}

func testMapRuntimeOpenVectorBody() string {
	return `{"profile":"open-vector","open_vector":{"style_path":"/maps/open/style.json","attribution":"Open map","attribution_url":"https://maps.example.test/about","center":[19.5,50.1],"initial_zoom":5,"bounds":[18,49,21,52],"min_zoom":1.5,"max_zoom":12}}`
}

type mapRuntimeAdminStub struct {
	status        mapruntime.AdministratorStatus
	statusErr     error
	stageDocument mapruntime.Document
	stageErr      error
	activation    mapruntime.Snapshot
	activateErr   error
	statusActor   mapruntime.Actor
	stageActor    mapruntime.Actor
	stageInput    mapruntime.DocumentInput
	stageKey      string
	activateActor mapruntime.Actor
	activateInput mapruntime.ActivateInput
	statusCalls   int
	stageCalls    int
	activateCalls int
}

func (stub *mapRuntimeAdminStub) AdministratorStatus(_ context.Context, actor mapruntime.Actor) (mapruntime.AdministratorStatus, error) {
	stub.statusCalls++
	stub.statusActor = actor
	return stub.status, stub.statusErr
}

func (stub *mapRuntimeAdminStub) Stage(_ context.Context, actor mapruntime.Actor, input mapruntime.DocumentInput, key string) (mapruntime.Document, error) {
	stub.stageCalls++
	stub.stageActor, stub.stageInput, stub.stageKey = actor, input, key
	return stub.stageDocument, stub.stageErr
}

func (stub *mapRuntimeAdminStub) Activate(_ context.Context, actor mapruntime.Actor, input mapruntime.ActivateInput) (mapruntime.Snapshot, error) {
	stub.activateCalls++
	stub.activateActor, stub.activateInput = actor, input
	return stub.activation, stub.activateErr
}

func (stub *mapRuntimeAdminStub) totalCalls() int {
	return stub.statusCalls + stub.stageCalls + stub.activateCalls
}

type mapRuntimeValidationStub struct {
	result     mapruntime.Validation
	err        error
	actor      mapruntime.Actor
	documentID string
	key        string
	calls      int
}

func (stub *mapRuntimeValidationStub) Validate(_ context.Context, actor mapruntime.Actor, documentID, key string) (mapruntime.Validation, error) {
	stub.calls++
	stub.actor, stub.documentID, stub.key = actor, documentID, key
	return stub.result, stub.err
}
