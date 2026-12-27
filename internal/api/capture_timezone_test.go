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

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestCaptureTimezoneRoutesRequireSessionCSRFAndExactBody(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	service := &stubCaptureTimezoneService{status: capturetime.Status{Generation: 3, Active: &capturetime.Policy{Generation: 3}}}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: identityService, CaptureTimezone: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/libraries/" + authTestUUID(10) + "/capture-timezone"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.statusCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.statusCalls)
	}

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, path, "", false))
	if status.Code != http.StatusOK || service.statusCalls != 1 || service.libraryID != authTestUUID(10) ||
		service.actor.UserID != identityService.session.User.ID || service.actor.SessionID != identityService.session.ID ||
		service.actor.CSRFHash != identityService.session.CSRFHash || service.actor.RequestID == "" {
		t.Fatalf("status=%d calls=%d actor=%+v library=%q body=%s", status.Code, service.statusCalls, service.actor, service.libraryID, status.Body.String())
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPut, path, `{"timezone":null,"expected_generation":3}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.updateCalls != 0 {
		t.Fatalf("missing CSRF status=%d calls=%d", withoutCSRF.Code, service.updateCalls)
	}

	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, authenticatedRequest(http.MethodPut, path, `{"timezone":"Europe/Warsaw","expected_generation":3}`, true))
	if accepted.Code != http.StatusOK || service.updateCalls != 1 || service.input.Timezone == nil ||
		*service.input.Timezone != "Europe/Warsaw" || service.input.ExpectedGeneration != 3 ||
		service.actor.RequestID == "" || !strings.Contains(accepted.Body.String(), `"generation":3`) {
		t.Fatalf("accepted status=%d calls=%d input=%+v actor=%+v body=%s", accepted.Code, service.updateCalls, service.input, service.actor, accepted.Body.String())
	}

	for _, body := range []string{
		`{}`, `{"timezone":"UTC"}`, `{"timezone":null,"expected_generation":1,"extra":true}`,
		`{"timezone":null,"timezone":"UTC","expected_generation":1}`,
		`{"timezone":42,"expected_generation":1}`, `{"timezone":null,"expected_generation":1.0}`,
		`{"timezone":null,"expected_generation":-1}`, `{"timezone":null,"expected_generation":1} trailing`,
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, authenticatedRequest(http.MethodPut, path, body, true))
		if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `"code":"invalid_capture_timezone_input"`) {
			t.Errorf("body %s status=%d body=%s", body, invalid.Code, invalid.Body.String())
		}
	}
	if service.updateCalls != 1 {
		t.Fatalf("invalid bodies reached service %d times", service.updateCalls)
	}
}

func TestCaptureTimezoneOptionsRouteIsOwnerSessionFencedAndValueSafe(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	service := &stubCaptureTimezoneService{options: capturetime.TimezoneOptions{
		TZDataVersion: "2026a", Timezones: []string{"Europe/Warsaw", "UTC"},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CaptureTimezone: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/libraries/" + authTestUUID(10) + "/capture-timezone/options"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.optionsCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.optionsCalls)
	}

	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, authenticatedRequest(http.MethodGet, path+"?unexpected=1", "", false))
	if invalid.Code != http.StatusBadRequest || service.optionsCalls != 0 {
		t.Fatalf("invalid status=%d calls=%d", invalid.Code, service.optionsCalls)
	}
	withBody := httptest.NewRecorder()
	handler.ServeHTTP(withBody, authenticatedRequest(http.MethodGet, path, `{}`, false))
	if withBody.Code != http.StatusBadRequest || service.optionsCalls != 0 {
		t.Fatalf("body status=%d calls=%d", withBody.Code, service.optionsCalls)
	}
	unknownLength := authenticatedRequest(http.MethodGet, path, "", false)
	unknownLength.Body = io.NopCloser(strings.NewReader(`{}`))
	unknownLength.ContentLength = -1
	unknownLength.TransferEncoding = nil
	unknownLengthResponse := httptest.NewRecorder()
	handler.ServeHTTP(unknownLengthResponse, unknownLength)
	if unknownLengthResponse.Code != http.StatusBadRequest || service.optionsCalls != 0 {
		t.Fatalf("unknown-length status=%d calls=%d", unknownLengthResponse.Code, service.optionsCalls)
	}

	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, authenticatedRequest(http.MethodGet, path, "", false))
	if accepted.Code != http.StatusOK || service.optionsCalls != 1 || service.libraryID != authTestUUID(10) ||
		service.actor.UserID != identityService.session.User.ID || service.actor.SessionID != identityService.session.ID ||
		service.actor.CSRFHash != identityService.session.CSRFHash || service.actor.RequestID == "" ||
		!strings.Contains(accepted.Body.String(), `"timezones":["Europe/Warsaw","UTC"]`) ||
		strings.Contains(accepted.Body.String(), "zoneinfo") {
		t.Fatalf("accepted status=%d calls=%d actor=%+v body=%s", accepted.Code, service.optionsCalls, service.actor, accepted.Body.String())
	}
}

func TestCaptureTimezoneRouteErrorsAreClosed(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/libraries/" + authTestUUID(10) + "/capture-timezone"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "forbidden", err: capturetime.ErrAccessDenied, want: http.StatusForbidden, code: "capture_timezone_forbidden"},
		{name: "conflict", err: capturetime.ErrGeneration, want: http.StatusConflict, code: "capture_timezone_conflict"},
		{name: "unavailable", err: capturetime.ErrTZDataDrift, want: http.StatusServiceUnavailable, code: "capture_timezone_unavailable"},
		{name: "redacted internal", err: errors.New("host path /private/zoneinfo leaked"), want: http.StatusInternalServerError, code: "capture_timezone_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubCaptureTimezoneService{updateErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CaptureTimezone: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, path, `{"timezone":null,"expected_generation":0}`, true))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) ||
				strings.Contains(response.Body.String(), "private/zoneinfo") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestCaptureTimezoneControlRoutesAreBodylessAndCSRFProtected(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubCaptureTimezoneService{status: capturetime.Status{Generation: 4}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CaptureTimezone: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	base := "/api/v1/libraries/" + authTestUUID(10) + "/capture-timezone"

	for _, test := range []struct {
		name  string
		path  string
		calls *int
	}{
		{name: "cancel", path: base + "/cancel", calls: &service.cancelCalls},
		{name: "retry", path: base + "/retry", calls: &service.retryCalls},
	} {
		t.Run(test.name, func(t *testing.T) {
			missingCSRF := httptest.NewRecorder()
			handler.ServeHTTP(missingCSRF, authenticatedRequest(http.MethodPost, test.path, "", false))
			if missingCSRF.Code != http.StatusForbidden || *test.calls != 0 {
				t.Fatalf("missing CSRF status=%d calls=%d", missingCSRF.Code, *test.calls)
			}

			invalid := httptest.NewRecorder()
			handler.ServeHTTP(invalid, authenticatedRequest(http.MethodPost, test.path+"?unexpected=1", "", true))
			if invalid.Code != http.StatusBadRequest || *test.calls != 0 {
				t.Fatalf("non-bodyless status=%d calls=%d", invalid.Code, *test.calls)
			}

			accepted := httptest.NewRecorder()
			handler.ServeHTTP(accepted, authenticatedRequest(http.MethodPost, test.path, "", true))
			if accepted.Code != http.StatusOK || *test.calls != 1 || service.actor.RequestID == "" {
				t.Fatalf("accepted status=%d calls=%d actor=%+v body=%s", accepted.Code, *test.calls, service.actor, accepted.Body.String())
			}
		})
	}
}

type stubCaptureTimezoneService struct {
	options      capturetime.TimezoneOptions
	optionsErr   error
	status       capturetime.Status
	statusErr    error
	updateErr    error
	cancelErr    error
	retryErr     error
	actor        capturetime.Actor
	libraryID    string
	input        capturetime.UpdateInput
	statusCalls  int
	optionsCalls int
	updateCalls  int
	cancelCalls  int
	retryCalls   int
}

func (service *stubCaptureTimezoneService) Options(_ context.Context, actor capturetime.Actor, libraryID string) (capturetime.TimezoneOptions, error) {
	service.optionsCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.options, service.optionsErr
}

func (service *stubCaptureTimezoneService) Status(_ context.Context, actor capturetime.Actor, libraryID string) (capturetime.Status, error) {
	service.statusCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.status, service.statusErr
}

func (service *stubCaptureTimezoneService) Update(_ context.Context, actor capturetime.Actor, libraryID string, input capturetime.UpdateInput) (capturetime.Status, error) {
	service.updateCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.updateErr
}

func (service *stubCaptureTimezoneService) Cancel(_ context.Context, actor capturetime.Actor, libraryID string) (capturetime.Status, error) {
	service.cancelCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.status, service.cancelErr
}

func (service *stubCaptureTimezoneService) Retry(_ context.Context, actor capturetime.Actor, libraryID string) (capturetime.Status, error) {
	service.retryCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.status, service.retryErr
}
