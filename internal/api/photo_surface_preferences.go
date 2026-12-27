package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photosurfacepreferences"
)

const maximumPhotoSurfacePreferencesBodyBytes = 1024

func registerPhotoSurfacePreferenceRoutes(mux *http.ServeMux, dependencies Dependencies) {
	const path = "/api/v1/preferences/photo-surface"
	mux.HandleFunc("GET "+path, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !photoSurfacePreferencesBodylessRequest(request) {
			writePhotoSurfacePreferencesInputError(writer, request)
			return
		}
		if dependencies.PhotoSurfacePreferences == nil {
			writePhotoSurfacePreferencesFailed(writer, request, dependencies, "read photo surface preferences", errors.New("service unavailable"))
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.PhotoSurfacePreferences.PreferenceStatus(request.Context(), photoSurfacePreferencesActor(session))
		if err != nil {
			writePhotoSurfacePreferencesServiceError(writer, request, dependencies, "read photo surface preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("PUT "+path, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writePhotoSurfacePreferencesInputError(writer, request)
			return
		}
		if dependencies.PhotoSurfacePreferences == nil {
			writePhotoSurfacePreferencesFailed(writer, request, dependencies, "replace photo surface preferences", errors.New("service unavailable"))
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		input, ok := decodePhotoSurfacePreferencesInput(writer, request)
		if !ok {
			return
		}
		status, err := dependencies.PhotoSurfacePreferences.ReplacePreference(request.Context(), photoSurfacePreferencesActor(session), input)
		if err != nil {
			writePhotoSurfacePreferencesServiceError(writer, request, dependencies, "replace photo surface preferences", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}

func photoSurfacePreferencesActor(session identity.Session) photosurfacepreferences.Actor {
	return photosurfacepreferences.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID), CSRFHash: strings.ToLower(session.CSRFHash),
	}
}

func photoSurfacePreferencesBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func decodePhotoSurfacePreferencesInput(writer http.ResponseWriter, request *http.Request) (photosurfacepreferences.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	if request.ContentLength > maximumPhotoSurfacePreferencesBodyBytes {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumPhotoSurfacePreferencesBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 4 {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	for name := range fields {
		if name != "expected_generation" && name != "layout" && name != "thumbnail_size" && name != "show_details" {
			writePhotoSurfacePreferencesInputError(writer, request)
			return photosurfacepreferences.Input{}, false
		}
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 0 {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	layout, ok := decodeExactJSONString(fields["layout"])
	if !ok || (layout != string(photosurfacepreferences.LayoutMosaic) && layout != string(photosurfacepreferences.LayoutGrid)) {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	thumbnailSize, ok := decodeExactJSONString(fields["thumbnail_size"])
	if !ok || (thumbnailSize != string(photosurfacepreferences.ThumbnailCompact) && thumbnailSize != string(photosurfacepreferences.ThumbnailComfortable) && thumbnailSize != string(photosurfacepreferences.ThumbnailSpacious)) {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	showDetails, ok := decodeExactJSONBool(fields["show_details"])
	if !ok {
		writePhotoSurfacePreferencesInputError(writer, request)
		return photosurfacepreferences.Input{}, false
	}
	return photosurfacepreferences.Input{
		ExpectedGeneration: expectedGeneration,
		Layout:             photosurfacepreferences.Layout(layout),
		ThumbnailSize:      photosurfacepreferences.ThumbnailSize(thumbnailSize),
		ShowDetails:        showDetails,
	}, true
}

func writePhotoSurfacePreferencesInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_photo_surface_preferences_input", "the photo surface preferences request is invalid")
}

func writePhotoSurfacePreferencesFailed(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	if dependencies.Logger != nil {
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure", "error", err)
	}
	writeError(writer, request, http.StatusInternalServerError, "photo_surface_preferences_failed", "the photo surface preference operation could not be completed")
}

func writePhotoSurfacePreferencesServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, photosurfacepreferences.ErrUnauthenticated):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, photosurfacepreferences.ErrInvalidInput):
		writePhotoSurfacePreferencesInputError(writer, request)
	case errors.Is(err, photosurfacepreferences.ErrGeneration):
		writeError(writer, request, http.StatusConflict, "photo_surface_preferences_conflict", "the photo surface preferences changed; reload them")
	default:
		writePhotoSurfacePreferencesFailed(writer, request, dependencies, operation, err)
	}
}
