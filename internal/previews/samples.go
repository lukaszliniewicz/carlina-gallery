package previews

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// PhotoToCompare finds a photo in which the qualities look different: of some that this
// person may have, the one whose preview takes the most space for a pixel, because of its
// many details. assetID asks for one photo, and not leaves some out. If it can, it
// chooses one for which the given memory is enough. The Reader is empty.
func (repository *Repository) PhotoToCompare(
	ctx context.Context, userID, assetID string, not []string, memory int64,
) (chosen string, original media.Original, err error) {
	few := 300
	chosen, original, err = repository.photoToCompare(ctx, userID, assetID, not, memory, &few)
	if errors.Is(err, ErrNotFound) && assetID == "" {
		// Most photos can be out of reach, for example on a drive that is not connected.
		return repository.photoToCompare(ctx, userID, assetID, not, memory, nil)
	}
	return chosen, original, err
}

// photoToCompare chooses among a number of photos that it draws, or among all.
func (repository *Repository) photoToCompare(
	ctx context.Context, userID, assetID string, not []string, memory int64, drawn *int,
) (chosen string, original media.Original, err error) {
	rows, err := repository.pool.Query(ctx, `
		WITH candidate AS MATERIALIZED (
			SELECT preview.revision_id, preview.library_id, preview.byte_length::float8 / (preview.width * preview.height) AS details
			FROM carlina.previews AS preview
			WHERE preview.size = 'medium' AND ($2 = '' OR preview.asset_id = NULLIF($2, '')::uuid) AND preview.asset_id <> ALL(COALESCE($3::uuid[], '{}'))
			  AND preview.library_id IN (SELECT library_id FROM carlina.library_memberships WHERE user_id = $1::uuid AND state = 'active')
			ORDER BY random() LIMIT $4
		)
		SELECT asset.asset_id::text, revision.sha256, revision.byte_length, revision.width, revision.height, revision.source_filename, revision.media_type, revision.camera_picture
		FROM candidate
		JOIN `+currentPhoto+` ON revision.revision_id = candidate.revision_id
		JOIN carlina.library_memberships AS membership ON membership.library_id = candidate.library_id AND membership.user_id = $1::uuid
		WHERE `+mayHavePreviews+` AND `+originalWithinReach+` AND NOT `+access.PlaceWithheldSQL+`
		-- A smaller photo has no large preview in full size.
		ORDER BY least(greatest(revision.width, revision.height), 2560) DESC, candidate.details DESC
		LIMIT 300`, userID, assetID, not, drawn)
	if err != nil {
		return "", media.Original{}, fmt.Errorf("find a photo to compare previews: %w", err)
	}
	var least int64
	var filename, mediaType, found string
	var photo media.Original
	_, err = pgx.ForEachRow(rows, []any{&found, &photo.SHA256, &photo.Bytes, &photo.Width, &photo.Height, &filename, &mediaType, &photo.CameraPicture}, func() error {
		descriptor, _ := imageformat.Resolve(filename, mediaType)
		photo.Format = descriptor.Format
		if needed := media.PhotoMemory(photo.Format, photo.Width, photo.Height, false); chosen == "" || least > memory && needed < least {
			chosen, original, least = found, photo, needed
		}
		return nil
	})
	if err != nil {
		return "", media.Original{}, fmt.Errorf("find a photo to compare previews: %w", err)
	}
	if chosen == "" {
		return "", media.Original{}, ErrNotFound
	}
	return chosen, original, nil
}
