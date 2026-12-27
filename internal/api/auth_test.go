package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

var authTestNow = time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)

func TestLocalLoginSetsProtectedCookies(t *testing.T) {
	t.Parallel()
	csrf := authTestSecret(1)
	service := &stubIdentityService{
		issued: identity.IssuedSession{
			Session: identity.Session{
				ID: authTestUUID(1), User: authTestUser(identity.SystemRoleAdmin),
				CreatedAt: authTestNow, LastSeenAt: authTestNow,
				IdleExpiresAt: authTestNow.Add(30 * time.Minute), AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour),
			},
			Token: authTestSecret(2), CSRFToken: csrf,
		},
		memberships: []identity.Membership{{LibraryID: authTestUUID(3), LibraryName: "Photos"}},
	}
	handler := authTestHandler(t, service, config.Config{
		Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test", AuthCookieSecure: true,
	})
	request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"a long test password"}`))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	request.Header.Set("Origin", "https://gallery.example.test")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"authenticated":true`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if service.loginUsername != "admin" || string(service.loginPassword) != "a long test password" {
		t.Fatalf("login input = %q, %q", service.loginUsername, service.loginPassword)
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("cookies = %+v", cookies)
	}
	byName := map[string]*http.Cookie{}
	for _, cookie := range cookies {
		byName[cookie.Name] = cookie
		if !cookie.Secure || cookie.Path != "/" || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge < 86390 {
			t.Errorf("cookie = %+v", cookie)
		}
	}
	if !byName["__Host-carlina-session"].HttpOnly || byName["__Host-carlina-csrf"].HttpOnly {
		t.Fatalf("cookie protections = %+v", byName)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", response.Header().Get("Cache-Control"))
	}
}

func TestLoginRejectsCrossSiteAndNonJSONRequests(t *testing.T) {
	t.Parallel()
	service := &stubIdentityService{}
	handler := authTestHandler(t, service, config.Config{
		Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test", AuthCookieSecure: true,
	})
	tests := []struct {
		name        string
		contentType string
		origin      string
		fetchSite   string
		wantStatus  int
	}{
		{name: "cross origin", contentType: "application/json", origin: "https://attacker.example", fetchSite: "cross-site", wantStatus: http.StatusForbidden},
		{name: "same site different origin", contentType: "application/json", origin: "https://evil.gallery.example.test", fetchSite: "same-site", wantStatus: http.StatusForbidden},
		{name: "form", contentType: "application/x-www-form-urlencoded", origin: "https://gallery.example.test", fetchSite: "same-origin", wantStatus: http.StatusUnsupportedMediaType},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/auth/login",
				strings.NewReader(`{"username":"admin","password":"long enough password"}`))
			request.Header.Set("Content-Type", test.contentType)
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.wantStatus, response.Body.String())
			}
		})
	}
	if service.loginCalls != 0 {
		t.Fatalf("authentication called %d times", service.loginCalls)
	}
}

func TestSessionRepairsMissingCSRFToken(t *testing.T) {
	t.Parallel()
	service := authenticatedStub(identity.SystemRoleUser)
	service.refreshedCSRF = authTestSecret(9)
	handler := authTestHandler(t, service, config.Config{Environment: "test", WebDirectory: t.TempDir()})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/auth/session", nil)
	request.AddCookie(&http.Cookie{Name: "carlina-session", Value: authTestSecret(2)})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.refreshCalls != 1 ||
		!strings.Contains(response.Body.String(), service.refreshedCSRF) {
		t.Fatalf("status=%d refresh=%d body=%s", response.Code, service.refreshCalls, response.Body.String())
	}
	if len(response.Result().Cookies()) != 1 || response.Result().Cookies()[0].Name != "carlina-csrf" {
		t.Fatalf("cookies = %+v", response.Result().Cookies())
	}
}

func TestSessionStorageFailureIsNotReportedAsAnonymous(t *testing.T) {
	t.Parallel()
	service := authenticatedStub(identity.SystemRoleUser)
	service.resolveErr = errors.New("database unavailable")
	handler := authTestHandler(t, service, config.Config{Environment: "test", WebDirectory: t.TempDir()})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/auth/session", nil)
	request.AddCookie(&http.Cookie{Name: "carlina-session", Value: authTestSecret(2)})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), `"code":"session_failed"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestIncompleteLoginRevokesNewSession(t *testing.T) {
	t.Parallel()
	service := &stubIdentityService{
		issued: identity.IssuedSession{
			Session: identity.Session{
				ID: authTestUUID(1), User: authTestUser(identity.SystemRoleAdmin),
				CreatedAt: authTestNow, LastSeenAt: authTestNow,
				IdleExpiresAt: authTestNow.Add(30 * time.Minute), AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour),
			},
			Token: authTestSecret(2), CSRFToken: authTestSecret(1),
		},
		membershipsErr: errors.New("database unavailable"),
	}
	handler := authTestHandler(t, service, config.Config{Environment: "test", WebDirectory: t.TempDir()})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"a long test password"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || service.revokeCalls != 1 {
		t.Fatalf("status=%d revokeCalls=%d body=%s", response.Code, service.revokeCalls, response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("cookies = %+v", cookies)
	}
}

func TestLogoutRequiresMatchingDatabaseBoundCSRF(t *testing.T) {
	t.Parallel()
	service := authenticatedStub(identity.SystemRoleUser)
	handler := authTestHandler(t, service, config.Config{Environment: "test", WebDirectory: t.TempDir()})
	for _, withCSRF := range []bool{false, true} {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		request.AddCookie(&http.Cookie{Name: "carlina-session", Value: authTestSecret(2)})
		if withCSRF {
			request.AddCookie(&http.Cookie{Name: "carlina-csrf", Value: authTestSecret(1)})
			request.Header.Set("X-CSRF-Token", authTestSecret(1))
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		want := http.StatusForbidden
		if withCSRF {
			want = http.StatusOK
		}
		if response.Code != want {
			t.Fatalf("withCSRF=%v status=%d want=%d body=%s", withCSRF, response.Code, want, response.Body.String())
		}
	}
	if service.revokeCalls != 1 {
		t.Fatalf("revoke calls = %d", service.revokeCalls)
	}
}

func TestAdminAndMapFilterRoutesEnforceRoleAndCSRF(t *testing.T) {
	t.Parallel()
	userService := authenticatedStub(identity.SystemRoleUser)
	userHandler := authTestHandler(t, userService, config.Config{Environment: "test", WebDirectory: t.TempDir()})
	request := authenticatedRequest(http.MethodGet, "/api/v1/admin/users", "", false)
	response := httptest.NewRecorder()
	userHandler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("non-admin status=%d body=%s", response.Code, response.Body.String())
	}

	adminService := authenticatedStub(identity.SystemRoleAdmin)
	adminService.users = []identity.User{adminService.session.User}
	adminService.mapToken = authTestSecret(8)
	adminService.mapExpiry = authTestNow.Add(5 * time.Minute)
	adminHandler := authTestHandler(t, adminService, config.Config{Environment: "test", WebDirectory: t.TempDir()})

	create := authenticatedRequest(http.MethodPost, "/api/v1/admin/users",
		`{"username":"second.user","display_name":"Second User","system_role":"user","password":"another long password"}`, true)
	created := httptest.NewRecorder()
	adminHandler.ServeHTTP(created, create)
	if created.Code != http.StatusCreated || adminService.createCalls != 1 {
		t.Fatalf("create status=%d calls=%d body=%s", created.Code, adminService.createCalls, created.Body.String())
	}

	filter := authenticatedRequest(http.MethodPost, "/api/v1/maps/filter", `{"library_ids":[],"selector":{"version":7,"scalar":{}}}`, true)
	filtered := httptest.NewRecorder()
	adminHandler.ServeHTTP(filtered, filter)
	if filtered.Code != http.StatusCreated || !strings.Contains(filtered.Body.String(), adminService.mapToken) || adminService.mapFilterCalls != 1 {
		t.Fatalf("filter status=%d body=%s", filtered.Code, filtered.Body.String())
	}

	for name, body := range map[string]string{
		"missing selector":       `{"library_ids":[]}`,
		"null selector":          `{"library_ids":[],"selector":null}`,
		"unknown outer field":    `{"library_ids":[],"selector":{"version":7,"scalar":{}},"extra":true}`,
		"duplicate selector":     `{"library_ids":[],"selector":{"version":7,"scalar":{}},"selector":{"version":7,"scalar":{}}}`,
		"ambiguous predicate":    `{"library_ids":[],"selector":{"version":7,"scalar":{},"expression":{"version":1,"root":{"any_of":[{"filename_terms":["alpha"]},{"filename_terms":["beta"]}]}}}}`,
		"unknown selector field": `{"library_ids":[],"selector":{"version":7,"scalar":{},"extra":true}}`,
	} {
		t.Run("map filter rejects "+name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/maps/filter", body, true)
			response := httptest.NewRecorder()
			adminHandler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || adminService.mapFilterCalls != 1 {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, adminService.mapFilterCalls, response.Body.String())
			}
		})
	}
}

func authenticatedRequest(method, path, body string, withCSRF bool) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.AddCookie(&http.Cookie{Name: "carlina-session", Value: authTestSecret(2)})
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if withCSRF {
		request.AddCookie(&http.Cookie{Name: "carlina-csrf", Value: authTestSecret(1)})
		request.Header.Set("X-CSRF-Token", authTestSecret(1))
	}
	return request
}

type stubIdentityService struct {
	identity.Accounts
	issued         identity.IssuedSession
	session        identity.Session
	memberships    []identity.Membership
	users          []identity.User
	refreshedCSRF  string
	mapToken       string
	mapExpiry      time.Time
	membershipsErr error
	loginErr       error
	resolveErr     error
	loginUsername  string
	loginPassword  []byte
	loginCalls     int
	refreshCalls   int
	revokeCalls    int
	createCalls    int
	mapFilterCalls int
}

func authenticatedStub(role string) *stubIdentityService {
	user := authTestUser(role)
	return &stubIdentityService{session: identity.Session{
		ID: authTestUUID(1), User: user, CSRFHash: authTestHash(authTestSecret(1)),
		CreatedAt: authTestNow, LastSeenAt: authTestNow,
		IdleExpiresAt: authTestNow.Add(30 * time.Minute), AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour),
	}}
}

func (service *stubIdentityService) AuthenticateLocal(_ context.Context, username string, password []byte, _, _ string) (identity.IssuedSession, error) {
	service.loginCalls++
	service.loginUsername = username
	service.loginPassword = append([]byte(nil), password...)
	return service.issued, service.loginErr
}

func (service *stubIdentityService) ResolveSession(context.Context, string) (identity.Session, error) {
	if service.resolveErr != nil {
		return identity.Session{}, service.resolveErr
	}
	return service.session, nil
}

func (service *stubIdentityService) RefreshCSRF(context.Context, identity.Session) (string, error) {
	service.refreshCalls++
	return service.refreshedCSRF, nil
}

func (service *stubIdentityService) RevokeSession(context.Context, identity.Session, string, string) error {
	service.revokeCalls++
	return nil
}

func (service *stubIdentityService) ListMemberships(context.Context, string) ([]identity.Membership, error) {
	return service.memberships, service.membershipsErr
}

func (service *stubIdentityService) ListUsers(context.Context, string) ([]identity.User, error) {
	return service.users, nil
}

func (service *stubIdentityService) CreateLocalUser(_ context.Context, _ string, input identity.CreateLocalUserInput, _ string) (identity.User, error) {
	service.createCalls++
	return identity.User{ID: authTestUUID(5), DisplayName: input.DisplayName, State: "active", SystemRole: input.SystemRole}, nil
}

func (service *stubIdentityService) DisableUser(context.Context, string, string, string) error {
	return nil
}

func (service *stubIdentityService) IssueMapFilter(context.Context, identity.Session, []string) (string, time.Time, error) {
	return service.mapToken, service.mapExpiry, nil
}

func (service *stubIdentityService) IssueMapFilterWithSelector(context.Context, identity.Session, []string, catalogpredicate.Selector) (string, time.Time, error) {
	service.mapFilterCalls++
	return service.mapToken, service.mapExpiry, nil
}

func (service *stubIdentityService) ResolveMapAccess(context.Context, string) (places.Scope, error) {
	return places.Scope{}, errors.New("not used")
}

func authTestHandler(t *testing.T, service identity.Service, cfg config.Config) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: cfg, Identity: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}

func authTestUser(role string) identity.User {
	username := "admin"
	return identity.User{
		ID: authTestUUID(4), Username: &username, DisplayName: "Carlina Admin", State: "active",
		SystemRole: role, AuthRevision: 1, CreatedAt: authTestNow, UpdatedAt: authTestNow,
	}
}

func authTestSecret(fill byte) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(string([]byte{fill}), 32)))
}

func authTestHash(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

func authTestUUID(value int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", value)
}
