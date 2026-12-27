package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const maximumSourceMutationCommandBodyBytes = 2048

// One hundred items, each carrying two UUIDs and their JSON field names, fit
// comfortably below this bound. Keep the batch adapter bounded independently
// from the single-item command decoder.
const maximumSourceMutationBatchBodyBytes = 16 * 1024

// The cursor is opaque to this adapter. Keep a conservative bound here so a
// malformed browser request cannot become an unbounded service input; the
// source-mutation service applies the cursor's semantic validation.
const maximumTrashCursorLength = 4096

// registerSourceMutationRoutes is the deliberately narrow browser adapter for
// source mutations. The service owns the current source/object authority,
// capability matrix, append-only intent, and CAS/replay semantics; this layer
// only closes the HTTP shape and session/CSRF boundary.
func registerSourceMutationRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/gallery/source-mutation/batches", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSourceMutationBatchInputError(writer, request)
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "source_mutation_batches_unavailable", "source mutation batches are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneSourceMutationBatchIdempotencyKey(request)
		if !ok {
			writeSourceMutationBatchInputError(writer, request)
			return
		}
		input, ok := decodeSourceMutationBatchInput(writer, request)
		if !ok {
			return
		}
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.SourceMutation.StartBatch(request.Context(), sourceMutationActor(session, request), input)
		if err != nil {
			writeSourceMutationBatchServiceError(writer, request, dependencies, "start source mutation batch", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectSourceMutationBatchStatus(status))
	})

	mux.HandleFunc("GET /api/v1/gallery/source-mutation/batches/{batchID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !sourceMutationBodylessRequest(request) {
			writeSourceMutationBatchInputError(writer, request)
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "source_mutation_batches_unavailable", "source mutation batches are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		batchID := request.PathValue("batchID")
		if batchID != strings.ToLower(batchID) || !galleryUUIDPattern.MatchString(batchID) {
			writeError(writer, request, http.StatusNotFound, "source_mutation_batch_not_found", "the source mutation batch was not found")
			return
		}
		status, err := dependencies.SourceMutation.BatchStatus(request.Context(), sourceMutationActor(session, request), batchID)
		if err != nil {
			writeSourceMutationBatchServiceError(writer, request, dependencies, "read source mutation batch", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectSourceMutationBatchStatus(status))
	})

	mux.HandleFunc("POST /api/v1/gallery/source-mutation/batches/{batchID}/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSourceMutationBatchInputError(writer, request)
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "source_mutation_batches_unavailable", "source mutation batches are not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		batchID := request.PathValue("batchID")
		if batchID != strings.ToLower(batchID) || !galleryUUIDPattern.MatchString(batchID) {
			writeError(writer, request, http.StatusNotFound, "source_mutation_batch_not_found", "the source mutation batch was not found")
			return
		}
		idempotencyKey, ok := oneSourceMutationBatchIdempotencyKey(request)
		if !ok {
			writeSourceMutationBatchInputError(writer, request)
			return
		}
		input, ok := decodeSourceMutationBatchCommandInput(writer, request)
		if !ok {
			return
		}
		input.BatchID = batchID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.SourceMutation.ApplyBatchCommand(request.Context(), sourceMutationActor(session, request), input)
		if err != nil {
			writeSourceMutationBatchServiceError(writer, request, dependencies, "apply source mutation batch command", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectSourceMutationBatchStatus(status))
	})

	mux.HandleFunc("GET /api/v1/gallery/trash", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeTrashQueryError(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "trash_unavailable", "the trash view is unavailable")
			return
		}
		options, err := parseTrashOptions(request)
		if err != nil {
			dependencies.Logger.Warn("reject trash query", "request_id", requestID(request), "reason", trashQueryRejectionReason(err))
			writeTrashQueryError(writer, request)
			return
		}
		page, err := dependencies.SourceMutation.Trash(request.Context(), sourceMutationActor(session, request), options)
		if err != nil {
			switch {
			case errors.Is(err, sourcemutation.ErrInvalidInput):
				dependencies.Logger.Warn("reject normalized trash query", "request_id", requestID(request), "reason", trashQueryRejectionReason(err))
				writeTrashQueryError(writer, request)
			case errors.Is(err, sourcemutation.ErrAccessDenied):
				writeError(writer, request, http.StatusForbidden, "trash_access_forbidden", "the selected trash scope is not permitted")
			default:
				dependencies.Logger.Error("query trash view", "request_id", requestID(request), "error_class", "service_failure")
				writeError(writer, request, http.StatusInternalServerError, "trash_query_failed", "the trash view could not be loaded")
			}
			return
		}
		writeJSON(writer, http.StatusOK, projectTrashPage(page))
	})

	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/source-mutation", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !sourceMutationBodylessRequest(request) {
			writeSourceMutationInputError(writer, request)
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "source_mutation_unavailable", "source mutation is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		assetID := strings.ToLower(request.PathValue("assetID"))
		if !galleryUUIDPattern.MatchString(assetID) {
			writeError(writer, request, http.StatusNotFound, "source_mutation_not_found", "the gallery asset was not found")
			return
		}
		status, err := dependencies.SourceMutation.Status(request.Context(), sourceMutationActor(session, request), assetID)
		if err != nil {
			writeSourceMutationServiceError(writer, request, dependencies, "read source mutation status", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectSourceMutationStatus(status))
	})

	mux.HandleFunc("POST /api/v1/gallery/assets/{assetID}/source-mutation/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSourceMutationInputError(writer, request)
			return
		}
		if dependencies.SourceMutation == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "source_mutation_unavailable", "source mutation is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		assetID := strings.ToLower(request.PathValue("assetID"))
		if !galleryUUIDPattern.MatchString(assetID) {
			writeError(writer, request, http.StatusNotFound, "source_mutation_not_found", "the gallery asset was not found")
			return
		}
		idempotencyKey, ok := oneSourceMutationIdempotencyKey(request)
		if !ok {
			writeSourceMutationInputError(writer, request)
			return
		}
		input, ok := decodeSourceMutationInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = assetID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.SourceMutation.Apply(request.Context(), sourceMutationActor(session, request), input)
		if err != nil {
			writeSourceMutationServiceError(writer, request, dependencies, "apply source mutation", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectSourceMutationStatus(status))
	})
}

func oneSourceMutationBatchIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := values[0]
	return value, value != "" && value == strings.TrimSpace(value) && len(value) <= 200
}

func decodeSourceMutationBatchInput(writer http.ResponseWriter, request *http.Request) (sourcemutation.BatchInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return sourcemutation.BatchInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSourceMutationBatchBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 1 {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchInput{}, false
	}
	items, ok := decodeSourceMutationBatchItems(fields["items"])
	if !ok {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchInput{}, false
	}
	return sourcemutation.BatchInput{Items: items}, true
}

func decodeSourceMutationBatchItems(raw json.RawMessage) ([]sourcemutation.BatchItemInput, bool) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('[') {
		return nil, false
	}
	items := make([]sourcemutation.BatchItemInput, 0, 100)
	seen := make(map[string]struct{}, 100)
	for decoder.More() {
		if len(items) >= 100 {
			return nil, false
		}
		var itemRaw json.RawMessage
		if err := decoder.Decode(&itemRaw); err != nil {
			return nil, false
		}
		fields, ok := decodeExactJSONObject(itemRaw)
		if !ok || len(fields) != 2 {
			return nil, false
		}
		assetID, ok := decodeLowerGalleryUUID(fields["asset_id"])
		if !ok {
			return nil, false
		}
		revisionID, ok := decodeLowerGalleryUUID(fields["expected_revision_id"])
		if !ok {
			return nil, false
		}
		if _, exists := seen[assetID]; exists {
			return nil, false
		}
		seen[assetID] = struct{}{}
		items = append(items, sourcemutation.BatchItemInput{AssetID: assetID, ExpectedRevisionID: revisionID})
	}
	last, err := decoder.Token()
	if err != nil || last != json.Delim(']') {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return items, len(items) >= 1
}

func decodeSourceMutationBatchCommandInput(writer http.ResponseWriter, request *http.Request) (sourcemutation.BatchCommandInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return sourcemutation.BatchCommandInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSourceMutationCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchCommandInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 2 {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchCommandInput{}, false
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 1 {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchCommandInput{}, false
	}
	operation, ok := decodeExactJSONString(fields["operation"])
	if !ok || (operation != string(sourcemutation.BatchCancel) && operation != string(sourcemutation.BatchRetry)) {
		writeSourceMutationBatchInputError(writer, request)
		return sourcemutation.BatchCommandInput{}, false
	}
	return sourcemutation.BatchCommandInput{ExpectedGeneration: expectedGeneration, Operation: sourcemutation.BatchOperation(operation)}, true
}

func decodeLowerGalleryUUID(raw json.RawMessage) (string, bool) {
	value, ok := decodeExactJSONString(raw)
	if !ok || value == "" || value != strings.ToLower(value) || !galleryUUIDPattern.MatchString(value) {
		return "", false
	}
	return value, true
}

func writeSourceMutationBatchInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_source_mutation_batch_input", "the source mutation batch request is invalid")
}

type sourceMutationBatchBrowserStatus struct {
	BatchID    string                           `json:"batch_id"`
	State      string                           `json:"state"`
	Generation int64                            `json:"generation"`
	Total      int64                            `json:"total"`
	Queued     int64                            `json:"queued"`
	Issued     int64                            `json:"issued"`
	Failed     int64                            `json:"failed"`
	Cancelled  int64                            `json:"cancelled"`
	Items      []sourceMutationBatchBrowserItem `json:"items,omitempty"`
	Replayed   bool                             `json:"replayed,omitempty"`
}

type sourceMutationBatchBrowserItem struct {
	Ordinal int64  `json:"ordinal"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
}

func projectSourceMutationBatchStatus(status sourcemutation.BatchStatus) sourceMutationBatchBrowserStatus {
	projected := sourceMutationBatchBrowserStatus{
		BatchID: status.BatchID, State: projectSourceMutationBatchState(status.State), Generation: status.Generation,
		Total: status.Total, Queued: status.Queued, Issued: status.Issued, Failed: status.Failed, Cancelled: status.Cancelled,
		Replayed: status.Replayed,
	}
	if len(status.Items) > 0 {
		projected.Items = make([]sourceMutationBatchBrowserItem, 0, len(status.Items))
		for _, item := range status.Items {
			projected.Items = append(projected.Items, sourceMutationBatchBrowserItem{
				Ordinal: item.Ordinal, State: projectSourceMutationBatchItemState(item.State), Code: projectSourceMutationBatchItemCode(item.Code),
			})
		}
	}
	return projected
}

func projectSourceMutationBatchState(state string) string {
	switch state {
	case "queued", "completed", "cancelled", "dead":
		return state
	default:
		return ""
	}
}

func projectSourceMutationBatchItemState(state string) string {
	switch state {
	case "queued", "issued", "failed", "cancelled":
		return state
	default:
		return ""
	}
}

func projectSourceMutationBatchItemCode(code string) string {
	switch code {
	case "unavailable", "cancelled", "authority_lost", "driver_failed":
		return code
	default:
		return ""
	}
}

func writeSourceMutationBatchServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, sourcemutation.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "source_mutation_batch_not_found", "the source mutation batch was not found")
	case errors.Is(err, sourcemutation.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "source_mutation_batch_forbidden", "the source mutation batch is not permitted")
	case errors.Is(err, sourcemutation.ErrInvalidInput):
		writeSourceMutationBatchInputError(writer, request)
	case errors.Is(err, sourcemutation.ErrGeneration), errors.Is(err, sourcemutation.ErrRevision), errors.Is(err, sourcemutation.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "source_mutation_batch_conflict", "the source mutation batch changed; reload its status")
	case errors.Is(err, sourcemutation.ErrUnsupported):
		writeError(writer, request, http.StatusForbidden, "source_mutation_batch_unsupported", "source mutation batches are not supported for this selection")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "source_mutation_batch_failed", "the source mutation batch could not be completed")
	}
}

func parseTrashOptions(request *http.Request) (sourcemutation.TrashOptions, error) {
	values, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		return sourcemutation.TrashOptions{}, errors.New("trash query encoding is invalid")
	}
	for key := range values {
		switch key {
		case "library_id", "limit", "cursor":
		default:
			return sourcemutation.TrashOptions{}, errors.New("unknown trash query parameter")
		}
	}

	options := sourcemutation.TrashOptions{}
	seenLibraries := make(map[string]struct{}, len(values["library_id"]))
	for _, libraryID := range values["library_id"] {
		if libraryID == "" || libraryID != strings.ToLower(libraryID) || !galleryUUIDPattern.MatchString(libraryID) {
			return sourcemutation.TrashOptions{}, errors.New("trash library identity is invalid")
		}
		if _, duplicate := seenLibraries[libraryID]; duplicate {
			return sourcemutation.TrashOptions{}, errors.New("trash library identity is repeated")
		}
		seenLibraries[libraryID] = struct{}{}
		options.LibraryIDs = append(options.LibraryIDs, libraryID)
	}
	if len(options.LibraryIDs) > 100 {
		return sourcemutation.TrashOptions{}, errors.New("trash library selection is too large")
	}
	sort.Strings(options.LibraryIDs)

	if raw, present := values["limit"]; present {
		if len(raw) != 1 || !isDecimalQueryValue(raw[0]) {
			return sourcemutation.TrashOptions{}, errors.New("trash limit is invalid")
		}
		limit, err := strconv.Atoi(raw[0])
		if err != nil || limit < 1 || limit > 200 {
			return sourcemutation.TrashOptions{}, errors.New("trash limit is invalid")
		}
		options.Limit = limit
	}
	if raw, present := values["cursor"]; present {
		if len(raw) != 1 || raw[0] == "" || strings.TrimSpace(raw[0]) == "" || len(raw[0]) > maximumTrashCursorLength {
			return sourcemutation.TrashOptions{}, errors.New("trash cursor is invalid")
		}
		options.Cursor = raw[0]
	}
	return options, nil
}

func isDecimalQueryValue(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func trashQueryRejectionReason(err error) string {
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
		return "library_scope"
	case strings.Contains(message, "limit"):
		return "limit"
	case strings.Contains(message, "cursor"):
		return "cursor"
	default:
		return "invalid"
	}
}

func writeTrashQueryError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_trash_query", "the trash query is invalid")
}

type trashPageResponse struct {
	Items      []trashItemResponse `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

type trashItemResponse struct {
	AssetID           string                        `json:"asset_id"`
	CurrentRevisionID string                        `json:"current_revision_id"`
	LibraryID         string                        `json:"library_id"`
	LibraryName       string                        `json:"library_name"`
	Filename          string                        `json:"filename"`
	Width             *int                          `json:"width,omitempty"`
	Height            *int                          `json:"height,omitempty"`
	TrashedAt         time.Time                     `json:"trashed_at"`
	LifecycleState    sourcemutation.LifecycleState `json:"lifecycle_state"`
	RetentionState    sourcemutation.RetentionState `json:"retention_state"`
	Generation        int64                         `json:"generation"`
}

func projectTrashPage(page sourcemutation.TrashPage) trashPageResponse {
	projected := trashPageResponse{NextCursor: page.NextCursor, Items: make([]trashItemResponse, len(page.Items))}
	for index, item := range page.Items {
		projected.Items[index] = trashItemResponse{
			AssetID: item.AssetID, CurrentRevisionID: item.CurrentRevisionID, LibraryID: item.LibraryID,
			LibraryName: item.LibraryName, Filename: item.Filename, Width: item.Width, Height: item.Height,
			TrashedAt: item.TrashedAt, LifecycleState: item.LifecycleState, RetentionState: item.RetentionState,
			Generation: item.Generation,
		}
	}
	return projected
}

// sourceMutationBrowserStatus is intentionally separate from the core status
// document. The API publishes only opaque mutation identities, lifecycle
// state, bounded history, and display-name attribution; source objects,
// storage keys, credentials, and worker payloads are not browser concepts.
type sourceMutationBrowserStatus struct {
	AssetID           string                         `json:"asset_id"`
	CurrentRevisionID string                         `json:"current_revision_id"`
	LibraryID         string                         `json:"library_id"`
	Generation        int64                          `json:"generation"`
	LifecycleState    sourcemutation.LifecycleState  `json:"lifecycle_state"`
	Editable          bool                           `json:"editable"`
	AllowedOperations []sourcemutation.Operation     `json:"allowed_operations"`
	ActiveMutation    *sourceMutationBrowserMutation `json:"active_mutation,omitempty"`
	History           []sourceMutationBrowserHistory `json:"history"`
	Replayed          bool                           `json:"replayed,omitempty"`
}

type sourceMutationBrowserMutation struct {
	MutationID          string                   `json:"mutation_id"`
	Operation           sourcemutation.Operation `json:"operation"`
	ExecutionGeneration int64                    `json:"execution_generation"`
	CreatedAt           time.Time                `json:"created_at"`
}

type sourceMutationBrowserHistory struct {
	LifecycleEventID string                        `json:"lifecycle_event_id"`
	MutationID       string                        `json:"mutation_id"`
	Operation        sourcemutation.Operation      `json:"operation"`
	Transition       string                        `json:"transition"`
	State            sourcemutation.LifecycleState `json:"state"`
	FailureCode      string                        `json:"failure_code,omitempty"`
	CreatedAt        time.Time                     `json:"created_at"`
	CreatedBy        string                        `json:"created_by"`
}

func projectSourceMutationStatus(status sourcemutation.Status) sourceMutationBrowserStatus {
	projected := sourceMutationBrowserStatus{
		AssetID: status.AssetID, CurrentRevisionID: status.CurrentRevisionID, LibraryID: status.LibraryID,
		Generation: status.Generation, LifecycleState: status.LifecycleState, Editable: status.Editable,
		AllowedOperations: append([]sourcemutation.Operation{}, status.AllowedOperations...),
		History:           make([]sourceMutationBrowserHistory, len(status.History)), Replayed: status.Replayed,
	}
	if status.ActiveMutation != nil {
		projected.ActiveMutation = &sourceMutationBrowserMutation{
			MutationID: status.ActiveMutation.MutationID, Operation: status.ActiveMutation.Operation,
			ExecutionGeneration: status.ActiveMutation.ExecutionGeneration, CreatedAt: status.ActiveMutation.CreatedAt,
		}
	}
	for index, history := range status.History {
		projected.History[index] = sourceMutationBrowserHistory{
			LifecycleEventID: history.LifecycleEventID, MutationID: history.MutationID,
			Operation: history.Operation, Transition: history.Transition, State: history.State,
			FailureCode: projectSourceMutationFailureCode(history.FailureCode),
			CreatedAt:   history.CreatedAt, CreatedBy: history.CreatedBy,
		}
	}
	return projected
}

func projectSourceMutationFailureCode(code string) string {
	switch code {
	case "source.authority_lost", "source.execution_failed", "source.cancelled",
		"source.refused", "source.busy", "source.outcome_unknown":
		return code
	}
	return ""
}

func sourceMutationActor(session identity.Session, request *http.Request) sourcemutation.Actor {
	return sourcemutation.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func sourceMutationBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func oneSourceMutationIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func decodeSourceMutationInput(writer http.ResponseWriter, request *http.Request) (sourcemutation.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return sourcemutation.Input{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSourceMutationCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeSourceMutationInputError(writer, request)
		return sourcemutation.Input{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 3 {
		writeSourceMutationInputError(writer, request)
		return sourcemutation.Input{}, false
	}
	expectedRevisionID, ok := decodeExactJSONString(fields["expected_revision_id"])
	if !ok || !galleryUUIDPattern.MatchString(strings.ToLower(expectedRevisionID)) {
		writeSourceMutationInputError(writer, request)
		return sourcemutation.Input{}, false
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 0 {
		writeSourceMutationInputError(writer, request)
		return sourcemutation.Input{}, false
	}
	operation, ok := decodeExactJSONString(fields["operation"])
	if !ok || (operation != "trash" && operation != "restore") {
		writeSourceMutationInputError(writer, request)
		return sourcemutation.Input{}, false
	}
	return sourcemutation.Input{
		ExpectedRevisionID: strings.ToLower(expectedRevisionID), ExpectedGeneration: expectedGeneration,
		Operation: sourcemutation.Operation(operation),
	}, true
}

func writeSourceMutationInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_source_mutation_input", "the source mutation request is invalid")
}

func writeSourceMutationServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, sourcemutation.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "source_mutation_not_found", "the gallery asset was not found")
	case errors.Is(err, sourcemutation.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "source_mutation_forbidden", "the source mutation is not permitted")
	case errors.Is(err, sourcemutation.ErrUnsupported):
		writeError(writer, request, http.StatusForbidden, "source_mutation_unsupported", "source mutation is not supported for this asset")
	case errors.Is(err, sourcemutation.ErrInvalidInput):
		writeSourceMutationInputError(writer, request)
	case errors.Is(err, sourcemutation.ErrGeneration), errors.Is(err, sourcemutation.ErrRevision), errors.Is(err, sourcemutation.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "source_mutation_conflict", "the source mutation changed; reload its status")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "source_mutation_failed", "the source mutation could not be completed")
	}
}
