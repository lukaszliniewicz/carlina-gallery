package api

import (
	"bytes"
	"context"
	"errors"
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

func TestBootstrapStatusProjectsOnlyClaimedClosedOrGenericUnavailable(t *testing.T) {
	t.Parallel()
	expiresAt := authTestNow.Add(10 * time.Minute)
	for _, test := range []struct {
		name            string
		service         *stubBootstrapService
		cookie          string
		wantState       string
		wantCookieClear bool
	}{
		{name: "claimed", service: &stubBootstrapService{status: identity.BootstrapStatus{State: identity.BootstrapStateClaimed, ExpiresAt: &expiresAt}}, cookie: authTestSecret(70), wantState: "claimed"},
		{name: "closed", service: &stubBootstrapService{status: identity.BootstrapStatus{State: identity.BootstrapStateClosed}}, cookie: authTestSecret(71), wantState: "closed", wantCookieClear: true},
		{name: "expired backend state", service: &stubBootstrapService{status: identity.BootstrapStatus{State: identity.BootstrapStateExpired}}, cookie: authTestSecret(72), wantState: "unavailable", wantCookieClear: true},
		{name: "unknown credential error", service: &stubBootstrapService{statusErr: identity.ErrBootstrapUnavailable}, cookie: authTestSecret(73), wantState: "unavailable", wantCookieClear: true},
		{name: "already bootstrapped error", service: &stubBootstrapService{statusErr: identity.ErrAlreadyBootstrapped}, cookie: authTestSecret(74), wantState: "closed", wantCookieClear: true},
		{name: "service absent", wantState: "unavailable"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var bootstrap identity.BootstrapService
			if test.service != nil {
				bootstrap = test.service
			}
			handler := bootstrapTestHandler(t, bootstrap, authenticatedStub(identity.SystemRoleAdmin), io.Discard)
			request := httptest.NewRequest(http.MethodGet, "https://gallery.example.test/api/v1/bootstrap/status", nil)
			if test.cookie != "" {
				request.AddCookie(&http.Cookie{Name: "__Host-carlina-bootstrap", Value: test.cookie})
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(response.Body.String(), `"state":"`+test.wantState+`"`) {
				t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
			}
			if test.cookie != "" && strings.Contains(response.Body.String(), test.cookie) {
				t.Fatalf("status leaked bootstrap cookie: %s", response.Body.String())
			}
			if test.wantCookieClear {
				cookie := bootstrapResponseCookie(t, response, "__Host-carlina-bootstrap")
				if cookie.MaxAge >= 0 || !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" || cookie.SameSite != http.SameSiteStrictMode {
					t.Fatalf("clear cookie = %+v", cookie)
				}
			}
		})
	}
}

func TestBootstrapClaimSetsBoundedProtectedCookieAndNeverProjectsProof(t *testing.T) {
	t.Parallel()
	proof := authTestSecret(75)
	claimCookie := authTestSecret(76)
	expiresAt := authTestNow.Add(10 * time.Minute)
	service := &stubBootstrapService{claim: identity.BootstrapClaim{Cookie: claimCookie, ExpiresAt: expiresAt}}
	var logs bytes.Buffer
	handler := bootstrapTestHandler(t, service, authenticatedStub(identity.SystemRoleAdmin), &logs)
	request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/bootstrap/claim", strings.NewReader(`{"proof":"`+proof+`"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://gallery.example.test")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("X-Request-ID", "client-controlled-request-id")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || service.claimCalls != 1 || service.claimProof != proof ||
		service.claimRequestID == "" || service.claimRequestID == "client-controlled-request-id" ||
		response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"state":"claimed"`) {
		t.Fatalf("status=%d calls=%d requestID=%q body=%s", response.Code, service.claimCalls, service.claimRequestID, response.Body.String())
	}
	cookie := bootstrapResponseCookie(t, response, "__Host-carlina-bootstrap")
	if cookie.Value != claimCookie || !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" ||
		cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge < 590 {
		t.Fatalf("bootstrap cookie = %+v", cookie)
	}
	for _, forbidden := range []string{proof, claimCookie, "client-controlled-request-id"} {
		if strings.Contains(response.Body.String(), forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("bootstrap secret/request identifier leaked %q: body=%s logs=%s", forbidden, response.Body.String(), logs.String())
		}
	}
}

func TestBootstrapClaimRejectsCrossOriginMalformedAndOversizedBodies(t *testing.T) {
	t.Parallel()
	proof := authTestSecret(77)
	for _, test := range []struct {
		name        string
		body        string
		contentType string
		origin      string
		fetchSite   string
		want        int
	}{
		{name: "cross origin", body: `{"proof":"` + proof + `"}`, contentType: "application/json", origin: "https://attacker.example.test", fetchSite: "cross-site", want: http.StatusForbidden},
		{name: "unknown field", body: `{"proof":"` + proof + `","extra":true}`, contentType: "application/json", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusBadRequest},
		{name: "trailing document", body: `{"proof":"` + proof + `"} {}`, contentType: "application/json", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusBadRequest},
		{name: "proof query ignored and rejected", body: `{"proof":"` + proof + `"}`, contentType: "application/json", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusBadRequest},
		{name: "not json", body: `proof=` + proof, contentType: "application/x-www-form-urlencoded", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusUnsupportedMediaType},
		{name: "bounded body", body: `{"proof":"` + strings.Repeat("a", maximumBootstrapClaimBodyBytes) + `"}`, contentType: "application/json", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusRequestEntityTooLarge},
		{name: "malformed proof", body: `{"proof":"not-an-opaque-secret"}`, contentType: "application/json", origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusConflict},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := &stubBootstrapService{}
			handler := bootstrapTestHandler(t, service, authenticatedStub(identity.SystemRoleAdmin), io.Discard)
			path := "https://gallery.example.test/api/v1/bootstrap/claim"
			if test.name == "proof query ignored and rejected" {
				path += "?proof=" + proof
			}
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || service.claimCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d calls=%d headers=%v body=%s", response.Code, test.want, service.claimCalls, response.Header(), response.Body.String())
			}
		})
	}
}

func TestBootstrapRoutesWithoutServiceUseGenericUnavailableProjection(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	handler := bootstrapTestHandler(t, nil, identityService, io.Discard)
	for _, test := range []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{method: http.MethodGet, path: "/api/v1/bootstrap/status", want: http.StatusOK},
		{method: http.MethodPost, path: "/api/v1/bootstrap/claim", body: `{"proof":"` + authTestSecret(82) + `"}`, want: http.StatusServiceUnavailable},
		{method: http.MethodPost, path: "/api/v1/bootstrap/administrator", body: `{"username":"first.admin","display_name":"First Administrator","email":"admin@example.test","password":"a long bootstrap password"}`, want: http.StatusServiceUnavailable},
	} {
		test := test
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			request := httptest.NewRequest(test.method, "https://gallery.example.test"+test.path, strings.NewReader(test.body))
			if test.method == http.MethodPost {
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Origin", "https://gallery.example.test")
				request.Header.Set("Sec-Fetch-Site", "same-origin")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			projected := strings.Contains(response.Body.String(), "bootstrap_unavailable")
			if test.method == http.MethodGet {
				projected = strings.Contains(response.Body.String(), `"state":"unavailable"`)
			}
			if response.Code != test.want || !projected || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d headers=%v body=%s", response.Code, test.want, response.Header(), response.Body.String())
			}
		})
	}
}

func TestBootstrapAdministratorIssuesNormalSessionAndClearsBootstrapCookie(t *testing.T) {
	t.Parallel()
	bootstrapCookie := authTestSecret(78)
	issued := identity.IssuedSession{
		Session: identity.Session{ID: authTestUUID(75), User: authTestUser(identity.SystemRoleAdmin), CreatedAt: authTestNow,
			LastSeenAt: authTestNow, IdleExpiresAt: authTestNow.Add(30 * time.Minute), AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour)},
		Token: authTestSecret(79), CSRFToken: authTestSecret(80),
	}
	service := &stubBootstrapService{issued: issued}
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	identityService.memberships = []identity.Membership{{LibraryID: authTestUUID(76), LibraryName: "Photos"}}
	var logs bytes.Buffer
	handler := bootstrapTestHandler(t, service, identityService, &logs)
	password := "a long bootstrap password"
	request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/bootstrap/administrator",
		strings.NewReader(`{"username":"first.admin","display_name":"First Administrator","email":"admin@example.test","password":"`+password+`"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://gallery.example.test")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.AddCookie(&http.Cookie{Name: "__Host-carlina-bootstrap", Value: bootstrapCookie})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.adminCalls != 1 || service.adminCookie != bootstrapCookie ||
		service.adminInput.Username != "first.admin" || string(service.adminInput.Password) != password ||
		!strings.Contains(response.Body.String(), `"authenticated":true`) || !strings.Contains(response.Body.String(), `"csrf_token":"`+issued.CSRFToken+`"`) {
		t.Fatalf("status=%d calls=%d input=%+v body=%s", response.Code, service.adminCalls, service.adminInput, response.Body.String())
	}
	for _, cookie := range []struct {
		name     string
		httpOnly bool
	}{
		{name: "__Host-carlina-session", httpOnly: true},
		{name: "__Host-carlina-csrf", httpOnly: false},
	} {
		actual := bootstrapResponseCookie(t, response, cookie.name)
		if actual.HttpOnly != cookie.httpOnly || !actual.Secure || actual.Path != "/" || actual.SameSite != http.SameSiteStrictMode {
			t.Fatalf("%s cookie = %+v", cookie.name, actual)
		}
	}
	cleared := bootstrapResponseCookie(t, response, "__Host-carlina-bootstrap")
	if cleared.MaxAge >= 0 || !cleared.HttpOnly || !cleared.Secure || cleared.Path != "/" || cleared.SameSite != http.SameSiteStrictMode {
		t.Fatalf("bootstrap clear cookie = %+v", cleared)
	}
	for _, forbidden := range []string{bootstrapCookie, password, issued.Token} {
		if strings.Contains(response.Body.String(), forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("bootstrap administrator projection leaked %q: body=%s logs=%s", forbidden, response.Body.String(), logs.String())
		}
	}
}

func TestBootstrapAdministratorRejectsOriginAndProjectsErrorsGenerically(t *testing.T) {
	t.Parallel()
	cookie := authTestSecret(81)
	for _, test := range []struct {
		name      string
		service   *stubBootstrapService
		identity  identity.Service
		origin    string
		fetchSite string
		want      int
		wantCode  string
	}{
		{name: "origin rejection", service: &stubBootstrapService{}, identity: authenticatedStub(identity.SystemRoleAdmin), origin: "https://attacker.example.test", fetchSite: "cross-site", want: http.StatusForbidden, wantCode: "cross_site_request_blocked"},
		{name: "unavailable credential", service: &stubBootstrapService{adminErr: identity.ErrBootstrapUnavailable}, identity: authenticatedStub(identity.SystemRoleAdmin), origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusConflict, wantCode: "bootstrap_unavailable"},
		{name: "closed", service: &stubBootstrapService{adminErr: identity.ErrAlreadyBootstrapped}, identity: authenticatedStub(identity.SystemRoleAdmin), origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusConflict, wantCode: "bootstrap_unavailable"},
		{name: "internal error", service: &stubBootstrapService{adminErr: errors.New("database secret bootstrap failure")}, identity: authenticatedStub(identity.SystemRoleAdmin), origin: "https://gallery.example.test", fetchSite: "same-origin", want: http.StatusServiceUnavailable, wantCode: "bootstrap_unavailable"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			handler := bootstrapTestHandler(t, test.service, test.identity, &logs)
			request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/bootstrap/administrator",
				strings.NewReader(`{"username":"first.admin","display_name":"First Administrator","email":"admin@example.test","password":"a long bootstrap password"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			request.AddCookie(&http.Cookie{Name: "__Host-carlina-bootstrap", Value: cookie})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.wantCode+`"`) ||
				strings.Contains(response.Body.String(), "database secret bootstrap failure") || strings.Contains(logs.String(), "database secret bootstrap failure") {
				t.Fatalf("status=%d want=%d body=%s logs=%s", response.Code, test.want, response.Body.String(), logs.String())
			}
			if test.name == "origin rejection" && test.service.adminCalls != 0 {
				t.Fatalf("origin rejection called bootstrap authority %d times", test.service.adminCalls)
			}
		})
	}
}

func bootstrapTestHandler(t *testing.T, bootstrap identity.BootstrapService, identityService identity.Service, output io.Writer) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config:    config.Config{Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test", AuthCookieSecure: true},
		Bootstrap: bootstrap, Identity: identityService, Logger: slog.New(slog.NewTextHandler(output, nil)),
		Now: func() time.Time { return authTestNow },
	})
}

func bootstrapResponseCookie(t *testing.T, response *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("response cookies %v do not contain %q", response.Result().Cookies(), name)
	return nil
}

type stubBootstrapService struct {
	status         identity.BootstrapStatus
	claim          identity.BootstrapClaim
	issued         identity.IssuedSession
	statusErr      error
	claimErr       error
	adminErr       error
	claimCalls     int
	adminCalls     int
	claimProof     string
	claimRequestID string
	adminCookie    string
	adminInput     identity.BootstrapInput
}

func (service *stubBootstrapService) IssueBootstrapProof(context.Context, string) (identity.IssuedBootstrapProof, error) {
	return identity.IssuedBootstrapProof{}, errors.New("not exposed through HTTP")
}

func (service *stubBootstrapService) RotateBootstrapProof(context.Context, string) (identity.IssuedBootstrapProof, error) {
	return identity.IssuedBootstrapProof{}, errors.New("not exposed through HTTP")
}

func (service *stubBootstrapService) ClaimBootstrapProof(_ context.Context, proof, requestID string) (identity.BootstrapClaim, error) {
	service.claimCalls++
	service.claimProof = proof
	service.claimRequestID = requestID
	return service.claim, service.claimErr
}

func (service *stubBootstrapService) BootstrapStatus(context.Context, string) (identity.BootstrapStatus, error) {
	return service.status, service.statusErr
}

func (service *stubBootstrapService) CreateBootstrapAdmin(_ context.Context, cookie string, input identity.BootstrapInput, _ string, _ string) (identity.IssuedSession, error) {
	service.adminCalls++
	service.adminCookie = cookie
	service.adminInput = identity.BootstrapInput{
		Username: input.Username, DisplayName: input.DisplayName, Email: input.Email, Password: append([]byte(nil), input.Password...),
	}
	return service.issued, service.adminErr
}

var _ identity.BootstrapService = (*stubBootstrapService)(nil)
