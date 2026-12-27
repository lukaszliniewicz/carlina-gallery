package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maxOnboardingLibraryBodyBytes = 1024

func registerOnboardingRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/onboarding/library", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.Onboarding == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "onboarding_unavailable", "onboarding is not configured")
			return
		}
		input, ok := decodeOnboardingLibraryInput(writer, request)
		if !ok {
			return
		}
		result, err := dependencies.Onboarding.CreateInitialLibrary(request.Context(), session,
			input, requestID(request))
		if err != nil {
			writeOnboardingError(writer, request, dependencies, err)
			return
		}
		status := http.StatusOK
		if result.Created {
			status = http.StatusCreated
		}
		writeJSON(writer, status, result)
	})
}

// decodeOnboardingLibraryInput accepts an object with exactly a name.
func decodeOnboardingLibraryInput(writer http.ResponseWriter, request *http.Request) (identity.CreateInitialLibraryInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return identity.CreateInitialLibraryInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxOnboardingLibraryBodyBytes)
	body, err := io.ReadAll(request.Body)
	if err != nil {
		writeOnboardingInputError(writer, request)
		return identity.CreateInitialLibraryInput{}, false
	}
	fields, ok := decodeExactJSONObject(body)
	if !ok || len(fields) != 1 {
		writeOnboardingInputError(writer, request)
		return identity.CreateInitialLibraryInput{}, false
	}
	name, ok := decodeExactJSONString(fields["name"])
	if !ok {
		writeOnboardingInputError(writer, request)
		return identity.CreateInitialLibraryInput{}, false
	}
	return identity.CreateInitialLibraryInput{Name: name}, true
}

func writeOnboardingInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_onboarding_input", "the request body must contain exactly name")
}

// decodeExactJSONObject retains each field token so duplicate keys cannot be
// collapsed by map unmarshalling. It also proves the object consumes all bytes.
func decodeExactJSONObject(raw []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		field, err := decoder.Token()
		name, isName := field.(string)
		if err != nil || !isName {
			return nil, false
		}
		if _, exists := fields[name]; exists {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = bytes.TrimSpace(value)
	}
	last, err := decoder.Token()
	if err != nil || last != json.Delim('}') {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return fields, true
}

func decodeExactJSONString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func decodeExactJSONBool(raw json.RawMessage) (bool, bool) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func writeOnboardingError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_onboarding_input", "the onboarding input is invalid")
	case errors.Is(err, identity.ErrUnauthenticated):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, identity.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "operation_forbidden", "the operation is not permitted")
	case errors.Is(err, identity.ErrConflict):
		writeError(writer, request, http.StatusConflict, "onboarding_conflict", "the initial library cannot be created from the current state")
	default:
		// Do not attach the service error: PostgreSQL and store-adapter errors can
		// contain operational configuration that does not belong in browser logs.
		dependencies.Logger.Error("initial library unavailable", "request_id", requestID(request))
		writeError(writer, request, http.StatusServiceUnavailable, "onboarding_unavailable", "onboarding is temporarily unavailable")
	}
}
