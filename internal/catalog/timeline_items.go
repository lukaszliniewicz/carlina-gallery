package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

// TimelineItemSource names a photo and the version that the caller has seen, so
// that a replaced file does not silently become a different picture.
type TimelineItemSource struct {
	AssetID    string
	RevisionID string
	LibraryID  string
}

// LoadCurrentTimelineItems loads photos for the film strip and for search
// results, in the order of sources. Those that this person may not see, or that
// have another version now, are left out. The caller owns the transaction, which
// has to read one snapshot.
func LoadCurrentTimelineItems(ctx context.Context, transaction pgx.Tx, actorUserID string, sources []TimelineItemSource) ([]TimelineItem, error) {
	if transaction == nil {
		return nil, fmt.Errorf("load photos requires a transaction")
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

	rows, err := transaction.Query(ctx, timelineItemsQuerySQL, actorUserID, assetIDs, revisionIDs, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("query photos: %w", err)
	}
	defer rows.Close()
	items := make([]TimelineItem, 0, len(sources))
	for rows.Next() {
		var (
			item         TimelineItem
			inputOrdinal int64
			date         captureDate
		)
		if err := rows.Scan(
			&inputOrdinal, &item.AssetID, &item.RevisionID, &item.LibraryID,
			&item.LibraryName, &item.Filename, &item.Width, &item.Height,
			&item.CreatedAt, &date.local, &date.source, &date.precision, &date.offset, &item.SortAt,
			&item.DateBasis, &item.CaptureRank, &item.SortFilename,
		); err != nil {
			return nil, fmt.Errorf("scan photos at source %d: %w", inputOrdinal, err)
		}
		item.CreatedAt = item.CreatedAt.UTC()
		item.SortAt = item.SortAt.UTC()
		date.addTo(&item)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate photos: %w", err)
	}
	if err := loadPreviews(ctx, transaction, items); err != nil {
		return nil, err
	}
	return items, nil
}

// The caller supplies a bounded, ordered member frontier. Keeping the
// requested arrays in a CTE avoids page skipping and lets PostgreSQL use the current
// asset/revision and source-visibility indexes while preserving that order.
const timelineItemsQuerySQL = `
WITH requested AS (
	SELECT asset_id, revision_id, library_id, input_ordinal
	FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY
		AS request(asset_id, revision_id, library_id, input_ordinal)
), current_items AS (
	SELECT requested.input_ordinal,
		asset.asset_id::text, revision.revision_id::text,
		library.library_id::text, library.name, revision.source_filename,
		revision.width, revision.height, asset.created_at, capture_effective.captured_local,
		capture_effective.capture_provenance, capture_effective.precision, capture_effective.offset_minutes,
		CASE WHEN capture_effective.captured_at IS NOT NULL THEN 'capture' ELSE 'import_fallback' END AS date_basis,
		CASE WHEN capture_effective.captured_at IS NULL THEN 1 ELSE 0 END AS capture_rank,
		COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at,
		lower(normalize(revision.source_filename, NFC)) AS filename_sort_key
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
	width, height, created_at, captured_local, capture_provenance,
	precision, offset_minutes, sort_at, date_basis, capture_rank,
	filename_sort_key
FROM current_items
ORDER BY input_ordinal ASC`
