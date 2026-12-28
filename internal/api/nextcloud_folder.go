package api

import (
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type nextcloudFolderRequest struct {
	ConnectorAccountID *string `json:"connector_account_id"`
	Path               *string `json:"path"`
}

func registerNextcloudFolderRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("PUT /api/v1/sources/{sourceID}/nextcloud-folder", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body nextcloudFolderRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if body.ConnectorAccountID == nil || body.Path == nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input", "say which Nextcloud account and folder show the same files")
			return
		}
		binding, err := dependencies.Sources.SetNextcloudFolder(request.Context(), session,
			request.PathValue("sourceID"), *body.ConnectorAccountID, *body.Path, requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "set the Nextcloud folder of a source", err)
			return
		}
		writeJSON(writer, http.StatusOK, binding)
	})
	mux.HandleFunc("DELETE /api/v1/sources/{sourceID}/nextcloud-folder", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.Sources.ClearNextcloudFolder(request.Context(), session,
			request.PathValue("sourceID"), requestID(request)); err != nil {
			writeSourceError(writer, request, dependencies, "clear the Nextcloud folder of a source", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
}

func writeNextcloudFolderProblem(writer http.ResponseWriter, request *http.Request, err error) bool {
	problem, ok := errors.AsType[*announce.Problem](err)
	if !ok {
		return false
	}
	message := nextcloudFolderProblemText(problem.Reason)
	if message == "" {
		message = "the Nextcloud folder could not be linked"
	}
	writeError(writer, request, http.StatusConflict, problem.Reason, message)
	return true
}

func nextcloudFolderProblemText(reason string) string {
	switch reason {
	case source.NextcloudFolderNotTheSame:
		return "this folder and the folder in Nextcloud do not show the same files"
	case source.NextcloudFolderNothingToCompare:
		return "the gallery knows no file in this folder yet"
	case source.NextcloudFolderMayNotChange:
		return "the gallery may only read this folder"
	case announce.PasswordRefused:
		return "Nextcloud does not accept the password of this account or the account is not connected"
	case announce.SwitchedOff:
		return "Nextcloud is switched off"
	case announce.FolderMissing:
		return "the folder is not in this Nextcloud account"
	case announce.NotPermitted:
		return "the account may not read the folder"
	case announce.Unreachable:
		return "Nextcloud does not answer"
	}
	return ""
}
