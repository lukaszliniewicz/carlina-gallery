package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func registerAccountRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/account/password", changeAccount(dependencies, false, "change a password",
		func(ctx context.Context, session identity.Session, request *http.Request, body struct {
			Present string `json:"present"`
			Next    string `json:"next"`
		}) error {
			present, next := []byte(body.Present), []byte(body.Next)
			defer clearSecret(present)
			defer clearSecret(next)
			return dependencies.Identity.ChangePassword(ctx, session, present, next, requestID(request))
		}))
	mux.HandleFunc("GET /api/v1/account/devices", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		devices, err := dependencies.Identity.Devices(request.Context(), session)
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "list devices", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"devices": devices})
	})
	// Without an ID, all devices but this one.
	mux.HandleFunc("POST /api/v1/account/devices/sign-out", changeAccount(dependencies, false, "sign out other devices",
		func(ctx context.Context, session identity.Session, request *http.Request, body struct {
			ID string `json:"id"`
		}) error {
			return dependencies.Identity.SignOut(ctx, session, body.ID, requestID(request))
		}))
	mux.HandleFunc("POST /api/v1/admin/users/{userID}/password", changeAccount(dependencies, true, "set a password",
		func(ctx context.Context, session identity.Session, request *http.Request, body struct {
			Next string `json:"next"`
		}) error {
			next := []byte(body.Next)
			defer clearSecret(next)
			return dependencies.Identity.SetPassword(ctx, session.User.ID, request.PathValue("userID"), next, requestID(request))
		}))
	mux.HandleFunc("POST /api/v1/admin/users/{userID}/enable", changeAccount(dependencies, true, "enable a user",
		func(ctx context.Context, session identity.Session, request *http.Request, _ struct{}) error {
			return dependencies.Identity.EnableUser(ctx, session.User.ID, request.PathValue("userID"), requestID(request))
		}))
}

// changeAccount does something for a signed-in person, or only for an
// administrator, and has nothing to say when it worked.
func changeAccount[Body any](dependencies Dependencies, administrator bool, what string,
	change func(context.Context, identity.Session, *http.Request, Body) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if administrator && session.User.SystemRole != identity.SystemRoleAdmin {
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
			return
		}
		var body Body
		if !requireUnsafeAuthorization(writer, request, dependencies, session) || !decodeIdentityJSON(writer, request, &body) {
			return
		}
		err := change(request.Context(), session, request, body)
		if errors.Is(err, identity.ErrInvalidCredentials) {
			// Not 401, which means that the session is over.
			writeError(writer, request, http.StatusForbidden, "wrong_password", "the present password is wrong")
			return
		}
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, what, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}
