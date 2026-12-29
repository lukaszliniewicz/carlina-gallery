package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// MapSettings reads and saves the map that an administrator chose.
type MapSettings interface {
	Map(context.Context) (mapsettings.Map, error)
	SaveMap(context.Context, settings.Actor, mapsettings.Map) error
}

func registerMapRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/maps/config", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if session, ok := requireSession(writer, request, dependencies); ok {
			writeMap(writer, request, dependencies, session)
		}
	})
	mux.HandleFunc("GET /api/v1/admin/settings/map", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if session, ok := requireAdministrator(writer, request, dependencies); ok {
			writeMap(writer, request, dependencies, session)
		}
	})
	mux.HandleFunc("PUT /api/v1/admin/settings/map", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var chosen mapsettings.Map
		if !decodeIdentityJSON(writer, request, &chosen) {
			return
		}
		chosen.StyleURL = strings.TrimSpace(chosen.StyleURL)
		err := dependencies.MapSettings.SaveMap(request.Context(), settings.Actor{
			UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request),
		}, chosen)
		switch {
		case errors.Is(err, mapsettings.ErrInvalidStyle):
			writeError(writer, request, http.StatusBadRequest, "invalid_map_style", "enter the full address of a map style, or a path on this server")
		case errors.Is(err, settings.ErrForbidden):
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
		case err != nil:
			writeMapUnavailable(writer, request, dependencies, err)
		default:
			writeJSON(writer, http.StatusOK, chosen)
		}
	})
}

func writeMap(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session) {
	chosen, err := dependencies.MapSettings.Map(request.Context())
	if err != nil {
		writeMapUnavailable(writer, request, dependencies, err)
		return
	}
	if session.Program != nil {
		chosen.StyleURL = withoutKey(chosen.StyleURL)
	}
	writeJSON(writer, http.StatusOK, chosen)
}

// withoutKey says only whose map it is. Services for maps have their keys in such an
// address, some of them in its path, and programs see none.
func withoutKey(address string) string {
	style, err := url.Parse(address)
	switch {
	case err != nil:
		return "..."
	case style.Host != "":
		return style.Scheme + "://" + style.Host + "/..."
	}
	return style.Path // on this server
}

func writeMapUnavailable(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	dependencies.Logger.Error("map settings", "request_id", requestID(request), "error", err)
	writeError(writer, request, http.StatusServiceUnavailable, "maps_unavailable", "the map settings are unavailable")
}
