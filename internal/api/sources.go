package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// Source-selection requests have a separate wire budget. Domain rule and
// pattern limits still apply independently after strict JSON decoding.
const maximumSourceSelectionBodyBytes = 512 * 1024

type browseNextcloudDirectoryRequest struct {
	Path   *string `json:"path,omitempty"`
	Cursor *string `json:"cursor,omitempty"`
}

func registerSourceRoutes(mux *routes, dependencies Dependencies) {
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
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		var result any
		var err error
		kind := strings.TrimSpace(body.Kind)
		if kind == "local_readonly" {
			result, err = dependencies.Sources.CreateLocalBinding(request.Context(), session,
				source.CreateLocalBindingInput{LibraryID: body.LibraryID, RootID: body.RootID, RootPath: body.RootPath, Selection: body.Selection}, requestID(request))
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

	mux.HandleFunc("PATCH /api/v1/sources/{sourceID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			MayChange *bool `json:"may_change"`
		}
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if body.MayChange == nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "say with may_change whether the gallery may change the folder")
			return
		}
		binding, err := dependencies.Sources.SetMayChange(request.Context(), session, request.PathValue("sourceID"), *body.MayChange, requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "set whether a folder may change", err)
			return
		}
		writeJSON(writer, http.StatusOK, binding)
	})

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/change-over", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			RootID string `json:"root_id"`
			Path   string `json:"path"`
		}
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if strings.TrimSpace(body.RootID) == "" || body.Path == "" {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "say which folder on this server holds the same files")
			return
		}
		// Many files take a minute, and this goes on if nobody waits for the answer any more.
		_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(maximumChangeTime + time.Minute))
		ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
		defer cancel()
		_, binding, err := dependencies.Sources.ChangeOver(ctx, session,
			request.PathValue("sourceID"), source.ChangeOverInput{RootID: body.RootID, Path: body.Path},
			requestID(request))
		if err != nil {
			if !writeChangeOverError(writer, request, err) {
				writeSourceError(writer, request, dependencies, "change a source over", err)
			}
			return
		}
		writeJSON(writer, http.StatusOK, binding)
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
		// Whoever has looked at the rules before says which ones these were.
		var body struct {
			ExpectedGeneration *int64 `json:"expected_generation"`
		}
		if request.ContentLength != 0 && !decodeIdentityJSON(writer, request, &body) {
			return
		}
		result, err := dependencies.Sources.ActivateSelectionPolicy(request.Context(), session,
			request.PathValue("sourceID"), request.PathValue("policyID"), requestID(request), body.ExpectedGeneration)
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

	mux.HandleFunc("POST /api/v1/sources/{sourceID}/scan", sourceRequestHandler(dependencies, "ask for a source scan",
		func(ctx context.Context, session identity.Session, sourceID string) error {
			return dependencies.Sources.LookNow(ctx, session, sourceID)
		}))
	mux.HandleFunc("POST /api/v1/sources/{sourceID}/retry", sourceRequestHandler(dependencies, "retry failed photos",
		func(ctx context.Context, session identity.Session, sourceID string) error {
			return dependencies.Sources.RetryFailed(ctx, session, sourceID)
		}))
	mux.HandleFunc("GET /api/v1/sources/{sourceID}/failed", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		failed, err := dependencies.Sources.ListFailed(request.Context(), session, request.PathValue("sourceID"))
		if err != nil {
			writeSourceError(writer, request, dependencies, "list failed photos", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"failed": failed})
	})

}

// sourceRequestHandler asks for something that a worker does. The list of the
// sources says how it goes on.
func sourceRequestHandler(dependencies Dependencies, what string,
	ask func(context.Context, identity.Session, string) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := ask(request.Context(), session, request.PathValue("sourceID")); err != nil {
			writeSourceError(writer, request, dependencies, what, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}

func safeSourceOriginalMediaType(filename, value string) string {
	descriptor, err := imageformat.Resolve(filename, value)
	if err != nil {
		return "application/octet-stream"
	}
	return descriptor.ResponseMIME
}

func requireSourceService(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.Sources == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "sources_unavailable", "external source management is not configured")
		return false
	}
	return true
}

func writeChangeOverError(writer http.ResponseWriter, request *http.Request, err error) bool {
	var unusable *source.UnusableNamesError
	switch {
	case errors.As(err, &unusable):
		writeJSON(writer, http.StatusConflict, map[string]any{
			"files": unusable.Files,
			"error": map[string]any{
				"code": "unusable_names", "message": "some files have names that cannot be used on this server",
				"request_id": requestID(request),
			},
		})
	case errors.Is(err, source.ErrStillBusy):
		writeError(writer, request, http.StatusConflict, "still_busy", "something in the source is still under way")
	case errors.Is(err, source.ErrTrashNotEmpty):
		writeError(writer, request, http.StatusConflict, "trash_not_empty", "the trash of the source still holds files that can be restored")
	case errors.Is(err, source.ErrNotTheSame):
		writeError(writer, request, http.StatusConflict, "not_the_same", "the folder on this server does not hold the same files")
	case errors.Is(err, source.ErrNothingToCompare):
		writeError(writer, request, http.StatusConflict, "nothing_to_compare", "the source knows no file to compare")
	default:
		return false
	}
	return true
}

// folderProblems say why the gallery cannot change a folder.
var folderProblems = map[string]string{
	sourcemutation.FolderAway:         "the folder is not there at the moment, maybe because its drive is not connected",
	sourcemutation.FolderReadOnly:     "the gallery can only read this folder, because it is mounted that way",
	sourcemutation.FolderNotPermitted: "the user that the gallery runs as may not change files in this folder",
	sourcemutation.DiskFull:           "the disk is full",
	sourcemutation.DriveUnsuitable:    "this drive cannot move a file without the risk of replacing another one",
	sourcemutation.FileChanged:        "something in the folder has just changed",
	sourcemutation.Refused:            "Nextcloud does not allow this",
	sourcemutation.Locked:             "Nextcloud has locked something in the folder, because somebody else is working with it",
	sourcemutation.NoRoom:             "there is no space left in this Nextcloud account",
	sourcemutation.NoTrash:            "Nextcloud would not keep this folder so that it can come back",
	sourcemutation.PasswordRefused:    "Nextcloud wants this account to be connected again",
	sourcemutation.Unreachable:        "Nextcloud does not answer at the moment",
	sourcemutation.NoAnswer:           "Nextcloud has not said whether it has done this; the gallery looks again in about a quarter of an hour",
}

// writeFolderProblem answers for a folder that cannot be changed, and reports false for
// every other error.
func writeFolderProblem(writer http.ResponseWriter, request *http.Request, err error) bool {
	var problem *source.CannotChange
	if !errors.As(err, &problem) {
		return false
	}
	writeError(writer, request, http.StatusConflict, "folder_"+problem.Reason, folderProblems[problem.Reason])
	return true
}

func writeSourceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	operation string, err error) {
	switch {
	case writeFolderProblem(writer, request, err):
	case writeNextcloudFolderProblem(writer, request, err):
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
	case errors.Is(err, source.ErrConflict):
		writeError(writer, request, http.StatusConflict, "source_conflict", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		dependencies.Logger.Warn(operation, "request_id", requestID(request), "error", observability.Cause(err))
		writeError(writer, request, http.StatusGatewayTimeout, "source_timeout", "the source did not respond before the request deadline")
	case errors.Is(err, source.ErrRemote):
		dependencies.Logger.Warn(operation, "request_id", requestID(request), "error", observability.Cause(err))
		writeError(writer, request, http.StatusBadGateway, "source_remote_failed", "the upstream source could not complete the request")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", observability.Cause(err))
		writeError(writer, request, http.StatusInternalServerError, "source_operation_failed", "the source operation could not be completed")
	}
}
