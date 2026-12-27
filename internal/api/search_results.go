package api

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const (
	maximumSearchResultBodyBytes  = 64 << 10
	maximumSearchResultLibraries  = 64
	maximumSearchResultCursorSize = 4096
	maximumSearchResultPage       = 200
)

type searchResultCreateRequest struct {
	Query      string
	LibraryIDs []string
}

type searchResultCreateResponse struct {
	ID string `json:"result_id"`
}

// registerSearchResultRoutes is the browser adapter for the opaque,
// session-bound Search result. The query and embedding frontier are consumed
// by the service and never appear in a browser response or log field.
func registerSearchResultRoutes(mux *http.ServeMux, dependencies Dependencies) {
	gate := newSemanticSearchGate(dependencies.Config.SemanticSearchPerMinute,
		dependencies.Config.SemanticSearchConcurrency, dependencies.Now)

	mux.HandleFunc("POST /api/v1/search/results", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSearchResultInputError(writer, request)
			return
		}
		if !searchResultDependenciesAvailable(dependencies) {
			writeError(writer, request, http.StatusServiceUnavailable, "search_results_unavailable", "Search results are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		body, ok := decodeSearchResultCreateInput(writer, request)
		if !ok {
			return
		}
		release, retryAfter, accepted := gate.acquire(session.User.ID)
		if !accepted {
			writer.Header().Set("Retry-After", retryAfter)
			writeError(writer, request, http.StatusTooManyRequests, "search_result_rate_limited", "Search results are temporarily rate limited")
			return
		}
		defer release()
		result, err := dependencies.SearchResults.CreateResultScope(request.Context(), search.ResultScopeCreateInput{
			Actor: search.ResultScopeActor{UserID: session.User.ID, SessionID: session.ID},
			Query: body.Query, Options: search.SearchOptions{LibraryIDs: body.LibraryIDs},
		})
		if err != nil {
			writeSearchResultCreateError(writer, request, dependencies, err)
			return
		}
		resultID := strings.ToLower(strings.TrimSpace(result.ID))
		if !galleryUUIDPattern.MatchString(resultID) {
			writeSearchResultInternalError(writer, request, dependencies, "create Search result returned an invalid identity")
			return
		}
		writeJSON(writer, http.StatusCreated, searchResultCreateResponse{ID: resultID})
	})

	mux.HandleFunc("GET /api/v1/search/results/{resultID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeSearchResultInputError(writer, request)
			return
		}
		if !searchResultDependenciesAvailable(dependencies) {
			writeError(writer, request, http.StatusServiceUnavailable, "search_results_unavailable", "Search results are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		resultID := request.PathValue("resultID")
		if resultID != strings.ToLower(resultID) || !galleryUUIDPattern.MatchString(resultID) {
			writeSearchResultNotFound(writer, request)
			return
		}
		cursor, limit, ok := parseSearchResultPageQuery(request)
		if !ok {
			writeSearchResultInputError(writer, request)
			return
		}
		tx, err := dependencies.SearchResultPool.BeginTx(request.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			writeSearchResultInternalError(writer, request, dependencies, "begin Search result timeline")
			return
		}
		defer tx.Rollback(request.Context()) //nolint:errcheck
		scope, err := dependencies.SearchResultScopes.ResolveResultTimelineScopeInTransaction(request.Context(), tx,
			search.ResultScopeActor{UserID: session.User.ID, SessionID: session.ID}, resultID)
		if err != nil {
			if errors.Is(err, search.ErrResultScopeUnavailable) {
				writeSearchResultNotFound(writer, request)
				return
			}
			writeSearchResultInternalError(writer, request, dependencies, "resolve Search result timeline")
			return
		}
		page, err := dependencies.SearchResultCatalog.SearchResultPageInTransaction(request.Context(), tx, catalog.SearchResultPageScope{
			ResultID: scope.ResultID, UserID: scope.UserID, SessionID: scope.SessionID, SelectorDigest: scope.SelectorDigest,
		}, cursor, limit)
		if err != nil {
			if errors.Is(err, search.ErrResultScopeUnavailable) || errors.Is(err, catalog.ErrNotFound) {
				writeSearchResultNotFound(writer, request)
				return
			}
			if errors.Is(err, catalog.ErrInvalidTimelineQuery) || errors.Is(err, catalog.ErrAccessDenied) {
				writeSearchResultInputError(writer, request)
				return
			}
			writeSearchResultInternalError(writer, request, dependencies, "query Search result timeline")
			return
		}
		if err := tx.Commit(request.Context()); err != nil {
			writeSearchResultInternalError(writer, request, dependencies, "commit Search result timeline")
			return
		}
		if request.Header.Get(derivativeNegotiationHeader) != "3" {
			page = withoutTimelineDerivativeNegotiation(page)
		}
		captureFacts := request.Header.Get(captureFactsProjectionHeader)
		if captureFacts != "1" && captureFacts != "2" && captureFacts != "3" {
			page = withoutTimelineCaptureFacts(page)
		} else if captureFacts == "1" {
			page = withoutTimelineCaptureFacts(page)
		} else if captureFacts == "2" {
			page = withoutTimelineCaptureTimezoneV2(page)
		}
		writeJSON(writer, http.StatusOK, page)
	})
}

func searchResultDependenciesAvailable(dependencies Dependencies) bool {
	return dependencies.Identity != nil && dependencies.SearchResults != nil && dependencies.SearchResultScopes != nil &&
		dependencies.SearchResultPool != nil && dependencies.SearchResultCatalog != nil
}

func decodeSearchResultCreateInput(writer http.ResponseWriter, request *http.Request) (searchResultCreateRequest, bool) {
	if request.ContentLength > maximumSearchResultBodyBytes {
		writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return searchResultCreateRequest{}, false
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return searchResultCreateRequest{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSearchResultBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		} else {
			writeSearchResultInputError(writer, request)
		}
		return searchResultCreateRequest{}, false
	}
	fields, valid := decodeExactJSONObject(bytes.TrimSpace(document))
	if !valid || len(fields) < 1 || len(fields) > 2 {
		writeSearchResultInputError(writer, request)
		return searchResultCreateRequest{}, false
	}
	for name := range fields {
		if name != "query" && name != "library_ids" {
			writeSearchResultInputError(writer, request)
			return searchResultCreateRequest{}, false
		}
	}
	query, valid := decodeExactJSONString(fields["query"])
	if !valid || strings.TrimSpace(query) == "" {
		writeSearchResultInputError(writer, request)
		return searchResultCreateRequest{}, false
	}
	result := searchResultCreateRequest{Query: strings.TrimSpace(query)}
	if raw, supplied := fields["library_ids"]; supplied {
		libraries, valid := decodeExactJSONStringArray(raw)
		if !valid || len(libraries) > maximumSearchResultLibraries {
			writeSearchResultInputError(writer, request)
			return searchResultCreateRequest{}, false
		}
		for _, libraryID := range libraries {
			libraryID = strings.ToLower(strings.TrimSpace(libraryID))
			if !galleryUUIDPattern.MatchString(libraryID) {
				writeSearchResultInputError(writer, request)
				return searchResultCreateRequest{}, false
			}
			result.LibraryIDs = append(result.LibraryIDs, libraryID)
		}
	}
	return result, true
}

func parseSearchResultPageQuery(request *http.Request) (string, int, bool) {
	values := request.URL.Query()
	for key := range values {
		if key != "limit" && key != "cursor" {
			return "", 0, false
		}
	}
	limit := 60
	if raw, supplied := values["limit"]; supplied {
		if len(raw) != 1 {
			return "", 0, false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(raw[0]))
		if err != nil || parsed < 1 || parsed > maximumSearchResultPage {
			return "", 0, false
		}
		limit = parsed
	}
	cursor := ""
	if raw, supplied := values["cursor"]; supplied {
		if len(raw) != 1 || raw[0] == "" || strings.TrimSpace(raw[0]) != raw[0] || len(raw[0]) > maximumSearchResultCursorSize {
			return "", 0, false
		}
		cursor = raw[0]
	}
	return cursor, limit, true
}

func writeSearchResultCreateError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, search.ErrInvalidInput):
		writeSearchResultInputError(writer, request)
	case errors.Is(err, search.ErrEmbeddingUnavailable):
		writer.Header().Set("Retry-After", "5")
		writeError(writer, request, http.StatusServiceUnavailable, "search_results_unavailable", "Search results are temporarily unavailable")
	case errors.Is(err, search.ErrResultScopeUnavailable):
		writeError(writer, request, http.StatusServiceUnavailable, "search_results_unavailable", "Search results are temporarily unavailable")
	default:
		writeSearchResultInternalError(writer, request, dependencies, "create Search result")
	}
}

func writeSearchResultInternalError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string) {
	if dependencies.Logger != nil {
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", "redacted")
	}
	writeError(writer, request, http.StatusInternalServerError, "search_result_failed", "the Search result could not be loaded")
}

func writeSearchResultInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_search_result_request", "the Search result request is invalid")
}

func writeSearchResultNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "search_result_not_found", "the Search result was not found")
}
