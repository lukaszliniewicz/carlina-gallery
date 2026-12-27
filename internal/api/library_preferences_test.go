package api

import (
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
)

func TestLibraryPreferenceRoutesUseSeparateStrictContractAndSafeProjection(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	assetID, revisionID, preferenceRevisionID := authTestUUID(60), authTestUUID(61), authTestUUID(62)
	rating := 4
	service := &stubLibraryPreferenceService{status: librarypreferences.PreferenceStatus{
		AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: authTestUUID(63), Generation: 2,
		PreferenceRevisionID: preferenceRevisionID, Favorite: true, Rating: &rating, Editable: true,
		History: []librarypreferences.PreferenceHistory{{
			PreferenceRevisionID: preferenceRevisionID, Generation: 2, Operation: librarypreferences.Set,
			Favorite: true, Rating: &rating, CreatedAt: time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC), CreatedBy: "Alex",
		}},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, LibraryPreferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + assetID + "/library-preferences"

	readResponse := httptest.NewRecorder()
	handler.ServeHTTP(readResponse, authenticatedRequest(http.MethodGet, path, "", false))
	if readResponse.Code != http.StatusOK || service.statusCalls != 1 || service.statusAssetID != assetID || readResponse.Header().Get("Cache-Control") != "no-store" || !strings.Contains(readResponse.Body.String(), `"editable":true`) {
		t.Fatalf("read status=%d calls=%d asset=%q cache=%q body=%s", readResponse.Code, service.statusCalls, service.statusAssetID, readResponse.Header().Get("Cache-Control"), readResponse.Body.String())
	}
	for _, forbidden := range []string{"session_id", "actor_user_id", "observed_revision_id", "restore_preference_revision_id", "private/path"} {
		if strings.Contains(readResponse.Body.String(), forbidden) {
			t.Fatalf("safe projection leaked %q: %s", forbidden, readResponse.Body.String())
		}
	}

	request := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"set","favorite":false,"rating":4}`, true)
	request.Header.Set("Idempotency-Key", "library-preference-one")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.applyCalls != 1 || service.input.AssetID != assetID || service.input.ExpectedRevisionID != revisionID || service.input.ExpectedGeneration != 2 || service.input.Operation != librarypreferences.Set || service.input.Favorite || service.input.Rating == nil || *service.input.Rating != 4 || service.input.IdempotencyKey != "library-preference-one" {
		t.Fatalf("write status=%d calls=%d input=%+v body=%s", response.Code, service.applyCalls, service.input, response.Body.String())
	}
	if service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.CSRFHash == "" || service.actor.RequestID == "" {
		t.Fatalf("unsafe actor was incomplete: %+v", service.actor)
	}

	missingCSRF := authenticatedRequest(http.MethodPost, path+"/commands", `{"expected_revision_id":"`+revisionID+`","expected_generation":2,"operation":"clear"}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "library-preference-csrf")
	missingResponse := httptest.NewRecorder()
	handler.ServeHTTP(missingResponse, missingCSRF)
	if missingResponse.Code != http.StatusForbidden || service.applyCalls != 1 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", missingResponse.Code, service.applyCalls, missingResponse.Body.String())
	}
}

func TestLibraryPreferenceRoutesRejectMalformedCommandsAndReplayHeaders(t *testing.T) {
	assetID, revisionID := authTestUUID(64), authTestUUID(65)
	service := &stubLibraryPreferenceService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), LibraryPreferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + assetID + "/library-preferences/commands"
	for _, test := range []struct {
		name  string
		body  string
		setup func(*http.Request)
	}{
		{name: "missing content type", body: `{}`, setup: func(*http.Request) {}},
		{name: "unknown field", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":0,"operation":"clear","extra":true}`, setup: func(request *http.Request) { request.Header.Set("Idempotency-Key", "bad-extra") }},
		{name: "invalid rating", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":0,"operation":"set","favorite":true,"rating":6}`, setup: func(request *http.Request) { request.Header.Set("Idempotency-Key", "bad-rating") }},
		{name: "duplicate idempotency", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":0,"operation":"clear"}`, setup: func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}},
		{name: "query", body: `{"expected_revision_id":"` + revisionID + `","expected_generation":0,"operation":"clear"}`, setup: func(request *http.Request) {
			request.URL.RawQuery = "unexpected=1"
			request.Header.Set("Idempotency-Key", "bad-query")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, path, test.body, true)
			test.setup(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_library_preferences_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.applyCalls != 0 {
		t.Fatalf("invalid commands reached service: %d", service.applyCalls)
	}
}

func TestLibraryPreferenceRoutesMapViewerAndOpaqueServiceErrors(t *testing.T) {
	assetID := authTestUUID(66)
	for _, test := range []struct {
		name      string
		err       error
		wantRead  int
		wantWrite int
		code      string
	}{
		{name: "access", err: librarypreferences.ErrAccessDenied, wantRead: http.StatusNotFound, wantWrite: http.StatusForbidden, code: "library_preferences_not_found"},
		{name: "missing", err: librarypreferences.ErrNotFound, wantRead: http.StatusNotFound, wantWrite: http.StatusNotFound, code: "library_preferences_not_found"},
		{name: "invalid", err: librarypreferences.ErrInvalidInput, wantRead: http.StatusBadRequest, wantWrite: http.StatusBadRequest, code: "invalid_library_preferences_input"},
		{name: "generation", err: librarypreferences.ErrGeneration, wantRead: http.StatusConflict, wantWrite: http.StatusConflict, code: "library_preferences_conflict"},
		{name: "revision", err: librarypreferences.ErrRevision, wantRead: http.StatusConflict, wantWrite: http.StatusConflict, code: "library_preferences_conflict"},
		{name: "replay", err: librarypreferences.ErrReplayConflict, wantRead: http.StatusConflict, wantWrite: http.StatusConflict, code: "library_preferences_conflict"},
		{name: "internal", err: errors.New("private source path /srv/photos"), wantRead: http.StatusInternalServerError, wantWrite: http.StatusInternalServerError, code: "library_preferences_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubLibraryPreferenceService{statusErr: test.err, applyErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), LibraryPreferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			readResponse := httptest.NewRecorder()
			handler.ServeHTTP(readResponse, authenticatedRequest(http.MethodGet, "/api/v1/gallery/assets/"+assetID+"/library-preferences", "", false))
			if readResponse.Code != test.wantRead || !strings.Contains(readResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(readResponse.Body.String(), "private source path") {
				t.Fatalf("read status=%d body=%s", readResponse.Code, readResponse.Body.String())
			}
			writeRequest := authenticatedRequest(http.MethodPost, "/api/v1/gallery/assets/"+assetID+"/library-preferences/commands", `{"expected_revision_id":"`+authTestUUID(67)+`","expected_generation":0,"operation":"clear"}`, true)
			writeRequest.Header.Set("Idempotency-Key", "error-key")
			writeResponse := httptest.NewRecorder()
			handler.ServeHTTP(writeResponse, writeRequest)
			wantCode := test.code
			if test.name == "access" {
				wantCode = "library_preferences_forbidden"
			}
			if writeResponse.Code != test.wantWrite || !strings.Contains(writeResponse.Body.String(), `"code":"`+wantCode+`"`) || strings.Contains(writeResponse.Body.String(), "private source path") {
				t.Fatalf("write status=%d body=%s", writeResponse.Code, writeResponse.Body.String())
			}
		})
	}
}

func TestLibraryPreferencePublicConfigRequiresIdentityAndService(t *testing.T) {
	for _, test := range []struct {
		name     string
		identity identity.Service
		service  librarypreferences.Service
		want     string
	}{
		{name: "both", identity: authenticatedStub(identity.SystemRoleUser), service: &stubLibraryPreferenceService{}, want: `"library_preferences_enabled":true`},
		{name: "identity missing", service: &stubLibraryPreferenceService{}, want: `"library_preferences_enabled":false`},
		{name: "service missing", identity: authenticatedStub(identity.SystemRoleUser), want: `"library_preferences_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.identity, LibraryPreferences: test.service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubLibraryPreferenceService struct {
	status        librarypreferences.PreferenceStatus
	statusErr     error
	applyErr      error
	statusCalls   int
	applyCalls    int
	statusAssetID string
	actor         librarypreferences.Actor
	input         librarypreferences.PreferenceInput
}

func (service *stubLibraryPreferenceService) PreferenceStatus(_ context.Context, actor librarypreferences.Actor, assetID string) (librarypreferences.PreferenceStatus, error) {
	service.statusCalls++
	service.actor, service.statusAssetID = actor, assetID
	return service.status, service.statusErr
}

func (service *stubLibraryPreferenceService) ApplyPreference(_ context.Context, actor librarypreferences.Actor, input librarypreferences.PreferenceInput) (librarypreferences.PreferenceStatus, error) {
	service.applyCalls++
	service.actor, service.input = actor, input
	return service.status, service.applyErr
}
