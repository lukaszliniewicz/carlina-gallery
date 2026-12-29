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
)

const onboardingLibraryBody = `{"name":"Photos"}`

func TestInitialLibraryOnboardingRouteCreatesAndReplaysWithoutStoreDetails(t *testing.T) {
	t.Parallel()
	service := &stubOnboardingService{result: identity.OnboardingLibraryResult{
		Created: true,
		Membership: identity.Membership{
			LibraryID: authTestUUID(16), LibraryKey: "photos", LibraryName: "Photos",
			Role: identity.MembershipRoleOwner, LocationPrecision: identity.LocationExact, Revision: 1,
		},
	}}
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true))
	if created.Code != http.StatusCreated || service.calls != 1 || service.input.Name != "Photos" {
		t.Fatalf("create status=%d calls=%d input=%+v body=%s", created.Code, service.calls, service.input, created.Body.String())
	}
	if created.Header().Get("Cache-Control") != "no-store" || !strings.Contains(created.Body.String(), `"created":true`) ||
		strings.Contains(strings.ToLower(created.Body.String()), "store") || strings.Contains(created.Body.String(), "original_store_key") {
		t.Fatalf("create headers=%q body=%s", created.Header().Get("Cache-Control"), created.Body.String())
	}

	service.result.Created = false
	replayed := httptest.NewRecorder()
	handler.ServeHTTP(replayed, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true))
	if replayed.Code != http.StatusOK || service.calls != 2 || !strings.Contains(replayed.Body.String(), `"created":false`) {
		t.Fatalf("replay status=%d calls=%d body=%s", replayed.Code, service.calls, replayed.Body.String())
	}
	if service.session.ID != authTestUUID(1) || service.requestID == "" {
		t.Fatalf("service session=%+v requestID=%q", service.session, service.requestID)
	}
}

func TestInitialLibraryOnboardingRouteRequiresCurrentAdminAndUnsafeAuthorization(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		identity   *stubIdentityService
		request    *http.Request
		wantStatus int
	}{
		{
			name:       "current administrator",
			identity:   authenticatedStub(identity.SystemRoleAdmin),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true),
			wantStatus: http.StatusOK,
		},
		{
			name:       "expired or revoked session",
			identity:   &stubIdentityService{resolveErr: identity.ErrUnauthenticated},
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "wrong administrator",
			identity:   authenticatedStub(identity.SystemRoleUser),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "missing csrf",
			identity:   authenticatedStub(identity.SystemRoleAdmin),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, false),
			wantStatus: http.StatusForbidden,
		},
		{
			name:     "cross origin",
			identity: authenticatedStub(identity.SystemRoleAdmin),
			request: func() *http.Request {
				r := authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true)
				r.Header.Set("Origin", "https://attacker.example.test")
				r.Header.Set("Sec-Fetch-Site", "cross-site")
				return r
			}(),
			wantStatus: http.StatusForbidden,
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			localService := &stubOnboardingService{}
			handler := onboardingTestHandler(test.identity, localService)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.wantStatus, response.Body.String())
			}
			if test.wantStatus != http.StatusOK && localService.calls != 0 {
				t.Fatalf("calls=%d for rejected request", localService.calls)
			}
		})
	}
}

func TestInitialLibraryOnboardingRouteAcceptsOnlyAName(t *testing.T) {
	t.Parallel()
	bodies := []string{
		`{}`,
		`{"title":"Photos"}`,
		`{"name":null}`,
		`{"name":42}`,
		`{"name":"Photos","unknown":true}`,
		`{"name":"Photos","name":"Other"}`,
		onboardingLibraryBody + ` trailing`,
		`{"name":"` + strings.Repeat("x", maxOnboardingLibraryBodyBytes) + `"}`,
	}
	for _, body := range bodies {
		body := body
		t.Run(body, func(t *testing.T) {
			service := &stubOnboardingService{}
			handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", body, true))
			if response.Code != http.StatusBadRequest || service.calls != 0 || !strings.Contains(response.Body.String(), `"invalid_onboarding_input"`) {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, service.calls, response.Body.String())
			}
		})
	}
}

func TestInitialLibraryOnboardingRouteMapsDomainFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid", err: identity.ErrInvalidInput, wantStatus: http.StatusBadRequest, wantCode: "invalid_onboarding_input"},
		{name: "unauthenticated", err: identity.ErrUnauthenticated, wantStatus: http.StatusUnauthorized, wantCode: "authentication_required"},
		{name: "forbidden", err: identity.ErrForbidden, wantStatus: http.StatusForbidden, wantCode: "operation_forbidden"},
		{name: "conflict", err: identity.ErrConflict, wantStatus: http.StatusConflict, wantCode: "onboarding_conflict"},
		{name: "unavailable", err: identity.ErrOnboardingUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "onboarding_unavailable"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubOnboardingService{err: test.err}
			handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true))
			if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), `"`+test.wantCode+`"`) ||
				response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d body=%s cache=%q", response.Code, response.Body.String(), response.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestInitialLibraryOnboardingRouteReportsMissingServiceAsUnavailable(t *testing.T) {
	t.Parallel()
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", onboardingLibraryBody, true))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"onboarding_unavailable"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type stubOnboardingService struct {
	result    identity.OnboardingLibraryResult
	err       error
	calls     int
	session   identity.Session
	input     identity.CreateInitialLibraryInput
	requestID string
}

func (service *stubOnboardingService) CreateInitialLibrary(_ context.Context, session identity.Session,
	input identity.CreateInitialLibraryInput, requestID string,
) (identity.OnboardingLibraryResult, error) {
	service.calls++
	service.session = session
	service.input = input
	service.requestID = requestID
	return service.result, service.err
}

func onboardingTestHandler(identityService identity.Service, onboarding identity.OnboardingService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Onboarding: onboarding,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
