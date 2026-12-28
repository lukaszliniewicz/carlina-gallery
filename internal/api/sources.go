package api

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// Source-selection requests have a separate wire budget. Domain rule and
// pattern limits still apply independently after strict JSON decoding.
const maximumSourceSelectionBodyBytes = 512 * 1024

type browseNextcloudDirectoryRequest struct {
	Path   *string `json:"path,omitempty"`
	Cursor *string `json:"cursor,omitempty"`
}

func registerSourceRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/source-intake-activity", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "source intake activity must be bodyless and does not accept query parameters")
			return
		}
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		activity, err := dependencies.Sources.GetIntakeActivity(request.Context(), session)
		if err != nil {
			writeSourceError(writer, request, dependencies, "get source intake activity", err)
			return
		}
		writeJSON(writer, http.StatusOK, activity)
	})

	mux.HandleFunc("POST /api/v1/connectors/nextcloud/{connectorID}/directories", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body browseNextcloudDirectoryRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if (body.Path == nil) == (body.Cursor == nil) {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "provide exactly one of path or cursor")
			return
		}
		connectorID := request.PathValue("connectorID")
		var result source.BrowseNextcloudDirectoryResult
		var err error
		if body.Path != nil {
			result, err = dependencies.Sources.BrowseNextcloudDirectory(request.Context(), session,
				connectorID, *body.Path)
		} else {
			result, err = dependencies.Sources.ContinueNextcloudDirectory(request.Context(), session,
				connectorID, *body.Cursor)
		}
		if err != nil {
			writeSourceError(writer, request, dependencies, "browse Nextcloud source directory", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})

	mux.HandleFunc("POST /api/v1/sources/local-roots/{rootID}/directories", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body browseNextcloudDirectoryRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if (body.Path == nil) == (body.Cursor == nil) {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "provide exactly one of path or cursor")
			return
		}
		rootID := request.PathValue("rootID")
		var result source.BrowseLocalDirectoryResult
		var err error
		if body.Path != nil {
			result, err = dependencies.Sources.BrowseLocalRootDirectory(request.Context(), session, rootID, *body.Path)
		} else {
			result, err = dependencies.Sources.ContinueLocalRootDirectory(request.Context(), session, rootID, *body.Cursor)
		}
		if err != nil {
			writeSourceError(writer, request, dependencies, "browse configured local source directory", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})

	mux.HandleFunc("GET /api/v1/sources", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		bindings, err := dependencies.Sources.ListBindings(request.Context(), session)
		if err != nil {
			writeSourceError(writer, request, dependencies, "list source bindings", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"sources": bindings})
	})

	mux.HandleFunc("POST /api/v1/sources", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body source.CreateGrantInput
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		var result any
		var err error
		kind := strings.TrimSpace(body.Kind)
		if kind == "local_readonly" {
			result, err = dependencies.Sources.CreateLocalBinding(request.Context(), session,
				source.CreateLocalBindingInput{LibraryID: body.LibraryID, RootID: body.RootID, RootPath: body.RootPath}, requestID(request))
		} else if kind != "" && kind != "nextcloud_dav" {
			err = source.ErrInvalidInput
		} else {
			result, err = dependencies.Sources.CreateGrant(request.Context(), session, body, requestID(request))
		}
		if err != nil {
			writeSourceError(writer, request, dependencies, "create source binding", err)
			return
		}
		status := http.StatusOK
		created := false
		switch value := result.(type) {
		case source.CreateGrantResult:
			created = value.Created
		case source.CreateBindingResult:
			created = value.Created
		}
		if created {
			status = http.StatusCreated
		}
		writeJSON(writer, status, result)
	})

	mux.HandleFunc("DELETE /api/v1/sources/{sourceID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.Sources.RevokeBinding(request.Context(), session, request.PathValue("sourceID"),
			requestID(request)); err != nil {
			writeSourceError(writer, request, dependencies, "revoke source binding", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/v1/sources/local-roots", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		roots, err := dependencies.Sources.ListConfiguredLocalRoots(request.Context(), session)
		if err != nil {
			writeSourceError(writer, request, dependencies, "list configured local source roots", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"roots": roots})
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/selection", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		state, err := dependencies.Sources.GetSelection(request.Context(), session, request.PathValue("sourceID"))
		if err != nil {
			writeSourceError(writer, request, dependencies, "get source selection", err)
			return
		}
		writeJSON(writer, http.StatusOK, state)
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/selection", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body source.CreateSelectionPolicyInput
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		result, err := dependencies.Sources.CreateSelectionPolicy(request.Context(), session,
			request.PathValue("sourceID"), body, requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "create source selection policy", err)
			return
		}
		status := http.StatusOK
		if result.Created {
			status = http.StatusCreated
		}
		writeJSON(writer, status, result)
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/selection/preview", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body source.PreviewSelectionInput
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		preview, err := dependencies.Sources.PreviewSelection(request.Context(), session,
			request.PathValue("sourceID"), body)
		if err != nil {
			writeSourceError(writer, request, dependencies, "preview source selection", err)
			return
		}
		writeJSON(writer, http.StatusOK, preview)
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/selection/{policyID}/activate", func(writer http.ResponseWriter,
		request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		result, err := dependencies.Sources.ActivateSelectionPolicy(request.Context(), session,
			request.PathValue("sourceID"), request.PathValue("policyID"), requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "activate source selection policy", err)
			return
		}
		status := http.StatusOK
		if result.Activation != nil && !result.Activated {
			status = http.StatusAccepted
		}
		writeJSON(writer, status, result)
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/scan", sourceScanHandler(dependencies, nextcloud.DAVListingTimeout+time.Minute))

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/preparations", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body source.StartPreparationInput
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		result, err := dependencies.Sources.StartPreparation(request.Context(), session, request.PathValue("sourceID"), body,
			requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "start source preparation", err)
			return
		}
		status := http.StatusOK
		if result.Created {
			status = http.StatusAccepted
		}
		writeJSON(writer, status, result)
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/preparations/latest", func(writer http.ResponseWriter,
		request *http.Request,
	) {
		noStore(writer)
		if request.URL.RawQuery != "" {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "latest source preparation status does not accept query parameters")
			return
		}
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Sources.GetLatestPreparation(request.Context(), session,
			request.PathValue("sourceID"))
		if err != nil {
			writeSourceError(writer, request, dependencies, "get latest source preparation", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/preparations/{preparationID}", func(writer http.ResponseWriter,
		request *http.Request,
	) {
		noStore(writer)
		if request.URL.RawQuery != "" {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "source preparation status does not accept query parameters")
			return
		}
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Sources.GetPreparation(request.Context(), session, request.PathValue("sourceID"),
			request.PathValue("preparationID"))
		if err != nil {
			writeSourceError(writer, request, dependencies, "get source preparation", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/preparations/{preparationID}/stages", func(writer http.ResponseWriter,
		request *http.Request,
	) {
		noStore(writer)
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "source preparation stages must be bodyless and do not accept query parameters")
			return
		}
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		stages, err := dependencies.Sources.GetPreparationStages(request.Context(), session, request.PathValue("sourceID"),
			request.PathValue("preparationID"))
		if err != nil {
			writeSourceError(writer, request, dependencies, "get source preparation stages", err)
			return
		}
		writeJSON(writer, http.StatusOK, stages)
	})

	for _, action := range []string{"cancel", "retry"} {
		action := action
		mux.HandleFunc("POST /api/v1/sources/{sourceID}/preparations/{preparationID}/"+action,
			func(writer http.ResponseWriter, request *http.Request) {
				noStore(writer)
				if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
					writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "the source preparation action must be bodyless")
					return
				}
				if !requireSourceService(writer, request, dependencies) {
					return
				}
				session, ok := requireSession(writer, request, dependencies)
				if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
					return
				}
				var status source.Preparation
				var err error
				if action == "cancel" {
					status, err = dependencies.Sources.CancelPreparation(request.Context(), session, request.PathValue("sourceID"),
						request.PathValue("preparationID"), requestID(request))
				} else {
					status, err = dependencies.Sources.RetryPreparation(request.Context(), session, request.PathValue("sourceID"),
						request.PathValue("preparationID"), requestID(request))
				}
				if err != nil {
					writeSourceError(writer, request, dependencies, action+" source preparation", err)
					return
				}
				writeJSON(writer, http.StatusOK, status)
			})
	}

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/objects", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		limit := 100
		if raw := strings.TrimSpace(request.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 || parsed > 500 {
				writeError(writer, request, http.StatusBadRequest, "invalid_source_limit", "limit must be between 1 and 500")
				return
			}
			limit = parsed
		}
		objects, err := dependencies.Sources.ListObjects(request.Context(), session,
			request.PathValue("sourceID"), limit)
		if err != nil {
			writeSourceError(writer, request, dependencies, "list source objects", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"objects": objects})
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/objects/{objectID}/materializations", func(writer http.ResponseWriter,
		request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		limit := 20
		if raw := strings.TrimSpace(request.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 || parsed > 100 {
				writeError(writer, request, http.StatusBadRequest, "invalid_materialization_limit",
					"limit must be between 1 and 100")
				return
			}
			limit = parsed
		}
		materializations, err := dependencies.Sources.ListMaterializations(request.Context(), session,
			request.PathValue("sourceID"), request.PathValue("objectID"), limit)
		if err != nil {
			writeSourceError(writer, request, dependencies, "list source materializations", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"materializations": materializations})
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/objects/{objectID}/materializations", func(writer http.ResponseWriter,
		request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		result, err := dependencies.Sources.RequestMaterialization(request.Context(), session,
			request.PathValue("sourceID"), request.PathValue("objectID"), requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "request source materialization", err)
			return
		}
		status := http.StatusOK
		if result.Created || result.Requeued {
			status = http.StatusAccepted
		}
		writeJSON(writer, status, result)
	})

	mux.HandleFunc("GET /api/v1/sources/{sourceID}/objects/{objectID}/original", func(writer http.ResponseWriter,
		request *http.Request) {
		serveSourceOriginal(writer, request, dependencies)
	})
	mux.HandleFunc("HEAD /api/v1/sources/{sourceID}/objects/{objectID}/original", func(writer http.ResponseWriter,
		request *http.Request) {
		serveSourceOriginal(writer, request, dependencies)
	})
}

func serveSourceOriginal(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	noStore(writer)
	writer.Header().Set("Accept-Ranges", "bytes")
	writer.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if !requireSourceService(writer, request, dependencies) {
		return
	}
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
		return
	}
	original, err := dependencies.Sources.OpenOriginal(request.Context(), session,
		request.PathValue("sourceID"), request.PathValue("objectID"), source.OriginalRequest{
			Method: request.Method, Range: request.Header.Get("Range"), IfRange: request.Header.Get("If-Range"),
		})
	if err != nil {
		writeSourceOriginalError(writer, request, dependencies, err)
		return
	}
	invalidResponse := original.Body == nil || original.ContentLength < 0 || original.TotalLength < 1 ||
		original.ContentLength > original.TotalLength ||
		(original.StatusCode != http.StatusOK && original.StatusCode != http.StatusPartialContent) ||
		(original.StatusCode == http.StatusOK && (original.ContentRange != "" || original.ContentLength != original.TotalLength)) ||
		(original.StatusCode == http.StatusPartialContent && original.ContentRange == "")
	if invalidResponse {
		if original.Body != nil {
			_ = original.Body.Close()
		}
		dependencies.Logger.Error("invalid source original response", "request_id", requestID(request),
			"object_id", original.ObjectID)
		writeError(writer, request, http.StatusBadGateway, "source_original_invalid", "the upstream source returned an invalid original response")
		return
	}
	defer func() {
		if err := original.Body.Close(); err != nil {
			dependencies.Logger.Warn("close source original", "request_id", requestID(request),
				"object_id", original.ObjectID, "error", err)
		}
	}()
	mediaType := safeSourceOriginalMediaType(original.Name, original.MediaType)
	writer.Header().Set("Content-Type", mediaType)
	writer.Header().Set("Content-Length", strconv.FormatInt(original.ContentLength, 10))
	writer.Header().Set("ETag", original.ETag)
	if original.ModifiedAt != nil {
		writer.Header().Set("Last-Modified", original.ModifiedAt.UTC().Format(http.TimeFormat))
	}
	if original.ContentRange != "" {
		writer.Header().Set("Content-Range", original.ContentRange)
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": original.Name})
	if disposition == "" {
		disposition = "attachment"
	}
	writer.Header().Set("Content-Disposition", disposition)
	writer.WriteHeader(original.StatusCode)
	if request.Method == http.MethodHead {
		return
	}
	written, copyErr := sendBody(writer, original.Body, original.ContentLength)
	if copyErr != nil {
		dependencies.Logger.Warn("stream source original", "request_id", requestID(request),
			"object_id", original.ObjectID, "expected_bytes", original.ContentLength,
			"written_bytes", written, "error", copyErr)
	}
}

func sourceScanHandler(dependencies Dependencies, workDuration time.Duration) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		ctx, cancel := context.WithTimeout(request.Context(), workDuration)
		defer cancel()
		request = request.WithContext(ctx)
		noStore(writer)
		// Keep the socket writable through bounded service cleanup and the final
		// response. Socket deadlines use wall time, not the injectable fixture clock.
		if err := http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(workDuration + 20*time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			writeError(writer, request, http.StatusInternalServerError, "source_operation_failed", "the source operation could not be completed")
			return
		}
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		scan, err := dependencies.Sources.ReconcileBatch(request.Context(), session, request.PathValue("sourceID"),
			requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "reconcile source", err)
			return
		}
		writeJSON(writer, http.StatusOK, scan)
	}
}

func safeSourceOriginalMediaType(filename, value string) string {
	descriptor, err := imageformat.Resolve(filename, value)
	if err != nil {
		return "application/octet-stream"
	}
	return descriptor.ResponseMIME
}

func writeSourceOriginalError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	var rangeError source.RangeError
	switch {
	case errors.As(err, &rangeError):
		if rangeError.Size >= 0 {
			writer.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(rangeError.Size, 10))
		}
		writeError(writer, request, http.StatusRequestedRangeNotSatisfiable,
			"source_range_unsatisfiable", "the requested byte range is not available")
	case errors.Is(err, source.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "the source original request is invalid")
	case errors.Is(err, source.ErrTooLarge):
		writeError(writer, request, http.StatusRequestEntityTooLarge, "source_original_too_large",
			"the original exceeds the configured delivery limit")
	case errors.Is(err, source.ErrChanged), errors.Is(err, source.ErrConflict):
		writeError(writer, request, http.StatusConflict, "source_original_changed",
			"the source changed after discovery; run discovery again")
	case errors.Is(err, source.ErrForbidden), errors.Is(err, source.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "source_original_not_found", "the source original is not available")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(writer, request, http.StatusGatewayTimeout, "source_original_timeout",
			"the source original did not respond before the delivery deadline")
	case errors.Is(err, source.ErrRemote):
		dependencies.Logger.Warn("read source original", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusBadGateway, "source_original_remote_failed",
			"the upstream source could not deliver the original")
	default:
		dependencies.Logger.Error("read source original", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "source_original_failed",
			"the source original could not be delivered")
	}
}

func requireSourceService(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.Sources == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "sources_unavailable", "external source management is not configured")
		return false
	}
	return true
}

func writeSourceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	operation string, err error) {
	switch {
	case errors.Is(err, source.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_source_input", err.Error())
	case errors.Is(err, source.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "source_forbidden", "this source is not available to the current user and library")
	case errors.Is(err, source.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "source_not_found", "the source was not found")
	case errors.Is(err, source.ErrDirectoryBrowseCursor):
		writeError(writer, request, http.StatusGone, "source_directory_cursor_stale", "the folder page expired or is no longer available; refresh the folder")
	case errors.Is(err, source.ErrDirectoryBrowseTooLarge):
		writeError(writer, request, http.StatusRequestEntityTooLarge, "source_directory_page_too_large", "this folder has too many entries to page safely; type the folder path instead")
	case errors.Is(err, source.ErrBusy):
		writer.Header().Set("Retry-After", "2")
		writeError(writer, request, http.StatusConflict, "source_scan_busy", "another request is processing this source scan")
	case errors.Is(err, source.ErrConflict):
		writeError(writer, request, http.StatusConflict, "source_conflict", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeError(writer, request, http.StatusGatewayTimeout, "source_timeout", "the source did not respond before the request deadline")
	case errors.Is(err, source.ErrRemote):
		dependencies.Logger.Warn(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusBadGateway, "source_remote_failed", "the upstream source could not complete the request")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "source_operation_failed", "the source operation could not be completed")
	}
}
