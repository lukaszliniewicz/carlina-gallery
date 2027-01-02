package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubAISettings struct {
	provider  aisettings.Provider
	models    search.SearchModels
	own       aisettings.OwnModel
	judges    []providers.Judge
	err       error
	startErr  error
	calls     []string
	actor     settings.Actor
	connected aisettings.NewProvider
	changed   aisettings.ProviderChange
	// wait is how long a test of a provider takes.
	wait time.Duration
}

func (stub *stubAISettings) Providers(context.Context) ([]aisettings.Provider, error) {
	stub.calls = append(stub.calls, "list")
	return []aisettings.Provider{stub.provider}, stub.err
}

func (stub *stubAISettings) Connect(_ context.Context, actor settings.Actor, input aisettings.NewProvider) (aisettings.Provider, error) {
	stub.calls, stub.actor, stub.connected = append(stub.calls, "connect"), actor, input
	time.Sleep(stub.wait)
	return stub.provider, stub.err
}

func (stub *stubAISettings) Change(_ context.Context, actor settings.Actor, key string, input aisettings.ProviderChange) (aisettings.Provider, error) {
	stub.calls, stub.actor, stub.changed = append(stub.calls, "change "+key), actor, input
	return stub.provider, stub.err
}

func (stub *stubAISettings) Remove(_ context.Context, actor settings.Actor, key string) error {
	stub.calls, stub.actor = append(stub.calls, "remove "+key), actor
	return stub.err
}

func (stub *stubAISettings) Check(_ context.Context, actor settings.Actor, key string) (aisettings.Provider, error) {
	stub.calls, stub.actor = append(stub.calls, "check "+key), actor
	return stub.provider, stub.err
}

func (stub *stubAISettings) Measure(_ context.Context, actor settings.Actor, key string) (aisettings.Provider, error) {
	stub.calls, stub.actor = append(stub.calls, "measure "+key), actor
	return stub.provider, stub.err
}

func (stub *stubAISettings) Judges(context.Context) ([]providers.Judge, error) {
	return stub.judges, stub.err
}

func (stub *stubAISettings) UsedModels(_ context.Context, userID string) ([]aisettings.UsedModel, error) {
	stub.calls = append(stub.calls, "used by "+userID)
	return []aisettings.UsedModel{{For: aisettings.FindsPhotos, Name: "SigLIP 2", Where: providers.PlaceHere}}, stub.err
}

func (stub *stubAISettings) SearchModels(context.Context) (search.SearchModels, error) {
	stub.calls = append(stub.calls, "models")
	return stub.models, stub.err
}

func (stub *stubAISettings) ChooseSearchModel(_ context.Context, actor settings.Actor, spaceID string) (search.SearchModels, error) {
	stub.calls, stub.actor = append(stub.calls, "choose "+spaceID), actor
	return stub.models, stub.err
}

func (stub *stubAISettings) OwnModel(_ context.Context, _ int, _ bool) (aisettings.OwnModel, error) {
	stub.calls = append(stub.calls, "own")
	return stub.own, stub.err
}

func (stub *stubAISettings) StartOwnModel(_ context.Context, actor settings.Actor, libraries []string) error {
	stub.calls, stub.actor = append(stub.calls, "start "+strings.Join(libraries, " ")), actor
	return stub.startErr
}

func (stub *stubAISettings) RemoveOwnModel(_ context.Context, actor settings.Actor) error {
	stub.calls, stub.actor = append(stub.calls, "stop"), actor
	return stub.err
}

func TestAnAdministratorFetchesTheModelOfTheGallery(t *testing.T) {
	t.Parallel()
	const path = aiSettingsPath + "/search/own"
	service := stubAISettings{own: aisettings.OwnModel{State: "fetching", Bytes: 200, FetchedBytes: 50, Photos: 10, Seconds: 3}}
	dependencies := mcpDependencies(identity.ScopeAdmin)
	dependencies.Identity, dependencies.AISettings = authenticatedStub(identity.SystemRoleAdmin), &service
	handler := New(dependencies)
	for _, step := range []struct {
		method, body string
		err          error
		status       int
		answer       string
		calls        string
	}{
		{http.MethodGet, "", nil, http.StatusOK, `{"state":"fetching","bytes":200,"fetched_bytes":50,"free_bytes":0,"problem":"","photos":10,"seconds":3}`, "own"},
		{http.MethodPost, `{"library_ids":["a","b"]}`, nil, http.StatusOK, `"state":"fetching"`, "start a b, own"},
		{http.MethodPost, `{"library_ids":[]}`, nil, http.StatusOK, `"problem":""`, "start , own"},
		{http.MethodPost, `{"library_ids":["a"]}`, aisettings.ErrInvalidLibrary, http.StatusBadRequest, `"code":"invalid_library"`, "start a"},
		{http.MethodPost, `{"library_ids":["a"]}`, fmt.Errorf("%w: no such program", modelfiles.NotPossible), http.StatusOK, `"problem":"not_possible"`, "start a, own"},
		{http.MethodDelete, "", nil, http.StatusOK, `"state":"fetching"`, "stop, own"},
	} {
		service.calls, service.startErr = nil, step.err
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(step.method, path, step.body, true))
		if response.Code != step.status || !strings.Contains(response.Body.String(), step.answer) || strings.Join(service.calls, ", ") != step.calls {
			t.Errorf("%s %s: %d %q %s", step.method, step.body, response.Code, service.calls, response.Body)
		}
	}
}

const (
	aiSettingsPath  = "/api/v1/admin/settings/ai"
	aiProviderPath  = aiSettingsPath + "/providers/model-1"
	aiConnectBody   = `{"kind":"openai_multimodal","endpoint":"https://models.example.com","credential":"secret-key","model":{"id":"model"}}`
	aiProviderShape = `{"key":"model-1","kind":"openai_multimodal","name":"Model","endpoint":"https://models.example.com","has_credential":true,"timeout_seconds":60,"can_describe":false,"models":[{"space_id":"space","name":"Model","model":"model","dimension":768,"state":"ready","problem":""}]}`
)

func aiSettingsHandler(t *testing.T, role string, service AISettings, log *bytes.Buffer) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: config.Config{WebDirectory: t.TempDir()}, Identity: authenticatedStub(role), AISettings: service,
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
}

func TestAIProvidersBelongToAdministrators(t *testing.T) {
	t.Parallel()
	service := &stubAISettings{}
	var log bytes.Buffer
	admin := aiSettingsHandler(t, identity.SystemRoleAdmin, service, &log)
	member := aiSettingsHandler(t, identity.SystemRoleUser, service, &log)
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, aiSettingsPath, ""},
		{http.MethodPost, aiSettingsPath + "/providers", aiConnectBody},
		{http.MethodPut, aiProviderPath, `{"name":"Model","endpoint":"","timeout_seconds":60}`},
		{http.MethodDelete, aiProviderPath, ""},
		{http.MethodPost, aiProviderPath + "/check", ""},
		{http.MethodPost, aiProviderPath + "/speed", ""},
		{http.MethodGet, aiSettingsPath + "/search", ""},
		{http.MethodPut, aiSettingsPath + "/search", `{"space_id":"space"}`},
	} {
		attempts := map[string]struct {
			handler http.Handler
			request *http.Request
			want    int
		}{
			"signed out": {admin, httptest.NewRequest(route.method, route.path, strings.NewReader(route.body)), http.StatusUnauthorized},
			"a member":   {member, authenticatedRequest(route.method, route.path, route.body, true), http.StatusForbidden},
		}
		if route.method != http.MethodGet {
			attempts["no CSRF token"] = struct {
				handler http.Handler
				request *http.Request
				want    int
			}{admin, authenticatedRequest(route.method, route.path, route.body, false), http.StatusForbidden}
		}
		for name, attempt := range attempts {
			response := httptest.NewRecorder()
			attempt.handler.ServeHTTP(response, attempt.request)
			if response.Code != attempt.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s, %s: %d, want %d", route.method, route.path, name, response.Code, attempt.want)
			}
		}
	}
	if len(service.calls) != 0 {
		t.Fatalf("refused requests reached the settings: %v", service.calls)
	}
}

func TestEverybodyMayKnowWhichModelsGetTheirPhotos(t *testing.T) {
	t.Parallel()
	service := &stubAISettings{}
	member := aiSettingsHandler(t, identity.SystemRoleUser, service, &bytes.Buffer{})
	response := httptest.NewRecorder()
	member.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/photos/models", nil))
	if response.Code != http.StatusUnauthorized || len(service.calls) != 0 {
		t.Fatalf("somebody who is not signed in: %d, %v", response.Code, service.calls)
	}
	response = httptest.NewRecorder()
	member.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/photos/models", "", false))
	if want := `{"models":[{"for":"search","name":"SigLIP 2","where":"here"}]}`; response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want || len(service.calls) != 1 {
		t.Fatalf("a member: %d %s, want %s, %v", response.Code, response.Body, want, service.calls)
	}
}

func TestAnAdministratorManagesAIProviders(t *testing.T) {
	t.Parallel()
	var service stubAISettings
	if err := json.Unmarshal([]byte(aiProviderShape), &service.provider); err != nil {
		t.Fatal(err)
	}
	service.models = search.SearchModels{SpaceID: "space", NextSpaceID: "next", Progress: search.Progress{Ready: 5, Waiting: 7, Failed: 1}, Libraries: 2}
	const searchModels = `{"space_id":"space","next_space_id":"next","ready":5,"waiting":7,"failed":1,"libraries_to_allow":2}`
	var log bytes.Buffer
	handler := aiSettingsHandler(t, identity.SystemRoleAdmin, &service, &log)
	for _, step := range []struct {
		method, path, body, call string
		want                     int
		answer                   string
	}{
		{http.MethodGet, aiSettingsPath, "", "list", http.StatusOK, `{"providers":[` + aiProviderShape + `]}`},
		{http.MethodPost, aiSettingsPath + "/providers", aiConnectBody, "connect", http.StatusCreated, aiProviderShape},
		{http.MethodPut, aiProviderPath, `{"name":"Other","endpoint":"https://other.example.com","timeout_seconds":90}`, "change model-1", http.StatusOK, aiProviderShape},
		{http.MethodPost, aiProviderPath + "/check", "", "check model-1", http.StatusOK, aiProviderShape},
		{http.MethodPost, aiProviderPath + "/speed", "", "measure model-1", http.StatusOK, aiProviderShape},
		{http.MethodDelete, aiProviderPath, "", "remove model-1", http.StatusNoContent, ""},
		{http.MethodGet, aiSettingsPath + "/search", "", "models", http.StatusOK, searchModels},
		{http.MethodPut, aiSettingsPath + "/search", `{"space_id":"next"}`, "choose next", http.StatusOK, searchModels},
	} {
		service.calls = nil
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(step.method, step.path, step.body, true))
		if response.Code != step.want || len(service.calls) != 1 || service.calls[0] != step.call ||
			strings.TrimSpace(response.Body.String()) != step.answer {
			t.Fatalf("%s %s: %d %v %s", step.method, step.path, response.Code, service.calls, response.Body)
		}
	}
	if service.connected.Kind != search.ProviderOpenAIMultimodal || service.connected.Credential != "secret-key" ||
		service.connected.Model == nil || service.connected.Model.ID != "model" || service.connected.Model.QueryInstruction != nil {
		t.Fatalf("connected = %+v", service.connected)
	}
	if want := (aisettings.ProviderChange{Name: "Other", Endpoint: "https://other.example.com", TimeoutSeconds: 90}); !reflect.DeepEqual(service.changed, want) {
		t.Fatalf("changed = %+v", service.changed)
	}
	if service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.RequestID == "" {
		t.Fatalf("actor = %+v", service.actor)
	}
	if strings.Contains(log.String(), "secret-key") {
		t.Fatal("the key is in the log")
	}

	service.calls = nil
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, aiSettingsPath+"/providers", `{"kind":"vertex","key":"mine"}`, true))
	if response.Code != http.StatusBadRequest || len(service.calls) != 0 {
		t.Fatalf("an unknown field: %d %v", response.Code, service.calls)
	}
}

func TestTheQueueGoesOnWithAProviderThatWorksAgain(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		provider aisettings.Provider
		method   string
		path     string
		body     string
		last     string
	}{
		"checked":     {aisettings.Provider{CanDescribe: true, Describes: &aisettings.DescribingModel{}}, http.MethodPost, aiProviderPath + "/check", "", "try model-1 again"},
		"changed":     {aisettings.Provider{CanDescribe: true}, http.MethodPut, aiProviderPath, `{"name":"Other","at_once":2,"extra":{"seed":1}}`, "try model-1 again"},
		"connected":   {aisettings.Provider{CanDescribe: true}, http.MethodPost, aiSettingsPath + "/providers", aiConnectBody, "try model-1 again"},
		"broken":      {aisettings.Provider{CanDescribe: true, Describes: &aisettings.DescribingModel{Problem: aisettings.ProblemUnreachable}}, http.MethodPost, aiProviderPath + "/check", "", ""},
		"only search": {aisettings.Provider{}, http.MethodPost, aiProviderPath + "/check", "", ""},
	} {
		test.provider.Key = "model-1"
		entries := &stubQueue{}
		handler := New(Dependencies{
			Config: config.Config{WebDirectory: t.TempDir()}, Identity: authenticatedStub(identity.SystemRoleAdmin),
			AISettings: &stubAISettings{provider: test.provider}, Queue: entries, Logger: slog.New(slog.DiscardHandler),
		})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(test.method, test.path, test.body, true))
		if response.Code >= 300 || entries.last != test.last {
			t.Errorf("%s: %d, the queue did %q", name, response.Code, entries.last)
		}
	}
}

// A model may need a while to load. Firefox gives up a silent request after 5 seconds if the
// network of its computer has changed.
func TestATestOfAProviderIsNeverSilentForLong(t *testing.T) {
	t.Parallel()
	const line = `{"done":0,"of":0}` + "\n"
	missing := &aisettings.TestError{Problem: aisettings.ProblemModelNotFound, Models: []string{"a", "b"}}
	for name, test := range map[string]struct {
		accept string
		wait   time.Duration
		err    error
		status int
		lines  int
		end    string
	}{
		"slow":                {progressType, 21 * time.Second, nil, http.StatusOK, 8, `"key":"home"`},
		"slow and wrong":      {progressType, 21 * time.Second, missing, http.StatusOK, 8, `"models":["a","b"]`},
		"fast":                {progressType, time.Second, nil, http.StatusCreated, 0, `"key":"home"`},
		"fast and wrong":      {progressType, time.Second, missing, http.StatusUnprocessableEntity, 0, `"models":["a","b"]`},
		"without signs of it": {"application/json", 21 * time.Second, nil, http.StatusCreated, 0, `"key":"home"`},
	} {
		synctest.Test(t, func(t *testing.T) {
			handler := aiSettingsHandler(t, identity.SystemRoleAdmin, &stubAISettings{provider: aisettings.Provider{Key: "home"}, wait: test.wait, err: test.err}, &bytes.Buffer{})
			response := httptest.NewRecorder()
			request := authenticatedRequest(http.MethodPost, aiSettingsPath+"/providers", aiConnectBody, true)
			request.Header.Set("Accept", test.accept)
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			end := strings.TrimLeft(strings.ReplaceAll(body, line, ""), "\n")
			if response.Code != test.status || strings.Count(body, line) < test.lines || test.lines == 0 && strings.Contains(body, line) ||
				!strings.Contains(end, test.end) || strings.Count(end, "\n") != 1 || !strings.HasSuffix(body, end) {
				t.Errorf("%s: %d %s", name, response.Code, body)
			}
		})
	}
}

func TestAIProviderErrorsSayWhatToDo(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		err    error
		status int
		code   string
		models string
	}{
		{aisettings.ErrInvalid, http.StatusBadRequest, "invalid_provider", "null"},
		{aisettings.ErrNotFound, http.StatusNotFound, "provider_not_found", "null"},
		{aisettings.ErrAlreadyConnected, http.StatusConflict, "provider_already_connected", "null"},
		{aisettings.ErrChangedMeanwhile, http.StatusConflict, "provider_changed", "null"},
		{aisettings.ErrCredentialRequired, http.StatusUnprocessableEntity, "credential_required", "null"},
		{&aisettings.TestError{Problem: aisettings.ProblemRejectedKey}, http.StatusUnprocessableEntity, "provider_rejected_key", "null"},
		{&aisettings.TestError{Problem: aisettings.ProblemModelNotFound, Models: []string{"a", "b"}}, http.StatusUnprocessableEntity, "provider_model_not_found", `["a","b"]`},
		{&aisettings.TestError{Problem: aisettings.ProblemModelNotFound}, http.StatusUnprocessableEntity, "provider_model_not_found", `[]`},
		{settings.ErrForbidden, http.StatusForbidden, "administrator_required", "null"},
		{errors.New("connection lost"), http.StatusServiceUnavailable, "ai_settings_unavailable", "null"},
	} {
		var log bytes.Buffer
		handler := aiSettingsHandler(t, identity.SystemRoleAdmin, &stubAISettings{err: test.err}, &log)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, aiSettingsPath+"/providers", aiConnectBody, true))
		var answer struct {
			Error struct {
				Code    string          `json:"code"`
				Message string          `json:"message"`
				Models  json.RawMessage `json:"models"`
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		models := string(answer.Error.Models)
		if models == "" {
			models = "null"
		}
		if response.Code != test.status || answer.Error.Code != test.code || models != test.models || answer.Error.Message == "" ||
			strings.Contains(response.Body.String(), "connection lost") {
			t.Errorf("%v: %d %s", test.err, response.Code, response.Body)
		}
	}
}
