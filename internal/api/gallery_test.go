package api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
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

// Somebody goes on with a download that has broken off. If the photo has another
// file by then, the end of that does not fit to the beginning of the old one.
func TestTheRestOfAnOriginalOnlyFitsToTheSameFile(t *testing.T) {
	t.Parallel()
	const present = `"sha256-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`
	for name, test := range map[string]struct {
		begun, rest string
		status      int
		body        string
	}{
		"the same file":              {present, "bytes=6-", http.StatusPartialContent, "6789"},
		"another file":               {`"sha256-bbbb"`, "bytes=6-", http.StatusOK, "0123456789"},
		"a shorter file":             {`"sha256-bbbb"`, "bytes=12-", http.StatusOK, "0123456789"},
		"a weak comparison":          {"W/" + present, "bytes=6-", http.StatusOK, "0123456789"},
		"only a date":                {"Sat, 26 Dec 2026 10:00:00 GMT", "bytes=6-", http.StatusOK, "0123456789"},
		"no part, only a comparison": {present, "", http.StatusOK, "0123456789"},
	} {
		t.Run(name, func(t *testing.T) {
			gallery := &stubGalleryService{body: []byte("0123456789"), filename: "photo.jpg"}
			request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/assets/"+authTestUUID(14)+"/original", "", false)
			request.Header.Set("If-Range", test.begun)
			request.Header.Set("Range", test.rest)
			response := httptest.NewRecorder()
			galleryTestHandler(t, authenticatedStub(identity.SystemRoleUser), gallery).ServeHTTP(response, request)
			if response.Code != test.status || response.Body.String() != test.body ||
				(response.Header().Get("Content-Range") != "") != (test.status == http.StatusPartialContent) {
				t.Errorf("status %d, %q, %v", response.Code, response.Body.String(), response.Header())
			}
		})
	}
}

type stubGalleryService struct {
	// Methods that a test does not need.
	catalog.GalleryService

	body      []byte
	filename  string
	mediaType string
}

func (service *stubGalleryService) OpenOriginal(_ context.Context, _, _ string, requested catalog.ByteRange) (catalog.Delivery, error) {
	if requested.Present && !requested.Suffix && requested.Start >= int64(len(service.body)) {
		return catalog.Delivery{}, storage.ErrRangeNotSatisfiable
	}
	return service.delivery(requested, true), nil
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
