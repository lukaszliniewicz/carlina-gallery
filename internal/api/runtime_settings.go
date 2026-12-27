package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// maximumRuntimeSettingsBodyBytes is deliberately below the aggregate maximum
// possible credential payload. Browser settings are a small control-plane
// patch, not a general-purpose configuration import API.
const (
	maximumRuntimeSettingsBodyBytes = 256 << 10
	maximumRuntimeCredentialBytes   = 16_368
	maximumRuntimeProviders         = 32
	maximumRuntimeReasonBytes       = 500
)

type runtimeStageRequest struct {
	ExpectedActivationGeneration int64                         `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string                        `json:"expected_base_revision_id"`
	Providers                    []runtimeProviderStageRequest `json:"providers"`
}

// String and GoString prevent accidental diagnostic formatting from printing
// write-only credentials if this private DTO later reaches instrumentation.
func (runtimeStageRequest) String() string   { return "api.runtimeStageRequest(redacted)" }
func (runtimeStageRequest) GoString() string { return "api.runtimeStageRequest(redacted)" }

type runtimeProviderStageRequest struct {
	Key              string `json:"key"`
	DisplayName      string `json:"display_name"`
	Endpoint         string `json:"endpoint,omitempty"`
	RequestTimeout   string `json:"request_timeout"`
	MaxImageBytes    int64  `json:"max_image_bytes"`
	CredentialAction string `json:"credential_action"`
	Credential       string `json:"credential,omitempty"`
}

func (runtimeProviderStageRequest) String() string {
	return "api.runtimeProviderStageRequest(redacted)"
}
func (runtimeProviderStageRequest) GoString() string {
	return "api.runtimeProviderStageRequest(redacted)"
}

// runtimeInitialStageRequest selects a fixed server-owned preset. Provider,
// model, endpoint, and activation fields remain server-owned.
// Its formatting methods must remain redacted because Credential is write-only.
type runtimeInitialStageRequest struct {
	Preset               string `json:"preset"`
	Credential           string `json:"credential,omitempty"`
	UseManagedCredential bool   `json:"use_managed_credential,omitempty"`
}

type runtimeStatusResponse struct {
	runtimeconfig.BrowserStatus
	ManagedCPU bool `json:"managed_cpu"`
}

func (runtimeInitialStageRequest) String() string { return "api.runtimeInitialStageRequest(redacted)" }
func (runtimeInitialStageRequest) GoString() string {
	return "api.runtimeInitialStageRequest(redacted)"
}

type runtimeActivateRequest struct {
	ExpectedActivationGeneration int64  `json:"expected_activation_generation"`
	RevisionID                   string `json:"revision_id"`
	ValidationID                 int64  `json:"validation_id"`
	Reason                       string `json:"reason,omitempty"`
}

func registerRuntimeSettingsRoutes(mux *http.ServeMux, dependencies Dependencies) {
	registerRuntimeEmbeddingProfileRoutes(mux, dependencies)
	mux.HandleFunc("GET /api/v1/admin/settings/runtime", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		status, err := dependencies.RuntimeSettings.BrowserStatus(request.Context(), session.User.ID, session.ID)
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "read runtime settings", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, runtimeStatusResponse{
			BrowserStatus: status, ManagedCPU: dependencies.Config.ManagedCPUKeyFile != "",
		})
	})

	mux.HandleFunc("GET /api/v1/admin/settings/runtime/revisions/{revisionID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		revision, err := dependencies.RuntimeSettings.BrowserRevision(request.Context(), session.User.ID, session.ID, request.PathValue("revisionID"))
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "read runtime settings revision", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, revision)
	})

	mux.HandleFunc("POST /api/v1/admin/settings/runtime/initial", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		var body runtimeInitialStageRequest
		if !decodeRuntimeSettingsJSON(writer, request, &body) {
			return
		}
		defer func() { body.Credential = "" }()
		var credential []byte
		var valid bool
		if body.UseManagedCredential {
			if body.Preset != runtimeconfig.InitialBrowserRuntimePresetSigLIP2CPU || body.Credential != "" || dependencies.Config.ManagedCPUKeyFile == "" {
				writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the runtime settings request is invalid")
				return
			}
			var err error
			credential, err = providers.ReadManagedCPUBearerFile(dependencies.Config.ManagedCPUKeyFile)
			if err != nil {
				writeRuntimeSettingsUnavailable(writer, request)
				return
			}
			valid = settings.ValidInitialBrowserRuntimeCredential(body.Preset, credential)
		} else {
			credential, valid = body.credentialBytes()
		}
		defer clear(credential)
		if !valid {
			writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the runtime settings request is invalid")
			return
		}
		result, err := dependencies.RuntimeSettings.StageBrowserRuntimeInitial(request.Context(), session.User.ID, session.ID, body.Preset, credential, requestID(request))
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "stage initial runtime settings", err, false)
			return
		}
		writeJSON(writer, http.StatusCreated, result)
	})

	mux.HandleFunc("POST /api/v1/admin/settings/runtime/revisions", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		var body runtimeStageRequest
		if !decodeRuntimeSettingsJSON(writer, request, &body) {
			return
		}
		input, err := body.browserInput()
		if err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the runtime settings request is invalid")
			return
		}
		defer wipeRuntimeStageInput(&input)
		revision, err := dependencies.RuntimeSettings.StageBrowser(request.Context(), session.User.ID, session.ID, input, requestID(request))
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "stage runtime settings", err, false)
			return
		}
		writeJSON(writer, http.StatusCreated, revision)
	})

	mux.HandleFunc("POST /api/v1/admin/settings/runtime/revisions/{revisionID}/validate", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		if !decodeOptionalEmptyRuntimeSettingsJSON(writer, request) {
			return
		}
		result, err := dependencies.RuntimeSettings.ValidateBrowser(request.Context(), session.User.ID, session.ID,
			request.PathValue("revisionID"), requestID(request))
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "validate runtime settings", err, true)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})

	mux.HandleFunc("POST /api/v1/admin/settings/runtime/activate", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.RuntimeSettings == nil {
			writeRuntimeSettingsUnavailable(writer, request)
			return
		}
		var body runtimeActivateRequest
		if !decodeRuntimeSettingsJSON(writer, request, &body) {
			return
		}
		if body.ExpectedActivationGeneration < 0 || strings.TrimSpace(body.RevisionID) == "" || body.ValidationID < 1 ||
			len(body.Reason) > maximumRuntimeReasonBytes {
			writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the runtime settings request is invalid")
			return
		}
		result, err := dependencies.RuntimeSettings.ActivateBrowser(request.Context(), session.User.ID, session.ID,
			body.ExpectedActivationGeneration, body.RevisionID, body.ValidationID, body.Reason, requestID(request))
		if err != nil {
			writeRuntimeSettingsError(writer, request, dependencies, "activate runtime settings", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
}

func (request *runtimeInitialStageRequest) credentialBytes() ([]byte, bool) {
	if request == nil {
		return nil, false
	}
	credential := []byte(request.Credential)
	request.Credential = ""
	if !settings.ValidInitialBrowserRuntimeCredential(request.Preset, credential) {
		clear(credential)
		return nil, false
	}
	return credential, true
}

func (request *runtimeStageRequest) browserInput() (result runtimeconfig.BrowserStageInput, err error) {
	defer request.clear()
	defer func() {
		if err != nil {
			wipeRuntimeStageInput(&result)
		}
	}()
	if request.ExpectedActivationGeneration < 0 || strings.TrimSpace(request.ExpectedBaseRevisionID) == "" ||
		len(request.Providers) == 0 || len(request.Providers) > maximumRuntimeProviders {
		return runtimeconfig.BrowserStageInput{}, errors.New("invalid browser stage request")
	}
	result.ExpectedActivationGeneration = request.ExpectedActivationGeneration
	result.ExpectedBaseRevisionID = request.ExpectedBaseRevisionID
	result.Providers = make([]runtimeconfig.BrowserProviderStage, 0, len(request.Providers))
	for index := range request.Providers {
		provider := &request.Providers[index]
		if len(provider.Key) > 128 || len(provider.DisplayName) > 512 || len(provider.Endpoint) > 2048 ||
			len(provider.RequestTimeout) > 64 || provider.MaxImageBytes < 0 || len(provider.Credential) > maximumRuntimeCredentialBytes {
			return runtimeconfig.BrowserStageInput{}, errors.New("invalid browser provider stage request")
		}
		action := runtimeconfig.BrowserCredentialAction(provider.CredentialAction)
		switch action {
		case runtimeconfig.BrowserCredentialSet, runtimeconfig.BrowserCredentialRotate:
			if provider.Credential == "" {
				return runtimeconfig.BrowserStageInput{}, errors.New("credential is required")
			}
		case runtimeconfig.BrowserCredentialUnchanged, runtimeconfig.BrowserCredentialClear:
			if provider.Credential != "" {
				return runtimeconfig.BrowserStageInput{}, errors.New("credential is not permitted")
			}
		default:
			return runtimeconfig.BrowserStageInput{}, errors.New("credential action is invalid")
		}
		result.Providers = append(result.Providers, runtimeconfig.BrowserProviderStage{
			Key: provider.Key, DisplayName: provider.DisplayName, Endpoint: provider.Endpoint,
			RequestTimeout: provider.RequestTimeout, MaxImageBytes: provider.MaxImageBytes,
			CredentialAction: action, Credential: []byte(provider.Credential),
		})
		// Drop this reference as soon as the mutable byte copy exists. Go strings
		// cannot be wiped, hence the request itself never implements String.
		provider.Credential = ""
	}
	return result, nil
}

func (request *runtimeStageRequest) clear() {
	if request == nil {
		return
	}
	for index := range request.Providers {
		request.Providers[index].Credential = ""
	}
	clear(request.Providers)
	request.Providers = nil
	request.ExpectedBaseRevisionID = ""
}

func wipeRuntimeStageInput(input *runtimeconfig.BrowserStageInput) {
	if input == nil {
		return
	}
	for index := range input.Providers {
		clear(input.Providers[index].Credential)
		input.Providers[index].Credential = nil
	}
	clear(input.Providers)
	input.Providers = nil
	input.ExpectedBaseRevisionID = ""
}

func decodeRuntimeSettingsJSON(writer http.ResponseWriter, request *http.Request, target any) bool {
	if request.ContentLength > maximumRuntimeSettingsBodyBytes {
		writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumRuntimeSettingsBodyBytes)
	raw, err := io.ReadAll(request.Body)
	defer clear(raw)
	if err != nil {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return false
		}
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	if !runtimeSettingsObjectHasUniqueFields(trimmed) {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must contain one JSON object")
		return false
	}
	return true
}

// runtimeSettingsObjectHasUniqueFields closes encoding/json's otherwise
// last-key-wins behavior for the top-level browser settings object. In
// particular the initial endpoint accepts exactly one credential member,
// never a caller's ambiguous duplicate value. Values remain RawMessage here
// so this check never formats or logs write-only plaintext.
func runtimeSettingsObjectHasUniqueFields(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err = decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return false
		}
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return false
		}
	}
	token, err = decoder.Token()
	return err == nil && token == json.Delim('}')
}

func decodeOptionalEmptyRuntimeSettingsJSON(writer http.ResponseWriter, request *http.Request) bool {
	if request.Body == nil || request.ContentLength == 0 {
		return true
	}
	var body map[string]json.RawMessage
	if !decodeRuntimeSettingsJSON(writer, request, &body) {
		return false
	}
	if len(body) != 0 {
		writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the validation request must be empty")
		return false
	}
	return true
}

func writeRuntimeSettingsUnavailable(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Retry-After", "5")
	writeError(writer, request, http.StatusServiceUnavailable, "runtime_settings_unavailable", "runtime settings are not configured")
}

func writeRuntimeSettingsError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	operation string, err error, validation bool,
) {
	switch {
	case errors.Is(err, settings.ErrInvalidInput), errors.Is(err, runtimeconfig.ErrInvalidDocument):
		writeError(writer, request, http.StatusBadRequest, "invalid_runtime_settings_request", "the runtime settings request is invalid")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "runtime_settings_forbidden", "the runtime settings operation is not permitted")
	case errors.Is(err, settings.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "runtime_settings_not_found", "the requested runtime settings record was not found")
	case errors.Is(err, settings.ErrConflict), errors.Is(err, search.ErrConflict):
		writeError(writer, request, http.StatusConflict, "runtime_settings_conflict", "the runtime settings state changed; refresh and try again")
	case errors.Is(err, runtimeconfig.ErrAdapterBuildProvenance):
		writer.Header().Set("Retry-After", "5")
		writeError(writer, request, http.StatusServiceUnavailable, "runtime_adapter_unavailable", "runtime provider validation is unavailable")
	case validation && errors.Is(err, runtimeconfig.ErrValidationFailed):
		writeError(writer, request, http.StatusUnprocessableEntity, "runtime_validation_failed", "the runtime settings revision did not validate")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "runtime_settings_failed", "the runtime settings operation could not be completed")
	}
}
