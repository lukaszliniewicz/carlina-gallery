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
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestSemanticSearchGateLimitsPerUserAndConcurrency(t *testing.T) {
	t.Parallel()
	now := authTestNow
	gate := newSemanticSearchGate(1, 1, func() time.Time { return now })
	release, retry, accepted := gate.acquire(authTestUUID(1))
	if !accepted || retry != "" {
		t.Fatalf("first acquire accepted=%t retry=%q", accepted, retry)
	}
	if _, retry, accepted := gate.acquire(authTestUUID(2)); accepted || retry != "1" {
		t.Fatalf("concurrent acquire accepted=%t retry=%q", accepted, retry)
	}
	release()
	if _, retry, accepted := gate.acquire(authTestUUID(1)); accepted || retry != "60" {
		t.Fatalf("rate acquire accepted=%t retry=%q", accepted, retry)
	}
	now = now.Add(time.Minute)
	release, _, accepted = gate.acquire(authTestUUID(1))
	if !accepted {
		t.Fatal("acquire after window was rejected")
	}
	release()
}

func TestEmbeddingAdministrationEnforcesCSRFAndForwardsLifecycle(t *testing.T) {
	t.Parallel()
	admin := &stubEmbeddingAdmin{
		providers: []search.ProviderProfile{{Key: "clip", DisplayName: "OpenCLIP"}},
		spaces:    []search.Space{{ID: authTestUUID(30), Key: "clip-v1", DisplayName: "CLIP v1"}},
		run:       search.Run{ID: authTestUUID(31), LibraryID: authTestUUID(8), State: search.RunBuilding},
	}
	handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), admin)

	providersResponse := httptest.NewRecorder()
	handler.ServeHTTP(providersResponse, authenticatedRequest(http.MethodGet, "/api/v1/embeddings/providers", "", false))
	if providersResponse.Code != http.StatusOK || !strings.Contains(providersResponse.Body.String(), "OpenCLIP") {
		t.Fatalf("providers status=%d body=%s", providersResponse.Code, providersResponse.Body.String())
	}
	spacesResponse := httptest.NewRecorder()
	handler.ServeHTTP(spacesResponse, authenticatedRequest(http.MethodGet, "/api/v1/embeddings/spaces", "", false))
	if spacesResponse.Code != http.StatusOK || !strings.Contains(spacesResponse.Body.String(), "clip-v1") {
		t.Fatalf("spaces status=%d body=%s", spacesResponse.Code, spacesResponse.Body.String())
	}

	path := "/api/v1/libraries/" + authTestUUID(8) + "/embedding-runs"
	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, path,
		`{"space_id":"`+authTestUUID(30)+`","activate_when_ready":true}`, false))
	if withoutCSRF.Code != http.StatusForbidden || admin.createCalls != 0 {
		t.Fatalf("without CSRF status=%d create calls=%d", withoutCSRF.Code, admin.createCalls)
	}

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, path,
		`{"space_id":"`+authTestUUID(30)+`","activate_when_ready":true,"allow_managed":true,"source_binding_ids":["`+authTestUUID(31)+`"],"approve_external_processing":true}`, true))
	if created.Code != http.StatusAccepted || admin.createCalls != 1 ||
		admin.createRequest.LibraryID != authTestUUID(8) || admin.createRequest.SpaceID != authTestUUID(30) ||
		!admin.createRequest.ActivateWhenReady || admin.createRequest.CreatedBy == "" || admin.createRequest.RequestID == "" ||
		!admin.createRequest.AllowManaged || !admin.createRequest.ApproveExternalProcessing ||
		len(admin.createRequest.SourceBindingIDs) != 1 || admin.createRequest.SourceBindingIDs[0] != authTestUUID(31) {
		t.Fatalf("create status=%d calls=%d request=%+v body=%s",
			created.Code, admin.createCalls, admin.createRequest, created.Body.String())
	}

	for _, test := range []struct {
		method, path string
		wantStatus   int
	}{
		{http.MethodPost, "/api/v1/embedding-runs/" + authTestUUID(31) + "/cancel", http.StatusOK},
		{http.MethodPost, "/api/v1/embedding-runs/" + authTestUUID(31) + "/activate", http.StatusOK},
		{http.MethodDelete, "/api/v1/embedding-runs/" + authTestUUID(31), http.StatusAccepted},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(test.method, test.path, "", true))
		if response.Code != test.wantStatus {
			t.Fatalf("%s %s status=%d body=%s", test.method, test.path, response.Code, response.Body.String())
		}
	}
	if admin.cancelCalls != 1 || admin.activateCalls != 1 || admin.purgeCalls != 1 {
		t.Fatalf("lifecycle calls cancel=%d activate=%d purge=%d", admin.cancelCalls, admin.activateCalls, admin.purgeCalls)
	}
}

type stubEmbeddingAdmin struct {
	providers          []search.ProviderProfile
	spaces             []search.Space
	run                search.Run
	createRequest      search.CreateRunRequest
	createCalls        int
	cancelCalls        int
	activateCalls      int
	purgeCalls         int
	inactivePurgeCalls int
}

func (admin *stubEmbeddingAdmin) ListProviders(context.Context) ([]search.ProviderProfile, error) {
	return admin.providers, nil
}

func (admin *stubEmbeddingAdmin) ListSpaces(context.Context) ([]search.Space, error) {
	return admin.spaces, nil
}

func (admin *stubEmbeddingAdmin) ListRuns(context.Context, string, string) ([]search.Run, error) {
	return []search.Run{admin.run}, nil
}

func (admin *stubEmbeddingAdmin) CreateRun(_ context.Context, request search.CreateRunRequest) (search.Run, error) {
	admin.createCalls++
	admin.createRequest = request
	return admin.run, nil
}

func (admin *stubEmbeddingAdmin) CancelRun(context.Context, string, string, string) (search.Run, error) {
	admin.cancelCalls++
	return admin.run, nil
}

func (admin *stubEmbeddingAdmin) ActivateRun(context.Context, string, string, string) (search.Run, error) {
	admin.activateCalls++
	return admin.run, nil
}

func (admin *stubEmbeddingAdmin) PurgeRun(context.Context, string, string, string) (search.Run, error) {
	admin.purgeCalls++
	return admin.run, nil
}

func (admin *stubEmbeddingAdmin) PurgeInactiveRun(context.Context, string, string, string) (search.Run, error) {
	admin.inactivePurgeCalls++
	return admin.run, nil
}

func TestRetainedIndexRemovalUsesGuardedOperation(t *testing.T) {
	t.Parallel()
	admin := &stubEmbeddingAdmin{run: search.Run{ID: authTestUUID(31), State: search.RunPurging}}
	handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), admin)
	path := "/api/v1/embedding-runs/" + authTestUUID(31)
	for _, test := range []struct {
		body   string
		csrf   bool
		status int
	}{
		{`{"inactive_only":true}`, false, http.StatusForbidden},
		{`{"inactive_only":true,"unknown":true}`, true, http.StatusBadRequest},
		{`{"inactive_only":true}`, true, http.StatusAccepted},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodDelete, path, test.body, test.csrf))
		if response.Code != test.status {
			t.Fatalf("guarded purge status=%d want=%d", response.Code, test.status)
		}
	}
	if admin.inactivePurgeCalls != 1 || admin.purgeCalls != 0 {
		t.Fatalf("inactive=%d unrestricted=%d", admin.inactivePurgeCalls, admin.purgeCalls)
	}
}

func semanticTestHandler(identityService identity.Service, admin search.AdministrationService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService,
		EmbeddingAdmin: admin,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
