// Package photoplaces puts photos on the map. The position comes from the file until
// a person says something else.
package photoplaces

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// SaveFromFile keeps the position that is in a version of a file, if there is one,
// and puts the photo on the map again.
func SaveFromFile(ctx context.Context, tx pgx.Tx, assetID, libraryID, revisionID, readBy string, found *photodetails.Location) error {
	if found != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.asset_revision_location_facts (revision_id, asset_id, library_id, source_revision, point)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, ST_SetSRID(ST_MakePoint($5, $6), 4326)) ON CONFLICT (revision_id) DO NOTHING`,
			revisionID, assetID, libraryID, readBy, found.Longitude, found.Latitude); err != nil {
			return fmt.Errorf("save the position from a file: %w", err)
		}
	}
	return Refresh(ctx, tx, []string{assetID})
}

// Refresh puts photos on the map where they belong, for the version of the file
// that is now shown. It is needed whenever a place changes, and whenever another
// version becomes the current one.
func Refresh(ctx context.Context, tx pgx.Tx, assetIDs []string) error {
	_, err := tx.Exec(ctx, `
		WITH location AS MATERIALIZED (
			SELECT * FROM (
				SELECT asset.current_revision_id AS revision_id, asset.asset_id, asset.library_id, COALESCE(entry.release_policy, 'exact') AS release_policy,
					entry.coordinate_mode IS NOT DISTINCT FROM 'manual' AS by_person,
					CASE entry.coordinate_mode WHEN 'manual' THEN entry.manual_point ELSE fact.point END AS point
				FROM carlina.assets AS asset
				LEFT JOIN carlina.asset_location_authority_states AS state ON state.asset_id = asset.asset_id
				LEFT JOIN carlina.asset_location_authority_revisions AS entry ON entry.authority_revision_id = state.head_authority_revision_id
				LEFT JOIN carlina.asset_revision_location_facts AS fact ON fact.revision_id = asset.current_revision_id
				WHERE asset.asset_id = ANY($1::uuid[])
			) AS known WHERE point IS NOT NULL AND release_policy <> 'hidden'
		), town AS MATERIALIZED (
			-- Many photos can be at the same place, for example if somebody has put them there.
			SELECT point, release_policy, `+placenames.PhotoPlaceSQL+` AS place_id FROM (SELECT DISTINCT point, release_policy FROM location) AS location
		), gone AS (
			DELETE FROM carlina.asset_locations WHERE asset_id = ANY($1::uuid[]) AND revision_id NOT IN (SELECT revision_id FROM location)
		)
		INSERT INTO carlina.asset_locations AS present (revision_id, asset_id, library_id, source, source_revision, point, release_policy, place_id)
		SELECT revision_id, asset_id, library_id, CASE WHEN by_person THEN 'manual' ELSE 'exif' END,
			CASE WHEN by_person THEN 'location-authority-v1' ELSE 'exif-location-v1' END, point, release_policy, place_id
		FROM location JOIN town USING (point, release_policy)
		ON CONFLICT (revision_id) DO UPDATE SET source = EXCLUDED.source, source_revision = EXCLUDED.source_revision, point = EXCLUDED.point,
			release_policy = EXCLUDED.release_policy, place_id = EXCLUDED.place_id,
			updated_at = clock_timestamp()`, assetIDs)
	if err != nil {
		return fmt.Errorf("put photos on the map: %w", err)
	}
	return nil
}
