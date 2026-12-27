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

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestAlbumRoutesValidateSafeReadsAndStrictCommands(t *testing.T) {
	t.Parallel()
	libraryID, albumID, assetID, revisionID := authTestUUID(20), authTestUUID(21), authTestUUID(22), authTestUUID(23)
	service := &stubAlbumsService{
		page:        albums.AlbumPage{LibraryGeneration: 4, Albums: []albums.Album{{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2}}},
		status:      albums.Status{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2}},
		items:       albums.ItemPage{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips"}, Items: []albums.AlbumItem{{Ordinal: 1, Item: catalog.TimelineItem{AssetID: assetID, RevisionID: revisionID}}}},
		memberships: []albums.AssetMembership{{AlbumID: albumID, Name: "Trips", Generation: 2, Ordinal: 1}},
	}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	readCases := []struct {
		name string
		path string
		want string
	}{
		{name: "library albums", path: "/api/v1/libraries/" + libraryID + "/albums?limit=25", want: `"library_generation":4`},
		{name: "status", path: "/api/v1/albums/" + albumID, want: `"name":"Trips"`},
		{name: "items", path: "/api/v1/albums/" + albumID + "/items?cursor=next", want: `"asset_id":"` + assetID + `"`},
		{name: "asset memberships", path: "/api/v1/gallery/assets/" + assetID + "/albums", want: `"album_id":"` + albumID + `"`},
	}
	for _, test := range readCases {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, test.path, "", false)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}

	create := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+libraryID+"/albums/commands",
		`{"operation":"create","expected_generation":0,"name":"Trips"}`, true)
	create.Header.Set("Idempotency-Key", "album-create-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, create)
	if response.Code != http.StatusOK || service.applyCalls != 1 || service.input.LibraryID != libraryID ||
		service.input.Operation != albums.Create || service.input.ExpectedGeneration != 0 || service.input.IdempotencyKey != "album-create-1" ||
		service.actor.CSRFHash == "" || service.actor.RequestID == "" {
		t.Fatalf("create status=%d calls=%d input=%+v actor=%+v body=%s", response.Code, service.applyCalls, service.input, service.actor, response.Body.String())
	}

	add := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands",
		`{"operation":"add","expected_generation":2,"asset_id":"`+assetID+`","revision_id":"`+revisionID+`"}`, true)
	add.Header.Set("Idempotency-Key", "album-add-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, add)
	if response.Code != http.StatusOK || service.applyCalls != 2 || service.input.AlbumID != albumID || service.input.LibraryID != "" || service.input.Operation != albums.Add || service.input.AssetID != assetID {
		t.Fatalf("add status=%d calls=%d input=%+v body=%s", response.Code, service.applyCalls, service.input, response.Body.String())
	}

	for _, test := range []struct {
		name string
		body string
		key  func(*http.Request)
	}{
		{name: "missing operation", body: `{"name":"Trips"}`, key: func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad-1") }},
		{name: "missing generation", body: `{"operation":"create","name":"Trips"}`, key: func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad-generation") }},
		{name: "wrong route operation", body: `{"operation":"rename","name":"Trips"}`, key: func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad-2") }},
		{name: "extra field", body: `{"operation":"create","name":"Trips","unexpected":true}`, key: func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad-3") }},
		{name: "album command library scope", body: `{"library_id":"` + libraryID + `","operation":"archive","expected_generation":2}`, key: func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad-4") }},
		{name: "repeated idempotency", body: `{"operation":"create","name":"Trips"}`, key: func(r *http.Request) { r.Header.Add("Idempotency-Key", "one"); r.Header.Add("Idempotency-Key", "two") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+libraryID+"/albums/commands", test.body, true)
			test.key(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_album_input"`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	if service.applyCalls != 2 {
		t.Fatalf("invalid requests reached service: %d", service.applyCalls)
	}

	missingCSRF := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+libraryID+"/albums/commands", `{"operation":"create","expected_generation":0,"name":"Trips"}`, false)
	missingCSRF.Header.Set("Idempotency-Key", "csrf")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, missingCSRF)
	if response.Code != http.StatusForbidden || service.applyCalls != 2 {
		t.Fatalf("missing CSRF status=%d calls=%d body=%s", response.Code, service.applyCalls, response.Body.String())
	}
}

func TestAlbumRoutesSerializeAnEmptyListAsAnArray(t *testing.T) {
	t.Parallel()
	libraryID := authTestUUID(24)
	service := &stubAlbumsService{page: albums.AlbumPage{LibraryGeneration: 0}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	request := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+libraryID+"/albums", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"albums":[]`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAlbumRoutesSerializeEmptyAssetMembershipsAsArray(t *testing.T) {
	t.Parallel()
	assetID := authTestUUID(25)
	for _, test := range []struct {
		name        string
		memberships []albums.AssetMembership
	}{
		{name: "nil", memberships: nil},
		{name: "empty", memberships: []albums.AssetMembership{}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			service := &stubAlbumsService{memberships: test.memberships}
			handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/assets/"+assetID+"/albums", "", false)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(response.Body.String()) != "[]" {
				t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestAlbumRoutesNegotiateSafeCoverProjectionWithoutChangingV1(t *testing.T) {
	t.Parallel()
	libraryID, albumID, assetID, revisionID := authTestUUID(40), authTestUUID(41), authTestUUID(42), authTestUUID(43)
	cover := catalog.TimelineItem{
		AssetID: assetID, RevisionID: revisionID, LibraryID: libraryID, Filename: "cover.jpg",
		Width: 1200, Height: 800, DateBasis: "capture", Derivatives: []catalog.GalleryDerivative{},
	}
	service := &stubAlbumsService{
		page: albums.AlbumPage{LibraryGeneration: 4, Albums: []albums.Album{{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2, Cover: &cover}}},
		status: albums.Status{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2, Cover: &cover}, History: []albums.History{
			{Operation: albums.Create}, {Operation: albums.SetCover}, {Operation: albums.ClearCover}, {Operation: albums.SetCaption}, {Operation: albums.ClearCaption}, {Operation: albums.RestoreCaption}, {Operation: albums.MoveMember},
		}},
		coverPage: albums.AlbumPage{LibraryGeneration: 4, Albums: []albums.Album{{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2, Cover: &cover}}},
		coverStatus: albums.Status{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 2, Cover: &cover}, History: []albums.History{
			{Operation: albums.Create}, {Operation: albums.SetCover}, {Operation: albums.ClearCover}, {Operation: albums.SetCaption}, {Operation: albums.ClearCaption}, {Operation: albums.RestoreCaption}, {Operation: albums.MoveMember},
		}},
	}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	for _, test := range []struct {
		name               string
		projection         string
		wantCover          bool
		wantCaptionHistory bool
		wantMoveHistory    bool
	}{
		{name: "absent", wantCover: false, wantCaptionHistory: false},
		{name: "v1", projection: "1", wantCover: false, wantCaptionHistory: false},
		{name: "v2", projection: "2", wantCover: true, wantCaptionHistory: false},
		{name: "v3", projection: "3", wantCover: true, wantCaptionHistory: true, wantMoveHistory: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID, "", false)
			if test.projection != "" {
				request.Header.Set(albumProjectionHeader, test.projection)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, body)
			}
			if strings.Contains(body, "cover_asset_id") || strings.Contains(body, "source_path") || strings.Contains(body, "object_key") {
				t.Fatalf("unsafe cover projection leaked: %s", body)
			}
			if got := strings.Contains(body, `"cover":`); got != test.wantCover {
				t.Fatalf("cover present=%t want=%t body=%s", got, test.wantCover, body)
			}
			if test.wantCover {
				if !strings.Contains(body, `"operation":"set_cover"`) || !strings.Contains(body, `"operation":"clear_cover"`) {
					t.Fatalf("history lost cover operations: %s", body)
				}
			} else if strings.Contains(body, `"operation":"set_cover"`) || strings.Contains(body, `"operation":"clear_cover"`) {
				t.Fatalf("legacy history leaked cover operation: %s", body)
			}
			captionHistory := strings.Contains(body, `"operation":"set_caption"`) || strings.Contains(body, `"operation":"clear_caption"`) || strings.Contains(body, `"operation":"restore_caption"`)
			if captionHistory != test.wantCaptionHistory {
				t.Fatalf("caption history present=%t want=%t body=%s", captionHistory, test.wantCaptionHistory, body)
			}
			moveHistory := strings.Contains(body, `"operation":"move_member"`)
			if moveHistory != test.wantMoveHistory {
				t.Fatalf("move history present=%t want=%t body=%s", moveHistory, test.wantMoveHistory, body)
			}
		})
	}
	if service.statusCalls != 2 || service.coverStatusCalls != 2 {
		t.Fatalf("base status calls=%d cover status calls=%d, want 2 and 2", service.statusCalls, service.coverStatusCalls)
	}

	request := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+libraryID+"/albums", "", false)
	request.Header.Set(albumProjectionHeader, "2")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"cover":`) || service.coverListCalls != 1 {
		t.Fatalf("v2 list status=%d cover calls=%d body=%s", response.Code, service.coverListCalls, response.Body.String())
	}

	service.coverPage.Albums[0].Cover = nil
	response = httptest.NewRecorder()
	omittedCover := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+libraryID+"/albums", "", false)
	omittedCover.Header.Set(albumProjectionHeader, "2")
	handler.ServeHTTP(response, omittedCover)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"cover"`) || service.coverListCalls != 2 {
		t.Fatalf("omitted cover status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAlbumRoutesV2FallsBackToBaseServiceWithoutCoverProjection(t *testing.T) {
	t.Parallel()
	libraryID, albumID := authTestUUID(49), authTestUUID(50)
	base := &stubAlbumsService{
		page:   albums.AlbumPage{LibraryGeneration: 2, Albums: []albums.Album{{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 1}}},
		status: albums.Status{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 1}},
	}
	service := &baseOnlyAlbumsService{base: base}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	list := authenticatedRequest(http.MethodGet, "/api/v1/libraries/"+libraryID+"/albums", "", false)
	list.Header.Set(albumProjectionHeader, "2")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, list)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"cover"`) || base.coverListCalls != 0 {
		t.Fatalf("v2 base-only list status=%d body=%s cover_calls=%d", response.Code, response.Body.String(), base.coverListCalls)
	}

	status := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID, "", false)
	status.Header.Set(albumProjectionHeader, "2")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, status)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"cover"`) || base.coverStatusCalls != 0 || base.statusCalls != 1 {
		t.Fatalf("v2 base-only status status=%d body=%s cover_calls=%d base_calls=%d", response.Code, response.Body.String(), base.coverStatusCalls, base.statusCalls)
	}
}

func TestAlbumRoutesNegotiateCaptionItemsAndStatusEndpoint(t *testing.T) {
	t.Parallel()
	libraryID, albumID, assetID, revisionID := authTestUUID(51), authTestUUID(52), authTestUUID(53), authTestUUID(54)
	legacyCaption := "must be hidden"
	caption := "A safe caption"
	service := &stubAlbumsService{
		items: albums.ItemPage{
			Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips"},
			Items: []albums.AlbumItem{{Ordinal: 1, Item: catalog.TimelineItem{AssetID: assetID, RevisionID: revisionID}, Caption: &legacyCaption}},
		},
		captionItems: albums.ItemPage{
			Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips"},
			Items: []albums.AlbumItem{{Ordinal: 1, Item: catalog.TimelineItem{AssetID: assetID, RevisionID: revisionID}, Caption: &caption}},
		},
		captionStatus: albums.MemberCaptionStatus{
			AlbumID: albumID, AssetID: assetID, Generation: 2, Caption: &caption,
			CaptionRevisionID: authTestUUID(55),
			History:           []albums.MemberCaptionHistory{{RevisionID: authTestUUID(56), Generation: 1, Operation: albums.SetCaption, Caption: &caption, CreatedBy: "Contributor", CreatedAt: authTestNow}},
		},
	}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	for _, test := range []struct {
		name, projection string
		wantCaption      bool
	}{
		{name: "absent", wantCaption: false},
		{name: "v1", projection: "1", wantCaption: false},
		{name: "v2", projection: "2", wantCaption: false},
		{name: "v3", projection: "3", wantCaption: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items", "", false)
			if test.projection != "" {
				request.Header.Set(albumProjectionHeader, test.projection)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, body)
			}
			if strings.Contains(body, `"caption":"must be hidden"`) {
				t.Fatalf("legacy caption leaked: %s", body)
			}
			if strings.Contains(body, `"caption":"A safe caption"`) != test.wantCaption {
				t.Fatalf("caption present=%t want=%t body=%s", strings.Contains(body, `"caption":"A safe caption"`), test.wantCaption, body)
			}
		})
	}
	if service.captionItemsCalls != 1 {
		t.Fatalf("caption item calls=%d want 1", service.captionItemsCalls)
	}

	endpoint := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items/"+assetID+"/caption", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, endpoint)
	body := response.Body.String()
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, `"caption":"A safe caption"`) || !strings.Contains(body, `"caption_revision_id":"`+authTestUUID(55)+`"`) {
		t.Fatalf("caption status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), body)
	}
	for _, secret := range []string{"source_path", "object_key", "observed_revision_id", "session_id", "user_id", "/srv/private"} {
		if strings.Contains(body, secret) {
			t.Fatalf("caption privacy leak %q: %s", secret, body)
		}
	}

	for _, invalid := range []*http.Request{
		authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items/"+assetID+"/caption?unexpected=1", "", false),
		authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items/"+assetID+"/caption", "body", false),
		authenticatedRequest(http.MethodGet, "/api/v1/albums/not-a-uuid/items/"+assetID+"/caption", "", false),
	} {
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, invalid)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_album_input"`) {
			t.Fatalf("invalid caption request status=%d body=%s", response.Code, response.Body.String())
		}
	}

	service.statusErr = albums.ErrAccessDenied
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items/"+assetID+"/caption", "", false))
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"code":"album_not_found"`) {
		t.Fatalf("hidden caption status=%d body=%s", response.Code, response.Body.String())
	}

	baseOnly := &baseOnlyAlbumsService{base: service}
	fallbackHandler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: baseOnly, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	request := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items", "", false)
	request.Header.Set(albumProjectionHeader, "3")
	response = httptest.NewRecorder()
	fallbackHandler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"caption"`) {
		t.Fatalf("v3 fallback status=%d body=%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	fallbackHandler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/albums/"+albumID+"/items/"+assetID+"/caption", "", false))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"caption_unavailable"`) {
		t.Fatalf("caption unavailable status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAlbumRoutesRejectUnknownOrRepeatedCoverProjectionHeader(t *testing.T) {
	t.Parallel()
	service := &stubAlbumsService{}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, test := range []struct {
		name  string
		setup func(*http.Request)
	}{
		{name: "unknown", setup: func(request *http.Request) { request.Header.Set(albumProjectionHeader, "4") }},
		{name: "whitespace", setup: func(request *http.Request) { request.Header.Set(albumProjectionHeader, " 2") }},
		{name: "repeated", setup: func(request *http.Request) {
			request.Header.Add(albumProjectionHeader, "2")
			request.Header.Add(albumProjectionHeader, "2")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, "/api/v1/albums/"+authTestUUID(44), "", false)
			test.setup(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_album_input"`) || service.statusCalls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, service.statusCalls, response.Body.String())
			}
		})
	}
}

func TestAlbumRoutesMapCoverCommandsStrictly(t *testing.T) {
	t.Parallel()
	libraryID, albumID, assetID, revisionID := authTestUUID(45), authTestUUID(46), authTestUUID(47), authTestUUID(48)
	service := &stubAlbumsService{status: albums.Status{Album: albums.Album{ID: albumID, LibraryID: libraryID, Name: "Trips", Generation: 3}, History: []albums.History{
		{Operation: albums.Create}, {Operation: albums.SetCover}, {Operation: albums.ClearCover}, {Operation: albums.SetCaption}, {Operation: albums.ClearCaption}, {Operation: albums.RestoreCaption}, {Operation: albums.MoveMember},
	}}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, test := range []struct {
		name      string
		body      string
		operation albums.Operation
		asset     string
		revision  string
	}{
		{name: "set cover", body: `{"operation":"set_cover","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`, operation: albums.SetCover, asset: assetID, revision: revisionID},
		{name: "clear cover", body: `{"operation":"clear_cover","expected_generation":4}`, operation: albums.ClearCover},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", test.body, true)
			request.Header.Set("Idempotency-Key", "cover-"+test.name)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || service.input.Operation != test.operation || service.input.AssetID != test.asset || service.input.RevisionID != test.revision || strings.Contains(response.Body.String(), `"operation":"set_cover"`) || strings.Contains(response.Body.String(), `"operation":"set_caption"`) || strings.Contains(response.Body.String(), `"cover"`) {
				t.Fatalf("status=%d input=%+v body=%s", response.Code, service.input, response.Body.String())
			}
		})
	}
	for _, body := range []string{
		`{"operation":"set_cover","expected_generation":3,"asset_id":"` + assetID + `"}`,
		`{"operation":"clear_cover","expected_generation":3,"asset_id":"` + assetID + `"}`,
		`{"operation":"clear_cover","expected_generation":3,"revision_id":"` + revisionID + `"}`,
	} {
		request := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", body, true)
		request.Header.Set("Idempotency-Key", "cover-invalid")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_album_input"`) {
			t.Fatalf("invalid cover command status=%d body=%s", response.Code, response.Body.String())
		}
	}

	captionCommands := []struct {
		name      string
		body      string
		operation albums.Operation
		caption   string
		expected  int64
		restore   string
	}{
		{name: "set caption", body: `{"operation":"set_caption","expected_generation":3,"expected_caption_generation":0,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","caption":"A caption"}`, operation: albums.SetCaption, caption: "A caption", expected: 0},
		{name: "clear caption", body: `{"operation":"clear_caption","expected_generation":4,"expected_caption_generation":1,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`, operation: albums.ClearCaption, expected: 1},
		{name: "restore caption", body: `{"operation":"restore_caption","expected_generation":5,"expected_caption_generation":2,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","restore_caption_revision_id":"` + authTestUUID(57) + `"}`, operation: albums.RestoreCaption, expected: 2, restore: authTestUUID(57)},
	}
	for _, test := range captionCommands {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", test.body, true)
			request.Header.Set("Idempotency-Key", "caption-"+test.name)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || service.input.Operation != test.operation || service.input.AssetID != assetID || service.input.RevisionID != revisionID || service.input.ExpectedCaptionGeneration != test.expected || service.input.Caption != test.caption || service.input.RestoreCaptionRevisionID != test.restore {
				t.Fatalf("status=%d input=%+v body=%s", response.Code, service.input, response.Body.String())
			}
		})
	}
	for _, test := range []struct {
		name          string
		body          string
		beforeOrdinal int64
	}{
		{name: "move before ordinal", body: `{"operation":"move_member","expected_generation":6,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","before_ordinal":3}`, beforeOrdinal: 3},
		{name: "move to end", body: `{"operation":"move_member","expected_generation":7,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", test.body, true)
			request.Header.Set("Idempotency-Key", "move-"+test.name)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || service.input.Operation != albums.MoveMember || service.input.AssetID != assetID || service.input.RevisionID != revisionID || service.input.BeforeOrdinal != test.beforeOrdinal {
				t.Fatalf("status=%d input=%+v body=%s", response.Code, service.input, response.Body.String())
			}
		})
	}
	largeCaption := strings.Repeat("😀", 1000)
	largeRequest := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", `{"operation":"set_caption","expected_generation":3,"expected_caption_generation":0,"asset_id":"`+assetID+`","revision_id":"`+revisionID+`","caption":"`+largeCaption+`"}`, true)
	largeRequest.Header.Set("Idempotency-Key", "caption-large")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, largeRequest)
	if response.Code != http.StatusOK || len(service.input.Caption) != len(largeCaption) {
		t.Fatalf("large caption status=%d bytes=%d want=%d body=%s", response.Code, len(service.input.Caption), len(largeCaption), response.Body.String())
	}
	for _, body := range []string{
		`{"operation":"set_caption","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","caption":"A caption"}`,
		`{"operation":"set_caption","expected_generation":3,"expected_caption_generation":-1,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","caption":"A caption"}`,
		`{"operation":"set_caption","expected_generation":3,"expected_caption_generation":0,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`,
		`{"operation":"clear_caption","expected_generation":3,"expected_caption_generation":0,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`,
		`{"operation":"clear_caption","expected_generation":3,"expected_caption_generation":1,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","caption":"unexpected"}`,
		`{"operation":"restore_caption","expected_generation":3,"expected_caption_generation":1,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`,
		`{"operation":"restore_caption","expected_generation":3,"expected_caption_generation":1,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","restore_caption_revision_id":"` + authTestUUID(57) + `","caption":"unexpected"}`,
		`{"operation":"add","expected_generation":3,"expected_caption_generation":0,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `"}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `"}`,
		`{"operation":"move_member","expected_generation":3,"revision_id":"` + revisionID + `"}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","before_ordinal":0}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","before_ordinal":-1}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","before_ordinal":9007199254740992}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","rank":1}`,
		`{"operation":"move_member","expected_generation":3,"asset_id":"` + assetID + `","revision_id":"` + revisionID + `","expected_order_generation":1}`,
	} {
		request := authenticatedRequest(http.MethodPost, "/api/v1/albums/"+albumID+"/commands", body, true)
		request.Header.Set("Idempotency-Key", "caption-invalid")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_album_input"`) {
			t.Fatalf("invalid caption command status=%d body=%s", response.Code, response.Body.String())
		}
	}
}

func TestAlbumRoutesMapDomainErrorsWithoutLeakingDetails(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "forbidden list", err: albums.ErrAccessDenied, want: http.StatusForbidden, code: "albums_forbidden"},
		{name: "missing status", err: albums.ErrNotFound, want: http.StatusNotFound, code: "album_not_found"},
		{name: "cursor", err: albums.ErrCursor, want: http.StatusBadRequest, code: "invalid_album_cursor"},
		{name: "generation", err: albums.ErrGeneration, want: http.StatusConflict, code: "album_conflict"},
		{name: "redacted", err: errors.New("private source path /srv/photos"), want: http.StatusInternalServerError, code: "albums_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &stubAlbumsService{listErr: test.err, statusErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), Albums: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			path := "/api/v1/libraries/" + authTestUUID(20) + "/albums"
			if test.name != "forbidden list" {
				path = "/api/v1/albums/" + authTestUUID(21)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "private source path") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestAlbumPublicConfigRequiresBothDependencies(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		id           identity.Service
		service      albums.Service
		want         string
		wantCovers   string
		wantCaptions string
		wantReorder  string
	}{
		{name: "both", id: authenticatedStub(identity.SystemRoleUser), service: &stubAlbumsService{}, want: `"albums_enabled":true`, wantCovers: `"album_covers_enabled":true`, wantCaptions: `"album_captions_enabled":true`, wantReorder: `"album_reorder_enabled":true`},
		{name: "identity missing", service: &stubAlbumsService{}, want: `"albums_enabled":false`, wantCovers: `"album_covers_enabled":false`, wantCaptions: `"album_captions_enabled":false`, wantReorder: `"album_reorder_enabled":false`},
		{name: "albums missing", id: authenticatedStub(identity.SystemRoleUser), service: nil, want: `"albums_enabled":false`, wantCovers: `"album_covers_enabled":false`, wantCaptions: `"album_captions_enabled":false`, wantReorder: `"album_reorder_enabled":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Config: config.Config{}, Identity: test.id, Albums: test.service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) || !strings.Contains(response.Body.String(), test.wantCovers) || !strings.Contains(response.Body.String(), test.wantCaptions) || !strings.Contains(response.Body.String(), test.wantReorder) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

type stubAlbumsService struct {
	page               albums.AlbumPage
	status             albums.Status
	items              albums.ItemPage
	coverPage          albums.AlbumPage
	coverStatus        albums.Status
	captionItems       albums.ItemPage
	captionStatus      albums.MemberCaptionStatus
	memberships        []albums.AssetMembership
	listErr            error
	statusErr          error
	itemsErr           error
	membershipErr      error
	applyErr           error
	applyCalls         int
	statusCalls        int
	coverListCalls     int
	coverStatusCalls   int
	captionItemsCalls  int
	captionStatusCalls int
	actor              albums.Actor
	input              albums.Input
}

// baseOnlyAlbumsService models a rolling-upgrade server whose service still
// implements the original albums.Service but not the optional cover seam.
type baseOnlyAlbumsService struct{ base *stubAlbumsService }

func (service *baseOnlyAlbumsService) List(ctx context.Context, actor albums.Actor, libraryID, cursor string, limit int) (albums.AlbumPage, error) {
	return service.base.List(ctx, actor, libraryID, cursor, limit)
}
func (service *baseOnlyAlbumsService) Status(ctx context.Context, actor albums.Actor, albumID string) (albums.Status, error) {
	return service.base.Status(ctx, actor, albumID)
}
func (service *baseOnlyAlbumsService) Items(ctx context.Context, actor albums.Actor, albumID, cursor string, limit int) (albums.ItemPage, error) {
	return service.base.Items(ctx, actor, albumID, cursor, limit)
}
func (service *baseOnlyAlbumsService) Apply(ctx context.Context, actor albums.Actor, input albums.Input) (albums.Status, error) {
	return service.base.Apply(ctx, actor, input)
}
func (service *baseOnlyAlbumsService) AssetMemberships(ctx context.Context, actor albums.Actor, assetID string) ([]albums.AssetMembership, error) {
	return service.base.AssetMemberships(ctx, actor, assetID)
}

func (service *stubAlbumsService) List(context.Context, albums.Actor, string, string, int) (albums.AlbumPage, error) {
	return service.page, service.listErr
}
func (service *stubAlbumsService) Status(context.Context, albums.Actor, string) (albums.Status, error) {
	service.statusCalls++
	return service.status, service.statusErr
}
func (service *stubAlbumsService) ListWithCovers(context.Context, albums.Actor, string, string, int) (albums.AlbumPage, error) {
	service.coverListCalls++
	return service.coverPage, service.listErr
}
func (service *stubAlbumsService) StatusWithCover(context.Context, albums.Actor, string) (albums.Status, error) {
	service.coverStatusCalls++
	return service.coverStatus, service.statusErr
}
func (service *stubAlbumsService) ItemsWithCaptions(context.Context, albums.Actor, string, string, int) (albums.ItemPage, error) {
	service.captionItemsCalls++
	return service.captionItems, service.itemsErr
}
func (service *stubAlbumsService) CaptionStatus(context.Context, albums.Actor, string, string) (albums.MemberCaptionStatus, error) {
	service.captionStatusCalls++
	return service.captionStatus, service.statusErr
}
func (service *stubAlbumsService) Items(context.Context, albums.Actor, string, string, int) (albums.ItemPage, error) {
	return service.items, service.itemsErr
}
func (service *stubAlbumsService) Apply(_ context.Context, actor albums.Actor, input albums.Input) (albums.Status, error) {
	service.applyCalls++
	service.actor, service.input = actor, input
	return service.status, service.applyErr
}
func (service *stubAlbumsService) AssetMemberships(context.Context, albums.Actor, string) ([]albums.AssetMembership, error) {
	return service.memberships, service.membershipErr
}
