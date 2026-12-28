package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type stubPrograms struct {
	// scopes are those of the only key that there is.
	scopes     []identity.Scope
	client     string
	connectErr error
	done       string
}

func (stub *stubPrograms) Programs(context.Context, identity.Session) ([]identity.Program, error) {
	return []identity.Program{{ID: "c", Name: "Claude", Scopes: []identity.Scope{identity.ScopeView}, Created: authTestNow, Ends: authTestNow.Add(time.Hour)}}, nil
}

func (stub *stubPrograms) ConnectProgram(_ context.Context, _ identity.Session, name string, scopes []identity.Scope, days int, _ string) (identity.Program, string, error) {
	if stub.connectErr != nil {
		return identity.Program{}, "", stub.connectErr
	}
	stub.done = fmt.Sprintf("%s %q %d", name, scopes, days)
	return identity.Program{ID: "n", Name: name, Scopes: scopes, Created: authTestNow, Ends: authTestNow}, authTestKey, nil
}

func (stub *stubPrograms) DisconnectProgram(_ context.Context, _ identity.Session, id, _ string) error {
	stub.done = "disconnected " + id
	return nil
}

func (stub *stubPrograms) AllowPrograms(_ context.Context, _ identity.Session, userID string, allowed bool, _ string) error {
	stub.done = fmt.Sprintf("%s may connect programs: %t", userID, allowed)
	return nil
}

func TestAddressesOfPrograms(t *testing.T) {
	t.Parallel()
	const programs, allow = "/api/v1/account/programs", "/api/v1/admin/users/bea/programs"
	for name, test := range map[string]struct {
		method, address, body, role string
		err                         error
		status                      int
		answer, done                string
	}{
		"the list": {http.MethodGet, programs, "", identity.SystemRoleUser, nil, 200,
			`{"programs":[{"id":"c","name":"Claude","scopes":["view"],"created":"2026-08-04T12:00:00Z","ends":"2026-08-04T13:00:00Z"}]}`, ""},
		"a new one": {http.MethodPost, programs, `{"name":"Tagger","scopes":["describe"],"days":365}`, identity.SystemRoleUser, nil, 201,
			`"scopes":["describe"],"created":"2026-08-04T12:00:00Z","ends":"2026-08-04T12:00:00Z","key":"` + authTestKey + `"}`, `Tagger ["describe"] 365`},
		"with more than there is": {http.MethodPost, programs, `{"name":"Tagger","scopes":["all"]}`, identity.SystemRoleUser, identity.ErrInvalidInput, 400, "invalid_identity_input", ""},
		"without being allowed":   {http.MethodPost, programs, `{"name":"Tagger","scopes":["view"]}`, identity.SystemRoleUser, identity.ErrForbidden, 403, "operation_forbidden", ""},
		"one less":                {http.MethodDelete, programs + "/c", "", identity.SystemRoleUser, nil, 204, "", "disconnected c"},
		"for somebody":            {http.MethodPut, allow, `{"allowed":true}`, identity.SystemRoleAdmin, nil, 204, "", "bea may connect programs: true"},
		"for somebody, by a user": {http.MethodPut, allow, `{"allowed":true}`, identity.SystemRoleUser, nil, 403, "administrator_required", ""},
	} {
		t.Run(name, func(t *testing.T) {
			service := authenticatedStub(test.role)
			service.connectErr = test.err
			handler := authTestHandler(t, service, config.Config{})
			if test.method != http.MethodGet {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, authenticatedRequest(test.method, test.address, test.body, false))
				if response.Code != http.StatusForbidden || service.done != "" {
					t.Errorf("without a CSRF token: status %d", response.Code)
				}
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, test.address, test.body, true))
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.answer) || service.done != test.done {
				t.Errorf("status %d, %s, done: %s", response.Code, response.Body, service.done)
			}
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Error("the answer may be kept")
			}
		})
	}
}
