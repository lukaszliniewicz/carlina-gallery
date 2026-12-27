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
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/smartalbums"
)

func TestSmartAlbumRoutesBindSafeActorsAndExactOperations(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	libraryID := authTestUUID(40)
	albumID := authTestUUID(41)
	revisionID := authTestUUID(42)
	service := &stubSmartAlbumService{
		page:   smartalbums.Page{Albums: []smartalbums.SmartAlbum{{ID: albumID, LibraryID: libraryID, Name: "Birds", Generation: 1, HeadRevisionID: revisionID, Expression: smartalbums.Expression{Sort: smartalbums.SortCaptureNewest}, CreatedAt: authTestNow.Add(2 * time.Hour)}}},
		status: smartalbums.Status{Album: smartalbums.SmartAlbum{ID: albumID, LibraryID: libraryID, Name: "Birds", Generation: 1, HeadRevisionID: revisionID, Expression: smartalbums.Expression{Sort: smartalbums.SortCaptureNewest}, CreatedAt: authTestNow.Add(2 * time.Hour)}, History: []smartalbums.History{{RevisionID: revisionID, Generation: 1, Operation: smartalbums.Create, Expression: smartalbums.Expression{Sort: smartalbums.SortCaptureNewest}, CreatedAt: authTestNow.Add(2 * time.Hour), CreatedBy: "Alex"}}},
	}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SmartAlbums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+libraryID+"/smart-albums?limit=17", "", false))
	if listResponse.Code != http.StatusOK || service.listCalls != 1 || service.listLibraryID != libraryID || service.listLimit != 17 || !strings.Contains(listResponse.Body.String(), `"albums"`) {
		t.Fatalf("list status=%d calls=%d library=%q limit=%d body=%s", listResponse.Code, service.listCalls, service.listLibraryID, service.listLimit, listResponse.Body.String())
	}
	if listResponse.Header().Get("Cache-Control") != "no-store" || !strings.Contains(listResponse.Body.String(), `"created_at":"2026-08-04T14:00:00Z"`) {
		t.Fatalf("list projection/cache body=%s headers=%v", listResponse.Body.String(), listResponse.Header())
	}

	create := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+libraryID+"/smart-albums/commands", `{"expected_generation":0,"operation":"create","name":"Birds","expression":{"filename_terms":["bird"],"capture_after":"2026-01-01T00:00:00.000Z","exact_tag_node_ids":["`+authTestUUID(43)+`"],"sort":"capture_newest"}}`, true)
	create.Header.Set("Idempotency-Key", "smart-create-1")
	createResponse := httptest.NewRecorder()
	handler.ServeHTTP(createResponse, create)
	if createResponse.Code != http.StatusOK || service.applyCalls != 1 {
		t.Fatalf("create status=%d calls=%d body=%s", createResponse.Code, service.applyCalls, createResponse.Body.String())
	}
	if service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.CSRFHash == "" || service.actor.RequestID == "" || service.input.LibraryID != libraryID || service.input.SmartAlbumID != "" || service.input.Operation != smartalbums.Create || service.input.IdempotencyKey != "smart-create-1" || service.input.Expression.CaptureAfter == nil || service.input.Expression.CaptureAfter.Location() != time.UTC {
		t.Fatalf("create actor/input=%+v actor=%+v", service.input, service.actor)
	}
	items := authenticatedRequest(http.MethodGet, "/api/v1/smart-albums/"+albumID+"/items?limit=9", "", false)
	itemsResponse := httptest.NewRecorder()
	handler.ServeHTTP(itemsResponse, items)
	if itemsResponse.Code != http.StatusOK || service.itemCalls != 1 || service.itemAlbumID != albumID || service.itemLimit != 9 || !strings.Contains(itemsResponse.Body.String(), `"album"`) || !strings.Contains(itemsResponse.Body.String(), `"items"`) {
		t.Fatalf("items status=%d calls=%d album=%q limit=%d body=%s", itemsResponse.Code, service.itemCalls, service.itemAlbumID, service.itemLimit, itemsResponse.Body.String())
	}

	update := authenticatedRequest(http.MethodPost, "/api/v1/smart-albums/"+albumID+"/commands", `{"expected_generation":1,"operation":"update_expression","expression":{"static_album_id":"`+authTestUUID(44)+`","sort":"filename_ascending"}}`, true)
	update.Header.Set("Idempotency-Key", "smart-update-1")
	updateResponse := httptest.NewRecorder()
	handler.ServeHTTP(updateResponse, update)
	if updateResponse.Code != http.StatusOK || service.applyCalls != 2 || service.input.LibraryID != "" || service.input.SmartAlbumID != albumID || service.input.Operation != smartalbums.UpdateExpression || service.input.Name != "" || service.input.RestoreRevisionID != "" || service.input.Expression.StaticAlbumID != authTestUUID(44) {
		t.Fatalf("update status=%d calls=%d input=%+v body=%s", updateResponse.Code, service.applyCalls, service.input, updateResponse.Body.String())
	}

	for _, test := range []struct {
		name string
		body string
	}{
		{name: "body library id", body: `{"expected_generation":0,"operation":"create","name":"Birds","expression":{"sort":"capture_newest"},"library_id":"` + libraryID + `"}`},
		{name: "body smart album id", body: `{"expected_generation":1,"operation":"archive","smart_album_id":"` + albumID + `"}`},
		{name: "body idempotency key", body: `{"expected_generation":1,"operation":"archive","idempotency_key":"one"}`},
		{name: "operation fields", body: `{"expected_generation":1,"operation":"rename","expression":{"sort":"capture_newest"},"name":"New"}`},
		{name: "non UTC time", body: `{"expected_generation":1,"operation":"update_expression","expression":{"capture_after":"2026-01-01T01:00:00+01:00","sort":"capture_newest"}}`},
		{name: "unknown field", body: `{"expected_generation":1,"operation":"archive","extra":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/smart-albums/"+albumID+"/commands", test.body, true)
			request.Header.Set("Idempotency-Key", "invalid-"+test.name)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_smart_album_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	missingCSRF := authenticatedRequest(http.MethodPost, "/api/v1/smart-albums/"+albumID+"/commands", `{"expected_generation":1,"operation":"archive"}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "missing-csrf")
	missingResponse := httptest.NewRecorder()
	handler.ServeHTTP(missingResponse, missingCSRF)
	if missingResponse.Code != http.StatusForbidden || service.applyCalls != 2 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", missingResponse.Code, service.applyCalls, missingResponse.Body.String())
	}
}

func TestSmartAlbumTimestampAcceptsCanonicalMillisecondUTCOnly(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{value: `"2026-01-01T00:00:00Z"`, valid: true},
		{value: `"2026-01-01T00:00:00.000Z"`, valid: true},
		{value: `"2026-01-01T00:00:00.125Z"`, valid: true},
		{value: `"2026-01-01T00:00:00.123456Z"`, valid: false},
		{value: `"2026-01-01T01:00:00+01:00"`, valid: false},
		{value: `"2026-01-01T00:00:00.0Z"`, valid: false},
	} {
		t.Run(test.value, func(t *testing.T) {
			_, valid := decodeSmartAlbumTimestamp([]byte(test.value))
			if valid != test.valid {
				t.Fatalf("decodeSmartAlbumTimestamp(%s) valid=%t, want %t", test.value, valid, test.valid)
			}
		})
	}
}

func TestSmartAlbumRoutesMapPrivateReadsAndServiceErrors(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	albumID := authTestUUID(50)
	service := &stubSmartAlbumService{statusErr: smartalbums.ErrAccessDenied, listErr: errors.New("private source path /srv/photos")}
	handler := New(Dependencies{Config: config.Config{}, Identity: identityService, SmartAlbums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, authenticatedRequest(http.MethodGet, "/api/v1/smart-albums/"+albumID, "", false))
	if status.Code != http.StatusNotFound || !strings.Contains(status.Body.String(), `"code":"smart_album_not_found"`) || strings.Contains(status.Body.String(), "private source path") {
		t.Fatalf("status=%d body=%s", status.Code, status.Body.String())
	}
	list := httptest.NewRecorder()
	handler.ServeHTTP(list, authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+authTestUUID(51)+"/smart-albums", "", false))
	if list.Code != http.StatusInternalServerError || !strings.Contains(list.Body.String(), `"code":"smart_albums_failed"`) || strings.Contains(list.Body.String(), "private source path") {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body.String())
	}
}

func TestSmartAlbumCapabilityRequiresIdentityAndCompleteService(t *testing.T) {
	for _, test := range []struct {
		name       string
		identity   identity.Service
		service    smartalbums.Service
		wantActive bool
	}{
		{name: "both", identity: authenticatedStub(identity.SystemRoleUser), service: &stubSmartAlbumService{}, wantActive: true},
		{name: "items missing", identity: authenticatedStub(identity.SystemRoleUser), service: struct{ smartalbums.Service }{&stubSmartAlbumService{}}},
		{name: "identity missing", service: &stubSmartAlbumService{}},
		{name: "service missing", identity: authenticatedStub(identity.SystemRoleUser)},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.identity, SmartAlbums: test.service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			want := `"smart_albums_enabled":false`
			if test.wantActive {
				want = `"smart_albums_enabled":true`
			}
			if !strings.Contains(response.Body.String(), want) {
				t.Fatalf("body=%s want %s", response.Body.String(), want)
			}
		})
	}
}

type stubSmartAlbumService struct {
	page          smartalbums.Page
	status        smartalbums.Status
	listErr       error
	statusErr     error
	applyErr      error
	itemPage      smartalbums.ItemPage
	actor         smartalbums.Actor
	input         smartalbums.Input
	listCalls     int
	applyCalls    int
	listLibraryID string
	listLimit     int
	listCursor    string
	itemCalls     int
	itemAlbumID   string
	itemCursor    string
	itemLimit     int
}

func (service *stubSmartAlbumService) List(_ context.Context, actor smartalbums.Actor, libraryID, cursor string, limit int) (smartalbums.Page, error) {
	service.listCalls++
	service.actor, service.listLibraryID, service.listCursor, service.listLimit = actor, libraryID, cursor, limit
	return service.page, service.listErr
}

func (service *stubSmartAlbumService) Status(context.Context, smartalbums.Actor, string) (smartalbums.Status, error) {
	return service.status, service.statusErr
}

func (service *stubSmartAlbumService) Apply(_ context.Context, actor smartalbums.Actor, input smartalbums.Input) (smartalbums.Status, error) {
	service.applyCalls++
	service.actor, service.input = actor, input
	return service.status, service.applyErr
}

func (service *stubSmartAlbumService) Items(_ context.Context, actor smartalbums.Actor, albumID, cursor string, limit int) (smartalbums.ItemPage, error) {
	service.itemCalls++
	service.actor, service.itemAlbumID, service.itemCursor, service.itemLimit = actor, albumID, cursor, limit
	return service.itemPage, nil
}
