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
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

const maximumPlacesResultBodyBytes = 4096

type placesResultCreateResponse struct {
	ID string `json:"result_id"`
}

// registerPlacesResultRoutes is the narrow browser adapter for the opaque
// Places result scope. The map token is used only to establish authority and
// never appears in a response, log field, or durable result row.
func registerPlacesResultRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/places/results", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writePlacesResultInputError(writer, request)
			return
		}
		if dependencies.PlacesResults == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "places_results_unavailable", "Places results are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		mapToken, ok := onePlacesResultMapFilter(request)
		if !ok {
			writePlacesResultInputError(writer, request)
			return
		}
		bounds, ok := decodePlacesResultCreateInput(writer, request)
		if !ok {
			return
		}
		result, err := dependencies.PlacesResults.CreateResultScope(request.Context(), places.ResultScopeCreateInput{
			Actor: places.ResultActor{UserID: session.User.ID, SessionID: session.ID}, MapFilterToken: mapToken, Bounds: bounds,
		})
		if err != nil {
			if errors.Is(err, places.ErrResultScopeUnavailable) {
				writeError(writer, request, http.StatusUnauthorized, "authentication_required", "the map filter is not available")
				return
			}
			dependencies.Logger.Error("create Places result", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_result_failed", "the Places result could not be created")
			return
		}
		writeJSON(writer, http.StatusCreated, placesResultCreateResponse{ID: result.ID})
	})

	mux.HandleFunc("GET /api/v1/places/results/{resultID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writePlacesResultInputError(writer, request)
			return
		}
		if dependencies.PlacesResults == nil || dependencies.PlacesResultScopes == nil || dependencies.PlacesResultPool == nil || dependencies.PlacesResultCatalog == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "places_results_unavailable", "Places results are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		resultID := request.PathValue("resultID")
		if resultID != strings.ToLower(resultID) || !galleryUUIDPattern.MatchString(resultID) {
			writePlacesResultNotFound(writer, request)
			return
		}
		options, err := parsePlacesResultTimelineOptions(request)
		if err != nil {
			writePlacesResultInputError(writer, request)
			return
		}
		tx, err := dependencies.PlacesResultPool.BeginTx(request.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			dependencies.Logger.Error("begin Places result timeline", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_result_failed", "the Places result could not be loaded")
			return
		}
		defer tx.Rollback(request.Context()) //nolint:errcheck
		scope, err := dependencies.PlacesResultScopes.ResolveTimelineScopeInTransaction(request.Context(), tx, places.ResultActor{
			UserID: session.User.ID, SessionID: session.ID,
		}, resultID)
		if err != nil {
			if errors.Is(err, places.ErrResultScopeUnavailable) {
				writePlacesResultNotFound(writer, request)
				return
			}
			dependencies.Logger.Error("resolve Places result timeline", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_result_failed", "the Places result could not be loaded")
			return
		}
		page, err := dependencies.PlacesResultCatalog.TimelinePlacesResultInTransaction(request.Context(), tx, scope, options)
		if err != nil {
			if errors.Is(err, places.ErrResultScopeUnavailable) {
				writePlacesResultNotFound(writer, request)
				return
			}
			if errors.Is(err, catalog.ErrInvalidTimelineQuery) || errors.Is(err, catalog.ErrAccessDenied) {
				writePlacesResultInputError(writer, request)
				return
			}
			dependencies.Logger.Error("query Places result", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_result_failed", "the Places result could not be loaded")
			return
		}
		if err := tx.Commit(request.Context()); err != nil {
			dependencies.Logger.Error("commit Places result timeline", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "places_result_failed", "the Places result could not be loaded")
			return
		}
		if request.Header.Get(derivativeNegotiationHeader) != "3" {
			page = withoutTimelineDerivativeNegotiation(page)
		}
		if !options.CaptureFactProjection {
			page = withoutTimelineCaptureFacts(page)
		} else if !options.CaptureFactProjectionV2 {
			page = withoutTimelineCaptureTimezoneV2(page)
		} else if !options.CaptureFactProjectionV3 {
			page = withoutTimelineCaptureCorrectionV3(page)
		}
		writeJSON(writer, http.StatusOK, page)
	})
}

func onePlacesResultMapFilter(request *http.Request) (string, bool) {
	values := request.Header.Values("X-Carlina-Map-Filter")
	if len(values) != 1 {
		return "", false
	}
	token := strings.TrimSpace(values[0])
	if token == "" || len(token) > 2048 {
		return "", false
	}
	return token, true
}

func decodePlacesResultCreateInput(writer http.ResponseWriter, request *http.Request) (places.Bounds, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return places.Bounds{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumPlacesResultBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writePlacesResultInputError(writer, request)
		return places.Bounds{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid || len(fields) != 2 {
		writePlacesResultInputError(writer, request)
		return places.Bounds{}, false
	}
	kind, valid := decodeExactJSONString(fields["kind"])
	if !valid || kind != "viewport" {
		writePlacesResultInputError(writer, request)
		return places.Bounds{}, false
	}
	var coordinates []json.RawMessage
	rawBounds := bytes.TrimSpace(fields["bbox"])
	if len(rawBounds) == 0 || rawBounds[0] != '[' || json.Unmarshal(rawBounds, &coordinates) != nil || len(coordinates) != 4 {
		writePlacesResultInputError(writer, request)
		return places.Bounds{}, false
	}
	values := [4]float64{}
	for index, raw := range coordinates {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || raw[0] == '"' {
			writePlacesResultInputError(writer, request)
			return places.Bounds{}, false
		}
		value, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			writePlacesResultInputError(writer, request)
			return places.Bounds{}, false
		}
		values[index] = value
	}
	if values[0] < -180 || values[0] > 180 || values[2] < -180 || values[2] > 180 || values[0] == values[2] ||
		values[1] < -places.MaxMercatorLatitude || values[3] > places.MaxMercatorLatitude || values[1] >= values[3] {
		writePlacesResultInputError(writer, request)
		return places.Bounds{}, false
	}
	return places.Bounds{West: values[0], South: values[1], East: values[2], North: values[3]}, true
}

func parsePlacesResultTimelineOptions(request *http.Request) (catalog.TimelineOptions, error) {
	for key := range request.URL.Query() {
		if key != "limit" && key != "cursor" {
			return catalog.TimelineOptions{}, errors.New("places result does not accept scope overrides")
		}
	}
	return parseTimelineOptions(request)
}

func writePlacesResultInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_places_result_request", "the Places result request is invalid")
}

func writePlacesResultNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "places_result_not_found", "the Places result was not found")
}
