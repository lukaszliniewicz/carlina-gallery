package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

func programRequest(method, address, body string) *http.Request {
	request := httptest.NewRequest(method, address, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+authTestKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "claude-code/2.3 (cli)")
	return request
}

// programStub is a person whose program has a key with these scopes.
func programStub(role string, scopes ...identity.Scope) *stubIdentityService {
	service := authenticatedStub(role)
	service.scopes = scopes
	return service
}

// addressOf fills in a pattern of the table.
func addressOf(pattern string) (method, address string) {
	method, address, found := strings.Cut(pattern, " ")
	if !found {
		method, address = http.MethodGet, pattern
	}
	return method, regexp.MustCompile(`\{\w+\}`).ReplaceAllString(address, authTestUUID(9))
}

func TestEveryAddressSaysWhatProgramsMayDoThere(t *testing.T) {
	t.Parallel()
	known := slices.Sorted(slices.Values(register(Dependencies{Now: time.Now}).patterns))
	if table := slices.Sorted(maps.Keys(rights)); !slices.Equal(known, table) {
		for _, pattern := range known {
			if _, found := rights[pattern]; !found {
				t.Errorf("%s is not in the table of rights", pattern)
			}
		}
		for _, pattern := range table {
			if !slices.Contains(known, pattern) {
				t.Errorf("%s is in the table of rights, but not in the gallery", pattern)
			}
		}
	}
	for pattern, right := range rights {
		if (len(right.scopes) == 0) == (right.closed == "") || (right.tool == "") != (right.closed != "") {
			t.Errorf("%s needs either a scope and a tool, or a reason why it is closed", pattern)
		}
		if right.closed == "" && pattern != "/mcp" && tools[right.tool] == nil {
			t.Errorf("%s has the tool %s, which does not exist", pattern, right.tool)
		}
	}
}

func TestAKeyOnlyOpensWhatItIsFor(t *testing.T) {
	t.Parallel()
	open := func(pattern string, scopes ...identity.Scope) (inside bool, response *httptest.ResponseRecorder) {
		dependencies := Dependencies{Identity: programStub(identity.SystemRoleAdmin, scopes...)}
		handler := gate(dependencies, pattern, func(writer http.ResponseWriter, request *http.Request) {
			session, ok := requireSession(writer, request, dependencies)
			inside = ok && session.Program.Name == "Tagger"
		})
		response = httptest.NewRecorder()
		handler(response, programRequest(http.MethodGet, "/", ""))
		return inside, response
	}
	for pattern, right := range rights {
		for _, scope := range identity.Scopes {
			inside, response := open(pattern, scope)
			if inside != slices.Contains(right.scopes, scope) || !inside && response.Code != http.StatusForbidden {
				t.Errorf("%s with a key for %q: inside %t, status %d", pattern, scope, inside, response.Code)
			}
		}
		if inside, _ := open(pattern, identity.Scopes...); inside != (right.closed == "") {
			t.Errorf("%s with a key for everything: inside %t", pattern, inside)
		}
	}
	if inside, response := open("GET /api/v1/new", identity.Scopes...); inside || response.Code != http.StatusForbidden {
		t.Errorf("an address that is not in the table: inside %t, status %d", inside, response.Code)
	}
}

// Whoever can do one of these could give themselves everything else, or do what
// nobody can take back.
func TestAKeyForEverythingIsRefusedWhereOnlyPeopleDecide(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{Identity: programStub(identity.SystemRoleAdmin, identity.Scopes...), Logger: slog.New(slog.DiscardHandler)})
	number := 0
	for pattern, right := range rights {
		if right.closed == "" {
			continue
		}
		number++
		method, address := addressOf(pattern)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, programRequest(method, address, "{}"))
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"not_for_programs"`) {
			t.Errorf("%s: status %d, %s", pattern, response.Code, response.Body)
		}
	}
	for _, needed := range []string{
		"POST /api/v1/auth/login", "GET /api/v1/auth/session", "POST /api/v1/setup/administrator", "POST /api/v1/account/password",
		"POST /api/v1/account/programs", "POST /api/v1/admin/users", "POST /api/v1/admin/users/{userID}/password",
		"PUT /api/v1/admin/users/{userID}/programs", "POST /api/v1/admin/users/{userID}/enable", "POST /api/v1/admin/settings/ai/providers",
		"PUT /api/v1/admin/settings/ai/providers/{key}", "DELETE /api/v1/admin/settings/ai/providers/{key}",
		"PUT /api/v1/libraries/{libraryID}/consents/{provider}", "PUT /api/v1/libraries/{libraryID}/search/models/{spaceID}",
		"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection/activate", "DELETE /api/v1/admin/settings/faces",
		"POST /api/v1/connectors/nextcloud/flows", "POST /api/v1/gallery/assets/{assetID}/managed-purge/commands",
	} {
		if rights[needed].closed == "" {
			t.Errorf("%s has to stay closed to programs", needed)
		}
	}
	if number < 50 {
		t.Errorf("only %d closed addresses have been tried", number)
	}
}

func TestAProgramSendsItsKeyAndNothingElse(t *testing.T) {
	t.Parallel()
	const list = "/api/v1/photos?limit=5"
	for name, test := range map[string]struct {
		change func(*http.Request, *stubIdentityService)
		status int
		code   string
	}{
		"with a key": {func(*http.Request, *stubIdentityService) {}, http.StatusOK, ""},
		"in small letters": {func(request *http.Request, _ *stubIdentityService) {
			request.Header.Set("Authorization", "bearer "+authTestKey)
		}, http.StatusOK, ""},
		"an unknown key, although a person is signed in": {func(request *http.Request, _ *stubIdentityService) {
			request.Header.Set("Authorization", "Bearer "+identity.KeyPrefix+"another")
			request.Header.Set("Cookie", authenticatedRequest(http.MethodGet, "/", "", true).Header.Get("Cookie"))
		}, http.StatusUnauthorized, "authentication_required"},
		"a key as a cookie": {func(request *http.Request, service *stubIdentityService) {
			request.Header.Del("Authorization")
			service.resolveErr = identity.ErrUnauthenticated
			request.AddCookie(&http.Cookie{Name: sessionCookieName(false), Value: authTestKey})
		}, http.StatusUnauthorized, "authentication_required"},
		"without the scope": {func(_ *http.Request, service *stubIdentityService) {
			service.scopes = []identity.Scope{identity.ScopeDescribe}
		}, http.StatusForbidden, "scope_missing"},
		"from the page of somebody else": {func(request *http.Request, _ *stubIdentityService) {
			request.Header.Set("Origin", "https://attacker.example")
		}, http.StatusForbidden, "cross_site_request_blocked"},
		"while the database is away": {func(_ *http.Request, service *stubIdentityService) {
			service.resolveErr = errors.New("no route to host")
		}, http.StatusInternalServerError, "session_failed"},
		"with the password of a proxy, and signed in": {func(request *http.Request, _ *stubIdentityService) {
			request.Header.Set("Authorization", "Bearer something-of-the-proxy")
			request.Header.Set("Cookie", authenticatedRequest(http.MethodGet, "/", "", true).Header.Get("Cookie"))
		}, http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			service := programStub(identity.SystemRoleUser, identity.ScopeView)
			request := programRequest(http.MethodGet, list, "")
			test.change(request, service)
			response := httptest.NewRecorder()
			New(Dependencies{Identity: service, Photos: &stubPhotoLists{}, Logger: slog.New(slog.DiscardHandler)}).ServeHTTP(response, request)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) {
				t.Errorf("status %d, %s", response.Code, response.Body)
			}
			if name == "with a key" && service.client != "claude-code 2.3" {
				t.Errorf("the program is %q", service.client)
			}
		})
	}
}

func TestWhatAProgramSaysAboutItself(t *testing.T) {
	t.Parallel()
	for agent, want := range map[string]string{
		"claude-code/2.3 (cli)": "claude-code 2.3", "opencode/1.0": "opencode 1.0", "node": "", "": "", "Mozilla/5.0 (X11; Linux)": "Mozilla 5.0",
	} {
		request := programRequest(http.MethodGet, "/", "")
		request.Header.Set("User-Agent", agent)
		if got := programClient(request); got != want {
			t.Errorf("%q is %q, want %q", agent, got, want)
		}
	}
}

func TestEachChangeNeedsItsScope(t *testing.T) {
	t.Parallel()
	changes := map[string]string{
		"favourite": "true", "rating": "3", "caption": `"a"`, "text": `"a"`, "landmarks": `["a"]`, "add_tags": `["a"]`, "remove_tags": `["a"]`,
		"add_to_album": `"a"`, "remove_from_album": `"a"`, "taken": `{"at":"2026-07-01"}`, "location": `{"none":true}`, "trash": "true", "restore": "true",
	}
	for name, value := range changes {
		text := fmt.Sprintf(`{%q:%s}`, name, value)
		if change, err := photochanges.Parse([]byte(text)); err != nil || change.Name() != name {
			t.Fatalf("%s is no change: %v", text, err)
		}
		for _, scope := range identity.Scopes {
			stub := &stubPhotoChanges{}
			response := httptest.NewRecorder()
			New(Dependencies{Identity: programStub(identity.SystemRoleUser, scope), PhotoChanges: stub, Logger: slog.New(slog.DiscardHandler)}).
				ServeHTTP(response, programRequest(http.MethodPost, "/api/v1/photos/changes", `{"photos":["a"],"change":`+text+`}`))
			if want := changeScopes[name] == scope; (response.Code == http.StatusOK) != want || (stub.last != "") != want ||
				!want && !strings.Contains(response.Body.String(), `"scope_missing"`) {
				t.Errorf("%s with a key for %q: status %d, %s", text, scope, response.Code, response.Body)
			}
		}
	}
	if known := slices.Sorted(maps.Keys(changes)); !slices.Equal(known, slices.Sorted(maps.Keys(changeScopes))) {
		t.Errorf("not every change has been tried: %q", known)
	}
	for _, change := range []string{`{"move":{"to":"` + authTestUUID(1) + `"}}`, `{"rename":{"name":"Beach"}}`} {
		for name, test := range map[string]struct {
			request func(method, target, body string) *http.Request
			status  int
		}{
			"a person": {func(method, target, body string) *http.Request {
				return authenticatedRequest(method, target, body, true)
			}, http.StatusOK},
			"a program": {programRequest, http.StatusForbidden},
		} {
			stub, response := &stubPhotoChanges{}, httptest.NewRecorder()
			New(Dependencies{Identity: programStub(identity.SystemRoleUser, identity.Scopes...), PhotoChanges: stub, Logger: slog.New(slog.DiscardHandler)}).
				ServeHTTP(response, test.request(http.MethodPost, "/api/v1/photos/changes", `{"photos":["a"],"change":`+change+`}`))
			if response.Code != test.status || (stub.last != "") != (test.status == http.StatusOK) || test.status != http.StatusOK && !strings.Contains(response.Body.String(), `"not_for_programs"`) {
				t.Errorf("%s asks for %s: status %d, %s", name, change, response.Code, response.Body)
			}
		}
	}
}

func TestAProgramOnlyChangesWhatCanBeTakenBack(t *testing.T) {
	t.Parallel()
	const body = `{"selection":{"all":[]},"expected":10001,"change":{"rating":3}}`
	stub := &stubPhotoChanges{}
	handler := New(Dependencies{Identity: programStub(identity.SystemRoleUser, identity.Scopes...), PhotoChanges: stub, Logger: slog.New(slog.DiscardHandler)})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, programRequest(http.MethodPost, "/api/v1/photos/changes", body))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"too_many_photos"`) || stub.last != "" {
		t.Errorf("a program: status %d, %s", response.Code, response.Body)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/photos/changes", body, true))
	if response.Code != http.StatusOK {
		t.Errorf("a person: status %d, %s", response.Code, response.Body)
	}
}

func TestKeysStayOutOfTheLog(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	service := programStub(identity.SystemRoleUser, identity.ScopeView)
	lists := &failingLists{}
	handler := New(Dependencies{Identity: service, Photos: lists, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	for _, err := range []error{nil, errors.New("broken")} {
		service.connectErr, lists.err = err, err
		handler.ServeHTTP(httptest.NewRecorder(), programRequest(http.MethodGet, "/api/v1/photos", ""))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/account/programs", `{"name":"Tagger at home","scopes":["view"]}`, true))
		if (err == nil) != strings.Contains(response.Body.String(), authTestKey) {
			t.Errorf("connecting: %s", response.Body)
		}
	}
	if text := log.String(); !strings.Contains(text, "broken") || strings.Contains(text, authTestKey) || strings.Contains(text, "Tagger") {
		t.Errorf("the log says %s", text)
	}
}

type failingLists struct {
	stubPhotoLists
	err error
}

func (lists *failingLists) Page(context.Context, string, photolist.Query) (photolist.Page, error) {
	return photolist.Page{}, lists.err
}
