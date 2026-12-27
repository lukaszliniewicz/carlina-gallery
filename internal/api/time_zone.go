package api

import (
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func registerTimeZoneRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/time-zone", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		zone, err := dependencies.TimeZones.TimeZone(request.Context(), session, request.PathValue("libraryID"))
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "read the time zone of a library", err)
			return
		}
		writeJSON(writer, http.StatusOK, zone)
	})
	mux.HandleFunc("PUT /api/v1/libraries/{libraryID}/time-zone", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			Name string `json:"time_zone"`
		}
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		err := dependencies.TimeZones.SetTimeZone(request.Context(), session, request.PathValue("libraryID"), body.Name, requestID(request))
		if errors.Is(err, identity.ErrInvalidInput) {
			writeError(writer, request, http.StatusBadRequest, "unknown_time_zone", "there is no such time zone")
			return
		}
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "change the time zone of a library", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
}
