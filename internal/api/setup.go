package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// firstAdministratorWindow is how long after a start the first account can be
// created. Somebody who begins to set up a gallery does it at once, and one that was
// started and forgotten does not wait for a stranger to take it over.
const firstAdministratorWindow = time.Hour

// FirstAdministratorService creates the first account of a new gallery.
type FirstAdministratorService interface {
	NeedsAdministrator(context.Context) (bool, error)
	CreateFirstAdministrator(ctx context.Context, input identity.BootstrapInput, clientLabel, requestID string) (identity.IssuedSession, error)
}

type firstAdministratorRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Password    string `json:"password"`
}

// String and GoString keep the password out of logs.
func (firstAdministratorRequest) String() string   { return "api.firstAdministratorRequest(redacted)" }
func (firstAdministratorRequest) GoString() string { return "api.firstAdministratorRequest(redacted)" }

// registerSetupRoutes serves a new gallery, before anybody can sign in. Both
// routes are open to everyone, and creating the administrator works only once and
// only for a while.
func registerSetupRoutes(mux *routes, dependencies Dependencies) {
	started := dependencies.Now()
	closed := func() bool { return dependencies.Now().Sub(started) > firstAdministratorWindow }
	needed := func(writer http.ResponseWriter, request *http.Request) (needed, ok bool) {
		needed, err := dependencies.FirstAdministrator.NeedsAdministrator(request.Context())
		if err != nil {
			dependencies.Logger.Error("read setup status", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "setup_failed", "the setup status could not be read")
		}
		return needed, err == nil
	}
	mux.HandleFunc("GET /api/v1/setup", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.FirstAdministrator == nil {
			writeJSON(writer, http.StatusOK, map[string]any{"administrator_needed": false, "closed": false})
			return
		}
		if needed, ok := needed(writer, request); ok {
			writeJSON(writer, http.StatusOK, map[string]any{"administrator_needed": needed, "closed": needed && closed()})
		}
	})

	mux.HandleFunc("POST /api/v1/setup/administrator", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.FirstAdministrator == nil || dependencies.Identity == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is not configured")
			return
		}
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return
		}
		complete := func() {
			writeError(writer, request, http.StatusConflict, "setup_complete", "this gallery already has an administrator")
		}
		if closed() {
			// Whoever has had the page open since before may not know that somebody else was first.
			if needed, ok := needed(writer, request); ok && needed {
				writeError(writer, request, http.StatusForbidden, "setup_closed", "restart the gallery to create the first administrator")
			} else if ok {
				complete()
			}
			return
		}
		var body firstAdministratorRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		password := []byte(body.Password)
		defer clearSecret(password)
		issued, err := dependencies.FirstAdministrator.CreateFirstAdministrator(request.Context(), identity.BootstrapInput{
			Username: body.Username, DisplayName: body.DisplayName, Email: body.Email, Password: password,
		}, clientLabel(request), requestID(request))
		if errors.Is(err, identity.ErrAlreadyBootstrapped) {
			complete()
			return
		}
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "create first administrator", err)
			return
		}
		writeIssuedSession(writer, request, dependencies, issued, nil)
	})
}
