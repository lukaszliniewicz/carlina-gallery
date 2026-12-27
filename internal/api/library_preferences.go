package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
)

const maximumLibraryPreferenceCommandBodyBytes = 4096

// registerLibraryPreferenceRoutes is intentionally separate from the private
// preference contract. Library-owned values are a collaborative authority and
// therefore have distinct URLs, capability, errors, and projection types.
func registerLibraryPreferenceRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/library-preferences", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !preferenceBodylessRequest(request) {
			writeLibraryPreferenceInputError(writer, request)
			return
		}
		if dependencies.LibraryPreferences == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "library_preferences_unavailable", "library preferences are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.LibraryPreferences.PreferenceStatus(request.Context(), libraryPreferenceActor(session, request), request.PathValue("assetID"))
		if err != nil {
			writeLibraryPreferenceServiceError(writer, request, dependencies, "read library preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectLibraryPreferenceStatus(status))
	})

	mux.HandleFunc("POST /api/v1/gallery/assets/{assetID}/library-preferences/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeLibraryPreferenceInputError(writer, request)
			return
		}
		if dependencies.LibraryPreferences == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "library_preferences_unavailable", "library preferences are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneLibraryPreferenceIdempotencyKey(request)
		if !ok {
			writeLibraryPreferenceInputError(writer, request)
			return
		}
		input, ok := decodeLibraryPreferenceInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = request.PathValue("assetID")
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.LibraryPreferences.ApplyPreference(request.Context(), libraryPreferenceActor(session, request), input)
		if err != nil {
			writeLibraryPreferenceServiceError(writer, request, dependencies, "apply library preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectLibraryPreferenceStatus(status))
	})
}

type libraryPreferenceBrowserStatus struct {
	AssetID              string                            `json:"asset_id"`
	CurrentRevisionID    string                            `json:"current_revision_id"`
	LibraryID            string                            `json:"library_id"`
	Generation           int64                             `json:"generation"`
	PreferenceRevisionID *string                           `json:"preference_revision_id"`
	Favorite             bool                              `json:"favorite"`
	Rating               *int                              `json:"rating"`
	FileRating           *int                              `json:"file_rating,omitempty"`
	Editable             bool                              `json:"editable"`
	History              []libraryPreferenceBrowserHistory `json:"history"`
	Replayed             bool                              `json:"replayed,omitempty"`
}

type libraryPreferenceBrowserHistory struct {
	PreferenceRevisionID string                       `json:"preference_revision_id"`
	Generation           int64                        `json:"generation"`
	Operation            librarypreferences.Operation `json:"operation"`
	Favorite             bool                         `json:"favorite"`
	Rating               *int                         `json:"rating"`
	CreatedAt            time.Time                    `json:"created_at"`
	CreatedBy            string                       `json:"created_by"`
}

func projectLibraryPreferenceStatus(status librarypreferences.PreferenceStatus) libraryPreferenceBrowserStatus {
	projected := libraryPreferenceBrowserStatus{
		AssetID: status.AssetID, CurrentRevisionID: status.CurrentRevisionID, LibraryID: status.LibraryID,
		Generation: status.Generation, Favorite: status.Favorite, Rating: copyPreferenceRating(status.Rating),
		FileRating: status.FileRating, Editable: status.Editable, History: make([]libraryPreferenceBrowserHistory, len(status.History)), Replayed: status.Replayed,
	}
	if status.PreferenceRevisionID != "" {
		id := status.PreferenceRevisionID
		projected.PreferenceRevisionID = &id
	}
	for index, history := range status.History {
		projected.History[index] = libraryPreferenceBrowserHistory{
			PreferenceRevisionID: history.PreferenceRevisionID, Generation: history.Generation, Operation: history.Operation,
			Favorite: history.Favorite, Rating: copyPreferenceRating(history.Rating), CreatedAt: history.CreatedAt,
			CreatedBy: history.CreatedBy,
		}
	}
	return projected
}

func libraryPreferenceActor(session identity.Session, request *http.Request) librarypreferences.Actor {
	return librarypreferences.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func oneLibraryPreferenceIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func decodeLibraryPreferenceInput(writer http.ResponseWriter, request *http.Request) (librarypreferences.PreferenceInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return librarypreferences.PreferenceInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumLibraryPreferenceCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok {
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	expectedRevisionID, ok := decodeExactJSONString(fields["expected_revision_id"])
	if !ok || !galleryUUIDPattern.MatchString(strings.ToLower(expectedRevisionID)) {
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 0 {
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	operationValue, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	input := librarypreferences.PreferenceInput{
		ExpectedRevisionID: strings.ToLower(expectedRevisionID), ExpectedGeneration: expectedGeneration,
		Operation: librarypreferences.Operation(operationValue),
	}
	switch input.Operation {
	case librarypreferences.Set:
		if len(fields) < 4 || len(fields) > 5 {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
		for name := range fields {
			if name != "expected_revision_id" && name != "expected_generation" && name != "operation" && name != "favorite" && name != "rating" {
				writeLibraryPreferenceInputError(writer, request)
				return librarypreferences.PreferenceInput{}, false
			}
		}
		input.Favorite, ok = decodeExactJSONBool(fields["favorite"])
		if !ok {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
		if raw, present := fields["rating"]; present {
			if string(raw) == "null" {
				input.Rating = nil
			} else {
				rating, valid := decodeExactInt64(raw)
				if !valid || rating < 1 || rating > 5 {
					writeLibraryPreferenceInputError(writer, request)
					return librarypreferences.PreferenceInput{}, false
				}
				ratingValue := int(rating)
				input.Rating = &ratingValue
			}
		}
		if !input.Favorite && input.Rating == nil {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
	case librarypreferences.Clear:
		if len(fields) != 3 {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
	case librarypreferences.Restore:
		if len(fields) != 4 {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
		for name := range fields {
			if name != "expected_revision_id" && name != "expected_generation" && name != "operation" && name != "restore_preference_revision_id" {
				writeLibraryPreferenceInputError(writer, request)
				return librarypreferences.PreferenceInput{}, false
			}
		}
		restoreID, valid := decodeExactJSONString(fields["restore_preference_revision_id"])
		if !valid || !galleryUUIDPattern.MatchString(strings.ToLower(restoreID)) {
			writeLibraryPreferenceInputError(writer, request)
			return librarypreferences.PreferenceInput{}, false
		}
		input.RestorePreferenceRevisionID = strings.ToLower(restoreID)
	default:
		writeLibraryPreferenceInputError(writer, request)
		return librarypreferences.PreferenceInput{}, false
	}
	return input, true
}

func writeLibraryPreferenceInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_library_preferences_input", "the library preferences request is invalid")
}

func writeLibraryPreferenceServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, librarypreferences.ErrAccessDenied):
		if request.Method == http.MethodPost {
			writeError(writer, request, http.StatusForbidden, "library_preferences_forbidden", "the library preference operation is not permitted")
			return
		}
		writeError(writer, request, http.StatusNotFound, "library_preferences_not_found", "the gallery asset was not found")
	case errors.Is(err, librarypreferences.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "library_preferences_not_found", "the gallery asset was not found")
	case errors.Is(err, librarypreferences.ErrInvalidInput):
		writeLibraryPreferenceInputError(writer, request)
	case errors.Is(err, librarypreferences.ErrGeneration), errors.Is(err, librarypreferences.ErrRevision), errors.Is(err, librarypreferences.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "library_preferences_conflict", "the library preferences changed; reload their status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "library_preferences_failed", "the library preference operation could not be completed")
	}
}
