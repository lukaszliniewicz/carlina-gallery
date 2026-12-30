package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// ChangeHook reads and saves the one address that hears of every change.
type ChangeHook interface {
	State(context.Context) (announce.HookState, error)
	Save(context.Context, settings.Actor, string, string) (announce.HookState, error)
}

type changeHookRequest struct {
	Address *string `json:"address"`
	Secret  *string `json:"secret"`
}

func registerChangeHookRoutes(mux *routes, dependencies Dependencies) {
	const path = "/api/v1/admin/settings/change-hook"
	mux.HandleFunc("GET "+path, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		if dependencies.ChangeHook == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "change_hook_unavailable", "the address for changes is not configured")
			return
		}
		state, err := dependencies.ChangeHook.State(request.Context())
		if err != nil {
			dependencies.Logger.Error("read the change hook", "request_id", requestID(request), "error", observability.Cause(err))
			writeError(writer, request, http.StatusServiceUnavailable, "change_hook_unavailable", "the address for changes is unavailable")
			return
		}
		writeJSON(writer, http.StatusOK, state)
	})
	mux.HandleFunc("PUT "+path, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.ChangeHook == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "change_hook_unavailable", "the address for changes is not configured")
			return
		}
		var body changeHookRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if body.Address == nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_address", "say which address hears of changes, or leave it empty")
			return
		}
		secret := ""
		if body.Secret != nil {
			secret = *body.Secret
		}
		state, err := dependencies.ChangeHook.Save(request.Context(), settings.Actor{
			UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request),
		}, *body.Address, secret)
		if err != nil {
			writeChangeHookError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, state)
	})
}

func writeChangeHookError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, announce.ErrInvalidAddress):
		writeError(writer, request, http.StatusBadRequest, "invalid_address", "the address for changes is not valid")
	case errors.Is(err, announce.ErrInvalidSecret):
		writeError(writer, request, http.StatusBadRequest, "invalid_secret", "the secret is missing or has to be between 16 and 256 characters")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		dependencies.Logger.Error("save the change hook", "request_id", requestID(request), "error", observability.Cause(err))
		writeError(writer, request, http.StatusServiceUnavailable, "change_hook_unavailable", "the address for changes is unavailable")
	}
}
