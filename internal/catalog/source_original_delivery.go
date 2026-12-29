package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

// SourceOriginalAuthorization contains a revision-bound source projection for
// the HTTP coordinator. It carries no provider path, credential or physical
// temporary-input locator. Authorization is rechecked after the upstream opens.
type SourceOriginalAuthorization struct {
	RevisionID       string
	SourceID         string
	ObjectID         string
	ETag             string
	SourceModifiedAt *time.Time
	Delivery         Delivery
}

func (catalog *BrowserCatalog) AuthorizeSourceOriginal(ctx context.Context, userID, assetID string, requested ByteRange) (SourceOriginalAuthorization, bool, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return SourceOriginalAuthorization{}, false, ErrNotFound
	}
	var authorization SourceOriginalAuthorization
	var purpose string
	var placeWithheld bool
	err := catalog.pool.QueryRow(ctx, `
		SELECT revision.revision_id::text, current_revision_blob.purpose,
			current_revision_blob.sha256, current_revision_blob.byte_length,
			current_revision_blob.media_type, revision.source_filename,
			revision.source_modified_at,
			COALESCE((SELECT sa.source_binding_id::text FROM carlina.source_assets sa
				WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id), ''),
			COALESCE((SELECT sa.source_object_id::text FROM carlina.source_assets sa
				WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id), ''),
			COALESCE((SELECT so.etag FROM carlina.source_assets sa
				JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id
				 AND so.library_id=sa.library_id
				WHERE sa.asset_id=asset.asset_id AND sa.library_id=asset.library_id), ''),
			`+access.PlaceWithheldSQL+`
	`+currentOriginalAuthorizationSQL, assetID, userID).Scan(
		&authorization.RevisionID, &purpose, &authorization.Delivery.SHA256,
		&authorization.Delivery.Bytes, &authorization.Delivery.MediaType,
		&authorization.Delivery.Filename, &authorization.SourceModifiedAt,
		&authorization.SourceID, &authorization.ObjectID, &authorization.ETag, &placeWithheld,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceOriginalAuthorization{}, false, ErrNotFound
	}
	if err != nil {
		return SourceOriginalAuthorization{}, false, fmt.Errorf("authorize source original revision: %w", err)
	}
	if placeWithheld {
		return SourceOriginalAuthorization{}, false, ErrPlaceWithheld
	}
	if purpose != "source" {
		return SourceOriginalAuthorization{}, false, nil
	}
	if authorization.SourceID == "" || authorization.ObjectID == "" || authorization.ETag == "" {
		return SourceOriginalAuthorization{}, false, ErrNotFound
	}
	offset, length, err := normalizeByteRange(requested, authorization.Delivery.Bytes)
	if err != nil {
		return SourceOriginalAuthorization{}, false, err
	}
	if length < 0 {
		length = authorization.Delivery.Bytes
	}
	authorization.Delivery.Offset, authorization.Delivery.Length = offset, length
	authorization.Delivery.Original = true
	return authorization, true, nil
}
