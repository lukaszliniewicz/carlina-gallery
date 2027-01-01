package api

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	maximumPreviewRequest = 100

	// The address of a preview always means the same picture, so a browser does
	// not have to ask again. Vary makes it ask again for another session or with other
	// formats, and signing out empties the cache (see the logout route).
	previewCacheControl = "private, max-age=31536000, immutable"
)

// PreviewSettings is what an administrator can see and change about previews.
type PreviewSettings interface {
	Status(context.Context) (previews.Status, error)
	Save(ctx context.Context, actor settings.Actor, encoding media.PreviewEncoding, largeInAdvance bool) error
	Remake(context.Context, settings.Actor) error
	RetryFailed(context.Context, settings.Actor) error
	TopUp(context.Context) (complete bool, err error)
	Choices(ctx context.Context, atOnce int, searchFaces, numbers bool) (previews.Choices, error)
	PhotoToCompare(ctx context.Context, userID, assetID string, not []string, memory int64) (string, media.Original, error)
}

func registerPreviewRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/previews/{previewID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		previewID := request.PathValue("previewID")
		delivery, err := dependencies.Gallery.OpenPreview(request.Context(), session.User.ID, previewID, namesJXL(request))
		sendPreview(writer, request, dependencies, previewID, delivery, err)
	})
	mux.HandleFunc("POST /api/v1/previews/requests", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var wanted struct {
			AssetIDs []string `json:"asset_ids"`
			Large    bool     `json:"large"`
			// Full also asks for the picture with all pixels.
			Full bool `json:"full"`
			// Next asks for the neighbours of an open photo, after what
			// somebody looks at.
			Next bool `json:"next"`
		}
		if !decodeIdentityJSON(writer, request, &wanted) {
			return
		}
		valid := len(wanted.AssetIDs) > 0 && len(wanted.AssetIDs) <= maximumPreviewRequest
		for _, assetID := range wanted.AssetIDs {
			valid = valid && galleryUUIDPattern.MatchString(assetID)
		}
		if !valid {
			writeError(writer, request, http.StatusBadRequest, "invalid_preview_request", "asset_ids must name between 1 and 100 photos")
			return
		}
		priority := previews.PriorityOpen
		if wanted.Next {
			priority = previews.PriorityNext
		}
		upTo := media.PreviewMedium
		if wanted.Full {
			upTo = media.PreviewFull
		} else if wanted.Large {
			upTo = media.PreviewLarge
		}
		photos, err := dependencies.Gallery.RequestPreviews(request.Context(), session.User.ID, session.ID, wanted.AssetIDs, upTo, priority)
		if errors.Is(err, access.ErrSignedOut) {
			writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
			return
		}
		if err != nil {
			dependencies.Logger.Error("request previews", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "preview_request_failed", "the previews could not be requested")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"photos": photos})
	})

	const settingsPath = "/api/v1/admin/settings/previews"
	mux.HandleFunc("GET "+settingsPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); ok {
			writePreviewStatus(writer, request, dependencies)
		}
	})
	mux.HandleFunc("GET "+settingsPath+"/choices", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		here, err := computer.Look(dependencies.Config.PreviewDirectory)
		if err != nil {
			dependencies.Logger.Warn("look at the computer", "request_id", requestID(request), "error", observability.Cause(err))
		}
		limits, err := dependencies.ImportSettings.Limits(request.Context())
		var searchFaces bool
		if err == nil {
			searchFaces, err = dependencies.FaceSettings.Enabled(request.Context())
		}
		var choices previews.Choices
		if err == nil {
			choices, err = dependencies.PreviewSettings.Choices(request.Context(), limits.Pace.AtOnce(here), searchFaces, request.URL.Query().Get("numbers") == "true")
		}
		if err != nil {
			writePreviewSettingsUnavailable(writer, request, dependencies, err)
			return
		}
		choices.FreeBytes = here.FreeDiskBytes
		writeJSON(writer, http.StatusOK, choices)
	})
	mux.HandleFunc("PUT "+settingsPath, func(writer http.ResponseWriter, request *http.Request) {
		actor, ok := settingsAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		var wanted struct {
			media.PreviewEncoding
			LargeInAdvance *bool `json:"large_in_advance"`
		}
		if !decodeIdentityJSON(writer, request, &wanted) {
			return
		}
		if !wanted.Valid() || wanted.LargeInAdvance == nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_preview_settings",
				"format must be jpeg or jxl, quality compact, balanced, fine or a number from q50 to q95, and large_in_advance true or false")
			return
		}
		err := dependencies.PreviewSettings.Save(request.Context(), actor, wanted.PreviewEncoding, *wanted.LargeInAdvance)
		writePreviewChange(writer, request, dependencies, err)
	})
	mux.HandleFunc("POST "+settingsPath+"/retry", func(writer http.ResponseWriter, request *http.Request) {
		if actor, ok := settingsAdministrator(writer, request, dependencies); ok {
			writePreviewChange(writer, request, dependencies, dependencies.PreviewSettings.RetryFailed(request.Context(), actor))
		}
	})
	mux.HandleFunc("POST "+settingsPath+"/remake", func(writer http.ResponseWriter, request *http.Request) {
		if actor, ok := settingsAdministrator(writer, request, dependencies); ok {
			writePreviewChange(writer, request, dependencies, dependencies.PreviewSettings.Remake(request.Context(), actor))
		}
	})
}

// namesJXL says whether the caller names JPEG XL among what it can read. Browsers that
// cannot read it also send */*, so that does not count.
func namesJXL(request *http.Request) bool {
	for accepted := range strings.SplitSeq(strings.Join(request.Header.Values("Accept"), ","), ",") {
		mediaType, parameters, err := mime.ParseMediaType(accepted)
		if err != nil || mediaType != "image/jxl" {
			continue
		}
		weight, given := parameters["q"]
		value, err := strconv.ParseFloat(weight, 64)
		return !given || err == nil && value > 0
	}
	return false
}

func settingsAdministrator(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) (settings.Actor, bool) {
	noStore(writer)
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return settings.Actor{}, false
	}
	return settings.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request)}, true
}

// writePreviewChange answers with the new state after a change, and gives the
// queue its first photos, which would otherwise wait for the next look at the
// library.
func writePreviewChange(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	if err == nil {
		_, err = dependencies.PreviewSettings.TopUp(request.Context())
	}
	if errors.Is(err, settings.ErrForbidden) {
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
		return
	}
	if err != nil {
		writePreviewSettingsUnavailable(writer, request, dependencies, err)
		return
	}
	writePreviewStatus(writer, request, dependencies)
}

// sendPreview answers with a preview or a cut-out, or with the error from opening it.
func sendPreview(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, id string, delivery catalog.Delivery, err error) {
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "preview_not_found", "the preview was not found")
		return
	case errors.Is(err, storage.ErrObjectNotFound):
		dependencies.Logger.Warn("preview file is missing", "request_id", requestID(request), "preview_id", id)
		writeError(writer, request, http.StatusNotFound, "preview_file_missing", "the file of this preview is missing")
		return
	case err != nil:
		dependencies.Logger.Error("open preview", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "gallery_delivery_failed", "the preview could not be opened")
		return
	}
	defer delivery.Reader.Close() //nolint:errcheck
	headers := writer.Header()
	// A program has no cookie by which a cache could tell one key from another, and
	// signing out does not empty its cache. For it, no-store stays.
	if programKey(request) == "" {
		headers.Set("Cache-Control", previewCacheControl)
		headers.Set("Vary", "Cookie, Accept")
	}
	headers.Set("Cross-Origin-Resource-Policy", "same-origin")
	headers.Set("ETag", `"sha256-`+delivery.SHA256+`"`)
	if request.Header.Get("If-None-Match") == headers.Get("ETag") {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	headers.Set("Content-Type", delivery.MediaType)
	headers.Set("Content-Length", strconv.FormatInt(delivery.Length, 10))
	writer.WriteHeader(http.StatusOK)
	_, _ = sendBody(writer, delivery.Reader, delivery.Length)
}

func writePreviewStatus(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	status, err := dependencies.PreviewSettings.Status(request.Context())
	if err != nil {
		writePreviewSettingsUnavailable(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, status)
}

func writePreviewSettingsUnavailable(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	dependencies.Logger.Error("preview settings", "request_id", requestID(request), "error", err)
	writeError(writer, request, http.StatusServiceUnavailable, "previews_unavailable", "the preview settings are unavailable")
}
