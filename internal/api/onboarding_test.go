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
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

const recommendedOnboardingLibraryBody = `{"name":"Photos","derivative_policy":{"mode":"recommended"}}`
const recommendedOnboardingPreviewBody = `{"derivative_policy":{"mode":"recommended"}}`

func TestInitialLibraryOnboardingPreviewRouteReturnsExactSafeEnvelope(t *testing.T) {
	t.Parallel()

	// A nil onboarding service proves that preview is pure and does not invoke
	// or persist through the create service.
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil)
	recommended := httptest.NewRecorder()
	handler.ServeHTTP(recommended, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, true))
	wantRecommended := `{"initial_automatic_outputs":0,"initial_generated_storage_bytes":0,"future_automatic_outputs_max":0,"future_storage_estimate":"media_required","future_duration_estimate":"measurements_required"}
`
	if recommended.Code != http.StatusOK || recommended.Header().Get("Cache-Control") != "no-store" || recommended.Body.String() != wantRecommended {
		t.Fatalf("recommended preview status=%d cache=%q body=%q", recommended.Code, recommended.Header().Get("Cache-Control"), recommended.Body.String())
	}
	for _, forbidden := range []string{"/", "policy_digest", "worker", "codec", "capacity", "eta"} {
		if strings.Contains(strings.ToLower(recommended.Body.String()), forbidden) {
			t.Fatalf("preview leaked %q: %s", forbidden, recommended.Body.String())
		}
	}

	advancedBody := `{"derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"catalogue","fallback_formats":["avif","jpeg"],"quality":"maximum"}}`
	advanced := httptest.NewRecorder()
	handler.ServeHTTP(advanced, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", advancedBody, true))
	wantAdvanced := `{"initial_automatic_outputs":0,"initial_generated_storage_bytes":0,"future_automatic_outputs_max":0,"future_storage_estimate":"media_required","future_duration_estimate":"measurements_required"}
`
	if advanced.Code != http.StatusOK || advanced.Header().Get("Cache-Control") != "no-store" || advanced.Body.String() != wantAdvanced {
		t.Fatalf("advanced preview status=%d cache=%q body=%q", advanced.Code, advanced.Header().Get("Cache-Control"), advanced.Body.String())
	}
}

func TestInitialLibraryOnboardingPreviewRouteRequiresCurrentAdminAndUnsafeAuthorization(t *testing.T) {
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
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, true),
			wantStatus: http.StatusOK,
		},
		{
			name:       "expired or revoked session",
			identity:   &stubIdentityService{resolveErr: identity.ErrUnauthenticated},
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, true),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "wrong administrator",
			identity:   authenticatedStub(identity.SystemRoleUser),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, true),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "missing csrf",
			identity:   authenticatedStub(identity.SystemRoleAdmin),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, false),
			wantStatus: http.StatusForbidden,
		},
		{
			name:     "cross origin",
			identity: authenticatedStub(identity.SystemRoleAdmin),
			request: func() *http.Request {
				r := authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", recommendedOnboardingPreviewBody, true)
				r.Header.Set("Origin", "https://attacker.example.test")
				r.Header.Set("Sec-Fetch-Site", "cross-site")
				return r
			}(),
			wantStatus: http.StatusForbidden,
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			response := httptest.NewRecorder()
			onboardingTestHandler(test.identity, nil).ServeHTTP(response, test.request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.wantStatus, response.Body.String())
			}
		})
	}
}

func TestInitialLibraryOnboardingPreviewRouteRejectsNonExactInput(t *testing.T) {
	t.Parallel()
	bodies := []string{
		`{}`,
		`{"name":"Photos"}`,
		`{"derivative_policy":null}`,
		`{"derivative_policy":42}`,
		`{"derivative_policy":{"mode":"unsupported"}}`,
		`{"derivative_policy":{"mode":"recommended","quality":"balanced"}}`,
		`{"derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["jpeg"],"quality":"balanced","extra":true}}`,
		`{"derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["jpeg"],"quality":"balanced","quality":"maximum"}}`,
		`{"derivative_policy":{"mode":"recommended"},"derivative_policy":{"mode":"recommended"}}`,
		recommendedOnboardingPreviewBody + ` trailing`,
		`{"derivative_policy":{"mode":"recommended"},"extra":true}`,
		recommendedOnboardingPreviewBody + strings.Repeat("x", maxOnboardingLibraryBodyBytes),
	}
	for _, body := range bodies {
		body := body
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			response := httptest.NewRecorder()
			onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil).ServeHTTP(response,
				authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library/preview", body, true))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"invalid_onboarding_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestInitialLibraryOnboardingRouteCreatesAndReplaysWithoutStoreDetails(t *testing.T) {
	t.Parallel()
	service := &stubOnboardingService{result: identity.OnboardingLibraryResult{
		Created: true,
		Membership: identity.Membership{
			LibraryID: authTestUUID(16), LibraryKey: "photos", LibraryName: "Photos",
			Role: identity.MembershipRoleOwner, LocationPrecision: places.PrecisionExact, Revision: 1,
		},
	}}
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true))
	if created.Code != http.StatusCreated || service.calls != 1 || service.input.Name != "Photos" || service.input.DerivativePolicy.Mode != "recommended" {
		t.Fatalf("create status=%d calls=%d input=%+v body=%s", created.Code, service.calls, service.input, created.Body.String())
	}
	if created.Header().Get("Cache-Control") != "no-store" || !strings.Contains(created.Body.String(), `"created":true`) ||
		strings.Contains(strings.ToLower(created.Body.String()), "store") || strings.Contains(created.Body.String(), "original_store_key") {
		t.Fatalf("create headers=%q body=%s", created.Header().Get("Cache-Control"), created.Body.String())
	}

	service.result.Created = false
	replayed := httptest.NewRecorder()
	handler.ServeHTTP(replayed, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", `{"derivative_policy":{"mode":"recommended"},"name":"Photos"}`, true))
	if replayed.Code != http.StatusOK || service.calls != 2 || !strings.Contains(replayed.Body.String(), `"created":false`) {
		t.Fatalf("replay status=%d calls=%d body=%s", replayed.Code, service.calls, replayed.Body.String())
	}
	if service.session.ID != authTestUUID(1) || service.requestID == "" {
		t.Fatalf("service session=%+v requestID=%q", service.session, service.requestID)
	}
}

func TestInitialLibraryOnboardingRouteAcceptsOnlyCanonicalAdvancedPolicy(t *testing.T) {
	t.Parallel()
	service := &stubOnboardingService{}
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	body := `{"name":"Photos","derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","fallback_formats":["avif","jpeg"],"quality":"maximum"}}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", body, true))
	if response.Code != http.StatusOK || service.calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, service.calls, response.Body.String())
	}
	selection := service.input.DerivativePolicy
	if selection.Mode != "advanced" || selection.PreferredFormat != "jxl" || selection.JPEGCompatibility != "on_demand" ||
		selection.Quality != "maximum" ||
		len(selection.FallbackFormats) != 2 || selection.FallbackFormats[0] != "avif" || selection.FallbackFormats[1] != "jpeg" {
		t.Fatalf("advanced selection = %+v", selection)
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
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true),
			wantStatus: http.StatusOK,
		},
		{
			name:       "expired or revoked session",
			identity:   &stubIdentityService{resolveErr: identity.ErrUnauthenticated},
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "wrong administrator",
			identity:   authenticatedStub(identity.SystemRoleUser),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "missing csrf",
			identity:   authenticatedStub(identity.SystemRoleAdmin),
			request:    authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, false),
			wantStatus: http.StatusForbidden,
		},
		{
			name:     "cross origin",
			identity: authenticatedStub(identity.SystemRoleAdmin),
			request: func() *http.Request {
				r := authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true)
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

func TestInitialLibraryOnboardingRouteRejectsAnythingOtherThanExactNameAndTypedPolicy(t *testing.T) {
	t.Parallel()
	bodies := []string{
		`{}`,
		`{"title":"Photos"}`,
		`{"name":"Photos"}`,
		`{"derivative_policy":{"mode":"recommended"}}`,
		`{"name":null}`,
		`{"name":"Photos","derivative_policy":null}`,
		`{"name":42}`,
		`{"name":"Photos","derivative_policy":42}`,
		`{"name":"Photos","derivative_policy":{"mode":"unsupported"}}`,
		`{"name":"Photos","derivative_policy":{"mode":"recommended","quality":"balanced"}}`,
		`{"name":"Photos","derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["jpeg"],"quality":"balanced","extra":true}}`,
		`{"name":"Photos","derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["jpeg"],"quality":"balanced","quality":"maximum"}}`,
		`{"name":"Photos","derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["jpeg","avif"],"quality":"balanced"}}`,
		`{"name":"Photos","derivative_policy":{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","prewarm_browsing":true,"prewarm_full_screen":false,"fallback_formats":["avif"],"quality":"balanced"}}`,
		`{"name":"Photos","derivative_policy":{"mode":"recommended"},"name":"Other"}`,
		recommendedOnboardingLibraryBody + ` trailing`,
		`{"name":"` + strings.Repeat("x", maxOnboardingLibraryBodyBytes) + `","derivative_policy":{"mode":"recommended"}}`,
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
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true))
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
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/onboarding/library", recommendedOnboardingLibraryBody, true))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"onboarding_unavailable"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestInitialOnboardingStatusRouteReturnsOnlyClosedProgressFlags(t *testing.T) {
	t.Parallel()
	service := &stubOnboardingService{status: identity.InitialOnboardingStatus{AIActive: true}}
	handler := onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/onboarding/status", "", false))
	if response.Code != http.StatusOK || service.statusCalls != 1 || service.session.ID != authTestUUID(1) {
		t.Fatalf("status=%d calls=%d session=%+v body=%s", response.Code, service.statusCalls, service.session, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"ai_active":true`) ||
		!strings.Contains(response.Body.String(), `"ai_skipped":false`) || strings.Contains(response.Body.String(), "revision") ||
		strings.Contains(response.Body.String(), "credential") {
		t.Fatalf("headers=%q body=%s", response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func TestInitialOnboardingStatusRouteRequiresCurrentAdministrator(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		identity   *stubIdentityService
		wantStatus int
	}{
		{name: "expired", identity: &stubIdentityService{resolveErr: identity.ErrUnauthenticated}, wantStatus: http.StatusUnauthorized},
		{name: "non-admin", identity: authenticatedStub(identity.SystemRoleUser), wantStatus: http.StatusForbidden},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubOnboardingService{}
			response := httptest.NewRecorder()
			onboardingTestHandler(test.identity, service).ServeHTTP(response,
				authenticatedRequest(http.MethodGet, "/api/v1/onboarding/status", "", false))
			if response.Code != test.wantStatus || service.statusCalls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, service.statusCalls, response.Body.String())
			}
		})
	}
}

func TestInitialOnboardingAISkipRouteIsExactAndCSRFProtected(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		identity    *stubIdentityService
		body        string
		csrf        bool
		contentType string
		wantStatus  int
	}{
		{name: "accepted", identity: authenticatedStub(identity.SystemRoleAdmin), body: `{}`, csrf: true, wantStatus: http.StatusOK},
		{name: "rejected missing csrf", identity: authenticatedStub(identity.SystemRoleAdmin), body: `{}`, wantStatus: http.StatusForbidden},
		{name: "rejected non-admin", identity: authenticatedStub(identity.SystemRoleUser), body: `{}`, csrf: true, wantStatus: http.StatusForbidden},
		{name: "rejected null", identity: authenticatedStub(identity.SystemRoleAdmin), body: `null`, csrf: true, wantStatus: http.StatusBadRequest},
		{name: "rejected field", identity: authenticatedStub(identity.SystemRoleAdmin), body: `{"skipped":true}`, csrf: true, wantStatus: http.StatusBadRequest},
		{name: "rejected trailing", identity: authenticatedStub(identity.SystemRoleAdmin), body: `{} trailing`, csrf: true, wantStatus: http.StatusBadRequest},
		{name: "rejected media type", identity: authenticatedStub(identity.SystemRoleAdmin), body: `{}`, csrf: true, contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubOnboardingService{status: identity.InitialOnboardingStatus{AISkipped: true}}
			request := authenticatedRequest(http.MethodPost, "/api/v1/onboarding/ai/skip", test.body, test.csrf)
			if test.contentType != "" {
				request.Header.Set("Content-Type", test.contentType)
			}
			response := httptest.NewRecorder()
			onboardingTestHandler(test.identity, service).ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.wantStatus, response.Body.String())
			}
			if (test.wantStatus == http.StatusOK) != (service.skipCalls == 1) {
				t.Fatalf("skip calls=%d for status=%d", service.skipCalls, response.Code)
			}
			if test.wantStatus == http.StatusOK && (!strings.Contains(response.Body.String(), `"ai_skipped":true`) || service.requestID == "") {
				t.Fatalf("body=%s requestID=%q", response.Body.String(), service.requestID)
			}
		})
	}
}

func TestInitialOnboardingProgressRoutesMapDomainFailuresAndMissingService(t *testing.T) {
	t.Parallel()
	for _, route := range []struct {
		name   string
		method string
		path   string
		body   string
		csrf   bool
	}{
		{name: "status", method: http.MethodGet, path: "/api/v1/onboarding/status"},
		{name: "skip", method: http.MethodPost, path: "/api/v1/onboarding/ai/skip", body: `{}`, csrf: true},
	} {
		route := route
		t.Run(route.name, func(t *testing.T) {
			for _, test := range []struct {
				name       string
				err        error
				wantStatus int
			}{
				{name: "unauthenticated", err: identity.ErrUnauthenticated, wantStatus: http.StatusUnauthorized},
				{name: "forbidden", err: identity.ErrForbidden, wantStatus: http.StatusForbidden},
				{name: "conflict", err: identity.ErrConflict, wantStatus: http.StatusConflict},
				{name: "unavailable", err: identity.ErrOnboardingUnavailable, wantStatus: http.StatusServiceUnavailable},
			} {
				test := test
				t.Run(test.name, func(t *testing.T) {
					response := httptest.NewRecorder()
					onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), &stubOnboardingService{err: test.err}).ServeHTTP(response,
						authenticatedRequest(route.method, route.path, route.body, route.csrf))
					if response.Code != test.wantStatus || response.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
					}
				})
			}
			response := httptest.NewRecorder()
			onboardingTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil).ServeHTTP(response,
				authenticatedRequest(route.method, route.path, route.body, route.csrf))
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing service status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubOnboardingService struct {
	result      identity.OnboardingLibraryResult
	status      identity.InitialOnboardingStatus
	err         error
	calls       int
	statusCalls int
	skipCalls   int
	session     identity.Session
	input       identity.CreateInitialLibraryInput
	requestID   string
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

func (service *stubOnboardingService) InitialOnboardingStatus(_ context.Context, session identity.Session) (identity.InitialOnboardingStatus, error) {
	service.statusCalls++
	service.session = session
	return service.status, service.err
}

func (service *stubOnboardingService) SkipInitialLibraryAI(_ context.Context, session identity.Session, requestID string) (identity.InitialOnboardingStatus, error) {
	service.skipCalls++
	service.session = session
	service.requestID = requestID
	return service.status, service.err
}

func onboardingTestHandler(identityService identity.Service, onboarding identity.OnboardingService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Onboarding: onboarding,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
