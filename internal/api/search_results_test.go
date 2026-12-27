package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestSearchResultCreateIsActorBoundAndOpaque(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSearchResultService{created: search.ResultScope{ID: authTestUUID(90)}}
	handler := searchResultTestHandler(identityService, service)

	request := authenticatedRequest(http.MethodPost, "/api/v1/search/results",
		`{"query":" yellow flowers ","library_ids":["`+authTestUUID(8)+`"]}`, true)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" ||
		response.Body.String() != `{"result_id":"`+authTestUUID(90)+`"}`+"\n" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if service.createInput.Actor.UserID != identityService.session.User.ID || service.createInput.Actor.SessionID != identityService.session.ID ||
		service.createInput.Query != "yellow flowers" || len(service.createInput.Options.LibraryIDs) != 1 ||
		service.createInput.Options.LibraryIDs[0] != authTestUUID(8) {
		t.Fatalf("create input=%+v", service.createInput)
	}
	if strings.Contains(response.Body.String(), "flowers") || strings.Contains(response.Body.String(), "library") {
		t.Fatalf("opaque creation response leaked private search details: %s", response.Body.String())
	}
}

func TestSearchResultCreateRequiresSessionCSRFAndStrictInput(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		body   string
		csrf   bool
		status int
	}{
		{name: "unauthenticated", body: `{"query":"flower"}`, csrf: false, status: http.StatusUnauthorized},
		{name: "missing csrf", body: `{"query":"flower"}`, csrf: false, status: http.StatusForbidden},
		{name: "unknown field", body: `{"query":"flower","limit":20}`, csrf: true, status: http.StatusBadRequest},
		{name: "duplicate field", body: `{"query":"flower","query":"private"}`, csrf: true, status: http.StatusBadRequest},
		{name: "missing query", body: `{}`, csrf: true, status: http.StatusBadRequest},
		{name: "wrong query type", body: `{"query":4}`, csrf: true, status: http.StatusBadRequest},
		{name: "wrong library type", body: `{"query":"flower","library_ids":"not-an-array"}`, csrf: true, status: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			identityService := authenticatedStub(identity.SystemRoleUser)
			service := &stubSearchResultService{created: search.ResultScope{ID: authTestUUID(91)}}
			handler := searchResultTestHandler(identityService, service)
			request := authenticatedRequest(http.MethodPost, "/api/v1/search/results", test.body, test.csrf)
			if test.name == "unauthenticated" {
				request = httptest.NewRequest(http.MethodPost, "/api/v1/search/results", strings.NewReader(test.body))
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status || service.createCalls != 0 {
				t.Fatalf("status=%d want=%d create calls=%d body=%s", response.Code, test.status, service.createCalls, response.Body.String())
			}
		})
	}

	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSearchResultService{created: search.ResultScope{ID: authTestUUID(92)}}
	handler := searchResultTestHandler(identityService, service)
	manyLibraries := make([]string, maximumSearchResultLibraries+1)
	for index := range manyLibraries {
		manyLibraries[index] = `"` + authTestUUID(index+1) + `"`
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/search/results", `{"query":"flower","library_ids":[`+strings.Join(manyLibraries, ",")+"]}", true))
	if response.Code != http.StatusBadRequest || service.createCalls != 0 {
		t.Fatalf("too many libraries status=%d calls=%d body=%s", response.Code, service.createCalls, response.Body.String())
	}
}

func TestSearchResultTimelineIsActorBoundAndQueryStrict(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSearchResultService{
		scope: search.ResultTimelineScope{ResultID: authTestUUID(90), UserID: identityService.session.User.ID, SessionID: identityService.session.ID, SelectorDigest: "selector"},
		page:  catalog.TimelinePage{Items: []catalog.TimelineItem{{AssetID: authTestUUID(21), RevisionID: authTestUUID(22), Filename: "safe.jpg"}}},
	}
	handler := searchResultTestHandler(identityService, service)
	request := authenticatedRequest(http.MethodGet, "/api/v1/search/results/"+authTestUUID(90)+"?limit=7&cursor=opaque", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.pageCalls != 1 {
		t.Fatalf("status=%d cache=%q calls=%d body=%s", response.Code, response.Header().Get("Cache-Control"), service.pageCalls, response.Body.String())
	}
	if service.timelineActor.UserID != identityService.session.User.ID || service.timelineActor.SessionID != identityService.session.ID ||
		service.timelineResultID != authTestUUID(90) || service.timelineCursor != "opaque" || service.timelineLimit != 7 ||
		service.timelineScope.UserID != identityService.session.User.ID {
		t.Fatalf("timeline actor=%+v result=%q cursor=%q limit=%d scope=%+v", service.timelineActor, service.timelineResultID, service.timelineCursor, service.timelineLimit, service.timelineScope)
	}

	for _, query := range []string{"library_id=" + authTestUUID(8), "sort=capture_newest", "source_id=" + authTestUUID(9), "folder=/private", "album=" + authTestUUID(10), "place=1", "limit=1&limit=2"} {
		service.pageCalls = 0
		bad := httptest.NewRecorder()
		handler.ServeHTTP(bad, authenticatedRequest(http.MethodGet, "/api/v1/search/results/"+authTestUUID(90)+"?"+query, "", false))
		if bad.Code != http.StatusBadRequest || service.pageCalls != 0 {
			t.Fatalf("query=%q status=%d calls=%d body=%s", query, bad.Code, service.pageCalls, bad.Body.String())
		}
	}
	service.resolveErr = search.ErrResultScopeUnavailable
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/search/results/"+authTestUUID(90), "", false))
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), authTestUUID(90)) || service.pageCalls != 0 {
		t.Fatalf("unavailable result status=%d calls=%d body=%s", response.Code, service.pageCalls, response.Body.String())
	}
}

func TestSearchResultUnavailableDoesNotEchoPrivateQuery(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSearchResultService{createErr: fmt.Errorf("provider failed for private family phrase")}
	handler := searchResultTestHandler(identityService, service)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/search/results", `{"query":"private family phrase"}`, true))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "private family phrase") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestSearchResultRateGateAppliesToCreation(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &stubSearchResultService{created: search.ResultScope{ID: authTestUUID(93)}}
	dependencies := searchResultTestDependencies(identityService, service)
	dependencies.Config.SemanticSearchPerMinute = 1
	handler := New(dependencies)
	for index, wantStatus := range []int{http.StatusCreated, http.StatusTooManyRequests} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/search/results", `{"query":"flower"}`, true))
		if response.Code != wantStatus {
			t.Fatalf("attempt %d status=%d want=%d body=%s", index, response.Code, wantStatus, response.Body.String())
		}
	}
}

func TestSearchResultCapabilityRequiresCompleteSurface(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	dependencies := searchResultTestDependencies(identityService, &stubSearchResultService{})
	response := httptest.NewRecorder()
	New(dependencies).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"search_results_enabled":true`) || strings.Contains(response.Body.String(), "semantic_search_enabled") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, clear := range []func(*Dependencies){
		func(value *Dependencies) { value.SearchResults = nil },
		func(value *Dependencies) { value.SearchResultScopes = nil },
		func(value *Dependencies) { value.SearchResultPool = nil },
		func(value *Dependencies) { value.SearchResultCatalog = nil },
	} {
		value := dependencies
		clear(&value)
		response = httptest.NewRecorder()
		New(value).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
		if !strings.Contains(response.Body.String(), `"search_results_enabled":false`) {
			t.Fatalf("incomplete dependencies body=%s", response.Body.String())
		}
	}
}

type stubSearchResultService struct {
	created          search.ResultScope
	createErr        error
	createCalls      int
	createInput      search.ResultScopeCreateInput
	scope            search.ResultTimelineScope
	resolveErr       error
	page             catalog.TimelinePage
	pageErr          error
	pageCalls        int
	timelineActor    search.ResultScopeActor
	timelineResultID string
	timelineScope    catalog.SearchResultPageScope
	timelineCursor   string
	timelineLimit    int
}

func (service *stubSearchResultService) CreateResultScope(_ context.Context, input search.ResultScopeCreateInput) (search.ResultScope, error) {
	service.createCalls++
	service.createInput = input
	return service.created, service.createErr
}

func (*stubSearchResultService) CleanupExpiredResultScopes(context.Context, int) (int, error) {
	return 0, nil
}

func (service *stubSearchResultService) ResolveResultTimelineScopeInTransaction(_ context.Context, _ pgx.Tx, actor search.ResultScopeActor, resultID string) (search.ResultTimelineScope, error) {
	service.timelineActor = actor
	service.timelineResultID = resultID
	if service.resolveErr != nil {
		return search.ResultTimelineScope{}, service.resolveErr
	}
	return service.scope, nil
}

func (service *stubSearchResultService) SearchResultPageInTransaction(_ context.Context, _ pgx.Tx, scope catalog.SearchResultPageScope, cursor string, limit int) (catalog.TimelinePage, error) {
	service.pageCalls++
	service.timelineScope = scope
	service.timelineCursor = cursor
	service.timelineLimit = limit
	return service.page, service.pageErr
}

func searchResultTestDependencies(identityService identity.Service, service *stubSearchResultService) Dependencies {
	return Dependencies{
		Config: config.Config{Environment: "test", WebDirectory: ""}, Identity: identityService,
		SearchResults: service, SearchResultScopes: service,
		SearchResultPool: stubSearchResultPool{}, SearchResultCatalog: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	}
}

func searchResultTestHandler(identityService identity.Service, service *stubSearchResultService) http.Handler {
	return New(searchResultTestDependencies(identityService, service))
}

type stubSearchResultPool struct{}

func (stubSearchResultPool) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &stubSearchResultTx{}, nil
}

type stubSearchResultTx struct{ pgx.Tx }

func (*stubSearchResultTx) Commit(context.Context) error   { return nil }
func (*stubSearchResultTx) Rollback(context.Context) error { return nil }
