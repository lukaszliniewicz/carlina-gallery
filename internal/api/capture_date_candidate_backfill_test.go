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

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestCandidateBackfillRoutesRequireSessionCSRFExactInputAndIdempotency(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	service := &stubCandidateBackfillService{status: catalog.CandidateBackfillStatus{Generation: 3, CursorEpoch: 2}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CandidateBackfill: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	base := "/api/v1/libraries/" + authTestUUID(10) + "/capture-date-candidate-backfill"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, base, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.statusCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.statusCalls)
	}

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, base, "", false))
	if status.Code != http.StatusOK || service.statusCalls != 1 || service.libraryID != authTestUUID(10) ||
		service.actor.UserID != identityService.session.User.ID || service.actor.SessionID != identityService.session.ID ||
		service.actor.CSRFHash != identityService.session.CSRFHash || service.actor.RequestID == "" ||
		status.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d calls=%d actor=%+v library=%q body=%s", status.Code, service.statusCalls, service.actor, service.libraryID, status.Body.String())
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, base+"/start", `{"expected_generation":3}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.startCalls != 0 {
		t.Fatalf("missing CSRF status=%d calls=%d", withoutCSRF.Code, service.startCalls)
	}

	accepted := authenticatedRequest(http.MethodPost, base+"/start", `{"expected_generation":3}`, true)
	accepted.Header.Set("Idempotency-Key", "candidate-backfill-one")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, accepted)
	if response.Code != http.StatusOK || service.startCalls != 1 || service.input.ExpectedGeneration != 3 ||
		service.input.IdempotencyKey != "candidate-backfill-one" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("accepted status=%d calls=%d input=%+v body=%s", response.Code, service.startCalls, service.input, response.Body.String())
	}

	for _, test := range []struct {
		name  string
		body  string
		key   []string
		query string
	}{
		{name: "unknown field", body: `{"expected_generation":3,"extra":true}`, key: []string{"candidate-backfill-invalid"}},
		{name: "duplicate field", body: `{"expected_generation":3,"expected_generation":4}`, key: []string{"candidate-backfill-invalid"}},
		{name: "fraction", body: `{"expected_generation":3.0}`, key: []string{"candidate-backfill-invalid"}},
		{name: "negative", body: `{"expected_generation":-1}`, key: []string{"candidate-backfill-invalid"}},
		{name: "missing key", body: `{"expected_generation":3}`},
		{name: "duplicate key header", body: `{"expected_generation":3}`, key: []string{"first", "second"}},
		{name: "query", body: `{"expected_generation":3}`, key: []string{"candidate-backfill-invalid"}, query: "?unexpected=1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, base+"/cancel"+test.query, test.body, true)
			for _, key := range test.key {
				request.Header.Add("Idempotency-Key", key)
			}
			invalid := httptest.NewRecorder()
			handler.ServeHTTP(invalid, request)
			if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `"code":"invalid_capture_date_candidate_backfill_input"`) {
				t.Fatalf("status=%d body=%s", invalid.Code, invalid.Body.String())
			}
		})
	}
	if service.cancelCalls != 0 {
		t.Fatalf("invalid requests reached cancel service %d times", service.cancelCalls)
	}
}

func TestCandidateBackfillRoutesMapClosedErrorsAndControlBodies(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	base := "/api/v1/libraries/" + authTestUUID(10) + "/capture-date-candidate-backfill"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "forbidden", err: catalog.ErrCandidateBackfillAccessDenied, want: http.StatusForbidden, code: "capture_date_candidate_backfill_forbidden"},
		{name: "generation", err: catalog.ErrCandidateBackfillGeneration, want: http.StatusConflict, code: "capture_date_candidate_backfill_conflict"},
		{name: "no run", err: catalog.ErrCandidateBackfillNoRun, want: http.StatusConflict, code: "capture_date_candidate_backfill_conflict"},
		{name: "replay", err: catalog.ErrCandidateBackfillReplay, want: http.StatusConflict, code: "capture_date_candidate_backfill_conflict"},
		{name: "internal", err: errors.New("private source path /srv/photos leaked"), want: http.StatusInternalServerError, code: "capture_date_candidate_backfill_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubCandidateBackfillService{startErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CandidateBackfill: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := authenticatedRequest(http.MethodPost, base+"/start", `{"expected_generation":0}`, true)
			request.Header.Set("Idempotency-Key", "candidate-backfill-error")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) ||
				strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}

	service := &stubCandidateBackfillService{status: catalog.CandidateBackfillStatus{Generation: 4}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CandidateBackfill: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, action := range []string{"cancel", "retry"} {
		request := authenticatedRequest(http.MethodPost, base+"/"+action, `{"expected_generation":4}`, true)
		request.Header.Set("Idempotency-Key", "candidate-backfill-"+action)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", action, response.Code, response.Body.String())
		}
	}
	if service.cancelCalls != 1 || service.retryCalls != 1 {
		t.Fatalf("control calls cancel=%d retry=%d", service.cancelCalls, service.retryCalls)
	}
}

func TestCandidateBackfillPublicCapabilityReflectsService(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubCandidateBackfillService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, CandidateBackfill: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"capture_date_candidate_backfill_enabled":true`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type stubCandidateBackfillService struct {
	status      catalog.CandidateBackfillStatus
	statusErr   error
	startErr    error
	cancelErr   error
	retryErr    error
	actor       catalog.CandidateBackfillActor
	libraryID   string
	input       catalog.CandidateBackfillInput
	statusCalls int
	startCalls  int
	cancelCalls int
	retryCalls  int
}

func (service *stubCandidateBackfillService) CandidateBackfillStatus(_ context.Context, actor catalog.CandidateBackfillActor, libraryID string) (catalog.CandidateBackfillStatus, error) {
	service.statusCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.status, service.statusErr
}

func (service *stubCandidateBackfillService) StartCandidateBackfill(_ context.Context, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
	service.startCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.startErr
}

func (service *stubCandidateBackfillService) CancelCandidateBackfill(_ context.Context, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
	service.cancelCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.cancelErr
}

func (service *stubCandidateBackfillService) RetryCandidateBackfill(_ context.Context, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
	service.retryCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.retryErr
}
