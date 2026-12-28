package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// The taxonomy and assertion command bodies are intentionally small. Labels
// and node sets are bounded by the domain as well; this limit prevents an
// HTTP client from using an otherwise cheap request as an unbounded allocator.
const (
	maximumTaxonomyBodyBytes = 4096
	maximumUserTagsBodyBytes = 4096
	maximumUserTagNodes      = 64
	maximumKeywordSearch     = 100
)

func registerTaxonomyTagRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/taxonomy", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !bodylessRequest(request) {
			writeTaxonomyInputError(writer, request)
			return
		}
		if dependencies.Tags == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "taxonomy_unavailable", "taxonomy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Tags.TaxonomyStatus(request.Context(), taxonomyTagActor(session, request), request.PathValue("libraryID"))
		if err != nil {
			writeTaxonomyServiceError(writer, request, dependencies, "read taxonomy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/keywords", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		search := request.URL.Query().Get("search")
		if request.ContentLength != 0 || utf8.RuneCountInString(search) > maximumKeywordSearch {
			writeTaxonomyInputError(writer, request)
			return
		}
		if dependencies.Tags == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "taxonomy_unavailable", "taxonomy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		page, err := dependencies.Tags.FileKeywords(request.Context(), taxonomyTagActor(session, request), request.PathValue("libraryID"), search)
		if err != nil {
			writeTaxonomyServiceError(writer, request, dependencies, "read keywords of files", err)
			return
		}
		writeJSON(writer, http.StatusOK, page)
	})

	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/taxonomy/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeTaxonomyInputError(writer, request)
			return
		}
		if dependencies.Tags == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "taxonomy_unavailable", "taxonomy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneIdempotencyKey(request)
		if !ok {
			writeTaxonomyInputError(writer, request)
			return
		}
		input, ok := decodeTaxonomyInput(writer, request)
		if !ok {
			return
		}
		input.LibraryID = request.PathValue("libraryID")
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.Tags.ApplyTaxonomy(request.Context(), taxonomyTagActor(session, request), input)
		if err != nil {
			writeTaxonomyServiceError(writer, request, dependencies, "apply taxonomy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/user-tags", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !bodylessRequest(request) {
			writeUserTagsInputError(writer, request)
			return
		}
		if dependencies.Tags == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "user_tags_unavailable", "user tags are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.Tags.UserTagStatus(request.Context(), taxonomyTagActor(session, request), request.PathValue("assetID"))
		if err != nil {
			writeUserTagsServiceError(writer, request, dependencies, "read user tags", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("PUT /api/v1/gallery/assets/{assetID}/user-tags", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeUserTagsInputError(writer, request)
			return
		}
		if dependencies.Tags == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "user_tags_unavailable", "user tags are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneIdempotencyKey(request)
		if !ok {
			writeUserTagsInputError(writer, request)
			return
		}
		input, ok := decodeUserTagsInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = request.PathValue("assetID")
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.Tags.ApplyUserTags(request.Context(), taxonomyTagActor(session, request), input)
		if err != nil {
			writeUserTagsServiceError(writer, request, dependencies, "apply user tags", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}

func taxonomyTagActor(session identity.Session, request *http.Request) tags.Actor {
	return tags.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func bodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func oneIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != ""
}

func decodeTaxonomyInput(writer http.ResponseWriter, request *http.Request) (tags.TaxonomyInput, bool) {
	fields, ok := decodeTaxonomyTagsJSONObject(writer, request, maximumTaxonomyBodyBytes, writeTaxonomyInputError)
	if !ok {
		return tags.TaxonomyInput{}, false
	}
	operation, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writeTaxonomyInputError(writer, request)
		return tags.TaxonomyInput{}, false
	}
	expected, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expected < 0 {
		writeTaxonomyInputError(writer, request)
		return tags.TaxonomyInput{}, false
	}
	input := tags.TaxonomyInput{ExpectedGeneration: expected, Operation: tags.TaxonomyOperation(operation)}
	readID := func(name string) (string, bool) {
		value, valid := decodeExactJSONString(fields[name])
		return value, valid && galleryUUIDPattern.MatchString(strings.ToLower(value))
	}
	readLabel := func() (string, bool) {
		value, valid := decodeExactJSONString(fields["label"])
		return value, valid && strings.TrimSpace(value) != ""
	}

	// The closed operation shapes are deliberately checked here in addition to
	// the domain validation. This keeps accidental extra JSON fields out of the
	// API and leaves authorization/concurrency decisions to the service.
	switch input.Operation {
	case tags.TaxonomyCreate:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.ParentNodeID, ok = readID("parent_node_id")
		if !ok {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.Label, ok = readLabel()
	case tags.TaxonomyRename:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
		if ok {
			input.Label, ok = readLabel()
		}
	case tags.TaxonomyMove:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
		if ok {
			input.ParentNodeID, ok = readID("parent_node_id")
		}
	case tags.TaxonomyDeprecate, tags.TaxonomyReactivate:
		if len(fields) != 3 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
	case tags.TaxonomyRestore:
		if len(fields) != 3 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.RestoreVersionID, ok = readID("restore_version_id")
	default:
		ok = false
	}
	if !ok {
		writeTaxonomyInputError(writer, request)
		return tags.TaxonomyInput{}, false
	}
	return input, true
}

func decodeUserTagsInput(writer http.ResponseWriter, request *http.Request) (tags.UserTagInput, bool) {
	fields, ok := decodeTaxonomyTagsJSONObject(writer, request, maximumUserTagsBodyBytes, writeUserTagsInputError)
	if !ok {
		return tags.UserTagInput{}, false
	}
	revisionID, ok := decodeExactJSONString(fields["revision_id"])
	if !ok || !galleryUUIDPattern.MatchString(strings.ToLower(revisionID)) {
		writeUserTagsInputError(writer, request)
		return tags.UserTagInput{}, false
	}
	expected, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expected < 0 {
		writeUserTagsInputError(writer, request)
		return tags.UserTagInput{}, false
	}
	operation, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writeUserTagsInputError(writer, request)
		return tags.UserTagInput{}, false
	}
	expectedTaxonomy, ok := decodeExactInt64(fields["expected_taxonomy_generation"])
	if !ok || expectedTaxonomy < 1 {
		writeUserTagsInputError(writer, request)
		return tags.UserTagInput{}, false
	}
	input := tags.UserTagInput{
		RevisionID: revisionID, ExpectedGeneration: expected,
		ExpectedTaxonomyGeneration: expectedTaxonomy, Operation: tags.TagOperation(operation),
	}
	switch input.Operation {
	case tags.TagSet:
		if len(fields) != 5 {
			writeUserTagsInputError(writer, request)
			return tags.UserTagInput{}, false
		}
		input.NodeIDs, ok = decodeExactJSONStringArray(fields["node_ids"])
		if !ok || len(input.NodeIDs) > maximumUserTagNodes {
			writeUserTagsInputError(writer, request)
			return tags.UserTagInput{}, false
		}
		seen := make(map[string]struct{}, len(input.NodeIDs))
		for index, nodeID := range input.NodeIDs {
			nodeID = strings.ToLower(nodeID)
			if !galleryUUIDPattern.MatchString(nodeID) {
				ok = false
				break
			}
			if _, exists := seen[nodeID]; exists {
				ok = false
				break
			}
			seen[nodeID] = struct{}{}
			input.NodeIDs[index] = nodeID
		}
	case tags.TagRestore:
		if len(fields) != 5 {
			writeUserTagsInputError(writer, request)
			return tags.UserTagInput{}, false
		}
		input.RestoreRevisionID, ok = decodeExactJSONString(fields["restore_revision_id"])
		ok = ok && galleryUUIDPattern.MatchString(strings.ToLower(input.RestoreRevisionID))
		input.RestoreRevisionID = strings.ToLower(input.RestoreRevisionID)
	default:
		ok = false
	}
	if !ok {
		writeUserTagsInputError(writer, request)
		return tags.UserTagInput{}, false
	}
	return input, true
}

func decodeTaxonomyTagsJSONObject(writer http.ResponseWriter, request *http.Request, maximum int64, inputError func(http.ResponseWriter, *http.Request)) (map[string]json.RawMessage, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return nil, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximum)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		inputError(writer, request)
		return nil, false
	}
	fields, valid := decodeExactJSONObject(document)
	if !valid {
		inputError(writer, request)
		return nil, false
	}
	return fields, true
}

func writeTaxonomyInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_taxonomy_input", "the taxonomy request is invalid")
}

func writeUserTagsInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_user_tags_input", "the user tags request is invalid")
}

func writeTaxonomyServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, tags.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "taxonomy_forbidden", "the taxonomy operation is not permitted")
	case errors.Is(err, tags.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "taxonomy_not_found", "the taxonomy record was not found")
	case errors.Is(err, tags.ErrInvalidInput):
		writeTaxonomyInputError(writer, request)
	case errors.Is(err, tags.ErrGeneration), errors.Is(err, tags.ErrRevision), errors.Is(err, tags.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "taxonomy_conflict", "the taxonomy changed; reload its status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request))
		writeError(writer, request, http.StatusInternalServerError, "taxonomy_failed", "the taxonomy operation could not be completed")
	}
}

func writeUserTagsServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	// A missing or inaccessible asset must have one response so this route does
	// not become an asset-existence oracle.
	switch {
	case errors.Is(err, tags.ErrAccessDenied), errors.Is(err, tags.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "user_tags_not_found", "the gallery asset was not found")
	case errors.Is(err, tags.ErrInvalidInput):
		writeUserTagsInputError(writer, request)
	case errors.Is(err, tags.ErrGeneration), errors.Is(err, tags.ErrRevision), errors.Is(err, tags.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "user_tags_conflict", "the user tags changed; reload their status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request))
		writeError(writer, request, http.StatusInternalServerError, "user_tags_failed", "the user tags operation could not be completed")
	}
}
