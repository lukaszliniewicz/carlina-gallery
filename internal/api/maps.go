package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

type mapRenderer struct {
	ID      string `json:"id"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

type mapProfile struct {
	ID               string      `json:"id"`
	StyleURL         string      `json:"style_url"`
	Attribution      string      `json:"attribution"`
	AttributionURL   string      `json:"attribution_url,omitempty"`
	Bounds           *[4]float64 `json:"bounds,omitempty"`
	Center           [2]float64  `json:"center"`
	InitialZoom      float64     `json:"initial_zoom"`
	MinZoom          *float64    `json:"min_zoom,omitempty"`
	MaxZoom          *float64    `json:"max_zoom,omitempty"`
	Vector           bool        `json:"vector"`
	Satellite        bool        `json:"satellite"`
	Hybrid           bool        `json:"hybrid"`
	ExternalRequests bool        `json:"external_requests"`
}

type publicMapConfig struct {
	ContractVersion string        `json:"contract_version"`
	Enabled         bool          `json:"enabled"`
	Renderers       []mapRenderer `json:"renderers"`
	Profile         *mapProfile   `json:"profile,omitempty"`
}

func registerMapRoutes(mux *http.ServeMux, dependencies Dependencies) {
	registerMapFilmstripRoute(mux, dependencies)
	mux.HandleFunc("GET /api/v1/maps/config", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		if isLocalFixtureMapConfig(dependencies.Config) {
			writeJSON(writer, http.StatusOK, currentMapConfig(dependencies.Config))
			return
		}
		if dependencies.MapRuntime == nil {
			writeMapConfigUnavailable(writer, request, dependencies)
			return
		}
		public, err := dependencies.MapRuntime.CurrentPublic(request.Context())
		if err != nil {
			writeMapConfigUnavailable(writer, request, dependencies)
			return
		}
		projected, ok := mapConfigFromRuntime(public)
		if !ok {
			writeMapConfigUnavailable(writer, request, dependencies)
			return
		}
		writeJSON(writer, http.StatusOK, projected)
	})
	mux.HandleFunc("GET /api/v1/maps/style", func(writer http.ResponseWriter, request *http.Request) {
		if !isLocalFixtureMapConfig(dependencies.Config) {
			writeError(writer, request, http.StatusNotFound, "map_style_not_found", "map style is not configured")
			return
		}
		writer.Header().Set("Cache-Control", "public, max-age=3600")
		writeJSON(writer, http.StatusOK, localFixtureStyle())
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

func writeMapConfigUnavailable(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	// Keep authority/database failures out of both the public response and the
	// log record. The request ID is sufficient for correlating a generic
	// service-unavailable response with a separately protected server log.
	if dependencies.Logger != nil {
		dependencies.Logger.Error("read map runtime authority", "request_id", requestID(request), "error_class", "authority_unavailable")
	}
	writeError(writer, request, http.StatusServiceUnavailable, "maps_unavailable", "map configuration is unavailable")
}

func isLocalFixtureMapConfig(cfg config.Config) bool {
	return normalizedMapProfile(cfg.MapProfile) == "local-fixture" &&
		(cfg.Environment == "development" || cfg.Environment == "test")
}

func mapConfigFromRuntime(public mapruntime.PublicConfig) (publicMapConfig, bool) {
	result := baseMapConfig()
	switch public.Profile {
	case mapruntime.ProfileDisabled:
		if public.Enabled || public.OpenVector != nil {
			return publicMapConfig{}, false
		}
		return result, true
	case mapruntime.ProfileOpenVector:
		if !public.Enabled || public.OpenVector == nil || public.OpenVector.Validate() != nil {
			return publicMapConfig{}, false
		}
		openVector := public.OpenVector
		result.Enabled = true
		result.Profile = &mapProfile{
			ID:               mapruntime.ProfileOpenVector,
			StyleURL:         openVector.StylePath,
			Attribution:      openVector.Attribution,
			AttributionURL:   openVector.AttributionURL,
			Bounds:           openVector.Bounds,
			Center:           openVector.Center,
			InitialZoom:      openVector.InitialZoom,
			MinZoom:          openVector.MinZoom,
			MaxZoom:          openVector.MaxZoom,
			Vector:           true,
			Satellite:        false,
			Hybrid:           false,
			ExternalRequests: false,
		}
		return result, true
	default:
		return publicMapConfig{}, false
	}
}

func baseMapConfig() publicMapConfig {
	return publicMapConfig{
		ContractVersion: places.ContractVersion,
		Enabled:         false,
		Renderers: []mapRenderer{{
			ID: "open", Engine: "maplibre-gl-js", Version: places.MapLibreVersion,
		}},
	}
}

func currentMapConfig(cfg config.Config) publicMapConfig {
	result := baseMapConfig()
	if isLocalFixtureMapConfig(cfg) {
		bounds := [4]float64{-180, -places.MaxMercatorLatitude, 180, places.MaxMercatorLatitude}
		result.Enabled = true
		result.Profile = &mapProfile{
			ID:               "local-fixture",
			StyleURL:         "/api/v1/maps/style",
			Attribution:      "Carlina deterministic map fixture",
			Bounds:           &bounds,
			Center:           [2]float64{19.5, 50.1},
			InitialZoom:      4,
			Vector:           true,
			Satellite:        false,
			Hybrid:           false,
			ExternalRequests: false,
		}
	}
	return result
}

func normalizedMapProfile(profile string) string {
	if strings.TrimSpace(profile) == "" {
		return "disabled"
	}
	return strings.TrimSpace(profile)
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

func localFixtureStyle() map[string]any {
	return map[string]any{
		"version": 8,
		"name":    "Carlina local vector fixture",
		"sources": map[string]any{
			"land": map[string]any{
				"type": "geojson",
				"data": map[string]any{
					"type": "FeatureCollection",
					"features": []any{
						map[string]any{
							"type":       "Feature",
							"properties": map[string]any{"name": "fixture land"},
							"geometry": map[string]any{
								"type": "Polygon",
								"coordinates": []any{[]any{
									[]float64{-11, 35}, []float64{31, 35}, []float64{31, 61},
									[]float64{-11, 61}, []float64{-11, 35},
								}},
							},
						},
					},
				},
			},
		},
		"layers": []any{
			map[string]any{"id": "background", "type": "background", "paint": map[string]any{"background-color": "#dbe3df"}},
			map[string]any{"id": "land", "type": "fill", "source": "land", "paint": map[string]any{"fill-color": "#f5f0e8", "fill-outline-color": "#938a8e"}},
		},
	}
}
