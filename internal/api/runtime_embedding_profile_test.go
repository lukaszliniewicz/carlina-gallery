package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
)

type embeddingRuntimeStub struct {
	stubRuntimeSettings
	calls                   int
	actor, session, request string
	input                   runtimeconfig.BrowserAddEmbeddingInput
	err                     error
}

func (s *embeddingRuntimeStub) StageBrowserEmbedding(_ context.Context, actor, session string, input runtimeconfig.BrowserAddEmbeddingInput, request string) (runtimeconfig.BrowserRevision, error) {
	s.calls++
	s.actor = actor
	s.session = session
	s.request = request
	s.input = input
	return runtimeBrowserRevision(), s.err
}

func embeddingProfileJSON() string {
	return `{"key":"custom","kind":"openai_multimodal","display_name":"Custom embedding","endpoint":"http://127.0.0.1:8181/","request_timeout":"60s","max_image_bytes":1048576,"spaces":[{"key":"custom","version":1,"display_name":"Custom space","model_id":"model","model_revision":"revision","dimension":128,"native_dimension":128,"adapter_contract":"carlina-openai-multimodal-v1","preprocessing":{"normalization":"model-default"},"attestation_text":"synthetic canary","attestation_sha256":"` + strings.Repeat("a", 64) + `","attestation_image_sha256":"` + strings.Repeat("b", 64) + `"}]}`
}

func embeddingStageJSON() string {
	return `{"expected_activation_generation":7,"expected_base_revision_id":"` + authTestUUID(71) + `","profile":` + embeddingProfileJSON() + `,"credential":"short"}`
}

func TestEmbeddingProfileStageForwardsAuthorityAndReturnsSafeRevision(t *testing.T) {
	runtime := &embeddingRuntimeStub{}
	admin := authenticatedStub(identity.SystemRoleAdmin)
	handler := runtimeSettingsHandler(t, admin, runtime, io.Discard)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/providers/embedding", embeddingStageJSON(), true))
	if response.Code != http.StatusCreated || runtime.calls != 1 || runtime.actor != admin.session.User.ID || runtime.session != admin.session.ID || runtime.request == "" {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, runtime.calls, response.Body.String())
	}
	if runtime.input.ExpectedActivationGeneration != 7 || runtime.input.ExpectedBaseRevisionID != authTestUUID(71) || runtime.input.Profile.Endpoint != "http://127.0.0.1:8181" || runtime.input.Profile.RequestTimeout != "1m0s" {
		t.Fatal("incorrect stage input")
	}
	if bytes.Count(runtime.input.Credential, []byte{0}) != len(runtime.input.Credential) {
		t.Fatal("borrowed credential not wiped")
	}
	for _, unsafe := range []string{"short", "credential_slot_id", "attestation_text", `"preprocessing":`} {
		if strings.Contains(response.Body.String(), unsafe) {
			t.Fatalf("unsafe response contains %q", unsafe)
		}
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing no-store")
	}
}

func TestEmbeddingProfileRoutesRequireAdminAndCSRF(t *testing.T) {
	for _, route := range []struct{ path, body string }{
		{"/api/v1/admin/settings/runtime/providers/embedding", embeddingStageJSON()},
		{"/api/v1/admin/settings/runtime/embedding-profile/validate-definition", embeddingProfileJSON()},
	} {
		for _, tc := range []struct {
			name                string
			role                string
			authenticated, csrf bool
			status              int
		}{
			{"anonymous", identity.SystemRoleAdmin, false, false, http.StatusUnauthorized},
			{"member", identity.SystemRoleUser, true, true, http.StatusForbidden},
			{"csrf", identity.SystemRoleAdmin, true, false, http.StatusForbidden},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				runtime := &embeddingRuntimeStub{}
				handler := runtimeSettingsHandler(t, authenticatedStub(tc.role), runtime, io.Discard)
				request := authenticatedRequest(http.MethodPost, route.path, route.body, tc.csrf)
				if !tc.authenticated {
					request = httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(route.body))
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != tc.status || runtime.calls != 0 {
					t.Fatalf("status=%d calls=%d", response.Code, runtime.calls)
				}
			})
		}
	}
}

func TestEmbeddingProfileMalformedClosedAndErrorsRedacted(t *testing.T) {
	valid := embeddingStageJSON()
	for _, raw := range []string{
		strings.Replace(valid, `"profile":{`, `"profile":{"api_key_file":"sensitive",`, 1),
		strings.Replace(valid, `"profile":{`, `"profile":{"credential_slot_id":"sensitive",`, 1),
		strings.Replace(valid, `"short"`, `"bad\nkey"`, 1),
		strings.Replace(valid, `"short"`, `"`+strings.Repeat("x", 4097)+`"`, 1),
		strings.Replace(valid, `"short"`, `"short","credential":"other"`, 1),
		valid + " {}",
		`{"profile":null}`,
	} {
		runtime := &embeddingRuntimeStub{}
		handler := runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, io.Discard)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/providers/embedding", raw, true))
		if response.Code != http.StatusBadRequest || runtime.calls != 0 || strings.Contains(response.Body.String(), "sensitive") {
			t.Fatalf("status=%d calls=%d body=%s", response.Code, runtime.calls, response.Body.String())
		}
	}
	var logs bytes.Buffer
	runtime := &embeddingRuntimeStub{err: errors.New("provider-response-sensitive")}
	handler := runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), runtime, &logs)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/providers/embedding", valid, true))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "provider-response-sensitive") {
		t.Fatalf("status=%d body=%s logs=%s", response.Code, response.Body.String(), logs.String())
	}
	request := runtimeEmbeddingStageRequest{Credential: "sensitive"}
	if strings.Contains(fmt.Sprintf("%v %#v", request, request), "sensitive") {
		t.Fatal("request formatting leaked")
	}
}

func TestEmbeddingProfileDefinitionValidationIsPure(t *testing.T) {
	// No RuntimeSettings service: successful validation has no staging dependency.
	handler := runtimeSettingsHandler(t, authenticatedStub(identity.SystemRoleAdmin), nil, io.Discard)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/embedding-profile/validate-definition", embeddingProfileJSON(), true))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var profile runtimeconfig.EmbeddingProfile
	if err := json.Unmarshal(response.Body.Bytes(), &profile); err != nil || profile.Endpoint != "http://127.0.0.1:8181" || profile.RequestTimeout != "1m0s" {
		t.Fatalf("normalized definition: %v", err)
	}
}
