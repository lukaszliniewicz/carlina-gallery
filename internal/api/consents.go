package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

// Consents says which photos of a library a provider outside the house may have.
type Consents interface {
	Library(ctx context.Context, userID, libraryID string, providers []string) ([]consents.Provider, error)
	Give(ctx context.Context, actor consents.Actor, libraryID, provider string, uploaded bool, sourceIDs []string) error
	MayDescribe(ctx context.Context, providers, libraries []string) (map[string][]string, error)
}

func registerConsentRoutes(mux *routes, dependencies Dependencies) {
	const route = "/api/v1/libraries/{libraryID}/consents"
	mux.HandleFunc("GET "+route, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if session, ok := requireSession(writer, request, dependencies); ok {
			writeConsents(writer, request, dependencies, session.User.ID)
		}
	})
	mux.HandleFunc("PUT "+route+"/{provider}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			Uploaded  *bool    `json:"uploaded"`
			SourceIDs []string `json:"source_ids"`
		}
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumLibrarySearchBodyBytes) {
			return
		}
		err := consents.ErrInvalid
		if body.Uploaded != nil && body.SourceIDs != nil {
			err = dependencies.Consents.Give(request.Context(), consents.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request)},
				request.PathValue("libraryID"), request.PathValue("provider"), *body.Uploaded, body.SourceIDs)
		}
		if err != nil {
			writeConsentError(writer, request, dependencies, err)
			return
		}
		tryAgain(request, dependencies, request.PathValue("provider"))
		writeConsents(writer, request, dependencies, session.User.ID)
	})
}

// tryAgain lets the queue ask a provider at once for which something has just been put
// right. Without it, the queue would find out later.
func tryAgain(request *http.Request, dependencies Dependencies, provider string) {
	if err := dependencies.Queue.TryAgain(request.Context(), provider); err != nil {
		dependencies.Logger.Error("wake the queue", "request_id", requestID(request), "error", err)
	}
}

// writeConsents answers with the providers that can describe photos or look at them again.
// What belongs to the first look of a search has its place in the settings of search.
func writeConsents(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, userID string) {
	describers, err := dependencies.AISettings.Describers(request.Context())
	if err != nil {
		writeConsentError(writer, request, dependencies, err)
		return
	}
	keys := keysOf(describers)
	judges, err := dependencies.AISettings.Judges(request.Context())
	if err != nil {
		writeConsentError(writer, request, dependencies, err)
		return
	}
	for _, judge := range judges {
		keys = append(keys, judge.Key)
	}
	known, err := dependencies.Consents.Library(request.Context(), userID, request.PathValue("libraryID"), keys)
	if err != nil {
		writeConsentError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"providers": known})
}

func keysOf(describers []providers.VisionProvider) []string {
	keys := make([]string, len(describers))
	for index, provider := range describers {
		keys[index] = provider.Key
	}
	return keys
}

func writeConsentError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, access.ErrSignedOut):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, consents.ErrInvalid):
		writeError(writer, request, http.StatusBadRequest, "invalid_consent", "say which photos the provider may have")
	case errors.Is(err, consents.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "consent_forbidden", "you cannot decide about these photos")
	case errors.Is(err, consents.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "provider_not_found", "the provider is not connected")
	default:
		dependencies.Logger.Error("consents of a library", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "consents_failed", "the consents could not be read or saved")
	}
}
