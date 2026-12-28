package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

const maximumTaxonomyBodyBytes = 4096

func registerTaxonomyRoutes(mux *routes, dependencies Dependencies) {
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
		status, err := dependencies.Tags.TaxonomyStatus(request.Context(), taxonomyActor(session, request), request.PathValue("libraryID"))
		if err != nil {
			writeTaxonomyServiceError(writer, request, dependencies, "read taxonomy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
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
		status, err := dependencies.Tags.ApplyTaxonomy(request.Context(), taxonomyActor(session, request), input)
		if err != nil {
			writeTaxonomyServiceError(writer, request, dependencies, "apply taxonomy", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

}

func taxonomyActor(session identity.Session, request *http.Request) tags.Actor {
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
		description, described := fields["description"]
		if len(fields) != 4 && (len(fields) != 5 || !described) {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.ParentNodeID, ok = readID("parent_node_id")
		if !ok {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		if input.Label, ok = readLabel(); ok && described {
			input.Description, ok = decodeExactJSONString(description)
		}
	case tags.TaxonomyRename:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
		if ok {
			input.Label, ok = readLabel()
		}
	case tags.TaxonomyDescribe:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
		if ok {
			input.Description, ok = decodeExactJSONString(fields["description"])
		}
	case tags.TaxonomyMerge:
		if len(fields) != 4 {
			writeTaxonomyInputError(writer, request)
			return tags.TaxonomyInput{}, false
		}
		input.NodeID, ok = readID("node_id")
		if ok {
			input.ParentNodeID, ok = readID("into_node_id")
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

func writeTaxonomyServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	problem, isProblem := errors.AsType[tags.Problem](err)
	switch {
	case isProblem:
		writeError(writer, request, http.StatusBadRequest, "invalid_taxonomy_input", problem.Error())
	case errors.Is(err, tags.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "taxonomy_forbidden", "the taxonomy operation is not permitted")
	case errors.Is(err, tags.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "taxonomy_not_found", "the taxonomy record was not found")
	case errors.Is(err, tags.ErrInvalidInput):
		writeTaxonomyInputError(writer, request)
	case errors.Is(err, tags.ErrGeneration), errors.Is(err, tags.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "taxonomy_conflict", "the taxonomy changed; reload its status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "taxonomy_failed", "the taxonomy operation could not be completed")
	}
}
