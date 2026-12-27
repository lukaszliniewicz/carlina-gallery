package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

// AlbumItemSource is the current-revision fence selected by the album
// repository. Album membership itself remains owned by internal/albums; the
// catalog revalidates the asset, revision, library membership, and source
// visibility before exposing a TimelineItem.
//
// RevisionID is deliberately required. A member names a logical asset, but a
// caller must bind the projection to the current revision it observed so a
// replacement cannot silently turn a page into a different media object.
type AlbumItemSource struct {
	AssetID    string
	RevisionID string
	LibraryID  string
}

// LoadCurrentTimelineItems loads the safe current catalog projection for an
// album member frontier. The transaction must be a repeatable-read snapshot
// owned by the caller. Rows are returned in exactly the order of sources;
// missing, replaced, hidden, trashed, unready, or otherwise unauthorized
// members are omitted without distinguishing the reason.
//
// This function intentionally does not commit or lock. Album membership and
// ordinal/cursor handling belong to internal/albums. The effective capture
// selector is shared with Timeline/Folders, and derivatives are hydrated only
// after the same current asset/revision/source projection has been selected.
func LoadCurrentTimelineItems(ctx context.Context, transaction pgx.Tx, actorUserID string, sources []AlbumItemSource) ([]TimelineItem, error) {
	if transaction == nil {
		return nil, fmt.Errorf("load album items requires a transaction")
	}
	actorUserID = strings.ToLower(strings.TrimSpace(actorUserID))
	if !uuidPattern.MatchString(actorUserID) {
		return nil, ErrAccessDenied
	}
	if len(sources) == 0 {
		return []TimelineItem{}, nil
	}
	assetIDs := make([]string, len(sources))
	revisionIDs := make([]string, len(sources))
	libraryIDs := make([]string, len(sources))
	for index, source := range sources {
		assetIDs[index] = strings.ToLower(strings.TrimSpace(source.AssetID))
		revisionIDs[index] = strings.ToLower(strings.TrimSpace(source.RevisionID))
		libraryIDs[index] = strings.ToLower(strings.TrimSpace(source.LibraryID))
		if !uuidPattern.MatchString(assetIDs[index]) ||
			!uuidPattern.MatchString(revisionIDs[index]) ||
			!uuidPattern.MatchString(libraryIDs[index]) {
			return nil, ErrNotFound
		}
	}

	rows, err := transaction.Query(ctx, albumItemsQuerySQL, actorUserID, assetIDs, revisionIDs, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("query album item projection: %w", err)
	}
	defer rows.Close()
	items := make([]TimelineItem, 0, len(sources))
	for rows.Next() {
		var (
			item              TimelineItem
			inputOrdinal      int64
			capturedAt        pgtype.Timestamptz
			capturedLocal     pgtype.Timestamp
			captureProvenance pgtype.Text
			captureTimezone   pgtype.Text
			capturePrecision  pgtype.Text
			captureOffset     pgtype.Int2
		)
		if err := rows.Scan(
			&inputOrdinal, &item.AssetID, &item.RevisionID, &item.LibraryID,
			&item.LibraryName, &item.Filename, &item.Width, &item.Height,
			&capturedAt, &item.CreatedAt, &capturedLocal, &captureProvenance,
			&captureTimezone, &capturePrecision, &captureOffset, &item.SortAt,
			&item.DateBasis, &item.CaptureRank, &item.SortFilename,
			&item.FocalX, &item.FocalY,
		); err != nil {
			return nil, fmt.Errorf("scan album item projection at source %d: %w", inputOrdinal, err)
		}
		if capturedAt.Valid {
			captured := capturedAt.Time.UTC()
			item.CapturedAt = &captured
		}
		item.CreatedAt = item.CreatedAt.UTC()
		item.SortAt = item.SortAt.UTC()
		// Album responses are a new projection, so they opt into the exact
		// current compact v3 provenance vocabulary. This still excludes all
		// raw facts and keeps unresolved local wall times out of UTC fields.
		projectionAllowed := captureProvenance.Valid && captureFactProjectionAllowed(captureProvenance.String, true, true)
		if capturedLocal.Valid && projectionAllowed {
			item.CapturedLocal = capturedLocal.Time.Format("2006-01-02T15:04:05.999999999")
		}
		if projectionAllowed {
			item.CaptureProvenance = captureProvenance.String
		}
		if projectionAllowed && captureTimezone.Valid {
			item.CaptureTimezone = captureTimezone.String
		}
		if projectionAllowed && capturePrecision.Valid {
			item.CapturePrecision = capturePrecision.String
		}
		if projectionAllowed && captureOffset.Valid {
			offset := captureOffset.Int16
			item.CaptureOffsetMinutes = &offset
		}
		item.Derivatives = make([]GalleryDerivative, 0)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate album item projection: %w", err)
	}
	if err := loadTimelineDerivatives(ctx, transaction, items); err != nil {
		return nil, err
	}
	return items, nil
}

// The caller supplies a bounded, ordered member frontier. Keeping the
// requested arrays in a CTE avoids page skipping and lets PostgreSQL use the current
// asset/revision and source-visibility indexes while preserving that order.
// effectiveCaptureDateSelectorSQL is intentionally reused verbatim: an
// unresolved wall time yields captured_at NULL and is never used as a UTC
// ordering/range fact.
const albumItemsQuerySQL = `
WITH requested AS (
	SELECT asset_id, revision_id, library_id, input_ordinal
	FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY
		AS request(asset_id, revision_id, library_id, input_ordinal)
), album_items AS (
	SELECT requested.input_ordinal,
		asset.asset_id::text, revision.revision_id::text,
		library.library_id::text, library.name, revision.source_filename,
		revision.width, revision.height, capture_effective.captured_at,
		asset.created_at, capture_effective.captured_local,
		capture_effective.capture_provenance, capture_effective.capture_timezone,
		capture_effective.precision, capture_effective.offset_minutes,
		CASE WHEN capture_effective.captured_at IS NOT NULL THEN 'capture' ELSE 'import_fallback' END AS date_basis,
		CASE WHEN capture_effective.captured_at IS NULL THEN 1 ELSE 0 END AS capture_rank,
		COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at,
		lower(normalize(revision.source_filename, NFC)) AS filename_sort_key,
		asset.focal_x, asset.focal_y
	FROM requested
	JOIN carlina.assets AS asset
	  ON asset.asset_id = requested.asset_id::uuid
	 AND asset.library_id = requested.library_id::uuid
	 AND asset.current_revision_id = requested.revision_id::uuid
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = requested.revision_id::uuid
	 AND revision.asset_id = asset.asset_id
	 AND revision.library_id = asset.library_id
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = revision.blob_id
	 AND current_revision_blob.library_id = revision.library_id
	JOIN carlina.libraries AS library
	  ON library.library_id = asset.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid
	 AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id
	 AND gallery_user.state = 'active'
` + effectiveCaptureDateSelectorSQL + `
	WHERE asset.state = 'active'
	  AND revision.state = 'ready'
	  AND current_revision_blob.state = 'available'
	  AND current_revision_blob.purpose IN ('original', 'cache', 'source')
	  AND ` + access.CurrentAssetSourceVisibilitySQL + `
)
SELECT input_ordinal, asset_id, revision_id, library_id, name, source_filename,
	width, height, captured_at, created_at, captured_local, capture_provenance,
	capture_timezone, precision, offset_minutes, sort_at, date_basis, capture_rank,
	filename_sort_key, focal_x, focal_y
FROM album_items
ORDER BY input_ordinal ASC`
