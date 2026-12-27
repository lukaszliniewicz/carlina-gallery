package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
)

const (
	directTestLibraryID = "00000000-0000-4000-8000-000000000101"
	directTestRunID     = "00000000-0000-4000-8000-000000000102"
)

type directAnalysisRouteStub struct {
	analysis.DirectService

	optionsCalls, createCalls, listCalls, getCalls int
	manifestCalls, resultsCalls, searchCalls       int
	cancelCalls                                    int

	optionsActor, createActor, listActor  analysis.HumanActor
	getActor, manifestActor, resultsActor analysis.HumanActor
	searchActor, cancelActor              analysis.HumanActor
	createInput                           analysis.DirectRunInput
	listInput                             analysis.DirectListInput
	resultsInput                          analysis.ResultsInput
	searchInput                           analysis.SearchInput
	cancelInput                           analysis.RunCommand
	getRun                                analysis.DirectRun
	optionsErr, getErr                    error
}

func (service *directAnalysisRouteStub) Options(_ context.Context, actor analysis.HumanActor, libraryID string) (analysis.DirectOptions, error) {
	service.optionsCalls++
	service.optionsActor = actor
	if service.optionsErr != nil {
		return analysis.DirectOptions{}, service.optionsErr
	}
	return analysis.DirectOptions{LibraryID: libraryID}, nil
}

func (service *directAnalysisRouteStub) Create(_ context.Context, actor analysis.HumanActor, input analysis.DirectRunInput) (analysis.DirectRun, error) {
	service.createCalls++
	service.createActor = actor
	service.createInput = input
	return analysis.DirectRun{Run: analysis.Run{LibraryID: input.LibraryID}}, nil
}

func (service *directAnalysisRouteStub) List(_ context.Context, actor analysis.HumanActor, input analysis.DirectListInput) (analysis.DirectRunPage, error) {
	service.listCalls++
	service.listActor = actor
	service.listInput = input
	return analysis.DirectRunPage{Items: []analysis.DirectRun{}}, nil
}

func (service *directAnalysisRouteStub) Get(_ context.Context, actor analysis.HumanActor, _ string) (analysis.DirectRun, error) {
	service.getCalls++
	service.getActor = actor
	return service.getRun, service.getErr
}

func (service *directAnalysisRouteStub) Manifest(_ context.Context, actor analysis.HumanActor, _ string) (analysis.Manifest, error) {
	service.manifestCalls++
	service.manifestActor = actor
	return analysis.Manifest{}, nil
}

func (service *directAnalysisRouteStub) Results(_ context.Context, actor analysis.HumanActor, input analysis.ResultsInput) (analysis.ResultPage, error) {
	service.resultsCalls++
	service.resultsActor = actor
	service.resultsInput = input
	return analysis.ResultPage{Items: []analysis.AssetResult{}}, nil
}

func (service *directAnalysisRouteStub) Search(_ context.Context, actor analysis.HumanActor, input analysis.SearchInput) (analysis.SearchPage, error) {
	service.searchCalls++
	service.searchActor = actor
	service.searchInput = input
	return analysis.SearchPage{Hits: []analysis.SearchHit{}}, nil
}

func (service *directAnalysisRouteStub) Cancel(_ context.Context, actor analysis.HumanActor, input analysis.RunCommand) (analysis.DirectRun, error) {
	service.cancelCalls++
	service.cancelActor = actor
	service.cancelInput = input
	return analysis.DirectRun{Run: analysis.Run{LibraryID: service.getRun.Run.LibraryID}}, nil
}

func (service *directAnalysisRouteStub) totalCalls() int {
	return service.optionsCalls + service.createCalls + service.listCalls + service.getCalls +
		service.manifestCalls + service.resultsCalls + service.searchCalls + service.cancelCalls
}

func directAnalysisTestHandler(identityService identity.Service, service analysis.DirectService, logger *slog.Logger) http.Handler {
	dependencies := Dependencies{Identity: identityService, DirectAnalysis: service, Logger: logger}
	return New(dependencies)
}

func directRunForLibrary(libraryID string) analysis.DirectRun {
	return analysis.DirectRun{Run: analysis.Run{ID: directTestRunID, LibraryID: libraryID}}
}

func directCreateBody(libraryID string) string {
	return `{"library_id":"` + libraryID + `","request_key":"request-1","asset_ids":[],` +
		`"provider_key":"vertex","model_id":"gemini-3.8-flash","recipe":"vision-v1",` +
		`"media_resolution":"catalogue","source_binding_ids":[],"approve_external_processing":true}`
}

func TestDirectAnalysisRoutesRequireBrowserSessionAndCSRFForWrites(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &directAnalysisRouteStub{}
	handler := directAnalysisTestHandler(identityService, service, nil)
	optionsPath := "/api/v1/libraries/" + directTestLibraryID + "/analysis/options"

	bearerOnly := httptest.NewRequest(http.MethodGet, optionsPath, nil)
	bearerOnly.Header.Set("Authorization", "Bearer "+analysisTestToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, bearerOnly)
	if response.Code != http.StatusUnauthorized || service.totalCalls() != 0 {
		t.Fatalf("bearer-only status=%d calls=%d", response.Code, service.totalCalls())
	}

	get := httptest.NewRecorder()
	handler.ServeHTTP(get, authenticatedRequest(http.MethodGet, optionsPath, "", false))
	if get.Code != http.StatusOK || service.optionsCalls != 1 || service.optionsActor.SessionID != identityService.session.ID {
		t.Fatalf("GET status=%d calls=%d actor=%+v", get.Code, service.optionsCalls, service.optionsActor)
	}

	createPath := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs"
	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, createPath, directCreateBody(""), false))
	if withoutCSRF.Code != http.StatusForbidden || service.createCalls != 0 {
		t.Fatalf("write without CSRF status=%d calls=%d", withoutCSRF.Code, service.createCalls)
	}

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, createPath, directCreateBody(""), true))
	if created.Code != http.StatusAccepted || service.createCalls != 1 || created.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create status=%d calls=%d", created.Code, service.createCalls)
	}
	actor := service.createActor
	if actor.UserID != identityService.session.User.ID || actor.SessionID != identityService.session.ID ||
		actor.CSRFHash != identityService.session.CSRFHash || actor.RequestID == "" ||
		actor.RequestID != created.Header().Get("X-Request-ID") {
		t.Fatalf("create actor lost browser authority: actor=%+v", actor)
	}
	if service.createInput.LibraryID != directTestLibraryID || service.createInput.RequestKey != "request-1" ||
		service.createInput.ProviderKey != "vertex" || len(service.createInput.AssetIDs) != 0 {
		t.Fatalf("create input was not forwarded with the path library: %+v", service.createInput)
	}
}

func TestDirectAnalysisCreateRejectsMismatchedLibraryAndInvalidJSON(t *testing.T) {
	otherLibraryID := authTestUUID(103)
	tests := []struct {
		name string
		body string
		want int
	}{
		{name: "mismatched path library", body: directCreateBody(otherLibraryID), want: http.StatusBadRequest},
		{name: "unknown field", body: strings.TrimSuffix(directCreateBody(""), "}") + `,"extra":true}`, want: http.StatusBadRequest},
		{name: "duplicate field", body: `{"request_key":"first","request_key":"second"}`, want: http.StatusBadRequest},
		{name: "null", body: `null`, want: http.StatusBadRequest},
		{name: "multiple JSON values", body: directCreateBody("") + ` {}`, want: http.StatusBadRequest},
		{name: "oversized", body: strings.Repeat(" ", int(analysis.MaxRequestBytes)+1), want: http.StatusRequestEntityTooLarge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs"
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, test.body, true))
			if response.Code != test.want || service.createCalls != 0 {
				t.Fatalf("status=%d want=%d create calls=%d", response.Code, test.want, service.createCalls)
			}
		})
	}
}

func TestDirectAnalysisRejectsInvalidLibraryAndRunUUIDs(t *testing.T) {
	tests := []struct {
		name, method, path string
	}{
		{name: "library UUID", method: http.MethodGet, path: "/api/v1/libraries/not-a-uuid/analysis/options"},
		{name: "run UUID", method: http.MethodGet, path: "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs/not-a-uuid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, test.path, "", false))
			if response.Code != http.StatusBadRequest || service.totalCalls() != 0 {
				t.Fatalf("status=%d calls=%d", response.Code, service.totalCalls())
			}
		})
	}
}

func TestDirectAnalysisListQueryKeysDuplicatesAndLimits(t *testing.T) {
	tests := []struct {
		name, query string
		wantStatus  int
		wantCalls   int
		wantLimit   int
	}{
		{name: "default limit", wantStatus: http.StatusOK, wantCalls: 1, wantLimit: 20},
		{name: "maximum limit", query: "?limit=20", wantStatus: http.StatusOK, wantCalls: 1, wantLimit: 20},
		{name: "unknown key", query: "?state=active", wantStatus: http.StatusBadRequest},
		{name: "duplicate key", query: "?limit=2&limit=3", wantStatus: http.StatusBadRequest},
		{name: "zero limit", query: "?limit=0", wantStatus: http.StatusBadRequest},
		{name: "over maximum", query: "?limit=21", wantStatus: http.StatusBadRequest},
		{name: "non-numeric limit", query: "?limit=many", wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs" + test.query
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.wantStatus || service.listCalls != test.wantCalls {
				t.Fatalf("status=%d want=%d list calls=%d want=%d", response.Code, test.wantStatus, service.listCalls, test.wantCalls)
			}
			if test.wantCalls == 1 && (service.listInput.LibraryID != directTestLibraryID || service.listInput.Limit != test.wantLimit) {
				t.Fatalf("list input=%+v", service.listInput)
			}
		})
	}
}

func TestDirectAnalysisResultsQueryKeysDuplicatesAndLimits(t *testing.T) {
	tests := []struct {
		name, query, wantCursor string
		wantStatus              int
		wantCalls               int
		wantLimit               int
	}{
		{name: "default limit", wantStatus: http.StatusOK, wantCalls: 1, wantLimit: 20},
		{name: "limit and cursor", query: "?limit=4&cursor=page-2", wantStatus: http.StatusOK, wantCalls: 1, wantLimit: 4, wantCursor: "page-2"},
		{name: "unknown key", query: "?offset=4", wantStatus: http.StatusBadRequest},
		{name: "duplicate limit", query: "?limit=2&limit=3", wantStatus: http.StatusBadRequest},
		{name: "duplicate cursor", query: "?cursor=a&cursor=b", wantStatus: http.StatusBadRequest},
		{name: "zero limit", query: "?limit=0", wantStatus: http.StatusBadRequest},
		{name: "over maximum", query: "?limit=21", wantStatus: http.StatusBadRequest},
		{name: "non-numeric limit", query: "?limit=many", wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{getRun: directRunForLibrary(directTestLibraryID)}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs/" + directTestRunID + "/results" + test.query
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.wantStatus || service.getCalls != 1 || service.resultsCalls != test.wantCalls {
				t.Fatalf("status=%d want=%d get=%d results=%d want=%d", response.Code, test.wantStatus, service.getCalls, service.resultsCalls, test.wantCalls)
			}
			if test.wantCalls == 1 && (service.resultsInput.RunID != directTestRunID || service.resultsInput.Limit != test.wantLimit || service.resultsInput.Cursor != test.wantCursor) {
				t.Fatalf("results input=%+v", service.resultsInput)
			}
		})
	}
}

func TestDirectAnalysisSearchQueryKeysDuplicatesAndLimits(t *testing.T) {
	tests := []struct {
		name, query, wantQuery, wantCursor string
		wantStatus                         int
		wantCalls                          int
		wantLimit                          int
	}{
		{name: "query and pagination", query: "?query=bridge&limit=4&cursor=page-2", wantQuery: "bridge", wantCursor: "page-2", wantStatus: http.StatusOK, wantCalls: 1, wantLimit: 4},
		{name: "unknown key", query: "?query=bridge&debug=true", wantStatus: http.StatusBadRequest},
		{name: "missing query", query: "?limit=4", wantStatus: http.StatusBadRequest},
		{name: "duplicate query", query: "?query=a&query=b", wantStatus: http.StatusBadRequest},
		{name: "duplicate limit", query: "?query=bridge&limit=2&limit=3", wantStatus: http.StatusBadRequest},
		{name: "duplicate cursor", query: "?query=bridge&cursor=a&cursor=b", wantStatus: http.StatusBadRequest},
		{name: "zero limit", query: "?query=bridge&limit=0", wantStatus: http.StatusBadRequest},
		{name: "over maximum", query: "?query=bridge&limit=21", wantStatus: http.StatusBadRequest},
		{name: "non-numeric limit", query: "?query=bridge&limit=many", wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{getRun: directRunForLibrary(directTestLibraryID)}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs/" + directTestRunID + "/search" + test.query
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.wantStatus || service.getCalls != 1 || service.searchCalls != test.wantCalls {
				t.Fatalf("status=%d want=%d get=%d search=%d want=%d", response.Code, test.wantStatus, service.getCalls, service.searchCalls, test.wantCalls)
			}
			if test.wantCalls == 1 && (service.searchInput.RunID != directTestRunID || service.searchInput.Query != test.wantQuery ||
				service.searchInput.Limit != test.wantLimit || service.searchInput.Cursor != test.wantCursor) {
				t.Fatalf("search input=%+v", service.searchInput)
			}
		})
	}
}

func TestDirectAnalysisCancelRequiresCSRF(t *testing.T) {
	service := &directAnalysisRouteStub{getRun: directRunForLibrary(directTestLibraryID)}
	handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
	path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs/" + directTestRunID + "/cancel"

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, path, "", false))
	if withoutCSRF.Code != http.StatusForbidden || service.getCalls != 0 || service.cancelCalls != 0 {
		t.Fatalf("cancel without CSRF status=%d get=%d cancel=%d", withoutCSRF.Code, service.getCalls, service.cancelCalls)
	}

	withCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withCSRF, authenticatedRequest(http.MethodPost, path, "", true))
	if withCSRF.Code != http.StatusOK || service.getCalls != 1 || service.cancelCalls != 1 || service.cancelInput.RunID != directTestRunID {
		t.Fatalf("cancel with CSRF status=%d get=%d cancel=%d input=%+v", withCSRF.Code, service.getCalls, service.cancelCalls, service.cancelInput)
	}
}

func TestDirectAnalysisRejectsCrossLibraryTargetsBeforeDownstreamCalls(t *testing.T) {
	otherLibraryID := authTestUUID(104)
	for _, test := range []struct {
		name, method, path string
		csrf               bool
	}{
		{name: "results", method: http.MethodGet, path: "/results?limit=2"},
		{name: "manifest", method: http.MethodGet, path: "/manifest"},
		{name: "search", method: http.MethodGet, path: "/search?query=bridge"},
		{name: "cancel", method: http.MethodPost, path: "/cancel", csrf: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &directAnalysisRouteStub{getRun: directRunForLibrary(otherLibraryID)}
			handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, nil)
			path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/runs/" + directTestRunID + test.path
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, path, "", test.csrf))
			if response.Code != http.StatusNotFound || service.getCalls != 1 || service.manifestCalls+service.resultsCalls+service.searchCalls+service.cancelCalls != 0 {
				t.Fatalf("status=%d get=%d manifest=%d results=%d search=%d cancel=%d", response.Code, service.getCalls,
					service.manifestCalls, service.resultsCalls, service.searchCalls, service.cancelCalls)
			}
		})
	}
}

func TestDirectAnalysisGenericErrorsDoNotExposePrivateDetails(t *testing.T) {
	var logs bytes.Buffer
	service := &directAnalysisRouteStub{optionsErr: errors.New("private-source-path bearer-token provider-response")}
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), service, logger)
	path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/options"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	combined := response.Body.String() + logs.String()
	for _, privateValue := range []string{"private-source-path", "bearer-token", "provider-response"} {
		if strings.Contains(combined, privateValue) {
			t.Fatalf("generic error exposed private detail %q", privateValue)
		}
	}
	if response.Code != http.StatusInternalServerError || service.optionsCalls != 1 ||
		!strings.Contains(response.Body.String(), `"code":"analysis_failed"`) ||
		!strings.Contains(response.Body.String(), "the analysis operation could not be completed") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDirectAnalysisUnavailableWhenServiceIsNil(t *testing.T) {
	handler := directAnalysisTestHandler(authenticatedStub(identity.SystemRoleUser), nil, nil)
	path := "/api/v1/libraries/" + directTestLibraryID + "/analysis/options"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"analysis_unavailable"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type directAnalysisVertexRuntimeStub struct {
	*stubRuntimeSettings

	result runtimeconfig.BrowserRevision
	err    error

	calls                  int
	actorUserID, sessionID string
	baseRevisionID         string
	activationGeneration   int64
	requestID              string
	credentialAtCall       string
	credentialBytes        []byte
}

func (service *directAnalysisVertexRuntimeStub) StageBrowserVertex(_ context.Context, actorUserID, sessionID string,
	input runtimeconfig.BrowserAddVertexInput, requestID string,
) (runtimeconfig.BrowserRevision, error) {
	service.calls++
	service.actorUserID, service.sessionID = actorUserID, sessionID
	service.baseRevisionID, service.activationGeneration = input.ExpectedBaseRevisionID, input.ExpectedActivationGeneration
	service.requestID = requestID
	service.credentialAtCall = string(input.Credential)
	service.credentialBytes = input.Credential
	return service.result, service.err
}

func TestVertexAppendRequiresAdminCSRFAndRedactsCredential(t *testing.T) {
	const credential = "synthetic-vertex-credential-for-route-test"
	baseRevisionID := authTestUUID(105)
	const generation = int64(19)
	path := "/api/v1/admin/settings/runtime/providers/vertex"
	body := `{"expected_activation_generation":19,"expected_base_revision_id":"` + baseRevisionID + `","credential":"` + credential + `"}`
	result := runtimeconfig.BrowserRevision{
		RevisionID: authTestUUID(106), CreationSequence: 11, AdapterAvailable: true,
		Validation: runtimeconfig.BrowserValidationMetadata{Status: "unvalidated"},
		Providers: []runtimeconfig.BrowserProvider{{
			Key: "google_vertex", Kind: "vertex", DisplayName: "Vertex AI", Location: "us-central1",
			RequestTimeout: "60s", MaxImageBytes: 4096, CredentialState: "set",
		}},
	}
	var logs bytes.Buffer
	runtime := &directAnalysisVertexRuntimeStub{stubRuntimeSettings: &stubRuntimeSettings{}, result: result}
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	adminIdentity := authenticatedStub(identity.SystemRoleAdmin)
	adminHandler := New(Dependencies{Identity: adminIdentity, RuntimeSettings: runtime, Logger: logger})

	bearerOnly := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	bearerOnly.Header.Set("Authorization", "Bearer "+analysisTestToken)
	bearerOnly.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	adminHandler.ServeHTTP(response, bearerOnly)
	if response.Code != http.StatusUnauthorized || runtime.calls != 0 {
		t.Fatalf("bearer-only status=%d calls=%d", response.Code, runtime.calls)
	}

	userHandler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), RuntimeSettings: runtime, Logger: logger})
	userResponse := httptest.NewRecorder()
	userHandler.ServeHTTP(userResponse, authenticatedRequest(http.MethodPost, path, body, true))
	if userResponse.Code != http.StatusForbidden || runtime.calls != 0 {
		t.Fatalf("non-admin status=%d calls=%d", userResponse.Code, runtime.calls)
	}

	missingCSRF := httptest.NewRecorder()
	adminHandler.ServeHTTP(missingCSRF, authenticatedRequest(http.MethodPost, path, body, false))
	if missingCSRF.Code != http.StatusForbidden || runtime.calls != 0 {
		t.Fatalf("admin without CSRF status=%d calls=%d", missingCSRF.Code, runtime.calls)
	}

	accepted := httptest.NewRecorder()
	adminHandler.ServeHTTP(accepted, authenticatedRequest(http.MethodPost, path, body, true))
	if accepted.Code != http.StatusOK || runtime.calls != 1 || accepted.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("admin append status=%d calls=%d", accepted.Code, runtime.calls)
	}
	if runtime.actorUserID != adminIdentity.session.User.ID || runtime.sessionID != adminIdentity.session.ID ||
		runtime.baseRevisionID != baseRevisionID || runtime.activationGeneration != generation ||
		runtime.requestID == "" || runtime.requestID != accepted.Header().Get("X-Request-ID") ||
		runtime.credentialAtCall != credential {
		t.Fatal("Vertex append did not forward the browser authority, activation fence, or credential")
	}
	if len(runtime.credentialBytes) != len(credential) {
		t.Fatal("Vertex credential buffer was not forwarded")
	}
	for _, value := range runtime.credentialBytes {
		if value != 0 {
			t.Fatal("Vertex credential bytes remained after the handler returned")
		}
	}

	var projection runtimeconfig.BrowserRevision
	if err := json.Unmarshal(accepted.Body.Bytes(), &projection); err != nil || projection.RevisionID != result.RevisionID ||
		len(projection.Providers) != 1 || projection.Providers[0].CredentialState != "set" ||
		strings.Contains(accepted.Body.String()+logs.String(), credential) {
		t.Fatal("Vertex append response was not a safe browser projection")
	}
	var responseMap map[string]json.RawMessage
	var providers []map[string]json.RawMessage
	if err := json.Unmarshal(accepted.Body.Bytes(), &responseMap); err != nil ||
		json.Unmarshal(responseMap["providers"], &providers) != nil || len(providers) != 1 {
		t.Fatal("Vertex append response could not be inspected as a safe projection")
	}
	if _, includesCredential := providers[0]["credential"]; includesCredential {
		t.Fatal("Vertex append response included a raw credential field")
	}

	requestDTO := vertexStageRequest{ExpectedActivationGeneration: generation, ExpectedBaseRevisionID: baseRevisionID, Credential: credential}
	serviceInput := runtimeconfig.BrowserAddVertexInput{ExpectedActivationGeneration: generation, ExpectedBaseRevisionID: baseRevisionID, Credential: []byte(credential)}
	for _, formatted := range []string{
		requestDTO.String(), requestDTO.GoString(), fmt.Sprintf("%v", requestDTO), fmt.Sprintf("%#v", requestDTO),
		serviceInput.String(), serviceInput.GoString(), fmt.Sprintf("%v", serviceInput), fmt.Sprintf("%#v", serviceInput),
	} {
		if strings.Contains(formatted, credential) {
			t.Fatal("Vertex credential appeared in diagnostic formatting")
		}
	}
}
