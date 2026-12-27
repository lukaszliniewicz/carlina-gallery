package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumCaptureTimezoneBodyBytes = 512

func registerCaptureTimezoneRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/capture-timezone/options", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeCaptureTimezoneInputError(writer, request)
			return
		}
		if dependencies.CaptureTimezone == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_timezone_unavailable", "capture timezone policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		options, err := dependencies.CaptureTimezone.Options(request.Context(), captureTimezoneActor(session, request), request.PathValue("libraryID"))
		if err != nil {
			writeCaptureTimezoneServiceError(writer, request, dependencies, "read capture timezone options", err)
			return
		}
		writeJSON(writer, http.StatusOK, options)
	})

	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/capture-timezone", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength > 0 || len(request.TransferEncoding) != 0 {
			writeCaptureTimezoneInputError(writer, request)
			return
		}
		if dependencies.CaptureTimezone == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_timezone_unavailable", "capture timezone policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.CaptureTimezone.Status(request.Context(), captureTimezoneActor(session, request), request.PathValue("libraryID"))
		if err != nil {
			writeCaptureTimezoneServiceError(writer, request, dependencies, "read capture timezone policy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("PUT /api/v1/libraries/{libraryID}/capture-timezone", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" {
			writeCaptureTimezoneInputError(writer, request)
			return
		}
		if dependencies.CaptureTimezone == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_timezone_unavailable", "capture timezone policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		input, ok := decodeCaptureTimezoneInput(writer, request)
		if !ok {
			return
		}
		status, err := dependencies.CaptureTimezone.Update(request.Context(), captureTimezoneActor(session, request), request.PathValue("libraryID"), input)
		if err != nil {
			writeCaptureTimezoneServiceError(writer, request, dependencies, "update capture timezone policy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	registerCaptureTimezoneControlRoute(mux, dependencies, "POST /api/v1/libraries/{libraryID}/capture-timezone/cancel", "cancel capture timezone policy", func(ctx context.Context, service capturetime.Service, actor capturetime.Actor, libraryID string) (capturetime.Status, error) {
		return service.Cancel(ctx, actor, libraryID)
	})
	registerCaptureTimezoneControlRoute(mux, dependencies, "POST /api/v1/libraries/{libraryID}/capture-timezone/retry", "retry capture timezone policy", func(ctx context.Context, service capturetime.Service, actor capturetime.Actor, libraryID string) (capturetime.Status, error) {
		return service.Retry(ctx, actor, libraryID)
	})
}

type captureTimezoneControl func(context.Context, capturetime.Service, capturetime.Actor, string) (capturetime.Status, error)

func registerCaptureTimezoneControlRoute(mux *http.ServeMux, dependencies Dependencies, pattern, operation string, control captureTimezoneControl) {
	mux.HandleFunc(pattern, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeCaptureTimezoneInputError(writer, request)
			return
		}
		if dependencies.CaptureTimezone == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_timezone_unavailable", "capture timezone policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		status, err := control(request.Context(), dependencies.CaptureTimezone, captureTimezoneActor(session, request), request.PathValue("libraryID"))
		if err != nil {
			writeCaptureTimezoneServiceError(writer, request, dependencies, operation, err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}

func captureTimezoneActor(session identity.Session, request *http.Request) capturetime.Actor {
	// Keep actor construction in one place so a future mutation cannot omit the
	// stored CSRF-hash fence accidentally.
	return capturetime.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func decodeCaptureTimezoneInput(writer http.ResponseWriter, request *http.Request) (capturetime.UpdateInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return capturetime.UpdateInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumCaptureTimezoneBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeCaptureTimezoneInputError(writer, request)
		return capturetime.UpdateInput{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid || len(fields) != 2 {
		writeCaptureTimezoneInputError(writer, request)
		return capturetime.UpdateInput{}, false
	}
	var timezone *string
	if bytes.Equal(fields["timezone"], []byte("null")) {
		timezone = nil
	} else if value, valid := decodeExactJSONString(fields["timezone"]); valid {
		timezone = &value
	} else {
		writeCaptureTimezoneInputError(writer, request)
		return capturetime.UpdateInput{}, false
	}
	expected, valid := decodeExactInt64(fields["expected_generation"])
	if !valid || expected < 0 {
		writeCaptureTimezoneInputError(writer, request)
		return capturetime.UpdateInput{}, false
	}
	return capturetime.UpdateInput{Timezone: timezone, ExpectedGeneration: expected}, true
}

func decodeExactInt64(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.ContainsAny(raw, ".eE") || bytes.Equal(raw, []byte("-0")) {
		return 0, false
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return value, err == nil
}

func writeCaptureTimezoneInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_capture_timezone_input", "the capture timezone request is invalid")
}

func writeCaptureTimezoneServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, capturetime.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "capture_timezone_forbidden", "the library capture timezone policy is not permitted")
	case errors.Is(err, capturetime.ErrInvalidInput), errors.Is(err, capturetime.ErrInvalidZone):
		writeCaptureTimezoneInputError(writer, request)
	case errors.Is(err, capturetime.ErrGeneration), errors.Is(err, capturetime.ErrPending), errors.Is(err, capturetime.ErrNoPending):
		writeError(writer, request, http.StatusConflict, "capture_timezone_conflict", "the capture timezone policy changed; reload its status")
	case errors.Is(err, capturetime.ErrTZDataUnavailable), errors.Is(err, capturetime.ErrTZDataDrift):
		writeError(writer, request, http.StatusServiceUnavailable, "capture_timezone_unavailable", "capture timezone processing is temporarily unavailable")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "capture_timezone_failed", "the capture timezone policy could not be processed")
	}
}
