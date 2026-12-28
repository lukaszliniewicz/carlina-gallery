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

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func TestTaxonomyAndUserTagRoutesValidateAuthorityAndClosedBodies(t *testing.T) {
	t.Parallel()

	service := &stubTagsService{
		taxonomy: tags.TaxonomyStatus{LibraryID: authTestUUID(20), Generation: 2, VersionID: authTestUUID(21), Nodes: []tags.TaxonomyNode{}},
		userTags: tags.UserTagStatus{AssetID: authTestUUID(22), RevisionID: authTestUUID(23), LibraryID: authTestUUID(20), Tags: []tags.Tag{}, History: []tags.UserTagHistory{}},
	}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Tags: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	getTaxonomy := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, getTaxonomy)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.taxonomyCalls != 1 {
		t.Fatalf("taxonomy GET status=%d calls=%d headers=%v body=%s", response.Code, service.taxonomyCalls, response.Header(), response.Body.String())
	}

	nodeID := authTestUUID(24)
	parentID := authTestUUID(25)
	create := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy/commands",
		`{"expected_generation":2,"operation":"create","parent_node_id":"`+parentID+`","label":"Outdoor"}`, true)
	create.Header.Set("Idempotency-Key", "taxonomy-command-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, create)
	if response.Code != http.StatusOK || service.taxonomyApplyCalls != 1 {
		t.Fatalf("taxonomy POST status=%d calls=%d body=%s", response.Code, service.taxonomyApplyCalls, response.Body.String())
	}
	if service.taxonomyInput.LibraryID != authTestUUID(20) || service.taxonomyInput.ParentNodeID != parentID ||
		service.taxonomyInput.Label != "Outdoor" || service.taxonomyInput.IdempotencyKey != "taxonomy-command-1" ||
		service.taxonomyActor.CSRFHash == "" || service.taxonomyActor.RequestID == "" {
		t.Fatalf("taxonomy input/actor = %+v / %+v", service.taxonomyInput, service.taxonomyActor)
	}

	set := authenticatedRequest(http.MethodPut, "/api/v1/gallery/assets/"+authTestUUID(22)+"/user-tags",
		`{"revision_id":"`+authTestUUID(23)+`","expected_generation":0,"expected_taxonomy_generation":3,"operation":"set","node_ids":["`+nodeID+`"]}`, true)
	set.Header.Set("Idempotency-Key", "user-tags-command-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, set)
	if response.Code != http.StatusOK || service.userTagApplyCalls != 1 || service.userTagInput.AssetID != authTestUUID(22) ||
		len(service.userTagInput.NodeIDs) != 1 || service.userTagInput.NodeIDs[0] != nodeID ||
		service.userTagInput.ExpectedTaxonomyGeneration != 3 || service.userTagInput.IdempotencyKey != "user-tags-command-1" ||
		service.userTagActor.UserID == "" || service.userTagActor.SessionID == "" || service.userTagActor.CSRFHash == "" || service.userTagActor.RequestID == "" {
		t.Fatalf("user tags PUT status=%d calls=%d input=%+v actor=%+v body=%s", response.Code, service.userTagApplyCalls, service.userTagInput, service.userTagActor, response.Body.String())
	}

	for _, test := range []struct {
		name string
		body string
	}{
		{name: "missing taxonomy generation", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"operation":"set","node_ids":[]}`},
		{name: "zero taxonomy generation", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"expected_taxonomy_generation":0,"operation":"set","node_ids":[]}`},
		{name: "extra field", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"expected_taxonomy_generation":3,"operation":"set","node_ids":[],"extra":true}`},
		{name: "restore missing taxonomy generation", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"operation":"restore","restore_revision_id":"` + authTestUUID(26) + `"}`},
		{name: "restore zero taxonomy generation", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"expected_taxonomy_generation":0,"operation":"restore","restore_revision_id":"` + authTestUUID(26) + `"}`},
		{name: "restore extra field", body: `{"revision_id":"` + authTestUUID(23) + `","expected_generation":0,"expected_taxonomy_generation":3,"operation":"restore","restore_revision_id":"` + authTestUUID(26) + `","extra":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPut, "/api/v1/gallery/assets/"+authTestUUID(22)+"/user-tags", test.body, true)
			request.Header.Set("Idempotency-Key", "user-tags-invalid-"+test.name)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_user_tags_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.userTagApplyCalls != 1 {
		t.Fatalf("invalid user tag requests reached service %d times", service.userTagApplyCalls)
	}

	restore := authenticatedRequest(http.MethodPut, "/api/v1/gallery/assets/"+authTestUUID(22)+"/user-tags",
		`{"revision_id":"`+authTestUUID(23)+`","expected_generation":1,"expected_taxonomy_generation":4,"operation":"restore","restore_revision_id":"`+authTestUUID(26)+`"}`, true)
	restore.Header.Set("Idempotency-Key", "user-tags-restore-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, restore)
	if response.Code != http.StatusOK || service.userTagApplyCalls != 2 || service.userTagInput.Operation != tags.TagRestore ||
		service.userTagInput.ExpectedTaxonomyGeneration != 4 || service.userTagInput.RestoreRevisionID != authTestUUID(26) {
		t.Fatalf("restore status=%d calls=%d input=%+v body=%s", response.Code, service.userTagApplyCalls, service.userTagInput, response.Body.String())
	}

	for _, test := range []struct {
		name string
		body string
		key  func(*http.Request)
	}{
		{name: "missing idempotency", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `"`, key: func(*http.Request) {}},
		{name: "duplicate idempotency", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `"`, key: func(request *http.Request) {
			request.Header.Add("Idempotency-Key", "one")
			request.Header.Add("Idempotency-Key", "two")
		}},
		{name: "unknown field", body: `{"expected_generation":2,"operation":"deprecate","node_id":"` + nodeID + `","unknown":true}`, key: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "one")
		}},
		{name: "floating generation", body: `{"expected_generation":2.0,"operation":"deprecate","node_id":"` + nodeID + `"}`, key: func(request *http.Request) {
			request.Header.Set("Idempotency-Key", "one")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(20)+"/taxonomy/commands", test.body, true)
			test.key(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_taxonomy_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.taxonomyApplyCalls != 1 {
		t.Fatalf("invalid taxonomy requests reached service %d times", service.taxonomyApplyCalls)
	}

	missingCSRF := authenticatedRequest(http.MethodPut, "/api/v1/gallery/assets/"+authTestUUID(22)+"/user-tags",
		`{"revision_id":"`+authTestUUID(23)+`","expected_generation":0,"expected_taxonomy_generation":3,"operation":"set","node_ids":[]}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "csrf")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, missingCSRF)
	if response.Code != http.StatusForbidden || service.userTagApplyCalls != 2 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", response.Code, service.userTagApplyCalls, response.Body.String())
	}
}

func TestTaxonomyTagRoutesMapClosedErrorsAndHideAssetExistence(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	for _, test := range []struct {
		name string
		err  error
		code string
		want int
	}{
		{name: "taxonomy denied", err: tags.ErrAccessDenied, code: "taxonomy_forbidden", want: http.StatusForbidden},
		{name: "taxonomy missing", err: tags.ErrNotFound, code: "taxonomy_not_found", want: http.StatusNotFound},
		{name: "taxonomy conflict", err: tags.ErrGeneration, code: "taxonomy_conflict", want: http.StatusConflict},
		{name: "tags denied is non enumerable", err: tags.ErrAccessDenied, code: "user_tags_not_found", want: http.StatusNotFound},
		{name: "tags missing is non enumerable", err: tags.ErrNotFound, code: "user_tags_not_found", want: http.StatusNotFound},
		{name: "tags revision conflict", err: tags.ErrRevision, code: "user_tags_conflict", want: http.StatusConflict},
		{name: "unexpected is redacted", err: errors.New("private source path /srv/photos"), code: "user_tags_failed", want: http.StatusInternalServerError},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubTagsService{taxonomyErr: test.err, userTagErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: identityService, Tags: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			path := "/api/v1/libraries/" + authTestUUID(20) + "/taxonomy"
			if strings.HasPrefix(test.code, "user_tags") {
				path = "/api/v1/gallery/assets/" + authTestUUID(22) + "/user-tags"
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestTaxonomyTagsPublicConfigRequiresBothDependencies(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		id   identity.Service
		tags tags.Service
		want string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), tags: &stubTagsService{}, want: `"taxonomy_tags_enabled":true`},
		{name: "identity missing", tags: &stubTagsService{}, want: `"taxonomy_tags_enabled":false`},
		{name: "tags missing", id: authenticatedStub(identity.SystemRoleUser), want: `"taxonomy_tags_enabled":false`},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, Tags: test.tags, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubTagsService struct {
	taxonomy           tags.TaxonomyStatus
	taxonomyErr        error
	taxonomyCalls      int
	taxonomyApply      tags.TaxonomyStatus
	taxonomyApplyErr   error
	taxonomyApplyCalls int
	taxonomyActor      tags.Actor
	taxonomyInput      tags.TaxonomyInput
	userTags           tags.UserTagStatus
	userTagErr         error
	userTagCalls       int
	userTagApply       tags.UserTagStatus
	userTagApplyErr    error
	userTagApplyCalls  int
	userTagActor       tags.Actor
	userTagInput       tags.UserTagInput
}

func (*stubTagsService) FileKeywords(_ context.Context, _ tags.Actor, _, search string) (tags.FileKeywordPage, error) {
	return tags.FileKeywordPage{Keywords: []tags.FileKeyword{{NodeID: "id", Label: search, Path: []string{"Places", search}}}}, nil
}

func (service *stubTagsService) TaxonomyStatus(_ context.Context, actor tags.Actor, _ string) (tags.TaxonomyStatus, error) {
	service.taxonomyCalls++
	service.taxonomyActor = actor
	return service.taxonomy, service.taxonomyErr
}

func (service *stubTagsService) ApplyTaxonomy(_ context.Context, actor tags.Actor, input tags.TaxonomyInput) (tags.TaxonomyStatus, error) {
	service.taxonomyApplyCalls++
	service.taxonomyActor, service.taxonomyInput = actor, input
	return service.taxonomyApply, service.taxonomyApplyErr
}

func (service *stubTagsService) UserTagStatus(_ context.Context, actor tags.Actor, _ string) (tags.UserTagStatus, error) {
	service.userTagCalls++
	service.userTagActor = actor
	return service.userTags, service.userTagErr
}

func (service *stubTagsService) ApplyUserTags(_ context.Context, actor tags.Actor, input tags.UserTagInput) (tags.UserTagStatus, error) {
	service.userTagApplyCalls++
	service.userTagActor, service.userTagInput = actor, input
	return service.userTagApply, service.userTagApplyErr
}

func TestFileKeywordsAreSearchedInOneLibrary(t *testing.T) {
	t.Parallel()
	handler := New(Dependencies{
		Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Tags: &stubTagsService{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/libraries/library/keywords?search=Berlin", "", false))
	if want := `{"keywords":[{"node_id":"id","label":"Berlin","path":["Places","Berlin"]}],"more":false}`; response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want {
		t.Errorf("keywords = %d %s, want %s", response.Code, response.Body, want)
	}
	tooLong := httptest.NewRecorder()
	handler.ServeHTTP(tooLong, authenticatedRequest(http.MethodGet, "/api/v1/libraries/library/keywords?search="+strings.Repeat("x", 101), "", false))
	if tooLong.Code != http.StatusBadRequest {
		t.Errorf("long search = %d", tooLong.Code)
	}
}
