package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubMapSettings struct {
	chosen mapsettings.Map
	err    error
	actor  settings.Actor
	saves  int
}

func (stub *stubMapSettings) Map(context.Context) (mapsettings.Map, error) {
	return stub.chosen, stub.err
}

func (stub *stubMapSettings) SaveMap(_ context.Context, actor settings.Actor, chosen mapsettings.Map) error {
	if err := chosen.Validate(); err != nil {
		return err
	}
	stub.saves++
	stub.actor, stub.chosen = actor, chosen
	return stub.err
}

func mapSettingsHandler(t *testing.T, role string, service MapSettings) http.Handler {
	t.Helper()
	web := t.TempDir()
	for _, name := range []string{"index.html", "vendor/worker.mjs", "_app/immutable/app.js"} {
		if err := os.MkdirAll(filepath.Join(web, filepath.Dir(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(web, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return New(Dependencies{
		Config: config.Config{WebDirectory: web}, Identity: authenticatedStub(role), MapSettings: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestAnAdministratorChoosesTheMap(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/admin/settings/map"
	const body = `{"style_url":" https://maps.example.org/style.json "}`
	service := &stubMapSettings{}
	handler := mapSettingsHandler(t, identity.SystemRoleAdmin, service)
	member := mapSettingsHandler(t, identity.SystemRoleUser, service)

	for _, test := range []struct {
		name    string
		handler http.Handler
		request *http.Request
		want    int
	}{
		{"signed out", handler, httptest.NewRequest(http.MethodGet, path, nil), http.StatusUnauthorized},
		{"read by a member", member, authenticatedRequest(http.MethodGet, path, "", false), http.StatusForbidden},
		{"saved by a member", member, authenticatedRequest(http.MethodPut, path, body, true), http.StatusForbidden},
		{"saved without the CSRF token", handler, authenticatedRequest(http.MethodPut, path, body, false), http.StatusForbidden},
		{"unknown field", handler, authenticatedRequest(http.MethodPut, path, `{"style":"/a"}`, true), http.StatusBadRequest},
		{"unusable address", handler, authenticatedRequest(http.MethodPut, path, `{"style_url":"maps.example.org"}`, true), http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		test.handler.ServeHTTP(response, test.request)
		if response.Code != test.want || service.saves != 0 {
			t.Errorf("%s: status=%d want=%d saves=%d body=%s", test.name, response.Code, test.want, service.saves, response.Body)
		}
	}

	saved := httptest.NewRecorder()
	handler.ServeHTTP(saved, authenticatedRequest(http.MethodPut, path, body, true))
	if saved.Code != http.StatusOK || service.saves != 1 || service.actor.UserID == "" || service.actor.SessionID == "" ||
		!strings.Contains(saved.Body.String(), `"style_url":"https://maps.example.org/style.json"`) {
		t.Fatalf("save status=%d actor=%+v body=%s", saved.Code, service.actor, saved.Body)
	}

	read := httptest.NewRecorder()
	member.ServeHTTP(read, authenticatedRequest(http.MethodGet, "/api/v1/maps/config", "", false))
	if read.Code != http.StatusOK || read.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(read.Body.String(), `"style_url":"https://maps.example.org/style.json"`) {
		t.Fatalf("map for a member status=%d body=%s", read.Code, read.Body)
	}
}

func TestTheBrowserMayOnlyReachTheChosenMapServer(t *testing.T) {
	t.Parallel()
	service := &stubMapSettings{}
	handler := mapSettingsHandler(t, identity.SystemRoleAdmin, service)
	policy := func(path string) string {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response.Header().Get("Content-Security-Policy")
	}

	service.chosen.StyleURL = "https://maps.example.org/style.json"
	for _, path := range []string{"/", "/places", "/vendor/worker.mjs"} {
		if got := policy(path); !strings.HasSuffix(got, "; connect-src 'self' https://maps.example.org") {
			t.Errorf("policy of %s = %q", path, got)
		}
	}
	service.chosen.StyleURL = "/maps/style.json"
	if got := policy("/"); !strings.HasSuffix(got, "; connect-src 'self'") {
		t.Errorf("policy with a map on this server = %q", got)
	}
	service.chosen.StyleURL, service.err = "https://maps.example.org/style.json", errors.New("no database")
	if got := policy("/"); !strings.HasSuffix(got, "; connect-src 'self'") {
		t.Errorf("policy without a database = %q", got)
	}
}
