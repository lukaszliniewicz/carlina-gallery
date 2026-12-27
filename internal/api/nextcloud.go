package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

type nextcloudFlowRequest struct {
	Intent string `json:"intent"`
}

type nextcloudPollRequest struct {
	BrowserSecret string `json:"browser_secret"`
}

func registerNextcloudRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/connectors", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireNextcloudService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		connectors, err := dependencies.Nextcloud.ListConnectors(request.Context(), session.User.ID)
		if err != nil {
			writeNextcloudServiceError(writer, request, dependencies, "list Nextcloud connectors", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"connectors": connectors})
	})

	mux.HandleFunc("POST /api/v1/connectors/nextcloud/flows", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireNextcloudService(writer, request, dependencies) {
			return
		}
		var body nextcloudFlowRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		body.Intent = strings.TrimSpace(body.Intent)
		var session *identity.Session
		switch body.Intent {
		case identity.NextcloudFlowIntentLink:
			resolved, ok := requireSession(writer, request, dependencies)
			if !ok {
				return
			}
			if !requireUnsafeAuthorization(writer, request, dependencies, resolved) {
				return
			}
			session = &resolved
		case identity.NextcloudFlowIntentLogin:
			if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
				writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
				return
			}
			resolved, err := resolveOptionalSession(request, dependencies)
			if err == nil && resolved.ID != "" {
				writeError(writer, request, http.StatusConflict, "already_authenticated", "sign out before starting Nextcloud sign-in")
				return
			}
			if err != nil && !errors.Is(err, identity.ErrUnauthenticated) {
				dependencies.Logger.Error("resolve session before Nextcloud sign-in", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
				return
			}
		default:
			writeError(writer, request, http.StatusBadRequest, "invalid_nextcloud_intent", "intent must be login or link")
			return
		}
		started, err := dependencies.Nextcloud.StartFlow(request.Context(), session, requestID(request))
		if err != nil {
			writeNextcloudServiceError(writer, request, dependencies, "start Nextcloud flow", err)
			return
		}
		writeJSON(writer, http.StatusCreated, map[string]any{
			"flow_id": started.Flow.ID, "intent": started.Flow.Intent, "login_url": started.Flow.LoginURL,
			"expires_at": started.Flow.ExpiresAt, "browser_secret": started.BrowserSecret,
		})
	})

	mux.HandleFunc("DELETE /api/v1/connectors/nextcloud/flows/{flowID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireNextcloudService(writer, request, dependencies) {
			return
		}
		var body nextcloudPollRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		body.BrowserSecret = strings.TrimSpace(body.BrowserSecret)
		session, ok := resolveNextcloudCancellationSession(writer, request, dependencies)
		if !ok {
			return
		}
		if err := dependencies.Nextcloud.CancelFlow(request.Context(), session,
			request.PathValue("flowID"), body.BrowserSecret, requestID(request)); err != nil {
			writeNextcloudServiceError(writer, request, dependencies, "cancel Nextcloud flow", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/v1/connectors/nextcloud/flows/{flowID}/poll", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireNextcloudService(writer, request, dependencies) {
			return
		}
		var body nextcloudPollRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		body.BrowserSecret = strings.TrimSpace(body.BrowserSecret)
		session, ok := resolveNextcloudFlowMutationSession(writer, request, dependencies)
		if !ok {
			return
		}

		result, err := dependencies.Nextcloud.PollFlow(request.Context(), session, request.PathValue("flowID"),
			body.BrowserSecret, clientLabel(request), requestID(request))
		if err != nil {
			writeNextcloudServiceError(writer, request, dependencies, "poll Nextcloud flow", err)
			return
		}
		if result.Pending {
			writeJSON(writer, http.StatusAccepted, map[string]any{"state": "pending"})
			return
		}
		if result.Session != nil {
			writeIssuedSession(writer, request, dependencies, *result.Session, map[string]any{
				"state": "completed", "connector": result.Connector,
			})
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"state": "completed", "connector": result.Connector})
	})

	mux.HandleFunc("DELETE /api/v1/connectors/nextcloud/{connectorID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireNextcloudService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		result, err := dependencies.Nextcloud.Disconnect(request.Context(), session,
			request.PathValue("connectorID"), requestID(request))
		if err != nil {
			writeNextcloudServiceError(writer, request, dependencies, "disconnect Nextcloud connector", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
}

func resolveNextcloudFlowMutationSession(writer http.ResponseWriter, request *http.Request,
	dependencies Dependencies) (*identity.Session, bool) {
	resolved, err := resolveOptionalSession(request, dependencies)
	if err == nil {
		if !requireUnsafeAuthorization(writer, request, dependencies, resolved) {
			return nil, false
		}
		return &resolved, true
	}
	if errors.Is(err, identity.ErrUnauthenticated) {
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return nil, false
		}
		return nil, true
	}
	dependencies.Logger.Error("resolve session for Nextcloud flow", "request_id", requestID(request), "error", err)
	writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
	return nil, false
}

// Cancellation is additionally authorized by the unguessable browser secret.
// If an anonymous login flow races with a newly established Carlina session,
// pass no session unless the request also proves CSRF. The repository can then
// cancel login flows while still requiring the initiating session for links.
func resolveNextcloudCancellationSession(writer http.ResponseWriter, request *http.Request,
	dependencies Dependencies) (*identity.Session, bool) {
	resolved, err := resolveOptionalSession(request, dependencies)
	if err == nil {
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return nil, false
		}
		headerToken := strings.TrimSpace(request.Header.Get("X-CSRF-Token"))
		cookieToken := csrfCookieValue(request, dependencies.Config.AuthCookieSecure)
		if len(headerToken) == len(cookieToken) &&
			subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookieToken)) == 1 &&
			identity.ValidateCSRF(resolved, headerToken) {
			return &resolved, true
		}
		return nil, true
	}
	if errors.Is(err, identity.ErrUnauthenticated) {
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return nil, false
		}
		return nil, true
	}
	dependencies.Logger.Error("resolve session for Nextcloud cancellation", "request_id", requestID(request), "error", err)
	writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
	return nil, false
}

func requireNextcloudService(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.Nextcloud == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "nextcloud_unavailable", "Nextcloud authentication is not configured")
		return false
	}
	return true
}

func writeNextcloudServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	operation string, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_nextcloud_input", "the Nextcloud request is invalid")
	case errors.Is(err, identity.ErrUnauthenticated):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, identity.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "nextcloud_flow_forbidden", "this Nextcloud flow belongs to a different browser session")
	case errors.Is(err, identity.ErrRateLimited):
		writer.Header().Set("Retry-After", "60")
		writeError(writer, request, http.StatusTooManyRequests, "nextcloud_rate_limited", "too many Nextcloud authentication attempts")
	case errors.Is(err, identity.ErrFlowExpired):
		writeError(writer, request, http.StatusGone, "nextcloud_flow_expired", "the Nextcloud authentication window has expired")
	case errors.Is(err, identity.ErrUnlinkedIdentity):
		writeError(writer, request, http.StatusConflict, "nextcloud_identity_not_linked", "link this Nextcloud account from an existing Carlina session before using it to sign in")
	case errors.Is(err, identity.ErrConflict):
		writeError(writer, request, http.StatusConflict, "nextcloud_identity_conflict", "the Nextcloud flow is already complete or belongs to another Carlina account")
	case errors.Is(err, nextcloudsettings.ErrSwitchedOff):
		writeError(writer, request, http.StatusServiceUnavailable, "nextcloud_unavailable", "Nextcloud is switched off")
	case errors.Is(err, nextcloudsettings.ErrChanged):
		writeError(writer, request, http.StatusConflict, "nextcloud_address_changed", "the address of Nextcloud has just changed; start again")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(writer, request, http.StatusGatewayTimeout, "nextcloud_timeout", "Nextcloud did not respond in time")
	case errors.Is(err, nextcloud.ErrRemoteUnavailable):
		dependencies.Logger.Warn(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusBadGateway, "nextcloud_remote_failed", "Nextcloud could not complete the authentication request")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "nextcloud_operation_failed", "the Nextcloud operation could not be completed")
	}
}
