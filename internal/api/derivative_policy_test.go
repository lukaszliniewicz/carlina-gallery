package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestDerivativePolicyRouteProjectsSafeActiveAndLegacyStates(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePolicyService{status: derivativepolicy.Status{
		State:                     derivativepolicy.StateActive,
		Generation:                2,
		Selection:                 &derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		FutureAutomaticOutputsMax: 4,
		FutureStorageEstimate:     derivativepolicy.PreviewStorageEstimateMediaRequired,
		FutureDurationEstimate:    derivativepolicy.PreviewDurationEstimateMeasurementsRequired,
	}}
	path := "/api/v1/libraries/" + authTestUUID(8) + "/derivative-policy"
	handler := derivativePolicyTestHandler(identityService, service)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want := `{"state":"active","generation":2,"selection":{"mode":"recommended"},"future_automatic_outputs_max":4,"future_storage_estimate":"media_required","future_duration_estimate":"measurements_required"}` + "\n"
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != want {
		t.Fatalf("active status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if service.actor.UserID != strings.ToLower(identityService.session.User.ID) || service.actor.SessionID != strings.ToLower(identityService.session.ID) || service.actor.CSRFHash != strings.ToLower(identityService.session.CSRFHash) || service.actor.RequestID == "" {
		t.Fatalf("actor = %+v", service.actor)
	}
	service.status = derivativepolicy.Status{
		State:                     derivativepolicy.StatePendingActivation,
		Generation:                1,
		Selection:                 &derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		FutureAutomaticOutputsMax: 0,
		FutureStorageEstimate:     derivativepolicy.PreviewStorageEstimateMediaRequired,
		FutureDurationEstimate:    derivativepolicy.PreviewDurationEstimateMeasurementsRequired,
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want = `{"state":"pending_activation","generation":1,"selection":{"mode":"recommended"},"future_automatic_outputs_max":0,"future_storage_estimate":"media_required","future_duration_estimate":"measurements_required"}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want {
		t.Fatalf("pending v3 status=%d body=%s", response.Code, response.Body.String())
	}
	service.status = derivativepolicy.Status{State: derivativepolicy.StateLegacy, Generation: 1}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusOK || response.Body.String() != `{"state":"legacy","generation":1}`+"\n" {
		t.Fatalf("legacy status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDerivativePolicyRouteClosesRequestShapeAndAuthorization(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	service := &stubDerivativePolicyService{err: derivativepolicy.ErrAccessDenied}
	handler := derivativePolicyTestHandler(identityService, service)
	path := "/api/v1/libraries/" + authTestUUID(8) + "/derivative-policy"
	for _, test := range []struct {
		name    string
		request *http.Request
		want    int
	}{
		{name: "opaque access denied", request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusNotFound},
		{name: "query rejected", request: authenticatedRequest(http.MethodGet, path+"?x=1", "", false), want: http.StatusBadRequest},
		{name: "body rejected", request: authenticatedRequest(http.MethodGet, path, "{}", false), want: http.StatusBadRequest},
		{name: "invalid path opaque", request: authenticatedRequest(http.MethodGet, "/api/v1/libraries/not-a-library/derivative-policy", "", false), want: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
	if service.calls != 1 {
		t.Fatalf("service calls=%d, want only opaque request to reach service", service.calls)
	}
}

func TestDerivativePolicyRouteMapsUnavailableAndAuthentication(t *testing.T) {
	t.Parallel()
	path := "/api/v1/libraries/" + authTestUUID(8) + "/derivative-policy"
	for _, test := range []struct {
		name     string
		identity *stubIdentityService
		service  derivativepolicy.Service
		request  *http.Request
		want     int
	}{
		{name: "malformed policy unavailable", identity: authenticatedStub(identity.SystemRoleUser), service: &stubDerivativePolicyService{err: derivativepolicy.ErrUnavailable}, request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusServiceUnavailable},
		{name: "missing service unavailable", identity: authenticatedStub(identity.SystemRoleUser), request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusServiceUnavailable},
		{name: "missing session", identity: &stubIdentityService{resolveErr: identity.ErrUnauthenticated}, service: &stubDerivativePolicyService{}, request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := derivativePolicyTestHandler(test.identity, test.service)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestDerivativePolicyActivationRouteStrictlyDecodesAndPlumbsAuthority(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePolicyService{status: derivativepolicy.Status{State: derivativepolicy.StateActive, Generation: 3}}
	handler := derivativePolicyTestHandler(identityService, service)
	libraryID := authTestUUID(8)
	request := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+libraryID+"/derivative-policy/activations",
		`{"expected_generation":2,"derivative_policy":{"mode":"recommended"}}`, true)
	request.Header.Set("Idempotency-Key", "activation-key-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if service.activationCalls != 1 || service.activationInput.LibraryID != libraryID || service.activationInput.ExpectedGeneration != 2 ||
		service.activationInput.Selection.Mode != derivativepolicy.SelectionRecommended || service.activationInput.IdempotencyKey != "activation-key-1" || service.actor.RequestID == "" {
		t.Fatalf("calls=%d input=%+v actor=%+v", service.activationCalls, service.activationInput, service.actor)
	}

	for _, test := range []struct {
		name string
		body string
		key  string
		csrf bool
		path string
	}{
		{name: "unknown body field", body: `{"expected_generation":2,"derivative_policy":{"mode":"recommended"},"extra":true}`, key: "activation-key-2", csrf: true, path: "/api/v1/libraries/" + libraryID + "/derivative-policy/activations"},
		{name: "duplicate body field", body: `{"expected_generation":2,"expected_generation":2,"derivative_policy":{"mode":"recommended"}}`, key: "activation-key-3", csrf: true, path: "/api/v1/libraries/" + libraryID + "/derivative-policy/activations"},
		{name: "missing csrf", body: `{"expected_generation":2,"derivative_policy":{"mode":"recommended"}}`, key: "activation-key-4", csrf: false, path: "/api/v1/libraries/" + libraryID + "/derivative-policy/activations"},
		{name: "invalid path is opaque", body: `{"expected_generation":2,"derivative_policy":{"mode":"recommended"}}`, key: "activation-key-5", csrf: true, path: "/api/v1/libraries/not-a-library/derivative-policy/activations"},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := service.activationCalls
			req := authenticatedRequest(http.MethodPost, test.path, test.body, test.csrf)
			req.Header.Set("Idempotency-Key", test.key)
			got := httptest.NewRecorder()
			handler.ServeHTTP(got, req)
			if got.Code != http.StatusBadRequest && test.name != "missing csrf" && test.name != "invalid path is opaque" {
				t.Fatalf("status=%d body=%s", got.Code, got.Body.String())
			}
			if test.name == "missing csrf" && got.Code != http.StatusForbidden {
				t.Fatalf("missing csrf status=%d body=%s", got.Code, got.Body.String())
			}
			if test.name == "invalid path is opaque" && got.Code != http.StatusNotFound {
				t.Fatalf("invalid path status=%d body=%s", got.Code, got.Body.String())
			}
			if got.Header().Get("Cache-Control") != "no-store" || service.activationCalls != before {
				t.Fatalf("cache=%q calls=%d before=%d", got.Header().Get("Cache-Control"), service.activationCalls, before)
			}
		})
	}
}

func TestDerivativePolicyActivationRouteMapsSafeConflictsAndFailures(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/libraries/" + authTestUUID(8) + "/derivative-policy/activations"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "conflict", err: derivativepolicy.ErrConflict, want: http.StatusConflict, code: "derivative_policy_conflict"},
		{name: "replay conflict", err: derivativepolicy.ErrReplayConflict, want: http.StatusConflict, code: "derivative_policy_replay_conflict"},
		{name: "unavailable", err: derivativepolicy.ErrUnavailable, want: http.StatusServiceUnavailable, code: "derivative_policy_unavailable"},
		{name: "unknown redacted", err: context.DeadlineExceeded, want: http.StatusInternalServerError, code: "derivative_policy_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubDerivativePolicyService{status: derivativepolicy.Status{State: derivativepolicy.StateActive, Generation: 3}, activationErr: test.err}
			handler := derivativePolicyTestHandler(identityService, service)
			request := authenticatedRequest(http.MethodPost, path, `{"expected_generation":2,"derivative_policy":{"mode":"recommended"}}`, true)
			request.Header.Set("Idempotency-Key", "activation-"+strings.ReplaceAll(test.name, " ", "-"))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
			if strings.Contains(response.Body.String(), "DeadlineExceeded") {
				t.Fatalf("service error leaked: %s", response.Body.String())
			}
		})
	}
}

type stubDerivativePolicyService struct {
	status          derivativepolicy.Status
	err             error
	actor           derivativepolicy.Actor
	calls           int
	activationInput derivativepolicy.ActivationInput
	activationCalls int
	activationErr   error
}

func (service *stubDerivativePolicyService) Status(_ context.Context, actor derivativepolicy.Actor, _ string) (derivativepolicy.Status, error) {
	service.calls++
	service.actor = actor
	return service.status, service.err
}

func (service *stubDerivativePolicyService) Activate(_ context.Context, actor derivativepolicy.Actor, input derivativepolicy.ActivationInput) (derivativepolicy.Status, error) {
	service.activationCalls++
	service.actor = actor
	service.activationInput = input
	return service.status, service.activationErr
}

func derivativePolicyTestHandler(identityService identity.Service, service derivativepolicy.Service) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, DerivativePolicy: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}
