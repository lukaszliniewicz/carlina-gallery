package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumBackgroundPregenerationBodyBytes = 4096

func backgroundPregenerationActor(session identity.Session, request *http.Request) catalog.BackgroundPregenerationActor {
	return catalog.BackgroundPregenerationActor{UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID), RequestID: requestID(request)}
}

func backgroundPregenerationBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func registerBackgroundPregenerationRoutes(mux *http.ServeMux, dependencies Dependencies) {
	base := "/api/v1/libraries/{libraryID}/background-pregeneration"
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if !backgroundPregenerationBodylessRequest(r) || dependencies.BackgroundPregeneration == nil {
			writeBackgroundPregenerationInputOrUnavailable(w, r, dependencies)
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok {
			return
		}
		libraryID := r.PathValue("libraryID")
		if !validDerivativePolicyPathID(libraryID) {
			writeBackgroundPregenerationNotFound(w, r)
			return
		}
		profile, err := dependencies.BackgroundPregeneration.BackgroundPregenerationProfile(r.Context(), backgroundPregenerationActor(session, r), libraryID)
		if err != nil {
			writeBackgroundPregenerationError(w, r, dependencies, err)
			return
		}
		writeJSON(w, http.StatusOK, profile)
	})
	mux.HandleFunc("PUT "+base, func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if dependencies.BackgroundPregeneration == nil {
			writeBackgroundPregenerationUnavailable(w, r)
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		libraryID := r.PathValue("libraryID")
		if !validDerivativePolicyPathID(libraryID) {
			writeBackgroundPregenerationNotFound(w, r)
			return
		}
		input, ok := decodeBackgroundPregenerationInput(w, r)
		if !ok {
			return
		}
		profile, err := dependencies.BackgroundPregeneration.ReplaceBackgroundPregenerationProfile(r.Context(), backgroundPregenerationActor(session, r), libraryID, input)
		if err != nil {
			writeBackgroundPregenerationError(w, r, dependencies, err)
			return
		}
		writeJSON(w, http.StatusOK, profile)
	})
}
func writeBackgroundPregenerationInputOrUnavailable(w http.ResponseWriter, r *http.Request, d Dependencies) {
	if d.BackgroundPregeneration == nil {
		writeBackgroundPregenerationUnavailable(w, r)
	} else {
		writeBackgroundPregenerationInputError(w, r)
	}
}
func decodeBackgroundPregenerationInput(w http.ResponseWriter, r *http.Request) (catalog.BackgroundPregenerationInput, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || r.ContentLength > maximumBackgroundPregenerationBodyBytes {
		writeBackgroundPregenerationInputError(w, r)
		return catalog.BackgroundPregenerationInput{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maximumBackgroundPregenerationBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeBackgroundPregenerationInputError(w, r)
		return catalog.BackgroundPregenerationInput{}, false
	}
	var input catalog.BackgroundPregenerationInput
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.ExpectedGeneration < 1 {
		writeBackgroundPregenerationInputError(w, r)
		return catalog.BackgroundPregenerationInput{}, false
	}
	return input, true
}
func writeBackgroundPregenerationInputError(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusBadRequest, "invalid_background_pregeneration_input", "the background pre-generation request is invalid")
}
func writeBackgroundPregenerationUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "background_pregeneration_unavailable", "background pre-generation is not configured")
}
func writeBackgroundPregenerationNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusNotFound, "background_pregeneration_not_found", "background pre-generation was not found")
}
func writeBackgroundPregenerationError(w http.ResponseWriter, r *http.Request, d Dependencies, err error) {
	switch {
	case errors.Is(err, catalog.ErrBackgroundPregenerationAccessDenied):
		writeBackgroundPregenerationNotFound(w, r)
	case errors.Is(err, catalog.ErrBackgroundPregenerationConflict):
		writeError(w, r, http.StatusConflict, "background_pregeneration_conflict", "the background pre-generation profile changed; reload it")
	case errors.Is(err, catalog.ErrBackgroundPregenerationInvalidInput):
		writeBackgroundPregenerationInputError(w, r)
	default:
		if d.Logger != nil {
			d.Logger.Error("background pregeneration", "request_id", requestID(r), "error_class", "service_failure")
		}
		writeError(w, r, http.StatusInternalServerError, "background_pregeneration_failed", "the background pre-generation operation could not be completed")
	}
}

func registerReviewPregenerationRoutes(mux *http.ServeMux, dependencies Dependencies) {
	const path = "/api/v1/review/pregeneration"
	mux.HandleFunc("PUT "+path, func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if dependencies.ReviewPregeneration == nil {
			writeReviewPregenerationUnavailable(w, r)
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		input, ok := decodeReviewPregenerationInput(w, r)
		if !ok {
			return
		}
		if err := dependencies.ReviewPregeneration.ReplaceReviewPregeneration(r.Context(), strings.ToLower(session.User.ID), strings.ToLower(session.ID), input); err != nil {
			writeReviewPregenerationError(w, r, dependencies, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE "+path, func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if dependencies.ReviewPregeneration == nil {
			writeReviewPregenerationUnavailable(w, r)
			return
		}
		session, ok := requireSession(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		input, ok := decodeReviewPregenerationInput(w, r)
		if !ok || len(input.Targets) != 0 {
			return
		}
		if err := dependencies.ReviewPregeneration.ClearReviewPregeneration(r.Context(), strings.ToLower(session.User.ID), strings.ToLower(session.ID), input.Generation); err != nil {
			writeReviewPregenerationError(w, r, dependencies, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
func decodeReviewPregenerationInput(w http.ResponseWriter, r *http.Request) (catalog.ReviewPregenerationInput, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || r.ContentLength > maximumBackgroundPregenerationBodyBytes {
		writeReviewPregenerationInputError(w, r)
		return catalog.ReviewPregenerationInput{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maximumBackgroundPregenerationBodyBytes)
	var input catalog.ReviewPregenerationInput
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.Generation < 1 || len(input.Targets) > 3 {
		writeReviewPregenerationInputError(w, r)
		return catalog.ReviewPregenerationInput{}, false
	}
	for _, target := range input.Targets {
		// Review's desired-state wire contract is deliberately narrower than
		// the renderer's set of recipes.  Keep this explicit so a missing or
		// future recipe cannot silently become an empty server-side value.
		if target.Recipe != "lightbox" {
			writeReviewPregenerationInputError(w, r)
			return catalog.ReviewPregenerationInput{}, false
		}
	}
	return input, true
}
func writeReviewPregenerationInputError(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusBadRequest, "invalid_review_pregeneration_input", "the Review pre-generation request is invalid")
}
func writeReviewPregenerationUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "review_pregeneration_unavailable", "Review pre-generation is not configured")
}
func writeReviewPregenerationError(w http.ResponseWriter, r *http.Request, d Dependencies, err error) {
	switch {
	case errors.Is(err, catalog.ErrReviewPregenerationAccessDenied):
		writeError(w, r, http.StatusNotFound, "review_pregeneration_not_found", "Review pre-generation was not found")
	case errors.Is(err, catalog.ErrReviewPregenerationConflict):
		writeError(w, r, http.StatusConflict, "review_pregeneration_conflict", "the Review desired set changed; reload it")
	case errors.Is(err, catalog.ErrReviewPregenerationInvalidInput):
		writeReviewPregenerationInputError(w, r)
	default:
		if d.Logger != nil {
			d.Logger.Error("review pregeneration", "request_id", requestID(r), "error_class", "service_failure")
		}
		writeError(w, r, http.StatusInternalServerError, "review_pregeneration_failed", "the Review pre-generation operation could not be completed")
	}
}
