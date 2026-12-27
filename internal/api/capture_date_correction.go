package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumCaptureDateCorrectionBodyBytes = 1024

func registerCaptureDateCorrectionRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/capture-date-correction", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeCaptureDateCorrectionInputError(writer, request)
			return
		}
		if dependencies.CaptureDate == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_date_correction_unavailable", "capture date correction is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.CaptureDate.Status(request.Context(), captureDateActor(session, request), request.PathValue("assetID"))
		if err != nil {
			writeCaptureDateCorrectionServiceError(writer, request, dependencies, "read capture date correction", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("PUT /api/v1/gallery/assets/{assetID}/capture-date-correction", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeCaptureDateCorrectionInputError(writer, request)
			return
		}
		if dependencies.CaptureDate == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_date_correction_unavailable", "capture date correction is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyValues := request.Header.Values("Idempotency-Key")
		if len(idempotencyValues) != 1 || strings.TrimSpace(idempotencyValues[0]) == "" {
			writeCaptureDateCorrectionInputError(writer, request)
			return
		}
		idempotencyKey := idempotencyValues[0]
		input, ok := decodeCaptureDateCorrectionInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = request.PathValue("assetID")
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.CaptureDate.Apply(request.Context(), captureDateActor(session, request), input)
		if err != nil {
			writeCaptureDateCorrectionServiceError(writer, request, dependencies, "apply capture date correction", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}

func captureDateActor(session identity.Session, request *http.Request) capturedate.Actor {
	return capturedate.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func decodeCaptureDateCorrectionInput(writer http.ResponseWriter, request *http.Request) (capturedate.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return capturedate.Input{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumCaptureDateCorrectionBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid {
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	operation, valid := decodeExactJSONString(fields["operation"])
	if !valid {
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	revisionID, valid := decodeExactJSONString(fields["revision_id"])
	if !valid {
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	expected, valid := decodeExactInt64(fields["expected_generation"])
	if !valid || expected < 0 {
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	input := capturedate.Input{RevisionID: revisionID, ExpectedGeneration: expected, Operation: capturedate.Operation(operation)}
	switch input.Operation {
	case capturedate.OperationSet:
		if len(fields) != 5 {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
		input.CapturedLocal, valid = decodeExactJSONString(fields["captured_local"])
		if !valid {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
		input.OffsetMinutes, valid = decodeExactInt(fields["offset_minutes"])
		if !valid {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
	case capturedate.OperationClear:
		if len(fields) != 3 {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
	case capturedate.OperationRestore:
		if len(fields) != 4 {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
		input.CorrectionRevisionID, valid = decodeExactJSONString(fields["correction_revision_id"])
		if !valid {
			writeCaptureDateCorrectionInputError(writer, request)
			return capturedate.Input{}, false
		}
	default:
		writeCaptureDateCorrectionInputError(writer, request)
		return capturedate.Input{}, false
	}
	return input, true
}

func decodeExactInt(raw json.RawMessage) (int, bool) {
	value, valid := decodeExactInt64(raw)
	if !valid || int64(int(value)) != value {
		return 0, false
	}
	return int(value), true
}

func writeCaptureDateCorrectionInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_capture_date_correction_input", "the capture date correction request is invalid")
}

func writeCaptureDateCorrectionServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, capturedate.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "capture_date_correction_forbidden", "the capture date correction is not permitted")
	case errors.Is(err, capturedate.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "capture_date_correction_not_found", "the asset was not found")
	case errors.Is(err, capturedate.ErrInvalidInput):
		writeCaptureDateCorrectionInputError(writer, request)
	case errors.Is(err, capturedate.ErrGeneration), errors.Is(err, capturedate.ErrRevision), errors.Is(err, capturedate.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "capture_date_correction_conflict", "the capture date correction changed; reload its status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "capture_date_correction_failed", "the capture date correction could not be processed")
	}
}
