package api

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubImportSettings struct {
	limits importsettings.Limits
	saves  int
	err    error
}

func (stub *stubImportSettings) Limits(context.Context) (importsettings.Limits, error) {
	return stub.limits, stub.err
}

func (stub *stubImportSettings) SaveLimits(_ context.Context, _ settings.Actor, limits importsettings.Limits) (importsettings.Limits, error) {
	limits.Pace = cmp.Or(limits.Pace, stub.limits.Pace)
	if err := limits.Validate(); err != nil {
		return limits, err
	}
	stub.saves++
	stub.limits = limits
	return limits, nil
}

func TestAnAdministratorChoosesTheLimitsForImporting(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/admin/settings/importing"
	const body = `{"largest_file_bytes":1048576,"temporary_space_bytes":2097152,"rescan_minutes":60}`
	service := &stubImportSettings{limits: importsettings.Default()}
	handler := func(role string) http.Handler {
		return New(Dependencies{Identity: authenticatedStub(role), ImportSettings: service,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	}
	admin, member := handler(identity.SystemRoleAdmin), handler(identity.SystemRoleUser)

	for _, test := range []struct {
		name    string
		handler http.Handler
		request *http.Request
		want    int
		answer  string
	}{
		{"signed out", admin, httptest.NewRequest(http.MethodGet, path, nil), http.StatusUnauthorized, ""},
		{"read by a member", member, authenticatedRequest(http.MethodGet, path, "", false), http.StatusForbidden, ""},
		{"saved by a member", member, authenticatedRequest(http.MethodPut, path, body, true), http.StatusForbidden, ""},
		{"saved without the CSRF token", admin, authenticatedRequest(http.MethodPut, path, body, false), http.StatusForbidden, ""},
		{"unknown field", admin, authenticatedRequest(http.MethodPut, path, `{"largest_file":1}`, true), http.StatusBadRequest, ""},
		{"out of range", admin, authenticatedRequest(http.MethodPut, path,
			`{"largest_file_bytes":1048576,"temporary_space_bytes":1048575,"rescan_minutes":60}`, true),
			http.StatusBadRequest, "invalid_import_limits"},
		{"defaults", admin, authenticatedRequest(http.MethodGet, path, "", false), http.StatusOK,
			`"largest_file_bytes":2147483648,"temporary_space_bytes":4294967296,"rescan_minutes":15`},
		{"unknown pace", admin, authenticatedRequest(http.MethodPut, path, strings.Replace(body, "}", `,"pace":"slow"}`, 1), true),
			http.StatusBadRequest, "invalid_import_limits"},
		{"the computer is not a setting", admin, authenticatedRequest(http.MethodPut, path, strings.Replace(body, "}", `,"computer":{}}`, 1), true),
			http.StatusBadRequest, ""},
		{"saved", admin, authenticatedRequest(http.MethodPut, path, body, true), http.StatusOK, `"rescan_minutes":60,"pace":"full","computer":{"processors":`},
		{"read again", admin, authenticatedRequest(http.MethodGet, path, "", false), http.StatusOK, `"largest_file_bytes":1048576`},
	} {
		response := httptest.NewRecorder()
		test.handler.ServeHTTP(response, test.request)
		if response.Code != test.want || !strings.Contains(response.Body.String(), test.answer) {
			t.Errorf("%s: status=%d body=%s, want %d with %q", test.name, response.Code, response.Body.String(), test.want, test.answer)
		}
	}
	if service.saves != 1 {
		t.Fatalf("%d saves, want one", service.saves)
	}
}

func TestUploadsGoByTheLimitSavedNow(t *testing.T) {
	t.Parallel()
	limits := &stubImportSettings{limits: importsettings.Default()}
	uploads := &stubUploadService{}
	handler := New(Dependencies{Config: config.Config{BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1},
		Identity: authenticatedStub(identity.SystemRoleUser), Uploads: uploads, ImportSettings: limits})
	for _, test := range []struct {
		largest int64
		want    int
	}{{8, http.StatusAccepted}, {4, http.StatusRequestEntityTooLarge}, {5, http.StatusAccepted}} {
		limits.limits.LargestFileBytes = test.largest
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "12345", true))
		if response.Code != test.want {
			t.Errorf("largest file %d: status=%d body=%s, want %d", test.largest, response.Code, response.Body.String(), test.want)
		}
		listed := httptest.NewRecorder()
		handler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, "/api/v1/uploads/destinations", "", false))
		if want := fmt.Sprintf(`"max_bytes":%d`, test.largest); !strings.Contains(listed.Body.String(), want) {
			t.Errorf("destinations = %s, want %s", listed.Body.String(), want)
		}
	}
}
