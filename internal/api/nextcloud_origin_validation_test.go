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
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestNextcloudOriginValidationStartOmitsReplaySecret(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	fake := &nextcloudOriginValidationAPIFake{}
	handler := nextcloudOriginValidationTestHandler(identityService, &stubNextcloudOriginAdminService{}, fake, &nextcloudOriginActivationAPIFake{})
	path := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(8) + "/validation"
	body := nextcloudOriginValidationAuthorityBody()

	first := httptest.NewRecorder()
	firstRequest := nextcloudOriginAuthenticatedRequest(http.MethodPost, path, body, true)
	handler.ServeHTTP(first, firstRequest)
	if first.Code != http.StatusCreated || !strings.Contains(first.Body.String(), `"login_url":"https://cloud.example.test/login"`) || !strings.Contains(first.Body.String(), `"browser_secret":"one-time-secret"`) {
		t.Fatalf("issued response status=%d body=%s", first.Code, first.Body.String())
	}

	second := httptest.NewRecorder()
	secondRequest := nextcloudOriginAuthenticatedRequest(http.MethodPost, path, body, true)
	handler.ServeHTTP(second, secondRequest)
	if second.Code != http.StatusOK || strings.Contains(second.Body.String(), "login_url") || strings.Contains(second.Body.String(), "browser_secret") || strings.Contains(second.Body.String(), "one-time-secret") {
		t.Fatalf("replayed response status=%d body=%s", second.Code, second.Body.String())
	}
	if fake.startCalls != 2 || fake.lastActor.RequestID != "nextcloud-origin-test" || fake.lastRevisionID != authTestUUID(8) {
		t.Fatalf("start calls=%d actor=%+v revision=%q", fake.startCalls, fake.lastActor, fake.lastRevisionID)
	}
}

func TestNextcloudOriginValidationPollProjectsBoundedStates(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	fake := &nextcloudOriginValidationAPIFake{pollResults: []nextcloud.OriginValidationPollResult{
		{State: nextcloud.OriginValidationPollPending},
		{State: nextcloud.OriginValidationPollCompleted, Succeeded: false},
		{State: nextcloud.OriginValidationPollCancelled},
		{State: nextcloud.OriginValidationPollUnavailable},
	}}
	handler := nextcloudOriginValidationTestHandler(identityService, &stubNextcloudOriginAdminService{}, fake, &nextcloudOriginActivationAPIFake{})
	path := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(8) + "/validation/" + authTestUUID(9) + "/poll"
	for index, expected := range []struct {
		status int
		body   string
	}{
		{http.StatusAccepted, `"state":"pending"`},
		{http.StatusOK, `"state":"completed","succeeded":false`},
		{http.StatusOK, `"state":"cancelled"`},
		{http.StatusServiceUnavailable, `"code":"nextcloud_origin_unavailable"`},
	} {
		response := httptest.NewRecorder()
		request := nextcloudOriginAuthenticatedRequest(http.MethodPost, path, `{"browser_secret":"browser-secret"}`, true)
		handler.ServeHTTP(response, request)
		if response.Code != expected.status || !strings.Contains(response.Body.String(), expected.body) || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("poll %d status=%d want=%d body=%s cache=%q", index, response.Code, expected.status, response.Body.String(), response.Header().Get("Cache-Control"))
		}
		if strings.Contains(response.Body.String(), "browser-secret") || strings.Contains(response.Body.String(), "proof") || strings.Contains(response.Body.String(), "fact") {
			t.Fatalf("poll %d leaked private material: %s", index, response.Body.String())
		}
		if index == 0 && response.Header().Get("Retry-After") != "3" {
			t.Fatalf("pending Retry-After=%q", response.Header().Get("Retry-After"))
		}
	}
	if fake.lastPollSecret != "browser-secret" || fake.lastActor.RequestID == "" || fake.lastActor.RequestID == "nextcloud-origin-test" || fake.lastRevisionID != authTestUUID(8) {
		t.Fatalf("poll actor/secret/revision=%+v %q %q", fake.lastActor, fake.lastPollSecret, fake.lastRevisionID)
	}
}

func TestNextcloudOriginValidationRoutesEnforceExactMutationBoundary(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	fake := &nextcloudOriginValidationAPIFake{}
	activation := &nextcloudOriginActivationAPIFake{status: nextcloudorigin.AdministratorStatus{Authority: nextcloudorigin.ExpectedAuthority{Generation: 2, GenerationID: authTestUUID(3), Digest: strings.Repeat("b", 64)}}}
	handler := nextcloudOriginValidationTestHandler(identityService, &stubNextcloudOriginAdminService{}, fake, activation)
	base := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(8)

	for _, test := range []struct {
		name string
		path string
		body string
		want int
	}{
		{name: "missing csrf", path: base + "/validation", body: nextcloudOriginValidationAuthorityBody(), want: http.StatusForbidden},
		{name: "unknown start field", path: base + "/validation", body: nextcloudOriginValidationAuthorityBody()[:len(nextcloudOriginValidationAuthorityBody())-1] + `,"proof":"private"}`, want: http.StatusBadRequest},
		{name: "uppercase attempt", path: base + "/validation/" + strings.Replace(authTestUUID(9), "0", "A", 1) + "/poll", body: `{"browser_secret":"secret"}`, want: http.StatusBadRequest},
		{name: "activation proof rejected", path: base + "/activate", body: nextcloudOriginActivationBody()[:len(nextcloudOriginActivationBody())-1] + `,"proof":"private"}`, want: http.StatusBadRequest},
		{name: "activation non-staged rejected", path: base + "/activate", body: strings.Replace(nextcloudOriginActivationBody(), `"staged"`, `"active"`, 1), want: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := nextcloudOriginAuthenticatedRequest(http.MethodPost, test.path, test.body, test.name != "missing csrf")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "private") {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}

	activationResponse := httptest.NewRecorder()
	handler.ServeHTTP(activationResponse, nextcloudOriginAuthenticatedRequest(http.MethodPost, base+"/activate", nextcloudOriginActivationBody(), true))
	if activationResponse.Code != http.StatusOK || activation.calls != 1 || activation.input.OriginRevisionID != authTestUUID(8) || activation.input.ExpectedLifecycleState != nextcloudorigin.LifecycleStaged {
		t.Fatalf("activation status=%d calls=%d input=%+v body=%s", activationResponse.Code, activation.calls, activation.input, activationResponse.Body.String())
	}
}

func TestNextcloudOriginValidationCancelMapsConflictAndNeverEchoesSecret(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	fake := &nextcloudOriginValidationAPIFake{cancelErr: nextcloud.ErrOriginValidationConflict}
	handler := nextcloudOriginValidationTestHandler(identityService, &stubNextcloudOriginAdminService{}, fake, &nextcloudOriginActivationAPIFake{})
	path := "/api/v1/admin/settings/nextcloud-origins/" + authTestUUID(8) + "/validation/" + authTestUUID(9) + "/cancel"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, nextcloudOriginAuthenticatedRequest(http.MethodPost, path, `{"browser_secret":"never-echo"}`, true))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"nextcloud_origin_validation_conflict"`) || strings.Contains(response.Body.String(), "never-echo") {
		t.Fatalf("cancel status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestNextcloudOriginSettingsCapabilityRequiresValidationAndActivation(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleAdmin)
	admin := &stubNextcloudOriginAdminService{}
	validation := &nextcloudOriginValidationAPIFake{}
	activation := &nextcloudOriginActivationAPIFake{}
	for _, test := range []struct {
		name       string
		validation NextcloudOriginValidationService
		activation NextcloudOriginActivationService
		want       string
	}{
		{name: "all", validation: validation, activation: activation, want: "true"},
		{name: "validation missing", activation: activation, want: "false"},
		{name: "activation missing", validation: validation, want: "false"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{Environment: "test"}, Identity: identityService, NextcloudOrigins: admin, NextcloudOriginValidation: test.validation, NextcloudOriginActivation: test.activation, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"nextcloud_origin_settings_enabled":`+test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type nextcloudOriginValidationAPIFake struct {
	startCalls     int
	pollResults    []nextcloud.OriginValidationPollResult
	pollIndex      int
	cancelErr      error
	lastActor      nextcloudorigin.Actor
	lastRevisionID string
	lastPollSecret string
}

func (fake *nextcloudOriginValidationAPIFake) Start(_ context.Context, actor nextcloudorigin.Actor, _ nextcloudorigin.ExpectedAuthority, revisionID string) (nextcloud.OriginValidationStart, error) {
	fake.startCalls++
	fake.lastActor, fake.lastRevisionID = actor, revisionID
	if fake.startCalls == 1 {
		return nextcloud.OriginValidationStart{AttemptID: authTestUUID(9), State: nextcloud.OriginValidationStartIssued, ExpiresAt: authTestNow.Add(time.Minute), LoginURL: "https://cloud.example.test/login", BrowserSecret: "one-time-secret"}, nil
	}
	return nextcloud.OriginValidationStart{AttemptID: authTestUUID(9), State: nextcloud.OriginValidationStartInProgress, ExpiresAt: authTestNow.Add(time.Minute), Replayed: true}, nil
}

func (fake *nextcloudOriginValidationAPIFake) Poll(_ context.Context, actor nextcloudorigin.Actor, originRevisionID, _, browserSecret string) (nextcloud.OriginValidationPollResult, error) {
	fake.lastActor, fake.lastPollSecret = actor, browserSecret
	fake.lastRevisionID = originRevisionID
	if fake.pollIndex >= len(fake.pollResults) {
		return nextcloud.OriginValidationPollResult{State: nextcloud.OriginValidationPollUnavailable}, nil
	}
	result := fake.pollResults[fake.pollIndex]
	fake.pollIndex++
	return result, nil
}

func (fake *nextcloudOriginValidationAPIFake) Cancel(_ context.Context, actor nextcloudorigin.Actor, originRevisionID, _, _ string) error {
	fake.lastActor = actor
	fake.lastRevisionID = originRevisionID
	return fake.cancelErr
}

type nextcloudOriginActivationAPIFake struct {
	status nextcloudorigin.AdministratorStatus
	err    error
	calls  int
	input  nextcloudorigin.ActivationInput
}

func (fake *nextcloudOriginActivationAPIFake) Activate(_ context.Context, _ nextcloudorigin.Actor, _ nextcloudorigin.ExpectedAuthority, input nextcloudorigin.ActivationInput) (nextcloudorigin.AdministratorStatus, error) {
	fake.calls++
	fake.input = input
	return fake.status, fake.err
}

func nextcloudOriginValidationTestHandler(identityService identity.Service, admin NextcloudOriginAdminService, validation NextcloudOriginValidationService, activation NextcloudOriginActivationService) http.Handler {
	return New(Dependencies{Config: config.Config{Environment: "test"}, Identity: identityService, NextcloudOrigins: admin, NextcloudOriginValidation: validation, NextcloudOriginActivation: activation, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func nextcloudOriginValidationAuthorityBody() string {
	return `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"}}`
}

func nextcloudOriginActivationBody() string {
	return `{"expected_authority":{"generation":1,"generation_id":"` + authTestUUID(2) + `","digest":"` + strings.Repeat("a", 64) + `"},"expected_lifecycle_generation":2,"expected_lifecycle_state":"staged"}`
}

var _ NextcloudOriginValidationService = (*nextcloudOriginValidationAPIFake)(nil)
var _ NextcloudOriginActivationService = (*nextcloudOriginActivationAPIFake)(nil)
