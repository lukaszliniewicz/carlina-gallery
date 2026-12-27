package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

func TestSourceMutationRoutesEnforceSessionCSRFAndClosedCommandShape(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	assetID, revisionID := authTestUUID(90), authTestUUID(91)
	service := &stubSourceMutationService{status: sourcemutation.Status{
		AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: authTestUUID(98), Generation: 2,
		LifecycleState: sourcemutation.Active, Editable: true,
		AllowedOperations: []sourcemutation.Operation{sourcemutation.Trash, sourcemutation.Restore},
		History: []sourcemutation.History{{
			LifecycleEventID: authTestUUID(99), MutationID: authTestUUID(100), Operation: sourcemutation.Trash,
			Transition: "failed", State: sourcemutation.Active, FailureCode: "source.authority_lost", CreatedBy: "Carlina Admin",
		}},
	}}
	handler := New(Dependencies{
		Config:         config.Config{},
		Identity:       identityService,
		SourceMutation: service,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/gallery/assets/" + assetID + "/source-mutation"

	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, authenticatedRequest(http.MethodGet, path, "", false))
	if statusResponse.Code != http.StatusOK || service.statusCalls != 1 || service.statusAssetID != assetID ||
		statusResponse.Header().Get("Cache-Control") != "no-store" || !strings.Contains(statusResponse.Body.String(), `"asset_id":"`+assetID+`"`) ||
		strings.Contains(statusResponse.Body.String(), `"AssetID"`) ||
		!strings.Contains(statusResponse.Body.String(), `"failure_code":"source.authority_lost"`) {
		t.Fatalf("status=%d calls=%d asset=%q cache=%q body=%s", statusResponse.Code, service.statusCalls,
			service.statusAssetID, statusResponse.Header().Get("Cache-Control"), statusResponse.Body.String())
	}
	for _, forbidden := range []string{"source_path", "source_key", "blob_id", "credential", "session_id", "csrf_hash", "request_id", "digest", "job", "payload", "failure_message", "error"} {
		if strings.Contains(statusResponse.Body.String(), forbidden) {
			t.Fatalf("status leaked %q: %s", forbidden, statusResponse.Body.String())
		}
	}

	missingCSRF := authenticatedRequest(http.MethodPost, path+"/commands",
		`{"expected_revision_id":"`+revisionID+`","expected_generation":0,"operation":"trash"}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "source-trash-1")
	missingResponse := httptest.NewRecorder()
	handler.ServeHTTP(missingResponse, missingCSRF)
	if missingResponse.Code != http.StatusForbidden || service.applyCalls != 0 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", missingResponse.Code, service.applyCalls, missingResponse.Body.String())
	}

	accepted := authenticatedRequest(http.MethodPost, path+"/commands",
		`{"expected_revision_id":"`+revisionID+`","expected_generation":0,"operation":"trash"}`, true)
	accepted.Header.Set("Idempotency-Key", "source-trash-1")
	acceptedResponse := httptest.NewRecorder()
	handler.ServeHTTP(acceptedResponse, accepted)
	if acceptedResponse.Code != http.StatusOK || service.applyCalls != 1 || service.input.AssetID != assetID ||
		service.input.ExpectedRevisionID != revisionID || service.input.ExpectedGeneration != 0 ||
		service.input.Operation != sourcemutation.Operation("trash") || service.input.IdempotencyKey != "source-trash-1" {
		t.Fatalf("accepted status=%d calls=%d input=%+v body=%s", acceptedResponse.Code, service.applyCalls, service.input, acceptedResponse.Body.String())
	}
	if service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.CSRFHash == "" || service.actor.RequestID == "" {
		t.Fatalf("unsafe actor was incomplete: %+v", service.actor)
	}

	restore := authenticatedRequest(http.MethodPost, path+"/commands",
		`{"expected_revision_id":"`+revisionID+`","expected_generation":1,"operation":"restore"}`, true)
	restore.Header.Set("Idempotency-Key", "source-restore-1")
	restoreResponse := httptest.NewRecorder()
	handler.ServeHTTP(restoreResponse, restore)
	if restoreResponse.Code != http.StatusOK || service.applyCalls != 2 || service.input.Operation != sourcemutation.Operation("restore") {
		t.Fatalf("restore status=%d calls=%d input=%+v body=%s", restoreResponse.Code, service.applyCalls, service.input, restoreResponse.Body.String())
	}
}

func TestSourceMutationRoutesSerializeEmptyAllowedOperationsForPendingStatus(t *testing.T) {
	t.Parallel()
	assetID, revisionID := authTestUUID(110), authTestUUID(111)
	for _, test := range []struct {
		name       string
		state      sourcemutation.LifecycleState
		operation  sourcemutation.Operation
		mutationID string
	}{
		{name: "trash", state: sourcemutation.TrashPending, operation: sourcemutation.Trash, mutationID: authTestUUID(112)},
		{name: "restore", state: sourcemutation.RestorePending, operation: sourcemutation.Restore, mutationID: authTestUUID(113)},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubSourceMutationService{status: sourcemutation.Status{
				AssetID: assetID, CurrentRevisionID: revisionID, LibraryID: authTestUUID(114), Generation: 3,
				LifecycleState: test.state, ActiveMutation: &sourcemutation.Mutation{
					MutationID: test.mutationID, Operation: test.operation, ExecutionGeneration: 3, CreatedAt: authTestNow,
				},
			}}
			handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), SourceMutation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			path := "/api/v1/gallery/assets/" + assetID + "/source-mutation"
			requests := []*http.Request{
				authenticatedRequest(http.MethodGet, path, "", false),
				authenticatedRequest(http.MethodPost, path+"/commands",
					`{"expected_revision_id":"`+revisionID+`","expected_generation":0,"operation":"`+string(test.operation)+`"}`, true),
			}
			requests[1].Header.Set("Idempotency-Key", "pending-"+test.name)
			for _, request := range requests {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
				}
				var projected sourceMutationBrowserStatus
				if err := json.Unmarshal(response.Body.Bytes(), &projected); err != nil {
					t.Fatalf("decode response: %v; body=%s", err, response.Body.String())
				}
				if projected.AllowedOperations == nil || len(projected.AllowedOperations) != 0 {
					t.Fatalf("allowed operations = %#v; body=%s", projected.AllowedOperations, response.Body.String())
				}
				if projected.LifecycleState != test.state || projected.ActiveMutation == nil ||
					projected.ActiveMutation.MutationID != test.mutationID || projected.ActiveMutation.Operation != test.operation {
					t.Fatalf("pending status projection = %+v; body=%s", projected, response.Body.String())
				}
			}
		})
	}
}

func TestTrashRouteUsesStrictScopeAndClosedNullableProjection(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	firstLibraryID, secondLibraryID := authTestUUID(101), authTestUUID(102)
	width := 1920
	trashedAt := authTestNow.Add(-time.Hour)
	service := &stubSourceMutationService{trash: sourcemutation.TrashPage{
		Items: []sourcemutation.TrashItem{
			{AssetID: authTestUUID(103), CurrentRevisionID: authTestUUID(104), LibraryID: firstLibraryID, LibraryName: "Photos", Filename: "one.jpg", Width: &width, Height: nil, TrashedAt: trashedAt, LifecycleState: sourcemutation.Trashed, RetentionState: sourcemutation.RetentionEligible, Generation: 4},
			{AssetID: authTestUUID(105), CurrentRevisionID: authTestUUID(106), LibraryID: secondLibraryID, LibraryName: "Archive", Filename: "two.jpg", TrashedAt: trashedAt.Add(-time.Minute), LifecycleState: sourcemutation.TrashPending, RetentionState: sourcemutation.RetentionRestorable, Generation: 2},
		},
		NextCursor: "next-page",
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/trash?library_id=" + secondLibraryID + "&library_id=" + firstLibraryID + "&limit=25&cursor=opaque-cursor"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.trashCalls != 1 {
		t.Fatalf("status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.trashCalls, response.Body.String())
	}
	wantOptions := sourcemutation.TrashOptions{LibraryIDs: []string{firstLibraryID, secondLibraryID}, Limit: 25, Cursor: "opaque-cursor"}
	if !reflect.DeepEqual(service.trashOptions, wantOptions) || service.trashActor.UserID == "" || service.trashActor.SessionID == "" || service.trashActor.CSRFHash == "" || service.trashActor.RequestID == "" {
		t.Fatalf("options=%+v actor=%+v", service.trashOptions, service.trashActor)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !reflect.DeepEqual(sortedJSONKeys(document), []string{"items", "next_cursor"}) {
		t.Fatalf("top-level keys=%v", sortedJSONKeys(document))
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(document["items"], &items); err != nil || len(items) != 2 {
		t.Fatalf("items=%s err=%v", document["items"], err)
	}
	allowedWithWidth := []string{"asset_id", "current_revision_id", "filename", "generation", "library_id", "library_name", "lifecycle_state", "retention_state", "trashed_at", "width"}
	allowedWithoutDimensions := []string{"asset_id", "current_revision_id", "filename", "generation", "library_id", "library_name", "lifecycle_state", "retention_state", "trashed_at"}
	if !reflect.DeepEqual(sortedJSONKeys(items[0]), allowedWithWidth) || !reflect.DeepEqual(sortedJSONKeys(items[1]), allowedWithoutDimensions) {
		t.Fatalf("item keys=%v,%v", sortedJSONKeys(items[0]), sortedJSONKeys(items[1]))
	}
	if _, present := items[1]["width"]; present {
		t.Fatalf("nil width should remain optional: %s", items[1]["width"])
	}
	if _, present := items[1]["height"]; present {
		t.Fatalf("nil height should remain optional: %s", items[1]["height"])
	}
	if string(document["next_cursor"]) != `"next-page"` {
		t.Fatalf("next cursor=%s", document["next_cursor"])
	}
	for _, forbidden := range []string{"source_kind", "source_path", "source_object", "remote", "blob_id", "derivative", "mutation_id", "actor", "session", "url"} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatalf("trash response leaked %q: %s", forbidden, response.Body.String())
		}
	}
}

func TestTrashRouteRejectsStrictQueryAndBodyWithoutCallingService(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSourceMutationService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	validLibrary := "abcdefab-cdef-4abc-8def-abcdefabcdef"
	for _, test := range []struct {
		name  string
		path  string
		body  string
		setup func(*http.Request)
	}{
		{name: "duplicate library", path: "/api/v1/gallery/trash?library_id=" + validLibrary + "&library_id=" + validLibrary},
		{name: "uppercase library", path: "/api/v1/gallery/trash?library_id=" + strings.ToUpper(validLibrary)},
		{name: "foreign format library", path: "/api/v1/gallery/trash?library_id=not-a-uuid"},
		{name: "too many libraries", path: "/api/v1/gallery/trash?library_id=" + strings.Repeat(validLibrary+"&", 100) + validLibrary},
		{name: "repeated limit", path: "/api/v1/gallery/trash?limit=1&limit=2"},
		{name: "bad limit", path: "/api/v1/gallery/trash?limit=+1"},
		{name: "empty cursor", path: "/api/v1/gallery/trash?cursor="},
		{name: "repeated cursor", path: "/api/v1/gallery/trash?cursor=one&cursor=two"},
		{name: "unknown parameter", path: "/api/v1/gallery/trash?unexpected=1"},
		{name: "malformed escape", path: "/api/v1/gallery/trash?cursor=%zz"},
		{name: "body", path: "/api/v1/gallery/trash", body: "{}"},
		{name: "transfer encoding", path: "/api/v1/gallery/trash", setup: func(request *http.Request) { request.TransferEncoding = []string{"chunked"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			service.trashCalls = 0
			request := authenticatedRequest(http.MethodGet, test.path, test.body, false)
			if test.setup != nil {
				test.setup(request)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" || service.trashCalls != 0 || !strings.Contains(response.Body.String(), `"code":"invalid_trash_query"`) {
				t.Fatalf("status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.trashCalls, response.Body.String())
			}
		})
	}
}

func TestTrashRouteMapsAuthorizationAvailabilityAndServiceFailure(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/gallery/trash?limit=10"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "invalid service query", err: sourcemutation.ErrInvalidInput, want: http.StatusBadRequest, code: "invalid_trash_query"},
		{name: "forbidden scope", err: sourcemutation.ErrAccessDenied, want: http.StatusForbidden, code: "trash_access_forbidden"},
		{name: "unexpected failure", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "trash_query_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubSourceMutationService{trashErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}

	withoutService := New(Dependencies{Config: config.Config{}, Identity: identityService, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	response := httptest.NewRecorder()
	withoutService.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/trash", "", false))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"trash_unavailable"`) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unavailable status=%d body=%s", response.Code, response.Body.String())
	}

	unauthenticated := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: &stubSourceMutationService{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	unauthenticatedResponse := httptest.NewRecorder()
	unauthenticated.ServeHTTP(unauthenticatedResponse, httptest.NewRequest(http.MethodGet, "/api/v1/gallery/trash", nil))
	if unauthenticatedResponse.Code != http.StatusUnauthorized || unauthenticatedResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unauthenticated status=%d body=%s", unauthenticatedResponse.Code, unauthenticatedResponse.Body.String())
	}
}

func TestTrashViewPublicCapabilityRequiresIdentityAndSourceMutation(t *testing.T) {
	for _, test := range []struct {
		name string
		id   identity.Service
		view sourcemutation.Service
		want string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), view: &stubSourceMutationService{}, want: `"trash_view_enabled":true`},
		{name: "identity missing", view: &stubSourceMutationService{}, want: `"trash_view_enabled":false`},
		{name: "source mutation missing", id: authenticatedStub(identity.SystemRoleUser), want: `"trash_view_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, SourceMutation: test.view, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func sortedJSONKeys(values map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestProjectSourceMutationStatusAllowsOnlyStableFailureCodes(t *testing.T) {
	for _, code := range []string{"source.authority_lost", "source.execution_failed", "source.cancelled",
		"source.refused", "source.busy", "source.outcome_unknown"} {
		t.Run(code, func(t *testing.T) {
			projected := projectSourceMutationStatus(sourcemutation.Status{History: []sourcemutation.History{{FailureCode: code}}})
			if len(projected.History) != 1 || projected.History[0].FailureCode != code {
				t.Fatalf("failure code %q projected as %+v", code, projected.History)
			}
		})
	}
	for _, code := range []string{"worker.private_error", "private path /photos", "job.payload"} {
		t.Run("redact "+code, func(t *testing.T) {
			projected := projectSourceMutationStatus(sourcemutation.Status{History: []sourcemutation.History{{FailureCode: code}}})
			if len(projected.History) != 1 || projected.History[0].FailureCode != "" {
				t.Fatalf("unknown failure code %q projected: %+v", code, projected.History)
			}
		})
	}
}

func TestSourceMutationRoutesRejectMalformedCommandsWithoutCallingService(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSourceMutationService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + authTestUUID(92) + "/source-mutation/commands"
	base := `{"expected_revision_id":"` + authTestUUID(93) + `","expected_generation":0,"operation":"trash"}`
	for _, test := range []struct {
		name        string
		body        string
		contentType string
		configure   func(*http.Request)
		wantStatus  int
	}{
		{name: "missing key", body: base, configure: func(*http.Request) {}, wantStatus: http.StatusBadRequest},
		{name: "duplicate key", body: base, configure: func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}, wantStatus: http.StatusBadRequest},
		{name: "unknown field", body: strings.TrimSuffix(base, "}") + `,"asset_id":"` + authTestUUID(94) + `"}`, configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-unknown")
		}, wantStatus: http.StatusBadRequest},
		{name: "trailing json", body: base + `{}`, configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-trailing")
		}, wantStatus: http.StatusBadRequest},
		{name: "bad operation", body: strings.Replace(base, `"trash"`, `"purge"`, 1), configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-operation")
		}, wantStatus: http.StatusBadRequest},
		{name: "bad revision", body: strings.Replace(base, authTestUUID(93), "not-a-uuid", 1), configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-revision")
		}, wantStatus: http.StatusBadRequest},
		{name: "bad content type", body: base, contentType: "text/plain", configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-content-type")
		}, wantStatus: http.StatusUnsupportedMediaType},
		{name: "query", body: base, configure: func(request *http.Request) {
			request.URL.RawQuery = "unexpected=1"
			request.Header.Set("Idempotency-Key", "bad-query")
		}, wantStatus: http.StatusBadRequest},
		{name: "bad path", body: base, configure: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "bad-path")
			request.URL.Path = "/api/v1/gallery/assets/not-an-asset/source-mutation/commands"
		}, wantStatus: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, path, test.body, true)
			if test.contentType != "" {
				request.Header.Set("Content-Type", test.contentType)
			}
			test.configure(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), `"error"`) || service.applyCalls != 0 {
				t.Fatalf("status=%d want=%d calls=%d body=%s", response.Code, test.wantStatus, service.applyCalls, response.Body.String())
			}
		})
	}
}

func TestSourceMutationRoutesMapSafeServiceErrorsAndCapability(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	path := "/api/v1/gallery/assets/" + authTestUUID(95) + "/source-mutation"
	requestBody := `{"expected_revision_id":"` + authTestUUID(96) + `","expected_generation":0,"operation":"trash"}`
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "not found", err: sourcemutation.ErrNotFound, want: http.StatusNotFound, code: "source_mutation_not_found"},
		{name: "forbidden", err: sourcemutation.ErrAccessDenied, want: http.StatusForbidden, code: "source_mutation_forbidden"},
		{name: "unsupported", err: sourcemutation.ErrUnsupported, want: http.StatusForbidden, code: "source_mutation_unsupported"},
		{name: "invalid", err: sourcemutation.ErrInvalidInput, want: http.StatusBadRequest, code: "invalid_source_mutation_input"},
		{name: "generation", err: sourcemutation.ErrGeneration, want: http.StatusConflict, code: "source_mutation_conflict"},
		{name: "revision", err: sourcemutation.ErrRevision, want: http.StatusConflict, code: "source_mutation_conflict"},
		{name: "replay", err: sourcemutation.ErrReplayConflict, want: http.StatusConflict, code: "source_mutation_conflict"},
		{name: "internal", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "source_mutation_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubSourceMutationService{statusErr: test.err, applyErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			readResponse := httptest.NewRecorder()
			handler.ServeHTTP(readResponse, authenticatedRequest(http.MethodGet, path, "", false))
			if readResponse.Code != test.want || !strings.Contains(readResponse.Body.String(), `"code":"`+test.code+`"`) ||
				strings.Contains(readResponse.Body.String(), "private source path") {
				t.Fatalf("read status=%d want=%d body=%s", readResponse.Code, test.want, readResponse.Body.String())
			}
			writeRequest := authenticatedRequest(http.MethodPost, path+"/commands", requestBody, true)
			writeRequest.Header.Set("Idempotency-Key", "error-"+test.name)
			writeResponse := httptest.NewRecorder()
			handler.ServeHTTP(writeResponse, writeRequest)
			if writeResponse.Code != test.want || !strings.Contains(writeResponse.Body.String(), `"code":"`+test.code+`"`) ||
				strings.Contains(writeResponse.Body.String(), "private source path") {
				t.Fatalf("write status=%d want=%d body=%s", writeResponse.Code, test.want, writeResponse.Body.String())
			}
		})
	}

	withoutService := New(Dependencies{Config: config.Config{}, Identity: identityService, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodGet, path, "", false),
		authenticatedRequest(http.MethodPost, path+"/commands", requestBody, true),
	} {
		if request.Method == http.MethodPost {
			request.Header.Set("Idempotency-Key", "unavailable")
		}
		response := httptest.NewRecorder()
		withoutService.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"source_mutation_unavailable"`) {
			t.Fatalf("without service method=%s status=%d body=%s", request.Method, response.Code, response.Body.String())
		}
	}

	publicConfig := httptest.NewRecorder()
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: &stubSourceMutationService{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	handler.ServeHTTP(publicConfig, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if !strings.Contains(publicConfig.Body.String(), `"source_mutation_enabled":true`) {
		t.Fatalf("capability missing: %s", publicConfig.Body.String())
	}
}

func TestSourceMutationRoutesRejectWrongMethodsAndBodies(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSourceMutationService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	assetPath := "/api/v1/gallery/assets/" + authTestUUID(97) + "/source-mutation"
	for _, test := range []struct {
		name    string
		method  string
		path    string
		body    string
		want    int
		noStore bool
	}{
		{name: "post to status", method: http.MethodPost, path: assetPath, body: "{}", want: http.StatusNotFound},
		{name: "get commands", method: http.MethodGet, path: assetPath + "/commands", want: http.StatusNotFound},
		{name: "status query", method: http.MethodGet, path: assetPath + "?page=1", want: http.StatusBadRequest, noStore: true},
		{name: "status body", method: http.MethodGet, path: assetPath, body: "{}", want: http.StatusBadRequest, noStore: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			if test.body != "" {
				request.Header.Set("Content-Type", "application/json")
			}
			if test.method == http.MethodPost {
				request.AddCookie(&http.Cookie{Name: "carlina-session", Value: authTestSecret(2)})
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || (test.noStore && response.Header().Get("Cache-Control") != "no-store") || service.statusCalls != 0 || service.applyCalls != 0 {
				t.Fatalf("status=%d want=%d calls=(%d,%d) cache=%q body=%s", response.Code, test.want, service.statusCalls, service.applyCalls,
					response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestSourceMutationBatchRoutesStartStatusAndCommands(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	batchID := authTestUUID(110)
	firstAsset, firstRevision := authTestUUID(111), authTestUUID(112)
	secondAsset, secondRevision := authTestUUID(113), authTestUUID(114)
	service := &stubSourceMutationService{batch: sourcemutation.BatchStatus{
		BatchID: batchID, State: "queued", Generation: 1, Total: 2, Queued: 2,
		Items: []sourcemutation.BatchItemStatus{{Ordinal: 1, State: "queued"}, {Ordinal: 2, State: "failed", Code: "unavailable"}},
	}}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	start := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches",
		`{"items":[{"asset_id":"`+firstAsset+`","expected_revision_id":"`+firstRevision+`"},{"asset_id":"`+secondAsset+`","expected_revision_id":"`+secondRevision+`"}]}`, true)
	start.Header.Set("Idempotency-Key", "batch-start-1")
	startResponse := httptest.NewRecorder()
	handler.ServeHTTP(startResponse, start)
	if startResponse.Code != http.StatusOK || startResponse.Header().Get("Cache-Control") != "no-store" || service.startCalls != 1 {
		t.Fatalf("start status=%d cache=%q calls=%d body=%s", startResponse.Code, startResponse.Header().Get("Cache-Control"), service.startCalls, startResponse.Body.String())
	}
	wantItems := []sourcemutation.BatchItemInput{{AssetID: firstAsset, ExpectedRevisionID: firstRevision}, {AssetID: secondAsset, ExpectedRevisionID: secondRevision}}
	if !reflect.DeepEqual(service.batchInput.Items, wantItems) || service.batchInput.IdempotencyKey != "batch-start-1" || service.batchActor.UserID == "" || service.batchActor.SessionID == "" || service.batchActor.CSRFHash == "" || service.batchActor.RequestID == "" {
		t.Fatalf("batch input=%+v actor=%+v", service.batchInput, service.batchActor)
	}
	assertBatchResponseKeys(t, startResponse.Body.Bytes(), []string{"batch_id", "cancelled", "failed", "generation", "issued", "items", "queued", "state", "total"})
	for _, forbidden := range []string{"asset_id", "expected_revision_id", "source_path", "filename", "payload", "credential", "mutation_id", "job"} {
		if strings.Contains(startResponse.Body.String(), forbidden) {
			t.Fatalf("batch response leaked %q: %s", forbidden, startResponse.Body.String())
		}
	}

	status := authenticatedRequest(http.MethodGet, "/api/v1/gallery/source-mutation/batches/"+batchID, "", false)
	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, status)
	if statusResponse.Code != http.StatusOK || statusResponse.Header().Get("Cache-Control") != "no-store" || service.batchCalls != 1 || service.batchID != batchID {
		t.Fatalf("status status=%d cache=%q calls=%d id=%q body=%s", statusResponse.Code, statusResponse.Header().Get("Cache-Control"), service.batchCalls, service.batchID, statusResponse.Body.String())
	}

	cancel := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches/"+batchID+"/commands",
		`{"expected_generation":1,"operation":"cancel"}`, true)
	cancel.Header.Set("Idempotency-Key", "batch-cancel-1")
	cancelResponse := httptest.NewRecorder()
	handler.ServeHTTP(cancelResponse, cancel)
	if cancelResponse.Code != http.StatusOK || cancelResponse.Header().Get("Cache-Control") != "no-store" || service.commandCalls != 1 || service.batchCommand.BatchID != batchID || service.batchCommand.ExpectedGeneration != 1 || service.batchCommand.Operation != sourcemutation.BatchCancel || service.batchCommand.IdempotencyKey != "batch-cancel-1" {
		t.Fatalf("cancel status=%d calls=%d command=%+v body=%s", cancelResponse.Code, service.commandCalls, service.batchCommand, cancelResponse.Body.String())
	}

	retry := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches/"+batchID+"/commands",
		`{"expected_generation":2,"operation":"retry"}`, true)
	retry.Header.Set("Idempotency-Key", "batch-retry-1")
	retryResponse := httptest.NewRecorder()
	handler.ServeHTTP(retryResponse, retry)
	if retryResponse.Code != http.StatusOK || service.commandCalls != 2 || service.batchCommand.ExpectedGeneration != 2 || service.batchCommand.Operation != sourcemutation.BatchRetry {
		t.Fatalf("retry status=%d calls=%d command=%+v body=%s", retryResponse.Code, service.commandCalls, service.batchCommand, retryResponse.Body.String())
	}
}

func TestSourceMutationBatchRoutesRejectMalformedRequestsWithoutServiceCall(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	batchID := authTestUUID(120)
	assetID, revisionID := authTestUUID(121), authTestUUID(122)
	uppercaseBatchID := "abcdefab-cdef-4abc-8def-abcdefabcdef"
	uppercaseAssetID := "abcdefab-cdef-4abc-8def-abcdefabcdea"
	validStart := `{"items":[{"asset_id":"` + assetID + `","expected_revision_id":"` + revisionID + `"}]}`
	validCommand := `{"expected_generation":1,"operation":"cancel"}`
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		csrf       bool
		key        string
		content    string
		configure  func(*http.Request)
		wantStatus int
	}{
		{name: "start query", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches?unexpected=1", body: validStart, csrf: true, key: "start-query", wantStatus: http.StatusBadRequest},
		{name: "start missing key", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: validStart, csrf: true, wantStatus: http.StatusBadRequest},
		{name: "start repeated key", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: validStart, csrf: true, key: "one", configure: func(request *http.Request) { request.Header.Add("Idempotency-Key", "two") }, wantStatus: http.StatusBadRequest},
		{name: "start padded key", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: validStart, csrf: true, key: " padded ", wantStatus: http.StatusBadRequest},
		{name: "start uppercase asset", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: strings.Replace(validStart, assetID, strings.ToUpper(uppercaseAssetID), 1), csrf: true, key: "uppercase", wantStatus: http.StatusBadRequest},
		{name: "start unknown body field", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: strings.TrimSuffix(validStart, "}") + `,"operation":"trash"}`, csrf: true, key: "unknown", wantStatus: http.StatusBadRequest},
		{name: "start item unknown field", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: strings.Replace(validStart, `"expected_revision_id":"`+revisionID+`"}`, `"expected_revision_id":"`+revisionID+`","operation":"trash"}`, 1), csrf: true, key: "item-unknown", wantStatus: http.StatusBadRequest},
		{name: "start duplicate item", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: strings.TrimSuffix(validStart, "]}") + `,{"asset_id":"` + assetID + `","expected_revision_id":"` + revisionID + `"}]}`, csrf: true, key: "duplicate", wantStatus: http.StatusBadRequest},
		{name: "start wrong content type", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: validStart, csrf: true, key: "content", content: "text/plain", wantStatus: http.StatusUnsupportedMediaType},
		{name: "start missing csrf", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches", body: validStart, key: "csrf", wantStatus: http.StatusForbidden},
		{name: "status query", method: http.MethodGet, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "?page=1", wantStatus: http.StatusBadRequest},
		{name: "status body", method: http.MethodGet, path: "/api/v1/gallery/source-mutation/batches/" + batchID, body: "{}", content: "application/json", wantStatus: http.StatusBadRequest},
		{name: "status uppercase id", method: http.MethodGet, path: "/api/v1/gallery/source-mutation/batches/" + strings.ToUpper(uppercaseBatchID), wantStatus: http.StatusNotFound},
		{name: "command query", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands?unexpected=1", body: validCommand, csrf: true, key: "command-query", wantStatus: http.StatusBadRequest},
		{name: "command missing key", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands", body: validCommand, csrf: true, wantStatus: http.StatusBadRequest},
		{name: "command unknown field", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands", body: `{"expected_generation":1,"operation":"cancel","extra":true}`, csrf: true, key: "command-extra", wantStatus: http.StatusBadRequest},
		{name: "command zero generation", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands", body: `{"expected_generation":0,"operation":"cancel"}`, csrf: true, key: "command-zero", wantStatus: http.StatusBadRequest},
		{name: "command operation", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands", body: `{"expected_generation":1,"operation":"trash"}`, csrf: true, key: "command-operation", wantStatus: http.StatusBadRequest},
		{name: "command uppercase id", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + strings.ToUpper(uppercaseBatchID) + "/commands", body: validCommand, csrf: true, key: "command-uppercase", wantStatus: http.StatusNotFound},
		{name: "command missing csrf", method: http.MethodPost, path: "/api/v1/gallery/source-mutation/batches/" + batchID + "/commands", body: validCommand, key: "command-csrf", wantStatus: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &stubSourceMutationService{}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := authenticatedRequest(test.method, test.path, test.body, test.csrf)
			if test.content != "" {
				request.Header.Set("Content-Type", test.content)
			}
			if test.key != "" {
				request.Header.Set("Idempotency-Key", test.key)
			}
			if test.configure != nil {
				test.configure(request)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.wantStatus, response.Header().Get("Cache-Control"), response.Body.String())
			}
			if service.startCalls != 0 || service.batchCalls != 0 || service.commandCalls != 0 {
				t.Fatalf("malformed request called service: start=%d status=%d command=%d", service.startCalls, service.batchCalls, service.commandCalls)
			}
		})
	}

	items := make([]sourcemutation.BatchItemInput, 100)
	for index := range items {
		items[index] = sourcemutation.BatchItemInput{AssetID: authTestUUID(130 + index*2), ExpectedRevisionID: authTestUUID(131 + index*2)}
	}
	largeBody := struct {
		Items []struct {
			AssetID            string `json:"asset_id"`
			ExpectedRevisionID string `json:"expected_revision_id"`
		} `json:"items"`
	}{
		Items: make([]struct {
			AssetID            string `json:"asset_id"`
			ExpectedRevisionID string `json:"expected_revision_id"`
		}, len(items)),
	}
	for index, item := range items {
		largeBody.Items[index].AssetID = item.AssetID
		largeBody.Items[index].ExpectedRevisionID = item.ExpectedRevisionID
	}
	encoded, err := json.Marshal(largeBody)
	if err != nil {
		t.Fatal(err)
	}
	largeRequest := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches", string(encoded), true)
	largeRequest.Header.Set("Idempotency-Key", "one-hundred")
	largeResponse := httptest.NewRecorder()
	service := &stubSourceMutationService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	handler.ServeHTTP(largeResponse, largeRequest)
	if largeResponse.Code != http.StatusOK || service.startCalls != 1 || len(service.batchInput.Items) != 100 {
		t.Fatalf("100-item batch status=%d calls=%d items=%d body=%s", largeResponse.Code, service.startCalls, len(service.batchInput.Items), largeResponse.Body.String())
	}
}

func TestSourceMutationBatchRoutesMapErrorsAndRedactProjection(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	batchID := authTestUUID(150)
	validStart := `{"items":[{"asset_id":"` + authTestUUID(151) + `","expected_revision_id":"` + authTestUUID(152) + `"}]}`
	validCommand := `{"expected_generation":1,"operation":"cancel"}`
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "not found", err: sourcemutation.ErrNotFound, want: http.StatusNotFound, code: "source_mutation_batch_not_found"},
		{name: "forbidden", err: sourcemutation.ErrAccessDenied, want: http.StatusForbidden, code: "source_mutation_batch_forbidden"},
		{name: "invalid", err: sourcemutation.ErrInvalidInput, want: http.StatusBadRequest, code: "invalid_source_mutation_batch_input"},
		{name: "generation", err: sourcemutation.ErrGeneration, want: http.StatusConflict, code: "source_mutation_batch_conflict"},
		{name: "replay", err: sourcemutation.ErrReplayConflict, want: http.StatusConflict, code: "source_mutation_batch_conflict"},
		{name: "unsupported", err: sourcemutation.ErrUnsupported, want: http.StatusForbidden, code: "source_mutation_batch_unsupported"},
		{name: "internal", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "source_mutation_batch_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubSourceMutationService{startBatchErr: test.err, batchErr: test.err, commandErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SourceMutation: service,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			start := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches", validStart, true)
			start.Header.Set("Idempotency-Key", "error-start-"+test.name)
			startResponse := httptest.NewRecorder()
			handler.ServeHTTP(startResponse, start)
			if startResponse.Code != test.want || !strings.Contains(startResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(startResponse.Body.String(), "private source path") {
				t.Fatalf("start status=%d want=%d body=%s", startResponse.Code, test.want, startResponse.Body.String())
			}
			status := authenticatedRequest(http.MethodGet, "/api/v1/gallery/source-mutation/batches/"+batchID, "", false)
			statusResponse := httptest.NewRecorder()
			handler.ServeHTTP(statusResponse, status)
			if statusResponse.Code != test.want || !strings.Contains(statusResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(statusResponse.Body.String(), "private source path") {
				t.Fatalf("status status=%d want=%d body=%s", statusResponse.Code, test.want, statusResponse.Body.String())
			}
			command := authenticatedRequest(http.MethodPost, "/api/v1/gallery/source-mutation/batches/"+batchID+"/commands", validCommand, true)
			command.Header.Set("Idempotency-Key", "error-command-"+test.name)
			commandResponse := httptest.NewRecorder()
			handler.ServeHTTP(commandResponse, command)
			if commandResponse.Code != test.want || !strings.Contains(commandResponse.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(commandResponse.Body.String(), "private source path") {
				t.Fatalf("command status=%d want=%d body=%s", commandResponse.Code, test.want, commandResponse.Body.String())
			}
		})
	}

	projected := projectSourceMutationBatchStatus(sourcemutation.BatchStatus{
		BatchID: batchID, State: "queued", Generation: 3, Total: 2, Queued: 1, Issued: 0, Failed: 1, Cancelled: 0,
		Items: []sourcemutation.BatchItemStatus{{Ordinal: 1, State: "queued", Code: "private.path"}, {Ordinal: 2, State: "failed", Code: "unavailable"}},
	})
	if projected.Items[0].Code != "" || projected.Items[1].Code != "unavailable" {
		t.Fatalf("batch code projection=%+v", projected.Items)
	}
	assertBatchResponseKeys(t, mustJSON(t, projected), []string{"batch_id", "cancelled", "failed", "generation", "issued", "items", "queued", "state", "total"})
}

func TestSourceMutationBatchCapabilityRequiresIdentityAndService(t *testing.T) {
	for _, test := range []struct {
		name string
		id   identity.Service
		view sourcemutation.Service
		want string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), view: &stubSourceMutationService{}, want: `"source_mutation_batches_enabled":true`},
		{name: "identity missing", view: &stubSourceMutationService{}, want: `"source_mutation_batches_enabled":false`},
		{name: "service missing", id: authenticatedStub(identity.SystemRoleUser), want: `"source_mutation_batches_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, SourceMutation: test.view,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func assertBatchResponseKeys(t *testing.T, raw []byte, want []string) {
	t.Helper()
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	if !reflect.DeepEqual(sortedJSONKeys(document), want) {
		t.Fatalf("batch response keys=%v want=%v body=%s", sortedJSONKeys(document), want, raw)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type stubSourceMutationService struct {
	status        sourcemutation.Status
	statusErr     error
	applyErr      error
	trash         sourcemutation.TrashPage
	trashErr      error
	batch         sourcemutation.BatchStatus
	batchErr      error
	startBatchErr error
	commandErr    error
	statusCalls   int
	applyCalls    int
	trashCalls    int
	startCalls    int
	batchCalls    int
	commandCalls  int
	statusAssetID string
	batchID       string
	actor         sourcemutation.Actor
	input         sourcemutation.Input
	trashActor    sourcemutation.Actor
	trashOptions  sourcemutation.TrashOptions
	batchInput    sourcemutation.BatchInput
	batchCommand  sourcemutation.BatchCommandInput
	batchActor    sourcemutation.Actor
}

func (service *stubSourceMutationService) Status(_ context.Context, actor sourcemutation.Actor, assetID string) (sourcemutation.Status, error) {
	service.statusCalls++
	service.actor = actor
	service.statusAssetID = assetID
	return service.status, service.statusErr
}

func (service *stubSourceMutationService) Apply(_ context.Context, actor sourcemutation.Actor, input sourcemutation.Input) (sourcemutation.Status, error) {
	service.applyCalls++
	service.actor = actor
	service.input = input
	return service.status, service.applyErr
}

func (service *stubSourceMutationService) Trash(_ context.Context, actor sourcemutation.Actor, options sourcemutation.TrashOptions) (sourcemutation.TrashPage, error) {
	service.trashCalls++
	service.trashActor = actor
	service.trashOptions = options
	return service.trash, service.trashErr
}

func (service *stubSourceMutationService) StartBatch(_ context.Context, actor sourcemutation.Actor, input sourcemutation.BatchInput) (sourcemutation.BatchStatus, error) {
	service.startCalls++
	service.batchActor = actor
	service.batchInput = input
	return service.batch, service.startBatchErr
}

func (service *stubSourceMutationService) BatchStatus(_ context.Context, actor sourcemutation.Actor, batchID string) (sourcemutation.BatchStatus, error) {
	service.batchCalls++
	service.batchActor = actor
	service.batchID = batchID
	return service.batch, service.batchErr
}

func (service *stubSourceMutationService) ApplyBatchCommand(_ context.Context, actor sourcemutation.Actor, input sourcemutation.BatchCommandInput) (sourcemutation.BatchStatus, error) {
	service.commandCalls++
	service.batchActor = actor
	service.batchCommand = input
	return service.batch, service.commandErr
}

var _ sourcemutation.Service = (*stubSourceMutationService)(nil)
