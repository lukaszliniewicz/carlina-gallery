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

func TestDerivativePreparationRoutesRequireSessionCSRFExactInputAndIdempotency(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{status: catalog.DerivativePreparationStatus{Generation: 3}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	base := "/api/v1/libraries/" + authTestUUID(90) + "/derivative-preparation"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, base, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.statusCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.statusCalls)
	}

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, base, "", false))
	if status.Code != http.StatusOK || service.statusCalls != 1 || service.libraryID != authTestUUID(90) ||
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
	accepted.Header.Set("Idempotency-Key", "derivative-preparation-one")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, accepted)
	if response.Code != http.StatusOK || service.startCalls != 1 || service.input.ExpectedGeneration != 3 ||
		service.input.IdempotencyKey != "derivative-preparation-one" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("accepted status=%d calls=%d input=%+v body=%s", response.Code, service.startCalls, service.input, response.Body.String())
	}

	for _, test := range []struct {
		name  string
		body  string
		keys  []string
		query string
	}{
		{name: "unknown field", body: `{"expected_generation":3,"extra":true}`, keys: []string{"bad"}},
		{name: "duplicate field", body: `{"expected_generation":3,"expected_generation":4}`, keys: []string{"bad"}},
		{name: "fraction", body: `{"expected_generation":3.0}`, keys: []string{"bad"}},
		{name: "negative", body: `{"expected_generation":-1}`, keys: []string{"bad"}},
		{name: "missing key", body: `{"expected_generation":3}`},
		{name: "duplicate key header", body: `{"expected_generation":3}`, keys: []string{"first", "second"}},
		{name: "invalid key character", body: `{"expected_generation":3}`, keys: []string{"bad/key"}},
		{name: "invalid key whitespace", body: `{"expected_generation":3}`, keys: []string{"bad key"}},
		{name: "invalid key too long", body: `{"expected_generation":3}`, keys: []string{strings.Repeat("a", 201)}},
		{name: "query", body: `{"expected_generation":3}`, keys: []string{"bad"}, query: "?unexpected=1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, base+"/cancel"+test.query, test.body, true)
			for _, key := range test.keys {
				request.Header.Add("Idempotency-Key", key)
			}
			invalid := httptest.NewRecorder()
			handler.ServeHTTP(invalid, request)
			if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `"code":"invalid_derivative_preparation_input"`) {
				t.Fatalf("status=%d body=%s", invalid.Code, invalid.Body.String())
			}
		})
	}
	if service.cancelCalls != 0 {
		t.Fatalf("invalid requests reached cancel service %d times", service.cancelCalls)
	}
}

func TestDerivativePreparationStatusProjectsAggregateExecutionOnly(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{status: catalog.DerivativePreparationStatus{
		Generation: 7,
		Run: &catalog.DerivativePreparationRun{
			State: "scheduling",
			Progress: catalog.DerivativePreparationProgress{
				Examined: 11, Frozen: 11, Processed: 11, Scheduled: 11, AlreadyReady: 0, Stale: 0, Ineligible: 0,
			},
			Execution: &catalog.DerivativePreparationExecutionProgress{
				State: "clean", Queued: 3, Running: 2, Partial: 1, Completed: 4, Failed: 1, Superseded: 0,
			},
		},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/libraries/" + authTestUUID(94) + "/derivative-preparation"

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want := `{"generation":7,"run":{"state":"scheduling","progress":{"examined":11,"frozen":11,"processed":11,"scheduled":11,"already_ready":0,"stale":0,"ineligible":0},"execution":{"state":"clean","queued":3,"running":2,"partial":1,"completed":4,"failed":1,"superseded":0}}}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("execution status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationStatusIsPrivateFactFree(t, response.Body.String())

	service.status.Run.Execution = &catalog.DerivativePreparationExecutionProgress{State: "refreshing"}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want = `{"generation":7,"run":{"state":"scheduling","progress":{"examined":11,"frozen":11,"processed":11,"scheduled":11,"already_ready":0,"stale":0,"ineligible":0},"execution":{"state":"refreshing","queued":0,"running":0,"partial":0,"completed":0,"failed":0,"superseded":0}}}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("refreshing execution status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationStatusIsPrivateFactFree(t, response.Body.String())

	service.status.Run.Progress.Processed = 0
	service.status.Run.Progress.Scheduled = 0
	service.status.Run.Progress.AlreadyReady = 0
	service.status.Run.Progress.Stale = 0
	service.status.Run.Progress.Ineligible = 0
	service.status.Run.Execution = nil
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want = `{"generation":7,"run":{"state":"scheduling","progress":{"examined":11,"frozen":11,"processed":0,"scheduled":0,"already_ready":0,"stale":0,"ineligible":0}}}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), `"execution"`) {
		t.Fatalf("zero scheduled execution status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationStatusIsPrivateFactFree(t, response.Body.String())
}

func TestDerivativePreparationMeasurementsProjectsClosedAggregateOnly(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{measurements: catalog.DerivativePreparationMeasurements{
		State: "observed", CompletedOperations: 12, FailedOperations: 3,
		PublishedOutputBytes: "18446744073709551616",
		QueueWait:            &catalog.DerivativePreparationDurationDistribution{Samples: 12, P50MS: 7, P95MS: 31},
		WorkerElapsed:        &catalog.DerivativePreparationDurationDistribution{Samples: 12, P50MS: 128, P95MS: 900},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/libraries/" + authTestUUID(95) + "/derivative-preparation/measurements"

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want := `{"state":"observed","completed_operations":12,"failed_operations":3,"published_output_bytes":"18446744073709551616","queue_wait":{"samples":12,"p50_ms":7,"p95_ms":31},"worker_elapsed":{"samples":12,"p50_ms":128,"p95_ms":900}}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("observed status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationMeasurementsIsPrivateFactFree(t, response.Body.String())
	if service.measurementsCalls != 1 || service.libraryID != authTestUUID(95) || service.actor.UserID != identityService.session.User.ID || service.actor.SessionID != identityService.session.ID {
		t.Fatalf("measurements calls=%d library=%q actor=%+v", service.measurementsCalls, service.libraryID, service.actor)
	}

	service.measurements = catalog.DerivativePreparationMeasurements{State: "unavailable", PublishedOutputBytes: "0"}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want = `{"state":"unavailable","completed_operations":0,"failed_operations":0,"published_output_bytes":"0"}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unavailable status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationMeasurementsIsPrivateFactFree(t, response.Body.String())

	service.measurements = catalog.DerivativePreparationMeasurements{State: "unavailable", FailedOperations: 4, PublishedOutputBytes: "0"}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	want = `{"state":"unavailable","completed_operations":0,"failed_operations":4,"published_output_bytes":"0"}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unavailable with failures status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	assertDerivativePreparationMeasurementsIsPrivateFactFree(t, response.Body.String())
}

func TestDerivativePreparationMeasurementsRejectsInvalidRequestsBeforeService(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{measurements: catalog.DerivativePreparationMeasurements{State: "observed", PublishedOutputBytes: "0"}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	base := "/api/v1/libraries/" + authTestUUID(96) + "/derivative-preparation/measurements"
	for _, test := range []struct {
		name    string
		request *http.Request
		want    int
	}{
		{name: "query", request: authenticatedRequest(http.MethodGet, base+"?unexpected=1", "", false), want: http.StatusBadRequest},
		{name: "body", request: authenticatedRequest(http.MethodGet, base, `{}`, false), want: http.StatusBadRequest},
		{name: "unauthenticated", request: httptest.NewRequest(http.MethodGet, base, nil), want: http.StatusUnauthorized},
		{name: "uppercase path", request: authenticatedRequest(http.MethodGet, "/api/v1/libraries/00000000-0000-4000-8000-0000000000A1/derivative-preparation/measurements", "", false), want: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
	if service.measurementsCalls != 0 {
		t.Fatalf("invalid requests reached service %d times", service.measurementsCalls)
	}
}

func TestDerivativePreparationMeasurementsMapsOpaqueAccessAndSafeFailure(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	base := "/api/v1/libraries/" + authTestUUID(97) + "/derivative-preparation/measurements"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "access", err: catalog.ErrDerivativePreparationAccessDenied, want: http.StatusNotFound, code: "derivative_preparation_not_found"},
		{name: "access while busy", err: errors.Join(catalog.ErrDerivativePreparationAccessDenied, &catalog.DerivativePreparationMeasurementsRateLimitError{RetryAfterSeconds: 17}), want: http.StatusNotFound, code: "derivative_preparation_not_found"},
		{name: "internal", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "derivative_preparation_measurements_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubDerivativePreparationService{measurementsErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, base, "", false))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") ||
				(test.name == "access while busy" && response.Header().Get("Retry-After") != "") {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

func TestDerivativePreparationMeasurementsMapsCatalogRateLimitSafely(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{
		measurementsErr: &catalog.DerivativePreparationMeasurementsRateLimitError{RetryAfterSeconds: 17},
	}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/libraries/" + authTestUUID(102) + "/derivative-preparation/measurements"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "17" ||
		response.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(response.Body.String(), `"code":"derivative_preparation_measurements_rate_limited"`) {
		t.Fatalf("status=%d retry=%q cache=%q body=%s", response.Code, response.Header().Get("Retry-After"), response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func TestDerivativePreparationMeasurementsUnavailableWithoutDependency(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/libraries/" + authTestUUID(98) + "/derivative-preparation/measurements"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"derivative_preparation_unavailable"`) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func assertDerivativePreparationMeasurementsIsPrivateFactFree(t *testing.T, body string) {
	t.Helper()
	for _, forbidden := range []string{"operation_id", "member_id", "job_id", "asset_id", "revision_id", "source_id", "policy_id", "runtime_id", "timestamp", "digest", "path", "failure"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("measurements response leaked %q: %s", forbidden, body)
		}
	}
}

func assertDerivativePreparationStatusIsPrivateFactFree(t *testing.T, body string) {
	t.Helper()
	for _, forbidden := range []string{"operation", "member", "job", "asset", "revision", "source", "policy", "runtime"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("preparation response leaked %q: %s", forbidden, body)
		}
	}
}

func TestDerivativePreparationRoutesMapOpaqueConflictsAndSafeFailures(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	base := "/api/v1/libraries/" + authTestUUID(91) + "/derivative-preparation"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "access", err: catalog.ErrDerivativePreparationAccessDenied, want: http.StatusNotFound, code: "derivative_preparation_not_found"},
		{name: "generation", err: catalog.ErrDerivativePreparationGeneration, want: http.StatusConflict, code: "derivative_preparation_conflict"},
		{name: "replay", err: catalog.ErrDerivativePreparationReplay, want: http.StatusConflict, code: "derivative_preparation_conflict"},
		{name: "no run", err: catalog.ErrDerivativePreparationNoRun, want: http.StatusConflict, code: "derivative_preparation_conflict"},
		{name: "internal", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "derivative_preparation_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubDerivativePreparationService{startErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := authenticatedRequest(http.MethodPost, base+"/start", `{"expected_generation":0}`, true)
			request.Header.Set("Idempotency-Key", "derivative-preparation-error-"+strings.ReplaceAll(test.name, " ", "-"))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) ||
				strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

func TestDerivativePreparationPublicCapabilityAndControlRoutes(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubDerivativePreparationService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, DerivativePreparation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	capability := httptest.NewRecorder()
	handler.ServeHTTP(capability, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if capability.Code != http.StatusOK || !strings.Contains(capability.Body.String(), `"derivative_preparation_enabled":true`) {
		t.Fatalf("capability status=%d body=%s", capability.Code, capability.Body.String())
	}
	base := "/api/v1/libraries/" + authTestUUID(92) + "/derivative-preparation"
	for _, action := range []string{"cancel", "retry"} {
		request := authenticatedRequest(http.MethodPost, base+"/"+action, `{"expected_generation":0}`, true)
		request.Header.Set("Idempotency-Key", "derivative-preparation-"+action)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", action, response.Code, response.Body.String())
		}
	}
	if service.cancelCalls != 1 || service.retryCalls != 1 {
		t.Fatalf("cancel=%d retry=%d", service.cancelCalls, service.retryCalls)
	}
}

func TestDerivativePreparationRoutesFailClosedWhenServiceUnavailable(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	base := "/api/v1/libraries/" + authTestUUID(93) + "/derivative-preparation"
	for _, path := range []string{base, base + "/start"} {
		method := http.MethodGet
		body := ""
		if strings.HasSuffix(path, "/start") {
			method = http.MethodPost
			body = `{"expected_generation":0}`
		}
		request := authenticatedRequest(method, path, body, method == http.MethodPost)
		if method == http.MethodPost {
			request.Header.Set("Idempotency-Key", "derivative-preparation-unavailable")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"derivative_preparation_unavailable"`) ||
			response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("path=%s status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
}

type stubDerivativePreparationService struct {
	status            catalog.DerivativePreparationStatus
	measurements      catalog.DerivativePreparationMeasurements
	statusErr         error
	measurementsErr   error
	startErr          error
	cancelErr         error
	retryErr          error
	actor             catalog.DerivativePreparationActor
	libraryID         string
	input             catalog.DerivativePreparationInput
	statusCalls       int
	measurementsCalls int
	startCalls        int
	cancelCalls       int
	retryCalls        int
}

func (service *stubDerivativePreparationService) DerivativePreparationStatus(_ context.Context, actor catalog.DerivativePreparationActor, libraryID string) (catalog.DerivativePreparationStatus, error) {
	service.statusCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.status, service.statusErr
}

func (service *stubDerivativePreparationService) DerivativePreparationMeasurements(_ context.Context, actor catalog.DerivativePreparationActor, libraryID string) (catalog.DerivativePreparationMeasurements, error) {
	service.measurementsCalls++
	service.actor, service.libraryID = actor, libraryID
	return service.measurements, service.measurementsErr
}

func (service *stubDerivativePreparationService) StartDerivativePreparation(_ context.Context, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
	service.startCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.startErr
}

func (service *stubDerivativePreparationService) CancelDerivativePreparation(_ context.Context, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
	service.cancelCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.cancelErr
}

func (service *stubDerivativePreparationService) RetryDerivativePreparation(_ context.Context, actor catalog.DerivativePreparationActor, libraryID string, input catalog.DerivativePreparationInput) (catalog.DerivativePreparationStatus, error) {
	service.retryCalls++
	service.actor, service.libraryID, service.input = actor, libraryID, input
	return service.status, service.retryErr
}

func TestDerivativePreparationStatusIncludesOnlySafeReadinessCounts(t *testing.T) {
	t.Parallel()
	service := &stubDerivativePreparationService{status: catalog.DerivativePreparationStatus{Generation: 2, Run: &catalog.DerivativePreparationRun{State: "completed", Progress: catalog.DerivativePreparationProgress{Frozen: 2}, Readiness: &catalog.DerivativePreparationReadiness{State: "clean", Phase: "completed_with_issues", CohortClosed: true, Total: 2, InitialReady: 1, FinalReady: 1, Failed: 1}}}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), DerivativePreparation: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+authTestUUID(94)+"/derivative-preparation", "", false))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"readiness":{"state":"clean","phase":"completed_with_issues","cohort_closed":true,"total":2,"initial_ready":1,"final_ready":1,"pending":0,"failed":1,"stale":0}`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertDerivativePreparationStatusIsPrivateFactFree(t, response.Body.String())
}

func TestDerivativePreparationModeIsStrictAndStartOnly(t *testing.T) {
	for _, action := range []string{"start", "cancel", "retry"} {
		for _, mode := range []string{"policy", "single_preview_quick", "single_preview_direct", "unknown", ""} {
			t.Run(action+"/"+mode, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"expected_generation":3,"preparation_mode":"`+mode+`"}`))
				request.Header.Set("Content-Type", "application/json")
				writer := httptest.NewRecorder()
				input, ok := decodeDerivativePreparationInput(writer, request, action)
				want := action == "start" && mode != "unknown" && mode != ""
				if ok != want || (ok && input.PreparationMode != mode) || (!ok && writer.Code != http.StatusBadRequest) {
					t.Fatalf("ok=%v input=%+v status=%d", ok, input, writer.Code)
				}
			})
		}
	}
	for _, body := range []string{`{"expected_generation":3,"preparation_mode":null}`, `{"expected_generation":3,"preparation_mode":true}`, `{"preparation_mode":"policy"}`, `{"expected_generation":3,"extra":"policy"}`, `{"expected_generation":3,"preparation_mode":"policy","preparation_mode":"single_preview_quick"}`} {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		writer := httptest.NewRecorder()
		if _, ok := decodeDerivativePreparationInput(writer, request, "start"); ok || writer.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid mode body: %s", body)
		}
	}
}

func TestDerivativePreparationStatusIncludesOnlyCapturedPlan2Options(t *testing.T) {
	service := &stubDerivativePreparationService{status: catalog.DerivativePreparationStatus{Generation: 1, Run: &catalog.DerivativePreparationRun{State: "completed", Preparation: &catalog.DerivativePreparationOptions{PlanVersion: 2, Mode: "single_preview_quick", InitialPassComplete: true}}}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), DerivativePreparation: service})
	path := "/api/v1/libraries/" + authTestUUID(94) + "/derivative-preparation"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"preparation":{"plan_version":2,"mode":"single_preview_quick","initial_pass_complete":true}`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertDerivativePreparationStatusIsPrivateFactFree(t, response.Body.String())
	service.status.Run.Preparation = nil
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if strings.Contains(response.Body.String(), `"preparation"`) {
		t.Fatal("legacy status gained preparation options")
	}
}
