package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
)

const maximumPreferenceCommandBodyBytes = 4096

// registerPreferenceRoutes exposes the narrow browser-facing preference
// contract.  The service owns all authorization, current-revision fencing,
// append-only history, and replay decisions; this adapter only enforces the
// closed HTTP shapes and established session/CSRF boundary.
func registerPreferenceRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/preferences", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !preferenceBodylessRequest(request) {
			writePreferenceInputError(writer, request)
			return
		}
		if dependencies.Preferences == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "preferences_unavailable", "preferences are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Preferences.PreferenceStatus(request.Context(), preferenceActor(session, request), request.PathValue("assetID"))
		if err != nil {
			writePreferenceServiceError(writer, request, dependencies, "read preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectPreferenceStatus(status))
	})

	mux.HandleFunc("POST /api/v1/gallery/assets/{assetID}/preferences/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writePreferenceInputError(writer, request)
			return
		}
		if dependencies.Preferences == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "preferences_unavailable", "preferences are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := onePreferenceIdempotencyKey(request)
		if !ok {
			writePreferenceInputError(writer, request)
			return
		}
		input, ok := decodePreferenceInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = request.PathValue("assetID")
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.Preferences.ApplyPreference(request.Context(), preferenceActor(session, request), input)
		if err != nil {
			writePreferenceServiceError(writer, request, dependencies, "apply preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectPreferenceStatus(status))
	})
}

// preferenceBrowserStatus is deliberately separate from the core status
// type. The browser contract keeps nullable values explicit so an absent
// preference cannot be confused with an omitted field by strict clients.
// Only preference revisions and safe display-name attribution are projected;
// observed asset revisions, restore pointers, and actor/session identities
// never cross this boundary.
type preferenceBrowserStatus struct {
	AssetID              string                     `json:"asset_id"`
	CurrentRevisionID    string                     `json:"current_revision_id"`
	LibraryID            string                     `json:"library_id"`
	Generation           int64                      `json:"generation"`
	PreferenceRevisionID *string                    `json:"preference_revision_id"`
	Favorite             bool                       `json:"favorite"`
	Rating               *int                       `json:"rating"`
	History              []preferenceBrowserHistory `json:"history"`
	Replayed             bool                       `json:"replayed,omitempty"`
}

type preferenceBrowserHistory struct {
	PreferenceRevisionID string                `json:"preference_revision_id"`
	Generation           int64                 `json:"generation"`
	Operation            preferences.Operation `json:"operation"`
	Favorite             bool                  `json:"favorite"`
	Rating               *int                  `json:"rating"`
	CreatedAt            time.Time             `json:"created_at"`
	CreatedBy            string                `json:"created_by"`
}

func projectPreferenceStatus(status preferences.PreferenceStatus) preferenceBrowserStatus {
	projected := preferenceBrowserStatus{
		AssetID:           status.AssetID,
		CurrentRevisionID: status.CurrentRevisionID,
		LibraryID:         status.LibraryID,
		Generation:        status.Generation,
		Favorite:          status.Favorite,
		Rating:            copyPreferenceRating(status.Rating),
		History:           make([]preferenceBrowserHistory, len(status.History)),
		Replayed:          status.Replayed,
	}
	if status.PreferenceRevisionID != "" {
		preferenceRevisionID := status.PreferenceRevisionID
		projected.PreferenceRevisionID = &preferenceRevisionID
	}
	for index, history := range status.History {
		projected.History[index] = preferenceBrowserHistory{
			PreferenceRevisionID: history.PreferenceRevisionID,
			Generation:           history.Generation,
			Operation:            history.Operation,
			Favorite:             history.Favorite,
			Rating:               copyPreferenceRating(history.Rating),
			CreatedAt:            history.CreatedAt,
			CreatedBy:            history.CreatedBy,
		}
	}
	return projected
}

func copyPreferenceRating(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func preferenceActor(session identity.Session, request *http.Request) preferences.Actor {
	return preferences.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func preferenceBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func onePreferenceIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func decodePreferenceInput(writer http.ResponseWriter, request *http.Request) (preferences.PreferenceInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return preferences.PreferenceInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumPreferenceCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok {
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}

	expectedRevisionID, ok := decodeExactJSONString(fields["expected_revision_id"])
	if !ok || !galleryUUIDPattern.MatchString(strings.ToLower(expectedRevisionID)) {
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 0 {
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}
	operationValue, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}

	input := preferences.PreferenceInput{
		ExpectedRevisionID: strings.ToLower(expectedRevisionID),
		ExpectedGeneration: expectedGeneration,
		Operation:          preferences.Operation(operationValue),
	}
	switch input.Operation {
	case preferences.Set:
		if len(fields) < 4 || len(fields) > 5 {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
		for name := range fields {
			if name != "expected_revision_id" && name != "expected_generation" && name != "operation" && name != "favorite" && name != "rating" {
				writePreferenceInputError(writer, request)
				return preferences.PreferenceInput{}, false
			}
		}
		input.Favorite, ok = decodeExactJSONBool(fields["favorite"])
		if !ok {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
		if raw, present := fields["rating"]; present {
			if string(raw) == "null" {
				input.Rating = nil
			} else {
				rating, valid := decodeExactInt64(raw)
				if !valid || rating < 1 || rating > 5 {
					writePreferenceInputError(writer, request)
					return preferences.PreferenceInput{}, false
				}
				ratingValue := int(rating)
				input.Rating = &ratingValue
			}
		}
		// A false favorite with no rating is not a useful set state. Clear is
		// the explicit operation for that state and keeps command intent
		// unambiguous for idempotent replay.
		if !input.Favorite && input.Rating == nil {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
	case preferences.Clear:
		if len(fields) != 3 {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
	case preferences.Restore:
		if len(fields) != 4 {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
		for name := range fields {
			if name != "expected_revision_id" && name != "expected_generation" && name != "operation" && name != "restore_preference_revision_id" {
				writePreferenceInputError(writer, request)
				return preferences.PreferenceInput{}, false
			}
		}
		restoreRevisionID, valid := decodeExactJSONString(fields["restore_preference_revision_id"])
		if !valid || !galleryUUIDPattern.MatchString(strings.ToLower(restoreRevisionID)) {
			writePreferenceInputError(writer, request)
			return preferences.PreferenceInput{}, false
		}
		input.RestorePreferenceRevisionID = strings.ToLower(restoreRevisionID)
	default:
		writePreferenceInputError(writer, request)
		return preferences.PreferenceInput{}, false
	}
	return input, true
}

func writePreferenceInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_preferences_input", "the preferences request is invalid")
}

func writePreferenceServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, preferences.ErrAccessDenied), errors.Is(err, preferences.ErrNotFound):
		// Preference reads and writes must not reveal whether an inaccessible
		// asset exists in another library or membership scope.
		writeError(writer, request, http.StatusNotFound, "preferences_not_found", "the gallery asset was not found")
	case errors.Is(err, preferences.ErrInvalidInput):
		writePreferenceInputError(writer, request)
	case errors.Is(err, preferences.ErrGeneration), errors.Is(err, preferences.ErrRevision), errors.Is(err, preferences.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "preferences_conflict", "the preferences changed; reload their status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "preferences_failed", "the preferences operation could not be completed")
	}
}
