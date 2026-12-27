package catalog

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

var ErrInvalidTimelineQuery = errors.New("timeline query is invalid")

const (
	timelineDateBasisCapture = "capture"
	timelineDateBasisImport  = "import"

	timelineDirectionNewest = "newest"
	timelineDirectionOldest = "oldest"

	timelineSortCaptureNewest     = "capture_newest"
	timelineSortCaptureOldest     = "capture_oldest"
	timelineSortImportNewest      = "import_newest"
	timelineSortImportOldest      = "import_oldest"
	timelineSortFilenameAscending = "filename_ascending"

	timelineSourceManaged       = "managed"
	timelineSourceNextcloudDAV  = "nextcloud_dav"
	timelineSourceLocalReadOnly = "local_readonly"

	timelineLocationPresent = "present"
	timelineLocationAbsent  = "absent"

	timelineItemDateCapture               = "capture"
	timelineItemDateImportFallback        = "import_fallback"
	timelineItemDateImport                = "import"
	timelineCursorVersion                 = 13
	maximumTimelineCursorPayloadLen       = 16_384
	maximumTimelineInternalScopeParts     = 8
	maximumTimelineInternalScopeDomainLen = 64
	maximumTimelineInternalScopePartLen   = 1_024
	maximumTimelineInternalScopeTotalLen  = 4_096
)

// TimelineInternalScope is an opaque cursor-domain binding for trusted
// in-process collection projections. Its components are reduced to a digest
// at construction time; no caller-supplied scope bytes are retained or
// serialized into a response. The zero value is the ordinary Timeline domain.
//
// Callers using TimelineInTransaction must construct this value through
// NewTimelineInternalScope. The method is intentionally separate from the
// public request options so an HTTP/API caller cannot select a cursor domain.
type TimelineInternalScope struct {
	digest string
}

// TimelineLocationResultScope is a trusted, in-process spatial constraint.
// Geometry stays in the database; ordinary TimelineOptions cannot express it.
type TimelineLocationResultScope struct{ resultID string }

// NewTimelineLocationResultScope constructs the narrow Places-only seam.
func NewTimelineLocationResultScope(resultID string) (TimelineLocationResultScope, error) {
	resultID = strings.ToLower(strings.TrimSpace(resultID))
	if !uuidPattern.MatchString(resultID) {
		return TimelineLocationResultScope{}, invalidTimelineQuery("location result scope")
	}
	return TimelineLocationResultScope{resultID: resultID}, nil
}

// NewTimelineInternalScope creates a bounded, opaque cursor-domain binding.
// Domain is a lower-case ASCII token. Parts are caller-owned canonical
// identity/version/generation values (for example, a smart-album ID,
// generation, expression version, and expression digest). Empty, malformed,
// control-containing, or oversized values are rejected before hashing.
func NewTimelineInternalScope(domain string, parts ...string) (TimelineInternalScope, error) {
	if domain == "" || domain != strings.TrimSpace(domain) || len(domain) > maximumTimelineInternalScopeDomainLen {
		return TimelineInternalScope{}, invalidTimelineQuery("internal scope")
	}
	for _, character := range domain {
		if !(character >= 'a' && character <= 'z') &&
			!(character >= '0' && character <= '9') && character != '-' && character != '_' && character != '.' {
			return TimelineInternalScope{}, invalidTimelineQuery("internal scope")
		}
	}
	if len(parts) == 0 || len(parts) > maximumTimelineInternalScopeParts {
		return TimelineInternalScope{}, invalidTimelineQuery("internal scope")
	}
	totalLength := len(domain)
	for _, part := range parts {
		if part == "" || part != strings.TrimSpace(part) || !utf8.ValidString(part) ||
			len(part) > maximumTimelineInternalScopePartLen || strings.IndexFunc(part, unicode.IsControl) >= 0 {
			return TimelineInternalScope{}, invalidTimelineQuery("internal scope")
		}
		totalLength += len(part) + 1
	}
	if totalLength > maximumTimelineInternalScopeTotalLen {
		return TimelineInternalScope{}, invalidTimelineQuery("internal scope")
	}
	document := append([]string{"timeline-internal-scope-v1", domain}, parts...)
	digest := sha256.Sum256([]byte(strings.Join(document, "\x00")))
	return TimelineInternalScope{digest: base64.RawURLEncoding.EncodeToString(digest[:])}, nil
}

type timelineCursor struct {
	Version int    `json:"v"`
	Digest  string `json:"d"`
	Sort    string `json:"s"`
	// DateBasis and Direction are Go-only compatibility helpers for internal
	// callers constructing a cursor. They are never serialized.
	DateBasis   string `json:"-"`
	Direction   string `json:"-"`
	CaptureRank int    `json:"k"`
	Timestamp   string `json:"t"`
	FilenameKey string `json:"n"`
	AssetID     string `json:"a"`
}

func (catalog *BrowserCatalog) Timeline(ctx context.Context, userID string, options TimelineOptions) (TimelinePage, error) {
	userID, err := normalizeTimelineUserID(userID)
	if err != nil {
		return TimelinePage{}, err
	}
	normalized, err := NormalizeTimelineOptions(options)
	if err != nil {
		return TimelinePage{}, err
	}
	transaction, err := catalog.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TimelinePage{}, fmt.Errorf("begin timeline query: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	page, err := catalog.timelineInTransaction(ctx, transaction, userID, normalized, TimelineInternalScope{})
	if err != nil {
		return TimelinePage{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return TimelinePage{}, fmt.Errorf("commit timeline query: %w", err)
	}
	return page, nil
}

// TimelineInTransaction executes the exact Timeline authorization, cursor,
// query, and derivative-hydration projection inside a caller-owned
// RepeatableRead transaction. The caller remains responsible for the
// transaction lifecycle; this method never begins, commits, or rolls back it.
// internalScope is an opaque in-process cursor-domain binding and is not part
// of the public request or response projection.
func (catalog *BrowserCatalog) TimelineInTransaction(ctx context.Context, transaction pgx.Tx, userID string, options TimelineOptions, internalScope TimelineInternalScope) (TimelinePage, error) {
	return catalog.TimelineInTransactionWithLocationResult(ctx, transaction, userID, options, internalScope, TimelineLocationResultScope{})
}

// TimelineInTransactionWithLocationResult adds a server-owned Places result
// constraint to Timeline without admitting public geometry parameters.
func (catalog *BrowserCatalog) TimelineInTransactionWithLocationResult(ctx context.Context, transaction pgx.Tx, userID string, options TimelineOptions, internalScope TimelineInternalScope, locationResult TimelineLocationResultScope) (TimelinePage, error) {
	if transaction == nil {
		return TimelinePage{}, fmt.Errorf("%w: transaction", ErrInvalidTimelineQuery)
	}
	userID, err := normalizeTimelineUserID(userID)
	if err != nil {
		return TimelinePage{}, err
	}
	normalized, err := NormalizeTimelineOptions(options)
	if err != nil {
		return TimelinePage{}, err
	}
	return catalog.queryTimeline(ctx, transaction, userID, normalized, internalScope, locationResult)
}

func (catalog *BrowserCatalog) timelineInTransaction(ctx context.Context, transaction pgx.Tx, userID string, options TimelineOptions, internalScope TimelineInternalScope) (TimelinePage, error) {
	return catalog.queryTimeline(ctx, transaction, userID, options, internalScope, TimelineLocationResultScope{})
}

func (catalog *BrowserCatalog) queryTimeline(ctx context.Context, transaction pgx.Tx, userID string, options TimelineOptions, internalScope TimelineInternalScope, locationResult TimelineLocationResultScope) (TimelinePage, error) {
	normalized := options
	var err error
	if err := authorizeFolderLibraries(ctx, transaction, userID, normalized.LibraryIDs); err != nil {
		return TimelinePage{}, err
	}
	dateScope, err := catalogCursorAuthorityScopeDigestWithExpression(ctx, transaction, userID, normalized.LibraryIDs, normalized.Filter, normalized.Expression)
	if err != nil {
		return TimelinePage{}, err
	}
	digest, err := timelineQueryDigestWithInternalScopeChecked(normalized, dateScope, internalScope)
	if err != nil {
		return TimelinePage{}, invalidTimelineQuery("catalog expression digest")
	}
	cursor, err := decodeTimelineCursor(normalized.Cursor, digest, normalized.DateBasis, normalized.Direction, normalized.Sort)
	if err != nil {
		return TimelinePage{}, err
	}

	var (
		cursorActive bool
		cursorRank   int
		cursorAt     any
		cursorName   string
		cursorAsset  string
	)
	if cursor != nil {
		cursorActive = true
		if normalized.Sort == timelineSortFilenameAscending {
			cursorName = cursor.FilenameKey
		} else {
			cursorRank = cursor.CaptureRank
			cursorAt, err = time.Parse(time.RFC3339Nano, cursor.Timestamp)
			if err != nil {
				return TimelinePage{}, fmt.Errorf("%w: cursor timestamp", ErrInvalidTimelineQuery)
			}
		}
		cursorAsset = cursor.AssetID
	}
	patterns := catalogFilenameLikePatterns(normalized.Filter)
	requiresEffectiveDateScan := normalized.After != nil || normalized.Before != nil ||
		normalized.Filter.CaptureAfter != nil || normalized.Filter.CaptureBefore != nil ||
		(normalized.Expression != nil && normalized.Expression.FeatureMask()&CatalogExpressionHasCaptureBounds != 0)
	arguments := append([]any{
		userID, normalized.LibraryIDs, normalized.DateBasis, nullableTimelineTime(normalized.After), nullableTimelineTime(normalized.Before),
		normalized.SourceKind, normalized.SourceID, normalized.Folder, normalized.Location,
		patterns[0], patterns[1], patterns[2], patterns[3], nullableTimelineTime(normalized.Filter.CaptureAfter), nullableTimelineTime(normalized.Filter.CaptureBefore),
		cursorActive, cursorRank, cursorAt, cursorName, cursorAsset, normalized.Limit + 1,
	}, catalogPredicateArguments(normalized.Filter)...)
	expressionArgumentFirst := len(arguments) + 1
	expressionCompiled := catalogExpressionCompiledSQL(normalized.Expression, expressionArgumentFirst,
		"revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	arguments = append(arguments, expressionCompiled.Arguments...)
	if locationResult.resultID != "" {
		arguments = append(arguments, locationResult.resultID)
	}
	// A generic prepared plan cannot specialize the optional bounds/source
	// predicates and can retain an earlier planner configuration. Replan this
	// latency-sensitive query under the scoped controls using its actual inputs.
	rows, err := transaction.Query(ctx, timelineQuerySQLWithFilterAndExpressionAndLocationResult(normalized.Sort, requiresEffectiveDateScan, normalized.Filter, normalized.Expression, locationResult), append([]any{pgx.QueryExecModeExec}, arguments...)...)
	if err != nil {
		return TimelinePage{}, fmt.Errorf("query gallery timeline: %w", err)
	}
	items := make([]TimelineItem, 0, normalized.Limit+1)
	for rows.Next() {
		var (
			item              TimelineItem
			capturedAt        pgtype.Timestamptz
			capturedLocal     pgtype.Timestamp
			captureProvenance pgtype.Text
			captureTimezone   pgtype.Text
			capturePrecision  pgtype.Text
			captureOffset     pgtype.Int2
		)
		if err := rows.Scan(
			&item.AssetID, &item.RevisionID, &item.LibraryID, &item.LibraryName,
			&item.Filename, &item.Width, &item.Height, &capturedAt, &item.CreatedAt,
			&capturedLocal, &captureProvenance, &captureTimezone, &capturePrecision, &captureOffset, &item.SortAt, &item.DateBasis, &item.CaptureRank, &item.SortFilename,
			&item.FocalX, &item.FocalY,
		); err != nil {
			rows.Close()
			return TimelinePage{}, fmt.Errorf("scan gallery timeline: %w", err)
		}
		if capturedAt.Valid {
			captured := capturedAt.Time.UTC()
			item.CapturedAt = &captured
		}
		item.CreatedAt = item.CreatedAt.UTC()
		item.SortAt = item.SortAt.UTC()
		projectionAllowed := captureProvenance.Valid && captureFactProjectionAllowed(
			captureProvenance.String, normalized.CaptureFactProjectionV2, normalized.CaptureFactProjectionV3,
		)
		if normalized.CaptureFactProjection && capturedLocal.Valid && projectionAllowed {
			item.CapturedLocal = capturedLocal.Time.Format("2006-01-02T15:04:05.999999999")
		}
		if normalized.CaptureFactProjection && projectionAllowed {
			item.CaptureProvenance = captureProvenance.String
		}
		if normalized.CaptureFactProjectionV2 && projectionAllowed && captureTimezone.Valid {
			item.CaptureTimezone = captureTimezone.String
		}
		if normalized.CaptureFactProjectionV2 && projectionAllowed && capturePrecision.Valid {
			item.CapturePrecision = capturePrecision.String
		}
		if normalized.CaptureFactProjectionV3 && projectionAllowed && captureOffset.Valid {
			offset := captureOffset.Int16
			item.CaptureOffsetMinutes = &offset
		}
		item.Derivatives = make([]GalleryDerivative, 0)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return TimelinePage{}, fmt.Errorf("iterate gallery timeline: %w", err)
	}
	rows.Close()

	hasMore := len(items) > normalized.Limit
	if hasMore {
		items = items[:normalized.Limit]
	}
	if err := loadTimelineDerivatives(ctx, transaction, items); err != nil {
		return TimelinePage{}, err
	}
	page := TimelinePage{Items: items}
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		cursor := timelineCursor{Digest: digest, Sort: normalized.Sort, AssetID: last.AssetID}
		if normalized.Sort == timelineSortFilenameAscending {
			cursor.FilenameKey = last.SortFilename
		} else {
			cursor.CaptureRank, cursor.Timestamp = last.CaptureRank, last.SortAt.UTC().Format(time.RFC3339Nano)
		}
		page.NextCursor = encodeTimelineCursor(cursor)
	}
	return page, nil
}

func normalizeTimelineUserID(userID string) (string, error) {
	userID = strings.ToLower(strings.TrimSpace(userID))
	if !uuidPattern.MatchString(userID) {
		return "", ErrAccessDenied
	}
	return userID, nil
}

// NormalizeTimelineOptions canonicalizes the public Timeline filter contract
// before it is bound to authorization-scoped SQL and cursor state.
func NormalizeTimelineOptions(options TimelineOptions) (TimelineOptions, error) {
	if options.CaptureFactProjectionV3 {
		options.CaptureFactProjectionV2 = true
	}
	if options.CaptureFactProjectionV2 {
		options.CaptureFactProjection = true
	}
	if options.Limit == 0 {
		options.Limit = 60
	}
	if options.Limit < 1 || options.Limit > maximumTimelinePage {
		return TimelineOptions{}, invalidTimelineQuery("limit")
	}
	libraryIDs, err := normalizeGalleryLibraryIDs(options.LibraryIDs)
	if err != nil {
		return TimelineOptions{}, invalidTimelineQuery("library selection")
	}
	options.LibraryIDs = libraryIDs

	rawDateBasis := strings.ToLower(strings.TrimSpace(options.DateBasis))
	if rawDateBasis != "" && rawDateBasis != timelineDateBasisCapture && rawDateBasis != timelineDateBasisImport {
		return TimelineOptions{}, invalidTimelineQuery("date basis")
	}
	rawDirection := strings.ToLower(strings.TrimSpace(options.Direction))
	if rawDirection != "" && rawDirection != timelineDirectionNewest && rawDirection != timelineDirectionOldest {
		return TimelineOptions{}, invalidTimelineQuery("direction")
	}
	options.Sort = strings.ToLower(strings.TrimSpace(options.Sort))
	if options.Sort != "" {
		dateBasis, direction, ok := timelineSortParts(options.Sort)
		if !ok {
			return TimelineOptions{}, invalidTimelineQuery("sort")
		}
		if options.Sort == timelineSortFilenameAscending {
			// The public API rejects an explicitly mixed legacy pair before this
			// normalization boundary. Accept only this exact internal pair so an
			// already-normalized filename query remains idempotent when the API and
			// catalog each enforce the same contract.
			if (rawDateBasis != "" && rawDateBasis != timelineDateBasisCapture) ||
				(rawDirection != "" && rawDirection != timelineDirectionNewest) {
				return TimelineOptions{}, invalidTimelineQuery("filename sort legacy scope")
			}
			// The existing item response vocabulary remains capture/import_fallback.
			options.DateBasis, options.Direction = timelineDateBasisCapture, timelineDirectionNewest
		} else {
			if (rawDateBasis != "" && rawDateBasis != dateBasis) || (rawDirection != "" && rawDirection != direction) {
				return TimelineOptions{}, invalidTimelineQuery("sort legacy scope")
			}
			options.DateBasis, options.Direction = dateBasis, direction
		}
	} else {
		options.DateBasis, options.Direction = rawDateBasis, rawDirection
		if options.DateBasis == "" {
			options.DateBasis = timelineDateBasisCapture
		}
		if options.Direction == "" {
			options.Direction = timelineDirectionNewest
		}
		options.Sort = timelineSortFor(options.DateBasis, options.Direction)
	}
	if options.After != nil {
		after := options.After.UTC()
		options.After = &after
	}
	if options.Before != nil {
		before := options.Before.UTC()
		options.Before = &before
	}
	if options.After != nil && options.Before != nil && !options.After.Before(*options.Before) {
		return TimelineOptions{}, invalidTimelineQuery("date range")
	}
	filter, err := NormalizeCatalogFilter(options.Filter)
	if err != nil {
		return TimelineOptions{}, invalidTimelineQuery("catalog filter")
	}
	options.Filter = filter
	if options.Expression != nil {
		if catalogFilterHasAnyPredicates(options.Filter) {
			return TimelineOptions{}, invalidTimelineQuery("catalog expression scalar filter")
		}
		expression, expressionErr := NormalizeCatalogExpression(*options.Expression)
		if expressionErr != nil {
			return TimelineOptions{}, invalidTimelineQuery("catalog expression")
		}
		options.Expression = &expression
	}

	options.SourceKind = strings.ToLower(strings.TrimSpace(options.SourceKind))
	if options.SourceKind != "" && options.SourceKind != timelineSourceManaged &&
		options.SourceKind != timelineSourceNextcloudDAV && options.SourceKind != timelineSourceLocalReadOnly {
		return TimelineOptions{}, invalidTimelineQuery("source kind")
	}
	options.SourceID = strings.ToLower(strings.TrimSpace(options.SourceID))
	if options.SourceID != "" && !uuidPattern.MatchString(options.SourceID) {
		return TimelineOptions{}, invalidTimelineQuery("source identity")
	}
	if options.SourceKind == timelineSourceManaged && options.SourceID != "" {
		return TimelineOptions{}, invalidTimelineQuery("managed source identity")
	}
	folderSupplied := options.Folder != "" && !options.folderDefaulted
	folder, err := normalizeFolderPath(options.Folder)
	if err != nil {
		return TimelineOptions{}, invalidTimelineQuery("folder")
	}
	if folderSupplied && options.SourceID == "" {
		return TimelineOptions{}, invalidTimelineQuery("folder source")
	}
	if options.SourceKind == timelineSourceManaged && folderSupplied {
		return TimelineOptions{}, invalidTimelineQuery("managed folder")
	}
	options.Folder = folder
	options.folderDefaulted = !folderSupplied

	options.Location = strings.ToLower(strings.TrimSpace(options.Location))
	if options.Location != "" && options.Location != timelineLocationPresent && options.Location != timelineLocationAbsent {
		return TimelineOptions{}, invalidTimelineQuery("location")
	}
	options.Cursor = strings.TrimSpace(options.Cursor)
	return options, nil
}

func timelineSortFor(dateBasis, direction string) string {
	if dateBasis == timelineDateBasisImport {
		if direction == timelineDirectionOldest {
			return timelineSortImportOldest
		}
		return timelineSortImportNewest
	}
	if direction == timelineDirectionOldest {
		return timelineSortCaptureOldest
	}
	return timelineSortCaptureNewest
}

func timelineSortParts(sort string) (string, string, bool) {
	switch sort {
	case timelineSortCaptureNewest:
		return timelineDateBasisCapture, timelineDirectionNewest, true
	case timelineSortCaptureOldest:
		return timelineDateBasisCapture, timelineDirectionOldest, true
	case timelineSortImportNewest:
		return timelineDateBasisImport, timelineDirectionNewest, true
	case timelineSortImportOldest:
		return timelineDateBasisImport, timelineDirectionOldest, true
	case timelineSortFilenameAscending:
		return timelineDateBasisCapture, timelineDirectionNewest, true
	default:
		return "", "", false
	}
}

func invalidTimelineQuery(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidTimelineQuery, reason)
}

func timelineQueryDigest(options TimelineOptions, scopes ...string) string {
	digest, err := timelineQueryDigestChecked(options, scopes...)
	if err != nil {
		return ""
	}
	return digest
}

func timelineQueryDigestChecked(options TimelineOptions, scopes ...string) (string, error) {
	policyScope := strings.Join(scopes, "\x00")
	after, before := "", ""
	if options.After != nil {
		after = options.After.UTC().Format(time.RFC3339Nano)
	}
	if options.Before != nil {
		before = options.Before.UTC().Format(time.RFC3339Nano)
	}
	expressionDigest, err := catalogExpressionDigestPart(options.Expression)
	if err != nil {
		return "", err
	}
	document := strings.Join([]string{
		"timeline-v13", effectiveCaptureDateSelectorVersion, strings.Join(options.LibraryIDs, ","), options.DateBasis, options.Direction, options.Sort,
		after, before, options.SourceKind, options.SourceID, options.Folder, options.Location,
		strings.Join(catalogFilterDigestParts(options.Filter), "\x00"), expressionDigest, policyScope,
	}, "\x00")
	digest := sha256.Sum256([]byte(document))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func timelineQueryDigestWithInternalScope(options TimelineOptions, dateScope string, internalScope TimelineInternalScope) string {
	digest, err := timelineQueryDigestWithInternalScopeChecked(options, dateScope, internalScope)
	if err != nil {
		return ""
	}
	return digest
}

func timelineQueryDigestWithInternalScopeChecked(options TimelineOptions, dateScope string, internalScope TimelineInternalScope) (string, error) {
	if internalScope.digest == "" {
		return timelineQueryDigestChecked(options, dateScope)
	}
	return timelineQueryDigestChecked(options, dateScope, internalScope.digest)
}

// captureDateScopeDigest is calculated inside the same repeatable-read
// transaction as a page. It binds a cursor to the sorted complete visible
// library scope plus current policy and correction authorities, preventing a
// page-two projection from silently changing after either authority mutates.
func captureDateScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string) (string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT membership.library_id::text, COALESCE(state.generation, 0),
			COALESCE(state.active_policy_revision_id::text, ''),
			COALESCE(active.interpretation_scope, ''), COALESCE(active.tzdata_version, ''),
			COALESCE(active.resolver_version, ''), COALESCE(correction_state.generation, 0),
			COALESCE(backfill_state.cursor_epoch, 0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		LEFT JOIN carlina.capture_timezone_policy_states AS state ON state.library_id = membership.library_id
		LEFT JOIN carlina.capture_timezone_policy_revisions AS active
		  ON active.policy_revision_id = state.active_policy_revision_id AND active.library_id = state.library_id
		LEFT JOIN carlina.capture_date_correction_library_states AS correction_state
		  ON correction_state.library_id = membership.library_id
		LEFT JOIN carlina.capture_date_candidate_backfill_library_states AS backfill_state
		  ON backfill_state.library_id = membership.library_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND (cardinality($2::text[]) = 0 OR membership.library_id::text = ANY($2::text[]))
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read capture-date cursor scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"capture-date-scope-v4", effectiveCaptureDateSelectorVersion}
	for rows.Next() {
		var libraryID, revisionID, interpretationScope, tzdataVersion, resolverVersion string
		var policyGeneration, correctionGeneration, backfillEpoch int64
		if err := rows.Scan(&libraryID, &policyGeneration, &revisionID, &interpretationScope, &tzdataVersion, &resolverVersion, &correctionGeneration, &backfillEpoch); err != nil {
			return "", fmt.Errorf("scan capture-date cursor scope: %w", err)
		}
		parts = append(parts, libraryID, fmt.Sprintf("%d", policyGeneration), revisionID, interpretationScope,
			tzdataVersion, resolverVersion, fmt.Sprintf("%d", correctionGeneration), fmt.Sprintf("%d", backfillEpoch))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate capture-date cursor scope: %w", err)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

// catalogAlbumCursorAuthorityScopeDigest resolves only the requested album
// inside the same repeatable-read transaction as its page. Every unauthorized
// case deliberately maps to one fixed component, so digest differences cannot
// reveal whether an unknown, foreign, or revoked album identity exists.
// Archived albums remain readable. An authorized component binds the exact
// current album state generation, which is advanced by every album mutation.
func catalogAlbumCursorAuthorityScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string, filter CatalogFilter) (string, error) {
	var component string
	err := transaction.QueryRow(ctx, `
		SELECT COALESCE((
			SELECT 'authorized:' || state.album_id::text || ':' || state.library_id::text || ':' || state.generation::text
			FROM carlina.album_states AS state
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = state.library_id
			 AND membership.user_id = $1::uuid
			 AND membership.state = 'active'
			JOIN carlina.users AS gallery_user
			  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
			WHERE state.album_id = $2::uuid
			  AND (cardinality($3::text[]) = 0 OR state.library_id::text = ANY($3::text[]))
			LIMIT 1
		), 'no-authorized-match-v1')`, userID, filter.AlbumID, libraryIDs).Scan(&component)
	if err != nil {
		return "", fmt.Errorf("read album cursor scope: %w", err)
	}
	return hashCatalogCursorScopeComponent("catalog-album-authority-component-v1", component), nil
}

func hashCatalogCursorScopeComponent(prefix, component string) string {
	digest := sha256.Sum256([]byte(prefix + "\x00" + component))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func combineCatalogCursorScopeDigests(prefix string, scopes ...string) string {
	return hashCatalogCursorScopeComponent(prefix, strings.Join(scopes, "\x00"))
}

// catalogCursorAuthorityScopeDigest preserves date-only cursor authority when
// no dynamic catalog predicate is present. Tag, album, private-preference and
// library-preference predicates each add their own current authority scope in
// this repeatable-read transaction. Private and library preference epochs are
// intentionally read and bound separately: a library-only cursor must not be
// invalidated by a user's private edit, and a private-only cursor must not be
// invalidated by collaborative curation. Missing epoch rows are represented as
// zero, so a first successful command fences an already-issued cursor.
func catalogCursorAuthorityScopeDigestWithExpression(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string, filter CatalogFilter, expression *CatalogExpression) (string, error) {
	dateScope, err := captureDateScopeDigest(ctx, transaction, userID, libraryIDs)
	hasTags := catalogFilterHasTagPredicates(filter) || catalogExpressionHasTags(expression) || filter.HasAnalysisPredicates()
	if err != nil || (!hasTags && !catalogFilterHasPreferencePredicates(filter) && !catalogFilterHasAlbumPredicate(filter)) {
		return dateScope, err
	}
	if catalogFilterHasAlbumPredicate(filter) {
		albumScope, albumErr := catalogAlbumCursorAuthorityScopeDigest(ctx, transaction, userID, libraryIDs, filter)
		if albumErr != nil {
			return "", albumErr
		}
		dateScope = combineCatalogCursorScopeDigests("catalog-album-authority-scope-v1", dateScope, albumScope)
	}
	if hasTags {
		dateScope, err = catalogTagCursorAuthorityScopeDigest(ctx, transaction, userID, libraryIDs, dateScope)
		if err != nil {
			return "", err
		}
	}
	if filter.HasAnalysisPredicates() {
		textScope, textErr := catalogTextCursorAuthorityScopeDigest(ctx, transaction, userID, libraryIDs)
		if textErr != nil {
			return "", textErr
		}
		dateScope = combineCatalogCursorScopeDigests("catalog-text-authority-scope-v1", dateScope, textScope)
	}
	if catalogFilterHasPrivatePreferencePredicates(filter) {
		privateScope, privateErr := catalogPrivatePreferenceCursorAuthorityScopeDigest(ctx, transaction, userID, libraryIDs)
		if privateErr != nil {
			return "", privateErr
		}
		dateScope = combineCatalogCursorScopeDigests("catalog-private-preference-projection-scope-v2", dateScope, privateScope)
	}
	if catalogFilterHasLibraryPreferencePredicates(filter) {
		libraryScope, libraryErr := catalogLibraryPreferenceCursorAuthorityScopeDigest(ctx, transaction, userID, libraryIDs)
		if libraryErr != nil {
			return "", libraryErr
		}
		dateScope = combineCatalogCursorScopeDigests("catalog-library-preference-projection-scope-v1", dateScope, libraryScope)
	}
	return dateScope, nil
}

// catalogPrivatePreferenceCursorAuthorityScopeDigest returns only the calling
// user's guarded current preference epochs. Do not merge shared library state
// into this query: private-only cursors must stay private and narrowly fenced.
func catalogPrivatePreferenceCursorAuthorityScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string) (string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT membership.library_id::text, COALESCE(preference_projection.generation, 0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		LEFT JOIN carlina.catalog_preference_projection_user_states AS preference_projection
		  ON preference_projection.library_id = membership.library_id
		 AND preference_projection.user_id = membership.user_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND (cardinality($2::text[]) = 0 OR membership.library_id::text = ANY($2::text[]))
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read catalog preference cursor scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"catalog-private-preference-projection-scope-v1"}
	for rows.Next() {
		var libraryID string
		var preferenceGeneration int64
		if err := rows.Scan(&libraryID, &preferenceGeneration); err != nil {
			return "", fmt.Errorf("scan catalog preference cursor scope: %w", err)
		}
		parts = append(parts, libraryID, fmt.Sprintf("%d", preferenceGeneration))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate catalog preference cursor scope: %w", err)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

// catalogLibraryPreferenceCursorAuthorityScopeDigest returns only the
// per-library projection generations for the shared current preference state.
// It is deliberately not user-keyed; authorized collaborators see the same
// curation epoch, while membership and source authority remain fenced by the
// enclosing catalog transaction.
func catalogLibraryPreferenceCursorAuthorityScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string) (string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT membership.library_id::text, COALESCE(preference_projection.generation, 0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		LEFT JOIN carlina.catalog_library_preference_projection_states AS preference_projection
		  ON preference_projection.library_id = membership.library_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND (cardinality($2::text[]) = 0 OR membership.library_id::text = ANY($2::text[]))
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read catalog library preference cursor scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"catalog-library-preference-projection-scope-v1"}
	for rows.Next() {
		var libraryID string
		var preferenceGeneration int64
		if err := rows.Scan(&libraryID, &preferenceGeneration); err != nil {
			return "", fmt.Errorf("scan catalog library preference cursor scope: %w", err)
		}
		parts = append(parts, libraryID, fmt.Sprintf("%d", preferenceGeneration))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate catalog library preference cursor scope: %w", err)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func catalogTagCursorAuthorityScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string, dateScope string) (string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT membership.library_id::text, COALESCE(taxonomy.generation, 0), COALESCE(tag_projection.generation, 0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		LEFT JOIN carlina.taxonomy_states AS taxonomy ON taxonomy.library_id = membership.library_id
		LEFT JOIN carlina.catalog_tag_projection_library_states AS tag_projection ON tag_projection.library_id = membership.library_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND (cardinality($2::text[]) = 0 OR membership.library_id::text = ANY($2::text[]))
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read catalog tag cursor scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"catalog-tag-projection-scope-v1", dateScope}
	for rows.Next() {
		var libraryID string
		var taxonomyGeneration, tagGeneration int64
		if err := rows.Scan(&libraryID, &taxonomyGeneration, &tagGeneration); err != nil {
			return "", fmt.Errorf("scan catalog tag cursor scope: %w", err)
		}
		parts = append(parts, libraryID, fmt.Sprintf("%d", taxonomyGeneration), fmt.Sprintf("%d", tagGeneration))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate catalog tag cursor scope: %w", err)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func encodeTimelineCursor(cursor timelineCursor) string {
	cursor.Version = timelineCursorVersion
	if cursor.Sort == "" {
		cursor.Sort = timelineSortFor(cursor.DateBasis, cursor.Direction)
	}
	document, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(document)
}

func decodeTimelineCursor(value, expectedDigest, expectedDateBasis, expectedDirection string, expectedSorts ...string) (*timelineCursor, error) {
	expectedSort := timelineSortFor(expectedDateBasis, expectedDirection)
	if len(expectedSorts) == 1 {
		expectedSort = expectedSorts[0]
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) == 0 || len(decoded) > maximumTimelineCursorPayloadLen {
		return nil, invalidTimelineQuery("cursor encoding")
	}
	decoder := json.NewDecoder(strings.NewReader(string(decoded)))
	decoder.DisallowUnknownFields()
	var cursor timelineCursor
	if err := decoder.Decode(&cursor); err != nil {
		return nil, invalidTimelineQuery("cursor document")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, invalidTimelineQuery("cursor trailing data")
	}
	if cursor.Version != timelineCursorVersion || cursor.Sort != expectedSort ||
		len(cursor.Digest) != len(expectedDigest) || subtle.ConstantTimeCompare([]byte(cursor.Digest), []byte(expectedDigest)) != 1 ||
		!uuidPattern.MatchString(cursor.AssetID) {
		return nil, invalidTimelineQuery("cursor scope")
	}
	if expectedSort == timelineSortFilenameAscending {
		if cursor.CaptureRank != 0 || cursor.Timestamp != "" || cursor.FilenameKey == "" || !utf8.ValidString(cursor.FilenameKey) ||
			strings.IndexFunc(cursor.FilenameKey, unicode.IsControl) >= 0 || utf8.RuneCountInString(cursor.FilenameKey) > 2048 || len(cursor.FilenameKey) > 8192 {
			return nil, invalidTimelineQuery("cursor filename")
		}
	} else {
		if cursor.FilenameKey != "" || (expectedDateBasis == timelineDateBasisCapture && (cursor.CaptureRank < 0 || cursor.CaptureRank > 1)) ||
			(expectedDateBasis == timelineDateBasisImport && cursor.CaptureRank != 0) {
			return nil, invalidTimelineQuery("cursor rank")
		}
		instant, err := time.Parse(time.RFC3339Nano, cursor.Timestamp)
		if err != nil || cursor.Timestamp != instant.UTC().Format(time.RFC3339Nano) {
			return nil, invalidTimelineQuery("cursor timestamp")
		}
	}
	return &cursor, nil
}

func nullableTimelineTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}

func timelineQuerySQL(sort string, forceFullScans ...bool) string {
	return timelineQuerySQLWithFilter(sort, len(forceFullScans) > 0 && forceFullScans[0], CatalogFilter{})
}

func timelineQuerySQLWithFilter(sort string, forceFullScan bool, filter CatalogFilter) string {
	return timelineQuerySQLWithFilterAndLocationResult(sort, forceFullScan, filter, TimelineLocationResultScope{})
}

func timelineQuerySQLWithFilterAndLocationResult(sort string, forceFullScan bool, filter CatalogFilter, locationResult TimelineLocationResultScope) string {
	return timelineQuerySQLWithFilterAndExpressionAndLocationResult(sort, forceFullScan, filter, nil, locationResult)
}

func timelineQuerySQLWithFilterAndExpressionAndLocationResult(sort string, forceFullScan bool, filter CatalogFilter, expression *CatalogExpression, locationResult TimelineLocationResultScope) string {
	// Keep the old helper input useful for existing plan probes while the
	// public path supplies a normalized closed sort token.
	if sort == timelineDirectionNewest {
		sort = timelineSortCaptureNewest
	}
	if sort == timelineDirectionOldest {
		sort = timelineSortCaptureOldest
	}
	if sort == timelineSortFilenameAscending && !forceFullScan {
		return timelineFilenameQuerySQLWithFilterAndExpressionAndLocationResult(filter, expression, locationResult)
	}
	comparison, order := "<", "DESC"
	if sort == timelineSortCaptureOldest || sort == timelineSortImportOldest {
		comparison, order = ">", "ASC"
	}
	cursorPredicate := `
WHERE ($19::text IS NULL OR $19::text IS NOT NULL)
AND (NOT $16::boolean
	OR capture_rank > $17::integer
	OR (capture_rank = $17::integer AND (
		sort_at ` + comparison + ` $18::timestamptz
		OR (sort_at = $18::timestamptz AND asset_id::uuid ` + comparison + ` NULLIF($20::text, '')::uuid)
	)))
ORDER BY capture_rank ASC, sort_at ` + order + `, asset_id::uuid ` + order
	if sort == timelineSortFilenameAscending {
		cursorPredicate = `
WHERE ($17::integer IS NULL OR $17::integer IS NOT NULL)
AND ($18::timestamptz IS NULL OR $18::timestamptz IS NOT NULL)
AND (NOT $16::boolean
OR (filename_sort_key, asset_id::uuid) > ($19::text, NULLIF($20::text, '')::uuid)
)
ORDER BY filename_sort_key ASC, asset_id::uuid ASC`
	}
	expressionFirst := 22 + len(catalogPredicateArguments(filter))
	expressionCompiled := catalogExpressionCompiledSQL(expression, expressionFirst,
		"revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	return catalogExpressionInjectCTEs(folderVisibleSourceAssetsSQL(0, 0, 0, filter, 22, 23), expressionCompiled.CTEs) + timelineLocationResultMatchCTEAt(filter, locationResult, expressionFirst+len(expressionCompiled.Arguments)) + `
, timeline_items AS (
	SELECT
		asset.asset_id::text, revision.revision_id::text,
		library.library_id::text, library.name, revision.source_filename,
		revision.width, revision.height, capture_effective.captured_at, asset.created_at,
		capture_effective.captured_local, capture_effective.capture_provenance,
		capture_effective.capture_timezone, capture_effective.precision, capture_effective.offset_minutes,
		CASE
			WHEN $3::text = 'capture' AND capture_effective.captured_at IS NOT NULL THEN 'capture'
			WHEN $3::text = 'capture' THEN 'import_fallback'
			ELSE 'import'
		END AS date_basis,
		CASE WHEN $3::text = 'capture' AND capture_effective.captured_at IS NULL THEN 1 ELSE 0 END AS capture_rank,
		CASE WHEN $3::text = 'capture' THEN COALESCE(capture_effective.captured_at, asset.created_at)
			 ELSE asset.created_at END AS sort_at,
		lower(normalize(revision.source_filename, NFC)) AS filename_sort_key,
		asset.focal_x, asset.focal_y
	FROM carlina.assets AS asset
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id
	 AND revision.asset_id = asset.asset_id
	 AND revision.library_id = asset.library_id
	` + timelineLocationResultMatchJoin(locationResult, "asset.asset_id", "revision.revision_id", "asset.library_id") + `
	` + catalogAlbumMatchJoin(filter, "asset.asset_id", "asset.library_id") + catalogTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogTextMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogAnalysisTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id") + catalogLibraryPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id") + `
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = revision.blob_id
	 AND current_revision_blob.library_id = revision.library_id
	JOIN carlina.libraries AS library ON library.library_id = asset.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
` + effectiveCaptureDateSelectorSQL + `
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND ` + access.CurrentAssetSourceVisibilitySQL + `
	  AND (cardinality($2::text[]) = 0 OR asset.library_id = ANY($2::text[]::uuid[]))
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($10::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($11::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($12::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($13::text, NFC)) ESCAPE '\'
	  AND ($14::timestamptz IS NULL OR capture_effective.captured_at >= $14::timestamptz)
	  AND ($15::timestamptz IS NULL OR capture_effective.captured_at < $15::timestamptz)
	  AND ($4::timestamptz IS NULL OR
		($3::text = 'capture' AND capture_effective.captured_at >= $4::timestamptz) OR
		($3::text = 'import' AND asset.created_at >= $4::timestamptz))
	  AND ($5::timestamptz IS NULL OR
		($3::text = 'capture' AND capture_effective.captured_at < $5::timestamptz) OR
		($3::text = 'import' AND asset.created_at < $5::timestamptz))
	` + expressionCompiled.Predicate + `
	` + timelineSourceLocationScopeSQL + `
)
SELECT asset_id, revision_id, library_id, name, source_filename, width, height, captured_at,
	created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes, sort_at, date_basis, capture_rank, filename_sort_key, focal_x, focal_y
FROM timeline_items
` + cursorPredicate + `
LIMIT $21`
}

const timelineSourceLocationScopeSQL = `
	  AND (
		($6::text = '' AND $7::text = '')
		OR ($6::text = 'managed'
			AND NOT EXISTS (
				SELECT 1 FROM carlina.source_assets AS managed_source_asset
				WHERE managed_source_asset.asset_id = asset.asset_id
				  AND managed_source_asset.library_id = asset.library_id
			)
			AND current_revision_blob.purpose = 'original'
		)
		OR EXISTS (
			SELECT 1 FROM visible_source_assets AS visible_source_asset
			WHERE visible_source_asset.asset_id = asset.asset_id::text
			  AND visible_source_asset.revision_id = revision.revision_id::text
			  AND ($6::text = '' OR visible_source_asset.kind = $6::text)
			  AND ($7::text = '' OR visible_source_asset.source_id = $7::text)
			  AND (
				$8::text = '/'
				OR left(visible_source_asset.normalized_path, length($8::text) + 1) = $8::text || '/'
			  )
		)
	  )
	  AND (
		$9::text = ''
		OR ($9::text = 'present' AND EXISTS (
			SELECT 1 FROM carlina.asset_locations AS releasable_location
			WHERE releasable_location.asset_id = asset.asset_id
			  AND releasable_location.revision_id = asset.current_revision_id
			  AND releasable_location.library_id = asset.library_id
			  AND membership.location_precision IN ('exact', 'coarse')
			  AND releasable_location.release_policy IN ('exact', 'coarse')
		))
		OR ($9::text = 'absent' AND NOT EXISTS (
			SELECT 1 FROM carlina.asset_locations AS releasable_location
			WHERE releasable_location.asset_id = asset.asset_id
			  AND releasable_location.revision_id = asset.current_revision_id
			  AND releasable_location.library_id = asset.library_id
			  AND membership.location_precision IN ('exact', 'coarse')
			  AND releasable_location.release_policy IN ('exact', 'coarse')
		))
	  )`

// timelineLocationResultMatchCTE applies the private normalized viewport to
// the same effective display point used by Places. In particular, a coarse
// grant never tests the canonical point. The ordinary Timeline query retains
// its own current revision, deliverable blob, source, and filter checks.
func timelineLocationResultMatchCTEAt(filter CatalogFilter, scope TimelineLocationResultScope, argument int) string {
	if scope.resultID == "" {
		return ""
	}
	return fmt.Sprintf(`,
places_result_matches AS MATERIALIZED (
	SELECT location.asset_id, location.revision_id, location.library_id
	FROM carlina.places_result_scopes AS result
	JOIN carlina.places_result_scope_members AS selected
	  ON selected.result_id = result.result_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = selected.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	 AND membership.location_precision IN ('exact', 'coarse')
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	JOIN carlina.asset_locations AS location
	  ON location.library_id = selected.library_id
	 AND location.release_policy IN ('exact', 'coarse')
	 AND (
		(membership.location_precision = 'exact' AND location.release_policy = 'exact' AND (
			(NOT result.crosses_antimeridian AND location.point && ST_MakeEnvelope(result.west,result.south,result.east,result.north,4326))
			OR (result.crosses_antimeridian AND (location.point && ST_MakeEnvelope(result.west,result.south,180.0,result.north,4326)
				OR location.point && ST_MakeEnvelope(-180.0,result.south,result.east,result.north,4326)))
		))
		OR ((membership.location_precision = 'coarse' OR location.release_policy = 'coarse') AND (
			(NOT result.crosses_antimeridian AND location.point && ST_MakeEnvelope(
				GREATEST(-180.0, result.west - CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
				GREATEST(-90.0, result.south - CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
				LEAST(180.0, result.east + CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
				LEAST(90.0, result.north + CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END), 4326))
			OR (result.crosses_antimeridian AND (location.point && ST_MakeEnvelope(
				GREATEST(-180.0, result.west - CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
				GREATEST(-90.0, result.south - CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
				180.0, LEAST(90.0, result.north + CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END), 4326)
				OR location.point && ST_MakeEnvelope(-180.0,
					GREATEST(-90.0, result.south - CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
					LEAST(180.0, result.east + CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END),
					LEAST(90.0, result.north + CASE result.coarse_geohash_length WHEN 4 THEN 0.5 WHEN 5 THEN 0.06 WHEN 6 THEN 0.02 WHEN 7 THEN 0.003 ELSE 0.001 END), 4326)))
		))
	 )
	CROSS JOIN LATERAL (
		SELECT CASE WHEN membership.location_precision = 'coarse' OR location.release_policy = 'coarse'
			THEN ST_SetSRID(ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(location.point, result.coarse_geohash_length))), 4326)
			ELSE location.point END AS display_point
	) AS released
	WHERE result.result_id = $%d::uuid
	  AND result.user_id = $1::uuid
	  AND result.expires_at > clock_timestamp()
	  AND ST_Y(released.display_point) BETWEEN result.south AND result.north
	  AND ((NOT result.crosses_antimeridian AND ST_X(released.display_point) BETWEEN result.west AND result.east)
		OR (result.crosses_antimeridian AND (ST_X(released.display_point) >= result.west OR ST_X(released.display_point) <= result.east)))
)`, argument)
}

func timelineLocationResultMatchJoin(scope TimelineLocationResultScope, asset, revision, library string) string {
	if scope.resultID == "" {
		return ""
	}
	return `
	JOIN places_result_matches AS place_match
	  ON place_match.asset_id = ` + asset + `
	 AND place_match.revision_id = ` + revision + `
	 AND place_match.library_id = ` + library
}

// timelineFilenameQuerySQLWithFilter fences authorization and the filename
// cursor before evaluating the comparatively expensive effective capture-date
// selector. The materialized frontier is exact only when neither legacy nor
// catalog capture ranges are active; callers use the full selector-first query
// for those cases.
func timelineFilenameQuerySQLWithFilterAndExpressionAndLocationResult(filter CatalogFilter, expression *CatalogExpression, locationResult TimelineLocationResultScope) string {
	expressionFirst := 22 + len(catalogPredicateArguments(filter))
	expressionCompiled := catalogExpressionCompiledSQL(expression, expressionFirst,
		"revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	return catalogExpressionInjectCTEs(folderVisibleSourceAssetsSQL(0, 0, 0, filter, 22, 23), expressionCompiled.CTEs) + timelineLocationResultMatchCTEAt(filter, locationResult, expressionFirst+len(expressionCompiled.Arguments)) + `
, filename_candidates AS MATERIALIZED (
	SELECT asset.asset_id, asset.library_id, revision.revision_id,
		lower(normalize(revision.source_filename, NFC)) AS filename_sort_key
	FROM carlina.asset_revisions AS revision
	JOIN carlina.assets AS asset
	  ON asset.current_revision_id = revision.revision_id
	 AND asset.asset_id = revision.asset_id
	 AND asset.library_id = revision.library_id
	` + timelineLocationResultMatchJoin(locationResult, "asset.asset_id", "revision.revision_id", "asset.library_id") + `
	` + catalogAlbumMatchJoin(filter, "asset.asset_id", "asset.library_id") + catalogTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogTextMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogAnalysisTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id") + catalogLibraryPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id") + `
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = revision.blob_id
	 AND current_revision_blob.library_id = revision.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND ` + access.CurrentAssetSourceVisibilitySQL + `
	  AND (cardinality($2::text[]) = 0 OR asset.library_id = ANY($2::text[]::uuid[]))
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($10::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($11::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($12::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($13::text, NFC)) ESCAPE '\'
	  AND ($3::text IS NULL OR $3::text IS NOT NULL)
	  AND ($4::timestamptz IS NULL OR $4::timestamptz IS NOT NULL)
	  AND ($5::timestamptz IS NULL OR $5::timestamptz IS NOT NULL)
	  AND ($14::timestamptz IS NULL OR $14::timestamptz IS NOT NULL)
	  AND ($15::timestamptz IS NULL OR $15::timestamptz IS NOT NULL)
	  AND ($17::integer IS NULL OR $17::integer IS NOT NULL)
	  AND ($18::timestamptz IS NULL OR $18::timestamptz IS NOT NULL)
	` + expressionCompiled.Predicate + `
	` + timelineSourceLocationScopeSQL + `
	  AND (NOT $16::boolean OR
		(lower(normalize(revision.source_filename, NFC)), asset.asset_id) >
		($19::text, NULLIF($20::text, '')::uuid))
	ORDER BY lower(normalize(revision.source_filename, NFC)) ASC, asset.asset_id ASC
	LIMIT $21
),
timeline_items AS (
	SELECT
		asset.asset_id::text, revision.revision_id::text,
		library.library_id::text, library.name, revision.source_filename,
		revision.width, revision.height, capture_effective.captured_at, asset.created_at,
		capture_effective.captured_local, capture_effective.capture_provenance,
		capture_effective.capture_timezone, capture_effective.precision, capture_effective.offset_minutes,
		CASE WHEN capture_effective.captured_at IS NOT NULL THEN 'capture' ELSE 'import_fallback' END AS date_basis,
		CASE WHEN capture_effective.captured_at IS NULL THEN 1 ELSE 0 END AS capture_rank,
		COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at,
		candidate.filename_sort_key,
		asset.focal_x, asset.focal_y
	FROM filename_candidates AS candidate
	JOIN carlina.assets AS asset
	  ON asset.asset_id = candidate.asset_id
	 AND asset.library_id = candidate.library_id
	 AND asset.current_revision_id = candidate.revision_id
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = candidate.revision_id
	 AND revision.asset_id = candidate.asset_id
	 AND revision.library_id = candidate.library_id
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = revision.blob_id
	 AND current_revision_blob.library_id = revision.library_id
	JOIN carlina.libraries AS library ON library.library_id = asset.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
` + effectiveCaptureDateSelectorSQL + `
)
SELECT asset_id, revision_id, library_id, name, source_filename, width, height, captured_at,
	created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes,
	sort_at, date_basis, capture_rank, filename_sort_key, focal_x, focal_y
FROM timeline_items
ORDER BY filename_sort_key ASC, asset_id::uuid ASC`
}

func catalogTextCursorAuthorityScopeDigest(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string) (string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT membership.library_id::text, COALESCE(projection.generation, 0),
			COALESCE(taxonomy.generation,0), COALESCE(tags.generation,0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=membership.user_id AND gallery_user.state='active'
		LEFT JOIN carlina.library_analysis_projection_epochs AS projection ON projection.library_id=membership.library_id
		LEFT JOIN carlina.taxonomy_states AS taxonomy ON taxonomy.library_id=membership.library_id
		LEFT JOIN carlina.catalog_tag_projection_library_states AS tags ON tags.library_id=membership.library_id
		WHERE membership.user_id=$1::uuid AND membership.state='active'
		  AND (cardinality($2::text[])=0 OR membership.library_id::text=ANY($2::text[]))
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read catalog text cursor scope: %w", err)
	}
	defer rows.Close()
	parts := []string{"catalog-analysis-projection-scope-v1"}
	for rows.Next() {
		var witness catalogpredicate.TextAuthorityWitness
		if err := rows.Scan(&witness.LibraryID, &witness.AnalysisGeneration, &witness.TaxonomyGeneration, &witness.TagGeneration); err != nil {
			return "", fmt.Errorf("scan catalog text cursor scope: %w", err)
		}
		parts = append(parts, witness.DigestParts()...)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate catalog text cursor scope: %w", err)
	}
	return hashCatalogCursorScopeComponent("catalog-analysis-projection-scope-v1", strings.Join(parts, "\x00")), nil
}
