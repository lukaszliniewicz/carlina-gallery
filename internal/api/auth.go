package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maxIdentityBodyBytes = 16 * 1024

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type createUserRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	SystemRole  string `json:"system_role"`
	Password    string `json:"password"`
}

type mapFilterRequest struct {
	LibraryIDs []string `json:"library_ids"`
	Selector   catalogpredicate.Selector
}

func registerIdentityRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/auth/login", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.Identity == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is not configured")
			return
		}
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return
		}
		var body loginRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		password := []byte(body.Password)
		defer clearSecret(password)
		issued, err := dependencies.Identity.AuthenticateLocal(request.Context(), body.Username, password, clientLabel(request), requestID(request))
		if err != nil {
			if errors.Is(err, identity.ErrInvalidCredentials) || errors.Is(err, identity.ErrInvalidInput) {
				writeError(writer, request, http.StatusUnauthorized, "invalid_credentials", "the username or password is incorrect")
				return
			}
			dependencies.Logger.Error("local login", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "authentication_failed", "authentication could not be completed")
			return
		}
		writeIssuedSession(writer, request, dependencies, issued, nil)
	})

	mux.HandleFunc("GET /api/v1/auth/session", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.Identity == nil {
			writeJSON(writer, http.StatusOK, map[string]any{"authenticated": false})
			return
		}
		session, err := resolveOptionalSession(request, dependencies)
		if errors.Is(err, identity.ErrUnauthenticated) {
			clearAuthCookies(writer, dependencies.Config.AuthCookieSecure)
			writeJSON(writer, http.StatusOK, map[string]any{"authenticated": false})
			return
		}
		if err != nil {
			dependencies.Logger.Error("resolve browser session", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
			return
		}
		csrfToken := csrfCookieValue(request, dependencies.Config.AuthCookieSecure)
		if !identity.ValidateCSRF(session, csrfToken) {
			var err error
			csrfToken, err = dependencies.Identity.RefreshCSRF(request.Context(), session)
			if err != nil {
				dependencies.Logger.Error("refresh CSRF token", "request_id", requestID(request), "error", err)
				clearAuthCookies(writer, dependencies.Config.AuthCookieSecure)
				writeJSON(writer, http.StatusOK, map[string]any{"authenticated": false})
				return
			}
			setCSRFCookie(writer, dependencies.Config.AuthCookieSecure, csrfToken, session.AbsoluteExpiresAt, dependencies.Now())
		}
		memberships, err := dependencies.Identity.ListMemberships(request.Context(), session.User.ID)
		if err != nil {
			dependencies.Logger.Error("list session memberships", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"authenticated": true, "user": session.User, "session": session,
			"memberships": memberships, "csrf_token": csrfToken,
		})
	})

	mux.HandleFunc("POST /api/v1/auth/logout", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.Identity.RevokeSession(request.Context(), session, "user_logout", requestID(request)); err != nil && !errors.Is(err, identity.ErrUnauthenticated) {
			dependencies.Logger.Error("logout", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "logout_failed", "the session could not be closed")
			return
		}
		clearAuthCookies(writer, dependencies.Config.AuthCookieSecure)
		// Previews stay in the browser's cache for a year.
		writer.Header().Set("Clear-Site-Data", `"cache"`)
		writeJSON(writer, http.StatusOK, map[string]any{"authenticated": false})
	})

	mux.HandleFunc("GET /api/v1/admin/users", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if session.User.SystemRole != identity.SystemRoleAdmin {
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
			return
		}
		users, err := dependencies.Identity.ListUsers(request.Context(), session.User.ID)
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "list users", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"users": users})
	})

	mux.HandleFunc("POST /api/v1/admin/users", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if session.User.SystemRole != identity.SystemRoleAdmin {
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
			return
		}
		if !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body createUserRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		password := []byte(body.Password)
		defer clearSecret(password)
		user, err := dependencies.Identity.CreateLocalUser(request.Context(), session.User.ID, identity.CreateLocalUserInput{
			Username: body.Username, DisplayName: body.DisplayName, Email: body.Email,
			SystemRole: body.SystemRole, Password: password,
		}, requestID(request))
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "create user", err)
			return
		}
		writeJSON(writer, http.StatusCreated, user)
	})

	mux.HandleFunc("POST /api/v1/admin/users/{userID}/disable", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if session.User.SystemRole != identity.SystemRoleAdmin {
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
			return
		}
		if !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.Identity.DisableUser(request.Context(), session.User.ID, request.PathValue("userID"), requestID(request)); err != nil {
			writeIdentityServiceError(writer, request, dependencies, "disable user", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/v1/maps/filter", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		body, valid := decodeMapFilterRequest(writer, request)
		if !valid {
			return
		}
		token, expiresAt, err := dependencies.Identity.IssueMapFilterWithSelector(request.Context(), session, body.LibraryIDs, body.Selector)
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "issue map filter", err)
			return
		}
		writeJSON(writer, http.StatusCreated, map[string]any{"filter_token": token, "expires_at": expiresAt})
	})
}

func decodeMapFilterRequest(writer http.ResponseWriter, request *http.Request) (mapFilterRequest, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return mapFilterRequest{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxIdentityBodyBytes)
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_request", "the request body is invalid")
		return mapFilterRequest{}, false
	}
	fields, valid := decodeExactJSONObject(raw)
	if !valid || len(fields) != 2 {
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_request", "the request body is invalid")
		return mapFilterRequest{}, false
	}
	libraries, valid := decodeExactJSONStringArray(fields["library_ids"])
	if !valid {
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_request", "the request body is invalid")
		return mapFilterRequest{}, false
	}
	selectorRaw, exists := fields["selector"]
	if !exists || len(bytes.TrimSpace(selectorRaw)) == 0 {
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_request", "the request body is invalid")
		return mapFilterRequest{}, false
	}
	selector, err := catalogpredicate.DecodeSelectorJSON(selectorRaw)
	if err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_request", "the request body is invalid")
		return mapFilterRequest{}, false
	}
	return mapFilterRequest{LibraryIDs: libraries, Selector: selector}, true
}

func resolveOptionalSession(request *http.Request, dependencies Dependencies) (identity.Session, error) {
	cookie, err := request.Cookie(sessionCookieName(dependencies.Config.AuthCookieSecure))
	if err != nil || cookie.Value == "" {
		return identity.Session{}, identity.ErrUnauthenticated
	}
	return dependencies.Identity.ResolveSession(request.Context(), cookie.Value)
}

func requireSession(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) (identity.Session, bool) {
	if dependencies.Identity == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is not configured")
		return identity.Session{}, false
	}
	session, err := resolveOptionalSession(request, dependencies)
	if errors.Is(err, identity.ErrUnauthenticated) {
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
		return identity.Session{}, false
	}
	if err != nil {
		dependencies.Logger.Error("resolve browser session", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "session_failed", "the current session could not be loaded")
		return identity.Session{}, false
	}
	return session, true
}

func requireUnsafeAuthorization(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session) bool {
	if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
		writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
		return false
	}
	headerToken := strings.TrimSpace(request.Header.Get("X-CSRF-Token"))
	cookieToken := csrfCookieValue(request, dependencies.Config.AuthCookieSecure)
	if len(headerToken) != len(cookieToken) || subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookieToken)) != 1 ||
		!identity.ValidateCSRF(session, headerToken) {
		writeError(writer, request, http.StatusForbidden, "csrf_validation_failed", "the request could not be verified")
		return false
	}
	return true
}

func allowUnsafeRequest(request *http.Request, configuredPublicURL string) bool {
	if site := strings.ToLower(strings.TrimSpace(request.Header.Get("Sec-Fetch-Site"))); site == "cross-site" || site == "same-site" {
		return false
	}
	expected := requestOrigin(request)
	if configuredPublicURL != "" {
		expected = canonicalOrigin(configuredPublicURL)
	}
	if origin := strings.TrimSpace(request.Header.Get("Origin")); origin != "" {
		return canonicalOrigin(origin) != "" && canonicalOrigin(origin) == expected
	}
	if referer := strings.TrimSpace(request.Header.Get("Referer")); referer != "" {
		return canonicalOrigin(referer) != "" && canonicalOrigin(referer) == expected
	}
	// Non-browser clients do not send Fetch Metadata, Origin, or Referer. They
	// still need the unguessable CSRF value on authenticated mutations.
	return true
}

func requestOrigin(request *http.Request) string {
	scheme := "http"
	if request.TLS != nil {
		scheme = "https"
	}
	return strings.ToLower(scheme + "://" + request.Host)
}

func canonicalOrigin(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host)
}

func decodeIdentityJSON(writer http.ResponseWriter, request *http.Request, target any) bool {
	return decodeIdentityJSONWithLimit(writer, request, target, maxIdentityBodyBytes)
}

func decodeIdentityJSONWithLimit(writer http.ResponseWriter, request *http.Request, target any, maxBytes int64) bool {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must contain one JSON object")
		return false
	}
	return true
}

func writeIdentityServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_identity_input", err.Error())
	case errors.Is(err, identity.ErrUnauthenticated):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, identity.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "operation_forbidden", "the operation is not permitted")
	case errors.Is(err, identity.ErrConflict):
		writeError(writer, request, http.StatusConflict, "identity_conflict", "the requested identity state conflicts with an existing record")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "identity_operation_failed", "the identity operation could not be completed")
	}
}

func setAuthCookies(writer http.ResponseWriter, dependencies Dependencies, issued identity.IssuedSession) {
	secure := dependencies.Config.AuthCookieSecure
	maxAge := cookieMaxAge(dependencies.Now(), issued.Session.AbsoluteExpiresAt)
	http.SetCookie(writer, &http.Cookie{
		Name: sessionCookieName(secure), Value: issued.Token, Path: "/", Secure: secure,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: issued.Session.AbsoluteExpiresAt, MaxAge: maxAge,
	})
	setCSRFCookie(writer, secure, issued.CSRFToken, issued.Session.AbsoluteExpiresAt, dependencies.Now())
}

func writeIssuedSession(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	issued identity.IssuedSession, extra map[string]any) bool {
	memberships, err := dependencies.Identity.ListMemberships(request.Context(), issued.Session.User.ID)
	if err != nil {
		if revokeErr := dependencies.Identity.RevokeSession(request.Context(), issued.Session,
			"login_response_failed", requestID(request)); revokeErr != nil {
			dependencies.Logger.Error("revoke incomplete login", "request_id", requestID(request), "error", revokeErr)
		}
		dependencies.Logger.Error("list login memberships", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "authentication_failed", "authentication could not be completed")
		return false
	}
	setAuthCookies(writer, dependencies, issued)
	payload := map[string]any{
		"authenticated": true, "user": issued.Session.User, "session": issued.Session,
		"memberships": memberships, "csrf_token": issued.CSRFToken,
	}
	for key, value := range extra {
		payload[key] = value
	}
	writeJSON(writer, http.StatusOK, payload)
	return true
}

func setCSRFCookie(writer http.ResponseWriter, secure bool, token string, expiresAt, now time.Time) {
	http.SetCookie(writer, &http.Cookie{
		Name: csrfCookieName(secure), Value: token, Path: "/", Secure: secure,
		HttpOnly: false, SameSite: http.SameSiteStrictMode, Expires: expiresAt, MaxAge: cookieMaxAge(now, expiresAt),
	})
}

func clearAuthCookies(writer http.ResponseWriter, secure bool) {
	for _, cookie := range []*http.Cookie{
		{Name: sessionCookieName(secure), HttpOnly: true},
		{Name: csrfCookieName(secure), HttpOnly: false},
	} {
		cookie.Value = ""
		cookie.Path = "/"
		cookie.Secure = secure
		cookie.SameSite = http.SameSiteStrictMode
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(1, 0).UTC()
		http.SetCookie(writer, cookie)
	}
}

func sessionCookieName(secure bool) string {
	if secure {
		return "__Host-carlina-session"
	}
	return "carlina-session"
}

func csrfCookieName(secure bool) string {
	if secure {
		return "__Host-carlina-csrf"
	}
	return "carlina-csrf"
}

func csrfCookieValue(request *http.Request, secure bool) string {
	cookie, err := request.Cookie(csrfCookieName(secure))
	if err != nil {
		return ""
	}
	return cookie.Value
}

func cookieMaxAge(now, expiresAt time.Time) int {
	seconds := int(expiresAt.Sub(now).Seconds())
	if seconds < 1 {
		return 1
	}
	return seconds
}

func clientLabel(request *http.Request) string {
	label := strings.TrimSpace(request.UserAgent())
	if len(label) > 200 {
		label = label[:200]
	}
	return label
}

func noStore(writer http.ResponseWriter) {
	writer.Header().Set("Cache-Control", "no-store")
}

func clearSecret(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func decodeExactInt64(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.ContainsAny(raw, ".eE") || bytes.Equal(raw, []byte("-0")) {
		return 0, false
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return value, err == nil
}
