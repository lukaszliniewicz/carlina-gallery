package api

import (
	"context"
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
		err := saveTimeZone(request.Context(), dependencies, session, request.PathValue("libraryID"), body.Name, requestID(request))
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

// saveTimeZone only fails if the time zone is not saved. Nobody has to try again because
// some dates follow later.
func saveTimeZone(ctx context.Context, dependencies Dependencies, session identity.Session, libraryID, name, requestID string) error {
	err := dependencies.TimeZones.SetTimeZone(ctx, session, libraryID, name, requestID)
	if errors.Is(err, identity.ErrDatesLater) {
		dependencies.Logger.Error("change the dates of photos after their time zone", "request_id", requestID, "error", err)
		return nil
	}
	return err
}
