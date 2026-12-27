package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const (
	// Captions may contain 1000 UTF-8 runes. Keep the envelope bounded while
	// leaving room for JSON escaping and the required UUID/generation fields.
	maximumAlbumCommandBodyBytes = 8192
	albumProjectionHeader        = "X-Carlina-Album-Projection"
)

// albumProjection is deliberately a request-local negotiation result. The
// albums.Service interface remains the compatibility/default v1 surface; the
// optional projection services are called only for their exact, negotiated
// projection headers.
type albumProjection uint8

const (
	albumProjectionV1 albumProjection = 1
	albumProjectionV2 albumProjection = 2
	albumProjectionV3 albumProjection = 3
)

func albumCoverProjectionAvailable(service albums.Service) bool {
	if service == nil {
		return false
	}
	_, ok := service.(albums.CoverProjectionService)
	return ok
}

func albumCaptionProjectionAvailable(service albums.Service) bool {
	if service == nil {
		return false
	}
	_, ok := service.(albums.CaptionProjectionService)
	return ok
}

func albumCaptionAndCoverProjectionAvailable(service albums.Service) bool {
	return albumCoverProjectionAvailable(service) && albumCaptionProjectionAvailable(service)
}

func registerAlbumRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/albums", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !albumQueryBodylessRequest(request) {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		libraryID, ok := normalizeAlbumPathID(writer, request, "libraryID")
		if !ok {
			return
		}
		projection, ok := parseAlbumProjection(writer, request)
		if !ok {
			return
		}
		cursor, limit, ok := parseAlbumPageQuery(writer, request)
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		actor := albumActor(session, request)
		var page albums.AlbumPage
		var err error
		coverProjection := false
		if projection >= albumProjectionV2 {
			if projected, available := dependencies.Albums.(albums.CoverProjectionService); available {
				coverProjection = true
				page, err = projected.ListWithCovers(request.Context(), actor, libraryID, cursor, limit)
			} else {
				// Cover is optional during a rolling upgrade; retain the base
				// album list if the service predates the v2 projection seam.
				page, err = dependencies.Albums.List(request.Context(), actor, libraryID, cursor, limit)
			}
		} else {
			page, err = dependencies.Albums.List(request.Context(), actor, libraryID, cursor, limit)
		}
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "list albums", err, false)
			return
		}
		if !coverProjection {
			page = withoutAlbumCovers(page)
		}
		if page.Albums == nil {
			page.Albums = []albums.Album{}
		}
		writeJSON(writer, http.StatusOK, page)
	})

	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/albums/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		libraryID, ok := normalizeAlbumPathID(writer, request, "libraryID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneAlbumIdempotencyKey(request)
		if !ok {
			writeAlbumInputError(writer, request)
			return
		}
		input, ok := decodeAlbumCommandInput(writer, request, true)
		if !ok {
			return
		}
		if input.LibraryID != "" && input.LibraryID != libraryID {
			writeAlbumInputError(writer, request)
			return
		}
		if input.AlbumID != "" {
			writeAlbumInputError(writer, request)
			return
		}
		input.LibraryID = libraryID
		input.AlbumID = ""
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.Albums.Apply(request.Context(), albumActor(session, request), input)
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "create album", err, false)
			return
		}
		status = withoutAlbumLegacyStatus(status)
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/albums/{albumID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !albumBodylessRequest(request) {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		albumID, ok := normalizeAlbumPathID(writer, request, "albumID")
		if !ok {
			return
		}
		projection, ok := parseAlbumProjection(writer, request)
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		actor := albumActor(session, request)
		var status albums.Status
		var err error
		coverProjection := false
		captionProjection := albumCaptionProjectionAvailable(dependencies.Albums)
		if projection >= albumProjectionV2 {
			if projected, available := dependencies.Albums.(albums.CoverProjectionService); available {
				coverProjection = true
				status, err = projected.StatusWithCover(request.Context(), actor, albumID)
			} else {
				// A newer client may negotiate v2 against an older service during a
				// rolling upgrade. Cover is optional, so retain the safe base
				// response rather than turning a readable album into an outage.
				status, err = dependencies.Albums.Status(request.Context(), actor, albumID)
			}
		} else {
			status, err = dependencies.Albums.Status(request.Context(), actor, albumID)
		}
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "read album", err, true)
			return
		}
		if !coverProjection {
			status.Album.Cover = nil
		}
		switch projection {
		case albumProjectionV1:
			status = withoutAlbumLegacyStatus(status)
		case albumProjectionV2:
			status = withoutAlbumCaptionHistory(status)
		case albumProjectionV3:
			if !captionProjection {
				// A v3 caller against a cover-only rolling-upgrade service gets
				// the closest safe v2 history shape.
				status = withoutAlbumCaptionHistory(status)
			}
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/albums/{albumID}/items", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !albumQueryBodylessRequest(request) {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		albumID, ok := normalizeAlbumPathID(writer, request, "albumID")
		if !ok {
			return
		}
		projection, ok := parseAlbumProjection(writer, request)
		if !ok {
			return
		}
		cursor, limit, ok := parseAlbumPageQuery(writer, request)
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		actor := albumActor(session, request)
		var page albums.ItemPage
		var err error
		captionProjection := false
		if projection == albumProjectionV3 {
			if projected, available := dependencies.Albums.(albums.CaptionProjectionService); available {
				captionProjection = true
				page, err = projected.ItemsWithCaptions(request.Context(), actor, albumID, cursor, limit)
			} else {
				// Caption projection is optional during a rolling upgrade. Fall
				// back to the closest safe predecessor instead of failing a
				// readable album item request.
				page, err = dependencies.Albums.Items(request.Context(), actor, albumID, cursor, limit)
			}
		} else {
			page, err = dependencies.Albums.Items(request.Context(), actor, albumID, cursor, limit)
		}
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "list album items", err, true)
			return
		}
		page.Album.Cover = nil
		if !captionProjection {
			page = withoutAlbumCaptions(page)
		}
		writeJSON(writer, http.StatusOK, page)
	})

	mux.HandleFunc("GET /api/v1/albums/{albumID}/items/{assetID}/caption", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !albumBodylessRequest(request) {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "caption_unavailable", "caption projection is not configured")
			return
		}
		albumID, ok := normalizeAlbumPathID(writer, request, "albumID")
		if !ok {
			return
		}
		assetID, ok := normalizeAlbumPathID(writer, request, "assetID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		projected, available := dependencies.Albums.(albums.CaptionProjectionService)
		if !available {
			writeError(writer, request, http.StatusServiceUnavailable, "caption_unavailable", "caption projection is not configured")
			return
		}
		status, err := projected.CaptionStatus(request.Context(), albumActor(session, request), albumID, assetID)
		if err != nil {
			writeAlbumCaptionServiceError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("POST /api/v1/albums/{albumID}/commands", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		albumID, ok := normalizeAlbumPathID(writer, request, "albumID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneAlbumIdempotencyKey(request)
		if !ok {
			writeAlbumInputError(writer, request)
			return
		}
		input, ok := decodeAlbumCommandInput(writer, request, false)
		if !ok {
			return
		}
		if input.AlbumID != "" && input.AlbumID != albumID {
			writeAlbumInputError(writer, request)
			return
		}
		input.AlbumID = albumID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.Albums.Apply(request.Context(), albumActor(session, request), input)
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "apply album command", err, false)
			return
		}
		status = withoutAlbumLegacyStatus(status)
		writeJSON(writer, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/albums", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !albumBodylessRequest(request) {
			writeAlbumInputError(writer, request)
			return
		}
		if dependencies.Albums == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "albums_unavailable", "albums are not configured")
			return
		}
		assetID, ok := normalizeAlbumPathID(writer, request, "assetID")
		if !ok {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		memberships, err := dependencies.Albums.AssetMemberships(request.Context(), albumActor(session, request), assetID)
		if err != nil {
			writeAlbumServiceError(writer, request, dependencies, "read asset albums", err, true)
			return
		}
		if memberships == nil {
			memberships = []albums.AssetMembership{}
		}
		writeJSON(writer, http.StatusOK, memberships)
	})
}

func albumActor(session identity.Session, request *http.Request) albums.Actor {
	return albums.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func albumBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func albumQueryBodylessRequest(request *http.Request) bool {
	return request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func oneAlbumIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func normalizeAlbumPathID(writer http.ResponseWriter, request *http.Request, name string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(request.PathValue(name)))
	if !galleryUUIDPattern.MatchString(value) {
		writeAlbumInputError(writer, request)
		return "", false
	}
	return value, true
}

func parseAlbumPageQuery(writer http.ResponseWriter, request *http.Request) (string, int, bool) {
	values := request.URL.Query()
	for key := range values {
		if key != "cursor" && key != "limit" {
			writeAlbumInputError(writer, request)
			return "", 0, false
		}
	}
	cursor := ""
	if raw, present := values["cursor"]; present {
		if len(raw) != 1 || strings.TrimSpace(raw[0]) == "" {
			writeAlbumInputError(writer, request)
			return "", 0, false
		}
		cursor = strings.TrimSpace(raw[0])
	}
	limit := 100
	if raw, present := values["limit"]; present {
		if len(raw) != 1 {
			writeAlbumInputError(writer, request)
			return "", 0, false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(raw[0]))
		if err != nil || parsed < 1 || parsed > 200 {
			writeAlbumInputError(writer, request)
			return "", 0, false
		}
		limit = parsed
	}
	return cursor, limit, true
}

func decodeAlbumCommandInput(writer http.ResponseWriter, request *http.Request, createRoute bool) (albums.Input, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return albums.Input{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumAlbumCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok {
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	operationValue, ok := decodeExactJSONString(fields["operation"])
	if !ok {
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	input := albums.Input{Operation: albums.Operation(operationValue)}
	readOptionalID := func(name string) (string, bool) {
		value, valid := decodeExactJSONString(fields[name])
		if !valid {
			return "", false
		}
		value = strings.ToLower(strings.TrimSpace(value))
		return value, galleryUUIDPattern.MatchString(value)
	}
	if _, present := fields["library_id"]; present {
		if !createRoute {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
		input.LibraryID, ok = readOptionalID("library_id")
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	if _, present := fields["album_id"]; present {
		input.AlbumID, ok = readOptionalID("album_id")
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	if raw, present := fields["expected_generation"]; present {
		input.ExpectedGeneration, ok = decodeExactInt64(raw)
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	} else {
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	if input.ExpectedGeneration < 0 || (createRoute && input.ExpectedGeneration != 0) || (!createRoute && input.ExpectedGeneration < 1) {
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	expectedCaptionGenerationPresent := false
	if raw, present := fields["expected_caption_generation"]; present {
		expectedCaptionGenerationPresent = true
		input.ExpectedCaptionGeneration, ok = decodeExactInt64(raw)
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	if raw, present := fields["name"]; present {
		input.Name, ok = decodeExactJSONString(raw)
		if !ok || strings.TrimSpace(input.Name) == "" {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	if _, present := fields["asset_id"]; present {
		input.AssetID, ok = readOptionalID("asset_id")
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	if _, present := fields["revision_id"]; present {
		input.RevisionID, ok = readOptionalID("revision_id")
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	captionPresent := false
	if raw, present := fields["caption"]; present {
		captionPresent = true
		input.Caption, ok = decodeExactJSONString(raw)
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	restoreCaptionRevisionPresent := false
	if _, present := fields["restore_caption_revision_id"]; present {
		restoreCaptionRevisionPresent = true
		input.RestoreCaptionRevisionID, ok = readOptionalID("restore_caption_revision_id")
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}
	beforeOrdinalPresent := false
	if raw, present := fields["before_ordinal"]; present {
		beforeOrdinalPresent = true
		input.BeforeOrdinal, ok = decodeSafePositiveInt64(raw)
		if !ok {
			writeAlbumInputError(writer, request)
			return albums.Input{}, false
		}
	}

	allowed := map[string]bool{
		"operation": true, "expected_generation": true, "album_id": true,
	}
	if createRoute {
		allowed["library_id"] = true
	}
	switch input.Operation {
	case albums.Create:
		if !createRoute {
			ok = false
		}
		allowed["name"] = true
		if input.Name == "" {
			ok = false
		}
	case albums.Rename:
		if createRoute || input.Name == "" {
			ok = false
		}
		allowed["name"] = true
	case albums.Archive, albums.Reactivate:
		if createRoute {
			ok = false
		}
	case albums.Add, albums.Remove:
		if createRoute || input.AssetID == "" || input.RevisionID == "" {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"] = true, true
	case albums.SetCover:
		if createRoute || input.AssetID == "" || input.RevisionID == "" {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"] = true, true
	case albums.ClearCover:
		if createRoute {
			ok = false
		}
	case albums.SetCaption:
		if createRoute || input.AssetID == "" || input.RevisionID == "" || !expectedCaptionGenerationPresent || input.ExpectedCaptionGeneration < 0 || !captionPresent {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"] = true, true
		allowed["expected_caption_generation"], allowed["caption"] = true, true
	case albums.ClearCaption:
		if createRoute || input.AssetID == "" || input.RevisionID == "" || !expectedCaptionGenerationPresent || input.ExpectedCaptionGeneration < 1 || captionPresent || restoreCaptionRevisionPresent {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"] = true, true
		allowed["expected_caption_generation"] = true
	case albums.RestoreCaption:
		if createRoute || input.AssetID == "" || input.RevisionID == "" || !expectedCaptionGenerationPresent || input.ExpectedCaptionGeneration < 1 || captionPresent || !restoreCaptionRevisionPresent {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"] = true, true
		allowed["expected_caption_generation"], allowed["restore_caption_revision_id"] = true, true
	case albums.MoveMember:
		if createRoute || input.AssetID == "" || input.RevisionID == "" || beforeOrdinalPresent && input.BeforeOrdinal < 1 {
			ok = false
		}
		allowed["asset_id"], allowed["revision_id"], allowed["before_ordinal"] = true, true, true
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
		writeAlbumInputError(writer, request)
		return albums.Input{}, false
	}
	return input, true
}

// decodeSafePositiveInt64 accepts the JSON integer range that can round-trip
// through browser JavaScript without losing ordinal precision. Zero means
// "append" when before_ordinal is absent, so an explicitly supplied zero is
// rejected by keeping this parser strictly positive.
func decodeSafePositiveInt64(raw json.RawMessage) (int64, bool) {
	value, ok := decodeExactInt64(raw)
	return value, ok && value > 0 && value <= 9007199254740991
}

func parseAlbumProjection(writer http.ResponseWriter, request *http.Request) (albumProjection, bool) {
	values := request.Header.Values(albumProjectionHeader)
	if len(values) == 0 {
		return albumProjectionV1, true
	}
	// Negotiation is deliberately closed. A repeated header is ambiguous even
	// when both values happen to match, and whitespace/unknown values must not
	// silently turn a caller's request into an older response.
	if len(values) != 1 {
		writeAlbumInputError(writer, request)
		return 0, false
	}
	switch values[0] {
	case "1":
		return albumProjectionV1, true
	case "2":
		return albumProjectionV2, true
	case "3":
		return albumProjectionV3, true
	default:
		writeAlbumInputError(writer, request)
		return 0, false
	}
}

func withoutAlbumCovers(page albums.AlbumPage) albums.AlbumPage {
	for index := range page.Albums {
		page.Albums[index].Cover = nil
	}
	return page
}

// withoutAlbumLegacyStatus preserves the schema-36 status and command wire
// contract. Legacy clients know only the original operation vocabulary and
// must not receive cover/caption history rows introduced by later schemas.
func withoutAlbumLegacyStatus(status albums.Status) albums.Status {
	status.Album.Cover = nil
	if len(status.History) == 0 {
		return status
	}
	filtered := make([]albums.History, 0, len(status.History))
	for _, entry := range status.History {
		if entry.Operation == albums.SetCover || entry.Operation == albums.ClearCover || captionOperation(entry.Operation) || moveOperation(entry.Operation) {
			continue
		}
		filtered = append(filtered, entry)
	}
	status.History = filtered
	return status
}

// withoutAlbumCaptionHistory preserves the schema-38 cover projection while
// hiding the schema-39 caption operation vocabulary.
func withoutAlbumCaptionHistory(status albums.Status) albums.Status {
	if len(status.History) == 0 {
		return status
	}
	filtered := make([]albums.History, 0, len(status.History))
	for _, entry := range status.History {
		if captionOperation(entry.Operation) || moveOperation(entry.Operation) {
			continue
		}
		filtered = append(filtered, entry)
	}
	status.History = filtered
	return status
}

func withoutAlbumCaptions(page albums.ItemPage) albums.ItemPage {
	for index := range page.Items {
		page.Items[index].Caption = nil
	}
	return page
}

func captionOperation(operation albums.Operation) bool {
	return operation == albums.SetCaption || operation == albums.ClearCaption || operation == albums.RestoreCaption
}

func moveOperation(operation albums.Operation) bool {
	return operation == albums.MoveMember
}

func writeAlbumInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_album_input", "the album request is invalid")
}

func writeAlbumServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error, hideAccess bool) {
	switch {
	case errors.Is(err, albums.ErrInvalidInput):
		writeAlbumInputError(writer, request)
	case errors.Is(err, albums.ErrCursor):
		writeError(writer, request, http.StatusBadRequest, "invalid_album_cursor", "the album cursor is invalid or stale")
	case errors.Is(err, albums.ErrGeneration), errors.Is(err, albums.ErrRevision), errors.Is(err, albums.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "album_conflict", "the album changed; reload its status")
	case errors.Is(err, albums.ErrAccessDenied):
		if hideAccess {
			writeError(writer, request, http.StatusNotFound, "album_not_found", "the album was not found")
		} else {
			writeError(writer, request, http.StatusForbidden, "albums_forbidden", "the album operation is not permitted")
		}
	case errors.Is(err, albums.ErrNotFound):
		if hideAccess {
			writeError(writer, request, http.StatusNotFound, "album_not_found", "the album was not found")
		} else {
			writeError(writer, request, http.StatusNotFound, "album_not_found", "the album target was not found")
		}
	default:
		// Domain errors are deliberately not serialized or logged verbatim: a
		// lower layer must never turn a source path or provider detail into an
		// album API observation.
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "albums_failed", "the album request could not be completed")
	}
}

func writeAlbumCaptionServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, albums.ErrAccessDenied), errors.Is(err, albums.ErrNotFound):
		// Album and member authorization are intentionally indistinguishable.
		writeError(writer, request, http.StatusNotFound, "album_not_found", "the album item was not found")
	case errors.Is(err, albums.ErrInvalidInput):
		writeAlbumInputError(writer, request)
	default:
		dependencies.Logger.Error("read album caption", "request_id", requestID(request), "error_class", "service_failure")
		writeError(writer, request, http.StatusInternalServerError, "albums_failed", "the album request could not be completed")
	}
}
