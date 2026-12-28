package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubChangeHook struct {
	state      announce.HookState
	readErr    error
	saveErr    error
	saveState  announce.HookState
	calls      int
	lastAdress string
	lastSecret string
	actor      settingsActor
}

type settingsActor struct{ user, session, request string }

func (hook *stubChangeHook) State(context.Context) (announce.HookState, error) {
	return hook.state, hook.readErr
}

func (hook *stubChangeHook) Save(_ context.Context, actor settings.Actor, address, secret string) (announce.HookState, error) {
	hook.calls++
	hook.lastAdress, hook.lastSecret = address, secret
	hook.actor = settingsActor{actor.UserID, actor.SessionID, actor.RequestID}
	if hook.saveErr != nil {
		return announce.HookState{}, hook.saveErr
	}
	if hook.saveState.Address == "" && hook.saveState.Problem == "" && hook.saveState.WorkedAt == nil {
		hook.saveState.Address = address
	}
	return hook.saveState, nil
}

func TestAdministratorsChooseTheChangeHook(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/admin/settings/change-hook"
	worked := authTestNow.UTC()
	hook := &stubChangeHook{state: announce.HookState{Address: "https://hooks.example.test/carlina", Told: announce.Told{WorkedAt: &worked}}}
	admin := folderHandler(authenticatedStub(identity.SystemRoleAdmin), &folderSourceService{stubSourceService: &stubSourceService{}}, hook)
	member := folderHandler(authenticatedStub(identity.SystemRoleUser), &folderSourceService{stubSourceService: &stubSourceService{}}, hook)

	for name, test := range map[string]struct {
		handler http.Handler
		request *http.Request
		status  int
	}{
		"read signed out":   {admin, httptest.NewRequest(http.MethodGet, path, nil), http.StatusUnauthorized},
		"read by a member":  {member, authenticatedRequest(http.MethodGet, path, "", false), http.StatusForbidden},
		"read by a program": {admin, programRequest(http.MethodGet, path, ""), http.StatusForbidden},
		"save by a member":  {member, authenticatedRequest(http.MethodPut, path, `{"address":""}`, true), http.StatusForbidden},
		"save by a program": {admin, programRequest(http.MethodPut, path, `{"address":""}`), http.StatusForbidden},
		"save without CSRF": {admin, authenticatedRequest(http.MethodPut, path, `{"address":""}`, false), http.StatusForbidden},
	} {
		response := httptest.NewRecorder()
		test.handler.ServeHTTP(response, test.request)
		if response.Code != test.status || test.request.Method == http.MethodPut && hook.calls != 0 {
			t.Errorf("%s: status %d %s", name, response.Code, response.Body.String())
		}
	}

	got := httptest.NewRecorder()
	admin.ServeHTTP(got, authenticatedRequest(http.MethodGet, path, "", false))
	want := `{"address":"https://hooks.example.test/carlina","worked_at":"` + worked.Format(time.RFC3339) + `"}`
	if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != want || strings.Contains(got.Body.String(), "secret") {
		t.Fatalf("GET = %d %s, want %s", got.Code, got.Body.String(), want)
	}

	hook.state = announce.HookState{}
	hook.saveState = announce.HookState{Address: "http://127.0.0.1:9000/hook", Told: announce.Told{Problem: announce.Unreachable}}
	saved := httptest.NewRecorder()
	admin.ServeHTTP(saved, authenticatedRequest(http.MethodPut, path,
		`{"address":"http://127.0.0.1:9000/hook","secret":"0123456789abcdef"}`, true))
	if saved.Code != http.StatusOK || hook.calls != 1 || hook.lastAdress != "http://127.0.0.1:9000/hook" ||
		hook.lastSecret != "0123456789abcdef" || hook.actor.user == "" || !strings.Contains(saved.Body.String(), `"problem":"unreachable"`) ||
		strings.Contains(saved.Body.String(), "0123456789abcdef") {
		t.Fatalf("PUT unreachable = %d %s, hook %+v", saved.Code, saved.Body.String(), hook)
	}
	missing := httptest.NewRecorder()
	admin.ServeHTTP(missing, authenticatedRequest(http.MethodPut, path, `{}`, true))
	if missing.Code != http.StatusBadRequest || !strings.Contains(missing.Body.String(), `"code":"invalid_address"`) {
		t.Fatalf("missing address = %d %s", missing.Code, missing.Body.String())
	}
	for err, code := range map[error]string{announce.ErrInvalidAddress: "invalid_address", announce.ErrInvalidSecret: "invalid_secret"} {
		hook.saveErr = err
		response := httptest.NewRecorder()
		admin.ServeHTTP(response, authenticatedRequest(http.MethodPut, path, `{"address":"https://hooks.example.test/hook"}`, true))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"`+code+`"`) {
			t.Errorf("%v = %d %s", err, response.Code, response.Body.String())
		}
	}
	hook.saveErr = errors.New("private https://hooks.example.test/secret")
	broken := httptest.NewRecorder()
	admin.ServeHTTP(broken, authenticatedRequest(http.MethodPut, path, `{"address":"https://hooks.example.test/hook"}`, true))
	if broken.Code != http.StatusServiceUnavailable || !strings.Contains(broken.Body.String(), "change_hook_unavailable") ||
		strings.Contains(broken.Body.String(), "private") || strings.Contains(broken.Body.String(), "secret") {
		t.Fatalf("broken = %d %s", broken.Code, broken.Body.String())
	}
}
