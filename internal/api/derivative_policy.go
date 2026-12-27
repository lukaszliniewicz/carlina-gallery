package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumDerivativePolicyActivationBodyBytes = 4096

var derivativePolicyIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,512}$`)

func registerDerivativePolicyRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/derivative-policy", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeDerivativePolicyInputError(writer, request)
			return
		}
		if dependencies.DerivativePolicy == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "derivative_policy_unavailable", "derivative policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		libraryID := request.PathValue("libraryID")
		if !validDerivativePolicyPathID(libraryID) {
			writeDerivativePolicyNotFound(writer, request)
			return
		}
		status, err := dependencies.DerivativePolicy.Status(request.Context(), derivativePolicyActor(session, request), libraryID)
		if err != nil {
			writeDerivativePolicyServiceError(writer, request, dependencies, "read derivative policy status", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectDerivativePolicyStatus(status))
	})
	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/derivative-policy/activations", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeDerivativePolicyInputError(writer, request)
			return
		}
		if dependencies.DerivativePolicy == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "derivative_policy_unavailable", "derivative policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		libraryID := request.PathValue("libraryID")
		if !validDerivativePolicyPathID(libraryID) {
			writeDerivativePolicyNotFound(writer, request)
			return
		}
		idempotencyKey, ok := oneDerivativePolicyIdempotencyKey(request)
		if !ok {
			writeDerivativePolicyInputError(writer, request)
			return
		}
		input, ok := decodeDerivativePolicyActivationInput(writer, request)
		if !ok {
			return
		}
		input.LibraryID = libraryID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.DerivativePolicy.Activate(request.Context(), derivativePolicyActor(session, request), input)
		if err != nil {
			writeDerivativePolicyServiceError(writer, request, dependencies, "activate derivative policy", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectDerivativePolicyStatus(status))
	})
}

type derivativePolicyStatusProjection struct {
	State                     derivativepolicy.State      `json:"state"`
	Generation                int64                       `json:"generation"`
	Selection                 *derivativepolicy.Selection `json:"selection,omitempty"`
	FutureAutomaticOutputsMax *int                        `json:"future_automatic_outputs_max,omitempty"`
	FutureStorageEstimate     *string                     `json:"future_storage_estimate,omitempty"`
	FutureDurationEstimate    *string                     `json:"future_duration_estimate,omitempty"`
}

func projectDerivativePolicyStatus(status derivativepolicy.Status) derivativePolicyStatusProjection {
	projection := derivativePolicyStatusProjection{
		State: status.State, Generation: status.Generation, Selection: status.Selection,
	}
	if status.State == derivativepolicy.StateLegacy {
		return projection
	}
	projection.FutureAutomaticOutputsMax = &status.FutureAutomaticOutputsMax
	projection.FutureStorageEstimate = &status.FutureStorageEstimate
	projection.FutureDurationEstimate = &status.FutureDurationEstimate
	return projection
}

func derivativePolicyActor(session identity.Session, request *http.Request) derivativepolicy.Actor {
	return derivativepolicy.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func validDerivativePolicyPathID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func writeDerivativePolicyInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_derivative_policy_input", "the derivative policy request is invalid")
}

func oneDerivativePolicyIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, derivativePolicyIdempotencyKeyPattern.MatchString(value) && value == values[0]
}

func decodeDerivativePolicyActivationInput(writer http.ResponseWriter, request *http.Request) (derivativepolicy.ActivationInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return derivativepolicy.ActivationInput{}, false
	}
	if request.ContentLength > maximumDerivativePolicyActivationBodyBytes {
		writeDerivativePolicyInputError(writer, request)
		return derivativepolicy.ActivationInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumDerivativePolicyActivationBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeDerivativePolicyInputError(writer, request)
		return derivativepolicy.ActivationInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 2 {
		writeDerivativePolicyInputError(writer, request)
		return derivativepolicy.ActivationInput{}, false
	}
	for name := range fields {
		if name != "expected_generation" && name != "derivative_policy" {
			writeDerivativePolicyInputError(writer, request)
			return derivativepolicy.ActivationInput{}, false
		}
	}
	generation, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || generation < 1 {
		writeDerivativePolicyInputError(writer, request)
		return derivativepolicy.ActivationInput{}, false
	}
	selection, ok := decodeOnboardingDerivativePolicy(fields["derivative_policy"])
	if !ok {
		writeDerivativePolicyInputError(writer, request)
		return derivativepolicy.ActivationInput{}, false
	}
	return derivativepolicy.ActivationInput{
		ExpectedGeneration: generation,
		Selection:          derivativepolicy.Selection(selection),
	}, true
}

func writeDerivativePolicyNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "derivative_policy_not_found", "the derivative policy was not found")
}

func writeDerivativePolicyServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, derivativepolicy.ErrAccessDenied):
		writeDerivativePolicyNotFound(writer, request)
	case errors.Is(err, derivativepolicy.ErrInvalidInput):
		writeDerivativePolicyInputError(writer, request)
	case errors.Is(err, derivativepolicy.ErrConflict):
		writeError(writer, request, http.StatusConflict, "derivative_policy_conflict", "the derivative policy changed; reload its status")
	case errors.Is(err, derivativepolicy.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "derivative_policy_replay_conflict", "the activation request key was already used for different input")
	case errors.Is(err, derivativepolicy.ErrUnavailable):
		writeError(writer, request, http.StatusServiceUnavailable, "derivative_policy_unavailable", "the derivative policy is temporarily unavailable")
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "derivative_policy_failed", "the derivative policy operation could not be completed")
	}
}
