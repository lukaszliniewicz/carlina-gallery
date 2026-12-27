package api

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func managedCPUSettingsHandler(t *testing.T, runtime *stubRuntimeSettings, path string, role string) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir(), ManagedCPUKeyFile: path},
		Identity: authenticatedStub(role), RuntimeSettings: runtime,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestRuntimeSettingsManagedCPUStagesWithoutBrowserSecretAndWipesBuffer(t *testing.T) {
	t.Parallel()
	secret := strings.Repeat("synthetic-local-token-", 4)
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := &stubRuntimeSettings{status: runtimeBrowserStatus(), initialResult: runtimeBrowserRevision()}
	handler := managedCPUSettingsHandler(t, runtime, path, identity.SystemRoleAdmin)
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/runtime", "", false))
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"managed_cpu":true`) || strings.Contains(status.Body.String(), path) {
		t.Fatal("managed capability was not safely projected")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial", `{"preset":"siglip2_cpu","use_managed_credential":true}`, true))
	if response.Code != http.StatusCreated || runtime.initialCalls != 1 || runtime.initialPreset != "siglip2_cpu" || len(runtime.initialCredential) != len(secret) {
		t.Fatalf("managed staging failed: status=%d calls=%d", response.Code, runtime.initialCalls)
	}
	if !bytes.Equal(runtime.initialCredential, make([]byte, len(secret))) {
		t.Fatal("borrowed managed credential buffer survived request")
	}
	if strings.Contains(response.Body.String(), secret) || strings.Contains(response.Body.String(), path) {
		t.Fatal("managed credential data escaped")
	}
	stored, err := os.ReadFile(path)
	if err != nil || string(stored) != secret {
		t.Fatal("managed source token was modified")
	}
}

func TestRuntimeSettingsManagedCPURequiresExactIntentAndCurrentAuthorization(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		body       string
		role       string
		csrf       bool
		configured bool
		want       int
	}{
		{"not installed", `{"preset":"siglip2_cpu","use_managed_credential":true}`, identity.SystemRoleAdmin, true, false, http.StatusBadRequest},
		{"different preset", `{"preset":"vertex_gemini_embedding_2_global_768_raw","use_managed_credential":true}`, identity.SystemRoleAdmin, true, true, http.StatusBadRequest},
		{"mixed credential", `{"preset":"siglip2_cpu","use_managed_credential":true,"credential":"synthetic-extra-value"}`, identity.SystemRoleAdmin, true, true, http.StatusBadRequest},
		{"missing token", `{"preset":"siglip2_cpu","use_managed_credential":true}`, identity.SystemRoleAdmin, true, true, http.StatusServiceUnavailable},
		{"csrf", `{"preset":"siglip2_cpu","use_managed_credential":true}`, identity.SystemRoleAdmin, false, true, http.StatusForbidden},
		{"role", `{"preset":"siglip2_cpu","use_managed_credential":true}`, identity.SystemRoleUser, true, true, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := ""
			if test.configured {
				path = filepath.Join(t.TempDir(), "missing-token")
			}
			runtime := &stubRuntimeSettings{}
			handler := managedCPUSettingsHandler(t, runtime, path, test.role)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/runtime/initial", test.body, test.csrf))
			if response.Code != test.want || runtime.initialCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d calls=%d", response.Code, test.want, runtime.initialCalls)
			}
			if strings.Contains(response.Body.String(), "synthetic-extra-value") || (path != "" && strings.Contains(response.Body.String(), path)) {
				t.Fatal("managed failure exposed request or local reference")
			}
		})
	}
}
