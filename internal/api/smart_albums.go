package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/smartalbums"
)

const (
	maximumSmartAlbumCommandBodyBytes = 16 * 1024
	maximumSmartAlbumFilenameTerms    = 4
	maximumSmartAlbumTagNodeIDs       = 8
	maximumSmartAlbumTermRunes        = 64
)

func smartAlbumItemsAvailable(service smartalbums.Service) bool {
	if service == nil {
		return false
	}
	_, available := service.(smartalbums.ItemService)
	return available
}

// registerSmartAlbumRoutes is the browser-facing adapter for the versioned
// smart-album definition service. Evaluation and authorization remain in the
// service; this layer only binds safe path/session witnesses and enforces the
// closed request vocabulary.
func registerSmartAlbumRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/smart-albums", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !smartAlbumQueryBodylessRequest(request) {
			writeSmartAlbumInputError(writer, request)
			return
		}
		if dependencies.SmartAlbums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "smart_albums_unavailable", "smart albums are not configured")
			return
		}
		libraryID, ok := normalizeSmartAlbumPathID(writer, request, "libraryID")
		if !ok {
			return
		}
		cursor, limit, ok := parseSmartAlbumPageQuery(writer, request)
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		page, err := dependencies.SmartAlbums.List(request.Context(), smartAlbumActor(session, request), libraryID, cursor, limit)
		if err != nil {
			writeSmartAlbumServiceError(writer, request, dependencies, "list smart albums", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, projectSmartAlbumPage(page))
	})

	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/smart-albums/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSmartAlbumInputError(writer, request)
			return
		}
		if dependencies.SmartAlbums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "smart_albums_unavailable", "smart albums are not configured")
			return
		}
		libraryID, ok := normalizeSmartAlbumPathID(writer, request, "libraryID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneSmartAlbumIdempotencyKey(request)
		if !ok {
			writeSmartAlbumInputError(writer, request)
			return
		}
		input, ok := decodeSmartAlbumCommandInput(writer, request, true)
		if !ok {
			return
		}
		input.LibraryID = libraryID
		input.SmartAlbumID = ""
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.SmartAlbums.Apply(request.Context(), smartAlbumActor(session, request), input)
		if err != nil {
			writeSmartAlbumServiceError(writer, request, dependencies, "create smart album", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, projectSmartAlbumStatus(status))
	})

	mux.HandleFunc("GET /api/v1/smart-albums/{smartAlbumID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !smartAlbumBodylessRequest(request) {
			writeSmartAlbumInputError(writer, request)
			return
		}
		if dependencies.SmartAlbums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "smart_albums_unavailable", "smart albums are not configured")
			return
		}
		smartAlbumID, ok := normalizeSmartAlbumPathID(writer, request, "smartAlbumID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		status, err := dependencies.SmartAlbums.Status(request.Context(), smartAlbumActor(session, request), smartAlbumID)
		if err != nil {
			writeSmartAlbumServiceError(writer, request, dependencies, "read smart album", err, true)
			return
		}
		writeJSON(writer, http.StatusOK, projectSmartAlbumStatus(status))
	})

	mux.HandleFunc("GET /api/v1/smart-albums/{smartAlbumID}/items", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !smartAlbumQueryBodylessRequest(request) {
			writeSmartAlbumInputError(writer, request)
			return
		}
		itemService, available := dependencies.SmartAlbums.(smartalbums.ItemService)
		if dependencies.SmartAlbums == nil || !available {
			writeError(writer, request, http.StatusServiceUnavailable, "smart_album_items_unavailable", "smart album items are not configured")
			return
		}
		smartAlbumID, ok := normalizeSmartAlbumPathID(writer, request, "smartAlbumID")
		if !ok {
			return
		}
		cursor, limit, ok := parseSmartAlbumPageQuery(writer, request)
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		page, err := itemService.Items(request.Context(), smartAlbumActor(session, request), smartAlbumID, cursor, limit)
		if err != nil {
			writeSmartAlbumServiceError(writer, request, dependencies, "list smart album items", err, true)
			return
		}
		writeJSON(writer, http.StatusOK, projectSmartAlbumItemPage(page))
	})

	mux.HandleFunc("POST /api/v1/smart-albums/{smartAlbumID}/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeSmartAlbumInputError(writer, request)
			return
		}
		if dependencies.SmartAlbums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "smart_albums_unavailable", "smart albums are not configured")
			return
		}
		smartAlbumID, ok := normalizeSmartAlbumPathID(writer, request, "smartAlbumID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneSmartAlbumIdempotencyKey(request)
		if !ok {
			writeSmartAlbumInputError(writer, request)
			return
		}
		input, ok := decodeSmartAlbumCommandInput(writer, request, false)
		if !ok {
			return
		}
		input.LibraryID = ""
		input.SmartAlbumID = smartAlbumID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.SmartAlbums.Apply(request.Context(), smartAlbumActor(session, request), input)
		if err != nil {
			writeSmartAlbumServiceError(writer, request, dependencies, "apply smart album command", err, false)
			return
		}
		writeJSON(writer, http.StatusOK, projectSmartAlbumStatus(status))
	})
}

func smartAlbumActor(session identity.Session, request *http.Request) smartalbums.Actor {
	return smartalbums.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func smartAlbumBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func smartAlbumQueryBodylessRequest(request *http.Request) bool {
	return request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func oneSmartAlbumIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func normalizeSmartAlbumPathID(writer http.ResponseWriter, request *http.Request, name string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(request.PathValue(name)))
	if !galleryUUIDPattern.MatchString(value) {
		writeSmartAlbumInputError(writer, request)
		return "", false
	}
	return value, true
}

func parseSmartAlbumPageQuery(writer http.ResponseWriter, request *http.Request) (string, int, bool) {
	values := request.URL.Query()
	for key := range values {
		if key != "cursor" && key != "limit" {
			writeSmartAlbumInputError(writer, request)
			return "", 0, false
		}
	}
	cursor := ""
	if raw, present := values["cursor"]; present {
		if len(raw) != 1 || strings.TrimSpace(raw[0]) == "" {
			writeSmartAlbumInputError(writer, request)
			return "", 0, false
		}
		cursor = strings.TrimSpace(raw[0])
	}
	limit := 100
	if raw, present := values["limit"]; present {
		if len(raw) != 1 {
			writeSmartAlbumInputError(writer, request)
			return "", 0, false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(raw[0]))
		if err != nil || parsed < 1 || parsed > 200 {
			writeSmartAlbumInputError(writer, request)
			return "", 0, false
		}
		limit = parsed
	}
	return cursor, limit, true
}

func decodeSmartAlbumCommandInput(writer http.ResponseWriter, request *http.Request, createRoute bool) (smartalbums.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return smartalbums.Input{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSmartAlbumCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	if _, present := fields["library_id"]; present {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	if _, present := fields["smart_album_id"]; present {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	if _, present := fields["idempotency_key"]; present {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	operationValue, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	expectedGeneration, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || expectedGeneration < 0 || (createRoute && expectedGeneration != 0) || (!createRoute && expectedGeneration < 1) {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	input := smartalbums.Input{ExpectedGeneration: expectedGeneration, Operation: smartalbums.Operation(operationValue)}
	allowed := map[string]bool{"operation": true, "expected_generation": true}

	if raw, present := fields["name"]; present {
		input.Name, ok = decodeExactJSONString(raw)
		if !ok || strings.TrimSpace(input.Name) == "" || len([]rune(input.Name)) > 160 || strings.TrimSpace(input.Name) != input.Name {
			writeSmartAlbumInputError(writer, request)
			return smartalbums.Input{}, false
		}
		allowed["name"] = true
	}
	if raw, present := fields["expression"]; present {
		input.Expression, ok = decodeSmartAlbumExpression(raw)
		if !ok {
			writeSmartAlbumInputError(writer, request)
			return smartalbums.Input{}, false
		}
		allowed["expression"] = true
	}
	if raw, present := fields["restore_revision_id"]; present {
		input.RestoreRevisionID, ok = decodeSmartAlbumUUID(raw)
		if !ok {
			writeSmartAlbumInputError(writer, request)
			return smartalbums.Input{}, false
		}
		allowed["restore_revision_id"] = true
	}

	switch input.Operation {
	case smartalbums.Create:
		if !createRoute || input.Name == "" || !hasSmartAlbumField(fields, "expression") || hasSmartAlbumField(fields, "restore_revision_id") {
			ok = false
		}
	case smartalbums.Rename:
		if createRoute || input.Name == "" || hasSmartAlbumField(fields, "expression") || hasSmartAlbumField(fields, "restore_revision_id") {
			ok = false
		}
	case smartalbums.UpdateExpression:
		if createRoute || !hasSmartAlbumField(fields, "expression") || hasSmartAlbumField(fields, "name") || hasSmartAlbumField(fields, "restore_revision_id") {
			ok = false
		}
	case smartalbums.Archive, smartalbums.Reactivate:
		if createRoute || hasSmartAlbumField(fields, "name") || hasSmartAlbumField(fields, "expression") || hasSmartAlbumField(fields, "restore_revision_id") {
			ok = false
		}
	case smartalbums.RestoreExpression:
		if createRoute || !hasSmartAlbumField(fields, "restore_revision_id") || hasSmartAlbumField(fields, "name") || hasSmartAlbumField(fields, "expression") {
			ok = false
		}
	default:
		ok = false
	}
	for name := range fields {
		if !allowed[name] {
			ok = false
			break
		}
	}
	if !ok {
		writeSmartAlbumInputError(writer, request)
		return smartalbums.Input{}, false
	}
	return input, true
}

func hasSmartAlbumField(fields map[string]json.RawMessage, name string) bool {
	_, ok := fields[name]
	return ok
}

func decodeSmartAlbumExpression(raw json.RawMessage) (smartalbums.Expression, bool) {
	fields, ok := decodeExactJSONObject(raw)
	if !ok || len(fields) == 0 {
		return smartalbums.Expression{}, false
	}
	allowed := map[string]bool{
		"filename_terms": true, "capture_after": true, "capture_before": true,
		"exact_tag_node_ids": true, "tag_branch_node_ids": true, "static_album_id": true, "sort": true,
	}
	for name := range fields {
		if !allowed[name] {
			return smartalbums.Expression{}, false
		}
	}
	var expression smartalbums.Expression
	if raw, present := fields["filename_terms"]; present {
		values, valid := decodeExactJSONStringArray(raw)
		if !valid || len(values) > maximumSmartAlbumFilenameTerms {
			return smartalbums.Expression{}, false
		}
		for _, value := range values {
			if !validSmartAlbumTerm(value) {
				return smartalbums.Expression{}, false
			}
		}
		expression.FilenameTerms = values
	}
	if raw, present := fields["capture_after"]; present {
		value, valid := decodeSmartAlbumTimestamp(raw)
		if !valid {
			return smartalbums.Expression{}, false
		}
		expression.CaptureAfter = &value
	}
	if raw, present := fields["capture_before"]; present {
		value, valid := decodeSmartAlbumTimestamp(raw)
		if !valid {
			return smartalbums.Expression{}, false
		}
		expression.CaptureBefore = &value
	}
	if raw, present := fields["exact_tag_node_ids"]; present {
		values, valid := decodeSmartAlbumUUIDArray(raw)
		if !valid {
			return smartalbums.Expression{}, false
		}
		expression.ExactTagNodeIDs = values
	}
	if raw, present := fields["tag_branch_node_ids"]; present {
		values, valid := decodeSmartAlbumUUIDArray(raw)
		if !valid {
			return smartalbums.Expression{}, false
		}
		expression.TagBranchNodeIDs = values
	}
	if raw, present := fields["static_album_id"]; present {
		value, valid := decodeSmartAlbumUUID(raw)
		if !valid {
			return smartalbums.Expression{}, false
		}
		expression.StaticAlbumID = value
	}
	if raw, present := fields["sort"]; present {
		value, valid := decodeExactJSONString(raw)
		if !valid || !validSmartAlbumSort(smartalbums.Sort(value)) {
			return smartalbums.Expression{}, false
		}
		expression.Sort = smartalbums.Sort(value)
	}
	return expression, true
}

func decodeSmartAlbumUUID(raw json.RawMessage) (string, bool) {
	value, ok := decodeExactJSONString(raw)
	if !ok {
		return "", false
	}
	value = strings.ToLower(strings.TrimSpace(value))
	return value, galleryUUIDPattern.MatchString(value)
}

func decodeSmartAlbumUUIDArray(raw json.RawMessage) ([]string, bool) {
	values, ok := decodeExactJSONStringArray(raw)
	if !ok || len(values) > maximumSmartAlbumTagNodeIDs {
		return nil, false
	}
	for index, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if !galleryUUIDPattern.MatchString(value) {
			return nil, false
		}
		values[index] = value
	}
	return values, true
}

func decodeSmartAlbumTimestamp(raw json.RawMessage) (time.Time, bool) {
	value, ok := decodeExactJSONString(raw)
	if !ok {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	canonical := parsed.UTC()
	if canonical.Nanosecond()%int(time.Millisecond) != 0 {
		return time.Time{}, false
	}
	// The browser's canonical URL/input form keeps exactly three fractional
	// digits (`.000Z` for a whole second), while encoding/json and Go's
	// RFC3339Nano formatter omit zero fractional digits (`Z`). Accept those two
	// equivalent UTC spellings only; offsets and other non-canonical spellings
	// remain rejected at the HTTP boundary.
	if value != canonical.Format(time.RFC3339Nano) && value != canonical.Format("2006-01-02T15:04:05.000Z") {
		return time.Time{}, false
	}
	return canonical, true
}

func validSmartAlbumTerm(value string) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) == value && value != "" &&
		strings.IndexFunc(value, unicode.IsControl) < 0 && len([]rune(value)) <= maximumSmartAlbumTermRunes && len(strings.Fields(value)) == 1
}

func validSmartAlbumSort(value smartalbums.Sort) bool {
	switch value {
	case smartalbums.SortCaptureNewest, smartalbums.SortCaptureOldest, smartalbums.SortImportNewest,
		smartalbums.SortImportOldest, smartalbums.SortFilenameAscending:
		return true
	default:
		return false
	}
}

func writeSmartAlbumInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_smart_album_input", "the smart album request is invalid")
}

func writeSmartAlbumServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error, hideAccess bool) {
	switch {
	case errors.Is(err, smartalbums.ErrInvalidInput):
		writeSmartAlbumInputError(writer, request)
	case errors.Is(err, smartalbums.ErrCursor):
		writeError(writer, request, http.StatusBadRequest, "invalid_smart_album_cursor", "the smart album cursor is invalid or stale")
	case errors.Is(err, smartalbums.ErrGeneration), errors.Is(err, smartalbums.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "smart_album_conflict", "the smart album changed; reload its status")
	case errors.Is(err, smartalbums.ErrAccessDenied):
		if hideAccess {
			writeError(writer, request, http.StatusNotFound, "smart_album_not_found", "the smart album was not found")
		} else {
			writeError(writer, request, http.StatusForbidden, "smart_albums_forbidden", "the smart album operation is not permitted")
		}
	case errors.Is(err, smartalbums.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "smart_album_not_found", "the smart album was not found")
	default:
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "smart_albums_failed", "the smart album request could not be completed")
	}
}

type smartAlbumExpressionResponse struct {
	FilenameTerms    []string         `json:"filename_terms,omitempty"`
	CaptureAfter     *time.Time       `json:"capture_after,omitempty"`
	CaptureBefore    *time.Time       `json:"capture_before,omitempty"`
	ExactTagNodeIDs  []string         `json:"exact_tag_node_ids,omitempty"`
	TagBranchNodeIDs []string         `json:"tag_branch_node_ids,omitempty"`
	StaticAlbumID    string           `json:"static_album_id,omitempty"`
	Sort             smartalbums.Sort `json:"sort"`
}

type smartAlbumResponse struct {
	ID             string                       `json:"id"`
	LibraryID      string                       `json:"library_id"`
	Name           string                       `json:"name"`
	Archived       bool                         `json:"archived,omitempty"`
	Generation     int64                        `json:"generation"`
	HeadRevisionID string                       `json:"head_revision_id"`
	Expression     smartAlbumExpressionResponse `json:"expression"`
	CreatedAt      time.Time                    `json:"created_at"`
}

type smartAlbumHistoryResponse struct {
	RevisionID string                       `json:"revision_id"`
	Generation int64                        `json:"generation"`
	Operation  smartalbums.Operation        `json:"operation"`
	Name       string                       `json:"name"`
	Archived   bool                         `json:"archived,omitempty"`
	Expression smartAlbumExpressionResponse `json:"expression"`
	CreatedAt  time.Time                    `json:"created_at"`
	CreatedBy  string                       `json:"created_by"`
}

type smartAlbumStatusResponse struct {
	Album             smartAlbumResponse          `json:"album"`
	LibraryGeneration int64                       `json:"library_generation"`
	History           []smartAlbumHistoryResponse `json:"history"`
	Replayed          bool                        `json:"replayed,omitempty"`
}

type smartAlbumPageResponse struct {
	Albums            []smartAlbumResponse `json:"albums"`
	LibraryGeneration int64                `json:"library_generation"`
	NextCursor        string               `json:"next_cursor,omitempty"`
}

type smartAlbumItemPageResponse struct {
	Album      smartAlbumResponse     `json:"album"`
	Items      []catalog.TimelineItem `json:"items"`
	NextCursor string                 `json:"next_cursor,omitempty"`
}

func projectSmartAlbumExpression(value smartalbums.Expression) smartAlbumExpressionResponse {
	return smartAlbumExpressionResponse{
		FilenameTerms: append([]string(nil), value.FilenameTerms...), CaptureAfter: projectSmartAlbumTime(value.CaptureAfter),
		CaptureBefore: projectSmartAlbumTime(value.CaptureBefore), ExactTagNodeIDs: append([]string(nil), value.ExactTagNodeIDs...),
		TagBranchNodeIDs: append([]string(nil), value.TagBranchNodeIDs...), StaticAlbumID: value.StaticAlbumID, Sort: value.Sort,
	}
}

func projectSmartAlbumTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	projected := value.UTC()
	return &projected
}

func projectSmartAlbum(value smartalbums.SmartAlbum) smartAlbumResponse {
	return smartAlbumResponse{ID: value.ID, LibraryID: value.LibraryID, Name: value.Name, Archived: value.Archived,
		Generation: value.Generation, HeadRevisionID: value.HeadRevisionID, Expression: projectSmartAlbumExpression(value.Expression), CreatedAt: value.CreatedAt.UTC()}
}

func projectSmartAlbumHistory(value smartalbums.History) smartAlbumHistoryResponse {
	return smartAlbumHistoryResponse{RevisionID: value.RevisionID, Generation: value.Generation, Operation: value.Operation,
		Name: value.Name, Archived: value.Archived, Expression: projectSmartAlbumExpression(value.Expression), CreatedAt: value.CreatedAt.UTC(), CreatedBy: value.CreatedBy}
}

func projectSmartAlbumStatus(value smartalbums.Status) smartAlbumStatusResponse {
	projected := smartAlbumStatusResponse{Album: projectSmartAlbum(value.Album), LibraryGeneration: value.LibraryGeneration, Replayed: value.Replayed,
		History: make([]smartAlbumHistoryResponse, len(value.History))}
	for index, history := range value.History {
		projected.History[index] = projectSmartAlbumHistory(history)
	}
	return projected
}

func projectSmartAlbumPage(value smartalbums.Page) smartAlbumPageResponse {
	projected := smartAlbumPageResponse{LibraryGeneration: value.LibraryGeneration, NextCursor: value.NextCursor, Albums: make([]smartAlbumResponse, len(value.Albums))}
	for index, album := range value.Albums {
		projected.Albums[index] = projectSmartAlbum(album)
	}
	return projected
}

func projectSmartAlbumItemPage(value smartalbums.ItemPage) smartAlbumItemPageResponse {
	return smartAlbumItemPageResponse{Album: projectSmartAlbum(value.Album), Items: append([]catalog.TimelineItem(nil), value.Items...), NextCursor: value.NextCursor}
}
