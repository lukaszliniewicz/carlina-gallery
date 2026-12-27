package api

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
)

const maximumLocationAuthorityBodyBytes = 1024

func registerLocationAuthorityRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/location", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		w.Header().Set("Cache-Control", "private, no-store")
		if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			writeLocationAuthorityInputError(w, r)
			return
		}
		if dependencies.LocationAuthority == nil {
			writeError(w, r, http.StatusServiceUnavailable, "location_authority_unavailable", "location authority is not configured")
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.LocationAuthority.Status(r.Context(), locationAuthorityActor(session, r), r.PathValue("assetID"))
		if err != nil {
			writeLocationAuthorityServiceError(w, r, dependencies, "read location authority", err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})
	mux.HandleFunc("PUT /api/v1/gallery/assets/{assetID}/location", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		w.Header().Set("Cache-Control", "private, no-store")
		if r.URL.RawQuery != "" || len(r.TransferEncoding) != 0 {
			writeLocationAuthorityInputError(w, r)
			return
		}
		if dependencies.LocationAuthority == nil {
			writeError(w, r, http.StatusServiceUnavailable, "location_authority_unavailable", "location authority is not configured")
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 || strings.TrimSpace(keys[0]) == "" {
			writeLocationAuthorityInputError(w, r)
			return
		}
		input, ok := decodeLocationAuthorityInput(w, r)
		if !ok {
			return
		}
		input.AssetID = r.PathValue("assetID")
		input.IdempotencyKey = keys[0]
		status, err := dependencies.LocationAuthority.Apply(r.Context(), locationAuthorityActor(session, r), input)
		if err != nil {
			writeLocationAuthorityServiceError(w, r, dependencies, "apply location authority", err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})
}
func locationAuthorityActor(session identity.Session, r *http.Request) locationauthority.Actor {
	return locationauthority.Actor{UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID), CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(r)}
}
func decodeLocationAuthorityInput(w http.ResponseWriter, r *http.Request) (locationauthority.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, r, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return locationauthority.Input{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maximumLocationAuthorityBodyBytes)
	document, err := io.ReadAll(r.Body)
	if err != nil {
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid {
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	operation, valid := decodeExactJSONString(fields["operation"])
	if !valid {
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	revision, valid := decodeExactJSONString(fields["expected_revision_id"])
	if !valid {
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	generation, valid := decodeExactInt64(fields["expected_generation"])
	if !valid || generation < 0 {
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	in := locationauthority.Input{RevisionID: revision, ExpectedGeneration: generation, Operation: locationauthority.Operation(operation)}
	switch in.Operation {
	case locationauthority.OperationSet:
		if len(fields) != 6 {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		latitude, ok := decodeExactFloat64(fields["latitude"])
		if !ok {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		longitude, ok := decodeExactFloat64(fields["longitude"])
		if !ok {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		if latitude < -90 || latitude > 90 || longitude < -180 || longitude > 180 {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		policy, ok := decodeExactJSONString(fields["release_policy"])
		if !ok {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		in.Latitude = &latitude
		in.Longitude = &longitude
		in.ReleasePolicy = locationauthority.ReleasePolicy(policy)
	case locationauthority.OperationSource:
		if len(fields) != 4 {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		policy, ok := decodeExactJSONString(fields["release_policy"])
		if !ok {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		in.ReleasePolicy = locationauthority.ReleasePolicy(policy)
	case locationauthority.OperationRestore:
		if len(fields) != 4 {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		id, ok := decodeExactJSONString(fields["restore_authority_revision_id"])
		if !ok {
			writeLocationAuthorityInputError(w, r)
			return locationauthority.Input{}, false
		}
		in.RestoreAuthorityRevisionID = id
	default:
		writeLocationAuthorityInputError(w, r)
		return locationauthority.Input{}, false
	}
	return in, true
}
func decodeExactFloat64(raw json.RawMessage) (float64, bool) {
	var value float64
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return 0, false
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}
func writeLocationAuthorityInputError(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusBadRequest, "invalid_location_authority_input", "the location authority request is invalid")
}
func writeLocationAuthorityServiceError(w http.ResponseWriter, r *http.Request, d Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, locationauthority.ErrAccessDenied):
		writeError(w, r, http.StatusForbidden, "location_authority_forbidden", "the location authority is not permitted")
	case errors.Is(err, locationauthority.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "location_authority_not_found", "the asset was not found")
	case errors.Is(err, locationauthority.ErrInvalidInput):
		writeLocationAuthorityInputError(w, r)
	case errors.Is(err, locationauthority.ErrGeneration), errors.Is(err, locationauthority.ErrRevision), errors.Is(err, locationauthority.ErrReplayConflict):
		writeError(w, r, http.StatusConflict, "location_authority_conflict", "the location authority changed; reload its status")
	default:
		d.Logger.Error(operation, "request_id", requestID(r), "error", err)
		writeError(w, r, http.StatusInternalServerError, "location_authority_failed", "the location authority could not be processed")
	}
}
