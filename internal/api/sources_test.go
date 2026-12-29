package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

func TestSourceRoutesEnforceSessionCSRFAndReturnInventory(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSourceService{
		grants:       []source.Grant{{ID: authTestUUID(9), RootPath: "/Photos", State: "active"}},
		createResult: source.CreateGrantResult{Created: true, Grant: source.Grant{ID: authTestUUID(9), RootPath: "/Photos"}},
	}
	handler := sourceTestHandler(identityService, service)

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/api/v1/sources", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", unauthenticated.Code)
	}

	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, "/api/v1/sources", "", false))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"root_path":"/Photos"`) {
		t.Fatalf("list status=%d body=%s", listed.Code, listed.Body.String())
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, "/api/v1/sources",
		`{"connector_account_id":"`+authTestUUID(7)+`","library_id":"`+authTestUUID(8)+`","root_path":"/Photos"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.createCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.createCalls)
	}

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, "/api/v1/sources",
		`{"connector_account_id":"`+authTestUUID(7)+`","library_id":"`+authTestUUID(8)+`","root_path":"/Photos"}`, true))
	if created.Code != http.StatusCreated || service.createCalls != 1 {
		t.Fatalf("create status=%d calls=%d body=%s", created.Code, service.createCalls, created.Body.String())
	}

	scanned := httptest.NewRecorder()
	handler.ServeHTTP(scanned, authenticatedRequest(http.MethodPost,
		"/api/v1/sources/"+authTestUUID(9)+"/scan", "", true))
	if scanned.Code != http.StatusNoContent || service.scanCalls != 1 {
		t.Fatalf("scan status=%d calls=%d body=%s", scanned.Code, service.scanCalls, scanned.Body.String())
	}
	retry := "/api/v1/sources/" + authTestUUID(9) + "/retry"
	refused, retried := httptest.NewRecorder(), httptest.NewRecorder()
	handler.ServeHTTP(refused, authenticatedRequest(http.MethodPost, retry, "", false))
	handler.ServeHTTP(retried, authenticatedRequest(http.MethodPost, retry, "", true))
	if refused.Code != http.StatusForbidden || retried.Code != http.StatusNoContent || service.retryCalls != 1 {
		t.Fatalf("retry status=%d and %d, calls=%d", refused.Code, retried.Code, service.retryCalls)
	}
	failed := httptest.NewRecorder()
	handler.ServeHTTP(failed, authenticatedRequest(http.MethodGet, "/api/v1/sources/"+authTestUUID(9)+"/failed", "", false))
	if failed.Code != http.StatusOK || !strings.Contains(failed.Body.String(), `"path":"trip/a.jpg","reason":"broken"`) {
		t.Fatalf("failed photos status=%d body=%s", failed.Code, failed.Body.String())
	}
}

func TestNextcloudDirectoryBrowseRouteRequiresCurrentSessionCSRFAndReturnsSafeProjection(t *testing.T) {
	t.Parallel()
	connectorID := authTestUUID(61)
	service := &stubSourceService{browseResult: source.BrowseNextcloudDirectoryResult{
		Path: "/Photos", Directories: []source.NextcloudDirectory{
			{Name: "Trips", Path: "/Photos/Trips"},
		}, NextCursor: "opaque-next",
	}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	endpoint := "/api/v1/connectors/nextcloud/" + connectorID + "/directories"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"path":"/Photos"}`)))
	if unauthenticated.Code != http.StatusUnauthorized || service.browseCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.browseCalls)
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, endpoint, `{"path":"/Photos"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.browseCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.browseCalls)
	}

	crossSite := authenticatedRequest(http.MethodPost, endpoint, `{"path":"/Photos"}`, true)
	crossSite.Header.Set("Origin", "https://attacker.example.test")
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	crossSiteResponse := httptest.NewRecorder()
	handler.ServeHTTP(crossSiteResponse, crossSite)
	if crossSiteResponse.Code != http.StatusForbidden || service.browseCalls != 0 {
		t.Fatalf("cross-site status=%d calls=%d", crossSiteResponse.Code, service.browseCalls)
	}

	browsed := httptest.NewRecorder()
	handler.ServeHTTP(browsed, authenticatedRequest(http.MethodPost, endpoint, `{"path":"/Photos"}`, true))
	if browsed.Code != http.StatusOK || browsed.Header().Get("Cache-Control") != "no-store" ||
		service.browseCalls != 1 || service.browseConnectorID != connectorID || service.browsePath != "/Photos" ||
		strings.Contains(browsed.Body.String(), "file_id") || !strings.Contains(browsed.Body.String(), `"directories":[{"name":"Trips","path":"/Photos/Trips"}]`) ||
		!strings.Contains(browsed.Body.String(), `"next_cursor":"opaque-next"`) || strings.Contains(browsed.Body.String(), "truncated") {
		t.Fatalf("browse status=%d headers=%v calls=%d connector=%q path=%q body=%s", browsed.Code,
			browsed.Header(), service.browseCalls, service.browseConnectorID, service.browsePath, browsed.Body.String())
	}
}

func TestNextcloudDirectoryBrowseRouteUsesExactlyOnePathOrCursor(t *testing.T) {
	t.Parallel()
	connectorID := authTestUUID(63)
	service := &stubSourceService{browseResult: source.BrowseNextcloudDirectoryResult{Path: "/Photos"}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	endpoint := "/api/v1/connectors/nextcloud/" + connectorID + "/directories"
	for _, body := range []string{`{}`, `{"path":"/Photos","cursor":"opaque"}`, `{"path":null}`, `{"cursor":null}`} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, endpoint, body, true))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_source_input") {
			t.Fatalf("body=%s status=%d response=%s", body, response.Code, response.Body.String())
		}
	}
	valid := httptest.NewRecorder()
	handler.ServeHTTP(valid, authenticatedRequest(http.MethodPost, endpoint, `{"cursor":"opaque"}`, true))
	if valid.Code != http.StatusOK || service.browseCalls != 1 || service.browsePath != "opaque" {
		t.Fatalf("cursor status=%d calls=%d path=%q body=%s", valid.Code, service.browseCalls, service.browsePath, valid.Body.String())
	}
}

func TestNextcloudDirectoryBrowseRouteRejectsInvalidJSONAndMapsSourceErrors(t *testing.T) {
	t.Parallel()
	endpoint := "/api/v1/connectors/nextcloud/" + authTestUUID(62) + "/directories"
	malformedService := &stubSourceService{}
	malformed := httptest.NewRecorder()
	sourceTestHandler(authenticatedStub(identity.SystemRoleUser), malformedService).ServeHTTP(malformed,
		authenticatedRequest(http.MethodPost, endpoint, `{"path":"/Photos","unexpected":true}`, true))
	if malformed.Code != http.StatusBadRequest || malformedService.browseCalls != 0 ||
		!strings.Contains(malformed.Body.String(), "invalid_json") {
		t.Fatalf("invalid body status=%d calls=%d body=%s", malformed.Code, malformedService.browseCalls, malformed.Body.String())
	}

	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid", err: source.ErrInvalidInput, wantStatus: http.StatusBadRequest, wantCode: "invalid_source_input"},
		{name: "not found", err: source.ErrNotFound, wantStatus: http.StatusNotFound, wantCode: "source_not_found"},
		{name: "stale cursor", err: errors.Join(errors.New("private cursor /Photos/secret"), source.ErrDirectoryBrowseCursor), wantStatus: http.StatusGone, wantCode: "source_directory_cursor_stale"},
		{name: "oversize snapshot", err: errors.Join(errors.New("private folder /Photos/secret"), source.ErrDirectoryBrowseTooLarge), wantStatus: http.StatusRequestEntityTooLarge, wantCode: "source_directory_page_too_large"},
		{name: "remote", err: fmtError(source.ErrRemote), wantStatus: http.StatusBadGateway, wantCode: "source_remote_failed"},
		{name: "timeout", err: context.DeadlineExceeded, wantStatus: http.StatusGatewayTimeout, wantCode: "source_timeout"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := &stubSourceService{browseErr: test.err}
			response := httptest.NewRecorder()
			sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response,
				authenticatedRequest(http.MethodPost, endpoint, `{"path":"/Photos"}`, true))
			if response.Code != test.wantStatus || response.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(response.Body.String(), test.wantCode) || strings.Contains(response.Body.String(), "remote failed") ||
				strings.Contains(response.Body.String(), "private") || strings.Contains(response.Body.String(), "secret") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestLocalDirectoryBrowseRouteRequiresCurrentSessionCSRFAndReturnsSafeProjection(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{localBrowseResult: source.BrowseLocalDirectoryResult{
		Path: "/2026", Directories: []source.LocalDirectory{{Name: "Trips", Path: "/2026/Trips"}}, NextCursor: "opaque-next",
	}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	endpoint := "/api/v1/sources/local-roots/photos/directories"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"path":"/2026"}`)))
	if unauthenticated.Code != http.StatusUnauthorized || service.localBrowseCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.localBrowseCalls)
	}
	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, endpoint, `{"path":"/2026"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.localBrowseCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.localBrowseCalls)
	}
	browsed := httptest.NewRecorder()
	handler.ServeHTTP(browsed, authenticatedRequest(http.MethodPost, endpoint, `{"path":"/2026"}`, true))
	if browsed.Code != http.StatusOK || browsed.Header().Get("Cache-Control") != "no-store" ||
		service.localBrowseCalls != 1 || service.localBrowseRootID != "photos" || service.localBrowsePath != "/2026" ||
		!strings.Contains(browsed.Body.String(), `"directories":[{"name":"Trips","path":"/2026/Trips"}]`) ||
		strings.Contains(browsed.Body.String(), "fingerprint") || strings.Contains(browsed.Body.String(), "inode") ||
		strings.Contains(browsed.Body.String(), "mount") || strings.Contains(browsed.Body.String(), "host") {
		t.Fatalf("browse status=%d headers=%v calls=%d root=%q path=%q body=%s", browsed.Code, browsed.Header(),
			service.localBrowseCalls, service.localBrowseRootID, service.localBrowsePath, browsed.Body.String())
	}
}

func TestLocalDirectoryBrowseRouteUsesExactlyOnePathOrCursorAndRedactsStale(t *testing.T) {
	t.Parallel()
	endpoint := "/api/v1/sources/local-roots/photos/directories"
	service := &stubSourceService{}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	for _, body := range []string{`{}`, `{"path":"/","cursor":"opaque"}`, `{"path":null}`, `{"cursor":null}`, `{"path":"/","unknown":true}`} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, endpoint, body, true))
		if response.Code != http.StatusBadRequest || service.localBrowseCalls != 0 {
			t.Fatalf("body=%s status=%d calls=%d response=%s", body, response.Code, service.localBrowseCalls, response.Body.String())
		}
	}
	continued := httptest.NewRecorder()
	handler.ServeHTTP(continued, authenticatedRequest(http.MethodPost, endpoint, `{"cursor":"opaque"}`, true))
	if continued.Code != http.StatusOK || service.localBrowseCalls != 1 || service.localBrowsePath != "opaque" {
		t.Fatalf("cursor status=%d calls=%d path=%q body=%s", continued.Code, service.localBrowseCalls, service.localBrowsePath, continued.Body.String())
	}
	service.localBrowseErr = errors.Join(errors.New("private /srv/photos"), source.ErrDirectoryBrowseCursor)
	stale := httptest.NewRecorder()
	handler.ServeHTTP(stale, authenticatedRequest(http.MethodPost, endpoint, `{"cursor":"expired"}`, true))
	if stale.Code != http.StatusGone || !strings.Contains(stale.Body.String(), "source_directory_cursor_stale") ||
		strings.Contains(stale.Body.String(), "private") || strings.Contains(stale.Body.String(), "/srv") {
		t.Fatalf("stale status=%d body=%s", stale.Code, stale.Body.String())
	}
}

func TestSourceManagementRoutesRemainAvailableWithoutLiveProvider(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(40)
	service := &stubSourceService{grants: []source.Grant{{
		ID: sourceID, SourceBindingID: sourceID, Kind: "local_readonly", RootReference: "photos",
		LibraryID: authTestUUID(8), State: "active",
		Status: source.Status{Unavailable: &source.Unavailable{Since: authTestNow, Reason: "folder_empty"}},
	}, {ID: authTestUUID(41), Kind: "local_readonly", State: "active", AlsoIn: []string{"Family"}}}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, "/api/v1/sources", "", false))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"reason":"folder_empty"`) ||
		strings.Count(listed.Body.String(), `"also_in"`) != 1 || !strings.Contains(listed.Body.String(), `"also_in":["Family"]`) ||
		strings.Contains(listed.Body.String(), "local_root_path") || strings.Contains(listed.Body.String(), "directory_fingerprint") {
		t.Fatalf("management list with unavailable provider status=%d body=%s", listed.Code, listed.Body.String())
	}
	revoked := httptest.NewRecorder()
	handler.ServeHTTP(revoked, authenticatedRequest(http.MethodDelete, "/api/v1/sources/"+sourceID, "", true))
	if revoked.Code != http.StatusNoContent || service.revokeCalls != 1 {
		t.Fatalf("management revoke status=%d calls=%d body=%s", revoked.Code, service.revokeCalls, revoked.Body.String())
	}
}

func TestLettingTheGalleryChangeAFolder(t *testing.T) {
	t.Parallel()
	full := &source.CannotChange{Reason: sourcemutation.DiskFull, Cause: errors.New("write /srv/private: no space left on device")}
	for _, test := range []struct {
		body   string
		err    error
		status int
		want   string
	}{
		{`{"may_change":true}`, nil, http.StatusOK, `"may_change":true`},
		{`{"may_change":false}`, nil, http.StatusOK, `"may_change":false`},
		{`{}`, nil, http.StatusBadRequest, "invalid_source_input"},
		{`{"may_change":true}`, full, http.StatusConflict, "folder_disk_full"},
		{`{"may_change":true}`, source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
	} {
		handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), &stubSourceService{mayChangeErr: test.err})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPatch, "/api/v1/sources/"+authTestUUID(9), test.body, true))
		if body := response.Body.String(); response.Code != test.status || !strings.Contains(body, test.want) || strings.Contains(body, "/srv/private") {
			t.Errorf("%s with %v = %d %s", test.body, test.err, response.Code, body)
		}
	}
	for reason := range folderProblems {
		response := httptest.NewRecorder()
		writeUploadError(response, httptest.NewRequest(http.MethodPost, "/", nil), Dependencies{}, "upload", &source.CannotChange{Reason: reason})
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "folder_"+reason) {
			t.Errorf("an upload with %s = %d %s", reason, response.Code, response.Body.String())
		}
	}
}

func TestChangingFolders(t *testing.T) {
	t.Parallel()
	const folders = "/api/v1/folders"
	for name, test := range map[string]struct {
		method, address, body string
		err                   error
		status                int
		answer, asked         string
	}{
		"make":      {"POST", folders, `{"in":"above","name":"Beach"}`, nil, 201, `{"folder":"new","change":"entry"}`, "make Beach in above"},
		"rename":    {"PATCH", folders + "/one", `{"name":"Beach"}`, nil, 200, `{"folder":"one","change":"entry"}`, "change one to Beach in "},
		"move":      {"PATCH", folders + "/one", `{"in":"above"}`, nil, 200, `{"folder":"one","change":"entry"}`, "change one to  in above"},
		"ask first": {"POST", folders + "/one/trash", `{}`, nil, 409, `{"photos":120,"other_files":3,"folders":2,"error":{"code":"not_confirmed"`, "trash one"},
		"trash":     {"POST", folders + "/one/trash", `{"photos":120,"other_files":3}`, nil, 200, `{"change":"entry","photos":120,"other_files":3}`, "trash one"},
		"refused":   {"PATCH", folders + "/one", `{"name":"Beach"}`, &source.FolderRefused{Reason: source.FolderNameTaken}, 409, `"name_taken"`, "change one to Beach in "},
		"read only": {"PATCH", folders + "/one", `{"name":"Beach"}`, &source.CannotChange{Reason: sourcemutation.FolderReadOnly}, 409, `"folder_read_only"`, "change one to Beach in "},
		"forbidden": {"PATCH", folders + "/one", `{"name":"Beach"}`, source.ErrForbidden, 403, `"not_allowed"`, "change one to Beach in "},
		"gone":      {"PATCH", folders + "/one", `{"name":"Beach"}`, source.ErrNotFound, 404, `"not_found"`, "change one to Beach in "},
		"bad name":  {"PATCH", folders + "/one", `{"name":"a/b"}`, source.ErrInvalidInput, 400, `"invalid_source_input"`, "change one to a/b in "},
	} {
		service := &stubSourceService{folderErr: test.err}
		response := httptest.NewRecorder()
		sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response, authenticatedRequest(test.method, test.address, test.body, true))
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.answer) || service.folder != test.asked {
			t.Errorf("%s = %d %s, asked for %q", name, response.Code, response.Body, service.folder)
		}
	}
	for _, manages := range []bool{true, false} {
		response := httptest.NewRecorder()
		sourceTestHandler(authenticatedStub(identity.SystemRoleUser), &stubSourceService{managesFiles: manages}).ServeHTTP(response,
			httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
		if want := fmt.Sprintf(`"manage_files":%t`, manages); !strings.Contains(response.Body.String(), want) {
			t.Errorf("without %s: %s", want, response.Body)
		}
	}
}

func TestConfiguredLocalRootsExposeOnlyOpaqueIDAndLabel(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{configuredRoots: []source.LocalRoot{{
		ID: "parity", Label: "Parity corpus",
	}}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/sources/local-roots", "", false))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"parity"`) ||
		!strings.Contains(response.Body.String(), `"label":"Parity corpus"`) {
		t.Fatalf("local roots status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestSourceRoutesClassifyBusyAndRemoteErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{fmtError(source.ErrRemote), http.StatusBadGateway, "source_remote_failed"},
		{source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
		{source.ErrNotFound, http.StatusNotFound, "source_not_found"},
	} {
		service := &stubSourceService{scanErr: test.err}
		handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost,
			"/api/v1/sources/"+authTestUUID(9)+"/scan", "", true))
		if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantCode) {
			t.Fatalf("error %v status=%d body=%s", test.err, response.Code, response.Body.String())
		}
	}
}

func TestSourceSelectionRoutesRequireSessionCSRFAndPlumbArguments(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(21)
	policyID := authTestUUID(22)
	definition := source.SelectionDefinition{
		Name: "No cache", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
		Rules: []source.SelectionRule{{
			Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/cache",
		}},
	}
	policy := source.SelectionPolicyVersion{
		ID: policyID, SourceBindingID: sourceID, Version: 2, Name: definition.Name,
		DefaultAction: definition.DefaultAction, CaseMode: definition.CaseMode,
		Rules: []source.SelectionPolicyRule{{
			Ordinal: 0, Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/cache",
		}},
	}
	state := source.SelectionState{
		GrantID: sourceID, SourceBindingID: sourceID, State: "active", SelectionGeneration: 3, ActivePolicy: policy,
		ActivatedAt: authTestNow,
	}
	service := &stubSourceService{
		selectionState: state,
		createSelectionResult: source.CreateSelectionPolicyResult{
			Policy: policy, Created: true,
		},
		previewSelectionResult: source.PreviewSelectionResult{
			Definition: definition, Digest: "selection-digest",
			CallerDecisions: []source.SelectionDecision{{Path: "/photo.jpg", Action: source.SelectionInclude, Included: true}},
		},
		activationResult: source.SelectionActivationResult{State: state, Activated: true, PreviousPolicyID: authTestUUID(23)},
	}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	selectionPath := "/api/v1/sources/" + sourceID + "/selection"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, selectionPath, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.getSelectionCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.getSelectionCalls)
	}

	selected := httptest.NewRecorder()
	handler.ServeHTTP(selected, authenticatedRequest(http.MethodGet, selectionPath, "", false))
	if selected.Code != http.StatusOK || selected.Header().Get("Cache-Control") != "no-store" ||
		service.getSelectionGrantID != sourceID || !strings.Contains(selected.Body.String(), `"selection_generation":3`) {
		t.Fatalf("get status=%d headers=%v grant=%q body=%s", selected.Code, selected.Header(), service.getSelectionGrantID, selected.Body.String())
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, selectionPath,
		`{"definition":{"name":"No cache","default_action":"include","case_mode":"sensitive","rules":[]}}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.createSelectionCalls != 0 {
		t.Fatalf("create without CSRF status=%d calls=%d", withoutCSRF.Code, service.createSelectionCalls)
	}

	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, selectionPath,
		`{"definition":{"name":"No cache","default_action":"include","case_mode":"sensitive","rules":[{"action":"exclude","matcher":"prefix","pattern":"/cache"}]}}`, true))
	if created.Code != http.StatusCreated || created.Header().Get("Cache-Control") != "no-store" ||
		service.createSelectionGrantID != sourceID || !reflect.DeepEqual(service.createSelectionInput.Definition, definition) ||
		service.createSelectionRequestID == "" || !strings.Contains(created.Body.String(), `"created":true`) {
		t.Fatalf("create status=%d headers=%v grant=%q input=%+v requestID=%q body=%s", created.Code, created.Header(),
			service.createSelectionGrantID, service.createSelectionInput, service.createSelectionRequestID, created.Body.String())
	}

	service.createSelectionResult.Created = false
	idempotent := httptest.NewRecorder()
	handler.ServeHTTP(idempotent, authenticatedRequest(http.MethodPost, selectionPath,
		`{"definition":{"name":"No cache","default_action":"include","case_mode":"sensitive","rules":[{"action":"exclude","matcher":"prefix","pattern":"/cache"}]}}`, true))
	if idempotent.Code != http.StatusOK || service.createSelectionCalls != 2 ||
		!strings.Contains(idempotent.Body.String(), `"created":false`) {
		t.Fatalf("idempotent status=%d calls=%d body=%s", idempotent.Code, service.createSelectionCalls, idempotent.Body.String())
	}

	previewPath := selectionPath + "/preview"
	previewWithoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(previewWithoutCSRF, authenticatedRequest(http.MethodPost, previewPath,
		`{"definition":{"name":"No cache","default_action":"include","case_mode":"sensitive","rules":[{"action":"exclude","matcher":"prefix","pattern":"/cache"}]},"samples":["/photo.jpg"]}`, false))
	if previewWithoutCSRF.Code != http.StatusForbidden || service.previewSelectionCalls != 0 {
		t.Fatalf("preview without CSRF status=%d calls=%d", previewWithoutCSRF.Code, service.previewSelectionCalls)
	}

	previewed := httptest.NewRecorder()
	handler.ServeHTTP(previewed, authenticatedRequest(http.MethodPost, previewPath,
		`{"definition":{"name":"No cache","default_action":"include","case_mode":"sensitive","rules":[{"action":"exclude","matcher":"prefix","pattern":"/cache"}]},"samples":["/photo.jpg"]}`, true))
	wantPreview := source.PreviewSelectionInput{Definition: &definition, Samples: []string{"/photo.jpg"}}
	if previewed.Code != http.StatusOK || previewed.Header().Get("Cache-Control") != "no-store" ||
		service.previewSelectionGrantID != sourceID || !reflect.DeepEqual(service.previewSelectionInput, wantPreview) ||
		!strings.Contains(previewed.Body.String(), `"selection-digest"`) {
		t.Fatalf("preview status=%d headers=%v grant=%q input=%+v body=%s", previewed.Code, previewed.Header(),
			service.previewSelectionGrantID, service.previewSelectionInput, previewed.Body.String())
	}

	activatePath := selectionPath + "/" + policyID + "/activate"
	activateWithoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(activateWithoutCSRF, authenticatedRequest(http.MethodPost, activatePath, "", false))
	if activateWithoutCSRF.Code != http.StatusForbidden || service.activateSelectionCalls != 0 {
		t.Fatalf("activate without CSRF status=%d calls=%d", activateWithoutCSRF.Code, service.activateSelectionCalls)
	}

	activated := httptest.NewRecorder()
	handler.ServeHTTP(activated, authenticatedRequest(http.MethodPost, activatePath, "", true))
	if activated.Code != http.StatusOK || activated.Header().Get("Cache-Control") != "no-store" ||
		service.activateSelectionGrantID != sourceID || service.activateSelectionPolicyID != policyID ||
		service.activateSelectionRequestID == "" || service.activateSelectionExpected != nil || !strings.Contains(activated.Body.String(), `"activated":true`) {
		t.Fatalf("activate status=%d headers=%v source=%q policy=%q requestID=%q body=%s", activated.Code,
			activated.Header(), service.activateSelectionGrantID, service.activateSelectionPolicyID,
			service.activateSelectionRequestID, activated.Body.String())
	}
	handler.ServeHTTP(httptest.NewRecorder(), authenticatedRequest(http.MethodPost, activatePath, `{"expected_generation":7}`, true))
	if expected := service.activateSelectionExpected; expected == nil || *expected != 7 {
		t.Fatalf("the rules that somebody has seen: %v", expected)
	}
}

func TestSourceSelectionRoutesRejectMalformedBodiesAndMapSourceErrors(t *testing.T) {
	t.Parallel()
	selectionPath := "/api/v1/sources/" + authTestUUID(21) + "/selection"

	service := &stubSourceService{}
	malformed := httptest.NewRecorder()
	sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(malformed,
		authenticatedRequest(http.MethodPost, selectionPath, `{"definition":`, true))
	if malformed.Code != http.StatusBadRequest || service.createSelectionCalls != 0 ||
		!strings.Contains(malformed.Body.String(), "invalid_json") {
		t.Fatalf("malformed status=%d calls=%d body=%s", malformed.Code, service.createSelectionCalls, malformed.Body.String())
	}

	for _, test := range []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{source.ErrInvalidInput, http.StatusBadRequest, "invalid_source_input"},
		{source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
		{source.ErrNotFound, http.StatusNotFound, "source_not_found"},
		{source.ErrConflict, http.StatusConflict, "source_conflict"},
		{fmtError(source.ErrRemote), http.StatusBadGateway, "source_remote_failed"},
	} {
		service := &stubSourceService{selectionErr: test.err}
		response := httptest.NewRecorder()
		sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response,
			authenticatedRequest(http.MethodGet, selectionPath, "", false))
		if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantCode) {
			t.Fatalf("error %v status=%d body=%s", test.err, response.Code, response.Body.String())
		}
		if errors.Is(test.err, source.ErrRemote) && strings.Contains(response.Body.String(), "remote failed") {
			t.Fatalf("remote error leaked status=%d body=%s", response.Code, response.Body.String())
		}
	}
}

func TestSafeSourceOriginalMediaTypeUsesCanonicalResponseTypes(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{{"photo.jpg", "image/jpeg"}, {"photo.jxl", "image/jxl"}, {"photo.avif", "image/avif"}, {"photo.webp", "IMAGE/WEBP"}, {"scan.tif", "image/tiff"}} {
		if got := safeSourceOriginalMediaType(pair[0], pair[1]); got == "application/octet-stream" {
			value := pair[1]
			t.Errorf("safeSourceOriginalMediaType(%q) = %q", value, got)
		}
	}
	for _, pair := range [][2]string{{"photo.nef", "image/x-carlina-nef"}, {"photo.cr3", "image/x-canon-cr3"}, {"photo.nef", "image/tiff"}} {
		if got := safeSourceOriginalMediaType(pair[0], pair[1]); got != "application/octet-stream" {
			value := pair[1]
			t.Errorf("safeSourceOriginalMediaType(%q) = %q, want attachment type", value, got)
		}
	}
	for _, value := range []string{"image/svg+xml", "image/svg", "text/html", "image/unknown", ""} {
		if got := safeSourceOriginalMediaType("photo.svg", value); got != "application/octet-stream" {
			t.Errorf("safeSourceOriginalMediaType(%q) = %q", value, got)
		}
	}
}

func fmtError(target error) error { return errors.Join(errors.New("remote failed"), target) }

type stubSourceService struct {
	// Methods that a test does not need.
	source.Service

	grants                     []source.Grant
	createResult               source.CreateGrantResult
	localCreateResult          source.CreateBindingResult
	configuredRoots            []source.LocalRoot
	browseResult               source.BrowseNextcloudDirectoryResult
	localBrowseResult          source.BrowseLocalDirectoryResult
	browseErr                  error
	browseCalls                int
	browseConnectorID          string
	browsePath                 string
	localBrowseCalls           int
	localBrowseRootID          string
	localBrowsePath            string
	localBrowseErr             error
	createCalls                int
	revokeCalls                int
	scanCalls                  int
	retryCalls                 int
	scanErr                    error
	mayChangeErr               error
	managesFiles               bool
	folder                     string
	folderErr                  error
	selectionState             source.SelectionState
	selectionErr               error
	getSelectionCalls          int
	getSelectionGrantID        string
	createSelectionResult      source.CreateSelectionPolicyResult
	createSelectionCalls       int
	createSelectionGrantID     string
	createSelectionInput       source.CreateSelectionPolicyInput
	createSelectionRequestID   string
	previewSelectionResult     source.PreviewSelectionResult
	previewSelectionCalls      int
	previewSelectionGrantID    string
	previewSelectionInput      source.PreviewSelectionInput
	activationResult           source.SelectionActivationResult
	activateSelectionCalls     int
	activateSelectionGrantID   string
	activateSelectionPolicyID  string
	activateSelectionRequestID string
	activateSelectionExpected  *int64
	changeOverRuns             func(context.Context)
	changeOverLook             source.ChangeOverLook
	changeOverBinding          source.Binding
	changeOverErr              error
	changeOverCalls            int
	changeOverBindingID        string
	changeOverInput            source.ChangeOverInput
	changeOverRequestID        string
	diskCopyLook               source.ChangeOverLook
	diskCopyBinding            source.Binding
	diskCopyErr                error
	diskCopyCalls              int
	diskCopyBindingID          string
	diskCopyInput              source.DiskCopyInput
	diskCopyRequestID          string
	clearDiskCopyBinding       source.Binding
	clearDiskCopyErr           error
	clearDiskCopyCalls         int
	clearDiskCopyBindingID     string
	clearDiskCopyRequestID     string
}

func (service *stubSourceService) CreateGrant(context.Context, identity.Session, source.CreateGrantInput,
	string) (source.CreateGrantResult, error) {
	service.createCalls++
	return service.createResult, nil
}

func (service *stubSourceService) RevokeGrant(context.Context, identity.Session, string, string) error {
	return nil
}

func (service *stubSourceService) ListBindings(context.Context, identity.Session) ([]source.Binding, error) {
	return service.grants, nil
}

func (service *stubSourceService) CreateLocalBinding(context.Context, identity.Session,
	source.CreateLocalBindingInput, string,
) (source.CreateBindingResult, error) {
	service.createCalls++
	return service.localCreateResult, nil
}

func (service *stubSourceService) SetMayChange(_ context.Context, _ identity.Session, id string, mayChange bool, _ string) (source.Binding, error) {
	return source.Binding{ID: id, MayChange: mayChange}, service.mayChangeErr
}

func (service *stubSourceService) ManagesFiles(context.Context) (bool, error) {
	return service.managesFiles, nil
}

func (service *stubSourceService) MakeFolder(_ context.Context, _ identity.Session, aboveID, name, _ string) (source.FolderChange, error) {
	service.folder = "make " + name + " in " + aboveID
	return source.FolderChange{Folder: "new", Change: "entry"}, service.folderErr
}

func (service *stubSourceService) ChangeFolder(_ context.Context, _ identity.Session, folderID, name, aboveID, _ string) (source.FolderChange, error) {
	service.folder = "change " + folderID + " to " + name + " in " + aboveID
	return source.FolderChange{Folder: folderID, Change: "entry"}, service.folderErr
}

func (service *stubSourceService) TrashFolder(_ context.Context, _ identity.Session, folderID string, confirmed source.Confirmed, _ string) (source.TrashedFolder, error) {
	service.folder = "trash " + folderID
	if confirmed.Photos == nil {
		return source.TrashedFolder{}, &source.FolderRefused{Reason: source.FolderNotConfirmed, Contents: source.FolderContents{Photos: 120, OtherFiles: 3, Folders: 2}}
	}
	return source.TrashedFolder{Change: "entry", Photos: *confirmed.Photos, OtherFiles: *confirmed.OtherFiles}, service.folderErr
}

func (service *stubSourceService) TakeBackFolder(_ context.Context, _ identity.Session, change changelog.Entry, _ string) error {
	service.folder = "take back " + change.ID
	return service.folderErr
}

func (service *stubSourceService) RevokeBinding(context.Context, identity.Session, string, string) error {
	service.revokeCalls++
	return nil
}

func (service *stubSourceService) ListConfiguredLocalRoots(context.Context, identity.Session) ([]source.LocalRoot, error) {
	return service.configuredRoots, nil
}

func (service *stubSourceService) BrowseLocalRootDirectory(_ context.Context, _ identity.Session, rootID,
	requestedPath string,
) (source.BrowseLocalDirectoryResult, error) {
	service.localBrowseCalls++
	service.localBrowseRootID = rootID
	service.localBrowsePath = requestedPath
	return service.localBrowseResult, service.localBrowseErr
}

func (service *stubSourceService) ContinueLocalRootDirectory(_ context.Context, _ identity.Session, rootID,
	cursor string,
) (source.BrowseLocalDirectoryResult, error) {
	service.localBrowseCalls++
	service.localBrowseRootID = rootID
	service.localBrowsePath = cursor
	return service.localBrowseResult, service.localBrowseErr
}

func (service *stubSourceService) BrowseNextcloudDirectory(_ context.Context, _ identity.Session, connectorID,
	requestedPath string,
) (source.BrowseNextcloudDirectoryResult, error) {
	service.browseCalls++
	service.browseConnectorID = connectorID
	service.browsePath = requestedPath
	return service.browseResult, service.browseErr
}

func (service *stubSourceService) ContinueNextcloudDirectory(_ context.Context, _ identity.Session, connectorID,
	cursor string,
) (source.BrowseNextcloudDirectoryResult, error) {
	service.browseCalls++
	service.browseConnectorID = connectorID
	service.browsePath = cursor
	return service.browseResult, service.browseErr
}

func (service *stubSourceService) GetSelection(_ context.Context, _ identity.Session, grantID string) (source.SelectionState, error) {
	service.getSelectionCalls++
	service.getSelectionGrantID = grantID
	return service.selectionState, service.selectionErr
}

func (service *stubSourceService) CreateSelectionPolicy(_ context.Context, _ identity.Session, grantID string,
	input source.CreateSelectionPolicyInput, requestID string,
) (source.CreateSelectionPolicyResult, error) {
	service.createSelectionCalls++
	service.createSelectionGrantID = grantID
	service.createSelectionInput = input
	service.createSelectionRequestID = requestID
	return service.createSelectionResult, nil
}

func (service *stubSourceService) PreviewSelection(_ context.Context, _ identity.Session, grantID string,
	input source.PreviewSelectionInput,
) (source.PreviewSelectionResult, error) {
	service.previewSelectionCalls++
	service.previewSelectionGrantID = grantID
	service.previewSelectionInput = input
	return service.previewSelectionResult, nil
}

func (service *stubSourceService) ActivateSelectionPolicy(_ context.Context, _ identity.Session, grantID, policyID,
	requestID string, expected *int64,
) (source.SelectionActivationResult, error) {
	service.activateSelectionExpected = expected
	service.activateSelectionCalls++
	service.activateSelectionGrantID = grantID
	service.activateSelectionPolicyID = policyID
	service.activateSelectionRequestID = requestID
	return service.activationResult, nil
}

func (service *stubSourceService) ChangeOver(ctx context.Context, _ identity.Session, bindingID string,
	input source.ChangeOverInput, requestID string,
) (source.ChangeOverLook, source.Binding, error) {
	service.changeOverCalls++
	service.changeOverBindingID = bindingID
	service.changeOverInput = input
	service.changeOverRequestID = requestID
	if service.changeOverRuns != nil {
		service.changeOverRuns(ctx)
	}
	if service.changeOverErr != nil {
		return service.changeOverLook, source.Binding{}, service.changeOverErr
	}
	return service.changeOverLook, service.changeOverBinding, nil
}

func (service *stubSourceService) SetDiskCopy(_ context.Context, _ identity.Session, bindingID string,
	input source.DiskCopyInput, requestID string,
) (source.ChangeOverLook, source.Binding, error) {
	service.diskCopyCalls++
	service.diskCopyBindingID = bindingID
	service.diskCopyInput = input
	service.diskCopyRequestID = requestID
	if service.diskCopyErr != nil {
		return service.diskCopyLook, source.Binding{}, service.diskCopyErr
	}
	return service.diskCopyLook, service.diskCopyBinding, nil
}

func (service *stubSourceService) ClearDiskCopy(_ context.Context, _ identity.Session, bindingID, requestID string) (source.Binding, error) {
	service.clearDiskCopyCalls++
	service.clearDiskCopyBindingID = bindingID
	service.clearDiskCopyRequestID = requestID
	if service.clearDiskCopyErr != nil {
		return source.Binding{}, service.clearDiskCopyErr
	}
	return service.clearDiskCopyBinding, nil
}

func (service *stubSourceService) RetryFailed(context.Context, identity.Session, string) error {
	service.retryCalls++
	return nil
}

func (service *stubSourceService) ListFailed(context.Context, identity.Session, string) ([]source.FailedPhoto, error) {
	return []source.FailedPhoto{{Name: "a.jpg", Path: "trip/a.jpg", Reason: "broken", FailedAt: authTestNow}}, nil
}

func (service *stubSourceService) LookNow(context.Context, identity.Session, string) error {
	service.scanCalls++
	return service.scanErr
}

func sourceTestHandler(identityService identity.Service, sourceService source.Service) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Sources: sourceService,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
