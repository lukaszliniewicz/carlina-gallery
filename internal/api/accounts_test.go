package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type stubAccounts struct {
	identity.Accounts
	done string
	err  error
}

func (stub *stubAccounts) ChangePassword(_ context.Context, _ identity.Session, present, next []byte, _ string) error {
	stub.done = "change " + string(present) + " to " + string(next)
	return stub.err
}

func (stub *stubAccounts) SetPassword(_ context.Context, _ identity.Session, userID string, next []byte, _ string) error {
	stub.done = "set " + userID + " to " + string(next)
	return stub.err
}

func (stub *stubAccounts) EnableUser(_ context.Context, _ identity.Session, userID, _ string) error {
	stub.done = "enable " + userID
	return stub.err
}

func (stub *stubAccounts) SignOut(_ context.Context, _ identity.Session, deviceID, _ string) error {
	stub.done = "sign out " + deviceID
	return stub.err
}

func (stub *stubAccounts) Devices(context.Context, identity.Session) ([]identity.Device, error) {
	return []identity.Device{{ID: "here", Current: true}}, stub.err
}

func TestAccountAddresses(t *testing.T) {
	for name, test := range map[string]struct {
		role, address, body string
		err                 error
		withoutToken        bool
		status              int
		done, answer        string
	}{
		"change":            {role: "user", address: "account/password", body: `{"present":"old","next":"new"}`, status: 204, done: "change old to new"},
		"wrong password":    {role: "user", address: "account/password", body: `{"present":"old","next":"new"}`, err: identity.ErrInvalidCredentials, status: 403, done: "change old to new", answer: "wrong_password"},
		"without the token": {role: "user", address: "account/password", body: `{"present":"old","next":"new"}`, withoutToken: true, status: 403, answer: "csrf_validation_failed"},
		"one device":        {role: "user", address: "account/devices/sign-out", body: `{"id":"there"}`, status: 204, done: "sign out there"},
		"all others":        {role: "user", address: "account/devices/sign-out", body: `{}`, status: 204, done: "sign out "},
		"set":               {role: "admin", address: "admin/users/bea/password", body: `{"next":"new"}`, status: 204, done: "set bea to new"},
		"set by a user":     {role: "user", address: "admin/users/bea/password", body: `{"next":"new"}`, status: 403, answer: "administrator_required"},
		"enable":            {role: "admin", address: "admin/users/bea/enable", body: `{}`, status: 204, done: "enable bea"},
		"enable by a user":  {role: "user", address: "admin/users/bea/enable", body: `{}`, status: 403, answer: "administrator_required"},
	} {
		t.Run(name, func(t *testing.T) {
			accounts := &stubAccounts{err: test.err}
			service := authenticatedStub(test.role)
			service.Accounts = accounts
			request := authenticatedRequest(http.MethodPost, "/api/v1/"+test.address, test.body, !test.withoutToken)
			response := httptest.NewRecorder()
			authTestHandler(t, service, config.Config{}).ServeHTTP(response, request)
			if response.Code != test.status || accounts.done != test.done || !strings.Contains(response.Body.String(), test.answer) {
				t.Fatalf("status %d, did %q, answered %s", response.Code, accounts.done, response.Body)
			}
		})
	}
}

func TestDevicesAreListed(t *testing.T) {
	service := authenticatedStub("user")
	service.Accounts = &stubAccounts{}
	response := httptest.NewRecorder()
	authTestHandler(t, service, config.Config{}).ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/account/devices", "", true))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"here"`) {
		t.Fatalf("status %d: %s", response.Code, response.Body)
	}
}
