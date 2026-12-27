package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// MapSettings reads and saves the map that an administrator chose.
type MapSettings interface {
	Map(context.Context) (mapsettings.Map, error)
	SaveMap(context.Context, settings.Actor, mapsettings.Map) error
}

func registerMapRoutes(mux *http.ServeMux, dependencies Dependencies) {
	registerMapFilmstripRoute(mux, dependencies)
	mux.HandleFunc("GET /api/v1/maps/config", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireSession(writer, request, dependencies); !ok {
			return
		}
		writeMap(writer, request, dependencies)
	})
	mux.HandleFunc("GET /api/v1/admin/settings/map", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		writeMap(writer, request, dependencies)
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
	mux.HandleFunc("GET /api/v1/maps/viewport", func(writer http.ResponseWriter, request *http.Request) {
		query, err := parseViewportQuery(request)
		if err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_map_query", err.Error())
			return
		}
		filterToken := strings.TrimSpace(request.Header.Get("X-Carlina-Map-Filter"))
		if filterToken == "" || len(filterToken) > 2048 || dependencies.MapAccess == nil {
			writeError(writer, request, http.StatusUnauthorized, "authentication_required", "an authenticated map filter is required")
			return
		}
		scope, err := dependencies.MapAccess.ResolveMapAccess(request.Context(), filterToken)
		if err != nil {
			switch {
			case errors.Is(err, places.ErrUnauthenticated):
				writeError(writer, request, http.StatusUnauthorized, "authentication_required", "an authenticated map filter is required")
			case errors.Is(err, places.ErrForbidden):
				writeError(writer, request, http.StatusForbidden, "map_access_forbidden", "the map filter cannot access this scope")
			default:
				dependencies.Logger.Error("resolve map access", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusInternalServerError, "map_access_failed", "map access could not be resolved")
			}
			return
		}
		if dependencies.Places == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "maps_unavailable", "the spatial query service is unavailable")
			return
		}
		viewport, err := dependencies.Places.Viewport(request.Context(), scope, query)
		if err != nil {
			dependencies.Logger.Error("query map viewport", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "map_query_failed", "the map viewport could not be loaded")
			return
		}
		writer.Header().Set("Cache-Control", "private, no-store")
		writeJSON(writer, http.StatusOK, viewport)
	})
}

func writeMap(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	chosen, err := dependencies.MapSettings.Map(request.Context())
	if err != nil {
		writeMapUnavailable(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, chosen)
}

func writeMapUnavailable(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	dependencies.Logger.Error("map settings", "request_id", requestID(request), "error", err)
	writeError(writer, request, http.StatusServiceUnavailable, "maps_unavailable", "the map settings are unavailable")
}

func parseViewportQuery(request *http.Request) (places.ViewportQuery, error) {
	parts := strings.Split(request.URL.Query().Get("bbox"), ",")
	if len(parts) != 4 {
		return places.ViewportQuery{}, fmt.Errorf("bbox must contain west,south,east,north")
	}
	coordinates := make([]float64, 4)
	for index, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return places.ViewportQuery{}, fmt.Errorf("bbox must contain numeric coordinates")
		}
		coordinates[index] = value
	}
	zoom, err := strconv.Atoi(strings.TrimSpace(request.URL.Query().Get("zoom")))
	if err != nil {
		return places.ViewportQuery{}, fmt.Errorf("zoom must be an integer")
	}
	return places.ViewportQuery{
		Bounds: places.Bounds{
			West: coordinates[0], South: coordinates[1], East: coordinates[2], North: coordinates[3],
		},
		Zoom: zoom,
	}, nil
}
