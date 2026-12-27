package api

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	galleryUUIDPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	gallerySHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func registerGalleryRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/gallery/assets/{assetID}/deep-zoom/prepare", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		assetID := request.PathValue("assetID")
		if !galleryUUIDPattern.MatchString(assetID) || !decodeEmptyGalleryJSONObject(writer, request) {
			if galleryUUIDPattern.MatchString(assetID) {
				// The decoder wrote the closed JSON error already.
				return
			}
			writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			return
		}
		info, err := dependencies.Gallery.PrepareDeepZoom(request.Context(), session.User.ID, assetID)
		if err != nil {
			switch {
			case errors.Is(err, catalog.ErrNotFound):
				writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			case errors.Is(err, catalog.ErrUnsupportedDeepZoom):
				writeError(writer, request, http.StatusUnprocessableEntity, "deep_zoom_unsupported", "a deep zoom view could not be prepared for this image")
			case errors.Is(err, catalog.ErrDeepZoomReclaimBusy):
				writeError(writer, request, http.StatusConflict, "deep_zoom_cache_busy", "the deep zoom cache is being reclaimed")
			default:
				dependencies.Logger.Error("prepare gallery deep zoom", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusInternalServerError, "deep_zoom_prepare_failed", "the deep zoom view could not be prepared")
			}
			return
		}
		status := http.StatusOK
		if info.State == "queued" || info.State == "processing" {
			status = http.StatusAccepted
			writer.Header().Set("Retry-After", "1")
		}
		setDeepZoomServiceID(&info, assetID)
		writeJSON(writer, status, info)
	})
	mux.HandleFunc("DELETE /api/v1/gallery/assets/{assetID}/deep-zoom/cache", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeError(writer, request, http.StatusBadRequest, "invalid_deep_zoom_cache_request", "the deep zoom cache action must be bodyless")
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		assetID := request.PathValue("assetID")
		if !galleryUUIDPattern.MatchString(assetID) {
			writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			return
		}
		result, err := dependencies.Gallery.ReclaimDeepZoomCache(request.Context(), session.User.ID, assetID)
		if err != nil {
			switch {
			case errors.Is(err, catalog.ErrNotFound):
				writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			case errors.Is(err, catalog.ErrDeepZoomReclaimBusy):
				writeError(writer, request, http.StatusConflict, "deep_zoom_cache_busy", "the deep zoom cache is already being reclaimed")
			default:
				dependencies.Logger.Error("reclaim gallery deep zoom cache", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusServiceUnavailable, "deep_zoom_cache_unavailable", "the deep zoom cache is unavailable")
			}
			return
		}
		status := http.StatusOK
		if result.State == "queued" || result.State == "deleting" {
			status = http.StatusAccepted
			writer.Header().Set("Retry-After", "1")
		}
		if result.State != "queued" && result.State != "deleting" && result.State != "unchanged" {
			dependencies.Logger.Error("invalid gallery deep zoom reclaim result", "request_id", requestID(request))
			writeError(writer, request, http.StatusServiceUnavailable, "deep_zoom_cache_unavailable", "the deep zoom cache is unavailable")
			return
		}
		writeJSON(writer, status, result)
	})
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/deep-zoom/info.json", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		assetID := request.PathValue("assetID")
		if !galleryUUIDPattern.MatchString(assetID) || request.URL.RawQuery != "" {
			writeError(writer, request, http.StatusNotFound, "deep_zoom_not_found", "the deep zoom view was not found")
			return
		}
		info, err := dependencies.Gallery.DeepZoomInfo(request.Context(), session.User.ID, assetID)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				writeError(writer, request, http.StatusNotFound, "deep_zoom_not_found", "the deep zoom view was not found")
				return
			}
			dependencies.Logger.Error("load gallery deep zoom info", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "deep_zoom_info_failed", "the deep zoom view could not be loaded")
			return
		}
		setDeepZoomServiceID(&info, assetID)
		writeJSON(writer, http.StatusOK, info)
	})
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/deep-zoom/{region}/{size}/0/default.jpg", func(writer http.ResponseWriter, request *http.Request) {
		deliverDeepZoomTile(writer, request, dependencies)
	})
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/original", func(writer http.ResponseWriter, request *http.Request) {
		deliverOriginal(writer, request, dependencies)
	})
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/download-options", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		assetID := request.PathValue("assetID")
		if !galleryUUIDPattern.MatchString(assetID) {
			writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			return
		}
		options, err := dependencies.Gallery.DownloadOptions(request.Context(), session.User.ID, assetID)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
				return
			}
			dependencies.Logger.Error("query gallery download options", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "gallery_download_options_failed", "the download options could not be loaded")
			return
		}
		writeJSON(writer, http.StatusOK, options)
	})
}

// setDeepZoomServiceID supplies the safe same-origin service base required by
// an IIIF Image API 3 descriptor. Storage topology, source paths, and public
// sharing are intentionally not involved.
func setDeepZoomServiceID(info *catalog.DeepZoomInfo, assetID string) {
	if info == nil || !galleryUUIDPattern.MatchString(assetID) {
		return
	}
	info.ID = "/api/v1/gallery/assets/" + assetID + "/deep-zoom"
}

// decodeEmptyGalleryJSONObject keeps a preparation request deliberately free
// of future scheduling knobs. It requires the same JSON content type and
// bounded exact-object decoding as other unsafe gallery mutations.
func decodeEmptyGalleryJSONObject(writer http.ResponseWriter, request *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxIdentityBodyBytes)
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one empty JSON object")
		return false
	}
	fields, valid := decodeExactJSONObject(raw)
	if !valid || len(fields) != 0 {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one empty JSON object")
		return false
	}
	return true
}

func deliverOriginal(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
		return
	}
	revisionID, valid := parseOriginalRevisionBinding(request)
	if !valid {
		writeError(writer, request, http.StatusNotFound, "gallery_object_not_found", "the gallery object was not found")
		return
	}
	if dependencies.Gallery == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
		return
	}
	requestedRange, err := parseSingleByteRange(request.Header.Get("Range"))
	if err != nil {
		writeError(writer, request, http.StatusRequestedRangeNotSatisfiable, "invalid_byte_range", "the requested byte range is invalid")
		return
	}
	delivery, err := openGalleryOriginal(request, dependencies, session, revisionID, requestedRange)
	if err != nil {
		switch {
		case errors.Is(err, catalog.ErrNotFound):
			writeError(writer, request, http.StatusNotFound, "gallery_object_not_found", "the gallery object was not found")
		case errors.Is(err, storage.ErrRangeNotSatisfiable):
			writeError(writer, request, http.StatusRequestedRangeNotSatisfiable, "invalid_byte_range", "the requested byte range is not satisfiable")
		default:
			dependencies.Logger.Error("open gallery object", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "gallery_delivery_failed", "the gallery object could not be opened")
		}
		return
	}
	defer delivery.Reader.Close() //nolint:errcheck
	headers := writer.Header()
	headers.Set("Accept-Ranges", "bytes")
	headers.Set("Cross-Origin-Resource-Policy", "same-origin")
	headers.Set("Content-Type", safeSourceOriginalMediaType(delivery.Filename, delivery.MediaType))
	headers.Set("Content-Length", strconv.FormatInt(delivery.Length, 10))
	headers.Set("ETag", `"sha256-`+delivery.SHA256+`"`)
	headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": delivery.Filename}))
	if requestedRange.Present {
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d",
			delivery.Offset, delivery.Offset+delivery.Length-1, delivery.Bytes))
	}
	if !requestedRange.Present && request.Header.Get("If-None-Match") == headers.Get("ETag") {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	status := http.StatusOK
	if requestedRange.Present {
		status = http.StatusPartialContent
	}
	writer.WriteHeader(status)
	if request.Method == http.MethodHead {
		return
	}
	written, err := sendBody(writer, delivery.Reader, delivery.Length)
	if err != nil {
		dependencies.Logger.Warn("original download ended early", "request_id", requestID(request),
			"expected_bytes", delivery.Length, "sent_bytes", written, "error", err)
	}
}

// deliverDeepZoomTile serves only one ready, fixed JPEG coordinate. Unlike
// original and ordinary preview delivery it intentionally does not accept
// byte ranges: the static IIIF Level 0 route has one immutable object per
// descriptor coordinate and cannot be used as an arbitrary transform proxy.
func deliverDeepZoomTile(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
		return
	}
	if dependencies.Gallery == nil {
		writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
		return
	}
	assetID := request.PathValue("assetID")
	if !galleryUUIDPattern.MatchString(assetID) || request.URL.RawQuery != "" || request.Header.Get("Range") != "" {
		writeError(writer, request, http.StatusNotFound, "deep_zoom_tile_not_found", "the deep zoom tile was not found")
		return
	}
	tileRequest, err := catalog.ParseDeepZoomIIIFRequest(request.PathValue("region"), request.PathValue("size"))
	if err != nil {
		writeError(writer, request, http.StatusNotFound, "deep_zoom_tile_not_found", "the deep zoom tile was not found")
		return
	}
	delivery, err := dependencies.Gallery.OpenDeepZoomTile(request.Context(), session.User.ID, assetID, tileRequest)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			writeError(writer, request, http.StatusNotFound, "deep_zoom_tile_not_found", "the deep zoom tile was not found")
			return
		}
		dependencies.Logger.Error("open gallery deep zoom tile", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "deep_zoom_tile_failed", "the deep zoom tile could not be opened")
		return
	}
	defer delivery.Reader.Close() //nolint:errcheck

	if delivery.MediaType != "image/jpeg" || delivery.Bytes < 1 || delivery.Length != delivery.Bytes || delivery.Offset != 0 ||
		!gallerySHA256Pattern.MatchString(delivery.SHA256) {
		dependencies.Logger.Error("reject invalid gallery deep zoom tile", "request_id", requestID(request))
		writeError(writer, request, http.StatusInternalServerError, "deep_zoom_tile_failed", "the deep zoom tile could not be opened")
		return
	}
	writer.Header().Set("Cache-Control", revalidatedCacheControl)
	writer.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	writer.Header().Set("Content-Type", "image/jpeg")
	writer.Header().Set("Content-Length", strconv.FormatInt(delivery.Length, 10))
	writer.Header().Set("ETag", `"sha256-`+delivery.SHA256+`"`)
	if request.Header.Get("If-None-Match") == writer.Header().Get("ETag") {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.WriteHeader(http.StatusOK)
	_, _ = sendBody(writer, delivery.Reader, delivery.Length)
}

// parseOriginalRevisionBinding accepts at most one exact, lower-case UUID
// query parameter. It deliberately treats malformed, repeated, and unknown
// parameters like an absent gallery object so the route reveals no asset fact.
func parseOriginalRevisionBinding(request *http.Request) (string, bool) {
	if request.URL.RawQuery == "" {
		return "", true
	}
	values, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil || len(values) > 1 {
		return "", false
	}
	revisionIDs, exists := values["revision_id"]
	if !exists || len(revisionIDs) != 1 || !galleryUUIDPattern.MatchString(revisionIDs[0]) {
		return "", false
	}
	return revisionIDs[0], true
}

func parseSingleByteRange(value string) (catalog.ByteRange, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return catalog.ByteRange{}, nil
	}
	if !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return catalog.ByteRange{}, fmt.Errorf("invalid byte range")
	}
	parts := strings.SplitN(strings.TrimPrefix(value, "bytes="), "-", 2)
	if len(parts) != 2 {
		return catalog.ByteRange{}, fmt.Errorf("invalid byte range")
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || suffix < 1 {
			return catalog.ByteRange{}, fmt.Errorf("invalid byte range")
		}
		return catalog.ByteRange{Present: true, Start: suffix, End: -1, Suffix: true}, nil
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return catalog.ByteRange{}, fmt.Errorf("invalid byte range")
	}
	end := int64(-1)
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return catalog.ByteRange{}, fmt.Errorf("invalid byte range")
		}
	}
	return catalog.ByteRange{Present: true, Start: start, End: end}, nil
}
