package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestRuntimeSettingsRoutesAuthorizeAndForwardBrowserIdentity(t *testing.T) {
	t.Parallel()
	runtime := &stubRuntimeSettings{status: runtimeBrowserStatus(), revision: runtimeBrowserRevision()}
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	handler := runtimeSettingsHandler(t, identityService, runtime, io.Discard)

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/runtime", "", false))
	if status.Code != http.StatusOK || runtime.statusCalls != 1 || runtime.statusActor != identityService.session.User.ID ||
		runtime.statusSession != identityService.session.ID || runtime.statusRequestID != "" {
		t.Fatalf("status=%d calls=%d actor=%q session=%q body=%s", status.Code, runtime.statusCalls,
			runtime.statusActor, runtime.statusSession, status.Body.String())
	}
	if status.Header().Get("Cache-Control") != "no-store" || !strings.Contains(status.Body.String(), `"activation_generation":7`) {
		t.Fatalf("headers=%v body=%s", status.Header(), status.Body.String())
	}

	revisionID := authTestUUID(70)
	revision := httptest.NewRecorder()
	handler.ServeHTTP(revision, authenticatedRequest(http.MethodGet,
		"/api/v1/admin/settings/runtime/revisions/"+revisionID, "", false))
	if revision.Code != http.StatusOK || runtime.revisionCalls != 1 || runtime.revisionID != revisionID ||
		runtime.revisionActor != identityService.session.User.ID || runtime.revisionSession != identityService.session.ID {
		t.Fatalf("status=%d calls=%d revision=%q actor=%q session=%q body=%s", revision.Code, runtime.revisionCalls,
			runtime.revisionID, runtime.revisionActor, runtime.revisionSession, revision.Body.String())
	}

	stage := httptest.NewRecorder()
	handler.ServeHTTP(stage, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/revisions",
		runtimeStageBody(authTestSecret(42), "set"), true))
	if stage.Code != http.StatusCreated || runtime.stageCalls != 1 || runtime.stageActor != identityService.session.User.ID ||
		runtime.stageSession != identityService.session.ID || runtime.stageRequestID == "" {
		t.Fatalf("status=%d calls=%d actor=%q session=%q request=%q body=%s", stage.Code, runtime.stageCalls,
			runtime.stageActor, runtime.stageSession, runtime.stageRequestID, stage.Body.String())
	}
	if runtime.stageGeneration != 7 || runtime.stageBaseRevisionID != authTestUUID(71) ||
		runtime.stageAction != runtimeconfig.BrowserCredentialSet {
		t.Fatalf("stage input = generation %d base %q action %q", runtime.stageGeneration, runtime.stageBaseRevisionID, runtime.stageAction)
	}

	initial := httptest.NewRecorder()
	handler.ServeHTTP(initial, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial",
		`{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"`+authTestSecret(52)+`"}`, true))
	if initial.Code != http.StatusCreated || runtime.initialCalls != 1 || runtime.initialActor != identityService.session.User.ID ||
		runtime.initialSession != identityService.session.ID || runtime.initialRequestID == "" {
		t.Fatalf("initial status=%d calls=%d actor=%q session=%q request=%q body=%s", initial.Code, runtime.initialCalls,
			runtime.initialActor, runtime.initialSession, runtime.initialRequestID, initial.Body.String())
	}
	if !strings.Contains(initial.Body.String(), `"credential_state":"set"`) || strings.Contains(initial.Body.String(), `"credential"`) {
		t.Fatalf("initial response is not the safe browser revision: %s", initial.Body.String())
	}

	validate := httptest.NewRecorder()
	handler.ServeHTTP(validate, authenticatedRequest(http.MethodPost,
		"/api/v1/admin/settings/runtime/revisions/"+revisionID+"/validate", "{}", true))
	if validate.Code != http.StatusOK || runtime.validateCalls != 1 || runtime.validateRevisionID != revisionID ||
		runtime.validateActor != identityService.session.User.ID || runtime.validateSession != identityService.session.ID || runtime.validateRequestID == "" {
		t.Fatalf("status=%d calls=%d revision=%q actor=%q session=%q request=%q body=%s", validate.Code,
			runtime.validateCalls, runtime.validateRevisionID, runtime.validateActor, runtime.validateSession,
			runtime.validateRequestID, validate.Body.String())
	}

	activate := httptest.NewRecorder()
	handler.ServeHTTP(activate, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/activate",
		`{"expected_activation_generation":7,"revision_id":"`+revisionID+`","validation_id":13,"reason":"operator-approved"}`, true))
	if activate.Code != http.StatusOK || runtime.activateCalls != 1 || runtime.activateActor != identityService.session.User.ID ||
		runtime.activateSession != identityService.session.ID || runtime.activateRequestID == "" || runtime.activateGeneration != 7 ||
		runtime.activateRevisionID != revisionID || runtime.activateValidationID != 13 || runtime.activateReason != "operator-approved" {
		t.Fatalf("status=%d calls=%d actor=%q session=%q generation=%d revision=%q validation=%d reason=%q request=%q body=%s",
			activate.Code, runtime.activateCalls, runtime.activateActor, runtime.activateSession, runtime.activateGeneration,
			runtime.activateRevisionID, runtime.activateValidationID, runtime.activateReason, runtime.activateRequestID, activate.Body.String())
	}
}

func TestRuntimeSettingsRoutesRequireAdministratorAndMutationAuthorization(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/runtime"

	unauthenticatedRuntime := &stubRuntimeSettings{}
	unauthenticated := httptest.NewRecorder()
	runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), unauthenticatedRuntime, io.Discard).
		ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized || unauthenticatedRuntime.statusCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, unauthenticatedRuntime.statusCalls)
	}

	ordinaryRuntime := &stubRuntimeSettings{}
	ordinary := httptest.NewRecorder()
	runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleUser), ordinaryRuntime, io.Discard).
		ServeHTTP(ordinary, authenticatedRequest(http.MethodGet, path, "", false))
	if ordinary.Code != http.StatusForbidden || ordinaryRuntime.statusCalls != 0 {
		t.Fatalf("ordinary status=%d calls=%d", ordinary.Code, ordinaryRuntime.statusCalls)
	}

	for _, test := range []struct {
		name    string
		request func() *http.Request
	}{
		{
			name: "initial missing csrf",
			request: func() *http.Request {
				return authenticatedRequest(http.MethodPost, path+"/initial", `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"`+authTestSecret(43)+`"}`, false)
			},
		},
		{
			name: "initial cross origin",
			request: func() *http.Request {
				request := authenticatedRequest(http.MethodPost, path+"/initial", `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"`+authTestSecret(44)+`"}`, true)
				request.Header.Set("Origin", "https://attacker.example.test")
				return request
			},
		},
		{
			name: "missing csrf",
			request: func() *http.Request {
				return authenticatedRequest(http.MethodPost, path+"/revisions", runtimeStageBody(authTestSecret(43), "set"), false)
			},
		},
		{
			name: "cross origin",
			request: func() *http.Request {
				request := authenticatedRequest(http.MethodPost, path+"/revisions", runtimeStageBody(authTestSecret(44), "set"), true)
				request.Header.Set("Origin", "https://attacker.example.test")
				return request
			},
		},
		{
			name: "same site fetch metadata",
			request: func() *http.Request {
				request := authenticatedRequest(http.MethodPost, path+"/revisions", runtimeStageBody(authTestSecret(45), "set"), true)
				request.Header.Set("Sec-Fetch-Site", "same-site")
				return request
			},
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			runtime := &stubRuntimeSettings{}
			identityService := authenticatedStub(identity.SystemRoleAdmin)
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test"},
				Identity: identityService, RuntimeSettings: runtime, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request())
			if response.Code != http.StatusForbidden || runtime.stageCalls != 0 || runtime.initialCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d stage=%d initial=%d headers=%v body=%s", response.Code, runtime.stageCalls, runtime.initialCalls, response.Header(), response.Body.String())
			}
		})
	}
}

func TestRuntimeSettingsInitialRejectsMalformedAndSecretShapes(t *testing.T) {
	t.Parallel()
	secret := authTestSecret(53)
	for _, test := range []struct {
		name, body, contentType string
		want                    int
	}{
		{name: "no JSON", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + secret + `"}`, contentType: "text/plain", want: http.StatusUnsupportedMediaType},
		{name: "null", body: "null", contentType: "application/json", want: http.StatusBadRequest},
		{name: "unknown selector", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + secret + `","model":"caller-selected"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "duplicate credential", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + secret + `","credential":"caller-selected"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "trailing", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + secret + `"} {}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "missing preset", body: `{"credential":"` + secret + `"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "unknown preset", body: `{"preset":"caller-selected","credential":"` + secret + `"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "duplicate preset", body: `{"preset":"siglip2_cpu","preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + secret + `"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "CPU short", body: `{"preset":"siglip2_cpu","credential":"short"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "CPU oversized", body: `{"preset":"siglip2_cpu","credential":"` + strings.Repeat("x", 4097) + `"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "CPU CR", body: `{"preset":"siglip2_cpu","credential":"` + secret + `\r"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "CPU LF", body: `{"preset":"siglip2_cpu","credential":"` + secret + `\n"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "CPU NUL", body: `{"preset":"siglip2_cpu","credential":"` + secret + `\u0000"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "missing", body: `{}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "empty", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":""}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "whitespace", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"   "}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "oversized", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + strings.Repeat("x", maximumRuntimeCredentialBytes+1) + `"}`, contentType: "application/json", want: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			runtime := &stubRuntimeSettings{}
			request := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial", test.body, true)
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, io.Discard).ServeHTTP(response, request)
			if response.Code != test.want || runtime.initialCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d calls=%d headers=%v body=%s", response.Code, test.want, runtime.initialCalls, response.Header(), response.Body.String())
			}
			if strings.Contains(response.Body.String(), secret) || strings.Contains(response.Body.String(), "caller-selected") {
				t.Fatalf("initial validation leaked request data: %s", response.Body.String())
			}
		})
	}
}

func TestRuntimeSettingsStageRejectsMalformedAndSecretShapes(t *testing.T) {
	t.Parallel()
	validSecret := authTestSecret(46)
	tests := []struct {
		name        string
		body        string
		contentType string
		want        int
	}{
		{name: "no JSON", body: runtimeStageBody(validSecret, "set"), contentType: "text/plain", want: http.StatusUnsupportedMediaType},
		{name: "null", body: "null", contentType: "application/json", want: http.StatusBadRequest},
		{name: "unknown", body: `{"expected_activation_generation":7,"expected_base_revision_id":"` + authTestUUID(71) + `","providers":[],"document":{"slot_id":"no"}}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "trailing", body: runtimeStageBody(validSecret, "set") + " {}", contentType: "application/json", want: http.StatusBadRequest},
		{name: "unchanged with credential", body: runtimeStageBody(validSecret, "unchanged"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "clear with credential", body: runtimeStageBody(validSecret, "clear"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "set without credential", body: runtimeStageBody("", "set"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "rotate without credential", body: runtimeStageBody("", "rotate"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "unknown action", body: runtimeStageBody("", "replace"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "too large credential", body: runtimeStageBody(strings.Repeat("a", maximumRuntimeCredentialBytes+1), "set"), contentType: "application/json", want: http.StatusBadRequest},
		{name: "too large body", body: `{"padding":"` + strings.Repeat("x", maximumRuntimeSettingsBodyBytes) + `"}`, contentType: "application/json", want: http.StatusRequestEntityTooLarge},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			runtime := &stubRuntimeSettings{}
			request := authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/revisions", test.body, true)
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, io.Discard).ServeHTTP(response, request)
			if response.Code != test.want || runtime.stageCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d calls=%d headers=%v body=%s", response.Code, test.want,
					runtime.stageCalls, response.Header(), response.Body.String())
			}
			if strings.Contains(response.Body.String(), validSecret) || strings.Contains(response.Body.String(), "slot_id") {
				t.Fatalf("invalid input leaked request data: %s", response.Body.String())
			}
		})
	}
}

func TestRuntimeSettingsValidationAcceptsOnlyAbsentOrEmptyObject(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/runtime/revisions/" + authTestUUID(72) + "/validate"
	for _, test := range []struct {
		name        string
		body        string
		contentType string
		want        int
	}{
		{name: "absent body", want: http.StatusOK},
		{name: "empty object", body: "{}", contentType: "application/json", want: http.StatusOK},
		{name: "unknown object", body: `{"document":"private"}`, contentType: "application/json", want: http.StatusBadRequest},
		{name: "null", body: "null", contentType: "application/json", want: http.StatusBadRequest},
		{name: "array", body: "[]", contentType: "application/json", want: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			runtime := &stubRuntimeSettings{}
			request := authenticatedRequest(http.MethodPost, path, test.body, true)
			if test.body != "" {
				request.Header.Set("Content-Type", test.contentType)
			}
			response := httptest.NewRecorder()
			runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, io.Discard).ServeHTTP(response, request)
			if response.Code != test.want || runtime.validateCalls != map[bool]int{true: 1, false: 0}[test.want == http.StatusOK] {
				t.Fatalf("status=%d want=%d calls=%d body=%s", response.Code, test.want, runtime.validateCalls, response.Body.String())
			}
		})
	}
}

func TestRuntimeSettingsErrorsRedactAndMapSafely(t *testing.T) {
	t.Parallel()
	secret := "runtime-super-secret"
	for _, test := range []struct {
		name       string
		path       string
		body       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "initial conflict", path: "/api/v1/admin/settings/runtime/initial", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + authTestSecret(47) + `"}`, err: settings.ErrConflict, wantStatus: http.StatusConflict, wantCode: "runtime_settings_conflict"},
		{name: "invalid", path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(authTestSecret(47), "set"), err: settings.ErrInvalidInput, wantStatus: http.StatusBadRequest, wantCode: "invalid_runtime_settings_request"},
		{name: "forbidden", path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(authTestSecret(48), "set"), err: settings.ErrForbidden, wantStatus: http.StatusForbidden, wantCode: "runtime_settings_forbidden"},
		{name: "not found", path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(authTestSecret(49), "set"), err: settings.ErrNotFound, wantStatus: http.StatusNotFound, wantCode: "runtime_settings_not_found"},
		{name: "settings conflict", path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(authTestSecret(50), "set"), err: settings.ErrConflict, wantStatus: http.StatusConflict, wantCode: "runtime_settings_conflict"},
		{name: "search conflict", path: "/api/v1/admin/settings/runtime/activate", body: runtimeActivateBody(), err: search.ErrConflict, wantStatus: http.StatusConflict, wantCode: "runtime_settings_conflict"},
		{name: "provenance", path: "/api/v1/admin/settings/runtime/revisions/" + authTestUUID(73) + "/validate", body: "", err: runtimeconfig.ErrAdapterBuildProvenance, wantStatus: http.StatusServiceUnavailable, wantCode: "runtime_adapter_unavailable"},
		{name: "validation failure", path: "/api/v1/admin/settings/runtime/revisions/" + authTestUUID(74) + "/validate", body: "", err: runtimeconfig.ErrValidationFailed, wantStatus: http.StatusUnprocessableEntity, wantCode: "runtime_validation_failed"},
		{name: "private generic error", path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(secret, "set"), err: errors.New("provider body " + secret + " /var/private/slot/999 raw-document"), wantStatus: http.StatusInternalServerError, wantCode: "runtime_settings_failed"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			runtime := &stubRuntimeSettings{stageErr: test.err, initialErr: test.err, activateErr: test.err, validateErr: test.err}
			request := authenticatedRequest(http.MethodPost, test.path, test.body, true)
			response := httptest.NewRecorder()
			runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, &logs).ServeHTTP(response, request)
			if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), `"code":"`+test.wantCode+`"`) ||
				!strings.Contains(response.Body.String(), `"request_id":"`) || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d headers=%v body=%s", response.Code, test.wantStatus, response.Header(), response.Body.String())
			}
			for _, forbidden := range []string{secret, "provider body", "/var/private", "slot/999", "raw-document", "adapter build", "digest"} {
				if strings.Contains(response.Body.String(), forbidden) {
					t.Fatalf("response leaked %q: body=%s", forbidden, response.Body.String())
				}
			}
			// An unexplained failure must leave its cause in the service's own log.
			if test.wantStatus == http.StatusInternalServerError && !strings.Contains(logs.String(), "provider body") {
				t.Fatalf("log has no cause: %s", logs.String())
			}
		})
	}
}

func TestRuntimeSettingsRedactsCredentialsAndWipesForwardedBuffer(t *testing.T) {
	t.Parallel()
	secret := "credential-that-must-never-escape"
	var logs bytes.Buffer
	runtime := &stubRuntimeSettings{revision: runtimeBrowserRevision()}
	response := httptest.NewRecorder()
	runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, &logs).ServeHTTP(response,
		authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/revisions", runtimeStageBody(secret, "set"), true))
	if response.Code != http.StatusCreated || runtime.stageCalls != 1 || len(runtime.stageCredential) != len(secret) {
		t.Fatalf("status=%d calls=%d credential=%q body=%s", response.Code, runtime.stageCalls, runtime.stageCredential, response.Body.String())
	}
	for _, byteValue := range runtime.stageCredential {
		if byteValue != 0 {
			t.Fatalf("forwarded credential buffer was not wiped: %q", runtime.stageCredential)
		}
	}
	for _, forbidden := range []string{secret, "slot_id", "material_version", "runtime_digest", "adapter_build", "provider-body", "/private/path"} {
		if strings.Contains(response.Body.String(), forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("response or log leaked %q: body=%s logs=%s", forbidden, response.Body.String(), logs.String())
		}
	}
	if !strings.Contains(response.Body.String(), `"credential_state":"set"`) || strings.Contains(response.Body.String(), `"credential"`) {
		t.Fatalf("browser response did not retain only safe credential state: %s", response.Body.String())
	}
	if got := (runtimeStageRequest{}).String(); !strings.Contains(got, "redacted") || strings.Contains(got, secret) {
		t.Fatalf("stage request string = %q", got)
	}
}

func TestRuntimeSettingsInitialRedactsAndWipesForwardedCredential(t *testing.T) {
	t.Parallel()
	secret := "initial-credential-that-must-never-escape"
	var logs bytes.Buffer
	runtime := &stubRuntimeSettings{revision: runtimeBrowserRevision()}
	response := httptest.NewRecorder()
	runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, &logs).ServeHTTP(response,
		authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial", `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"`+secret+`"}`, true))
	if response.Code != http.StatusCreated || runtime.initialCalls != 1 || len(runtime.initialCredential) != len(secret) {
		t.Fatalf("status=%d calls=%d credential=%q body=%s", response.Code, runtime.initialCalls, runtime.initialCredential, response.Body.String())
	}
	for _, value := range runtime.initialCredential {
		if value != 0 {
			t.Fatalf("forwarded initial credential was not wiped: %q", runtime.initialCredential)
		}
	}
	for _, forbidden := range []string{secret, "credential_slot_id", "material_version", "runtime_digest", "adapter_build"} {
		if strings.Contains(response.Body.String(), forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("response or log leaked %q: body=%s logs=%s", forbidden, response.Body.String(), logs.String())
		}
	}
	if got := (runtimeInitialStageRequest{}).String(); !strings.Contains(got, "redacted") || strings.Contains(got, secret) {
		t.Fatalf("initial request string = %q", got)
	}
}

func TestRuntimeSettingsUnavailableAndPublicCapability(t *testing.T) {
	t.Parallel()
	handler := runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), nil, io.Discard)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/runtime", "", false))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"runtime_settings_unavailable"`) ||
		response.Header().Get("Retry-After") != "5" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}

	public := httptest.NewRecorder()
	handler.ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if public.Code != http.StatusOK || !strings.Contains(public.Body.String(), `"runtime_settings_enabled":false`) {
		t.Fatalf("status=%d body=%s", public.Code, public.Body.String())
	}
	enabled := httptest.NewRecorder()
	runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), &stubRuntimeSettings{}, io.Discard).
		ServeHTTP(enabled, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if enabled.Code != http.StatusOK || !strings.Contains(enabled.Body.String(), `"runtime_settings_enabled":true`) {
		t.Fatalf("status=%d body=%s", enabled.Code, enabled.Body.String())
	}
}

func TestRuntimeSettingsRoutesAlwaysDisableResponseStorage(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, path, body string
		csrf                     bool
		want                     int
	}{
		{name: "status", method: http.MethodGet, path: "/api/v1/admin/settings/runtime", want: http.StatusOK},
		{name: "revision", method: http.MethodGet, path: "/api/v1/admin/settings/runtime/revisions/" + authTestUUID(79), want: http.StatusOK},
		{name: "stage", method: http.MethodPost, path: "/api/v1/admin/settings/runtime/revisions", body: runtimeStageBody(authTestSecret(51), "set"), csrf: true, want: http.StatusCreated},
		{name: "initial", method: http.MethodPost, path: "/api/v1/admin/settings/runtime/initial", body: `{"preset":"vertex_gemini_embedding_2_global_768_raw","credential":"` + authTestSecret(54) + `"}`, csrf: true, want: http.StatusCreated},
		{name: "validate", method: http.MethodPost, path: "/api/v1/admin/settings/runtime/revisions/" + authTestUUID(80) + "/validate", csrf: true, want: http.StatusOK},
		{name: "activate", method: http.MethodPost, path: "/api/v1/admin/settings/runtime/activate", body: runtimeActivateBody(), csrf: true, want: http.StatusOK},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), &stubRuntimeSettings{revision: runtimeBrowserRevision()}, io.Discard).
				ServeHTTP(response, authenticatedRequest(test.method, test.path, test.body, test.csrf))
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want,
					response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func runtimeSettingsHandler(t *testing.T, identityService identity.Service, runtime RuntimeSettingsService, logWriter io.Writer) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: identityService,
		RuntimeSettings: runtime, Logger: slog.New(slog.NewTextHandler(logWriter, nil)),
	})
}

func runtimeStageBody(credential, action string) string {
	return `{"expected_activation_generation":7,"expected_base_revision_id":"` + authTestUUID(71) + `","providers":[{"key":"local","display_name":"Local endpoint","endpoint":"https://embedding.example.test","request_timeout":"10s","max_image_bytes":1048576,"credential_action":"` + action + `","credential":"` + credential + `"}]}`
}

func runtimeActivateBody() string {
	return `{"expected_activation_generation":7,"revision_id":"` + authTestUUID(75) + `","validation_id":13}`
}

func runtimeBrowserStatus() runtimeconfig.BrowserStatus {
	return runtimeconfig.BrowserStatus{ActivationGeneration: 7, ActiveRevisionID: authTestUUID(76), LatestRevisionID: authTestUUID(77), AdapterAvailable: true}
}

func runtimeBrowserRevision() runtimeconfig.BrowserRevision {
	return runtimeconfig.BrowserRevision{
		RevisionID: authTestUUID(78), CreationSequence: 8, AdapterAvailable: true,
		Validation: runtimeconfig.BrowserValidationMetadata{Status: "unvalidated"},
		Providers: []runtimeconfig.BrowserProvider{{
			Key: "local", DisplayName: "Local endpoint", RequestTimeout: "10s", MaxImageBytes: 1_048_576,
			CredentialState: "set",
		}},
	}
}

type stubRuntimeSettings struct {
	status        runtimeconfig.BrowserStatus
	statusErr     error
	revision      runtimeconfig.BrowserRevision
	revisionErr   error
	stageResult   runtimeconfig.BrowserRevision
	stageErr      error
	initialResult runtimeconfig.BrowserRevision
	initialErr    error
	validate      runtimeconfig.BrowserValidationResult
	validateErr   error
	activate      runtimeconfig.BrowserActivationResult
	activateErr   error

	statusCalls, revisionCalls, stageCalls, initialCalls, validateCalls, activateCalls    int
	statusActor, statusSession, statusRequestID                                           string
	revisionActor, revisionSession, revisionID                                            string
	stageActor, stageSession, stageRequestID                                              string
	stageBaseRevisionID                                                                   string
	stageGeneration                                                                       int64
	stageAction                                                                           runtimeconfig.BrowserCredentialAction
	stageInput                                                                            runtimeconfig.BrowserStageInput
	stageCredential                                                                       []byte
	initialActor, initialSession, initialRequestID, initialPreset                         string
	initialCredential                                                                     []byte
	validateActor, validateSession, validateRevisionID, validateRequestID                 string
	activateActor, activateSession, activateRevisionID, activateReason, activateRequestID string
	activateGeneration, activateValidationID                                              int64
}

func (service *stubRuntimeSettings) StageBrowserRuntimeInitial(_ context.Context, actorUserID, actorSessionID, preset string,
	credential []byte, requestID string,
) (runtimeconfig.BrowserRevision, error) {
	service.initialCalls++
	service.initialPreset = preset
	service.initialActor, service.initialSession, service.initialRequestID = actorUserID, actorSessionID, requestID
	service.initialCredential = credential
	if service.initialResult.RevisionID != "" || service.initialErr != nil {
		return service.initialResult, service.initialErr
	}
	return service.revision, nil
}

func (service *stubRuntimeSettings) BrowserStatus(_ context.Context, actorUserID, actorSessionID string) (runtimeconfig.BrowserStatus, error) {
	service.statusCalls++
	service.statusActor, service.statusSession = actorUserID, actorSessionID
	return service.status, service.statusErr
}

func (service *stubRuntimeSettings) BrowserRevision(_ context.Context, actorUserID, actorSessionID, revisionID string) (runtimeconfig.BrowserRevision, error) {
	service.revisionCalls++
	service.revisionActor, service.revisionSession, service.revisionID = actorUserID, actorSessionID, revisionID
	return service.revision, service.revisionErr
}

func (service *stubRuntimeSettings) StageBrowser(_ context.Context, actorUserID, actorSessionID string,
	input runtimeconfig.BrowserStageInput, requestID string,
) (runtimeconfig.BrowserRevision, error) {
	service.stageCalls++
	service.stageActor, service.stageSession, service.stageRequestID = actorUserID, actorSessionID, requestID
	service.stageGeneration, service.stageBaseRevisionID = input.ExpectedActivationGeneration, input.ExpectedBaseRevisionID
	service.stageInput = input
	if len(input.Providers) > 0 {
		service.stageCredential = input.Providers[0].Credential
		service.stageAction = input.Providers[0].CredentialAction
	}
	if service.stageResult.RevisionID != "" || service.stageErr != nil {
		return service.stageResult, service.stageErr
	}
	return service.revision, nil
}

func (service *stubRuntimeSettings) ValidateBrowser(_ context.Context, actorUserID, actorSessionID, revisionID, requestID string) (runtimeconfig.BrowserValidationResult, error) {
	service.validateCalls++
	service.validateActor, service.validateSession, service.validateRevisionID, service.validateRequestID = actorUserID, actorSessionID, revisionID, requestID
	if service.validate.ValidationID != 0 || service.validateErr != nil {
		return service.validate, service.validateErr
	}
	return runtimeconfig.BrowserValidationResult{ValidationID: 13, RevisionID: revisionID, Status: "ok", Code: "runtime.ready"}, nil
}

func (service *stubRuntimeSettings) ActivateBrowser(_ context.Context, actorUserID, actorSessionID string,
	expectedGeneration int64, revisionID string, validationID int64, reason, requestID string,
) (runtimeconfig.BrowserActivationResult, error) {
	service.activateCalls++
	service.activateActor, service.activateSession = actorUserID, actorSessionID
	service.activateGeneration, service.activateRevisionID, service.activateValidationID = expectedGeneration, revisionID, validationID
	service.activateReason, service.activateRequestID = reason, requestID
	if service.activate.RevisionID != "" || service.activateErr != nil {
		return service.activate, service.activateErr
	}
	return runtimeconfig.BrowserActivationResult{ActivationGeneration: expectedGeneration + 1, RevisionID: revisionID}, nil
}

func TestRuntimeSettingsInitialCPUForwardsExplicitPresetAndWipes(t *testing.T) {
	t.Parallel()
	for _, size := range []int{32, 4096} {
		runtime := &stubRuntimeSettings{revision: runtimeBrowserRevision()}
		response := httptest.NewRecorder()
		runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, io.Discard).ServeHTTP(response,
			authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial",
				`{"preset":"siglip2_cpu","credential":"`+strings.Repeat("a", size)+`"}`, true))
		if response.Code != http.StatusCreated || runtime.initialCalls != 1 || runtime.initialPreset != runtimeconfig.InitialBrowserRuntimePresetSigLIP2CPU || len(runtime.initialCredential) != size {
			t.Fatalf("CPU initial stage status=%d calls=%d preset=%q", response.Code, runtime.initialCalls, runtime.initialPreset)
		}
		for _, value := range runtime.initialCredential {
			if value != 0 {
				t.Fatal("CPU credential was not wiped")
			}
		}
	}
}
