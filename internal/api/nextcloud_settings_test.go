package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubNextcloudSettings struct {
	server  nextcloudsettings.Server
	readErr error
	saveErr error
	actor   settings.Actor
	saves   int
}

func (stub *stubNextcloudSettings) Server(context.Context) (nextcloudsettings.Server, error) {
	return stub.server, stub.readErr
}

func (stub *stubNextcloudSettings) Accounts(context.Context) (int, error) { return 3, nil }

func (stub *stubNextcloudSettings) SaveServer(_ context.Context, actor settings.Actor, server nextcloudsettings.Server) (nextcloudsettings.Server, error) {
	if stub.saveErr != nil {
		return nextcloudsettings.Server{}, stub.saveErr
	}
	stub.saves++
	stub.actor, stub.server = actor, server
	return server, nil
}

func nextcloudSettingsHandler(t *testing.T, role string, service *stubNextcloudSettings, connectors *stubNextcloudService) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config: config.Config{WebDirectory: t.TempDir()}, Identity: authenticatedStub(role),
		Nextcloud: connectors, NextcloudSettings: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestAnAdministratorChoosesTheNextcloudServer(t *testing.T) {
	t.Parallel()
	const (
		path = "/api/v1/admin/settings/nextcloud"
		test = path + "/test"
		body = `{"url":" https://cloud.example.com ","own_network":true}`
	)
	service, connectors := &stubNextcloudSettings{}, &stubNextcloudService{version: "31.0.2"}
	admin := nextcloudSettingsHandler(t, identity.SystemRoleAdmin, service, connectors)
	member := nextcloudSettingsHandler(t, identity.SystemRoleUser, service, connectors)

	for _, refused := range []struct {
		name    string
		handler http.Handler
		request *http.Request
		want    int
	}{
		{"signed out", admin, httptest.NewRequest(http.MethodGet, path, nil), http.StatusUnauthorized},
		{"read by a member", member, authenticatedRequest(http.MethodGet, path, "", false), http.StatusForbidden},
		{"saved by a member", member, authenticatedRequest(http.MethodPut, path, body, true), http.StatusForbidden},
		{"tested by a member", member, authenticatedRequest(http.MethodPost, test, body, true), http.StatusForbidden},
		{"saved without the CSRF token", admin, authenticatedRequest(http.MethodPut, path, body, false), http.StatusForbidden},
		{"tested without the CSRF token", admin, authenticatedRequest(http.MethodPost, test, body, false), http.StatusForbidden},
		{"unknown field", admin, authenticatedRequest(http.MethodPut, path, `{"url":"","network":"public"}`, true), http.StatusBadRequest},
		{"unknown field in a test", admin, authenticatedRequest(http.MethodPost, test, `{"address":""}`, true), http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		refused.handler.ServeHTTP(response, refused.request)
		if response.Code != refused.want || service.saves != 0 || connectors.tested.URL != "" {
			t.Errorf("%s: status=%d want=%d saves=%d tested=%+v", refused.name, response.Code, refused.want, service.saves, connectors.tested)
		}
	}

	const want = `{"url":"https://cloud.example.com","own_network":true,"plain_http":false,"accounts":3}`
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodPut, path, body, true), authenticatedRequest(http.MethodGet, path, "", false),
	} {
		response := httptest.NewRecorder()
		admin.ServeHTTP(response, request)
		if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: status=%d body=%s, want %s", request.Method, response.Code, response.Body, want)
		}
	}
	if service.saves != 1 || service.actor.UserID == "" || service.actor.SessionID == "" {
		t.Fatalf("%d saves by %+v", service.saves, service.actor)
	}

	for err, want := range map[error]string{
		nextcloudsettings.ErrInvalidAddress: "invalid_nextcloud_address",
		nextcloudsettings.ErrNotEncrypted:   "nextcloud_not_encrypted",
		identity.ErrNextcloudAddressInUse:   "nextcloud_address_in_use",
		settings.ErrForbidden:               "administrator_required",
		errors.New("no database"):           "nextcloud_settings_unavailable",
	} {
		service.saveErr = err
		response := httptest.NewRecorder()
		admin.ServeHTTP(response, authenticatedRequest(http.MethodPut, path, body, true))
		if response.Code < 400 || !strings.Contains(response.Body.String(), want) {
			t.Errorf("save after %q: status=%d body=%s, want %s", err, response.Code, response.Body, want)
		}
	}
}

func TestTheTestOfANextcloudServerSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	connectors := &stubNextcloudService{version: "31.0.2"}
	handler := nextcloudSettingsHandler(t, identity.SystemRoleAdmin, &stubNextcloudSettings{}, connectors)
	for _, test := range []struct {
		err        error
		ownNetwork string
		status     int
		want       string
	}{
		{nil, "false", http.StatusOK, `{"version":"31.0.2"}`},
		{safedial.ErrDialFailed, "false", http.StatusUnprocessableEntity, `"nextcloud_unreachable"`},
		{nextcloud.ErrCertificate, "false", http.StatusUnprocessableEntity, `"nextcloud_certificate"`},
		{safedial.ErrRefused, "false", http.StatusUnprocessableEntity, `"nextcloud_private_address"`},
		{safedial.ErrRefused, "true", http.StatusUnprocessableEntity, `"nextcloud_public_address"`},
		{nextcloud.ErrNotNextcloud, "false", http.StatusUnprocessableEntity, `"not_nextcloud"`},
		{nextcloud.ErrMaintenance, "false", http.StatusUnprocessableEntity, `"nextcloud_maintenance"`},
		{nextcloudsettings.ErrInvalidAddress, "false", http.StatusBadRequest, `"invalid_nextcloud_address"`},
		{nextcloudsettings.ErrNotEncrypted, "false", http.StatusBadRequest, `"nextcloud_not_encrypted"`},
	} {
		connectors.testErr = test.err
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/admin/settings/nextcloud/test",
			`{"url":"https://cloud.example.com","own_network":`+test.ownNetwork+`}`, true))
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.want) {
			t.Errorf("%v: status=%d body=%s, want %d %s", test.err, response.Code, response.Body, test.status, test.want)
		}
	}
}

func TestPublicConfigurationFollowsTheNextcloudSetting(t *testing.T) {
	t.Parallel()
	service := &stubNextcloudSettings{}
	handler := nextcloudSettingsHandler(t, identity.SystemRoleAdmin, service, &stubNextcloudService{})
	for _, test := range []struct {
		address string
		err     error
		want    string
	}{
		{"", nil, `"nextcloud_linking_enabled":false`},
		{"https://cloud.example.com", nil, `"nextcloud_linking_enabled":true`},
		{"https://cloud.example.com", errors.New("no database"), `"nextcloud_linking_enabled":false`},
	} {
		service.server.URL, service.readErr = test.address, test.err
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
			t.Errorf("address %q, error %v: status=%d, want %s", test.address, test.err, response.Code, test.want)
		}
	}
}
