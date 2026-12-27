package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

const maximumPlacesFilmstripBodyBytes = 8 * 1024

type placesFilmstripResponse struct {
	ContractVersion string                `json:"contract_version"`
	Kind            string                `json:"kind"`
	FeatureID       string                `json:"feature_id,omitempty"`
	ReleasedCount   int64                 `json:"released_count"`
	Truncated       bool                  `json:"truncated"`
	Items           []placesFilmstripItem `json:"items"`
}

type placesFilmstripItem struct {
	FeatureID string               `json:"feature_id"`
	Item      catalog.TimelineItem `json:"item"`
}

func registerMapFilmstripRoute(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/maps/filmstrip", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		writer.Header().Set("Cache-Control", "private, no-store")
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writePlacesFilmstripInputError(writer, request)
			return
		}
		if dependencies.PlacesFilmstrip == nil || dependencies.PlacesFilmstripPool == nil || dependencies.PlacesFilmstripCatalog == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "places_filmstrip_unavailable", "the map filmstrip is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		resolver, ok := dependencies.MapAccess.(places.ResultMapAccessResolverInTransaction)
		if !ok {
			writeError(writer, request, http.StatusServiceUnavailable, "places_filmstrip_unavailable", "the map filmstrip is not configured")
			return
		}
		mapToken, ok := onePlacesResultMapFilter(request)
		if !ok {
			writePlacesFilmstripInputError(writer, request)
			return
		}
		input, ok := decodePlacesFilmstripInput(writer, request)
		if !ok {
			return
		}
		tx, err := dependencies.PlacesFilmstripPool.BeginTx(request.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			dependencies.Logger.Error("begin map filmstrip", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_filmstrip_failed", "the map filmstrip could not be loaded")
			return
		}
		defer tx.Rollback(request.Context()) //nolint:errcheck
		scope, err := resolver.ResolveResultMapAccessInTransaction(request.Context(), tx, mapToken, session.User.ID, session.ID)
		if err != nil {
			if errors.Is(err, places.ErrUnauthenticated) || errors.Is(err, places.ErrForbidden) {
				writeError(writer, request, http.StatusUnauthorized, "authentication_required", "an authenticated map filter is required")
				return
			}
			dependencies.Logger.Error("resolve map filmstrip access", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_filmstrip_failed", "the map filmstrip could not be loaded")
			return
		}
		frontier, err := dependencies.PlacesFilmstrip.FilmstripInTransaction(request.Context(), tx, scope, input)
		if err != nil {
			if errors.Is(err, places.ErrFilmstripUnavailable) || errors.Is(err, places.ErrUnauthenticated) || errors.Is(err, places.ErrForbidden) {
				writePlacesFilmstripUnavailable(writer, request)
				return
			}
			dependencies.Logger.Error("resolve map filmstrip", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_filmstrip_failed", "the map filmstrip could not be loaded")
			return
		}
		items, err := dependencies.PlacesFilmstripCatalog.FilmstripItemsInTransaction(request.Context(), tx, session.User.ID, frontier.Members)
		if err != nil {
			if errors.Is(err, catalog.ErrAccessDenied) || errors.Is(err, catalog.ErrNotFound) {
				writePlacesFilmstripUnavailable(writer, request)
				return
			}
			dependencies.Logger.Error("hydrate map filmstrip", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_filmstrip_failed", "the map filmstrip could not be loaded")
			return
		}
		if len(items) != len(frontier.Members) || len(items) > 64 {
			writePlacesFilmstripUnavailable(writer, request)
			return
		}
		if err := tx.Commit(request.Context()); err != nil {
			dependencies.Logger.Error("commit map filmstrip", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_filmstrip_failed", "the map filmstrip could not be loaded")
			return
		}
		response := placesFilmstripResponse{
			ContractVersion: places.FilmstripContractVersion, Kind: frontier.Kind, FeatureID: frontier.FeatureID,
			ReleasedCount: frontier.ReleasedCount, Truncated: frontier.Truncated,
			Items: make([]placesFilmstripItem, len(items)),
		}
		for index, item := range items {
			response.Items[index] = placesFilmstripItem{FeatureID: frontier.Members[index].FeatureID, Item: item}
		}
		writeJSON(writer, http.StatusOK, response)
	})
}

func decodePlacesFilmstripInput(writer http.ResponseWriter, request *http.Request) (places.FilmstripInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return places.FilmstripInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumPlacesFilmstripBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid {
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	kind, valid := decodeExactJSONString(fields["kind"])
	if !valid {
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	bounds, valid := decodePlacesFilmstripBounds(fields["bbox"])
	if !valid {
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	zoom, valid := decodePlacesFilmstripInteger(fields["zoom"])
	if !valid {
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	input := places.FilmstripInput{Kind: kind, Bounds: bounds, Zoom: zoom}
	switch kind {
	case "points":
		if len(fields) != 4 {
			writePlacesFilmstripInputError(writer, request)
			return places.FilmstripInput{}, false
		}
		ids, valid := decodeExactJSONStringArray(fields["feature_ids"])
		if !valid || len(ids) == 0 || len(ids) > 64 {
			writePlacesFilmstripInputError(writer, request)
			return places.FilmstripInput{}, false
		}
		input.FeatureIDs = ids
	case "cluster":
		if len(fields) != 4 {
			writePlacesFilmstripInputError(writer, request)
			return places.FilmstripInput{}, false
		}
		featureID, valid := decodeExactJSONString(fields["feature_id"])
		if !valid {
			writePlacesFilmstripInputError(writer, request)
			return places.FilmstripInput{}, false
		}
		input.FeatureID = featureID
	default:
		writePlacesFilmstripInputError(writer, request)
		return places.FilmstripInput{}, false
	}
	return input, true
}

func decodePlacesFilmstripBounds(raw json.RawMessage) (places.Bounds, bool) {
	var values []json.RawMessage
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &values) != nil || len(values) != 4 {
		return places.Bounds{}, false
	}
	coordinates := [4]float64{}
	for index, value := range values {
		value = bytes.TrimSpace(value)
		if len(value) == 0 || value[0] == '"' || bytes.Equal(value, []byte("null")) {
			return places.Bounds{}, false
		}
		coordinate, err := strconv.ParseFloat(string(value), 64)
		if err != nil || math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
			return places.Bounds{}, false
		}
		coordinates[index] = coordinate
	}
	if coordinates[0] < -180 || coordinates[0] > 180 || coordinates[2] < -180 || coordinates[2] > 180 || coordinates[0] == coordinates[2] ||
		coordinates[1] < -places.MaxMercatorLatitude || coordinates[3] > places.MaxMercatorLatitude || coordinates[1] >= coordinates[3] {
		return places.Bounds{}, false
	}
	return places.Bounds{West: coordinates[0], South: coordinates[1], East: coordinates[2], North: coordinates[3]}, true
}

func decodePlacesFilmstripInteger(raw json.RawMessage) (int, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.IndexByte(raw, '.') >= 0 || bytes.ContainsAny(raw, "eE") {
		return 0, false
	}
	value, err := strconv.Atoi(string(raw))
	return value, err == nil
}

func writePlacesFilmstripInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_places_filmstrip_request", "the map filmstrip request is invalid")
}

func writePlacesFilmstripUnavailable(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "places_filmstrip_not_found", "the map filmstrip is not available")
}
