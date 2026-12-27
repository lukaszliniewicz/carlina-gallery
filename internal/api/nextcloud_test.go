package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

func TestNextcloudLoginFlowKeepsProtocolSecretsOutOfAPI(t *testing.T) {
	t.Parallel()
	identityService := &stubIdentityService{}
	connectorService := &stubNextcloudService{start: nextcloud.FlowStart{
		Flow: identity.NextcloudFlow{ID: authTestUUID(7), Intent: identity.NextcloudFlowIntentLogin,
			LoginURL: "https://cloud.example.test/login/v2/flow", ExpiresAt: authTestNow.Add(20 * time.Minute)},
		BrowserSecret: authTestSecret(7),
	}}
	handler := nextcloudTestHandler(t, identityService, connectorService)
	request := anonymousJSONRequest(http.MethodPost, "/api/v1/connectors/nextcloud/flows", `{"intent":"login"}`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || connectorService.startSession != nil {
		t.Fatalf("status=%d session=%+v body=%s", response.Code, connectorService.startSession, response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, authTestSecret(7)) || !strings.Contains(body, `"intent":"login"`) ||
		strings.Contains(body, "poll_token") || strings.Contains(body, "poll_url") || strings.Contains(body, "app_password") {
		t.Fatalf("unexpected flow response: %s", body)
	}
}

func TestNextcloudLinkFlowRequiresSessionBoundCSRF(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	connectorService := &stubNextcloudService{start: nextcloud.FlowStart{
		Flow: identity.NextcloudFlow{ID: authTestUUID(7), Intent: identity.NextcloudFlowIntentLink,
			LoginURL: "https://cloud.example.test/login", ExpiresAt: authTestNow.Add(time.Minute)},
		BrowserSecret: authTestSecret(7),
	}}
	handler := nextcloudTestHandler(t, identityService, connectorService)
	withoutCSRF := authenticatedRequest(http.MethodPost, "/api/v1/connectors/nextcloud/flows", `{"intent":"link"}`, false)
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, withoutCSRF)
	if denied.Code != http.StatusForbidden || connectorService.startCalls != 0 {
		t.Fatalf("without CSRF status=%d starts=%d", denied.Code, connectorService.startCalls)
	}
	withCSRF := authenticatedRequest(http.MethodPost, "/api/v1/connectors/nextcloud/flows", `{"intent":"link"}`, true)
	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, withCSRF)
	if accepted.Code != http.StatusCreated || connectorService.startSession == nil ||
		connectorService.startSession.ID != identityService.session.ID {
		t.Fatalf("with CSRF status=%d session=%+v body=%s", accepted.Code, connectorService.startSession, accepted.Body.String())
	}
}

func TestNextcloudPollPendingAndExternalLogin(t *testing.T) {
	t.Parallel()
	t.Run("pending", func(t *testing.T) {
		identityService := &stubIdentityService{}
		connectorService := &stubNextcloudService{poll: nextcloud.PollResult{Pending: true}}
		handler := nextcloudTestHandler(t, identityService, connectorService)
		request := anonymousJSONRequest(http.MethodPost,
			"/api/v1/connectors/nextcloud/flows/"+authTestUUID(7)+"/poll",
			`{"browser_secret":"`+authTestSecret(7)+`"}`)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"state":"pending"`) ||
			connectorService.pollSession != nil {
			t.Fatalf("status=%d session=%+v body=%s", response.Code, connectorService.pollSession, response.Body.String())
		}
	})

	t.Run("completed login", func(t *testing.T) {
		identityService := &stubIdentityService{memberships: []identity.Membership{{LibraryID: authTestUUID(8), LibraryName: "Photos"}}}
		issued := identity.IssuedSession{
			Session: identity.Session{ID: authTestUUID(9), User: authTestUser(identity.SystemRoleUser),
				CreatedAt: authTestNow, LastSeenAt: authTestNow, IdleExpiresAt: authTestNow.Add(30 * time.Minute),
				AbsoluteExpiresAt: authTestNow.Add(24 * time.Hour)},
			Token: authTestSecret(9), CSRFToken: authTestSecret(10),
		}
		connectorService := &stubNextcloudService{poll: nextcloud.PollResult{
			Connector: identity.ConnectorAccount{ID: authTestUUID(10), Provider: "nextcloud", State: "active"}, Session: &issued,
		}}
		handler := nextcloudTestHandler(t, identityService, connectorService)
		request := anonymousJSONRequest(http.MethodPost,
			"/api/v1/connectors/nextcloud/flows/"+authTestUUID(7)+"/poll",
			`{"browser_secret":"`+authTestSecret(7)+`"}`)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"authenticated":true`) ||
			!strings.Contains(response.Body.String(), `"connector"`) || len(response.Result().Cookies()) != 2 {
			t.Fatalf("status=%d cookies=%v body=%s", response.Code, response.Result().Cookies(), response.Body.String())
		}
	})
}

func TestNextcloudFlowCancellationBindsBrowserSecretAndSession(t *testing.T) {
	t.Parallel()
	t.Run("anonymous login flow", func(t *testing.T) {
		identityService := &stubIdentityService{}
		connectorService := &stubNextcloudService{}
		handler := nextcloudTestHandler(t, identityService, connectorService)
		request := anonymousJSONRequest(http.MethodDelete,
			"/api/v1/connectors/nextcloud/flows/"+authTestUUID(7),
			`{"browser_secret":"`+authTestSecret(7)+`"}`)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || connectorService.cancelCalls != 1 ||
			connectorService.cancelSession != nil || connectorService.cancelFlowID != authTestUUID(7) ||
			connectorService.cancelSecret != authTestSecret(7) {
			t.Fatalf("status=%d calls=%d session=%+v flow=%q secret_match=%t body=%s",
				response.Code, connectorService.cancelCalls, connectorService.cancelSession,
				connectorService.cancelFlowID, connectorService.cancelSecret == authTestSecret(7), response.Body.String())
		}
	})

	t.Run("linked flow requires CSRF", func(t *testing.T) {
		identityService := authenticatedStub(identity.SystemRoleUser)
		connectorService := &stubNextcloudService{cancelRequireSession: true}
		handler := nextcloudTestHandler(t, identityService, connectorService)
		path := "/api/v1/connectors/nextcloud/flows/" + authTestUUID(7)
		body := `{"browser_secret":"` + authTestSecret(7) + `"}`

		denied := httptest.NewRecorder()
		handler.ServeHTTP(denied, authenticatedRequest(http.MethodDelete, path, body, false))
		if denied.Code != http.StatusForbidden || connectorService.cancelCalls != 1 || connectorService.cancelSession != nil {
			t.Fatalf("without CSRF status=%d calls=%d", denied.Code, connectorService.cancelCalls)
		}

		accepted := httptest.NewRecorder()
		handler.ServeHTTP(accepted, authenticatedRequest(http.MethodDelete, path, body, true))
		if accepted.Code != http.StatusNoContent || connectorService.cancelCalls != 2 ||
			connectorService.cancelSession == nil || connectorService.cancelSession.ID != identityService.session.ID {
			t.Fatalf("with CSRF status=%d calls=%d session=%+v body=%s",
				accepted.Code, connectorService.cancelCalls, connectorService.cancelSession, accepted.Body.String())
		}
	})

	t.Run("new session can cancel an anonymous login flow", func(t *testing.T) {
		identityService := authenticatedStub(identity.SystemRoleUser)
		connectorService := &stubNextcloudService{}
		handler := nextcloudTestHandler(t, identityService, connectorService)
		request := authenticatedRequest(http.MethodDelete,
			"/api/v1/connectors/nextcloud/flows/"+authTestUUID(7),
			`{"browser_secret":"`+authTestSecret(7)+`"}`, false)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || connectorService.cancelCalls != 1 || connectorService.cancelSession != nil {
			t.Fatalf("status=%d calls=%d session=%+v body=%s",
				response.Code, connectorService.cancelCalls, connectorService.cancelSession, response.Body.String())
		}
	})
}

func TestNextcloudFlowErrorsAndDisconnectAreExplicit(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	connectorService := &stubNextcloudService{pollErr: identity.ErrUnlinkedIdentity,
		disconnect: nextcloud.DisconnectResult{RemoteCleanupPending: true}}
	handler := nextcloudTestHandler(t, identityService, connectorService)

	poll := authenticatedRequest(http.MethodPost,
		"/api/v1/connectors/nextcloud/flows/"+authTestUUID(7)+"/poll",
		`{"browser_secret":"`+authTestSecret(7)+`"}`, true)
	pollResponse := httptest.NewRecorder()
	handler.ServeHTTP(pollResponse, poll)
	if pollResponse.Code != http.StatusConflict || !strings.Contains(pollResponse.Body.String(), "nextcloud_identity_not_linked") {
		t.Fatalf("poll status=%d body=%s", pollResponse.Code, pollResponse.Body.String())
	}

	for err, want := range map[error]string{
		nextcloudsettings.ErrSwitchedOff: "nextcloud_unavailable",
		nextcloudsettings.ErrChanged:     "nextcloud_address_changed",
	} {
		connectorService.startErr = err
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/connectors/nextcloud/flows", `{"intent":"link"}`, true))
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("start after %q: status=%d body=%s, want %s", err, response.Code, response.Body, want)
		}
	}

	disconnect := authenticatedRequest(http.MethodDelete, "/api/v1/connectors/nextcloud/"+authTestUUID(10), "", true)
	disconnectResponse := httptest.NewRecorder()
	handler.ServeHTTP(disconnectResponse, disconnect)
	if disconnectResponse.Code != http.StatusOK || !strings.Contains(disconnectResponse.Body.String(), `"remote_cleanup_pending":true`) ||
		connectorService.disconnectSession.ID != identityService.session.ID {
		t.Fatalf("disconnect status=%d body=%s", disconnectResponse.Code, disconnectResponse.Body.String())
	}
}

type stubNextcloudService struct {
	start                nextcloud.FlowStart
	startErr             error
	poll                 nextcloud.PollResult
	pollErr              error
	cancelErr            error
	cancelRequireSession bool
	connectors           []identity.ConnectorAccount
	disconnect           nextcloud.DisconnectResult
	disconnectErr        error
	startSession         *identity.Session
	pollSession          *identity.Session
	cancelSession        *identity.Session
	cancelFlowID         string
	cancelSecret         string
	disconnectSession    identity.Session
	startCalls           int
	cancelCalls          int
	version              string
	testErr              error
	tested               nextcloudsettings.Server
}

func (service *stubNextcloudService) StartFlow(_ context.Context, session *identity.Session, _ string) (nextcloud.FlowStart, error) {
	service.startCalls++
	service.startSession = session
	return service.start, service.startErr
}

func (service *stubNextcloudService) PollFlow(_ context.Context, session *identity.Session, _, _, _, _ string) (nextcloud.PollResult, error) {
	service.pollSession = session
	return service.poll, service.pollErr
}

func (service *stubNextcloudService) CancelFlow(_ context.Context, session *identity.Session, flowID,
	browserSecret, _ string) error {
	service.cancelCalls++
	service.cancelSession = session
	service.cancelFlowID = flowID
	service.cancelSecret = browserSecret
	if service.cancelRequireSession && session == nil {
		return identity.ErrForbidden
	}
	return service.cancelErr
}

func (service *stubNextcloudService) ListConnectors(context.Context, string) ([]identity.ConnectorAccount, error) {
	return service.connectors, nil
}

func (service *stubNextcloudService) Disconnect(_ context.Context, session identity.Session, _, _ string) (nextcloud.DisconnectResult, error) {
	service.disconnectSession = session
	return service.disconnect, service.disconnectErr
}

func (service *stubNextcloudService) TestServer(_ context.Context, server nextcloudsettings.Server) (string, error) {
	service.tested = server
	return service.version, service.testErr
}

func nextcloudTestHandler(t *testing.T, identityService identity.Service, connectorService nextcloud.Service) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test",
			AuthCookieSecure: false},
		Identity: identityService, Nextcloud: connectorService,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}

func anonymousJSONRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, "https://gallery.example.test"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://gallery.example.test")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	return request
}
