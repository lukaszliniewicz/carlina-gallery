package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestParseSingleByteRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value           string
		present, suffix bool
		start, end      int64
	}{
		{value: "", start: 0, end: 0},
		{value: "bytes=0-", present: true, start: 0, end: -1},
		{value: "bytes=10-19", present: true, start: 10, end: 19},
		{value: "bytes=-25", present: true, suffix: true, start: 25, end: -1},
	}
	for _, test := range tests {
		result, err := parseSingleByteRange(test.value)
		if err != nil || result.Present != test.present || result.Suffix != test.suffix ||
			result.Start != test.start || result.End != test.end {
			t.Errorf("parseSingleByteRange(%q) = %+v, %v", test.value, result, err)
		}
	}
	for _, value := range []string{"items=0-1", "bytes=", "bytes=2-1", "bytes=-0", "bytes=0-1,4-5"} {
		if _, err := parseSingleByteRange(value); err == nil {
			t.Errorf("parseSingleByteRange(%q) error = nil", value)
		}
	}
}

func TestGalleryTimelineRequiresSessionAndForwardsScope(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{page: catalog.TimelinePage{
		Items: []catalog.TimelineItem{{
			AssetID: authTestUUID(8), RevisionID: authTestUUID(9), LibraryID: authTestUUID(10),
			LibraryName: "Photos", Filename: "carlina.jpg", Width: 1200, Height: 800,
			CapturedLocal: "2026-08-04T12:34:56.125", CaptureProvenance: "exif_offset",
			CreatedAt: authTestNow, FocalX: 0.5, FocalY: 0.5, Derivatives: []catalog.GalleryDerivative{},
			DerivativeNegotiation: &catalog.DerivativeNegotiation{
				PolicyVersion: 3, CatalogueFormats: []string{"jpeg"}, BrowsingFormats: []string{"avif", "jpeg"},
			},
		}},
	}}
	handler := galleryTestHandler(t, identityService, gallery)

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/gallery/timeline", nil))
	if unauthorized.Code != http.StatusUnauthorized || gallery.timelineCalls != 0 {
		t.Fatalf("unauthorized status=%d calls=%d", unauthorized.Code, gallery.timelineCalls)
	}

	legacyRequest := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?library_id="+authTestUUID(10)+"&limit=25&cursor=cursor"+
			"&date_basis=import&direction=oldest&after=2026-08-01T10%3A00%3A00Z&before=2026-08-02T10%3A00%3A00Z"+
			"&source_kind=nextcloud_dav&source_id="+authTestUUID(12)+"&folder=%2FTrips%2F2026%2F&location=present", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, legacyRequest)
	if response.Code != http.StatusOK || gallery.timelineCalls != 1 || gallery.timelineUserID != identityService.session.User.ID ||
		gallery.timelineOptions.Limit != 25 || gallery.timelineOptions.Cursor != "cursor" ||
		len(gallery.timelineOptions.LibraryIDs) != 1 || gallery.timelineOptions.DateBasis != "import" ||
		gallery.timelineOptions.Direction != "oldest" || gallery.timelineOptions.SourceKind != "nextcloud_dav" ||
		gallery.timelineOptions.SourceID != authTestUUID(12) || gallery.timelineOptions.Folder != "/Trips/2026" ||
		gallery.timelineOptions.Location != "present" || gallery.timelineOptions.After == nil || gallery.timelineOptions.Before == nil ||
		!strings.Contains(response.Body.String(), "carlina.jpg") || strings.Contains(response.Body.String(), `"derivative_negotiation"`) ||
		strings.Contains(response.Body.String(), `"capture_provenance"`) || strings.Contains(response.Body.String(), `"captured_local"`) {
		t.Fatalf("timeline status=%d calls=%d user=%s options=%+v body=%s",
			response.Code, gallery.timelineCalls, gallery.timelineUserID, gallery.timelineOptions, response.Body.String())
	}

	captureFacts := legacyRequest.Clone(legacyRequest.Context())
	captureFacts.Header.Set(captureFactsProjectionHeader, "1")
	captureFactsResponse := httptest.NewRecorder()
	handler.ServeHTTP(captureFactsResponse, captureFacts)
	if captureFactsResponse.Code != http.StatusOK || gallery.timelineCalls != 2 || !gallery.timelineOptions.CaptureFactProjection ||
		!strings.Contains(captureFactsResponse.Body.String(), `"capture_provenance":"exif_offset"`) ||
		!strings.Contains(captureFactsResponse.Body.String(), `"captured_local":"2026-08-04T12:34:56.125"`) {
		t.Fatalf("capture facts timeline status=%d calls=%d options=%+v body=%s",
			captureFactsResponse.Code, gallery.timelineCalls, gallery.timelineOptions, captureFactsResponse.Body.String())
	}

	negotiatedRequest := legacyRequest.Clone(legacyRequest.Context())
	negotiatedRequest.Header.Set(derivativeNegotiationHeader, "3")
	negotiated := httptest.NewRecorder()
	handler.ServeHTTP(negotiated, negotiatedRequest)
	if negotiated.Code != http.StatusOK || gallery.timelineCalls != 3 ||
		!strings.Contains(negotiated.Body.String(), `"derivative_negotiation":{"policy_version":3,"catalogue_formats":["jpeg"],"browsing_formats":["avif","jpeg"]}`) {
		t.Fatalf("negotiated timeline status=%d calls=%d body=%s", negotiated.Code, gallery.timelineCalls, negotiated.Body.String())
	}
}

func TestGalleryCaptureFactsV1DoesNotExposeTimezonePolicyShape(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	capturedAt := authTestNow
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{{
		AssetID: authTestUUID(8), RevisionID: authTestUUID(9), LibraryID: authTestUUID(10),
		Filename: "policy-derived.jpg", CreatedAt: authTestNow, CapturedAt: &capturedAt,
		CapturedLocal: "2026-08-04T12:34:56", CaptureProvenance: "filename_timezone_resolved",
		CaptureTimezone: "Europe/Warsaw", CapturePrecision: "second",
	}}}}
	handler := galleryTestHandler(t, identityService, gallery)
	path := "/api/v1/gallery/timeline?library_id=" + authTestUUID(10)

	legacy := authenticatedRequest(http.MethodGet, path, "", false)
	legacy.Header.Set(captureFactsProjectionHeader, "1")
	legacyResponse := httptest.NewRecorder()
	handler.ServeHTTP(legacyResponse, legacy)
	if legacyResponse.Code != http.StatusOK || strings.Contains(legacyResponse.Body.String(), "capture_provenance") ||
		strings.Contains(legacyResponse.Body.String(), "captured_local") || strings.Contains(legacyResponse.Body.String(), "capture_timezone") ||
		strings.Contains(legacyResponse.Body.String(), "capture_precision") {
		t.Fatalf("v1 status=%d body=%s", legacyResponse.Code, legacyResponse.Body.String())
	}

	v2 := authenticatedRequest(http.MethodGet, path, "", false)
	v2.Header.Set(captureFactsProjectionHeader, "2")
	v2Response := httptest.NewRecorder()
	handler.ServeHTTP(v2Response, v2)
	if v2Response.Code != http.StatusOK || !gallery.timelineOptions.CaptureFactProjection || !gallery.timelineOptions.CaptureFactProjectionV2 ||
		!strings.Contains(v2Response.Body.String(), `"capture_provenance":"filename_timezone_resolved"`) ||
		!strings.Contains(v2Response.Body.String(), `"captured_local":"2026-08-04T12:34:56"`) ||
		!strings.Contains(v2Response.Body.String(), `"capture_timezone":"Europe/Warsaw"`) ||
		!strings.Contains(v2Response.Body.String(), `"capture_precision":"second"`) {
		t.Fatalf("v2 status=%d options=%+v body=%s", v2Response.Code, gallery.timelineOptions, v2Response.Body.String())
	}

	absent := httptest.NewRecorder()
	handler.ServeHTTP(absent, authenticatedRequest(http.MethodGet, path, "", false))
	if absent.Code != http.StatusOK || strings.Contains(absent.Body.String(), "capture_provenance") ||
		strings.Contains(absent.Body.String(), "captured_local") || strings.Contains(absent.Body.String(), "capture_timezone") ||
		strings.Contains(absent.Body.String(), "capture_precision") {
		t.Fatalf("absent status=%d body=%s", absent.Code, absent.Body.String())
	}
}

func TestGalleryCaptureFactsCorrectionRequiresExactV3(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	capturedAt := authTestNow
	offset := int16(120)
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{{
		AssetID: authTestUUID(8), RevisionID: authTestUUID(9), LibraryID: authTestUUID(10),
		Filename: "corrected.jpg", CreatedAt: authTestNow, CapturedAt: &capturedAt,
		CapturedLocal: "2026-08-04T12:34:56", CaptureProvenance: "user_correction",
		CapturePrecision: "second", CaptureOffsetMinutes: &offset,
	}}}}
	handler := galleryTestHandler(t, identityService, gallery)
	path := "/api/v1/gallery/timeline?library_id=" + authTestUUID(10)

	for _, projection := range []string{"", "1", "2"} {
		request := authenticatedRequest(http.MethodGet, path, "", false)
		if projection != "" {
			request.Header.Set(captureFactsProjectionHeader, projection)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code != http.StatusOK || strings.Contains(body, "user_correction") ||
			strings.Contains(body, "captured_local") || strings.Contains(body, "capture_offset_minutes") {
			t.Fatalf("projection %q status=%d body=%s", projection, response.Code, body)
		}
	}

	v3 := authenticatedRequest(http.MethodGet, path, "", false)
	v3.Header.Set(captureFactsProjectionHeader, "3")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, v3)
	body := response.Body.String()
	if response.Code != http.StatusOK || !gallery.timelineOptions.CaptureFactProjectionV3 ||
		!gallery.timelineOptions.CaptureFactProjectionV2 || !gallery.timelineOptions.CaptureFactProjection ||
		!strings.Contains(body, `"capture_provenance":"user_correction"`) ||
		!strings.Contains(body, `"captured_local":"2026-08-04T12:34:56"`) ||
		!strings.Contains(body, `"capture_offset_minutes":120`) {
		t.Fatalf("v3 status=%d options=%+v body=%s", response.Code, gallery.timelineOptions, body)
	}
}

func TestGalleryCaptureFactsV2AttributesUnresolvedFilenamePrecision(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{{
		AssetID: authTestUUID(8), RevisionID: authTestUUID(9), LibraryID: authTestUUID(10),
		Filename: "2026-08-04.jpg", CreatedAt: authTestNow,
		CapturedLocal: "2026-08-04T00:00:00", CaptureProvenance: "filename_local_unresolved",
		CapturePrecision: "day",
	}}}}
	handler := galleryTestHandler(t, identityService, gallery)
	path := "/api/v1/gallery/timeline?library_id=" + authTestUUID(10)

	for _, test := range []struct {
		name, projection string
		want             bool
	}{
		{name: "absent"},
		{name: "v1", projection: "1"},
		{name: "v2", projection: "2", want: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, path, "", false)
			if test.projection != "" {
				request.Header.Set(captureFactsProjectionHeader, test.projection)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, body)
			}
			hasAttribution := strings.Contains(body, `"capture_provenance":"filename_local_unresolved"`) &&
				strings.Contains(body, `"captured_local":"2026-08-04T00:00:00"`) &&
				strings.Contains(body, `"capture_precision":"day"`)
			if hasAttribution != test.want {
				t.Fatalf("attribution=%t want=%t body=%s", hasAttribution, test.want, body)
			}
			if !test.want && (strings.Contains(body, "capture_provenance") || strings.Contains(body, "capture_precision")) {
				t.Fatalf("legacy response exposed v2 fields: %s", body)
			}
		})
	}
}

func TestGalleryTimelineAcceptsExactBrowserRootQuery(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	handler := galleryTestHandler(t, identityService, gallery)
	firstLibraryID := authTestUUID(10)
	secondLibraryID := authTestUUID(11)
	request := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?library_id="+firstLibraryID+"&library_id="+secondLibraryID+"&limit=60", "", false)
	request.Header.Set(derivativeNegotiationHeader, "3")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK || gallery.timelineCalls != 1 ||
		gallery.timelineUserID != identityService.session.User.ID ||
		len(gallery.timelineOptions.LibraryIDs) != 2 ||
		gallery.timelineOptions.LibraryIDs[0] != firstLibraryID || gallery.timelineOptions.LibraryIDs[1] != secondLibraryID ||
		gallery.timelineOptions.Limit != 60 || gallery.timelineOptions.Cursor != "" ||
		gallery.timelineOptions.DateBasis != "capture" || gallery.timelineOptions.Direction != "newest" ||
		gallery.timelineOptions.SourceKind != "" || gallery.timelineOptions.SourceID != "" ||
		gallery.timelineOptions.Folder != "/" || gallery.timelineOptions.Location != "" ||
		gallery.timelineOptions.After != nil || gallery.timelineOptions.Before != nil {
		t.Fatalf("root timeline status=%d calls=%d user=%s options=%+v body=%s",
			response.Code, gallery.timelineCalls, gallery.timelineUserID, gallery.timelineOptions, response.Body.String())
	}
}

func TestGalleryCatalogFilterQueryForwardsOnlyCanonicalPublicFields(t *testing.T) {
	t.Parallel()
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/timeline?q=Carlin%C3%A1%20100%25_done&capture_after=2026-08-01T00%3A00%3A00Z&capture_before=2026-08-02T00%3A00%3A00Z&sort=filename_ascending", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || gallery.timelineOptions.Sort != "filename_ascending" ||
		strings.Join(gallery.timelineOptions.Filter.FilenameTerms, ",") != "Carliná,100%_done" ||
		gallery.timelineOptions.Filter.CaptureAfter == nil || gallery.timelineOptions.Filter.CaptureBefore == nil {
		t.Fatalf("catalog filter timeline status=%d options=%+v body=%s", response.Code, gallery.timelineOptions, response.Body.String())
	}
}

func TestGalleryExpressionQueryForwardsCanonicalASTAndRejectsScalarMixes(t *testing.T) {
	t.Parallel()
	expression := catalog.CatalogExpression{Version: catalog.CatalogExpressionVersion, Root: catalog.CatalogExpressionRoot{AnyOf: []catalog.CatalogExpressionClause{
		{FilenameTerms: []string{"family photos"}},
		{TagIDs: []string{authTestUUID(71)}},
	}}}
	encoded, err := catalogpredicate.EncodeExpression(expression)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/v1/gallery/timeline?expr=" + url.QueryEscape(encoded),
		"/api/v1/gallery/folders?expr=" + url.QueryEscape(encoded),
	} {
		gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}, foldersPage: catalog.FolderPage{Sources: []catalog.FolderSource{}, Entries: []catalog.FolderEntry{}, Breadcrumbs: []catalog.FolderBreadcrumb{}}}
		handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusOK {
			t.Fatalf("expression path=%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		if strings.Contains(path, "/timeline") {
			if gallery.timelineOptions.Expression == nil || gallery.timelineOptions.Expression.Digest() == "" {
				t.Fatalf("timeline did not receive expression: %+v", gallery.timelineOptions)
			}
		} else if gallery.folderOptions.Expression == nil || gallery.folderOptions.Expression.Digest() == "" {
			t.Fatalf("folders did not receive expression: %+v", gallery.folderOptions)
		}
	}
	for _, scalar := range []string{"q=beach", "capture_after=2026-08-23T00%3A00%3A00Z", "tag=" + authTestUUID(72), "tag_branch=" + authTestUUID(73), "album=" + authTestUUID(74), "favorite=1", "rating_min=3", "library_favorite=1", "library_rating_min=4"} {
		for _, endpoint := range []string{"timeline", "folders"} {
			gallery := &stubGalleryService{}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/"+endpoint+"?expr="+url.QueryEscape(encoded)+"&"+scalar, "", false))
			if response.Code != http.StatusBadRequest || gallery.timelineCalls != 0 || gallery.foldersCalls != 0 {
				t.Errorf("expression/scalar mix endpoint=%s %q status=%d timeline=%d folders=%d", endpoint, scalar, response.Code, gallery.timelineCalls, gallery.foldersCalls)
			}
		}
	}
}

func TestGalleryPreferenceFilterQueryForwardsStrictPredicatesToTimelineAndFolders(t *testing.T) {
	t.Parallel()
	timelineGallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	timelineHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), timelineGallery)
	timelineResponse := httptest.NewRecorder()
	timelineHandler.ServeHTTP(timelineResponse, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?favorite=1&rating_min=4&library_favorite=1&library_rating_min=3", "", false))
	if timelineResponse.Code != http.StatusOK || !timelineGallery.timelineOptions.Filter.Favorite || timelineGallery.timelineOptions.Filter.RatingMin != 4 ||
		!timelineGallery.timelineOptions.Filter.LibraryFavorite || timelineGallery.timelineOptions.Filter.LibraryRatingMin != 3 {
		t.Fatalf("timeline status=%d filter=%+v body=%s", timelineResponse.Code, timelineGallery.timelineOptions.Filter, timelineResponse.Body.String())
	}

	folderGallery := &stubGalleryService{foldersPage: catalog.FolderPage{Sources: []catalog.FolderSource{}, Path: "/", Breadcrumbs: []catalog.FolderBreadcrumb{}, Entries: []catalog.FolderEntry{}}}
	folderHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), folderGallery)
	folderResponse := httptest.NewRecorder()
	folderHandler.ServeHTTP(folderResponse, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/folders?favorite=1&rating_min=5&library_favorite=1&library_rating_min=2", "", false))
	if folderResponse.Code != http.StatusOK || !folderGallery.folderOptions.Filter.Favorite || folderGallery.folderOptions.Filter.RatingMin != 5 ||
		!folderGallery.folderOptions.Filter.LibraryFavorite || folderGallery.folderOptions.Filter.LibraryRatingMin != 2 {
		t.Fatalf("folders status=%d filter=%+v body=%s", folderResponse.Code, folderGallery.folderOptions.Filter, folderResponse.Body.String())
	}
}

func TestGalleryPreferenceFilterQueryRejectsRepeatsAndUnknownValues(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		"favorite=0", "favorite=2", "favorite=%201", "favorite=1&favorite=1", "rating_min=0", "rating_min=6",
		"rating_min=4&rating_min=5", "rating_min=%204", "rating_min=+4", "library_favorite=0", "library_favorite=2",
		"library_favorite=1&library_favorite=1", "library_rating_min=0", "library_rating_min=6",
		"library_rating_min=4&library_rating_min=5", "library_rating_min=%204", "library_rating_min=+4", "preference=1",
	} {
		for _, path := range []string{"/api/v1/gallery/timeline?" + query, "/api/v1/gallery/folders?" + query} {
			gallery := &stubGalleryService{}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != http.StatusBadRequest || gallery.timelineCalls != 0 || gallery.foldersCalls != 0 || !strings.Contains(response.Body.String(), "invalid_gallery_query") || strings.Contains(response.Body.String(), query) {
				t.Errorf("invalid preference query %q path=%q status=%d timeline=%d folders=%d body=%s", query, path, response.Code, gallery.timelineCalls, gallery.foldersCalls, response.Body.String())
			}
		}
	}
}

func TestGalleryTagFilterQueryForwardsCanonicalPredicatesToTimelineAndFolders(t *testing.T) {
	t.Parallel()

	exactFirst := authTestUUID(21)
	exactSecond := authTestUUID(22)
	branch := authTestUUID(23)
	timelineGallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	timelineHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), timelineGallery)
	timelineRequest := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?tag="+strings.ToUpper(exactSecond)+","+exactFirst+","+exactFirst+
			"&tag_branch="+branch+","+branch, "", false)
	timelineResponse := httptest.NewRecorder()
	timelineHandler.ServeHTTP(timelineResponse, timelineRequest)
	if timelineResponse.Code != http.StatusOK ||
		!equalGalleryTagIDs(timelineGallery.timelineOptions.Filter.ExactTagNodeIDs, []string{exactFirst, exactSecond}) ||
		!equalGalleryTagIDs(timelineGallery.timelineOptions.Filter.TagBranchNodeIDs, []string{branch}) {
		t.Fatalf("timeline status=%d options=%+v body=%s", timelineResponse.Code, timelineGallery.timelineOptions, timelineResponse.Body.String())
	}

	folderGallery := &stubGalleryService{foldersPage: catalog.FolderPage{
		Sources: []catalog.FolderSource{}, Path: "/", Breadcrumbs: []catalog.FolderBreadcrumb{}, Entries: []catalog.FolderEntry{},
	}}
	folderHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), folderGallery)
	folderRequest := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/folders?tag_branch="+strings.ToUpper(branch)+","+branch+"&tag="+exactSecond+","+exactFirst, "", false)
	folderResponse := httptest.NewRecorder()
	folderHandler.ServeHTTP(folderResponse, folderRequest)
	if folderResponse.Code != http.StatusOK ||
		!equalGalleryTagIDs(folderGallery.folderOptions.Filter.ExactTagNodeIDs, []string{exactFirst, exactSecond}) ||
		!equalGalleryTagIDs(folderGallery.folderOptions.Filter.TagBranchNodeIDs, []string{branch}) {
		t.Fatalf("folders status=%d options=%+v body=%s", folderResponse.Code, folderGallery.folderOptions, folderResponse.Body.String())
	}
}

func TestGalleryTagFilterQueryDeduplicatesRedundantExactAndBranchIDs(t *testing.T) {
	t.Parallel()

	redundant := authTestUUID(24)
	gallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	request := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?tag="+redundant+"&tag_branch="+redundant, "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || gallery.timelineCalls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, gallery.timelineCalls, response.Body.String())
	}
	if !equalGalleryTagIDs(gallery.timelineOptions.Filter.ExactTagNodeIDs, []string{redundant}) ||
		len(gallery.timelineOptions.Filter.TagBranchNodeIDs) != 0 {
		t.Fatalf("redundant exact/branch IDs were not canonicalized: %+v", gallery.timelineOptions.Filter)
	}
}

func TestGalleryAlbumFilterQueryCanonicalizesAndComposesForTimelineAndFolders(t *testing.T) {
	t.Parallel()

	albumID := authTestUUID(30)
	tagID := authTestUUID(31)
	query := "album=" + strings.ToUpper(albumID) + "&tag=" + tagID +
		"&q=Carlin%C3%A1+%22family+photos%22&capture_after=2026-08-01T00%3A00%3A00Z&capture_before=2026-08-02T00%3A00%3A00Z"

	timelineGallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	timelineHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), timelineGallery)
	timelineResponse := httptest.NewRecorder()
	timelineHandler.ServeHTTP(timelineResponse, authenticatedRequest(http.MethodGet, "/api/v1/gallery/timeline?"+query, "", false))
	if timelineResponse.Code != http.StatusOK || timelineGallery.timelineCalls != 1 ||
		timelineGallery.timelineOptions.Filter.AlbumID != albumID ||
		!equalGalleryTagIDs(timelineGallery.timelineOptions.Filter.ExactTagNodeIDs, []string{tagID}) ||
		strings.Join(timelineGallery.timelineOptions.Filter.FilenameTerms, ",") != "Carliná,family photos" ||
		timelineGallery.timelineOptions.Filter.CaptureAfter == nil || timelineGallery.timelineOptions.Filter.CaptureBefore == nil {
		t.Fatalf("timeline status=%d calls=%d options=%+v body=%s", timelineResponse.Code, timelineGallery.timelineCalls, timelineGallery.timelineOptions, timelineResponse.Body.String())
	}

	folderGallery := &stubGalleryService{foldersPage: catalog.FolderPage{Sources: []catalog.FolderSource{}, Path: "/", Breadcrumbs: []catalog.FolderBreadcrumb{}, Entries: []catalog.FolderEntry{}}}
	folderHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), folderGallery)
	folderResponse := httptest.NewRecorder()
	folderHandler.ServeHTTP(folderResponse, authenticatedRequest(http.MethodGet, "/api/v1/gallery/folders?"+query, "", false))
	if folderResponse.Code != http.StatusOK || folderGallery.foldersCalls != 1 ||
		folderGallery.folderOptions.Filter.AlbumID != albumID ||
		!equalGalleryTagIDs(folderGallery.folderOptions.Filter.ExactTagNodeIDs, []string{tagID}) ||
		strings.Join(folderGallery.folderOptions.Filter.FilenameTerms, ",") != "Carliná,family photos" ||
		folderGallery.folderOptions.Filter.CaptureAfter == nil || folderGallery.folderOptions.Filter.CaptureBefore == nil {
		t.Fatalf("folders status=%d calls=%d options=%+v body=%s", folderResponse.Code, folderGallery.foldersCalls, folderGallery.folderOptions, folderResponse.Body.String())
	}
}

func TestGalleryUnknownAlbumFilterRemainsAnOrdinaryEmptyBackendPredicate(t *testing.T) {
	t.Parallel()

	unknownAlbumID := authTestUUID(32)
	timelineGallery := &stubGalleryService{page: catalog.TimelinePage{Items: []catalog.TimelineItem{}}}
	timelineHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), timelineGallery)
	timelineResponse := httptest.NewRecorder()
	timelineHandler.ServeHTTP(timelineResponse, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/timeline?album="+unknownAlbumID, "", false))
	if timelineResponse.Code != http.StatusOK || timelineGallery.timelineCalls != 1 ||
		timelineGallery.timelineOptions.Filter.AlbumID != unknownAlbumID ||
		!strings.Contains(timelineResponse.Body.String(), `"items":[]`) {
		t.Fatalf("unknown timeline album status=%d calls=%d options=%+v body=%s", timelineResponse.Code, timelineGallery.timelineCalls, timelineGallery.timelineOptions, timelineResponse.Body.String())
	}

	folderGallery := &stubGalleryService{foldersPage: catalog.FolderPage{Sources: []catalog.FolderSource{}, Path: "/", Breadcrumbs: []catalog.FolderBreadcrumb{}, Entries: []catalog.FolderEntry{}}}
	folderHandler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), folderGallery)
	folderResponse := httptest.NewRecorder()
	folderHandler.ServeHTTP(folderResponse, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/folders?album="+unknownAlbumID, "", false))
	if folderResponse.Code != http.StatusOK || folderGallery.foldersCalls != 1 ||
		folderGallery.folderOptions.Filter.AlbumID != unknownAlbumID ||
		!strings.Contains(folderResponse.Body.String(), `"entries":[]`) {
		t.Fatalf("unknown folder album status=%d calls=%d options=%+v body=%s", folderResponse.Code, folderGallery.foldersCalls, folderGallery.folderOptions, folderResponse.Body.String())
	}
}

func TestGalleryAlbumFilterQueryRejectsMalformedRepeatedEmptyAndUnknownInputs(t *testing.T) {
	t.Parallel()

	validID := authTestUUID(33)
	for _, query := range []string{
		"album=", "album=%20", "album=%20" + validID, "album=" + validID + "%20", "album=not-a-uuid", "album=" + validID + "&album=" + authTestUUID(34),
		"album=" + validID + "," + validID, "album_extra=" + validID,
	} {
		for _, path := range []string{"/api/v1/gallery/timeline?" + query, "/api/v1/gallery/folders?" + query} {
			gallery := &stubGalleryService{}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != http.StatusBadRequest || gallery.timelineCalls != 0 || gallery.foldersCalls != 0 ||
				!strings.Contains(response.Body.String(), "invalid_gallery_query") || strings.Contains(response.Body.String(), validID) ||
				strings.Contains(response.Body.String(), "not-a-uuid") {
				t.Errorf("invalid album query %q path=%q status=%d timeline=%d folders=%d body=%s", query, path, response.Code, gallery.timelineCalls, gallery.foldersCalls, response.Body.String())
			}
		}
	}
}

func TestGalleryTagFilterQueryRejectsMalformedRepeatedAndOversizedInputs(t *testing.T) {
	t.Parallel()

	ids := make([]string, 9)
	for index := range ids {
		ids[index] = authTestUUID(100 + index)
	}
	overCap := strings.Join(ids, ",")
	tests := []string{
		"tag=",
		"tag=" + ids[0] + ",," + ids[1],
		"tag=not-a-uuid",
		"tag=" + ids[0] + "&tag=" + ids[1],
		"tag=" + overCap,
		"tag_branch=" + ids[0] + "&tag_branch=" + ids[1],
		"tag_branch=" + ids[0] + ",",
		"tag_branch=" + strings.Repeat("f", 36),
		"tag_extra=" + ids[0],
	}
	for _, query := range tests {
		for _, path := range []string{"/api/v1/gallery/timeline?" + query, "/api/v1/gallery/folders?" + query} {
			gallery := &stubGalleryService{}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_gallery_query") ||
				strings.Contains(response.Body.String(), query) || strings.Contains(response.Body.String(), ids[0]) {
				t.Errorf("invalid query %q path=%q status=%d body=%s", query, path, response.Code, response.Body.String())
			}
		}
	}
}

func equalGalleryTagIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestGalleryTimelineRejectsStrictQueriesWithoutLeakingDetails(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{}
	handler := galleryTestHandler(t, identityService, gallery)
	for _, path := range []string{
		"/api/v1/gallery/timeline?unknown=value",
		"/api/v1/gallery/timeline?direction=newest&direction=oldest",
		"/api/v1/gallery/timeline?date_basis=metadata",
		"/api/v1/gallery/timeline?after=not-a-date",
		"/api/v1/gallery/timeline?after=2026-08-02T10%3A00%3A00Z&before=2026-08-02T10%3A00%3A00Z",
		"/api/v1/gallery/timeline?source_id=not-a-uuid",
		"/api/v1/gallery/timeline?folder=%2FTrips",
		"/api/v1/gallery/timeline?source_kind=managed&source_id=" + authTestUUID(12),
		"/api/v1/gallery/timeline?location=hidden",
		"/api/v1/gallery/timeline?limit=201",
		"/api/v1/gallery/timeline?library_id=not-a-uuid",
		"/api/v1/gallery/timeline?q=ab",
		"/api/v1/gallery/timeline?q=alpha&q=bravo",
		"/api/v1/gallery/timeline?sort=filename_ascending&direction=newest",
		"/api/v1/gallery/timeline?capture_after=2026-08-02T10%3A00%3A00Z&capture_before=2026-08-02T10%3A00%3A00Z",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_gallery_query") ||
			strings.Contains(response.Body.String(), "not-a-uuid") || strings.Contains(response.Body.String(), "metadata") {
			t.Errorf("invalid timeline query %q status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	if gallery.timelineCalls != 0 {
		t.Fatalf("invalid timeline queries called Timeline %d times", gallery.timelineCalls)
	}
}

func TestTimelineQueryRejectionReasonIsClosedAndValueFree(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"unknown timeline query parameter":           "unknown_parameter",
		"timeline query parameter is repeated":       "repeated_parameter",
		"timeline library identity is invalid":       "library_selection",
		"timeline query is invalid: cursor scope":    "cursor",
		"timeline query is invalid: folder source":   "source_scope",
		"timeline query is invalid: location":        "location",
		"timeline filename query is invalid":         "catalog_filter",
		"timeline album filter is invalid":           "catalog_filter",
		"timeline sort is invalid":                   "sort",
		"unexpected /private/Photographs disclosure": "invalid",
	}
	for message, expected := range tests {
		if actual := timelineQueryRejectionReason(errors.New(message)); actual != expected {
			t.Errorf("timelineQueryRejectionReason(%q) = %q, want %q", message, actual, expected)
		}
	}
}

func TestGalleryTimelineRedactsCatalogQueryErrors(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{timelineErr: catalog.ErrInvalidTimelineQuery}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/timeline?cursor=opaque", "", false))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "the timeline query is invalid") ||
		strings.Contains(response.Body.String(), "cursor") {
		t.Fatalf("timeline catalog invalid response status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestGalleryFoldersRequiresSessionForwardsScopeAndRejectsMalformedQueries(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{foldersPage: catalog.FolderPage{
		Sources:     []catalog.FolderSource{},
		Path:        "/",
		Breadcrumbs: []catalog.FolderBreadcrumb{},
		Entries:     []catalog.FolderEntry{},
	}}
	handler := galleryTestHandler(t, identityService, gallery)

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/gallery/folders", nil))
	if unauthorized.Code != http.StatusUnauthorized || gallery.foldersCalls != 0 {
		t.Fatalf("unauthorized status=%d calls=%d", unauthorized.Code, gallery.foldersCalls)
	}

	request := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/folders?library_id="+authTestUUID(10)+"&library_id="+authTestUUID(11)+
			"&source_id="+authTestUUID(12)+"&path=%2FTrips%2F2026%2F&limit=25&cursor=cursor"+
			"&q=Carlin%C3%A1%20100%25_done&capture_after=2026-08-01T00%3A00%3A00Z&capture_before=2026-08-02T00%3A00%3A00Z", "", false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		gallery.foldersCalls != 1 || gallery.foldersUserID != identityService.session.User.ID ||
		gallery.folderOptions.Limit != 25 || gallery.folderOptions.Cursor != "cursor" ||
		gallery.folderOptions.SourceID != authTestUUID(12) || gallery.folderOptions.Path != "/Trips/2026/" ||
		strings.Join(gallery.folderOptions.Filter.FilenameTerms, ",") != "Carliná,100%_done" ||
		gallery.folderOptions.Filter.CaptureAfter == nil || gallery.folderOptions.Filter.CaptureBefore == nil ||
		len(gallery.folderOptions.LibraryIDs) != 2 || !strings.Contains(response.Body.String(), `"sources":[]`) ||
		!strings.Contains(response.Body.String(), `"entries":[]`) {
		t.Fatalf("folders status=%d calls=%d user=%s options=%+v headers=%v body=%s",
			response.Code, gallery.foldersCalls, gallery.foldersUserID, gallery.folderOptions, response.Header(), response.Body.String())
	}

	for _, path := range []string{
		"/api/v1/gallery/folders?unknown=value",
		"/api/v1/gallery/folders?source_id=not-a-uuid",
		"/api/v1/gallery/folders?source_id=" + authTestUUID(12) + "&source_id=" + authTestUUID(13),
		"/api/v1/gallery/folders?path=",
		"/api/v1/gallery/folders?path=%2FTrips",
		"/api/v1/gallery/folders?limit=201",
		"/api/v1/gallery/folders?q=ab",
		"/api/v1/gallery/folders?capture_after=2026-08-02T10%3A00%3A00Z&capture_before=2026-08-02T10%3A00%3A00Z",
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, authenticatedRequest(http.MethodGet, path, "", false))
		if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "invalid_gallery_query") {
			t.Errorf("invalid folder query %q status=%d body=%s", path, invalid.Code, invalid.Body.String())
		}
	}
	if gallery.foldersCalls != 1 {
		t.Fatalf("invalid queries called Folders %d times", gallery.foldersCalls)
	}
}

func TestGalleryFoldersNegotiationIsOptInAndDoesNotMutateTheServicePage(t *testing.T) {
	t.Parallel()

	negotiation := &catalog.DerivativeNegotiation{
		PolicyVersion: 3, CatalogueFormats: []string{"jpeg"}, BrowsingFormats: []string{"avif", "jpeg"},
	}
	gallery := &stubGalleryService{foldersPage: catalog.FolderPage{
		Sources:     []catalog.FolderSource{},
		Path:        "/Trips",
		Breadcrumbs: []catalog.FolderBreadcrumb{{Name: "Trips", Path: "/Trips"}},
		Entries: []catalog.FolderEntry{{
			Kind: "photo", Name: "carlina.jpg", Path: "/Trips/carlina.jpg",
			Item: &catalog.TimelineItem{
				AssetID: authTestUUID(8), RevisionID: authTestUUID(9), LibraryID: authTestUUID(10),
				LibraryName: "Photos", Filename: "carlina.jpg", Width: 1200, Height: 800,
				CapturedLocal: "2026-08-04T12:34:56", CaptureProvenance: "exif_local_unresolved",
				CreatedAt: authTestNow, DateBasis: "import", FocalX: 0.5, FocalY: 0.5,
				Derivatives: []catalog.GalleryDerivative{}, DerivativeNegotiation: negotiation,
			},
		}},
	}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/folders?source_id=" + authTestUUID(12) + "&path=%2FTrips"

	legacy := httptest.NewRecorder()
	handler.ServeHTTP(legacy, authenticatedRequest(http.MethodGet, path, "", false))
	if legacy.Code != http.StatusOK || strings.Contains(legacy.Body.String(), `"derivative_negotiation"`) ||
		strings.Contains(legacy.Body.String(), `"capture_provenance"`) || strings.Contains(legacy.Body.String(), `"captured_local"`) {
		t.Fatalf("legacy folders status=%d body=%s", legacy.Code, legacy.Body.String())
	}

	captureFactsRequest := authenticatedRequest(http.MethodGet, path, "", false)
	captureFactsRequest.Header.Set(captureFactsProjectionHeader, "1")
	captureFacts := httptest.NewRecorder()
	handler.ServeHTTP(captureFacts, captureFactsRequest)
	if captureFacts.Code != http.StatusOK || gallery.foldersCalls != 2 || !gallery.folderOptions.CaptureFactProjection ||
		!strings.Contains(captureFacts.Body.String(), `"capture_provenance":"exif_local_unresolved"`) ||
		!strings.Contains(captureFacts.Body.String(), `"captured_local":"2026-08-04T12:34:56"`) {
		t.Fatalf("capture facts folders status=%d calls=%d options=%+v body=%s",
			captureFacts.Code, gallery.foldersCalls, gallery.folderOptions, captureFacts.Body.String())
	}

	request := authenticatedRequest(http.MethodGet, path, "", false)
	request.Header.Set(derivativeNegotiationHeader, "3")
	negotiated := httptest.NewRecorder()
	handler.ServeHTTP(negotiated, request)
	if negotiated.Code != http.StatusOK || gallery.foldersCalls != 3 ||
		!strings.Contains(negotiated.Body.String(), `"derivative_negotiation":{"policy_version":3,"catalogue_formats":["jpeg"],"browsing_formats":["avif","jpeg"]}`) ||
		gallery.foldersPage.Entries[0].Item.DerivativeNegotiation != negotiation {
		t.Fatalf("negotiated folders status=%d calls=%d body=%s", negotiated.Code, gallery.foldersCalls, negotiated.Body.String())
	}
}

func TestGalleryFoldersProjectsAccessAndQueryErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{name: "forbidden", err: catalog.ErrAccessDenied, want: http.StatusForbidden},
		{name: "invalid cursor", err: catalog.ErrInvalidFolderQuery, want: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gallery := &stubGalleryService{foldersErr: test.err}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/folders", "", false))
			if response.Code != test.want || strings.Contains(response.Body.String(), "cursor encoding") ||
				strings.Contains(response.Body.String(), "access is not permitted") {
				t.Fatalf("folder error response status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestGalleryDeliverySupportsRangesAndProtectedOriginalNames(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{body: []byte("0123456789"), filename: "carlina łąka.jxl"}
	handler := galleryTestHandler(t, identityService, gallery)

	request := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/derivatives/"+authTestUUID(11), "", false)
	request.Header.Set("Range", "bytes=2-5")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusPartialContent || response.Body.String() != "2345" ||
		response.Header().Get("Content-Range") != "bytes 2-5/10" ||
		response.Header().Get("Accept-Ranges") != "bytes" ||
		response.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" || !gallery.derivativeRange.Present {
		t.Fatalf("range status=%d headers=%v body=%q request=%+v",
			response.Code, response.Header(), response.Body.String(), gallery.derivativeRange)
	}

	original := httptest.NewRecorder()
	handler.ServeHTTP(original, authenticatedRequest(http.MethodHead,
		"/api/v1/gallery/assets/"+authTestUUID(12)+"/original", "", false))
	if original.Code != http.StatusOK || original.Body.Len() != 0 ||
		!strings.HasPrefix(original.Header().Get("Content-Disposition"), "attachment;") ||
		!strings.Contains(original.Header().Get("Content-Disposition"), "filename*") ||
		original.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatalf("original status=%d disposition=%q body=%q",
			original.Code, original.Header().Get("Content-Disposition"), original.Body.String())
	}
	if got := original.Header().Get("Content-Type"); got != "image/jxl" {
		t.Fatalf("original Content-Type = %q, want image/jxl", got)
	}
}

func TestGalleryDerivativeAuthorizationSeparatesHeadersAndStoreOpen(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		rangeHeader   string
		status        int
		body          string
		contentLength string
		contentRange  string
	}{
		{name: "full", status: http.StatusOK, body: "0123456789", contentLength: "10"},
		{name: "range", rangeHeader: "bytes=2-5", status: http.StatusPartialContent, body: "2345", contentLength: "4", contentRange: "bytes 2-5/10"},
		{name: "open ended", rangeHeader: "bytes=7-", status: http.StatusPartialContent, body: "789", contentLength: "3", contentRange: "bytes 7-9/10"},
		{name: "suffix", rangeHeader: "bytes=-3", status: http.StatusPartialContent, body: "789", contentLength: "3", contentRange: "bytes 7-9/10"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gallery := &stubGalleryService{body: []byte("0123456789")}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+authTestUUID(15), "", false)
			if test.rangeHeader != "" {
				request.Header.Set("Range", test.rangeHeader)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status || response.Body.String() != test.body ||
				response.Header().Get("Content-Length") != test.contentLength ||
				response.Header().Get("Content-Range") != test.contentRange ||
				gallery.derivativeAuthorizeCalls != 1 || gallery.derivativeOpenCalls != 1 {
				t.Fatalf("status=%d body=%q headers=%v authorize=%d open=%d", response.Code,
					response.Body.String(), response.Header(), gallery.derivativeAuthorizeCalls, gallery.derivativeOpenCalls)
			}
		})
	}

	gallery := &stubGalleryService{body: []byte("0123456789")}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/derivatives/" + authTestUUID(16)
	head := httptest.NewRecorder()
	handler.ServeHTTP(head, authenticatedRequest(http.MethodHead, path, "", false))
	conditionalRequest := authenticatedRequest(http.MethodGet, path, "", false)
	conditionalRequest.Header.Set("If-None-Match", `"sha256-`+strings.Repeat("a", 64)+`"`)
	conditional := httptest.NewRecorder()
	handler.ServeHTTP(conditional, conditionalRequest)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || conditional.Code != http.StatusNotModified || conditional.Body.Len() != 0 ||
		gallery.derivativeAuthorizeCalls != 2 || gallery.derivativeOpenCalls != 0 {
		t.Fatalf("head=(%d,%q) conditional=(%d,%q) authorize=%d open=%d", head.Code, head.Body.String(),
			conditional.Code, conditional.Body.String(), gallery.derivativeAuthorizeCalls, gallery.derivativeOpenCalls)
	}
}

func TestGalleryPreviewIsNotOpenedWithoutAccess(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{body: []byte("0123456789")}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/derivatives/" + authTestUUID(17)
	signedOut := httptest.NewRecorder()
	handler.ServeHTTP(signedOut, httptest.NewRequest(http.MethodGet, path, nil))
	if signedOut.Code != http.StatusUnauthorized || gallery.derivativeAuthorizeCalls != 0 || gallery.derivativeOpenCalls != 0 {
		t.Fatalf("signed out: status=%d authorize=%d open=%d", signedOut.Code,
			gallery.derivativeAuthorizeCalls, gallery.derivativeOpenCalls)
	}

	gallery.derivativeAuthorizeErr = catalog.ErrNotFound
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, authenticatedRequest(http.MethodGet, path, "", false))
	if refused.Code != http.StatusNotFound || !strings.Contains(refused.Body.String(), `"gallery_object_not_found"`) ||
		gallery.derivativeAuthorizeCalls != 1 || gallery.derivativeOpenCalls != 0 {
		t.Fatalf("refused: status=%d body=%s authorize=%d open=%d", refused.Code, refused.Body.String(),
			gallery.derivativeAuthorizeCalls, gallery.derivativeOpenCalls)
	}
}

func TestGalleryMissingPreviewFileIsNotFoundAndLoggedOnce(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer
	gallery := &stubGalleryService{
		body:              []byte("0123456789"),
		derivativeOpenErr: fmt.Errorf("open /private/previews/one.jpg: %w", storage.ErrObjectNotFound),
	}
	handler := New(Dependencies{
		Identity: authenticatedStub(identity.SystemRoleUser), Gallery: gallery,
		Logger: slog.New(slog.NewTextHandler(&log, nil)), Now: func() time.Time { return authTestNow },
	})
	previews := []string{authTestUUID(18), authTestUUID(19)}
	for _, preview := range []string{previews[0], previews[0], previews[1]} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+preview, "", false))
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"preview_file_missing"`) ||
			response.Header().Get("ETag") != "" || strings.Contains(response.Body.String(), "/private/") {
			t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
		}
	}
	if strings.Contains(log.String(), "/private/") {
		t.Fatalf("the log contains a path: %s", log.String())
	}
	for _, preview := range previews {
		if count := strings.Count(log.String(), "preview_id="+preview); count != 1 {
			t.Fatalf("missing preview reported %d times, want once: %s", count, log.String())
		}
	}
}

func TestGalleryOriginalRevisionBindingUsesExactCurrentRevisionAndClosesInvalidQueries(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{body: []byte("original bytes"), filename: "carlina.jpg"}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	assetID := authTestUUID(12)
	revisionID := authTestUUID(13)
	bound := httptest.NewRecorder()
	handler.ServeHTTP(bound, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/assets/"+assetID+"/original?revision_id="+revisionID, "", false))
	if bound.Code != http.StatusOK || gallery.originalRevisionCalls != 1 || gallery.originalRevisionID != revisionID ||
		bound.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatalf("bound original status=%d calls=%d revision=%q headers=%v body=%q",
			bound.Code, gallery.originalRevisionCalls, gallery.originalRevisionID, bound.Header(), bound.Body.String())
	}

	for _, query := range []string{
		"?revision_id=" + revisionID + "&revision_id=" + revisionID,
		"?revision_id=AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA",
		"?revision_id=not-a-uuid",
		"?unrelated=value",
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, authenticatedRequest(http.MethodGet,
			"/api/v1/gallery/assets/"+assetID+"/original"+query, "", false))
		if invalid.Code != http.StatusNotFound || gallery.originalRevisionCalls != 1 ||
			!strings.Contains(invalid.Body.String(), "gallery_object_not_found") ||
			strings.Contains(invalid.Body.String(), "not-a-uuid") || strings.Contains(invalid.Body.String(), "unrelated") {
			t.Fatalf("invalid original query %q status=%d calls=%d body=%s",
				query, invalid.Code, gallery.originalRevisionCalls, invalid.Body.String())
		}
	}
}

func TestGalleryOriginalUsesSafeCanonicalMediaTypeAndAttachment(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name      string
		filename  string
		mediaType string
		want      string
	}{
		{name: "browser", filename: "carlina łąka.jpg", mediaType: "image/jpeg", want: "image/jpeg"},
		{name: "raw nef", filename: "carlina łąka.nef", mediaType: "image/x-carlina-nef", want: "application/octet-stream"},
		{name: "raw dng", filename: "carlina łąka.dng", mediaType: "image/x-carlina-dng", want: "application/octet-stream"},
		{name: "raw cr2", filename: "carlina łąka.cr2", mediaType: "image/x-carlina-cr2", want: "application/octet-stream"},
		{name: "raw cr3", filename: "carlina łąka.cr3", mediaType: "image/x-carlina-cr3", want: "application/octet-stream"},
		{name: "raw arw", filename: "carlina łąka.arw", mediaType: "image/x-carlina-arw", want: "application/octet-stream"},
		{name: "raw raf", filename: "carlina łąka.raf", mediaType: "image/x-carlina-raf", want: "application/octet-stream"},
		{name: "raw orf", filename: "carlina łąka.orf", mediaType: "image/x-carlina-orf", want: "application/octet-stream"},
		{name: "raw rw2", filename: "carlina łąka.rw2", mediaType: "image/x-carlina-rw2", want: "application/octet-stream"},
		{name: "raw provider alias", filename: "carlina łąka.cr3", mediaType: "image/x-canon-cr3", want: "application/octet-stream"},
		{name: "legacy unsafe", filename: "carlina łąka.nef", mediaType: "image/tiff", want: "application/octet-stream"},
		{name: "unknown unsafe", filename: "carlina łąka.svg", mediaType: "image/svg+xml", want: "application/octet-stream"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gallery := &stubGalleryService{
				body: []byte("original bytes"), filename: test.filename, mediaType: test.mediaType,
			}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet,
				"/api/v1/gallery/assets/"+authTestUUID(12)+"/original", "", false))
			if response.Code != http.StatusOK || response.Header().Get("Content-Type") != test.want ||
				!strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") ||
				!strings.Contains(response.Header().Get("Content-Disposition"), "filename*") {
				t.Fatalf("gallery original response: status=%d type=%q disposition=%q body=%q",
					response.Code, response.Header().Get("Content-Type"), response.Header().Get("Content-Disposition"), response.Body.String())
			}
		})
	}
}

func TestGalleryDownloadOptionsRequiresMembershipProjectionAndStrictAssetID(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{downloadOptions: catalog.DownloadOptions{
		AssetID: authTestUUID(12), RevisionID: authTestUUID(13), Filename: "carlina łąka.nef",
		MediaType: "image/x-carlina-nef", Bytes: 123456789, Width: 6048, Height: 4024,
		RangeSupported: true, DerivativeDownloadsState: "available",
		Derivatives: []catalog.DerivativeDownloadChoice{{
			Purpose: "review_size", Recipe: "lightbox", Format: "avif", MediaType: "image/avif", State: "ready",
			Width: 1440, Height: 960, Bytes: 1234, URL: "/api/v1/gallery/derivatives/" + authTestUUID(14),
		}},
	}}
	handler := galleryTestHandler(t, identityService, gallery)
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/download-options"

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthorized.Code != http.StatusUnauthorized || gallery.downloadOptionsCalls != 0 {
		t.Fatalf("unauthorized status=%d calls=%d", unauthorized.Code, gallery.downloadOptionsCalls)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		gallery.downloadOptionsCalls != 1 || gallery.downloadOptionsUserID != identityService.session.User.ID ||
		gallery.downloadOptionsAssetID != authTestUUID(12) {
		t.Fatalf("options status=%d headers=%v calls=%d user=%q asset=%q body=%s",
			response.Code, response.Header(), gallery.downloadOptionsCalls, gallery.downloadOptionsUserID,
			gallery.downloadOptionsAssetID, response.Body.String())
	}
	var projection map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"asset_id", "revision_id", "filename", "media_type", "bytes", "width", "height", "range_supported", "derivative_downloads_state", "derivatives"} {
		if _, exists := projection[key]; !exists {
			t.Errorf("download options omitted %q: %s", key, response.Body.String())
		}
	}
	if len(projection) != 10 || strings.Contains(response.Body.String(), "object_key") ||
		strings.Contains(response.Body.String(), "source_path") || strings.Contains(response.Body.String(), "storage") ||
		strings.Contains(response.Body.String(), "binding_id") || strings.Contains(response.Body.String(), "job_id") {
		t.Fatalf("download options leaked an unsafe field: %s", response.Body.String())
	}

	malformed := httptest.NewRecorder()
	handler.ServeHTTP(malformed, authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/assets/not-a-uuid/download-options", "", false))
	if malformed.Code != http.StatusNotFound || gallery.downloadOptionsCalls != 1 ||
		!strings.Contains(malformed.Body.String(), "gallery_asset_not_found") ||
		strings.Contains(malformed.Body.String(), "not-a-uuid") {
		t.Fatalf("malformed status=%d calls=%d body=%s", malformed.Code, gallery.downloadOptionsCalls, malformed.Body.String())
	}
}

func TestGalleryDownloadOptionsClosesAuthorizationAndInternalErrors(t *testing.T) {
	t.Parallel()

	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/download-options"
	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{name: "not found", err: catalog.ErrNotFound, want: http.StatusNotFound},
		{name: "internal", err: errors.New("/private/carlina/object-key"), want: http.StatusInternalServerError},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gallery := &stubGalleryService{downloadOptionsErr: test.err}
			handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
			if response.Code != test.want || strings.Contains(response.Body.String(), "/private/carlina/object-key") {
				t.Fatalf("download options status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestGalleryDerivativeRequestRequiresCSRFAndReturnsPendingState(t *testing.T) {
	t.Parallel()

	identityService := authenticatedStub(identity.SystemRoleUser)
	gallery := &stubGalleryService{requestResult: catalog.DerivativeRequestResult{
		AssetID: authTestUUID(12), RevisionID: authTestUUID(13), Recipe: "lightbox", Created: true,
		Items: []catalog.DerivativeRequestItem{{Format: "jxl", MediaType: "image/jxl", State: "queued"}},
	}}
	handler := galleryTestHandler(t, identityService, gallery)
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/derivatives"
	body := `{"recipe":"lightbox","formats":["jxl"],"intent":"pregenerate"}`

	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, authenticatedRequest(http.MethodPost, path, body, false))
	if denied.Code != http.StatusForbidden || gallery.requestCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", denied.Code, gallery.requestCalls)
	}

	accepted := httptest.NewRecorder()
	acceptedRequest := authenticatedRequest(http.MethodPost, path, body, true)
	acceptedRequest.Header.Set(derivativeNegotiationHeader, "3")
	handler.ServeHTTP(accepted, acceptedRequest)
	if accepted.Code != http.StatusAccepted || accepted.Header().Get("Retry-After") != "1" ||
		gallery.requestCalls != 1 || gallery.requestAssetID != authTestUUID(12) ||
		gallery.derivativeRequest.Recipe != "lightbox" || len(gallery.derivativeRequest.Formats) != 1 ||
		gallery.derivativeRequest.Intent == nil || *gallery.derivativeRequest.Intent != "pregenerate" ||
		gallery.derivativeRequest.ClientNegotiationVersion != 3 {
		t.Fatalf("request status=%d retry=%q calls=%d asset=%s input=%+v body=%s",
			accepted.Code, accepted.Header().Get("Retry-After"), gallery.requestCalls,
			gallery.requestAssetID, gallery.derivativeRequest, accepted.Body.String())
	}
}

func TestGalleryDerivativeRequestIntentWireIsUnambiguous(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{requestResult: catalog.DerivativeRequestResult{
		AssetID: authTestUUID(12), RevisionID: authTestUUID(13), Recipe: "lightbox",
		Items: []catalog.DerivativeRequestItem{{Format: "jpeg", MediaType: "image/jpeg", State: "ready"}},
	}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/derivatives"
	for _, body := range []string{
		`{"recipe":"lightbox","formats":["jpeg"],"intent":null}`,
		`{"recipe":"lightbox","formats":["jpeg"],"intent":false}`,
		`{"recipe":"lightbox","formats":["jpeg"],"intent":"pregenerate","intent":"visible"}`,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, body, true))
		if response.Code != http.StatusBadRequest || gallery.requestCalls != 0 ||
			!strings.Contains(response.Body.String(), "invalid_json") || strings.Contains(response.Body.String(), `"intent"`) {
			t.Fatalf("invalid intent body=%s status=%d calls=%d response=%s",
				body, response.Code, gallery.requestCalls, response.Body.String())
		}
	}

	omitted := httptest.NewRecorder()
	handler.ServeHTTP(omitted, authenticatedRequest(http.MethodPost, path,
		`{"recipe":"lightbox","formats":["jpeg"]}`, true))
	if omitted.Code != http.StatusOK || gallery.requestCalls != 1 || gallery.derivativeRequest.Intent != nil {
		t.Fatalf("omitted intent status=%d calls=%d request=%+v body=%s",
			omitted.Code, gallery.requestCalls, gallery.derivativeRequest, omitted.Body.String())
	}
}

func TestGalleryDeepZoomPrepareRequiresCSRFAndAnExactEmptyJSONObject(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{deepZoomInfo: catalog.DeepZoomInfo{
		Context: "http://iiif.io/api/image/3/context.json", Protocol: "http://iiif.io/api/image", Type: "ImageService3", Profile: "level0",
		AssetID: authTestUUID(12), RevisionID: authTestUUID(13), Width: 6048, Height: 4024,
		Tiles:            []catalog.DeepZoomTileInfo{{Width: 512, ScaleFactors: []int{1, 2, 4, 8, 16}}},
		PreferredFormats: []string{"jpg"}, State: "queued", TilesTotal: 100, TilesReady: 0, Created: true,
	}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/deep-zoom/prepare"

	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, authenticatedRequest(http.MethodPost, path, `{}`, false))
	if denied.Code != http.StatusForbidden || gallery.deepZoomPrepareCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", denied.Code, gallery.deepZoomPrepareCalls)
	}
	for _, body := range []string{"", `[]`, `{"unexpected":true}`, `{"x":1,"x":2}`} {
		response := httptest.NewRecorder()
		request := authenticatedRequest(http.MethodPost, path, body, true)
		if body == "" {
			request.Header.Set("Content-Type", "application/json")
		}
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || gallery.deepZoomPrepareCalls != 0 ||
			!strings.Contains(response.Body.String(), "invalid_json") {
			t.Fatalf("invalid preparation body=%q status=%d calls=%d response=%s", body, response.Code, gallery.deepZoomPrepareCalls, response.Body.String())
		}
	}
	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, authenticatedRequest(http.MethodPost, path, `{}`, true))
	if accepted.Code != http.StatusAccepted || accepted.Header().Get("Cache-Control") != "no-store" ||
		accepted.Header().Get("Retry-After") != "1" || gallery.deepZoomPrepareCalls != 1 ||
		gallery.deepZoomAssetID != authTestUUID(12) || !strings.Contains(accepted.Body.String(), `"protocol":"http://iiif.io/api/image"`) || !strings.Contains(accepted.Body.String(), `"profile":"level0"`) ||
		!strings.Contains(accepted.Body.String(), `"id":"/api/v1/gallery/assets/`+authTestUUID(12)+`/deep-zoom"`) ||
		strings.Contains(accepted.Body.String(), "object_key") || strings.Contains(accepted.Body.String(), "source_path") {
		t.Fatalf("prepare status=%d calls=%d headers=%v body=%s", accepted.Code, gallery.deepZoomPrepareCalls, accepted.Header(), accepted.Body.String())
	}
}

func TestGalleryDeepZoomPrepareRejectsUnsupportedDimensions(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{deepZoomPrepareErr: catalog.ErrUnsupportedDeepZoom}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/deep-zoom/prepare"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, `{}`, true))
	if response.Code != http.StatusUnprocessableEntity || gallery.deepZoomPrepareCalls != 1 ||
		!strings.Contains(response.Body.String(), "deep_zoom_unsupported") || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unsupported deep zoom status=%d calls=%d headers=%v body=%s", response.Code, gallery.deepZoomPrepareCalls, response.Header(), response.Body.String())
	}
}

func TestGalleryDeepZoomCacheReclaimIsPrivateBodylessAndClosed(t *testing.T) {
	t.Parallel()

	assetID := authTestUUID(12)
	gallery := &stubGalleryService{deepZoomReclaim: catalog.DeepZoomReclaimResult{State: "queued"}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/cache"

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodDelete, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized || gallery.deepZoomReclaimCalls != 0 {
		t.Fatalf("unauthenticated status=%d calls=%d", unauthenticated.Code, gallery.deepZoomReclaimCalls)
	}
	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodDelete, path, "", false))
	if withoutCSRF.Code != http.StatusForbidden || gallery.deepZoomReclaimCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, gallery.deepZoomReclaimCalls)
	}
	crossSiteRequest := authenticatedRequest(http.MethodDelete, path, "", true)
	crossSiteRequest.Header.Set("Origin", "https://cross-site.invalid")
	crossSite := httptest.NewRecorder()
	handler.ServeHTTP(crossSite, crossSiteRequest)
	if crossSite.Code != http.StatusForbidden || gallery.deepZoomReclaimCalls != 0 {
		t.Fatalf("cross-site status=%d calls=%d", crossSite.Code, gallery.deepZoomReclaimCalls)
	}
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodDelete, path, "unexpected", true),
		authenticatedRequest(http.MethodDelete, path+"?pyramid_id="+authTestUUID(13), "", true),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || gallery.deepZoomReclaimCalls != 0 ||
			!strings.Contains(response.Body.String(), "invalid_deep_zoom_cache_request") {
			t.Fatalf("invalid reclaim status=%d calls=%d body=%s", response.Code, gallery.deepZoomReclaimCalls, response.Body.String())
		}
	}
	chunked := authenticatedRequest(http.MethodDelete, path, "", true)
	chunked.ContentLength = -1
	chunked.TransferEncoding = []string{"chunked"}
	chunked.Body = io.NopCloser(strings.NewReader(""))
	chunkedResponse := httptest.NewRecorder()
	handler.ServeHTTP(chunkedResponse, chunked)
	if chunkedResponse.Code != http.StatusBadRequest || gallery.deepZoomReclaimCalls != 0 {
		t.Fatalf("chunked reclaim status=%d calls=%d", chunkedResponse.Code, gallery.deepZoomReclaimCalls)
	}
	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, authenticatedRequest(http.MethodDelete, path, "", true))
	if accepted.Code != http.StatusAccepted || accepted.Header().Get("Cache-Control") != "no-store" || accepted.Header().Get("Retry-After") != "1" ||
		gallery.deepZoomReclaimCalls != 1 || gallery.deepZoomAssetID != assetID || !strings.Contains(accepted.Body.String(), `"state":"queued"`) ||
		strings.Contains(accepted.Body.String(), "pyramid_id") || strings.Contains(accepted.Body.String(), "object_key") || strings.Contains(accepted.Body.String(), "job_id") {
		t.Fatalf("accepted reclaim status=%d calls=%d headers=%v body=%s", accepted.Code, gallery.deepZoomReclaimCalls, accepted.Header(), accepted.Body.String())
	}
	gallery.deepZoomReclaim = catalog.DeepZoomReclaimResult{State: "unchanged"}
	unchanged := httptest.NewRecorder()
	handler.ServeHTTP(unchanged, authenticatedRequest(http.MethodDelete, path, "", true))
	if unchanged.Code != http.StatusOK || unchanged.Header().Get("Retry-After") != "" || !strings.Contains(unchanged.Body.String(), `"state":"unchanged"`) {
		t.Fatalf("unchanged reclaim status=%d headers=%v body=%s", unchanged.Code, unchanged.Header(), unchanged.Body.String())
	}
}

func TestGalleryDeepZoomCacheReclaimMapsClosedErrors(t *testing.T) {
	t.Parallel()

	assetID := authTestUUID(12)
	path := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/cache"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "hidden", err: catalog.ErrNotFound, want: http.StatusNotFound, code: "gallery_asset_not_found"},
		{name: "busy", err: catalog.ErrDeepZoomReclaimBusy, want: http.StatusConflict, code: "deep_zoom_cache_busy"},
		{name: "unavailable", err: errors.New("private backend failed"), want: http.StatusServiceUnavailable, code: "deep_zoom_cache_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gallery := &stubGalleryService{deepZoomReclaimErr: test.err}
			response := httptest.NewRecorder()
			galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery).ServeHTTP(response, authenticatedRequest(http.MethodDelete, path, "", true))
			if response.Code != test.want || gallery.deepZoomReclaimCalls != 1 || !strings.Contains(response.Body.String(), test.code) ||
				strings.Contains(response.Body.String(), "private backend") {
				t.Fatalf("%s reclaim status=%d calls=%d body=%s", test.name, response.Code, gallery.deepZoomReclaimCalls, response.Body.String())
			}
		})
	}
}

func TestGalleryDeepZoomInfoAndStaticTileAreStrictAndPrivate(t *testing.T) {
	t.Parallel()

	assetID := authTestUUID(12)
	gallery := &stubGalleryService{body: []byte("deep zoom jpeg"), deepZoomInfo: catalog.DeepZoomInfo{
		Context: "http://iiif.io/api/image/3/context.json", Protocol: "http://iiif.io/api/image", Type: "ImageService3", Profile: "level0",
		AssetID: assetID, RevisionID: authTestUUID(13), Width: 1025, Height: 513,
		Tiles:            []catalog.DeepZoomTileInfo{{Width: 512, ScaleFactors: []int{1, 2, 4}}},
		PreferredFormats: []string{"jpg"}, State: "ready", TilesTotal: 9, TilesReady: 9,
	}}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	infoPath := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/info.json"
	info := httptest.NewRecorder()
	handler.ServeHTTP(info, authenticatedRequest(http.MethodGet, infoPath, "", false))
	if info.Code != http.StatusOK || info.Header().Get("Cache-Control") != "no-store" || gallery.deepZoomInfoCalls != 1 ||
		!strings.Contains(info.Body.String(), `"protocol":"http://iiif.io/api/image"`) || !strings.Contains(info.Body.String(), `"profile":"level0"`) || strings.Contains(info.Body.String(), "pyramid_id") ||
		!strings.Contains(info.Body.String(), `"id":"/api/v1/gallery/assets/`+assetID+`/deep-zoom"`) || strings.Contains(info.Body.String(), "backend_key") {
		t.Fatalf("info status=%d calls=%d headers=%v body=%s", info.Code, gallery.deepZoomInfoCalls, info.Header(), info.Body.String())
	}
	for _, path := range []string{
		infoPath + "?revision_id=" + authTestUUID(13),
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/00,0,512,512/512,512/0/default.jpg",
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/0,0,512,512/512,/0/default.jpg",
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/0,0,512,512/512,512/90/default.jpg",
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/full/257,/0/default.jpg",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "00,0") || strings.Contains(response.Body.String(), "revision_id") {
			t.Fatalf("strict deep zoom path=%q status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	tilePath := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/0,0,512,512/512,512/0/default.jpg"
	tile := httptest.NewRecorder()
	handler.ServeHTTP(tile, authenticatedRequest(http.MethodGet, tilePath, "", false))
	if tile.Code != http.StatusOK || tile.Body.String() != "deep zoom jpeg" || tile.Header().Get("Cache-Control") != "private, no-cache" ||
		tile.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" || tile.Header().Get("Content-Type") != "image/jpeg" ||
		tile.Header().Get("Content-Length") != "14" || gallery.deepZoomTileCalls != 1 ||
		gallery.deepZoomTileRequest.RegionWidth != 512 || gallery.deepZoomTileRequest.OutputWidth != 512 || gallery.deepZoomTileRequest.OutputHeight != 512 {
		t.Fatalf("tile status=%d calls=%d request=%+v headers=%v body=%q", tile.Code, gallery.deepZoomTileCalls, gallery.deepZoomTileRequest, tile.Header(), tile.Body.String())
	}
	// Pinned libvips/OSD IIIF3 uses exact output pairs rather than `w,`.
	remainderPath := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/1024,0,1,513/1,257/0/default.jpg"
	remainder := httptest.NewRecorder()
	handler.ServeHTTP(remainder, authenticatedRequest(http.MethodGet, remainderPath, "", false))
	if remainder.Code != http.StatusOK || remainder.Body.String() != "deep zoom jpeg" || gallery.deepZoomTileCalls != 2 ||
		gallery.deepZoomTileRequest.RegionX != 1024 || gallery.deepZoomTileRequest.RegionY != 0 ||
		gallery.deepZoomTileRequest.RegionWidth != 1 || gallery.deepZoomTileRequest.RegionHeight != 513 ||
		gallery.deepZoomTileRequest.OutputWidth != 1 || gallery.deepZoomTileRequest.OutputHeight != 257 {
		t.Fatalf("remainder tile status=%d calls=%d request=%+v body=%q", remainder.Code, gallery.deepZoomTileCalls, gallery.deepZoomTileRequest, remainder.Body.String())
	}
	fullPath := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/full/257,129/0/default.jpg"
	full := httptest.NewRecorder()
	handler.ServeHTTP(full, authenticatedRequest(http.MethodGet, fullPath, "", false))
	if full.Code != http.StatusOK || full.Body.String() != "deep zoom jpeg" || gallery.deepZoomTileCalls != 3 ||
		!gallery.deepZoomTileRequest.Full || gallery.deepZoomTileRequest.OutputWidth != 257 || gallery.deepZoomTileRequest.OutputHeight != 129 {
		t.Fatalf("full tile status=%d calls=%d request=%+v body=%q", full.Code, gallery.deepZoomTileCalls, gallery.deepZoomTileRequest, full.Body.String())
	}
}

func TestGalleryDeepZoomFullMaxRouteIsStrict(t *testing.T) {
	t.Parallel()

	assetID := authTestUUID(12)
	gallery := &stubGalleryService{body: []byte("deep zoom jpeg")}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	path := "/api/v1/gallery/assets/" + assetID + "/deep-zoom/full/max/0/default.jpg"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
	if response.Code != http.StatusOK || gallery.deepZoomTileCalls != 1 || !gallery.deepZoomTileRequest.Full || !gallery.deepZoomTileRequest.Max ||
		gallery.deepZoomTileRequest.OutputWidth != 0 || gallery.deepZoomTileRequest.OutputHeight != 0 {
		t.Fatalf("full/max status=%d calls=%d request=%+v body=%q", response.Code, gallery.deepZoomTileCalls, gallery.deepZoomTileRequest, response.Body.String())
	}
	for _, invalid := range []string{
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/0,0,1,1/max/0/default.jpg",
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/full/Max/0/default.jpg",
		"/api/v1/gallery/assets/" + assetID + "/deep-zoom/full/max,/0/default.jpg",
		path + "?debug=1",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, invalid, "", false))
		if response.Code != http.StatusNotFound || gallery.deepZoomTileCalls != 1 {
			t.Fatalf("invalid full/max route=%q status=%d calls=%d", invalid, response.Code, gallery.deepZoomTileCalls)
		}
	}
}

func TestGalleryDeliveryRejectsMalformedRangeWithoutInventingLength(t *testing.T) {
	t.Parallel()

	gallery := &stubGalleryService{body: []byte("0123456789")}
	handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
	request := authenticatedRequest(http.MethodGet,
		"/api/v1/gallery/derivatives/"+authTestUUID(14), "", false)
	request.Header.Set("Range", "bytes=0-1,4-5")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestedRangeNotSatisfiable ||
		response.Header().Get("Content-Range") != "" || gallery.derivativeRange.Present {
		t.Fatalf("invalid range status=%d content-range=%q request=%+v body=%s",
			response.Code, response.Header().Get("Content-Range"), gallery.derivativeRange, response.Body.String())
	}
}

type stubGalleryService struct {
	page                     catalog.TimelinePage
	timelineErr              error
	foldersPage              catalog.FolderPage
	foldersErr               error
	body                     []byte
	filename                 string
	mediaType                string
	timelineCalls            int
	timelineUserID           string
	timelineOptions          catalog.TimelineOptions
	foldersCalls             int
	foldersUserID            string
	folderOptions            catalog.FolderOptions
	derivativeRange          catalog.ByteRange
	derivativeAuthorizeCalls int
	derivativeOpenCalls      int
	derivativeAuthorizeErr   error
	derivativeOpenErr        error
	originalRevisionCalls    int
	originalRevisionID       string
	downloadOptions          catalog.DownloadOptions
	downloadOptionsErr       error
	downloadOptionsCalls     int
	downloadOptionsUserID    string
	downloadOptionsAssetID   string
	requestResult            catalog.DerivativeRequestResult
	requestCalls             int
	requestAssetID           string
	derivativeRequest        catalog.DerivativeRequest
	deepZoomInfo             catalog.DeepZoomInfo
	deepZoomReclaim          catalog.DeepZoomReclaimResult
	deepZoomPrepareErr       error
	deepZoomReclaimErr       error
	deepZoomInfoErr          error
	deepZoomPrepareCalls     int
	deepZoomReclaimCalls     int
	deepZoomInfoCalls        int
	deepZoomTileCalls        int
	deepZoomAssetID          string
	deepZoomTileRequest      catalog.DeepZoomIIIFRequest
	deepZoomTileErr          error
}

func (service *stubGalleryService) Timeline(_ context.Context, userID string, options catalog.TimelineOptions) (catalog.TimelinePage, error) {
	service.timelineCalls++
	service.timelineUserID = userID
	service.timelineOptions = options
	return service.page, service.timelineErr
}

func (service *stubGalleryService) Folders(_ context.Context, userID string, options catalog.FolderOptions) (catalog.FolderPage, error) {
	service.foldersCalls++
	service.foldersUserID = userID
	service.folderOptions = options
	return service.foldersPage, service.foldersErr
}

func (service *stubGalleryService) RequestDerivatives(_ context.Context, _ string, assetID string,
	request catalog.DerivativeRequest,
) (catalog.DerivativeRequestResult, error) {
	service.requestCalls++
	service.requestAssetID = assetID
	service.derivativeRequest = request
	return service.requestResult, nil
}

func (service *stubGalleryService) AuthorizeDerivative(_ context.Context, _, _ string, requested catalog.ByteRange) (catalog.DerivativeAuthorization, error) {
	service.derivativeAuthorizeCalls++
	service.derivativeRange = requested
	if service.derivativeAuthorizeErr != nil {
		return catalog.DerivativeAuthorization{}, service.derivativeAuthorizeErr
	}
	delivery := service.delivery(requested, false)
	return catalog.DerivativeAuthorization{
		MediaType: delivery.MediaType,
		SHA256:    delivery.SHA256,
		Bytes:     delivery.Bytes,
		Offset:    delivery.Offset,
		Length:    delivery.Length,
	}, nil
}

func (service *stubGalleryService) OpenDerivative(_ context.Context, authorization catalog.DerivativeAuthorization) (catalog.Delivery, error) {
	service.derivativeOpenCalls++
	if service.derivativeOpenErr != nil {
		return catalog.Delivery{}, service.derivativeOpenErr
	}
	delivery := service.delivery(catalog.ByteRange{}, false)
	start := authorization.Offset
	end := start + authorization.Length
	if start < 0 || end < start || end > int64(len(service.body)) {
		return catalog.Delivery{}, errors.New("stub derivative authorization is invalid")
	}
	delivery.Reader = io.NopCloser(bytes.NewReader(service.body[start:end]))
	delivery.MediaType = authorization.MediaType
	delivery.SHA256 = authorization.SHA256
	delivery.Bytes = authorization.Bytes
	delivery.Offset = authorization.Offset
	delivery.Length = authorization.Length
	return delivery, nil
}

func (service *stubGalleryService) OpenOriginal(_ context.Context, _, _ string, requested catalog.ByteRange) (catalog.Delivery, error) {
	return service.delivery(requested, true), nil
}

func (service *stubGalleryService) OpenOriginalRevision(_ context.Context, _, _, revisionID string, requested catalog.ByteRange) (catalog.Delivery, error) {
	service.originalRevisionCalls++
	service.originalRevisionID = revisionID
	return service.delivery(requested, true), nil
}

func (service *stubGalleryService) DownloadOptions(_ context.Context, userID, assetID string) (catalog.DownloadOptions, error) {
	service.downloadOptionsCalls++
	service.downloadOptionsUserID = userID
	service.downloadOptionsAssetID = assetID
	return service.downloadOptions, service.downloadOptionsErr
}

func (service *stubGalleryService) PrepareDeepZoom(_ context.Context, _ string, assetID string) (catalog.DeepZoomInfo, error) {
	service.deepZoomPrepareCalls++
	service.deepZoomAssetID = assetID
	return service.deepZoomInfo, service.deepZoomPrepareErr
}

func (service *stubGalleryService) ReclaimDeepZoomCache(_ context.Context, _ string, assetID string) (catalog.DeepZoomReclaimResult, error) {
	service.deepZoomReclaimCalls++
	service.deepZoomAssetID = assetID
	return service.deepZoomReclaim, service.deepZoomReclaimErr
}

func (service *stubGalleryService) DeepZoomInfo(_ context.Context, _ string, assetID string) (catalog.DeepZoomInfo, error) {
	service.deepZoomInfoCalls++
	service.deepZoomAssetID = assetID
	return service.deepZoomInfo, service.deepZoomInfoErr
}

func (service *stubGalleryService) OpenDeepZoomTile(_ context.Context, _ string, assetID string, request catalog.DeepZoomIIIFRequest) (catalog.Delivery, error) {
	service.deepZoomTileCalls++
	service.deepZoomAssetID = assetID
	service.deepZoomTileRequest = request
	if service.deepZoomTileErr != nil {
		return catalog.Delivery{}, service.deepZoomTileErr
	}
	delivery := service.delivery(catalog.ByteRange{}, false)
	delivery.MediaType = "image/jpeg"
	return delivery, nil
}

func (service *stubGalleryService) delivery(requested catalog.ByteRange, original bool) catalog.Delivery {
	body := service.body
	offset := int64(0)
	if requested.Present {
		if requested.Suffix {
			length := requested.Start
			if length > int64(len(body)) {
				length = int64(len(body))
			}
			offset = int64(len(body)) - length
			body = body[offset:]
		} else {
			offset = requested.Start
			end := requested.End + 1
			if requested.End < 0 || end > int64(len(body)) {
				end = int64(len(body))
			}
			body = body[offset:end]
		}
	}
	mediaType := service.mediaType
	if mediaType == "" {
		mediaType = "image/jxl"
	}
	return catalog.Delivery{
		Reader: io.NopCloser(bytes.NewReader(body)), MediaType: mediaType,
		Filename: service.filename, SHA256: strings.Repeat("a", 64), Bytes: int64(len(service.body)),
		Offset: offset, Length: int64(len(body)), Original: original,
	}
}

func galleryTestHandler(t *testing.T, identityService identity.Service, gallery catalog.GalleryService) http.Handler {
	t.Helper()
	return New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Identity: identityService, Gallery: gallery,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}

func TestGalleryTextScalarQueryParsing(t *testing.T) {
	t.Parallel()
	query := url.Values{"text": {`"été   en ville" 100%_done 日本語`}, "q": {"filename"}}
	request := httptest.NewRequest(http.MethodGet, "/?"+query.Encode(), nil)
	timeline, err := parseTimelineOptions(request)
	if err != nil || strings.Join(timeline.Filter.TextTerms, "|") != "été en ville|100%_done|日本語" || strings.Join(timeline.Filter.FilenameTerms, "|") != "filename" {
		t.Fatalf("timeline text = %+v, %v", timeline.Filter, err)
	}
	folder, err := parseFolderOptions(request)
	if err != nil || strings.Join(folder.Filter.TextTerms, "|") != "été en ville|100%_done|日本語" || strings.Join(folder.Filter.FilenameTerms, "|") != "filename" {
		t.Fatalf("folder text = %+v, %v", folder.Filter, err)
	}
	expression, err := catalogpredicate.EncodeExpression(catalog.CatalogExpression{Version: catalog.CatalogExpressionVersion, Root: catalog.CatalogExpressionRoot{AnyOf: []catalog.CatalogExpressionClause{{FilenameTerms: []string{"first"}}, {FilenameTerms: []string{"second"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range []url.Values{
		{"text": {"first", "second"}}, {"text": {""}}, {"text": {"ab"}}, {"text": {`"unfinished`}},
		{"text": {"one two tre four five"}}, {"text": {"needle"}, "expr": {expression}},
	} {
		request := httptest.NewRequest(http.MethodGet, "/?"+values.Encode(), nil)
		if _, err := parseTimelineOptions(request); err == nil {
			t.Errorf("timeline accepted malformed text %v", values)
		}
		if _, err := parseFolderOptions(request); err == nil {
			t.Errorf("folders accepted malformed text %v", values)
		}
	}
}

func TestGalleryAnalysisTagQueryParsing(t *testing.T) {
	t.Parallel()
	id := authTestUUID(20)
	query := url.Values{"analysis_tag": {id + "," + strings.ToUpper(id)}, "analysis_tag_branch": {id}, "tag": {id}, "text": {"100%_done"}}
	request := httptest.NewRequest(http.MethodGet, "/?"+query.Encode(), nil)
	timeline, err := parseTimelineOptions(request)
	if err != nil || len(timeline.Filter.AnalysisTagNodeIDs) != 1 || len(timeline.Filter.AnalysisTagBranchNodeIDs) != 0 || len(timeline.Filter.ExactTagNodeIDs) != 1 || !timeline.Filter.HasTextPredicates() {
		t.Fatalf("timeline AI=%+v %v", timeline.Filter, err)
	}
	folder, err := parseFolderOptions(request)
	if err != nil || len(folder.Filter.AnalysisTagNodeIDs) != 1 || len(folder.Filter.ExactTagNodeIDs) != 1 {
		t.Fatalf("folder AI=%+v %v", folder.Filter, err)
	}
	expr, err := catalogpredicate.EncodeExpression(catalog.CatalogExpression{Version: 1, Root: catalog.CatalogExpressionRoot{AnyOf: []catalog.CatalogExpressionClause{{FilenameTerms: []string{"first"}}, {FilenameTerms: []string{"second"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range []url.Values{{"analysis_tag": {""}}, {"analysis_tag": {"invalid"}}, {"analysis_tag": {id, id}}, {"analysis_tag_branch": {id + ","}}, {"analysis_tag": {id}, "expr": {expr}}} {
		r := httptest.NewRequest(http.MethodGet, "/?"+values.Encode(), nil)
		if _, err := parseTimelineOptions(r); err == nil {
			t.Errorf("timeline admitted %v", values)
		}
		if _, err := parseFolderOptions(r); err == nil {
			t.Errorf("folder admitted %v", values)
		}
	}
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = authTestUUID(30 + i)
	}
	if _, err := parseTimelineOptions(httptest.NewRequest(http.MethodGet, "/?"+(url.Values{"analysis_tag": {strings.Join(ids, ",")}, "tag": {id}}).Encode(), nil)); err == nil {
		t.Fatal("combined cap not enforced")
	}
}
