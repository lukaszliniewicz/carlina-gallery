package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

type stubCPUMaintenanceAdmin struct {
	stubEmbeddingAdmin
	status             search.CPUMaintenance
	err                error
	getActor, getLib   string
	setRequest         search.SetCPUMaintenanceRequest
	getCalls, setCalls int
}

func (admin *stubCPUMaintenanceAdmin) GetCPUMaintenance(_ context.Context, actor, library string) (search.CPUMaintenance, error) {
	admin.getCalls++
	admin.getActor, admin.getLib = actor, library
	return admin.status, admin.err
}

func (admin *stubCPUMaintenanceAdmin) SetCPUMaintenance(_ context.Context, request search.SetCPUMaintenanceRequest) (search.CPUMaintenance, error) {
	admin.setCalls++
	admin.setRequest = request
	return admin.status, admin.err
}

func TestCPUMaintenanceRoutesPreserveSessionCSRFAndCAS(t *testing.T) {
	t.Parallel()
	libraryID, runID := authTestUUID(8), authTestUUID(31)
	admin := &stubCPUMaintenanceAdmin{status: search.CPUMaintenance{
		LibraryID: libraryID, Generation: 5, Enabled: true, State: "batching", SpaceID: authTestUUID(30),
	}}
	handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), admin)
	path := "/api/v1/libraries/" + libraryID + "/embedding-maintenance"
	read := httptest.NewRecorder()
	handler.ServeHTTP(read, authenticatedRequest(http.MethodGet, path, "", false))
	if read.Code != http.StatusOK || !strings.Contains(read.Header().Get("Cache-Control"), "no-store") ||
		admin.getActor != authTestUser(identity.SystemRoleUser).ID || admin.getLib != libraryID {
		t.Fatalf("status=%d actor/library forwarding or cache policy failed", read.Code)
	}
	body := `{"expected_generation":4,"enabled":true,"from_run_id":"` + runID + `"}`
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, authenticatedRequest(http.MethodPost, path, body, false))
	if denied.Code != http.StatusForbidden || admin.setCalls != 0 {
		t.Fatalf("missing CSRF status=%d writes=%d", denied.Code, admin.setCalls)
	}
	written := httptest.NewRecorder()
	handler.ServeHTTP(written, authenticatedRequest(http.MethodPost, path, body, true))
	if written.Code != http.StatusOK || admin.setCalls != 1 || admin.setRequest.LibraryID != libraryID ||
		admin.setRequest.ActorID != admin.getActor || admin.setRequest.FromRunID != runID ||
		admin.setRequest.ExpectedGeneration != 4 || !admin.setRequest.Enabled || admin.setRequest.RequestID == "" {
		t.Fatalf("write status=%d forwarding failed", written.Code)
	}
	paused := httptest.NewRecorder()
	handler.ServeHTTP(paused, authenticatedRequest(http.MethodPost, path, `{"expected_generation":5,"enabled":false}`, true))
	if paused.Code != http.StatusOK || admin.setCalls != 2 || admin.setRequest.Enabled ||
		admin.setRequest.ExpectedGeneration != 5 || admin.setRequest.FromRunID != "" {
		t.Fatalf("pause status=%d forwarding failed", paused.Code)
	}
}

func TestCPUMaintenanceRoutesRequireExplicitIntentAndRejectUnknownFields(t *testing.T) {
	t.Parallel()
	admin := &stubCPUMaintenanceAdmin{}
	handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), admin)
	path := "/api/v1/libraries/" + authTestUUID(8) + "/embedding-maintenance"
	for _, body := range []string{
		`{}`, `{"enabled":false}`, `{"expected_generation":0}`, `{"enabled":null,"expected_generation":0}`,
		`{"enabled":true,"expected_generation":-1}`, `{"enabled":true,"expected_generation":1.5}`,
		`{"enabled":false,"expected_generation":0,"endpoint":"private"}`, `{"enabled":false,"expected_generation":0} {}`,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, body, true))
		if response.Code != http.StatusBadRequest || admin.setCalls != 0 {
			t.Fatalf("invalid intent status=%d writes=%d", response.Code, admin.setCalls)
		}
	}
}

func TestCPUMaintenanceRoutesKeepDomainErrorsAndPrivateDiagnosticsSeparate(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{"conflict", search.ErrConflict, http.StatusConflict},
		{"forbidden", search.ErrForbidden, http.StatusForbidden},
		{"missing", search.ErrNotFound, http.StatusNotFound},
		{"invalid", search.ErrInvalidInput, http.StatusBadRequest},
		{"unavailable", search.ErrEmbeddingUnavailable, http.StatusServiceUnavailable},
		{"private", errors.New("private-diagnostic-marker"), http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &stubCPUMaintenanceAdmin{err: test.err}
			handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), admin)
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, authenticatedRequest(method,
					"/api/v1/libraries/"+authTestUUID(8)+"/embedding-maintenance",
					`{"expected_generation":0,"enabled":false}`, true))
				if response.Code != test.want || strings.Contains(response.Body.String(), "private-diagnostic-marker") {
					t.Fatalf("%s status=%d want=%d", method, response.Code, test.want)
				}
			}
		})
	}
}

func TestCPUMaintenanceRoutesDoNotInventCapability(t *testing.T) {
	t.Parallel()
	handler := semanticTestHandler(authenticatedStub(identity.SystemRoleUser), &stubEmbeddingAdmin{})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(method,
			"/api/v1/libraries/"+authTestUUID(8)+"/embedding-maintenance",
			`{"expected_generation":0,"enabled":false}`, true))
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing capability status=%d", response.Code)
		}
	}
}
