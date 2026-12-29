package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// LibrarySearch is what the people who manage a library decide about search by
// meaning.
type LibrarySearch interface {
	Library(ctx context.Context, userID, libraryID string) (search.LibrarySearch, error)
	SetLibrary(ctx context.Context, actor search.Actor, libraryID string, enabled bool) error
	Allow(ctx context.Context, actor search.Actor, libraryID, spaceID string, uploaded bool, sourceIDs []string) error
	RetryFailed(ctx context.Context, actor search.Actor, libraryID string) error
}

// Large enough for the IDs of 256 sources.
const maximumLibrarySearchBodyBytes = 64 << 10

func registerLibrarySearchRoutes(mux *routes, dependencies Dependencies) {
	const route = "/api/v1/libraries/{libraryID}/search"
	mux.HandleFunc("GET "+route, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireLibrarySearch(writer, request, dependencies) {
			return
		}
		writeLibrarySearch(writer, request, dependencies, session.User.ID)
	})
	mux.HandleFunc("PUT "+route, func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		changeLibrarySearch(writer, request, dependencies, &input, func(actor search.Actor, libraryID string) error {
			if input.Enabled == nil {
				return search.ErrInvalidInput
			}
			return dependencies.LibrarySearch.SetLibrary(request.Context(), actor, libraryID, *input.Enabled)
		})
	})
	mux.HandleFunc("PUT "+route+"/models/{spaceID}", func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			Uploaded  *bool    `json:"uploaded"`
			SourceIDs []string `json:"source_ids"`
		}
		changeLibrarySearch(writer, request, dependencies, &input, func(actor search.Actor, libraryID string) error {
			if input.Uploaded == nil || input.SourceIDs == nil {
				return search.ErrInvalidInput
			}
			return dependencies.LibrarySearch.Allow(request.Context(), actor, libraryID, request.PathValue("spaceID"), *input.Uploaded, input.SourceIDs)
		})
	})
	mux.HandleFunc("POST "+route+"/retry", func(writer http.ResponseWriter, request *http.Request) {
		changeLibrarySearch(writer, request, dependencies, nil, func(actor search.Actor, libraryID string) error {
			return dependencies.LibrarySearch.RetryFailed(request.Context(), actor, libraryID)
		})
	})
}

// changeLibrarySearch answers with the settings after the change.
func changeLibrarySearch(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	input any, change func(actor search.Actor, libraryID string) error,
) {
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) || !requireLibrarySearch(writer, request, dependencies) {
		return
	}
	if input != nil && !decodeIdentityJSONWithLimit(writer, request, input, maximumLibrarySearchBodyBytes) {
		return
	}
	if err := change(search.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request)}, request.PathValue("libraryID")); err != nil {
		writeLibrarySearchError(writer, request, dependencies, err)
		return
	}
	writeLibrarySearch(writer, request, dependencies, session.User.ID)
}

func requireLibrarySearch(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.LibrarySearch == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "search_unavailable", "search by meaning is not configured")
		return false
	}
	return true
}

func writeLibrarySearch(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, userID string) {
	status, err := dependencies.LibrarySearch.Library(request.Context(), userID, request.PathValue("libraryID"))
	if err != nil {
		writeLibrarySearchError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, status)
}

func writeLibrarySearchError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, access.ErrSignedOut):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, search.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_search_settings", "the search settings are not valid")
	case errors.Is(err, search.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "search_settings_forbidden", "the change is not permitted")
	case errors.Is(err, search.ErrConflict):
		writeError(writer, request, http.StatusConflict, "search_model_changed", "the search model has changed")
	default:
		dependencies.Logger.Error("library search settings", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "search_settings_failed", "the search settings could not be read or saved")
	}
}
