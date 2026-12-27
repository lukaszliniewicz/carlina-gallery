package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumDerivativePreparationBodyBytes = 512

var derivativePreparationIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

// registerDerivativePreparationRoutes exposes only the aggregate preparation
// control plane. Work-item, source, derivative, runtime, and job identities
// remain inside catalog and are never part of the browser projection.
func registerDerivativePreparationRoutes(mux *http.ServeMux, dependencies Dependencies) {
	base := "/api/v1/libraries/{libraryID}/derivative-preparation"
	mux.HandleFunc("GET "+base, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !derivativePreparationBodylessRequest(request) {
			writeDerivativePreparationInputError(writer, request)
			return
		}
		if dependencies.DerivativePreparation == nil {
			writeDerivativePreparationUnavailable(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		libraryID := request.PathValue("libraryID")
		if !validDerivativePreparationPathID(libraryID) {
			writeDerivativePreparationNotFound(writer, request)
			return
		}
		status, err := dependencies.DerivativePreparation.DerivativePreparationStatus(
			request.Context(), derivativePreparationActor(session, request), libraryID,
		)
		if err != nil {
			writeDerivativePreparationServiceError(writer, request, dependencies, "read derivative preparation", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
	mux.HandleFunc("GET "+base+"/measurements", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !derivativePreparationBodylessRequest(request) {
			writeDerivativePreparationInputError(writer, request)
			return
		}
		if dependencies.DerivativePreparation == nil {
			writeDerivativePreparationUnavailable(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		libraryID := request.PathValue("libraryID")
		if !validDerivativePreparationPathID(libraryID) {
			writeDerivativePreparationNotFound(writer, request)
			return
		}
		measurements, err := dependencies.DerivativePreparation.DerivativePreparationMeasurements(
			request.Context(), derivativePreparationActor(session, request), libraryID,
		)
		if err != nil {
			writeDerivativePreparationMeasurementsServiceError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, projectDerivativePreparationMeasurements(measurements))
	})

	for action, method := range map[string]derivativePreparationMutation{
		"start": func(ctx context.Context, service catalog.DerivativePreparationService, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
			return service.StartDerivativePreparation(ctx, actor, libraryID, input)
		},
		"cancel": func(ctx context.Context, service catalog.DerivativePreparationService, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
			return service.CancelDerivativePreparation(ctx, actor, libraryID, input)
		},
		"retry": func(ctx context.Context, service catalog.DerivativePreparationService, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
			return service.RetryDerivativePreparation(ctx, actor, libraryID, input)
		},
	} {
		action, method := action, method
		mux.HandleFunc("POST "+base+"/"+action, func(writer http.ResponseWriter, request *http.Request) {
			noStore(writer)
			if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
				writeDerivativePreparationInputError(writer, request)
				return
			}
			if dependencies.DerivativePreparation == nil {
				writeDerivativePreparationUnavailable(writer, request)
				return
			}
			session, ok := requireSession(writer, request, dependencies)
			if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
				return
			}
			libraryID := request.PathValue("libraryID")
			if !validDerivativePreparationPathID(libraryID) {
				writeDerivativePreparationNotFound(writer, request)
				return
			}
			idempotencyKey, ok := oneDerivativePreparationIdempotencyKey(request)
			if !ok {
				writeDerivativePreparationInputError(writer, request)
				return
			}
			input, ok := decodeDerivativePreparationInput(writer, request, action)
			if !ok {
				return
			}
			input.IdempotencyKey = idempotencyKey
			status, err := method(request.Context(), dependencies.DerivativePreparation,
				derivativePreparationActor(session, request), libraryID, input)
			if err != nil {
				writeDerivativePreparationServiceError(writer, request, dependencies, action+" derivative preparation", err)
				return
			}
			writeJSON(writer, http.StatusOK, status)
		})
	}
}

type derivativePreparationMutation func(context.Context, catalog.DerivativePreparationService, catalog.DerivativePreparationActor, string, catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error)

func derivativePreparationActor(session identity.Session, request *http.Request) catalog.DerivativePreparationActor {
	return catalog.DerivativePreparationActor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func derivativePreparationBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func validDerivativePreparationPathID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func oneDerivativePreparationIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value == values[0] && derivativePreparationIdempotencyKeyPattern.MatchString(value)
}

func decodeDerivativePreparationInput(writer http.ResponseWriter, request *http.Request, action string) (catalog.DerivativePreparationInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return catalog.DerivativePreparationInput{}, false
	}
	if request.ContentLength > maximumDerivativePreparationBodyBytes {
		writeDerivativePreparationInputError(writer, request)
		return catalog.DerivativePreparationInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumDerivativePreparationBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeDerivativePreparationInputError(writer, request)
		return catalog.DerivativePreparationInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) < 1 || len(fields) > 2 {
		writeDerivativePreparationInputError(writer, request)
		return catalog.DerivativePreparationInput{}, false
	}
	mode := ""
	for field, raw := range fields {
		if field == "expected_generation" {
			continue
		}
		if field != "preparation_mode" || action != "start" {
			writeDerivativePreparationInputError(writer, request)
			return catalog.DerivativePreparationInput{}, false
		}
		mode, ok = decodeExactJSONString(raw)
		if !ok || (mode != "policy" && mode != "single_preview_quick" && mode != "single_preview_direct") {
			writeDerivativePreparationInputError(writer, request)
			return catalog.DerivativePreparationInput{}, false
		}
	}
	if _, ok := fields["expected_generation"]; !ok {
		writeDerivativePreparationInputError(writer, request)
		return catalog.DerivativePreparationInput{}, false
	}
	expected, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expected < 0 {
		writeDerivativePreparationInputError(writer, request)
		return catalog.DerivativePreparationInput{}, false
	}
	return catalog.DerivativePreparationInput{ExpectedGeneration: expected, PreparationMode: mode}, true
}

func writeDerivativePreparationInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_derivative_preparation_input", "the derivative preparation request is invalid")
}

func writeDerivativePreparationUnavailable(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusServiceUnavailable, "derivative_preparation_unavailable", "derivative preparation is not configured")
}

func writeDerivativePreparationNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "derivative_preparation_not_found", "the derivative preparation was not found")
}

func writeDerivativePreparationServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, catalog.ErrDerivativePreparationAccessDenied):
		writeDerivativePreparationNotFound(writer, request)
	case errors.Is(err, catalog.ErrDerivativePreparationInvalidInput):
		writeDerivativePreparationInputError(writer, request)
	case errors.Is(err, catalog.ErrDerivativePreparationGeneration), errors.Is(err, catalog.ErrDerivativePreparationReplay), errors.Is(err, catalog.ErrDerivativePreparationNoRun):
		writeError(writer, request, http.StatusConflict, "derivative_preparation_conflict", "the derivative preparation changed; reload its status")
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "derivative_preparation_failed", "the derivative preparation operation could not be completed")
	}
}

// derivativePreparationMeasurementsResponse is a closed browser projection.
// The catalog type is deliberately not encoded directly: measurement facts
// must not grow the API surface with operation, source, runtime, or failure
// details that are useful only to internal reconciliation.
type derivativePreparationMeasurementsResponse struct {
	State                string                                        `json:"state"`
	CompletedOperations  int64                                         `json:"completed_operations"`
	FailedOperations     int64                                         `json:"failed_operations"`
	PublishedOutputBytes string                                        `json:"published_output_bytes"`
	QueueWait            *derivativePreparationMeasurementDistribution `json:"queue_wait,omitempty"`
	WorkerElapsed        *derivativePreparationMeasurementDistribution `json:"worker_elapsed,omitempty"`
}

type derivativePreparationMeasurementDistribution struct {
	Samples int64 `json:"samples"`
	P50MS   int64 `json:"p50_ms"`
	P95MS   int64 `json:"p95_ms"`
}

func projectDerivativePreparationMeasurements(measurements catalog.DerivativePreparationMeasurements) derivativePreparationMeasurementsResponse {
	return derivativePreparationMeasurementsResponse{
		State:                measurements.State,
		CompletedOperations:  measurements.CompletedOperations,
		FailedOperations:     measurements.FailedOperations,
		PublishedOutputBytes: measurements.PublishedOutputBytes,
		QueueWait:            projectDerivativePreparationMeasurementDistribution(measurements.QueueWait),
		WorkerElapsed:        projectDerivativePreparationMeasurementDistribution(measurements.WorkerElapsed),
	}
}

func projectDerivativePreparationMeasurementDistribution(distribution *catalog.DerivativePreparationDurationDistribution) *derivativePreparationMeasurementDistribution {
	if distribution == nil {
		return nil
	}
	return &derivativePreparationMeasurementDistribution{
		Samples: distribution.Samples,
		P50MS:   distribution.P50MS,
		P95MS:   distribution.P95MS,
	}
}

func writeDerivativePreparationMeasurementsServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	if errors.Is(err, catalog.ErrDerivativePreparationAccessDenied) {
		writeDerivativePreparationNotFound(writer, request)
		return
	}
	var rateLimited *catalog.DerivativePreparationMeasurementsRateLimitError
	if errors.Is(err, catalog.ErrDerivativePreparationMeasurementsRateLimited) && errors.As(err, &rateLimited) {
		retryAfter := rateLimited.RetryAfterSeconds
		if retryAfter < 1 {
			retryAfter = 1
		}
		writer.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
		writeError(writer, request, http.StatusTooManyRequests, "derivative_preparation_measurements_rate_limited", "derivative preparation measurements are temporarily rate limited")
		return
	}
	if errors.Is(err, catalog.ErrDerivativePreparationInvalidInput) {
		writeDerivativePreparationInputError(writer, request)
		return
	}
	if dependencies.Logger != nil {
		dependencies.Logger.Error("read derivative preparation measurements", "request_id", requestID(request), "error_class", "service_failure")
	}
	writeError(writer, request, http.StatusInternalServerError, "derivative_preparation_measurements_failed", "derivative preparation measurements could not be read")
}
