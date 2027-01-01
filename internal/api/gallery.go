package api

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	galleryUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func registerGalleryRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/original", func(writer http.ResponseWriter, request *http.Request) {
		deliverOriginal(writer, request, dependencies)
	})
}

func deliverOriginal(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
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
	delivery, err := openGalleryOriginal(request, dependencies, session, requestedRange)
	if begun := request.Header.Get("If-Range"); begun != "" && requestedRange.Present &&
		(errors.Is(err, storage.ErrRangeNotSatisfiable) || err == nil && begun != originalETag(delivery)) {
		// What the client has already is not the beginning of this file, so it gets
		// all of it.
		if err == nil {
			delivery.Reader.Close() //nolint:errcheck
		}
		requestedRange = catalog.ByteRange{}
		request = request.Clone(request.Context())
		request.Header.Del("Range")
		delivery, err = openGalleryOriginal(request, dependencies, session, requestedRange)
	}
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			writeError(writer, request, http.StatusServiceUnavailable, "download_interrupted", "the download was interrupted")
		case errors.Is(err, catalog.ErrNotFound):
			writeError(writer, request, http.StatusNotFound, "gallery_object_not_found", "the gallery object was not found")
		case errors.Is(err, catalog.ErrPlaceWithheld):
			writeError(writer, request, http.StatusForbidden, photolist.PlaceWithheld, "this file says exactly where the photo was taken, which this library does not show to you")
		case errors.Is(err, storage.ErrRangeNotSatisfiable):
			writeError(writer, request, http.StatusRequestedRangeNotSatisfiable, "invalid_byte_range", "the requested byte range is not satisfiable")
		case errors.Is(err, source.ErrRemote), errors.Is(err, context.DeadlineExceeded):
			writeSourceError(writer, request, dependencies, "open an original", err)
		default:
			dependencies.Logger.Error("open gallery object", "request_id", requestID(request), "error", observability.Cause(err))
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
	headers.Set("ETag", originalETag(delivery))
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
			"expected_bytes", delivery.Length, "sent_bytes", written, "error", observability.Cause(err))
	}
}

func originalETag(delivery catalog.Delivery) string { return `"sha256-` + delivery.SHA256 + `"` }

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
