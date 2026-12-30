package api

import (
	"context"
	"errors"
	"fmt"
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

type stubFirstAdministrator struct {
	needed   bool
	err      error
	issued   identity.IssuedSession
	username string
	password string
}

func (service *stubFirstAdministrator) NeedsAdministrator(context.Context) (bool, error) {
	return service.needed, service.err
}

func (service *stubFirstAdministrator) CreateFirstAdministrator(_ context.Context, input identity.BootstrapInput, _, _ string) (identity.IssuedSession, error) {
	service.username, service.password = input.Username, string(input.Password)
	return service.issued, service.err
}

func setupTestRequest(t *testing.T, service *stubFirstAdministrator, method, path, body, origin string) *httptest.ResponseRecorder {
	t.Helper()
	handler := New(Dependencies{
		Config: config.Config{
			Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test", AuthCookieSecure: true,
		},
		Identity: authenticatedStub(identity.SystemRoleAdmin), FirstAdministrator: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	request := httptest.NewRequest(method, "https://gallery.example.test"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestSetupStatusSaysWhetherAnAdministratorIsNeeded(t *testing.T) {
	t.Parallel()
	for _, needed := range []bool{true, false} {
		response := setupTestRequest(t, &stubFirstAdministrator{needed: needed}, http.MethodGet, "/api/v1/setup", "", "https://gallery.example.test")
		if want := fmt.Sprintf(`{"administrator_needed":%t,"closed":false}`, needed); response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want {
			t.Fatalf("status=%d body=%s, want %s", response.Code, response.Body.String(), want)
		}
	}
	response := setupTestRequest(t, &stubFirstAdministrator{err: errors.New("database is away")}, http.MethodGet, "/api/v1/setup", "", "https://gallery.example.test")
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "database") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

const firstAdministratorBody = `{"username":"admin","display_name":"Admin","email":"","password":"a long first password"}`

func TestFirstAdministratorIsSignedIn(t *testing.T) {
	t.Parallel()
	service := &stubFirstAdministrator{issued: identity.IssuedSession{
		Session: identity.Session{
			ID: authTestUUID(1), User: authTestUser(identity.SystemRoleAdmin),
			CreatedAt: authTestNow, LastSeenAt: authTestNow,
			IdleExpiresAt: authTestNow.Add(30 * time.Minute), AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour),
		},
		Token: authTestSecret(2), CSRFToken: authTestSecret(1),
	}}
	response := setupTestRequest(t, service, http.MethodPost, "/api/v1/setup/administrator", firstAdministratorBody, "https://gallery.example.test")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"authenticated":true`) || len(response.Result().Cookies()) != 2 {
		t.Fatalf("status=%d cookies=%d body=%s", response.Code, len(response.Result().Cookies()), response.Body.String())
	}
	if service.username != "admin" || service.password != "a long first password" {
		t.Fatalf("created %q with password %q", service.username, service.password)
	}
}

func TestFirstAdministratorRefusals(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		err    error
		body   string
		origin string
		status int
		code   string
	}{
		"gallery is set up": {err: identity.ErrAlreadyBootstrapped, status: http.StatusConflict, code: "setup_complete"},
		"invalid details":   {err: fmt.Errorf("%w: too short", identity.ErrInvalidInput), status: http.StatusBadRequest, code: "invalid_identity_input"},
		"database failure":  {err: errors.New("database is away"), status: http.StatusInternalServerError, code: "identity_operation_failed"},
		"another website":   {origin: "https://attacker.example.test", status: http.StatusForbidden, code: "cross_site_request_blocked"},
		"unknown field":     {body: `{"username":"admin","role":"owner"}`, status: http.StatusBadRequest, code: "invalid_json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if test.body == "" {
				test.body = firstAdministratorBody
			}
			if test.origin == "" {
				test.origin = "https://gallery.example.test"
			}
			response := setupTestRequest(t, &stubFirstAdministrator{err: test.err}, http.MethodPost, "/api/v1/setup/administrator", test.body, test.origin)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) || len(response.Result().Cookies()) != 0 {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "database is away") {
				t.Fatal("the response shows an internal error")
			}
		})
	}
}

func TestNobodyTakesOverAGalleryThatWasForgotten(t *testing.T) {
	t.Parallel()
	now := authTestNow
	service := &stubFirstAdministrator{needed: true}
	handler := New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test", AuthCookieSecure: true},
		Identity: authenticatedStub(identity.SystemRoleAdmin), FirstAdministrator: service,
		Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return now },
	})
	ask := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "https://gallery.example.test"+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://gallery.example.test")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	now = now.Add(time.Hour + time.Second)
	if response := ask(http.MethodGet, "/api/v1/setup", ""); strings.TrimSpace(response.Body.String()) != `{"administrator_needed":true,"closed":true}` {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	response := ask(http.MethodPost, "/api/v1/setup/administrator", firstAdministratorBody)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "setup_closed") || service.username != "" {
		t.Fatalf("status=%d body=%s, created %q", response.Code, response.Body.String(), service.username)
	}
	service.needed = false
	if response := ask(http.MethodGet, "/api/v1/setup", ""); strings.TrimSpace(response.Body.String()) != `{"administrator_needed":false,"closed":false}` {
		t.Fatalf("a gallery with an administrator: %s", response.Body.String())
	}
	if response := ask(http.MethodPost, "/api/v1/setup/administrator", firstAdministratorBody); !strings.Contains(response.Body.String(), "setup_complete") {
		t.Errorf("somebody else was first: %d %s", response.Code, response.Body.String())
	}
	service.err = errors.New("database is away")
	if response := ask(http.MethodPost, "/api/v1/setup/administrator", firstAdministratorBody); response.Code != http.StatusInternalServerError {
		t.Errorf("nobody knows: %d %s", response.Code, response.Body.String())
	}
}
