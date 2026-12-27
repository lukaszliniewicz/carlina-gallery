package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestSourceRoutesEnforceSessionCSRFAndReturnInventory(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSourceService{
		grants:       []source.Grant{{ID: authTestUUID(9), RootPath: "/Photos", State: "active"}},
		objects:      []source.Object{{ID: authTestUUID(10), Path: "/Photos/carlina.jxl", MediaType: "image/jxl"}},
		createResult: source.CreateGrantResult{Created: true, Grant: source.Grant{ID: authTestUUID(9), RootPath: "/Photos"}},
		scan:         source.Scan{ID: authTestUUID(11), GrantID: authTestUUID(9), State: "completed"},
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
	if scanned.Code != http.StatusOK || service.scanCalls != 1 || !strings.Contains(scanned.Body.String(), `"state":"completed"`) {
		t.Fatalf("scan status=%d calls=%d body=%s", scanned.Code, service.scanCalls, scanned.Body.String())
	}

	objects := httptest.NewRecorder()
	handler.ServeHTTP(objects, authenticatedRequest(http.MethodGet,
		"/api/v1/sources/"+authTestUUID(9)+"/objects?limit=25", "", false))
	if objects.Code != http.StatusOK || service.objectLimit != 25 || !strings.Contains(objects.Body.String(), "carlina.jxl") {
		t.Fatalf("objects status=%d limit=%d body=%s", objects.Code, service.objectLimit, objects.Body.String())
	}
}

func TestSourcePreparationStagesRouteIsStrictNoStoreAndAggregateOnly(t *testing.T) {
	t.Parallel()
	sourceID, preparationID := authTestUUID(70), authTestUUID(71)
	service := &stubSourceService{preparationStages: source.PreparationStages{
		Preparation:     source.Preparation{ID: preparationID, ScanID: authTestUUID(72), State: "enqueued", EligibleCount: 3, ProcessedCount: 3},
		ProjectionState: "clean", Queued: 1, Cached: 2, Inspecting: 1, CatalogueReady: 1, Failed: 1,
	}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	endpoint := "/api/v1/sources/" + sourceID + "/preparations/" + preparationID + "/stages"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, endpoint, "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.getPreparationStagesCalls != 1 ||
		!strings.Contains(response.Body.String(), `"projection_state":"clean"`) || strings.Contains(response.Body.String(), "cursor") || strings.Contains(response.Body.String(), "job_id") {
		t.Fatalf("status=%d headers=%v calls=%d body=%s", response.Code, response.Header(), service.getPreparationStagesCalls, response.Body.String())
	}
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodGet, endpoint+"?x=1", "", false),
		authenticatedRequest(http.MethodGet, endpoint, `{}`, false),
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, request)
		if invalid.Code != http.StatusBadRequest || service.getPreparationStagesCalls != 1 {
			t.Fatalf("invalid stages request status=%d calls=%d body=%s", invalid.Code, service.getPreparationStagesCalls, invalid.Body.String())
		}
	}
	service.preparationErr = source.ErrNotFound
	notFound := httptest.NewRecorder()
	handler.ServeHTTP(notFound, authenticatedRequest(http.MethodGet, endpoint, "", false))
	if notFound.Code != http.StatusNotFound || strings.Contains(notFound.Body.String(), preparationID) {
		t.Fatalf("not-found status=%d body=%s", notFound.Code, notFound.Body.String())
	}
}

func TestSourceIntakeActivityRouteIsStrictNoStoreAndIdentifierFree(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{intakeActivity: source.IntakeActivity{State: source.IntakeActivityPartialReady}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	endpoint := "/api/v1/source-intake-activity"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, endpoint, "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.getIntakeActivityCalls != 1 ||
		response.Body.String() != `{"state":"partial_ready"}`+"\n" || strings.Contains(response.Body.String(), "source_") || strings.Contains(response.Body.String(), "failure") {
		t.Fatalf("status=%d headers=%v calls=%d body=%s", response.Code, response.Header(), service.getIntakeActivityCalls, response.Body.String())
	}
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodGet, endpoint+"?x=1", "", false),
		authenticatedRequest(http.MethodGet, endpoint, `{}`, false),
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, request)
		if invalid.Code != http.StatusBadRequest || service.getIntakeActivityCalls != 1 {
			t.Fatalf("invalid status=%d calls=%d body=%s", invalid.Code, service.getIntakeActivityCalls, invalid.Body.String())
		}
	}
	service.intakeActivityErr = source.ErrForbidden
	forbidden := httptest.NewRecorder()
	handler.ServeHTTP(forbidden, authenticatedRequest(http.MethodGet, endpoint, "", false))
	if forbidden.Code != http.StatusForbidden || strings.Contains(forbidden.Body.String(), "source_id") || strings.Contains(forbidden.Body.String(), "binding") {
		t.Fatalf("forbidden status=%d body=%s", forbidden.Code, forbidden.Body.String())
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
		LibraryID: authTestUUID(8), State: "active", RuntimeAvailable: false,
	}}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, "/api/v1/sources", "", false))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"runtime_available":false`) ||
		strings.Contains(listed.Body.String(), "local_root_path") || strings.Contains(listed.Body.String(), "directory_fingerprint") {
		t.Fatalf("management list with unavailable provider status=%d body=%s", listed.Code, listed.Body.String())
	}
	revoked := httptest.NewRecorder()
	handler.ServeHTTP(revoked, authenticatedRequest(http.MethodDelete, "/api/v1/sources/"+sourceID, "", true))
	if revoked.Code != http.StatusNoContent || service.revokeCalls != 1 {
		t.Fatalf("management revoke status=%d calls=%d body=%s", revoked.Code, service.revokeCalls, revoked.Body.String())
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
		{source.ErrBusy, http.StatusConflict, "source_scan_busy"},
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

func TestSourceOriginalRouteStreamsAuthorizedRangesAndHead(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{originalBody: []byte{0xff, 0x0a, 1, 2, 3, 4, 5, 6}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	path := "/api/v1/sources/" + authTestUUID(9) + "/objects/" + authTestUUID(10) + "/original"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized || service.originalCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, service.originalCalls)
	}

	request := authenticatedRequest(http.MethodGet, path, "", false)
	request.Header.Set("Range", "bytes=2-4")
	request.Header.Set("If-Range", `"source-v1"`)
	partial := httptest.NewRecorder()
	handler.ServeHTTP(partial, request)
	if partial.Code != http.StatusPartialContent || !bytes.Equal(partial.Body.Bytes(), service.originalBody[2:5]) ||
		partial.Header().Get("Content-Range") != "bytes 2-4/8" || partial.Header().Get("Content-Length") != "3" ||
		partial.Header().Get("ETag") != `"source-v1"` || !strings.HasPrefix(partial.Header().Get("Content-Disposition"), "attachment") ||
		service.originalRequest.Range != "bytes=2-4" || service.originalRequest.IfRange != `"source-v1"` {
		t.Fatalf("partial status=%d headers=%v body=%v request=%+v", partial.Code, partial.Header(), partial.Body.Bytes(), service.originalRequest)
	}

	head := httptest.NewRecorder()
	handler.ServeHTTP(head, authenticatedRequest(http.MethodHead, path, "", false))
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "8" ||
		service.originalRequest.Method != http.MethodHead {
		t.Fatalf("HEAD status=%d headers=%v body=%v request=%+v", head.Code, head.Header(), head.Body.Bytes(), service.originalRequest)
	}
}

// The file changed while it was sent. The browser has to notice that the download
// is not complete.
func TestSourceOriginalThatEndsEarlyIsCutOff(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{originalBody: []byte("original"), originalEndsEarly: true}
	server := httptest.NewServer(sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service))
	defer server.Close()
	response, err := server.Client().Do(httpScanRequest(t, server.URL, http.MethodGet,
		"/api/v1/sources/"+authTestUUID(9)+"/objects/"+authTestUUID(10)+"/original"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if content, err := io.ReadAll(response.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("status %d, %q, %v, want an incomplete download", response.StatusCode, content, err)
	}
}

func TestSourceOriginalRouteClassifiesRangeAndChangedState(t *testing.T) {
	t.Parallel()
	path := "/api/v1/sources/" + authTestUUID(9) + "/objects/" + authTestUUID(10) + "/original"
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantRange  string
	}{
		{name: "range", err: source.RangeError{Size: 123}, wantStatus: http.StatusRequestedRangeNotSatisfiable,
			wantCode: "source_range_unsatisfiable", wantRange: "bytes */123"},
		{name: "changed", err: source.ErrChanged, wantStatus: http.StatusConflict, wantCode: "source_original_changed"},
		{name: "hidden", err: source.ErrNotFound, wantStatus: http.StatusNotFound, wantCode: "source_original_not_found"},
		{name: "too large", err: source.ErrTooLarge, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "source_original_too_large"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := &stubSourceService{originalErr: test.err}
			response := httptest.NewRecorder()
			sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response,
				authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantCode) ||
				response.Header().Get("Content-Range") != test.wantRange {
				t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestSourceMaterializationRoutesRequireCSRFAndReturnState(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{
		materializations: []source.Materialization{{
			ID: authTestUUID(12), SourceObjectID: authTestUUID(10), State: "requested", RequestRevision: 1,
		}},
		materializationResult: source.MaterializationResult{
			Created: true,
			Materialization: source.Materialization{
				ID: authTestUUID(12), SourceObjectID: authTestUUID(10), State: "requested", RequestRevision: 1,
			},
		},
	}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	path := "/api/v1/sources/" + authTestUUID(9) + "/objects/" + authTestUUID(10) + "/materializations"

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, path, "", false))
	if withoutCSRF.Code != http.StatusForbidden || service.materializationCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.materializationCalls)
	}
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, authenticatedRequest(http.MethodPost, path, "", true))
	if created.Code != http.StatusAccepted || service.materializationCalls != 1 ||
		!strings.Contains(created.Body.String(), `"request_revision":1`) {
		t.Fatalf("create status=%d calls=%d body=%s", created.Code, service.materializationCalls, created.Body.String())
	}
	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, path+"?limit=7", "", false))
	if listed.Code != http.StatusOK || service.materializationLimit != 7 ||
		!strings.Contains(listed.Body.String(), authTestUUID(12)) {
		t.Fatalf("list status=%d limit=%d body=%s", listed.Code, service.materializationLimit, listed.Body.String())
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
		service.activateSelectionRequestID == "" || !strings.Contains(activated.Body.String(), `"activated":true`) {
		t.Fatalf("activate status=%d headers=%v source=%q policy=%q requestID=%q body=%s", activated.Code,
			activated.Header(), service.activateSelectionGrantID, service.activateSelectionPolicyID,
			service.activateSelectionRequestID, activated.Body.String())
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

func TestSourcePreparationRoutesRequireCSRFAndExposeOnlyAggregateStatus(t *testing.T) {
	t.Parallel()
	sourceID, scanID, preparationID := authTestUUID(81), authTestUUID(82), authTestUUID(83)
	service := &stubSourceService{preparationResult: source.PreparationResult{
		Created:     true,
		Preparation: source.Preparation{ID: preparationID, ScanID: scanID, State: "queued", EligibleCount: 250},
	}, preparation: source.Preparation{ID: preparationID, ScanID: scanID, State: "enqueued", EligibleCount: 250,
		ProcessedCount: 250, EnqueuedCount: 248, ReplayedCount: 1, SkippedCount: 1}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
	root := "/api/v1/sources/" + sourceID + "/preparations"

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, root, `{"scan_id":"`+scanID+`"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.startPreparationCalls != 0 {
		t.Fatalf("start without CSRF status=%d calls=%d", withoutCSRF.Code, service.startPreparationCalls)
	}
	started := httptest.NewRecorder()
	handler.ServeHTTP(started, authenticatedRequest(http.MethodPost, root, `{"scan_id":"`+scanID+`"}`, true))
	if started.Code != http.StatusAccepted || service.startPreparationCalls != 1 ||
		service.startPreparationSourceID != sourceID || service.startPreparationInput.ScanID != scanID ||
		strings.Contains(started.Body.String(), "cursor") || strings.Contains(started.Body.String(), "object_id") {
		t.Fatalf("start status=%d source=%q input=%+v body=%s", started.Code, service.startPreparationSourceID,
			service.startPreparationInput, started.Body.String())
	}

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, root+"/"+preparationID, "", false))
	if status.Code != http.StatusOK || service.getPreparationCalls != 1 ||
		!strings.Contains(status.Body.String(), `"replayed_count":1`) {
		t.Fatalf("status=%d calls=%d body=%s", status.Code, service.getPreparationCalls, status.Body.String())
	}
	latest := httptest.NewRecorder()
	handler.ServeHTTP(latest, authenticatedRequest(http.MethodGet, root+"/latest", "", false))
	if latest.Code != http.StatusOK || service.getLatestPreparationCalls != 1 ||
		!strings.Contains(latest.Body.String(), `"replayed_count":1`) {
		t.Fatalf("latest status=%d calls=%d body=%s", latest.Code, service.getLatestPreparationCalls,
			latest.Body.String())
	}

	for _, action := range []string{"cancel", "retry"} {
		bad := httptest.NewRecorder()
		handler.ServeHTTP(bad, authenticatedRequest(http.MethodPost, root+"/"+preparationID+"/"+action, `{}`, true))
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("%s with body status=%d body=%s", action, bad.Code, bad.Body.String())
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, root+"/"+preparationID+"/"+action, "", true))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", action, response.Code, response.Body.String())
		}
	}
	if service.cancelPreparationCalls != 1 || service.retryPreparationCalls != 1 {
		t.Fatalf("action calls cancel=%d retry=%d", service.cancelPreparationCalls, service.retryPreparationCalls)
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
	grants                     []source.Grant
	objects                    []source.Object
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
	scan                       source.Scan
	createCalls                int
	revokeCalls                int
	scanCalls                  int
	objectLimit                int
	scanErr                    error
	originalBody               []byte
	originalEndsEarly          bool
	originalErr                error
	originalRequest            source.OriginalRequest
	originalCalls              int
	materializations           []source.Materialization
	materializationResult      source.MaterializationResult
	materializationCalls       int
	materializationLimit       int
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
	preparationResult          source.PreparationResult
	preparation                source.Preparation
	preparationStages          source.PreparationStages
	intakeActivity             source.IntakeActivity
	preparationErr             error
	intakeActivityErr          error
	startPreparationCalls      int
	startPreparationSourceID   string
	startPreparationInput      source.StartPreparationInput
	getPreparationCalls        int
	getPreparationStagesCalls  int
	getIntakeActivityCalls     int
	getLatestPreparationCalls  int
	cancelPreparationCalls     int
	retryPreparationCalls      int
}

func (service *stubSourceService) ListGrants(context.Context, identity.Session) ([]source.Grant, error) {
	return service.grants, nil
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
	requestID string,
) (source.SelectionActivationResult, error) {
	service.activateSelectionCalls++
	service.activateSelectionGrantID = grantID
	service.activateSelectionPolicyID = policyID
	service.activateSelectionRequestID = requestID
	return service.activationResult, nil
}

func (service *stubSourceService) ReconcileBatch(context.Context, identity.Session, string, string) (source.Scan, error) {
	service.scanCalls++
	return service.scan, service.scanErr
}

func (service *stubSourceService) ListObjects(_ context.Context, _ identity.Session, _ string, limit int) ([]source.Object, error) {
	service.objectLimit = limit
	return service.objects, nil
}

func (service *stubSourceService) OpenOriginal(_ context.Context, _ identity.Session, _, _ string,
	request source.OriginalRequest) (source.Original, error) {
	service.originalCalls++
	service.originalRequest = request
	if service.originalErr != nil {
		return source.Original{}, service.originalErr
	}
	content := service.originalBody
	status := http.StatusOK
	contentRange := ""
	if request.Range == "bytes=2-4" {
		content = service.originalBody[2:5]
		status = http.StatusPartialContent
		contentRange = "bytes 2-4/8"
	}
	body := io.Reader(bytes.NewReader(content))
	if service.originalEndsEarly {
		body = io.MultiReader(bytes.NewReader(content[:len(content)-1]), iotest.ErrReader(source.ErrChanged))
	}
	return source.Original{
		ObjectID: authTestUUID(10), Name: "carlina łąka.jxl", MediaType: "image/jxl", StatusCode: status,
		ContentLength: int64(len(content)), TotalLength: int64(len(service.originalBody)), ContentRange: contentRange,
		ETag: `"source-v1"`, Body: io.NopCloser(body),
	}, nil
}

func (service *stubSourceService) RequestMaterialization(context.Context, identity.Session, string, string,
	string) (source.MaterializationResult, error) {
	service.materializationCalls++
	return service.materializationResult, nil
}

func (service *stubSourceService) ListMaterializations(_ context.Context, _ identity.Session, _, _ string,
	limit int) ([]source.Materialization, error) {
	service.materializationLimit = limit
	return service.materializations, nil
}

func (service *stubSourceService) StartPreparation(_ context.Context, _ identity.Session, sourceID string,
	input source.StartPreparationInput, _ string,
) (source.PreparationResult, error) {
	service.startPreparationCalls++
	service.startPreparationSourceID = sourceID
	service.startPreparationInput = input
	return service.preparationResult, service.preparationErr
}

func (service *stubSourceService) GetPreparation(context.Context, identity.Session, string, string) (source.Preparation, error) {
	service.getPreparationCalls++
	return service.preparation, service.preparationErr
}

func (service *stubSourceService) GetPreparationStages(context.Context, identity.Session, string, string) (source.PreparationStages, error) {
	service.getPreparationStagesCalls++
	return service.preparationStages, service.preparationErr
}

func (service *stubSourceService) GetIntakeActivity(context.Context, identity.Session) (source.IntakeActivity, error) {
	service.getIntakeActivityCalls++
	return service.intakeActivity, service.intakeActivityErr
}

func (service *stubSourceService) GetLatestPreparation(context.Context, identity.Session, string) (source.Preparation, error) {
	service.getLatestPreparationCalls++
	return service.preparation, service.preparationErr
}

func (service *stubSourceService) CancelPreparation(context.Context, identity.Session, string, string,
	string,
) (source.Preparation, error) {
	service.cancelPreparationCalls++
	return service.preparation, service.preparationErr
}

func (service *stubSourceService) RetryPreparation(context.Context, identity.Session, string, string,
	string,
) (source.Preparation, error) {
	service.retryPreparationCalls++
	return service.preparation, service.preparationErr
}

func sourceTestHandler(identityService identity.Service, sourceService source.Service) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Sources: sourceService,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
