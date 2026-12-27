package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	galleryUUIDPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	gallerySHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const (
	derivativeNegotiationHeader  = "X-Carlina-Derivative-Negotiation"
	captureFactsProjectionHeader = "X-Carlina-Capture-Facts"
)

func registerGalleryRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/timeline", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		options, err := parseTimelineOptions(request)
		if err != nil {
			dependencies.Logger.Warn("reject gallery timeline query", "request_id", requestID(request),
				"reason", timelineQueryRejectionReason(err))
			writeError(writer, request, http.StatusBadRequest, "invalid_gallery_query", "the timeline query is invalid")
			return
		}
		page, err := dependencies.Gallery.Timeline(request.Context(), session.User.ID, options)
		if err != nil {
			if errors.Is(err, catalog.ErrAccessDenied) {
				writeError(writer, request, http.StatusForbidden, "gallery_access_forbidden", "the selected gallery scope is not permitted")
				return
			}
			if errors.Is(err, catalog.ErrInvalidTimelineQuery) {
				dependencies.Logger.Warn("reject normalized gallery timeline query", "request_id", requestID(request),
					"reason", timelineQueryRejectionReason(err))
				writeError(writer, request, http.StatusBadRequest, "invalid_gallery_query", "the timeline query is invalid")
				return
			}
			dependencies.Logger.Error("query gallery timeline", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "gallery_query_failed", "the gallery timeline could not be loaded")
			return
		}
		if request.Header.Get(derivativeNegotiationHeader) != "3" {
			page = withoutTimelineDerivativeNegotiation(page)
		}
		if !options.CaptureFactProjection {
			page = withoutTimelineCaptureFacts(page)
		} else if !options.CaptureFactProjectionV2 {
			page = withoutTimelineCaptureTimezoneV2(page)
		} else if !options.CaptureFactProjectionV3 {
			page = withoutTimelineCaptureCorrectionV3(page)
		}
		writeJSON(writer, http.StatusOK, page)
	})
	mux.HandleFunc("GET /api/v1/gallery/folders", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		options, err := parseFolderOptions(request)
		if err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_gallery_query", "the folder query is invalid")
			return
		}
		page, err := dependencies.Gallery.Folders(request.Context(), session.User.ID, options)
		if err != nil {
			switch {
			case errors.Is(err, catalog.ErrAccessDenied):
				writeError(writer, request, http.StatusForbidden, "gallery_access_forbidden", "the selected gallery scope is not permitted")
			case errors.Is(err, catalog.ErrInvalidFolderQuery):
				writeError(writer, request, http.StatusBadRequest, "invalid_gallery_query", "the folder query is invalid")
			default:
				dependencies.Logger.Error("query gallery folders", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusInternalServerError, "gallery_query_failed", "the gallery folders could not be loaded")
			}
			return
		}
		if request.Header.Get(derivativeNegotiationHeader) != "3" {
			page = withoutFolderDerivativeNegotiation(page)
		}
		if !options.CaptureFactProjection {
			page = withoutFolderCaptureFacts(page)
		} else if !options.CaptureFactProjectionV2 {
			page = withoutFolderCaptureTimezoneV2(page)
		} else if !options.CaptureFactProjectionV3 {
			page = withoutFolderCaptureCorrectionV3(page)
		}
		writeJSON(writer, http.StatusOK, page)
	})

	mux.HandleFunc("GET /api/v1/gallery/derivatives/{derivativeID}", func(writer http.ResponseWriter, request *http.Request) {
		deliverGalleryObject(writer, request, dependencies, false)
	})
	mux.HandleFunc("POST /api/v1/gallery/assets/{assetID}/derivatives", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.Gallery == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "gallery_unavailable", "the gallery catalog is unavailable")
			return
		}
		body, ok := decodeGalleryDerivativeRequest(writer, request)
		if !ok {
			return
		}
		if request.Header.Get(derivativeNegotiationHeader) == "3" {
			body.ClientNegotiationVersion = 3
		}
		result, err := dependencies.Gallery.RequestDerivatives(
			request.Context(), session.User.ID, request.PathValue("assetID"), body,
		)
		if err != nil {
			switch {
			case errors.Is(err, catalog.ErrNotFound):
				writeError(writer, request, http.StatusNotFound, "gallery_asset_not_found", "the gallery asset was not found")
			case errors.Is(err, catalog.ErrUnsupportedDerivativeVariant):
				writeError(writer, request, http.StatusBadRequest, "unsupported_derivative_variant", "the requested size or format is not enabled")
			default:
				dependencies.Logger.Error("request gallery derivatives", "request_id", requestID(request), "error", err)
				writeError(writer, request, http.StatusInternalServerError, "derivative_request_failed", "the requested preview could not be prepared")
			}
			return
		}
		status := http.StatusOK
		for _, item := range result.Items {
			if item.State == "queued" || item.State == "processing" {
				status = http.StatusAccepted
				writer.Header().Set("Retry-After", "1")
				break
			}
		}
		writeJSON(writer, status, result)
	})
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
		deliverGalleryObject(writer, request, dependencies, true)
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

// decodeGalleryDerivativeRequest is deliberately exact around intent. An
// omitted intent keeps the visible default, but a present intent must be one
// JSON string and cannot be duplicated or silently collapsed by a generic
// struct decoder. The remaining request fields retain their established JSON
// shape and catalog-level semantic validation.
func decodeGalleryDerivativeRequest(writer http.ResponseWriter, request *http.Request) (catalog.DerivativeRequest, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return catalog.DerivativeRequest{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxIdentityBodyBytes)
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return catalog.DerivativeRequest{}, false
	}
	fields, valid := decodeExactJSONObject(raw)
	if !valid {
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return catalog.DerivativeRequest{}, false
	}
	for name := range fields {
		switch name {
		case "recipe", "formats", "intent":
		default:
			writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
			return catalog.DerivativeRequest{}, false
		}
	}
	var body catalog.DerivativeRequest
	if value, exists := fields["recipe"]; exists {
		if err := json.Unmarshal(value, &body.Recipe); err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
			return catalog.DerivativeRequest{}, false
		}
	}
	if value, exists := fields["formats"]; exists {
		if err := json.Unmarshal(value, &body.Formats); err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
			return catalog.DerivativeRequest{}, false
		}
	}
	if value, exists := fields["intent"]; exists {
		intent, valid := decodeExactJSONString(value)
		if !valid {
			writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
			return catalog.DerivativeRequest{}, false
		}
		body.Intent = &intent
	}
	return body, true
}

// Negotiation is response-versioned by an opt-in request header so a cached
// older SPA keeps receiving the exact v1 item shape after a server rollout.
// A newer SPA can also talk to an older server: the unknown request header is
// ignored there and the client deliberately treats an absent projection as v1.
func withoutTimelineDerivativeNegotiation(page catalog.TimelinePage) catalog.TimelinePage {
	items := make([]catalog.TimelineItem, len(page.Items))
	copy(items, page.Items)
	page.Items = items
	for index := range page.Items {
		page.Items[index].DerivativeNegotiation = nil
	}
	return page
}

func withoutFolderDerivativeNegotiation(page catalog.FolderPage) catalog.FolderPage {
	entries := make([]catalog.FolderEntry, len(page.Entries))
	copy(entries, page.Entries)
	page.Entries = entries
	for index := range page.Entries {
		if page.Entries[index].Item != nil {
			item := *page.Entries[index].Item
			item.DerivativeNegotiation = nil
			page.Entries[index].Item = &item
		}
	}
	return page
}

// Capture facts are separately response-versioned because the existing SPA
// uses strict item decoders. A caller must ask for exactly v1; older servers
// can safely ignore the header and newer servers keep legacy item shapes by
// default.
func withoutTimelineCaptureFacts(page catalog.TimelinePage) catalog.TimelinePage {
	items := make([]catalog.TimelineItem, len(page.Items))
	copy(items, page.Items)
	page.Items = items
	for index := range page.Items {
		page.Items[index].CapturedLocal = ""
		page.Items[index].CaptureProvenance = ""
		page.Items[index].CaptureTimezone = ""
		page.Items[index].CapturePrecision = ""
		page.Items[index].CaptureOffsetMinutes = nil
	}
	return page
}

func withoutFolderCaptureFacts(page catalog.FolderPage) catalog.FolderPage {
	entries := make([]catalog.FolderEntry, len(page.Entries))
	copy(entries, page.Entries)
	page.Entries = entries
	for index := range page.Entries {
		if page.Entries[index].Item == nil {
			continue
		}
		item := *page.Entries[index].Item
		item.CapturedLocal = ""
		item.CaptureProvenance = ""
		item.CaptureTimezone = ""
		item.CapturePrecision = ""
		item.CaptureOffsetMinutes = nil
		page.Entries[index].Item = &item
	}
	return page
}

// v1 must never gain policy-derived fields or provenance values. A resolved
// policy result still supplies captured_at/date_basis, but its new fact shape
// is removed so the existing strict browser decoder stays valid.
func withoutTimelineCaptureTimezoneV2(page catalog.TimelinePage) catalog.TimelinePage {
	items := make([]catalog.TimelineItem, len(page.Items))
	copy(items, page.Items)
	page.Items = items
	for index := range page.Items {
		item := &page.Items[index]
		item.CaptureTimezone = ""
		item.CapturePrecision = ""
		item.CaptureOffsetMinutes = nil
		if !captureProvenanceV1(item.CaptureProvenance) {
			item.CapturedLocal, item.CaptureProvenance = "", ""
		}
	}
	return page
}

func withoutFolderCaptureTimezoneV2(page catalog.FolderPage) catalog.FolderPage {
	entries := make([]catalog.FolderEntry, len(page.Entries))
	copy(entries, page.Entries)
	page.Entries = entries
	for index := range page.Entries {
		if page.Entries[index].Item == nil {
			continue
		}
		item := *page.Entries[index].Item
		item.CaptureTimezone = ""
		item.CapturePrecision = ""
		item.CaptureOffsetMinutes = nil
		if !captureProvenanceV1(item.CaptureProvenance) {
			item.CapturedLocal, item.CaptureProvenance = "", ""
		}
		page.Entries[index].Item = &item
	}
	return page
}

func captureProvenanceV1(value string) bool {
	switch value {
	case "", "exif_offset", "exif_local_unresolved", "legacy_resolved":
		return true
	default:
		return false
	}
}

// v2 is also frozen. A correction changes the established captured_at and
// date_basis values because it is now the effective authority, but its new
// provenance vocabulary and explicit offset require exact v3 negotiation.
func withoutTimelineCaptureCorrectionV3(page catalog.TimelinePage) catalog.TimelinePage {
	items := make([]catalog.TimelineItem, len(page.Items))
	copy(items, page.Items)
	page.Items = items
	for index := range page.Items {
		item := &page.Items[index]
		item.CaptureOffsetMinutes = nil
		if item.CaptureProvenance == "user_correction" {
			item.CapturedLocal, item.CaptureProvenance = "", ""
			item.CaptureTimezone, item.CapturePrecision = "", ""
		}
	}
	return page
}

func withoutFolderCaptureCorrectionV3(page catalog.FolderPage) catalog.FolderPage {
	entries := make([]catalog.FolderEntry, len(page.Entries))
	copy(entries, page.Entries)
	page.Entries = entries
	for index := range page.Entries {
		if page.Entries[index].Item == nil {
			continue
		}
		item := *page.Entries[index].Item
		item.CaptureOffsetMinutes = nil
		if item.CaptureProvenance == "user_correction" {
			item.CapturedLocal, item.CaptureProvenance = "", ""
			item.CaptureTimezone, item.CapturePrecision = "", ""
		}
		page.Entries[index].Item = &item
	}
	return page
}

// timelineQueryRejectionReason preserves a small operational fact without
// logging query values, folder names, opaque cursors, or other browser input.
func timelineQueryRejectionReason(err error) string {
	if err == nil {
		return "invalid"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "unknown"):
		return "unknown_parameter"
	case strings.Contains(message, "repeated"):
		return "repeated_parameter"
	case strings.Contains(message, "library"):
		return "library_selection"
	case strings.Contains(message, "limit"):
		return "limit"
	case strings.Contains(message, "date basis"):
		return "date_basis"
	case strings.Contains(message, "direction"):
		return "direction"
	case strings.Contains(message, "sort"):
		return "sort"
	case strings.Contains(message, "filename") || strings.Contains(message, "catalog filter") || strings.Contains(message, "catalog expression") || strings.Contains(message, "tag filter") || strings.Contains(message, "album filter"):
		return "catalog_filter"
	case strings.Contains(message, "date range") || strings.Contains(message, " after") || strings.Contains(message, " before"):
		return "date_range"
	case strings.Contains(message, "source"):
		return "source_scope"
	case strings.Contains(message, "folder"):
		return "folder_scope"
	case strings.Contains(message, "location"):
		return "location"
	case strings.Contains(message, "cursor"):
		return "cursor"
	default:
		return "invalid"
	}
}

func parseTimelineOptions(request *http.Request) (catalog.TimelineOptions, error) {
	values := request.URL.Query()
	for key := range values {
		switch key {
		case "library_id", "date_basis", "direction", "sort", "after", "before", "capture_after", "capture_before", "q", "text", "tag", "tag_branch", "analysis_tag", "analysis_tag_branch", "favorite", "rating_min", "library_favorite", "library_rating_min", "album", "source_kind", "source_id", "folder", "location", "limit", "cursor", "expr":
		default:
			return catalog.TimelineOptions{}, fmt.Errorf("unknown timeline query parameter")
		}
	}
	captureFactHeader := request.Header.Get(captureFactsProjectionHeader)
	options := catalog.TimelineOptions{
		CaptureFactProjection:   captureFactHeader == "1" || captureFactHeader == "2" || captureFactHeader == "3",
		CaptureFactProjectionV2: captureFactHeader == "2" || captureFactHeader == "3",
		CaptureFactProjectionV3: captureFactHeader == "3",
	}
	if value, present, err := timelineQueryValue(values, "limit"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		limit, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || limit < 1 || limit > 200 {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline limit is invalid")
		}
		options.Limit = limit
	}
	dateBasisPresent := false
	if value, present, err := timelineQueryValue(values, "date_basis"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		dateBasisPresent = true
		options.DateBasis = strings.ToLower(strings.TrimSpace(value))
		if options.DateBasis != "capture" && options.DateBasis != "import" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline date basis is invalid")
		}
	}
	directionPresent := false
	if value, present, err := timelineQueryValue(values, "direction"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		directionPresent = true
		options.Direction = strings.ToLower(strings.TrimSpace(value))
		if options.Direction != "newest" && options.Direction != "oldest" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline direction is invalid")
		}
	}
	if value, present, err := timelineQueryValue(values, "sort"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		if dateBasisPresent || directionPresent {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline sort cannot be combined with legacy ordering")
		}
		options.Sort = strings.ToLower(strings.TrimSpace(value))
		if options.Sort != "capture_newest" && options.Sort != "capture_oldest" && options.Sort != "import_newest" && options.Sort != "import_oldest" && options.Sort != "filename_ascending" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline sort is invalid")
		}
	}
	for _, parameter := range []struct {
		name   string
		target **time.Time
	}{{"after", &options.After}, {"before", &options.Before}} {
		value, present, err := timelineQueryValue(values, parameter.name)
		if err != nil {
			return catalog.TimelineOptions{}, err
		}
		if !present {
			continue
		}
		instant, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
		if err != nil {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline %s is invalid", parameter.name)
		}
		instant = instant.UTC()
		*parameter.target = &instant
	}
	if options.After != nil && options.Before != nil && !options.After.Before(*options.Before) {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline date range is invalid")
	}
	for _, parameter := range []struct {
		name   string
		target **time.Time
	}{{"capture_after", &options.Filter.CaptureAfter}, {"capture_before", &options.Filter.CaptureBefore}} {
		value, present, err := timelineQueryValue(values, parameter.name)
		if err != nil {
			return catalog.TimelineOptions{}, err
		}
		if !present {
			continue
		}
		instant, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
		if err != nil {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline capture range is invalid")
		}
		instant = instant.UTC()
		*parameter.target = &instant
	}
	if options.Filter.CaptureAfter != nil && options.Filter.CaptureBefore != nil && !options.Filter.CaptureAfter.Before(*options.Filter.CaptureBefore) {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline capture range is invalid")
	}
	if expression, present, err := parseCatalogExpressionQuery(values, timelineQueryValue); err != nil {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline catalog expression is invalid")
	} else if present {
		if hasCatalogExpressionScalarFilters(values) {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline catalog expression cannot be combined with scalar filters")
		}
		options.Expression = &expression
	}
	if value, present, err := timelineQueryValue(values, "q"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		terms, err := catalog.ParseCatalogFilenameQuery(value)
		if err != nil {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline filename query is invalid")
		}
		options.Filter.FilenameTerms = terms
	}
	if value, present, err := timelineQueryValue(values, "text"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		terms, err := catalog.ParseCatalogTextQuery(value)
		if err != nil {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline text query is invalid")
		}
		options.Filter.TextTerms = terms
	}
	tagFilter, err := parseGalleryTagFilter(values, timelineQueryValue)
	if err != nil {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline tag filter is invalid")
	}
	options.Filter.ExactTagNodeIDs = tagFilter.ExactTagNodeIDs
	options.Filter.TagBranchNodeIDs = tagFilter.TagBranchNodeIDs
	options.Filter.AnalysisTagNodeIDs = tagFilter.AnalysisTagNodeIDs
	options.Filter.AnalysisTagBranchNodeIDs = tagFilter.AnalysisTagBranchNodeIDs
	if albumID, err := parseGalleryAlbumID(values, timelineQueryValue); err != nil {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline album filter is invalid")
	} else {
		options.Filter.AlbumID = albumID
	}
	if value, present, err := timelineQueryValue(values, "favorite"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		if value != "1" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline favorite filter is invalid")
		}
		options.Filter.Favorite = true
	}
	if value, present, err := timelineQueryValue(values, "rating_min"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		ratingMin, valid := parseGalleryRatingMinimum(value)
		if !valid {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline rating filter is invalid")
		}
		options.Filter.RatingMin = ratingMin
	}
	if value, present, err := timelineQueryValue(values, "library_favorite"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		if value != "1" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline library favorite filter is invalid")
		}
		options.Filter.LibraryFavorite = true
	}
	if value, present, err := timelineQueryValue(values, "library_rating_min"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		ratingMin, valid := parseGalleryRatingMinimum(value)
		if !valid {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline library rating filter is invalid")
		}
		options.Filter.LibraryRatingMin = ratingMin
	}
	if value, present, err := timelineQueryValue(values, "source_kind"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		options.SourceKind = strings.ToLower(strings.TrimSpace(value))
		if options.SourceKind != "managed" && options.SourceKind != "nextcloud_dav" && options.SourceKind != "local_readonly" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline source kind is invalid")
		}
	}
	if value, present, err := timelineQueryValue(values, "source_id"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		options.SourceID = strings.ToLower(strings.TrimSpace(value))
		if !galleryUUIDPattern.MatchString(options.SourceID) {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline source identity is invalid")
		}
	}
	if value, present, err := timelineQueryValue(values, "folder"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		if value == "" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline folder is invalid")
		}
		options.Folder = value
	}
	if options.Folder != "" && options.SourceID == "" {
		return catalog.TimelineOptions{}, fmt.Errorf("timeline folder requires a source")
	}
	if options.SourceKind == "managed" && (options.SourceID != "" || options.Folder != "") {
		return catalog.TimelineOptions{}, fmt.Errorf("managed timeline source query is invalid")
	}
	if value, present, err := timelineQueryValue(values, "location"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		options.Location = strings.ToLower(strings.TrimSpace(value))
		if options.Location != "present" && options.Location != "absent" {
			return catalog.TimelineOptions{}, fmt.Errorf("timeline location is invalid")
		}
	}
	if value, present, err := timelineQueryValue(values, "cursor"); err != nil {
		return catalog.TimelineOptions{}, err
	} else if present {
		options.Cursor = strings.TrimSpace(value)
	}
	for _, value := range values["library_id"] {
		for _, libraryID := range strings.Split(value, ",") {
			libraryID = strings.ToLower(strings.TrimSpace(libraryID))
			if !galleryUUIDPattern.MatchString(libraryID) {
				return catalog.TimelineOptions{}, fmt.Errorf("timeline library identity is invalid")
			}
			options.LibraryIDs = append(options.LibraryIDs, libraryID)
		}
	}
	return catalog.NormalizeTimelineOptions(options)
}

func timelineQueryValue(values map[string][]string, key string) (string, bool, error) {
	valuesForKey, present := values[key]
	if !present {
		return "", false, nil
	}
	if len(valuesForKey) != 1 {
		return "", false, fmt.Errorf("timeline query parameter is repeated")
	}
	return valuesForKey[0], true, nil
}

func parseFolderOptions(request *http.Request) (catalog.FolderOptions, error) {
	values := request.URL.Query()
	for key := range values {
		switch key {
		case "library_id", "source_id", "path", "limit", "cursor", "q", "text", "tag", "tag_branch", "analysis_tag", "analysis_tag_branch", "favorite", "rating_min", "library_favorite", "library_rating_min", "album", "capture_after", "capture_before", "expr":
		default:
			return catalog.FolderOptions{}, fmt.Errorf("unknown folder query parameter")
		}
	}
	captureFactHeader := request.Header.Get(captureFactsProjectionHeader)
	options := catalog.FolderOptions{
		Path:                    "/",
		CaptureFactProjection:   captureFactHeader == "1" || captureFactHeader == "2" || captureFactHeader == "3",
		CaptureFactProjectionV2: captureFactHeader == "2" || captureFactHeader == "3",
		CaptureFactProjectionV3: captureFactHeader == "3",
	}
	if value, present, err := folderQueryValue(values, "source_id"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		sourceID := strings.ToLower(strings.TrimSpace(value))
		if !galleryUUIDPattern.MatchString(sourceID) {
			return catalog.FolderOptions{}, fmt.Errorf("source ID is required when supplied")
		}
		options.SourceID = sourceID
	}
	pathSupplied := false
	if value, present, err := folderQueryValue(values, "path"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		pathSupplied = true
		if value == "" {
			return catalog.FolderOptions{}, fmt.Errorf("path is required when supplied")
		}
		options.Path = value
	}
	if pathSupplied && strings.TrimSpace(options.SourceID) == "" && options.Path != "/" {
		return catalog.FolderOptions{}, fmt.Errorf("path requires a source")
	}
	if value, present, err := folderQueryValue(values, "cursor"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		options.Cursor = value
	}
	if value, present, err := folderQueryValue(values, "limit"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		limit, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || limit < 1 || limit > 200 {
			return catalog.FolderOptions{}, fmt.Errorf("limit must be an integer between 1 and 200")
		}
		options.Limit = limit
	}
	if value, present, err := folderQueryValue(values, "q"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		terms, err := catalog.ParseCatalogFilenameQuery(value)
		if err != nil {
			return catalog.FolderOptions{}, fmt.Errorf("folder filename query is invalid")
		}
		options.Filter.FilenameTerms = terms
	}
	if value, present, err := folderQueryValue(values, "text"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		terms, err := catalog.ParseCatalogTextQuery(value)
		if err != nil {
			return catalog.FolderOptions{}, fmt.Errorf("folder text query is invalid")
		}
		options.Filter.TextTerms = terms
	}
	tagFilter, err := parseGalleryTagFilter(values, folderQueryValue)
	if err != nil {
		return catalog.FolderOptions{}, fmt.Errorf("folder tag filter is invalid")
	}
	options.Filter.ExactTagNodeIDs = tagFilter.ExactTagNodeIDs
	options.Filter.TagBranchNodeIDs = tagFilter.TagBranchNodeIDs
	options.Filter.AnalysisTagNodeIDs = tagFilter.AnalysisTagNodeIDs
	options.Filter.AnalysisTagBranchNodeIDs = tagFilter.AnalysisTagBranchNodeIDs
	if albumID, err := parseGalleryAlbumID(values, folderQueryValue); err != nil {
		return catalog.FolderOptions{}, fmt.Errorf("folder album filter is invalid")
	} else {
		options.Filter.AlbumID = albumID
	}
	if value, present, err := folderQueryValue(values, "favorite"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		if value != "1" {
			return catalog.FolderOptions{}, fmt.Errorf("folder favorite filter is invalid")
		}
		options.Filter.Favorite = true
	}
	if value, present, err := folderQueryValue(values, "rating_min"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		ratingMin, valid := parseGalleryRatingMinimum(value)
		if !valid {
			return catalog.FolderOptions{}, fmt.Errorf("folder rating filter is invalid")
		}
		options.Filter.RatingMin = ratingMin
	}
	if value, present, err := folderQueryValue(values, "library_favorite"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		if value != "1" {
			return catalog.FolderOptions{}, fmt.Errorf("folder library favorite filter is invalid")
		}
		options.Filter.LibraryFavorite = true
	}
	if value, present, err := folderQueryValue(values, "library_rating_min"); err != nil {
		return catalog.FolderOptions{}, err
	} else if present {
		ratingMin, valid := parseGalleryRatingMinimum(value)
		if !valid {
			return catalog.FolderOptions{}, fmt.Errorf("folder library rating filter is invalid")
		}
		options.Filter.LibraryRatingMin = ratingMin
	}
	for _, parameter := range []struct {
		name   string
		target **time.Time
	}{{"capture_after", &options.Filter.CaptureAfter}, {"capture_before", &options.Filter.CaptureBefore}} {
		value, present, err := folderQueryValue(values, parameter.name)
		if err != nil {
			return catalog.FolderOptions{}, err
		}
		if !present {
			continue
		}
		instant, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
		if err != nil {
			return catalog.FolderOptions{}, fmt.Errorf("folder capture range is invalid")
		}
		instant = instant.UTC()
		*parameter.target = &instant
	}
	if options.Filter.CaptureAfter != nil && options.Filter.CaptureBefore != nil && !options.Filter.CaptureAfter.Before(*options.Filter.CaptureBefore) {
		return catalog.FolderOptions{}, fmt.Errorf("folder capture range is invalid")
	}
	if expression, present, err := parseCatalogExpressionQuery(values, folderQueryValue); err != nil {
		return catalog.FolderOptions{}, fmt.Errorf("folder catalog expression is invalid")
	} else if present {
		if hasCatalogExpressionScalarFilters(values) {
			return catalog.FolderOptions{}, fmt.Errorf("folder catalog expression cannot be combined with scalar filters")
		}
		options.Expression = &expression
	}
	for _, value := range values["library_id"] {
		for _, libraryID := range strings.Split(value, ",") {
			if strings.TrimSpace(libraryID) != "" {
				options.LibraryIDs = append(options.LibraryIDs, strings.TrimSpace(libraryID))
			}
		}
	}
	return options, nil
}

func parseGalleryRatingMinimum(value string) (int, bool) {
	switch value {
	case "1":
		return 1, true
	case "2":
		return 2, true
	case "3":
		return 3, true
	case "4":
		return 4, true
	case "5":
		return 5, true
	default:
		return 0, false
	}
}

func folderQueryValue(values map[string][]string, key string) (string, bool, error) {
	valuesForKey, present := values[key]
	if !present {
		return "", false, nil
	}
	if len(valuesForKey) != 1 {
		return "", false, fmt.Errorf("folder query parameter is repeated")
	}
	return valuesForKey[0], true, nil
}

func parseCatalogExpressionQuery(
	values map[string][]string,
	queryValue func(map[string][]string, string) (string, bool, error),
) (catalog.CatalogExpression, bool, error) {
	value, present, err := queryValue(values, "expr")
	if err != nil || !present {
		return catalog.CatalogExpression{}, present, err
	}
	expression, err := catalog.DecodeCatalogExpression(strings.TrimSpace(value))
	if err != nil {
		return catalog.CatalogExpression{}, true, err
	}
	return expression, true, nil
}

func hasCatalogExpressionScalarFilters(values map[string][]string) bool {
	for _, key := range []string{"q", "text", "capture_after", "capture_before", "tag", "tag_branch", "analysis_tag", "analysis_tag_branch", "album", "favorite", "rating_min", "library_favorite", "library_rating_min"} {
		if _, present := values[key]; present {
			return true
		}
	}
	return false
}

// parseGalleryAlbumID validates the one public album predicate without
// resolving it. An unknown but well-formed ID remains an ordinary no-match
// predicate in the catalog, so this parser cannot become an authorization or
// album-name oracle.
func parseGalleryAlbumID(
	values map[string][]string,
	queryValue func(map[string][]string, string) (string, bool, error),
) (string, error) {
	value, present, err := queryValue(values, "album")
	if err != nil {
		return "", err
	}
	if !present {
		return "", nil
	}
	trimmed := strings.TrimSpace(value)
	if value != trimmed {
		return "", fmt.Errorf("album identity is invalid")
	}
	value = strings.ToLower(value)
	if !galleryUUIDPattern.MatchString(value) {
		return "", fmt.Errorf("album identity is invalid")
	}
	return value, nil
}

const maximumGalleryTagFilterIDs = 8

// parseGalleryTagFilter parses the compact public tag predicate grammar shared
// by Timeline and Folders. It deliberately does not resolve IDs against the
// library: unknown but syntactically valid nodes are an ordinary no-match
// predicate, not a metadata or authorization oracle.
func parseGalleryTagFilter(
	values map[string][]string,
	queryValue func(map[string][]string, string) (string, bool, error),
) (catalog.CatalogFilter, error) {
	filter := catalog.CatalogFilter{}
	seen := make(map[string]struct{}, maximumGalleryTagFilterIDs)
	for _, parameter := range []struct {
		name   string
		target *[]string
	}{
		{name: "tag", target: &filter.ExactTagNodeIDs},
		{name: "tag_branch", target: &filter.TagBranchNodeIDs},
		{name: "analysis_tag", target: &filter.AnalysisTagNodeIDs},
		{name: "analysis_tag_branch", target: &filter.AnalysisTagBranchNodeIDs},
	} {
		value, present, err := queryValue(values, parameter.name)
		if err != nil {
			return catalog.CatalogFilter{}, err
		}
		if !present || value == "" {
			if present {
				return catalog.CatalogFilter{}, fmt.Errorf("tag filter value is empty")
			}
			continue
		}
		for _, rawID := range strings.Split(value, ",") {
			nodeID := strings.ToLower(strings.TrimSpace(rawID))
			if nodeID == "" || !galleryUUIDPattern.MatchString(nodeID) {
				return catalog.CatalogFilter{}, fmt.Errorf("tag filter node ID is invalid")
			}
			laneID := nodeID
			if strings.HasPrefix(parameter.name, "analysis_") {
				laneID = "analysis:" + nodeID
			}
			if _, duplicate := seen[laneID]; !duplicate {
				seen[laneID] = struct{}{}
				if len(seen) > maximumGalleryTagFilterIDs {
					return catalog.CatalogFilter{}, fmt.Errorf("tag filter is too large")
				}
			}
			*parameter.target = append(*parameter.target, nodeID)
		}
	}
	canonical, err := catalog.NormalizeCatalogFilter(filter)
	if err != nil {
		return catalog.CatalogFilter{}, fmt.Errorf("tag filter is invalid")
	}
	return canonical, nil
}

func deliverGalleryObject(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, original bool) {
	telemetryStarted := time.Now()
	telemetryEnabled := !original && request.Method == http.MethodGet && dependencies.DeliveryTelemetry != nil
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
		return
	}
	originalRevisionID := ""
	if original {
		var valid bool
		originalRevisionID, valid = parseOriginalRevisionBinding(request)
		if !valid {
			writeError(writer, request, http.StatusNotFound, "gallery_object_not_found", "the gallery object was not found")
			return
		}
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
	var delivery catalog.Delivery
	var derivativeAuthorization catalog.DerivativeAuthorization
	if original {
		delivery, err = openGalleryOriginal(request, dependencies, session, originalRevisionID, requestedRange)
	} else {
		derivativeAuthorization, err = dependencies.Gallery.AuthorizeDerivative(request.Context(), session.User.ID,
			request.PathValue("derivativeID"), requestedRange)
	}
	if err != nil {
		if telemetryEnabled {
			if telemetry, ok := catalog.DeliveryTelemetryFromError(err); ok {
				observeDerivativeDeliveryFailure(dependencies.DeliveryTelemetry, telemetry, requestedRange.Present, deliverytelemetry.OutcomeOpenFailure)
			}
		}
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
	setHeaders := func() {
		writer.Header().Set("Accept-Ranges", "bytes")
		writer.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if !original {
			writer.Header().Set("Cache-Control", revalidatedCacheControl)
		}
		mediaType := delivery.MediaType
		sha256 := delivery.SHA256
		bytes := delivery.Bytes
		offset := delivery.Offset
		length := delivery.Length
		if !original {
			mediaType = derivativeAuthorization.MediaType
			sha256 = derivativeAuthorization.SHA256
			bytes = derivativeAuthorization.Bytes
			offset = derivativeAuthorization.Offset
			length = derivativeAuthorization.Length
		}
		if original {
			mediaType = safeSourceOriginalMediaType(delivery.Filename, mediaType)
		}
		writer.Header().Set("Content-Type", mediaType)
		writer.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		writer.Header().Set("ETag", `"sha256-`+sha256+`"`)
		if original {
			writer.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": delivery.Filename}))
		}
		if requestedRange.Present {
			writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d",
				offset, offset+length-1, bytes))
		}
	}

	if original {
		defer delivery.Reader.Close() //nolint:errcheck
		setHeaders()
	}
	etag := writer.Header().Get("ETag")
	if !original {
		etag = `"sha256-` + derivativeAuthorization.SHA256 + `"`
	}
	if !requestedRange.Present && request.Header.Get("If-None-Match") == etag {
		if !original {
			setHeaders()
		}
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	status := http.StatusOK
	if requestedRange.Present {
		status = http.StatusPartialContent
	}
	if request.Method == http.MethodHead {
		if !original {
			setHeaders()
		}
		writer.WriteHeader(status)
		return
	}
	if !original {
		delivery, err = dependencies.Gallery.OpenDerivative(request.Context(), derivativeAuthorization)
		if err != nil {
			if telemetryEnabled {
				if telemetry, ok := catalog.DeliveryTelemetryFromError(err); ok {
					observeDerivativeDeliveryFailure(dependencies.DeliveryTelemetry, telemetry, requestedRange.Present, deliverytelemetry.OutcomeOpenFailure)
				}
			}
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
		setHeaders()
	}
	writer.WriteHeader(status)
	if !telemetryEnabled {
		countingWriter := &derivativeDeliveryTelemetryWriter{ResponseWriter: writer}
		written, copyErr := sendBody(countingWriter, delivery.DerivativeReader(), delivery.Length)
		delivery.FinalizeDerivativeCache(copyErr == nil && request.Context().Err() == nil && written == delivery.Length && countingWriter.accepted == delivery.Length, countingWriter.accepted)
		if copyErr != nil && original {
			dependencies.Logger.Warn("original download ended early", "request_id", requestID(request),
				"expected_bytes", delivery.Length, "sent_bytes", written, "error", copyErr)
		}
		return
	}
	timedReader := &derivativeDeliveryTelemetryReader{reader: delivery.DerivativeReader()}
	countingWriter := &derivativeDeliveryTelemetryWriter{ResponseWriter: writer}
	streamStarted := time.Now()
	written, copyErr := sendBody(countingWriter, timedReader, delivery.Length)
	streamDuration := time.Since(streamStarted)
	delivery.FinalizeDerivativeCache(copyErr == nil && request.Context().Err() == nil && written == delivery.Length && countingWriter.accepted == delivery.Length, countingWriter.accepted)
	if copyErr != nil {
		observeDerivativeDeliveryFailure(dependencies.DeliveryTelemetry, delivery.Telemetry, requestedRange.Present, deliverytelemetry.OutcomeStreamFailure)
		return
	}
	observeDerivativeDeliverySuccess(dependencies.DeliveryTelemetry, delivery.Telemetry, requestedRange.Present,
		timedReader.elapsed, streamDuration, time.Since(telemetryStarted), countingWriter.accepted)
}

// deliverDeepZoomTile serves only one ready, fixed JPEG coordinate. Unlike
// original and ordinary derivative delivery it intentionally does not accept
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
