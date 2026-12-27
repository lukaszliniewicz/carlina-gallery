package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// Bootstrap credentials are fixed-size opaque values. Keep the claim request
// markedly smaller than normal identity payloads: it is a one-field bearer
// exchange, not a general setup import surface.
const (
	maximumBootstrapClaimBodyBytes = 1 << 10
	maximumBootstrapAdminBodyBytes = maxIdentityBodyBytes
)

type bootstrapClaimRequest struct {
	Proof string `json:"proof"`
}

// String and GoString ensure accidental diagnostic formatting cannot print the
// operator-delivered proof.
func (bootstrapClaimRequest) String() string   { return "api.bootstrapClaimRequest(redacted)" }
func (bootstrapClaimRequest) GoString() string { return "api.bootstrapClaimRequest(redacted)" }

type bootstrapAdminRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Password    string `json:"password"`
}

// String and GoString ensure accidental diagnostic formatting cannot print a
// first-administrator password.
func (bootstrapAdminRequest) String() string   { return "api.bootstrapAdminRequest(redacted)" }
func (bootstrapAdminRequest) GoString() string { return "api.bootstrapAdminRequest(redacted)" }

type bootstrapStatusResponse struct {
	State     string     `json:"state"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func registerBootstrapRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/bootstrap/status", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.Bootstrap == nil {
			writeBootstrapUnavailableStatus(writer)
			return
		}

		status, err := dependencies.Bootstrap.BootstrapStatus(request.Context(), bootstrapCookieValue(request, dependencies.Config.AuthCookieSecure))
		if err != nil {
			switch {
			case errors.Is(err, identity.ErrAlreadyBootstrapped):
				clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
				writeBootstrapClosedStatus(writer)
			case errors.Is(err, identity.ErrBootstrapUnavailable):
				clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
				writeBootstrapUnavailableStatus(writer)
			default:
				// Do not attach the error: bootstrap failures can include database
				// details, while request material includes a bearer cookie.
				dependencies.Logger.Error("read bootstrap status", "request_id", requestID(request))
				writeBootstrapServiceUnavailable(writer, request)
			}
			return
		}

		switch status.State {
		case identity.BootstrapStateClaimed:
			if status.ExpiresAt == nil {
				writeBootstrapServiceUnavailable(writer, request)
				return
			}
			writeJSON(writer, http.StatusOK, bootstrapStatusResponse{State: string(identity.BootstrapStateClaimed), ExpiresAt: status.ExpiresAt})
		case identity.BootstrapStateClosed:
			clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
			writeBootstrapClosedStatus(writer)
		default:
			// The identity layer intentionally treats unknown, expired, consumed,
			// cross-wired, and attempt-exhausted credentials as indistinguishable.
			clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
			writeBootstrapUnavailableStatus(writer)
		}
	})

	mux.HandleFunc("POST /api/v1/bootstrap/claim", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.Bootstrap == nil {
			writeBootstrapServiceUnavailable(writer, request)
			return
		}
		if !allowBootstrapBodyOnlyRequest(writer, request) {
			return
		}
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return
		}
		var body bootstrapClaimRequest
		if !decodeBootstrapJSON(writer, request, maximumBootstrapClaimBodyBytes, &body) {
			return
		}
		defer body.clear()
		if !isBootstrapOpaqueSecret(body.Proof) {
			writeBootstrapUnavailable(writer, request)
			return
		}
		claim, err := dependencies.Bootstrap.ClaimBootstrapProof(request.Context(), body.Proof, requestID(request))
		if err != nil {
			writeBootstrapMutationError(writer, request, dependencies, "claim bootstrap proof", err)
			return
		}
		setBootstrapCookie(writer, dependencies, claim)
		writeJSON(writer, http.StatusCreated, bootstrapStatusResponse{State: string(identity.BootstrapStateClaimed), ExpiresAt: &claim.ExpiresAt})
	})

	mux.HandleFunc("POST /api/v1/bootstrap/administrator", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if dependencies.Bootstrap == nil || dependencies.Identity == nil {
			writeBootstrapServiceUnavailable(writer, request)
			return
		}
		if !allowBootstrapBodyOnlyRequest(writer, request) {
			return
		}
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return
		}
		var body bootstrapAdminRequest
		if !decodeBootstrapJSON(writer, request, maximumBootstrapAdminBodyBytes, &body) {
			return
		}
		input := body.input()
		defer wipeBootstrapInput(&input)
		cookie := bootstrapCookieValue(request, dependencies.Config.AuthCookieSecure)
		if !isBootstrapOpaqueSecret(cookie) {
			writeBootstrapUnavailable(writer, request)
			return
		}
		issued, err := dependencies.Bootstrap.CreateBootstrapAdmin(request.Context(), cookie, input, clientLabel(request), requestID(request))
		if err != nil {
			writeBootstrapMutationError(writer, request, dependencies, "create bootstrap administrator", err)
			return
		}
		// Successful creation consumes the bootstrap session before it returns.
		// Clear it even if the subsequent normal-session projection fails.
		clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
		writeIssuedSession(writer, request, dependencies, issued, nil)
	})
}

func allowBootstrapBodyOnlyRequest(writer http.ResponseWriter, request *http.Request) bool {
	if request.URL.RawQuery == "" {
		return true
	}
	writeError(writer, request, http.StatusBadRequest, "invalid_bootstrap_request", "bootstrap input must be sent in the request body")
	return false
}

func (request *bootstrapClaimRequest) clear() {
	if request == nil {
		return
	}
	request.Proof = ""
}

func (request *bootstrapAdminRequest) input() identity.BootstrapInput {
	if request == nil {
		return identity.BootstrapInput{}
	}
	input := identity.BootstrapInput{
		Username: request.Username, DisplayName: request.DisplayName, Email: request.Email, Password: []byte(request.Password),
	}
	request.Username = ""
	request.DisplayName = ""
	request.Email = ""
	request.Password = ""
	return input
}

func wipeBootstrapInput(input *identity.BootstrapInput) {
	if input == nil {
		return
	}
	clearSecret(input.Password)
	input.Password = nil
	input.Username = ""
	input.DisplayName = ""
	input.Email = ""
}

func decodeBootstrapJSON(writer http.ResponseWriter, request *http.Request, maximumBytes int64, target any) bool {
	if request.ContentLength > maximumBytes {
		writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumBytes)
	raw, err := io.ReadAll(request.Body)
	defer clearSecret(raw)
	if err != nil {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return false
		}
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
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

func isBootstrapOpaqueSecret(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return false
	}
	defer clearSecret(decoded)
	return len(decoded) == 32
}

func writeBootstrapUnavailableStatus(writer http.ResponseWriter) {
	writeJSON(writer, http.StatusOK, bootstrapStatusResponse{State: "unavailable"})
}

func writeBootstrapClosedStatus(writer http.ResponseWriter) {
	writeJSON(writer, http.StatusOK, bootstrapStatusResponse{State: string(identity.BootstrapStateClosed)})
}

func writeBootstrapUnavailable(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusConflict, "bootstrap_unavailable", "bootstrap is unavailable")
}

func writeBootstrapServiceUnavailable(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Retry-After", "5")
	writeError(writer, request, http.StatusServiceUnavailable, "bootstrap_unavailable", "bootstrap is unavailable")
}

func writeBootstrapMutationError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, identity.ErrBootstrapUnavailable), errors.Is(err, identity.ErrAlreadyBootstrapped):
		clearBootstrapCookie(writer, dependencies.Config.AuthCookieSecure)
		writeBootstrapUnavailable(writer, request)
	case errors.Is(err, identity.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_bootstrap_input", "the administrator details are invalid")
	default:
		// The request body may contain an operator proof or administrator password.
		// Do not attach backend errors to logs or responses from this surface.
		dependencies.Logger.Error(operation, "request_id", requestID(request))
		writeBootstrapServiceUnavailable(writer, request)
	}
}

func setBootstrapCookie(writer http.ResponseWriter, dependencies Dependencies, claim identity.BootstrapClaim) {
	secure := dependencies.Config.AuthCookieSecure
	http.SetCookie(writer, &http.Cookie{
		Name: bootstrapCookieName(secure), Value: claim.Cookie, Path: "/", Secure: secure,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: claim.ExpiresAt, MaxAge: cookieMaxAge(dependencies.Now(), claim.ExpiresAt),
	})
}

func clearBootstrapCookie(writer http.ResponseWriter, secure bool) {
	http.SetCookie(writer, &http.Cookie{
		Name: bootstrapCookieName(secure), Value: "", Path: "/", Secure: secure,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1, Expires: time.Unix(1, 0).UTC(),
	})
}

func bootstrapCookieName(secure bool) string {
	if secure {
		return "__Host-carlina-bootstrap"
	}
	return "carlina-bootstrap"
}

func bootstrapCookieValue(request *http.Request, secure bool) string {
	cookie, err := request.Cookie(bootstrapCookieName(secure))
	if err != nil {
		return ""
	}
	return cookie.Value
}
