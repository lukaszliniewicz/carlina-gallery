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

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestCaptureDateCorrectionRoutesDecodeExactCommandsAndFenceUnsafeWrites(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubCaptureDateCorrectionService{status: capturedate.Status{AssetID: authTestUUID(10), RevisionID: authTestUUID(11), History: []capturedate.Correction{}}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CaptureDate: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + authTestUUID(10) + "/capture-date-correction"

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, path, "", false))
	if status.Code != http.StatusOK || service.statusCalls != 1 || service.statusAssetID != authTestUUID(10) || status.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d calls=%d asset=%q headers=%v body=%s", status.Code, service.statusCalls, service.statusAssetID, status.Header(), status.Body.String())
	}

	missingCSRF := httptest.NewRecorder()
	request := authenticatedRequest(http.MethodPut, path, `{"revision_id":"`+authTestUUID(11)+`","expected_generation":0,"operation":"set","captured_local":"2026-08-20T12:34:56","offset_minutes":120}`, false)
	request.Header.Set("Idempotency-Key", "capture-date-one")
	handler.ServeHTTP(missingCSRF, request)
	if missingCSRF.Code != http.StatusForbidden || service.applyCalls != 0 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", missingCSRF.Code, service.applyCalls, missingCSRF.Body.String())
	}

	accepted := authenticatedRequest(http.MethodPut, path, `{"revision_id":"`+authTestUUID(11)+`","expected_generation":0,"operation":"set","captured_local":"2026-08-20T12:34:56","offset_minutes":120}`, true)
	accepted.Header.Set("Idempotency-Key", "capture-date-one")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, accepted)
	if response.Code != http.StatusOK || service.applyCalls != 1 || service.input.Operation != capturedate.OperationSet || service.input.CapturedLocal != "2026-08-20T12:34:56" || service.input.OffsetMinutes != 120 || service.input.IdempotencyKey != "capture-date-one" {
		t.Fatalf("accepted status=%d calls=%d input=%+v body=%s", response.Code, service.applyCalls, service.input, response.Body.String())
	}
	for _, configure := range []func(*http.Request){
		func(_ *http.Request) {},
		func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "capture-date-first")
			request.Header.Add("Idempotency-Key", "capture-date-second")
		},
	} {
		invalid := authenticatedRequest(http.MethodPut, path, `{"revision_id":"`+authTestUUID(11)+`","expected_generation":0,"operation":"clear"}`, true)
		configure(invalid)
		invalidResponse := httptest.NewRecorder()
		handler.ServeHTTP(invalidResponse, invalid)
		if invalidResponse.Code != http.StatusBadRequest {
			t.Errorf("invalid idempotency headers status=%d body=%s", invalidResponse.Code, invalidResponse.Body.String())
		}
	}

	for _, body := range []string{
		`{}`, `{"revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","captured_local":"2026-08-20T12:34:56"}`,
		`{"revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","captured_local":"2026-08-20T12:34:56","offset_minutes":120,"extra":true}`,
		`{"revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"clear","captured_local":"2026-08-20T12:34:56"}`,
		`{"revision_id":"` + authTestUUID(11) + `","expected_generation":0.0,"operation":"clear"}`,
	} {
		invalid := authenticatedRequest(http.MethodPut, path, body, true)
		invalid.Header.Set("Idempotency-Key", "capture-date-invalid")
		invalidResponse := httptest.NewRecorder()
		handler.ServeHTTP(invalidResponse, invalid)
		if invalidResponse.Code != http.StatusBadRequest || !strings.Contains(invalidResponse.Body.String(), `"code":"invalid_capture_date_correction_input"`) {
			t.Errorf("body=%s status=%d response=%s", body, invalidResponse.Code, invalidResponse.Body.String())
		}
	}
	if service.applyCalls != 1 {
		t.Fatalf("invalid commands reached service %d times", service.applyCalls)
	}
}

func TestCaptureDateCorrectionRouteMapsClosedErrors(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/gallery/assets/" + authTestUUID(10) + "/capture-date-correction"
	for _, test := range []struct {
		name string
		err  error
		code string
		want int
	}{
		{name: "forbidden", err: capturedate.ErrAccessDenied, code: "capture_date_correction_forbidden", want: http.StatusForbidden},
		{name: "not found", err: capturedate.ErrNotFound, code: "capture_date_correction_not_found", want: http.StatusNotFound},
		{name: "conflict", err: capturedate.ErrGeneration, code: "capture_date_correction_conflict", want: http.StatusConflict},
		{name: "replay", err: capturedate.ErrReplayConflict, code: "capture_date_correction_conflict", want: http.StatusConflict},
		{name: "internal", err: errors.New("private source path /srv/photos leaked"), code: "capture_date_correction_failed", want: http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubCaptureDateCorrectionService{applyErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CaptureDate: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := authenticatedRequest(http.MethodPut, path, `{"revision_id":"`+authTestUUID(11)+`","expected_generation":0,"operation":"clear"}`, true)
			request.Header.Set("Idempotency-Key", "capture-date-error")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubCaptureDateCorrectionService struct {
	status        capturedate.Status
	statusErr     error
	applyErr      error
	statusCalls   int
	applyCalls    int
	statusAssetID string
	actor         capturedate.Actor
	input         capturedate.Input
}

func (service *stubCaptureDateCorrectionService) Status(_ context.Context, actor capturedate.Actor, assetID string) (capturedate.Status, error) {
	service.statusCalls++
	service.actor, service.statusAssetID = actor, assetID
	return service.status, service.statusErr
}

func (service *stubCaptureDateCorrectionService) Apply(_ context.Context, actor capturedate.Actor, input capturedate.Input) (capturedate.Status, error) {
	service.applyCalls++
	service.actor, service.input = actor, input
	return service.status, service.applyErr
}
