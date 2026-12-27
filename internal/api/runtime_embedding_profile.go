package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type runtimeEmbeddingStageService interface {
	StageBrowserEmbedding(context.Context, string, string, runtimeconfig.BrowserAddEmbeddingInput, string) (runtimeconfig.BrowserRevision, error)
}

type runtimeEmbeddingStageRequest struct {
	ExpectedActivationGeneration int64           `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string          `json:"expected_base_revision_id"`
	Profile                      json.RawMessage `json:"profile"`
	Credential                   string          `json:"credential,omitempty"`
}

func (runtimeEmbeddingStageRequest) String() string { return "runtimeEmbeddingStageRequest(redacted)" }
func (runtimeEmbeddingStageRequest) GoString() string {
	return "api.runtimeEmbeddingStageRequest(redacted)"
}

func registerRuntimeEmbeddingProfileRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/admin/settings/runtime/providers/embedding", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		session, ok := requireAdministrator(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		service, ok := dependencies.RuntimeSettings.(runtimeEmbeddingStageService)
		if !ok {
			writeRuntimeSettingsUnavailable(w, r)
			return
		}
		var body runtimeEmbeddingStageRequest
		defer func() { body.Credential = "" }()
		if !decodeRuntimeSettingsJSON(w, r, &body) {
			return
		}
		credential := []byte(body.Credential)
		body.Credential = ""
		defer clear(credential)
		profile, err := runtimeconfig.DecodeEmbeddingProfile(body.Profile)
		if err != nil || !settings.ValidBrowserRuntimeProviderCredential(credential) {
			writeRuntimeSettingsError(w, r, dependencies, "add embedding provider", settings.ErrInvalidInput, false)
			return
		}
		result, err := service.StageBrowserEmbedding(r.Context(), session.User.ID, session.ID, runtimeconfig.BrowserAddEmbeddingInput{
			ExpectedActivationGeneration: body.ExpectedActivationGeneration, ExpectedBaseRevisionID: body.ExpectedBaseRevisionID,
			Profile: profile, Credential: credential,
		}, requestID(r))
		if err != nil {
			writeRuntimeSettingsError(w, r, dependencies, "add embedding provider", err, false)
			return
		}
		writeJSON(w, http.StatusCreated, result)
	})

	mux.HandleFunc("POST /api/v1/admin/settings/runtime/embedding-profile/validate-definition", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		session, ok := requireAdministrator(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		var raw json.RawMessage
		if !decodeRuntimeSettingsJSON(w, r, &raw) {
			return
		}
		profile, err := runtimeconfig.DecodeEmbeddingProfile(raw)
		if err != nil {
			writeRuntimeSettingsError(w, r, dependencies, "validate embedding profile definition", err, false)
			return
		}
		writeJSON(w, http.StatusOK, profile)
	})
}
