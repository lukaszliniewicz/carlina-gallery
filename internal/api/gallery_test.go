package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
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
	gallery := &stubGalleryService{foldersPage: catalog.FolderPage{Sources: []catalog.FolderSource{}, Entries: []catalog.FolderEntry{}, Breadcrumbs: []catalog.FolderBreadcrumb{}}}
	response := httptest.NewRecorder()
	galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery).ServeHTTP(response,
		authenticatedRequest(http.MethodGet, "/api/v1/gallery/folders?expr="+url.QueryEscape(encoded), "", false))
	if response.Code != http.StatusOK || gallery.folderOptions.Expression == nil || gallery.folderOptions.Expression.Digest() == "" {
		t.Fatalf("folders status=%d options=%+v body=%s", response.Code, gallery.folderOptions, response.Body.String())
	}
	for _, scalar := range []string{"q=beach", "capture_after=2026-08-23T00%3A00%3A00Z", "tag=" + authTestUUID(72), "tag_branch=" + authTestUUID(73), "album=" + authTestUUID(74), "favorite=1", "rating_min=3", "library_favorite=1", "library_rating_min=4"} {
		gallery := &stubGalleryService{}
		response := httptest.NewRecorder()
		galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery).ServeHTTP(response,
			authenticatedRequest(http.MethodGet, "/api/v1/gallery/folders?expr="+url.QueryEscape(encoded)+"&"+scalar, "", false))
		if response.Code != http.StatusBadRequest || gallery.foldersCalls != 0 {
			t.Errorf("expression with %q status=%d calls=%d", scalar, response.Code, gallery.foldersCalls)
		}
	}
}

func TestGalleryPreferenceFilterQueryForwardsStrictPredicatesToFolders(t *testing.T) {
	t.Parallel()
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
		path := "/api/v1/gallery/folders?" + query
		gallery := &stubGalleryService{}
		handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusBadRequest || gallery.foldersCalls != 0 || !strings.Contains(response.Body.String(), "invalid_gallery_query") || strings.Contains(response.Body.String(), query) {
			t.Errorf("invalid preference query %q path=%q status=%d calls=%d body=%s", query, path, response.Code, gallery.foldersCalls, response.Body.String())
		}
	}
}

func TestGalleryTagFilterQueryForwardsCanonicalPredicatesToFolders(t *testing.T) {
	t.Parallel()

	exactFirst := authTestUUID(21)
	exactSecond := authTestUUID(22)
	branch := authTestUUID(23)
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

func TestGalleryAlbumFilterQueryCanonicalizesAndComposesForFolders(t *testing.T) {
	t.Parallel()

	albumID := authTestUUID(30)
	tagID := authTestUUID(31)
	query := "album=" + strings.ToUpper(albumID) + "&tag=" + tagID +
		"&q=Carlin%C3%A1+%22family+photos%22&capture_after=2026-08-01T00%3A00%3A00Z&capture_before=2026-08-02T00%3A00%3A00Z"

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
		path := "/api/v1/gallery/folders?" + query
		gallery := &stubGalleryService{}
		handler := galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusBadRequest || gallery.foldersCalls != 0 ||
			!strings.Contains(response.Body.String(), "invalid_gallery_query") || strings.Contains(response.Body.String(), validID) ||
			strings.Contains(response.Body.String(), "not-a-uuid") {
			t.Errorf("invalid album query %q path=%q status=%d calls=%d body=%s", query, path, response.Code, gallery.foldersCalls, response.Body.String())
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
		path := "/api/v1/gallery/folders?" + query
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

	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/original"
	for _, test := range []struct{ asked, body, contentRange string }{
		{"bytes=2-5", "2345", "bytes 2-5/10"},
		{"bytes=7-", "789", "bytes 7-9/10"},
		{"bytes=-3", "789", "bytes 7-9/10"},
	} {
		request := authenticatedRequest(http.MethodGet, path, "", false)
		request.Header.Set("Range", test.asked)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusPartialContent || response.Body.String() != test.body ||
			response.Header().Get("Content-Range") != test.contentRange ||
			response.Header().Get("Content-Length") != strconv.Itoa(len(test.body)) ||
			response.Header().Get("Accept-Ranges") != "bytes" ||
			response.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Fatalf("%s: status=%d headers=%v body=%q", test.asked, response.Code, response.Header(), response.Body.String())
		}
	}
	unchanged := authenticatedRequest(http.MethodGet, path, "", false)
	unchanged.Header.Set("If-None-Match", `"sha256-`+strings.Repeat("a", 64)+`"`)
	notModified := httptest.NewRecorder()
	handler.ServeHTTP(notModified, unchanged)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("unchanged original: status=%d body=%q", notModified.Code, notModified.Body.String())
	}

	original := httptest.NewRecorder()
	handler.ServeHTTP(original, authenticatedRequest(http.MethodHead, path, "", false))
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
		RangeSupported: true,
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
	for _, key := range []string{"asset_id", "revision_id", "filename", "media_type", "bytes", "width", "height", "range_supported"} {
		if _, exists := projection[key]; !exists {
			t.Errorf("download options omitted %q: %s", key, response.Body.String())
		}
	}
	if len(projection) != 8 || strings.Contains(response.Body.String(), "object_key") ||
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
		"/api/v1/gallery/assets/"+authTestUUID(14)+"/original", "", false)
	request.Header.Set("Range", "bytes=0-1,4-5")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestedRangeNotSatisfiable ||
		response.Header().Get("Content-Range") != "" {
		t.Fatalf("invalid range status=%d content-range=%q body=%s",
			response.Code, response.Header().Get("Content-Range"), response.Body.String())
	}
}

type stubGalleryService struct {
	// Methods that a test does not need.
	catalog.GalleryService

	foldersPage            catalog.FolderPage
	foldersErr             error
	body                   []byte
	filename               string
	mediaType              string
	foldersCalls           int
	foldersUserID          string
	folderOptions          catalog.FolderOptions
	originalRevisionCalls  int
	originalRevisionID     string
	downloadOptions        catalog.DownloadOptions
	downloadOptionsErr     error
	downloadOptionsCalls   int
	downloadOptionsUserID  string
	downloadOptionsAssetID string
	deepZoomInfo           catalog.DeepZoomInfo
	deepZoomReclaim        catalog.DeepZoomReclaimResult
	deepZoomPrepareErr     error
	deepZoomReclaimErr     error
	deepZoomInfoErr        error
	deepZoomPrepareCalls   int
	deepZoomReclaimCalls   int
	deepZoomInfoCalls      int
	deepZoomTileCalls      int
	deepZoomAssetID        string
	deepZoomTileRequest    catalog.DeepZoomIIIFRequest
	deepZoomTileErr        error
}

func (service *stubGalleryService) Folders(_ context.Context, userID string, options catalog.FolderOptions) (catalog.FolderPage, error) {
	service.foldersCalls++
	service.foldersUserID = userID
	service.folderOptions = options
	return service.foldersPage, service.foldersErr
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
		if _, err := parseFolderOptions(r); err == nil {
			t.Errorf("folder admitted %v", values)
		}
	}
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = authTestUUID(30 + i)
	}
	if _, err := parseFolderOptions(httptest.NewRequest(http.MethodGet, "/?"+(url.Values{"analysis_tag": {strings.Join(ids, ",")}, "tag": {id}}).Encode(), nil)); err == nil {
		t.Fatal("combined cap not enforced")
	}
}
