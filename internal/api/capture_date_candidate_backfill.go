package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumCandidateBackfillBodyBytes = 512

// registerCandidateBackfillRoutes exposes only aggregate progress and the
// owner-fenced controls. The durable work item and job identifiers never cross
// this boundary.
func registerCandidateBackfillRoutes(mux *http.ServeMux, dependencies Dependencies) {
	base := "/api/v1/libraries/{libraryID}/capture-date-candidate-backfill"
	mux.HandleFunc("GET "+base, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !candidateBackfillBodylessRequest(request) {
			writeCandidateBackfillInputError(writer, request)
			return
		}
		if dependencies.CandidateBackfill == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "capture_date_candidate_backfill_unavailable", "capture date candidate backfill is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.CandidateBackfill.CandidateBackfillStatus(
			request.Context(), candidateBackfillActor(session, request), request.PathValue("libraryID"),
		)
		if err != nil {
			writeCandidateBackfillServiceError(writer, request, dependencies, "read capture date candidate backfill", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	for action, method := range map[string]candidateBackfillMutation{
		"start": func(ctx context.Context, service catalog.CandidateBackfillService, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
			return service.StartCandidateBackfill(ctx, actor, libraryID, input)
		},
		"cancel": func(ctx context.Context, service catalog.CandidateBackfillService, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
			return service.CancelCandidateBackfill(ctx, actor, libraryID, input)
		},
		"retry": func(ctx context.Context, service catalog.CandidateBackfillService, actor catalog.CandidateBackfillActor, libraryID string, input catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error) {
			return service.RetryCandidateBackfill(ctx, actor, libraryID, input)
		},
	} {
		// Bind the exact service operation through a small adapter so all three
		// mutations share byte-for-byte request validation and error mapping.
		action, method := action, method
		mux.HandleFunc("POST "+base+"/"+action, func(writer http.ResponseWriter, request *http.Request) {
			noStore(writer)
			if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
				writeCandidateBackfillInputError(writer, request)
				return
			}
			if dependencies.CandidateBackfill == nil {
				writeError(writer, request, http.StatusServiceUnavailable, "capture_date_candidate_backfill_unavailable", "capture date candidate backfill is not configured")
				return
			}
			session, ok := requireSession(writer, request, dependencies)
			if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
				return
			}
			values := request.Header.Values("Idempotency-Key")
			if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
				writeCandidateBackfillInputError(writer, request)
				return
			}
			input, ok := decodeCandidateBackfillInput(writer, request)
			if !ok {
				return
			}
			input.IdempotencyKey = strings.TrimSpace(values[0])
			status, err := method(request.Context(), dependencies.CandidateBackfill,
				candidateBackfillActor(session, request), request.PathValue("libraryID"), input)
			if err != nil {
				writeCandidateBackfillServiceError(writer, request, dependencies, ""+action+" capture date candidate backfill", err)
				return
			}
			writeJSON(writer, http.StatusOK, status)
		})
	}
}

type candidateBackfillMutation func(context.Context, catalog.CandidateBackfillService, catalog.CandidateBackfillActor, string, catalog.CandidateBackfillInput) (catalog.CandidateBackfillStatus, error)

func candidateBackfillActor(session identity.Session, request *http.Request) catalog.CandidateBackfillActor {
	return catalog.CandidateBackfillActor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func candidateBackfillBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func decodeCandidateBackfillInput(writer http.ResponseWriter, request *http.Request) (catalog.CandidateBackfillInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return catalog.CandidateBackfillInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumCandidateBackfillBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeCandidateBackfillInputError(writer, request)
		return catalog.CandidateBackfillInput{}, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid || len(fields) != 1 {
		writeCandidateBackfillInputError(writer, request)
		return catalog.CandidateBackfillInput{}, false
	}
	expected, valid := decodeExactInt64(fields["expected_generation"])
	if !valid || expected < 0 {
		writeCandidateBackfillInputError(writer, request)
		return catalog.CandidateBackfillInput{}, false
	}
	return catalog.CandidateBackfillInput{ExpectedGeneration: expected}, true
}

func writeCandidateBackfillInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_capture_date_candidate_backfill_input", "the capture date candidate backfill request is invalid")
}

func writeCandidateBackfillServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, catalog.ErrCandidateBackfillAccessDenied):
		writeError(writer, request, http.StatusForbidden, "capture_date_candidate_backfill_forbidden", "the capture date candidate backfill is not permitted")
	case errors.Is(err, catalog.ErrCandidateBackfillInvalidInput):
		writeCandidateBackfillInputError(writer, request)
	case errors.Is(err, catalog.ErrCandidateBackfillGeneration),
		errors.Is(err, catalog.ErrCandidateBackfillNoRun),
		errors.Is(err, catalog.ErrCandidateBackfillReplay):
		writeError(writer, request, http.StatusConflict, "capture_date_candidate_backfill_conflict", "the capture date candidate backfill changed; reload its status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "capture_date_candidate_backfill_failed", "the capture date candidate backfill could not be processed")
	}
}
