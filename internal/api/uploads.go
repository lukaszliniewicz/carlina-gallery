package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

const uploadIdempotencyHeader = "Idempotency-Key"

func registerUploadRoutes(mux *http.ServeMux, dependencies Dependencies) {
	concurrency := dependencies.Config.BrowserUploadConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	gate := make(chan struct{}, concurrency)

	mux.HandleFunc("GET /api/v1/uploads/destinations", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" {
			writeUploadInputError(writer, request)
			return
		}
		if !requireUploadService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		destinations, err := dependencies.Uploads.ListDestinations(request.Context(), session)
		if err != nil {
			writeUploadError(writer, request, dependencies, "list upload destinations", err)
			return
		}
		limits, err := dependencies.ImportSettings.Limits(request.Context())
		if err != nil {
			writeImportSettingsError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"destinations": destinations,
			"limits": map[string]any{
				"max_bytes":       limits.LargestFileBytes,
				"max_concurrency": concurrency,
			},
		})
	})

	mux.HandleFunc("POST /api/v1/uploads", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireUploadService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		metadata, ok := parseUploadMetadata(writer, request)
		if !ok {
			return
		}
		if metadata.libraryID != "" {
			var err error
			metadata.destinationID, metadata.relativeChild, err = dependencies.Uploads.Locate(request.Context(), session, metadata.libraryID, metadata.folderID)
			if err != nil {
				writeUploadError(writer, request, dependencies, "find the folder of an upload", err)
				return
			}
		}
		limits, err := dependencies.ImportSettings.Limits(request.Context())
		if err != nil {
			writeImportSettingsError(writer, request, dependencies, err)
			return
		}
		maximumBytes := limits.LargestFileBytes
		if request.ContentLength > maximumBytes {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "upload_too_large", "the file exceeds the configured upload limit")
			return
		}
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		default:
			writer.Header().Set("Retry-After", "2")
			writeError(writer, request, http.StatusTooManyRequests, "upload_busy", "all browser upload slots are busy")
			return
		}

		timeout := dependencies.Config.BrowserUploadTimeout
		if timeout <= 0 {
			timeout = time.Minute
		}
		deadline := time.Now().Add(timeout)
		controller := http.NewResponseController(writer)
		_ = controller.SetReadDeadline(deadline)
		_ = controller.SetWriteDeadline(deadline)
		operationContext, cancel := context.WithTimeout(request.Context(), timeout)
		defer cancel()
		// The catalog ingestor reads at most maximumBytes+1 and classifies that
		// sentinel byte. This outer limit prevents a future implementation from
		// accidentally reading beyond the same hard boundary.
		request.Body = http.MaxBytesReader(writer, request.Body, maximumBytes+1)
		status, err := dependencies.Uploads.Create(operationContext, session, upload.CreateRequest{
			DestinationID: metadata.destinationID, RelativeChild: metadata.relativeChild,
			Filename: metadata.filename, DeclaredMedia: metadata.mediaType,
			IdempotencyKey: metadata.idempotencyKey, RequestID: requestID(request),
			ContentLength: request.ContentLength, MaximumBytes: maximumBytes,
		}, request.Body)
		if err != nil {
			writeUploadError(writer, request, dependencies, "create browser upload", err)
			return
		}
		writeJSON(writer, http.StatusAccepted, status)
	})

	mux.HandleFunc("GET /api/v1/uploads/{uploadID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" {
			writeUploadInputError(writer, request)
			return
		}
		if !requireUploadService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Uploads.Get(request.Context(), session, request.PathValue("uploadID"))
		if err != nil {
			writeUploadError(writer, request, dependencies, "get browser upload", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("POST /api/v1/uploads/{uploadID}/cancel", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeUploadInputError(writer, request)
			return
		}
		if !requireUploadService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		status, err := dependencies.Uploads.Cancel(request.Context(), session,
			request.PathValue("uploadID"), requestID(request))
		if err != nil {
			writeUploadError(writer, request, dependencies, "cancel browser upload", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}

type uploadMetadata struct {
	libraryID, folderID string
	// The old pages name the destination and the folder below it instead.
	destinationID  string
	relativeChild  string
	filename       string
	mediaType      string
	idempotencyKey string
}

func parseUploadMetadata(writer http.ResponseWriter, request *http.Request) (uploadMetadata, bool) {
	query := request.URL.Query()
	if !uploadQueryIsExact(query) {
		writeUploadInputError(writer, request)
		return uploadMetadata{}, false
	}
	if encoding := strings.TrimSpace(request.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		writeUploadInputError(writer, request)
		return uploadMetadata{}, false
	}
	keys := request.Header.Values(uploadIdempotencyHeader)
	if len(keys) != 1 {
		writeUploadInputError(writer, request)
		return uploadMetadata{}, false
	}
	mediaType := strings.TrimSpace(request.Header.Get("Content-Type"))
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	metadata := uploadMetadata{
		libraryID: query.Get("library"), folderID: query.Get("folder"),
		destinationID: query.Get("destination_id"), relativeChild: query.Get("relative_child"),
		filename: query.Get("filename"), mediaType: mediaType, idempotencyKey: keys[0],
	}
	if (metadata.destinationID == "") == (metadata.libraryID == "") || metadata.filename == "" || strings.TrimSpace(metadata.idempotencyKey) == "" {
		writeUploadInputError(writer, request)
		return uploadMetadata{}, false
	}
	return metadata, true
}

func uploadQueryIsExact(query url.Values) bool {
	for key, values := range query {
		switch key {
		case "library", "folder", "destination_id", "relative_child", "filename":
		default:
			return false
		}
		if len(values) != 1 {
			return false
		}
	}
	return len(query["filename"]) == 1
}

func requireUploadService(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.Uploads == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "uploads_unavailable", "browser uploads are not configured")
		return false
	}
	return true
}

func writeUploadInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_upload_input", "the upload request is invalid")
}

func writeUploadError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, upload.ErrInvalidInput):
		writeUploadInputError(writer, request)
	case errors.Is(err, upload.ErrInvalidContent):
		writeError(writer, request, http.StatusUnprocessableEntity, "invalid_upload_content", "the file is not a supported image")
	case errors.Is(err, upload.ErrTooLarge):
		writeError(writer, request, http.StatusRequestEntityTooLarge, "upload_too_large", "the file exceeds the configured upload limit")
	case errors.Is(err, upload.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "upload_forbidden", "this upload destination is not available")
	case errors.Is(err, upload.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "upload_not_found", "the upload was not found")
	case errors.Is(err, upload.ErrConflict):
		writeError(writer, request, http.StatusConflict, "upload_conflict", "the upload conflicts with an existing request or file")
	case errors.Is(err, upload.ErrUnsupported):
		writeError(writer, request, http.StatusConflict, "upload_not_cancellable", "the upload can no longer be cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(writer, request, http.StatusGatewayTimeout, "upload_timeout", "the upload did not complete before its deadline")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", fmt.Errorf("upload operation failed: %w", err))
		writeError(writer, request, http.StatusInternalServerError, "upload_failed", "the upload could not be completed")
	}
}
