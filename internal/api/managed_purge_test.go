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
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
)

func TestManagedPurgeRoutesExposeOnlySafeConfirmationAndStatus(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	assetID, revisionID, libraryID := authTestUUID(8), authTestUUID(9), authTestUUID(10)
	service := &stubManagedPurgeService{
		confirmation: managedpurge.Confirmation{Token: "opaque-confirmation", ExpiresAt: authTestNow.Add(5 * time.Minute)},
		status: managedpurge.Status{
			AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: libraryID,
			LifecycleGeneration: 8, State: managedpurge.StatePending,
			FailureCode: managedpurge.FailurePlanBlocked, Replayed: true,
		},
	}
	handler := managedPurgeTestHandler(identityService, service)
	confirmationPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/confirmations"
	commandPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/commands"
	statusPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge"

	confirmationRequest := authenticatedRequest(http.MethodPost, confirmationPath,
		`{"expected_revision_id":"`+revisionID+`","expected_lifecycle_generation":7,"expected_policy_generation":2,"expected_hold_generation":3}`, true)
	confirmationResponse := httptest.NewRecorder()
	handler.ServeHTTP(confirmationResponse, confirmationRequest)
	wantConfirmation := `{"confirmation_token":"opaque-confirmation","expires_at":"2026-08-04T12:05:00Z"}` + "\n"
	if confirmationResponse.Code != http.StatusOK || confirmationResponse.Header().Get("Cache-Control") != "no-store" || confirmationResponse.Body.String() != wantConfirmation {
		t.Fatalf("confirmation status=%d cache=%q body=%s", confirmationResponse.Code, confirmationResponse.Header().Get("Cache-Control"), confirmationResponse.Body.String())
	}
	if service.createCalls != 1 || service.createInput.AssetID != assetID || service.createInput.ExpectedRevisionID != revisionID ||
		service.createInput.ExpectedLifecycleGeneration != 7 || service.createInput.ExpectedPolicyGeneration != 2 || service.createInput.ExpectedHoldGeneration != 3 ||
		service.createActor.CSRFHash == "" || service.createActor.RequestID == "" {
		t.Fatalf("confirmation calls=%d input=%+v actor=%+v", service.createCalls, service.createInput, service.createActor)
	}
	if strings.Contains(confirmationResponse.Body.String(), assetID) || strings.Contains(confirmationResponse.Body.String(), "library_id") || strings.Contains(confirmationResponse.Body.String(), "private") {
		t.Fatalf("confirmation response leaked non-confirmation data: %s", confirmationResponse.Body.String())
	}

	commandRequest := authenticatedRequest(http.MethodPost, commandPath,
		`{"confirmation_token":"opaque-confirmation","acknowledgement":"PURGE"}`, true)
	commandRequest.Header.Set("Idempotency-Key", "purge-command-1")
	commandResponse := httptest.NewRecorder()
	handler.ServeHTTP(commandResponse, commandRequest)
	wantStatus := `{"asset_id":"` + assetID + `","current_revision_id":"` + revisionID + `","library_id":"` + libraryID + `","lifecycle_generation":8,"state":"pending","failure_code":"plan_blocked","replayed":true}` + "\n"
	if commandResponse.Code != http.StatusOK || commandResponse.Body.String() != wantStatus {
		t.Fatalf("command status=%d body=%s", commandResponse.Code, commandResponse.Body.String())
	}
	if service.applyCalls != 1 || service.applyInput.AssetID != assetID || service.applyInput.ConfirmationToken != "opaque-confirmation" ||
		service.applyInput.Acknowledgement != "PURGE" || service.applyInput.IdempotencyKey != "purge-command-1" {
		t.Fatalf("apply calls=%d input=%+v", service.applyCalls, service.applyInput)
	}

	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, authenticatedRequest(http.MethodGet, statusPath, "", false))
	if statusResponse.Code != http.StatusOK || statusResponse.Header().Get("Cache-Control") != "no-store" || statusResponse.Body.String() != wantStatus {
		t.Fatalf("status code=%d cache=%q body=%s", statusResponse.Code, statusResponse.Header().Get("Cache-Control"), statusResponse.Body.String())
	}
	for _, body := range []string{confirmationResponse.Body.String(), commandResponse.Body.String(), statusResponse.Body.String()} {
		for _, forbidden := range []string{"blob", "store", "object_key", "sha256", "byte_length", "source", "reason", "deadline", "token_digest", "actor_user_id", "job_payload"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("managed purge response leaked %q: %s", forbidden, body)
			}
		}
	}
}

func TestManagedPurgeRoutesRequireStrictAuthBodiesAndHeaders(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubManagedPurgeService{}
	handler := managedPurgeTestHandler(identityService, service)
	assetID, revisionID := authTestUUID(8), authTestUUID(9)
	confirmationPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/confirmations"
	commandPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/commands"
	validConfirmation := `{"expected_revision_id":"` + revisionID + `","expected_lifecycle_generation":7,"expected_policy_generation":2,"expected_hold_generation":3}`
	validCommand := `{"confirmation_token":"opaque-confirmation","acknowledgement":"PURGE"}`

	tests := []struct {
		name, method, path, body string
		csrf, idempotency        bool
		want                     int
	}{
		{name: "confirmation missing csrf", method: http.MethodPost, path: confirmationPath, body: validConfirmation, want: http.StatusForbidden},
		{name: "confirmation query", method: http.MethodPost, path: confirmationPath + "?unexpected=1", body: validConfirmation, csrf: true, want: http.StatusBadRequest},
		{name: "confirmation missing field", method: http.MethodPost, path: confirmationPath, body: strings.Replace(validConfirmation, `,"expected_hold_generation":3`, "", 1), csrf: true, want: http.StatusBadRequest},
		{name: "confirmation unknown field", method: http.MethodPost, path: confirmationPath, body: validConfirmation[:len(validConfirmation)-1] + `,"extra":1}`, csrf: true, want: http.StatusBadRequest},
		{name: "confirmation duplicate field", method: http.MethodPost, path: confirmationPath, body: strings.Replace(validConfirmation, `,"expected_policy_generation":2`, `,"expected_policy_generation":2,"expected_policy_generation":3`, 1), csrf: true, want: http.StatusBadRequest},
		{name: "confirmation negative generation", method: http.MethodPost, path: confirmationPath, body: strings.Replace(validConfirmation, `"expected_hold_generation":3`, `"expected_hold_generation":-1`, 1), csrf: true, want: http.StatusBadRequest},
		{name: "confirmation uppercase revision", method: http.MethodPost, path: confirmationPath, body: strings.Replace(validConfirmation, revisionID, "00000000-0000-4000-8000-00000000000A", 1), csrf: true, want: http.StatusBadRequest},
		{name: "confirmation body too large", method: http.MethodPost, path: confirmationPath, body: `{"expected_revision_id":"` + revisionID + `","expected_lifecycle_generation":7,"expected_policy_generation":2,"expected_hold_generation":3,"padding":"` + strings.Repeat("x", maximumManagedPurgeCommandBodyBytes) + `"}`, csrf: true, want: http.StatusRequestEntityTooLarge},
		{name: "command missing csrf", method: http.MethodPost, path: commandPath, body: validCommand, idempotency: true, want: http.StatusForbidden},
		{name: "command missing idempotency", method: http.MethodPost, path: commandPath, body: validCommand, csrf: true, want: http.StatusBadRequest},
		{name: "command query", method: http.MethodPost, path: commandPath + "?unexpected=1", body: validCommand, csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command unknown field", method: http.MethodPost, path: commandPath, body: validCommand[:len(validCommand)-1] + `,"extra":1}`, csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command duplicate field", method: http.MethodPost, path: commandPath, body: strings.Replace(validCommand, `,"acknowledgement":"PURGE"`, `,"acknowledgement":"PURGE","acknowledgement":"PURGE"`, 1), csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command wrong acknowledgement", method: http.MethodPost, path: commandPath, body: strings.Replace(validCommand, "PURGE", "purge", 1), csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command empty token", method: http.MethodPost, path: commandPath, body: strings.Replace(validCommand, "opaque-confirmation", " ", 1), csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command control token", method: http.MethodPost, path: commandPath, body: strings.Replace(validCommand, "opaque-confirmation", "token\\nleak", 1), csrf: true, idempotency: true, want: http.StatusBadRequest},
		{name: "command body too large", method: http.MethodPost, path: commandPath, body: validCommand[:len(validCommand)-1] + `,"padding":"` + strings.Repeat("x", maximumManagedPurgeCommandBodyBytes) + `"}`, csrf: true, idempotency: true, want: http.StatusRequestEntityTooLarge},
		{name: "status query", method: http.MethodGet, path: "/api/v1/gallery/assets/" + assetID + "/managed-purge?unexpected=1", want: http.StatusBadRequest},
		{name: "status body", method: http.MethodGet, path: "/api/v1/gallery/assets/" + assetID + "/managed-purge", body: "{}", want: http.StatusBadRequest},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(test.method, test.path, test.body, test.csrf)
			if test.idempotency {
				request.Header.Set("Idempotency-Key", "purge-test")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
	if service.createCalls != 0 || service.applyCalls != 0 || service.statusCalls != 0 {
		t.Fatalf("invalid requests reached service: create=%d apply=%d status=%d", service.createCalls, service.applyCalls, service.statusCalls)
	}
}

func TestManagedPurgeRoutesMapClosedErrorsWithoutLeakingDetails(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	assetID, revisionID := authTestUUID(8), authTestUUID(9)
	confirmationPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/confirmations"
	commandPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge/commands"
	statusPath := "/api/v1/gallery/assets/" + assetID + "/managed-purge"
	confirmationBody := `{"expected_revision_id":"` + revisionID + `","expected_lifecycle_generation":7,"expected_policy_generation":2,"expected_hold_generation":3}`
	commandBody := `{"confirmation_token":"opaque-confirmation","acknowledgement":"PURGE"}`
	tests := []struct {
		name, method, path, body string
		err                      error
		want                     int
	}{
		{name: "confirmation readable but forbidden", method: http.MethodPost, path: confirmationPath, body: confirmationBody, err: managedpurge.ErrAccessDenied, want: http.StatusForbidden},
		{name: "confirmation stale", method: http.MethodPost, path: confirmationPath, body: confirmationBody, err: managedpurge.ErrStale, want: http.StatusConflict},
		{name: "confirmation ineligible", method: http.MethodPost, path: confirmationPath, body: confirmationBody, err: managedpurge.ErrNotEligible, want: http.StatusConflict},
		{name: "command confirmation opaque", method: http.MethodPost, path: commandPath, body: commandBody, err: managedpurge.ErrConfirmation, want: http.StatusConflict},
		{name: "command replay conflict", method: http.MethodPost, path: commandPath, body: commandBody, err: managedpurge.ErrReplayConflict, want: http.StatusConflict},
		{name: "command unavailable", method: http.MethodPost, path: commandPath, body: commandBody, err: managedpurge.ErrUnavailable, want: http.StatusServiceUnavailable},
		{name: "status not found", method: http.MethodGet, path: statusPath, err: managedpurge.ErrNotFound, want: http.StatusNotFound},
		{name: "status readable but forbidden", method: http.MethodGet, path: statusPath, err: managedpurge.ErrAccessDenied, want: http.StatusForbidden},
		{name: "status failure redacted", method: http.MethodGet, path: statusPath, err: errors.New("private object key /srv/originals"), want: http.StatusInternalServerError},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubManagedPurgeService{createErr: test.err, applyErr: test.err, statusErr: test.err}
			handler := managedPurgeTestHandler(identityService, service)
			request := authenticatedRequest(test.method, test.path, test.body, test.method == http.MethodPost)
			if test.method == http.MethodPost && strings.Contains(test.path, "/commands") {
				request.Header.Set("Idempotency-Key", "purge-error-test")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || strings.Contains(response.Body.String(), "private object key") || strings.Contains(response.Body.String(), "/srv/originals") {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

func TestManagedPurgeCapabilityRequiresIdentityAndService(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubManagedPurgeService{}
	for _, test := range []struct {
		name string
		id   identity.Service
		view managedpurge.Service
		want string
	}{
		{name: "enabled", id: identityService, view: service, want: `"managed_purge_enabled":true`},
		{name: "identity missing", view: service, want: `"managed_purge_enabled":false`},
		{name: "service missing", id: identityService, want: `"managed_purge_enabled":false`},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			New(Dependencies{Config: config.Config{WebDirectory: t.TempDir()}, Identity: test.id, ManagedPurge: test.view, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubManagedPurgeService struct {
	confirmation managedpurge.Confirmation
	status       managedpurge.Status
	createErr    error
	applyErr     error
	statusErr    error
	createActor  managedpurge.Actor
	applyActor   managedpurge.Actor
	statusActor  managedpurge.Actor
	createInput  managedpurge.ConfirmationInput
	applyInput   managedpurge.CommandInput
	statusAsset  string
	createCalls  int
	applyCalls   int
	statusCalls  int
}

func (service *stubManagedPurgeService) CreateConfirmation(_ context.Context, actor managedpurge.Actor, input managedpurge.ConfirmationInput) (managedpurge.Confirmation, error) {
	service.createCalls++
	service.createActor, service.createInput = actor, input
	return service.confirmation, service.createErr
}

func (service *stubManagedPurgeService) Apply(_ context.Context, actor managedpurge.Actor, input managedpurge.CommandInput) (managedpurge.Status, error) {
	service.applyCalls++
	service.applyActor, service.applyInput = actor, input
	return service.status, service.applyErr
}

func (service *stubManagedPurgeService) Status(_ context.Context, actor managedpurge.Actor, assetID string) (managedpurge.Status, error) {
	service.statusCalls++
	service.statusActor, service.statusAsset = actor, assetID
	return service.status, service.statusErr
}

func (*stubManagedPurgeService) CleanupExpiredConfirmations(context.Context, int) (int, error) {
	return 0, nil
}

func managedPurgeTestHandler(identityService identity.Service, service managedpurge.Service) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: ""}, Identity: identityService,
		ManagedPurge: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
