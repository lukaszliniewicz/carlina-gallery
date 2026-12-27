package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
)

func TestPreferenceRoutesDecodeExactCommandsAndFenceUnsafeWrites(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	assetID, revisionID := authTestUUID(30), authTestUUID(31)
	rating := 4
	service := &stubPreferencesService{status: preferences.PreferenceStatus{
		AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: authTestUUID(32),
		Generation: 2, PreferenceRevisionID: authTestUUID(33), Favorite: true, Rating: &rating,
		History: []preferences.PreferenceHistory{{
			PreferenceRevisionID: authTestUUID(33), Generation: 2, Operation: preferences.Set,
			Favorite: true, Rating: &rating, CreatedBy: "Alex",
		}},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, Preferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + assetID + "/preferences"

	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, authenticatedRequest(http.MethodGet, path, "", false))
	if statusResponse.Code != http.StatusOK || service.statusCalls != 1 || service.statusAssetID != assetID || statusResponse.Header().Get("Cache-Control") != "no-store" || !strings.Contains(statusResponse.Body.String(), `"favorite":true`) {
		t.Fatalf("status=%d calls=%d asset=%q cache=%q body=%s", statusResponse.Code, service.statusCalls, service.statusAssetID, statusResponse.Header().Get("Cache-Control"), statusResponse.Body.String())
	}

	missingCSRF := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"set","favorite":true,"rating":4}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "preference-one")
	missingResponse := httptest.NewRecorder()
	handler.ServeHTTP(missingResponse, missingCSRF)
	if missingResponse.Code != http.StatusForbidden || service.applyCalls != 0 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", missingResponse.Code, service.applyCalls, missingResponse.Body.String())
	}

	accepted := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"set","favorite":true,"rating":4}`, true)
	accepted.Header.Set("Idempotency-Key", "preference-one")
	acceptedResponse := httptest.NewRecorder()
	handler.ServeHTTP(acceptedResponse, accepted)
	if acceptedResponse.Code != http.StatusOK || service.applyCalls != 1 || service.input.AssetID != assetID || service.input.ExpectedRevisionID != revisionID || service.input.ExpectedGeneration != 2 || service.input.Operation != preferences.Set || !service.input.Favorite || service.input.Rating == nil || *service.input.Rating != 4 || service.input.IdempotencyKey != "preference-one" {
		t.Fatalf("accepted status=%d calls=%d input=%+v body=%s", acceptedResponse.Code, service.applyCalls, service.input, acceptedResponse.Body.String())
	}
	if service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.CSRFHash == "" || service.actor.RequestID == "" {
		t.Fatalf("unsafe actor was incomplete: %+v", service.actor)
	}

	clearRequest := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"clear"}`, true)
	clearRequest.Header.Set("Idempotency-Key", "preference-clear")
	clearResponse := httptest.NewRecorder()
	handler.ServeHTTP(clearResponse, clearRequest)
	if clearResponse.Code != http.StatusOK || service.applyCalls != 2 || service.input.Operation != preferences.Clear {
		t.Fatalf("clear status=%d calls=%d input=%+v body=%s", clearResponse.Code, service.applyCalls, service.input, clearResponse.Body.String())
	}

	restoreRequest := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"restore","restore_preference_revision_id":"`+authTestUUID(33)+`"}`, true)
	restoreRequest.Header.Set("Idempotency-Key", "preference-restore")
	restoreResponse := httptest.NewRecorder()
	handler.ServeHTTP(restoreResponse, restoreRequest)
	if restoreResponse.Code != http.StatusOK || service.applyCalls != 3 || service.input.Operation != preferences.Restore || service.input.RestorePreferenceRevisionID != authTestUUID(33) {
		t.Fatalf("restore status=%d calls=%d input=%+v body=%s", restoreResponse.Code, service.applyCalls, service.input, restoreResponse.Body.String())
	}

	for _, test := range []struct {
		name      string
		body      string
		configure func(*http.Request)
	}{
		{name: "missing operation", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-1") }},
		{name: "set missing favorite", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"set"}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-2") }},
		{name: "set false null", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"set","favorite":false,"rating":null}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-3") }},
		{name: "set bad rating", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"set","favorite":true,"rating":6}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-4") }},
		{name: "set unknown field", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"set","favorite":true,"extra":true}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-5") }},
		{name: "clear extra field", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"clear","favorite":true}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-6") }},
		{name: "restore missing target", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"restore"}`, configure: func(r *http.Request) { r.Header.Set("Idempotency-Key", "invalid-7") }},
		{name: "repeated idempotency", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"clear"}`, configure: func(r *http.Request) { r.Header.Add("Idempotency-Key", "one"); r.Header.Add("Idempotency-Key", "two") }},
		{name: "query is forbidden", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":2,"operation":"clear"}`, configure: func(r *http.Request) { r.URL.RawQuery = "unexpected=1"; r.Header.Set("Idempotency-Key", "invalid-8") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, path+"/commands", test.body, true)
			test.configure(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_preferences_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.applyCalls != 3 {
		t.Fatalf("invalid commands reached service: %d", service.applyCalls)
	}
}

func TestPreferenceRoutesProjectExplicitNullsForEmptyAndClearedState(t *testing.T) {
	assetID, revisionID := authTestUUID(34), authTestUUID(35)
	service := &stubPreferencesService{status: preferences.PreferenceStatus{
		AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: authTestUUID(36),
		Generation: 0, Favorite: false,
		History: []preferences.PreferenceHistory{{
			PreferenceRevisionID: authTestUUID(37), Generation: 1, Operation: preferences.Clear,
			Favorite: false, CreatedBy: "Alex",
		}},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Preferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	requests := []struct {
		name   string
		method string
		path   string
		body   string
		key    string
	}{
		{name: "status", method: http.MethodGet, path: "/api/v1/gallery/assets/" + assetID + "/preferences"},
		{name: "clear command", method: http.MethodPost, path: "/api/v1/gallery/assets/" + assetID + "/preferences/commands", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":0,"operation":"clear"}`, key: "preference-null-clear"},
	}
	for _, test := range requests {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(test.method, test.path, test.body, test.method == http.MethodPost)
			if test.key != "" {
				request.Header.Set("Idempotency-Key", test.key)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(response.Body.Bytes(), &object); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if got := string(object["preference_revision_id"]); got != "null" {
				t.Fatalf("preference_revision_id = %s, want explicit null; body=%s", got, response.Body.String())
			}
			if got := string(object["rating"]); got != "null" {
				t.Fatalf("rating = %s, want explicit null; body=%s", got, response.Body.String())
			}
			var history []map[string]json.RawMessage
			if err := json.Unmarshal(object["history"], &history); err != nil || len(history) != 1 {
				t.Fatalf("history = %s, err=%v", object["history"], err)
			}
			if got := string(history[0]["rating"]); got != "null" {
				t.Fatalf("history rating = %s, want explicit null; body=%s", got, response.Body.String())
			}
		})
	}
}

func TestPreferenceRoutesMapDomainErrorsWithoutLeakingDetails(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/gallery/assets/" + authTestUUID(40) + "/preferences"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "forbidden", err: preferences.ErrAccessDenied, want: http.StatusNotFound, code: "preferences_not_found"},
		{name: "missing", err: preferences.ErrNotFound, want: http.StatusNotFound, code: "preferences_not_found"},
		{name: "invalid", err: preferences.ErrInvalidInput, want: http.StatusBadRequest, code: "invalid_preferences_input"},
		{name: "generation", err: preferences.ErrGeneration, want: http.StatusConflict, code: "preferences_conflict"},
		{name: "revision", err: preferences.ErrRevision, want: http.StatusConflict, code: "preferences_conflict"},
		{name: "replay", err: preferences.ErrReplayConflict, want: http.StatusConflict, code: "preferences_conflict"},
		{name: "internal", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "preferences_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubPreferencesService{statusErr: test.err, applyErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, Preferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			readResponse := httptest.NewRecorder()
			handler.ServeHTTP(readResponse, authenticatedRequest(http.MethodGet, path, "", false))
			if readResponse.Code != test.want || !strings.Contains(readResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(readResponse.Body.String(), "private source path") {
				t.Fatalf("read status=%d body=%s", readResponse.Code, readResponse.Body.String())
			}
			writeRequest := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+authTestUUID(41)+`","expected_generation":0,"operation":"clear"}`, true)
			writeRequest.Header.Set("Idempotency-Key", "error-key")
			writeResponse := httptest.NewRecorder()
			handler.ServeHTTP(writeResponse, writeRequest)
			if writeResponse.Code != test.want || !strings.Contains(writeResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(writeResponse.Body.String(), "private source path") {
				t.Fatalf("write status=%d body=%s", writeResponse.Code, writeResponse.Body.String())
			}
		})
	}
}

func TestPreferencePublicConfigRequiresBothDependencies(t *testing.T) {
	for _, test := range []struct {
		name    string
		id      identity.Service
		service preferences.Service
		want    string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), service: &stubPreferencesService{}, want: `"preferences_enabled":true`},
		{name: "identity missing", service: &stubPreferencesService{}, want: `"preferences_enabled":false`},
		{name: "preferences missing", id: authenticatedStub(identity.SystemRoleUser), want: `"preferences_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, Preferences: test.service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubPreferencesService struct {
	status        preferences.PreferenceStatus
	statusErr     error
	applyErr      error
	statusCalls   int
	applyCalls    int
	statusAssetID string
	actor         preferences.Actor
	input         preferences.PreferenceInput
}

func (service *stubPreferencesService) PreferenceStatus(_ context.Context, actor preferences.Actor, assetID string) (preferences.PreferenceStatus, error) {
	service.statusCalls++
	service.actor, service.statusAssetID = actor, assetID
	return service.status, service.statusErr
}

func (service *stubPreferencesService) ApplyPreference(_ context.Context, actor preferences.Actor, input preferences.PreferenceInput) (preferences.PreferenceStatus, error) {
	service.applyCalls++
	service.actor, service.input = actor, input
	return service.status, service.applyErr
}
