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

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
)

func TestRetentionRoutesExposeOnlySafePolicyAndHoldProjections(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubRetentionService{
		policy: retention.LibraryPolicy{LibraryID: authTestUUID(8), Generation: 3, EligibilityEnabled: true, ManagedEligibilityAfterDays: retention.ManagedEligibilityAfterDays},
		hold:   retention.HoldStatus{AssetID: authTestUUID(9), CurrentRevisionID: authTestUUID(10), LibraryID: authTestUUID(8), Generation: 4, Held: true, State: retention.Held},
	}
	handler := retentionTestHandler(identityService, service)
	policyPath := "/api/v1/libraries/" + authTestUUID(8) + "/retention-policy"
	holdPath := "/api/v1/gallery/assets/" + authTestUUID(9) + "/retention-hold"

	readPolicy := httptest.NewRecorder()
	handler.ServeHTTP(readPolicy, authenticatedRequest(http.MethodGet, policyPath, "", false))
	if readPolicy.Code != http.StatusOK || readPolicy.Header().Get("Cache-Control") != "no-store" ||
		readPolicy.Body.String() != `{"enabled":true,"generation":3,"managed_eligibility_after_days":30}`+"\n" {
		t.Fatalf("policy status=%d cache=%q body=%s", readPolicy.Code, readPolicy.Header().Get("Cache-Control"), readPolicy.Body.String())
	}

	setPolicy := authenticatedRequest(http.MethodPost, policyPath, `{"expected_generation":3,"enabled":false}`, true)
	setPolicy.Header.Set("Idempotency-Key", "policy-1")
	policyResponse := httptest.NewRecorder()
	handler.ServeHTTP(policyResponse, setPolicy)
	if policyResponse.Code != http.StatusOK || service.setCalls != 1 || service.policyInput.ExpectedGeneration != 3 ||
		service.policyInput.EligibilityEnabled || service.policyInput.IdempotencyKey != "policy-1" ||
		policyResponse.Body.String() != `{"enabled":true,"generation":3,"managed_eligibility_after_days":30}`+"\n" {
		t.Fatalf("set policy status=%d calls=%d input=%+v body=%s", policyResponse.Code, service.setCalls, service.policyInput, policyResponse.Body.String())
	}

	readHold := httptest.NewRecorder()
	handler.ServeHTTP(readHold, authenticatedRequest(http.MethodGet, holdPath, "", false))
	if readHold.Code != http.StatusOK || readHold.Body.String() != `{"retention_state":"held","held":true,"generation":4}`+"\n" {
		t.Fatalf("hold status=%d body=%s", readHold.Code, readHold.Body.String())
	}

	applyHold := authenticatedRequest(http.MethodPost, holdPath,
		`{"expected_revision_id":"`+authTestUUID(10)+`","expected_generation":4,"operation":"apply"}`, true)
	applyHold.Header.Set("Idempotency-Key", "hold-1")
	holdResponse := httptest.NewRecorder()
	handler.ServeHTTP(holdResponse, applyHold)
	if holdResponse.Code != http.StatusOK || service.applyCalls != 1 || service.holdInput.ExpectedRevisionID != authTestUUID(10) ||
		service.holdInput.ExpectedGeneration != 4 || service.holdInput.Operation != retention.ApplyHold || service.holdInput.IdempotencyKey != "hold-1" ||
		holdResponse.Body.String() != `{"retention_state":"held","held":true,"generation":4}`+"\n" {
		t.Fatalf("apply hold status=%d calls=%d input=%+v body=%s", holdResponse.Code, service.applyCalls, service.holdInput, holdResponse.Body.String())
	}
	for _, body := range []string{readPolicy.Body.String(), policyResponse.Body.String(), readHold.Body.String(), holdResponse.Body.String()} {
		for _, forbidden := range []string{"current_revision_id", "library_id", "retention_days", "external", "reason", "provider", "source", "deadline", "replayed"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("safe retention projection leaked %q: %s", forbidden, body)
			}
		}
	}
	if service.policyActor.CSRFHash != strings.ToLower(identityService.session.CSRFHash) || service.holdActor.CSRFHash != strings.ToLower(identityService.session.CSRFHash) ||
		service.policyActor.RequestID == "" || service.holdActor.RequestID == "" {
		t.Fatalf("actors=%+v %+v", service.policyActor, service.holdActor)
	}
}

func TestRetentionMutationsRequireCSRFIdempotencyAndExactBodies(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubRetentionService{}
	handler := retentionTestHandler(identityService, service)
	policyPath := "/api/v1/libraries/" + authTestUUID(8) + "/retention-policy"
	holdPath := "/api/v1/gallery/assets/" + authTestUUID(9) + "/retention-hold"
	policyBody := `{"expected_generation":0,"enabled":true}`
	holdBody := `{"expected_revision_id":"` + authTestUUID(10) + `","expected_generation":0,"operation":"apply"}`
	for _, test := range []struct {
		name, path, body string
		csrf             bool
		idempotency      string
		want             int
	}{
		{name: "policy missing csrf", path: policyPath, body: policyBody, csrf: false, idempotency: "policy", want: http.StatusForbidden},
		{name: "policy missing idempotency", path: policyPath, body: policyBody, csrf: true, want: http.StatusBadRequest},
		{name: "policy unknown field", path: policyPath, body: `{"expected_generation":0,"enabled":true,"extra":1}`, csrf: true, idempotency: "policy", want: http.StatusBadRequest},
		{name: "policy duplicate field", path: policyPath, body: `{"expected_generation":0,"enabled":true,"enabled":false}`, csrf: true, idempotency: "policy", want: http.StatusBadRequest},
		{name: "policy wrong enabled type", path: policyPath, body: `{"expected_generation":0,"enabled":"yes"}`, csrf: true, idempotency: "policy", want: http.StatusBadRequest},
		{name: "policy body too large", path: policyPath, body: `{"expected_generation":0,"enabled":true,"padding":"` + strings.Repeat("x", maximumRetentionCommandBodyBytes) + `"}`, csrf: true, idempotency: "policy", want: http.StatusRequestEntityTooLarge},
		{name: "hold missing csrf", path: holdPath, body: holdBody, csrf: false, idempotency: "hold", want: http.StatusForbidden},
		{name: "hold missing idempotency", path: holdPath, body: holdBody, csrf: true, want: http.StatusBadRequest},
		{name: "hold unknown field", path: holdPath, body: holdBody[:len(holdBody)-1] + `,"extra":1}`, csrf: true, idempotency: "hold", want: http.StatusBadRequest},
		{name: "hold apply reason", path: holdPath, body: holdBody[:len(holdBody)-1] + `,"closed_reason_category":"administrative"}`, csrf: true, idempotency: "hold", want: http.StatusBadRequest},
		{name: "hold invalid operation", path: holdPath, body: strings.Replace(holdBody, `"apply"`, `"purge"`, 1), csrf: true, idempotency: "hold", want: http.StatusBadRequest},
		{name: "hold body too large", path: holdPath, body: holdBody[:len(holdBody)-1] + `,"padding":"` + strings.Repeat("x", maximumRetentionCommandBodyBytes) + `"}`, csrf: true, idempotency: "hold", want: http.StatusRequestEntityTooLarge},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, test.path, test.body, test.csrf)
			if test.idempotency != "" {
				request.Header.Set("Idempotency-Key", test.idempotency)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
	if service.setCalls != 0 || service.applyCalls != 0 {
		t.Fatalf("invalid requests reached service: set=%d apply=%d", service.setCalls, service.applyCalls)
	}
}

func TestRetentionReleaseRequiresClosedAdministrativeReason(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubRetentionService{}
	handler := retentionTestHandler(identityService, service)
	body := `{"expected_revision_id":"` + authTestUUID(10) + `","expected_generation":1,"operation":"release","closed_reason_category":"administrative"}`
	request := authenticatedRequest(http.MethodPost, "/api/v1/gallery/assets/"+authTestUUID(9)+"/retention-hold", body, true)
	request.Header.Set("Idempotency-Key", "release-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.applyCalls != 1 || service.holdInput.Operation != retention.ReleaseHold ||
		service.holdInput.ClosedReasonCategory != retention.ClosedReasonAdministrative {
		t.Fatalf("status=%d calls=%d input=%+v body=%s", response.Code, service.applyCalls, service.holdInput, response.Body.String())
	}
}

func TestRetentionMapsAccessConflictsAndHidesErrors(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	policyPath := "/api/v1/libraries/" + authTestUUID(8) + "/retention-policy"
	holdPath := "/api/v1/gallery/assets/" + authTestUUID(9) + "/retention-hold"
	for _, test := range []struct {
		name, path, body string
		method           string
		err              error
		want             int
	}{
		{name: "policy read access opaque", path: policyPath, method: http.MethodGet, err: retention.ErrAccessDenied, want: http.StatusNotFound},
		{name: "policy write access forbidden", path: policyPath, method: http.MethodPost, body: `{"expected_generation":0,"enabled":true}`, err: retention.ErrAccessDenied, want: http.StatusForbidden},
		{name: "policy conflict", path: policyPath, method: http.MethodPost, body: `{"expected_generation":0,"enabled":true}`, err: retention.ErrGeneration, want: http.StatusConflict},
		{name: "hold not found", path: holdPath, method: http.MethodGet, err: retention.ErrNotFound, want: http.StatusNotFound},
		{name: "hold conflict", path: holdPath, method: http.MethodPost, body: `{"expected_revision_id":"` + authTestUUID(10) + `","expected_generation":0,"operation":"apply"}`, err: retention.ErrReplayConflict, want: http.StatusConflict},
		{name: "hold failure redacted", path: holdPath, method: http.MethodPost, body: `{"expected_revision_id":"` + authTestUUID(10) + `","expected_generation":0,"operation":"apply"}`, err: context.Canceled, want: http.StatusInternalServerError},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubRetentionService{policyErr: test.err, setErr: test.err, holdErr: test.err, applyErr: test.err}
			handler := retentionTestHandler(identityService, service)
			request := authenticatedRequest(test.method, test.path, test.body, test.method == http.MethodPost)
			if test.method == http.MethodPost {
				request.Header.Set("Idempotency-Key", "error-test")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || strings.Contains(response.Body.String(), "context canceled") {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

func TestRetentionCapabilityRequiresIdentityAndService(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubRetentionService{}
	for _, test := range []struct {
		name string
		id   identity.Service
		view retention.Service
		want string
	}{
		{name: "enabled", id: identityService, view: service, want: `"retention_policy_enabled":true`},
		{name: "identity missing", view: service, want: `"retention_policy_enabled":false`},
		{name: "service missing", id: identityService, want: `"retention_policy_enabled":false`},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			New(Dependencies{Config: config.Config{WebDirectory: t.TempDir()}, Identity: test.id, Retention: test.view, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubRetentionService struct {
	policy      retention.LibraryPolicy
	hold        retention.HoldStatus
	policyErr   error
	setErr      error
	holdErr     error
	applyErr    error
	policyActor retention.Actor
	holdActor   retention.Actor
	policyInput retention.PolicyInput
	holdInput   retention.HoldInput
	setCalls    int
	applyCalls  int
}

func (service *stubRetentionService) LibraryPolicy(_ context.Context, actor retention.Actor, _ string) (retention.LibraryPolicy, error) {
	service.policyActor = actor
	return service.policy, service.policyErr
}

func (service *stubRetentionService) SetLibraryPolicy(_ context.Context, actor retention.Actor, input retention.PolicyInput) (retention.LibraryPolicy, error) {
	service.policyActor = actor
	service.policyInput = input
	service.setCalls++
	return service.policy, service.setErr
}

func (service *stubRetentionService) HoldStatus(_ context.Context, actor retention.Actor, _ string) (retention.HoldStatus, error) {
	service.holdActor = actor
	return service.hold, service.holdErr
}

func (service *stubRetentionService) ApplyHold(_ context.Context, actor retention.Actor, input retention.HoldInput) (retention.HoldStatus, error) {
	service.holdActor = actor
	service.holdInput = input
	service.applyCalls++
	return service.hold, service.applyErr
}

func retentionTestHandler(identityService identity.Service, service retention.Service) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: ""}, Identity: identityService,
		Retention: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
