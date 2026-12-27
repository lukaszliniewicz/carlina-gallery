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
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestNextcloudOriginStatusRouteProjectsClosedRedactedStatus(t *testing.T) {
	t.Parallel()

	service := &stubNextcloudOriginAdminService{status: nextcloudorigin.AdministratorStatus{
		Authority: nextcloudorigin.ExpectedAuthority{
			Generation: 7, GenerationID: authTestUUID(7), Digest: strings.Repeat("a", 64),
		},
		Origins: []nextcloudorigin.AdministratorOrigin{{
			OriginRevisionID: authTestUUID(8), CanonicalOrigin: "https://cloud.example.test/nextcloud",
			NetworkPolicy: nextcloudorigin.NetworkPrivateLAN, LifecycleGeneration: 3,
			State: nextcloudorigin.LifecyclePaused, ValidationState: nextcloudorigin.ValidationValidated,
			Dependencies: nextcloudorigin.OriginDependencies{
				LinkedIdentity: true, LiveConnector: true, ActiveSource: true, ActiveSourceWork: true,
				PendingUpload: true, PendingMutation: true, ActiveValidation: true, OpenValidationOutcome: true,
				PendingCleanup: true, PendingLoginFlow: true, CurrentRuntime: true,
			},
		}},
	}}
	handler := nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodGet, "/api/v1/admin/settings/nextcloud-origins", "", false))

	want := `{"authority":{"generation":7,"generation_id":"00000000-0000-4000-8000-000000000007","digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"origins":[{"origin_revision_id":"00000000-0000-4000-8000-000000000008","canonical_origin":"https://cloud.example.test/nextcloud","network_policy":"private_lan","lifecycle_generation":3,"state":"paused","validation_state":"validated","dependencies":{"linked_identity":true,"live_connector":true,"active_source":true,"active_source_work":true,"pending_upload":true,"pending_mutation":true,"active_validation":true,"open_validation_outcome":true,"pending_cleanup":true,"pending_login_flow":true,"current_runtime":true,"blocked":true}}]}` + "\n"
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != want {
		t.Fatalf("status=%d cache=%q body=%q", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if service.statusCalls != 1 || service.statusActor.UserID != authTestUUID(4) || service.statusActor.SessionID != authTestUUID(1) || service.statusActor.RequestID == "" {
		t.Fatalf("status calls=%d actor=%+v", service.statusCalls, service.statusActor)
	}
	for _, forbidden := range []string{"command", "audit", "credential", "password", "secret", "timestamp", "fact"} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatalf("status leaked %q: %s", forbidden, response.Body.String())
		}
	}
}

func TestNextcloudOriginRetireRoutePassesExactWitnessAndProjectsConflict(t *testing.T) {
	t.Parallel()

	revisionID := authTestUUID(9)
	service := &stubNextcloudOriginAdminService{status: nextcloudorigin.AdministratorStatus{
		Authority: nextcloudorigin.ExpectedAuthority{Generation: 4, GenerationID: authTestUUID(2), Digest: strings.Repeat("c", 64)},
	}}
	handler := nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	body := `{"expected_authority":{"generation":4,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("c", 64) + `"},"expected_lifecycle_generation":8,"expected_lifecycle_state":"paused"}`
	request := nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins/"+revisionID+"/retire", body, true)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.retireCalls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, service.retireCalls, response.Body.String())
	}
	if service.retireActor.UserID != authTestUUID(4) || service.retireActor.SessionID != authTestUUID(1) || service.retireActor.RequestID != "nextcloud-origin-test" ||
		service.retireExpected != service.status.Authority || service.retireInput.OriginRevisionID != revisionID ||
		service.retireInput.ExpectedLifecycleGeneration != 8 || service.retireInput.ExpectedLifecycleState != nextcloudorigin.LifecyclePaused {
		t.Fatalf("retire actor=%+v expected=%+v input=%+v", service.retireActor, service.retireExpected, service.retireInput)
	}

	service.transitionErr = nextcloudorigin.ErrConflict
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins/"+revisionID+"/retire", body, true))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"nextcloud_origin_conflict"`) {
		t.Fatalf("conflict status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestNextcloudOriginRetireRouteRejectsInvalidMethodBodyAndStateBeforeService(t *testing.T) {
	t.Parallel()
	service := &stubNextcloudOriginAdminService{}
	handler := nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	path := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(9) + "/retire"
	valid := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"expected_lifecycle_generation":1,"expected_lifecycle_state":"staged"}`
	tests := []struct {
		name   string
		method string
		body   string
		csrf   bool
		want   int
	}{
		{name: "method", method: http.MethodGet, want: http.StatusMethodNotAllowed},
		{name: "unknown field", method: http.MethodPost, body: valid[:len(valid)-1] + `,"extra":true}`, csrf: true, want: http.StatusBadRequest},
		{name: "retired witness", method: http.MethodPost, body: strings.Replace(valid, `"staged"`, `"retired"`, 1), csrf: true, want: http.StatusBadRequest},
		{name: "csrf", method: http.MethodPost, body: valid, want: http.StatusForbidden},
		{name: "idempotency", method: http.MethodPost, body: valid, csrf: true, want: http.StatusBadRequest},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			request := nextcloudOriginAuthenticatedRequest(test.method, path, test.body, test.csrf)
			if test.name == "idempotency" {
				request.Header.Del("Idempotency-Key")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || service.retireCalls != 0 {
				t.Fatalf("status=%d want=%d calls=%d body=%s", response.Code, test.want, service.retireCalls, response.Body.String())
			}
		})
	}
}

func TestNextcloudOriginRoutesPassExactActorAndInputs(t *testing.T) {
	t.Parallel()

	service := &stubNextcloudOriginAdminService{status: nextcloudorigin.AdministratorStatus{
		Authority: nextcloudorigin.ExpectedAuthority{Generation: 1, GenerationID: authTestUUID(2), Digest: strings.Repeat("b", 64)},
	}}
	handler := nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	stageBody := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("b", 64) + `"},"canonical_origin":"https://cloud.example.test/nextcloud","network_policy":"public"}`
	stageResponse := httptest.NewRecorder()
	handler.ServeHTTP(stageResponse, nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins", stageBody, true))
	if stageResponse.Code != http.StatusCreated || service.stageCalls != 1 {
		t.Fatalf("stage status=%d calls=%d body=%s", stageResponse.Code, service.stageCalls, stageResponse.Body.String())
	}
	if service.stageActor.UserID != authTestUUID(4) || service.stageActor.SessionID != authTestUUID(1) || service.stageActor.RequestID != "nextcloud-origin-test" ||
		service.stageExpected.Generation != 1 || service.stageExpected.GenerationID != authTestUUID(2) || service.stageExpected.Digest != strings.Repeat("b", 64) ||
		service.stageInput.CanonicalOrigin != "https://cloud.example.test/nextcloud" || service.stageInput.NetworkPolicy != nextcloudorigin.NetworkPublic {
		t.Fatalf("stage actor=%+v expected=%+v input=%+v", service.stageActor, service.stageExpected, service.stageInput)
	}

	revisionID := authTestUUID(9)
	transitionBody := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("b", 64) + `"},"expected_lifecycle_generation":4,"expected_lifecycle_state":"staged"}`
	transitionResponse := httptest.NewRecorder()
	handler.ServeHTTP(transitionResponse, nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins/"+revisionID+"/pause", transitionBody, true))
	if transitionResponse.Code != http.StatusOK || service.pauseCalls != 1 {
		t.Fatalf("pause status=%d calls=%d body=%s", transitionResponse.Code, service.pauseCalls, transitionResponse.Body.String())
	}
	if service.pauseActor.UserID != authTestUUID(4) || service.pauseActor.SessionID != authTestUUID(1) || service.pauseActor.RequestID != "nextcloud-origin-test" ||
		service.pauseExpected != service.stageExpected || service.pauseInput.OriginRevisionID != revisionID ||
		service.pauseInput.ExpectedLifecycleGeneration != 4 || service.pauseInput.ExpectedLifecycleState != nextcloudorigin.LifecycleStaged {
		t.Fatalf("pause actor=%+v expected=%+v input=%+v", service.pauseActor, service.pauseExpected, service.pauseInput)
	}
}

func TestNextcloudOriginRoutesRequireAdministratorAndCSRF(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/nextcloud-origins"
	valid := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"canonical_origin":"https://cloud.example.test","network_policy":"public"}`
	for _, test := range []struct {
		name     string
		identity *stubIdentityService
		request  *http.Request
		want     int
	}{
		{name: "unauthenticated", identity: &stubIdentityService{resolveErr: identity.ErrUnauthenticated}, request: nextcloudOriginAuthenticatedRequest(http.MethodGet, path, "", false), want: http.StatusUnauthorized},
		{name: "ordinary user", identity: authenticatedStub(identity.SystemRoleUser), request: nextcloudOriginAuthenticatedRequest(http.MethodGet, path, "", false), want: http.StatusForbidden},
		{name: "missing csrf", identity: authenticatedStub(identity.SystemRoleAdmin), request: nextcloudOriginAuthenticatedRequest(http.MethodPost, path, valid, false), want: http.StatusForbidden},
		{name: "cross origin", identity: authenticatedStub(identity.SystemRoleAdmin), request: func() *http.Request {
			request := nextcloudOriginAuthenticatedRequest(http.MethodPost, path, valid, true)
			request.Header.Set("Origin", "https://attacker.example.test")
			return request
		}(), want: http.StatusForbidden},
		{name: "unknown method", identity: authenticatedStub(identity.SystemRoleAdmin), request: nextcloudOriginAuthenticatedRequest(http.MethodDelete, path, "", false), want: http.StatusMethodNotAllowed},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubNextcloudOriginAdminService{}
			response := httptest.NewRecorder()
			nextcloudOriginTestHandler(test.identity, service).ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || service.totalCalls() != 0 {
				t.Fatalf("status=%d want=%d cache=%q calls=%d body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), service.totalCalls(), response.Body.String())
			}
		})
	}
}

func TestNextcloudOriginStageRejectsStrictJSONBeforeService(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/nextcloud-origins"
	valid := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"canonical_origin":"https://cloud.example.test","network_policy":"public"}`
	for _, test := range []struct {
		name        string
		body        string
		contentType string
		want        int
	}{
		{name: "unknown field", body: valid[:len(valid)-1] + `,"unknown":true}`, want: http.StatusBadRequest},
		{name: "duplicate field", body: strings.Replace(valid, `,"network_policy":"public"}`, `,"network_policy":"public","network_policy":"private_lan"}`, 1), want: http.StatusBadRequest},
		{name: "duplicate nested field", body: strings.Replace(valid, `"generation":1,`, `"generation":1,"generation":2,`, 1), want: http.StatusBadRequest},
		{name: "trailing value", body: valid + " {}", want: http.StatusBadRequest},
		{name: "not object", body: "[]", want: http.StatusBadRequest},
		{name: "wrong content type", body: valid, contentType: "text/plain", want: http.StatusUnsupportedMediaType},
		{name: "too large", body: strings.Repeat("x", maximumNextcloudOriginBodyBytes+1), want: http.StatusRequestEntityTooLarge},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubNextcloudOriginAdminService{}
			request := nextcloudOriginAuthenticatedRequest(http.MethodPost, path, test.body, true)
			if test.contentType != "" {
				request.Header.Set("Content-Type", test.contentType)
			}
			response := httptest.NewRecorder()
			nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response, request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || service.totalCalls() != 0 {
				t.Fatalf("status=%d want=%d cache=%q calls=%d body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), service.totalCalls(), response.Body.String())
			}
		})
	}
}

func TestNextcloudOriginMutationsRequireOneStrictIdempotencyKey(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/nextcloud-origins"
	body := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"canonical_origin":"https://cloud.example.test","network_policy":"public"}`
	for _, test := range []struct {
		name  string
		setup func(*http.Request)
	}{
		{name: "missing", setup: func(*http.Request) {}},
		{name: "repeated", setup: func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}},
		{name: "surrounding whitespace", setup: func(request *http.Request) { request.Header.Set("Idempotency-Key", " key ") }},
		{name: "invalid character", setup: func(request *http.Request) { request.Header.Set("Idempotency-Key", "key/one") }},
		{name: "too long", setup: func(request *http.Request) { request.Header.Set("Idempotency-Key", strings.Repeat("a", 129)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubNextcloudOriginAdminService{}
			request := authenticatedRequest(http.MethodPost, path, body, true)
			test.setup(request)
			response := httptest.NewRecorder()
			nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" || service.totalCalls() != 0 {
				t.Fatalf("status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.totalCalls(), response.Body.String())
			}
		})
	}
}

func TestNextcloudOriginMutationRetryPreservesCallerIdempotencyKey(t *testing.T) {
	t.Parallel()
	service := &stubNextcloudOriginAdminService{status: nextcloudorigin.AdministratorStatus{
		Authority: nextcloudorigin.ExpectedAuthority{Generation: 2, GenerationID: authTestUUID(2), Digest: strings.Repeat("b", 64)},
	}}
	handler := nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	body := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(1) + `","digest":"` + strings.Repeat("a", 64) + `"},"canonical_origin":"https://retry.example.test","network_policy":"public"}`
	for range 2 {
		request := nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins", body, true)
		request.Header.Set("Idempotency-Key", "origin-retry-one")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusCreated {
			t.Fatalf("retry status=%d body=%s", response.Code, response.Body.String())
		}
	}
	if service.stageCalls != 2 || service.stageActor.RequestID != "origin-retry-one" {
		t.Fatalf("stage calls=%d actor=%+v", service.stageCalls, service.stageActor)
	}
}

func TestNextcloudOriginTransitionRejectsInvalidPathAndShape(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(9) + "/resume"
	uppercaseRevisionID := strings.Replace(authTestUUID(9), "9", "a", 1)
	uppercasePath := "/api/v1/admin/settings/nextcloud-origins/" + strings.ToUpper(uppercaseRevisionID) + "/resume"
	valid := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"expected_lifecycle_generation":2,"expected_lifecycle_state":"paused"}`
	for _, test := range []struct {
		name string
		path string
		body string
	}{
		{name: "uppercase revision", path: uppercasePath, body: valid},
		{name: "wrong state for action", path: path, body: strings.Replace(valid, `"paused"`, `"active"`, 1)},
		{name: "zero lifecycle generation", path: path, body: strings.Replace(valid, `"expected_lifecycle_generation":2`, `"expected_lifecycle_generation":0`, 1)},
		{name: "unknown field", path: path, body: valid[:len(valid)-1] + `,"extra":true}`},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubNextcloudOriginAdminService{}
			response := httptest.NewRecorder()
			nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodPost, test.path, test.body, true))
			if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" || service.totalCalls() != 0 {
				t.Fatalf("status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.totalCalls(), response.Body.String())
			}
		})
	}
}

func TestNextcloudOriginRoutesMapServiceErrorsAndUnavailableDependency(t *testing.T) {
	t.Parallel()
	valid := `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"canonical_origin":"https://cloud.example.test","network_policy":"public"}`
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "invalid", err: nextcloudorigin.ErrInvalid, want: http.StatusBadRequest, code: "invalid_nextcloud_origin_request"},
		{name: "forbidden", err: nextcloudorigin.ErrForbidden, want: http.StatusForbidden, code: "nextcloud_origin_forbidden"},
		{name: "conflict", err: nextcloudorigin.ErrConflict, want: http.StatusConflict, code: "nextcloud_origin_conflict"},
		{name: "unavailable", err: nextcloudorigin.ErrUnavailable, want: http.StatusServiceUnavailable, code: "nextcloud_origin_unavailable"},
		{name: "generic", err: errors.New("database secret /private/origin/password"), want: http.StatusInternalServerError, code: "nextcloud_origin_failed"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubNextcloudOriginAdminService{stageErr: test.err}
			response := httptest.NewRecorder()
			nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud-origins", valid, true))
			body := response.Body.String()
			if response.Code != test.want || !strings.Contains(body, `"code":"`+test.code+`"`) || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), body)
			}
			if test.err == nextcloudorigin.ErrUnavailable && response.Header().Get("Retry-After") != "5" {
				t.Fatalf("Retry-After=%q, want 5", response.Header().Get("Retry-After"))
			}
			if strings.Contains(body, "secret") || strings.Contains(body, "/private/origin/password") {
				t.Fatalf("service error leaked: %s", body)
			}
		})
	}

	response := httptest.NewRecorder()
	nextcloudOriginTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil).ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodGet, "/api/v1/admin/settings/nextcloud-origins", "", false))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "5" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing dependency status=%d retry=%q cache=%q body=%s", response.Code, response.Header().Get("Retry-After"), response.Header().Get("Cache-Control"), response.Body.String())
	}
}

type stubNextcloudOriginAdminService struct {
	status         nextcloudorigin.AdministratorStatus
	statusErr      error
	stageErr       error
	statusCalls    int
	stageCalls     int
	pauseCalls     int
	resumeCalls    int
	retireCalls    int
	statusActor    nextcloudorigin.Actor
	stageActor     nextcloudorigin.Actor
	stageExpected  nextcloudorigin.ExpectedAuthority
	stageInput     nextcloudorigin.StageInput
	pauseActor     nextcloudorigin.Actor
	pauseExpected  nextcloudorigin.ExpectedAuthority
	pauseInput     nextcloudorigin.LifecycleInput
	retireActor    nextcloudorigin.Actor
	retireExpected nextcloudorigin.ExpectedAuthority
	retireInput    nextcloudorigin.LifecycleInput
	transitionErr  error
}

func (service *stubNextcloudOriginAdminService) AdministratorStatus(_ context.Context, actor nextcloudorigin.Actor) (nextcloudorigin.AdministratorStatus, error) {
	service.statusCalls++
	service.statusActor = actor
	return service.status, service.statusErr
}

func (service *stubNextcloudOriginAdminService) Stage(_ context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, input nextcloudorigin.StageInput) (nextcloudorigin.AdministratorStatus, error) {
	service.stageCalls++
	service.stageActor, service.stageExpected, service.stageInput = actor, expected, input
	return service.status, service.stageErr
}

func (service *stubNextcloudOriginAdminService) Pause(_ context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, input nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error) {
	service.pauseCalls++
	service.pauseActor, service.pauseExpected, service.pauseInput = actor, expected, input
	return service.status, service.transitionErr
}

func (service *stubNextcloudOriginAdminService) Resume(_ context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, input nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error) {
	service.resumeCalls++
	return service.status, service.transitionErr
}

func (service *stubNextcloudOriginAdminService) Retire(_ context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, input nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error) {
	service.retireCalls++
	service.retireActor, service.retireExpected, service.retireInput = actor, expected, input
	return service.status, service.transitionErr
}

func (service *stubNextcloudOriginAdminService) totalCalls() int {
	return service.statusCalls + service.stageCalls + service.pauseCalls + service.resumeCalls + service.retireCalls
}

func nextcloudOriginTestHandler(identityService identity.Service, service NextcloudOriginAdminService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, NextcloudOrigins: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func nextcloudOriginAuthenticatedRequest(method, path, body string, csrf bool) *http.Request {
	request := authenticatedRequest(method, path, body, csrf)
	if method == http.MethodPost {
		request.Header.Set("Idempotency-Key", "nextcloud-origin-test")
	}
	return request
}
