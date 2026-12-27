package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type stubProcessingSelectionService struct {
	stubSourceService
	calls      int
	purpose    source.ProcessingPurpose
	activation source.ActivateProcessingSelectionInput
	err        error
}

func (stub *stubProcessingSelectionService) GetProcessingSelection(_ context.Context, _ identity.Session, _ string, purpose source.ProcessingPurpose) (source.ProcessingSelectionState, error) {
	stub.calls++
	stub.purpose = purpose
	return source.ProcessingSelectionState{Purpose: purpose, Policies: []source.SelectionPolicyVersion{}}, stub.err
}
func (stub *stubProcessingSelectionService) CreateProcessingSelectionPolicy(_ context.Context, _ identity.Session, _ string, purpose source.ProcessingPurpose, _ source.CreateSelectionPolicyInput, _ string) (source.CreateSelectionPolicyResult, error) {
	stub.calls++
	stub.purpose = purpose
	return source.CreateSelectionPolicyResult{Created: true}, stub.err
}
func (stub *stubProcessingSelectionService) PreviewProcessingSelection(_ context.Context, _ identity.Session, _ string, purpose source.ProcessingPurpose, _ source.PreviewSelectionInput) (source.ProcessingSelectionPreview, error) {
	stub.calls++
	stub.purpose = purpose
	return source.ProcessingSelectionPreview{}, stub.err
}
func (stub *stubProcessingSelectionService) ActivateProcessingSelection(_ context.Context, _ identity.Session, _ string, purpose source.ProcessingPurpose, input source.ActivateProcessingSelectionInput, _ string) (source.ProcessingSelectionActivationResult, error) {
	stub.calls++
	stub.purpose = purpose
	stub.activation = input
	return source.ProcessingSelectionActivationResult{}, stub.err
}
func processingSelectionTestHandler(service source.Service) http.Handler {
	mux := http.NewServeMux()
	registerSourceProcessingSelectionRoutes(mux, Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser), Sources: service, Now: func() time.Time { return authTestNow }})
	return mux
}

func TestProcessingSelectionRoutesRequireSessionCSRFAndGeneration(t *testing.T) {
	t.Parallel()
	base := "/api/v1/sources/" + authTestUUID(21) + "/processing/embedding/selection"
	for _, test := range []struct {
		name, method, path, body string
		authenticated, csrf      bool
		status, calls            int
	}{
		{"no session", http.MethodGet, base, "", false, false, http.StatusUnauthorized, 0},
		{"get", http.MethodGet, base, "", true, false, http.StatusOK, 1},
		{"no csrf", http.MethodPost, base + "/activate", `{"follow_general":true,"expected_generation":0}`, true, false, http.StatusForbidden, 0},
		{"missing generation", http.MethodPost, base + "/activate", `{"follow_general":true}`, true, true, http.StatusBadRequest, 0},
		{"null generation", http.MethodPost, base + "/activate", `{"follow_general":true,"expected_generation":null}`, true, true, http.StatusBadRequest, 0},
		{"generation zero", http.MethodPost, base + "/activate", `{"follow_general":true,"expected_generation":0}`, true, true, http.StatusOK, 1},
		{"unknown property", http.MethodPost, base + "/activate", `{"follow_general":true,"expected_generation":0,"extra":1}`, true, true, http.StatusBadRequest, 0},
		{"preview csrf", http.MethodPost, base + "/preview", `{}`, true, false, http.StatusForbidden, 0},
		{"invalid purpose", http.MethodGet, strings.Replace(base, "embedding", "unknown", 1), "", true, false, http.StatusBadRequest, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubProcessingSelectionService{}
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			if test.authenticated {
				request = authenticatedRequest(test.method, test.path, test.body, test.csrf)
			}
			response := httptest.NewRecorder()
			processingSelectionTestHandler(service).ServeHTTP(response, request)
			if response.Code != test.status || service.calls != test.calls {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, service.calls, response.Body.String())
			}
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Error("processing selection response is cacheable")
			}
		})
	}
}
func TestProcessingSelectionRoutesStrictBoundedBodiesAndClosedErrors(t *testing.T) {
	t.Parallel()
	base := "/api/v1/sources/" + authTestUUID(21) + "/processing/visual_analysis/selection"
	for _, suffix := range []string{"", "/preview"} {
		for _, body := range []string{strings.Repeat(" ", maximumSourceSelectionBodyBytes+1), `{"definition":{"unknown":1}}`, `{} {}`} {
			service := &stubProcessingSelectionService{}
			response := httptest.NewRecorder()
			processingSelectionTestHandler(service).ServeHTTP(response, authenticatedRequest(http.MethodPost, base+suffix, body, true))
			if response.Code != http.StatusBadRequest || service.calls != 0 {
				t.Errorf("status=%d calls=%d", response.Code, service.calls)
			}
		}
	}
	service := &stubProcessingSelectionService{err: source.ErrConflict}
	response := httptest.NewRecorder()
	processingSelectionTestHandler(service).ServeHTTP(response, authenticatedRequest(http.MethodPost, base+"/activate", `{"follow_general":true,"expected_generation":1}`, true))
	if response.Code != http.StatusConflict || service.purpose != source.ProcessingVisualAnalysis || service.activation.ExpectedGeneration != 1 {
		t.Fatalf("status=%d purpose=%s generation=%d", response.Code, service.purpose, service.activation.ExpectedGeneration)
	}
}
func TestProcessingSelectionRoutesOptionalInterface(t *testing.T) {
	t.Parallel()
	response := httptest.NewRecorder()
	processingSelectionTestHandler(&stubSourceService{}).ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/sources/"+authTestUUID(21)+"/processing/embedding/selection", "", false))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("optional interface status=%d", response.Code)
	}
}

func TestProcessingSelectionRoutesAcceptSelectionWireBudget(t *testing.T) {
	t.Parallel()
	base := "/api/v1/sources/" + authTestUUID(21) + "/processing/embedding/selection"
	body := `{"definition":{"name":"Processing","default_action":"include","case_mode":"sensitive","rules":[]}}` + strings.Repeat(" ", maxIdentityBodyBytes+1)
	for _, suffix := range []string{"", "/preview"} {
		service := &stubProcessingSelectionService{}
		response := httptest.NewRecorder()
		processingSelectionTestHandler(service).ServeHTTP(response, authenticatedRequest(http.MethodPost, base+suffix, body, true))
		want := http.StatusCreated
		if suffix != "" {
			want = http.StatusOK
		}
		if response.Code != want || service.calls != 1 {
			t.Fatalf("status=%d calls=%d", response.Code, service.calls)
		}
	}
}
