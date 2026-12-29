package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func registerOnboardingRoutes(mux *routes, dependencies Dependencies) {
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
		var library identity.NewLibrary
		if !decodeIdentityJSON(writer, request, &library) {
			return
		}
		result, err := dependencies.Onboarding.CreateInitialLibrary(request.Context(), session, library, requestID(request))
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
		dependencies.Logger.Error("initial library unavailable", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusServiceUnavailable, "onboarding_unavailable", "onboarding is temporarily unavailable")
	}
}
