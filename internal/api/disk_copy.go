package api

import (
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type diskCopyRequest struct {
	RootID   string `json:"root_id"`
	Path     string `json:"path"`
	OnlyLook bool   `json:"only_look"`
}

func registerDiskCopyRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("PUT /api/v1/sources/{sourceID}/disk-copy", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body diskCopyRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if strings.TrimSpace(body.RootID) == "" || body.Path == "" {
			writeError(writer, request, http.StatusBadRequest, "invalid_source_input",
				"say which folder on this server holds the same files")
			return
		}
		look, binding, err := dependencies.Sources.SetDiskCopy(request.Context(), session,
			request.PathValue("sourceID"), source.DiskCopyInput{RootID: body.RootID, Path: body.Path, OnlyLook: body.OnlyLook},
			requestID(request))
		if err != nil {
			if !writeChangeOverError(writer, request, err) {
				writeSourceError(writer, request, dependencies, "set the disk copy of a source", err)
			}
			return
		}
		if body.OnlyLook {
			writeJSON(writer, http.StatusOK, look)
			return
		}
		writeJSON(writer, http.StatusOK, binding)
	})
	mux.HandleFunc("DELETE /api/v1/sources/{sourceID}/disk-copy", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		binding, err := dependencies.Sources.ClearDiskCopy(request.Context(), session,
			request.PathValue("sourceID"), requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "clear the disk copy of a source", err)
			return
		}
		writeJSON(writer, http.StatusOK, binding)
	})
}
