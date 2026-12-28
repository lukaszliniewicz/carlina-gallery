package photochanges

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photoplaces"
)

type point struct{ latitude, longitude float64 }

// location is a position, a town, no place at all, or none of these for the place
// from the file.
type location struct {
	point *point
	place int
	none  bool
}

const errNoTown = photolist.InputError("this place is not on the list of towns")

func (placing *location) rules() rules { return rules{photos: 1000, who: correctors} }

func (placing *location) prepare(ctx context.Context, service *Service, _ Actor, _ []string) error {
	if placing.place == 0 {
		return nil
	}
	placing.point = &point{}
	err := service.pool.QueryRow(ctx, `
		SELECT ST_Y(position::geometry), ST_X(position::geometry) FROM carlina.places WHERE place_id = $1 AND position IS NOT NULL`,
		placing.place).Scan(&placing.point.latitude, &placing.point.longitude)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoTown
	}
	return err
}

// position is what a person has said about the place of a photo.
type position struct {
	// point is nil for the place from the file.
	point *point
	// release says whether others get to know the place: "exact", "coarse" or
	// "hidden". Hidden is a photo without a place.
	release string
}

func (position position) undo() any {
	switch {
	case position.release == "hidden":
		return map[string]any{"none": true}
	case position.point != nil:
		return map[string]any{"latitude": position.point.latitude, "longitude": position.point.longitude}
	}
	return nil
}

func (placing *location) apply(ctx context.Context, batch *batch) error {
	// Before a photo lost its place, somebody may have wanted it to be rounded.
	rows, _ := batch.Query(ctx, `
		SELECT asset.asset_id::text, COALESCE(entry.release_policy, 'exact'), COALESCE((
				SELECT shown.release_policy FROM carlina.asset_location_authority_revisions AS shown
				WHERE shown.asset_id = asset.asset_id AND shown.release_policy <> 'hidden' ORDER BY shown.generation DESC LIMIT 1), 'exact'),
			ST_Y(entry.manual_point), ST_X(entry.manual_point), membership.location_precision = 'exact'
		FROM carlina.assets AS asset
		JOIN carlina.library_memberships AS membership ON membership.library_id = asset.library_id AND membership.user_id = $2::uuid
		LEFT JOIN carlina.asset_location_authority_states AS state ON state.asset_id = asset.asset_id
		LEFT JOIN carlina.asset_location_authority_revisions AS entry ON entry.authority_revision_id = state.head_authority_revision_id
		WHERE asset.asset_id = ANY($1::uuid[])`, batch.ids(), batch.actor.UserID)
	type present struct {
		position
		shown string
		exact bool
	}
	now := map[string]present{}
	var id string
	var latitude, longitude *float64
	var photo present
	if _, err := pgx.ForEachRow(rows, []any{&id, &photo.release, &photo.shown, &latitude, &longitude, &photo.exact}, func() error {
		photo.point = nil
		if latitude != nil && longitude != nil {
			photo.point = &point{*latitude, *longitude}
		}
		now[id] = photo
		return nil
	}); err != nil {
		return err
	}
	var ids, releases []string
	var latitudes, longitudes []*float64
	for _, photo := range batch.photos {
		before := now[photo.ID]
		if !before.exact {
			// The undo would tell them more than they may know.
			batch.refuse(photo.ID, NotAllowed)
			continue
		}
		after := position{placing.point, before.shown}
		if placing.none {
			after.release = "hidden"
		}
		if equal(after.point, before.point) && after.release == before.release {
			batch.unchanged++
			continue
		}
		undo := map[string]any{"location": before.undo()}
		if !batch.leave(photo.ID, undo, map[string]any{"location": after.undo()}) {
			continue
		}
		ids, releases = append(ids, photo.ID), append(releases, after.release)
		latitude, longitude = nil, nil
		if after.point != nil {
			latitude, longitude = &after.point.latitude, &after.point.longitude
		}
		latitudes, longitudes = append(latitudes, latitude), append(longitudes, longitude)
		batch.done(photo.ID, undo)
	}
	if len(ids) == 0 {
		return nil
	}
	arguments := batch.named(pgx.NamedArgs{"photos": ids, "releases": releases, "latitudes": latitudes, "longitudes": longitudes})
	for _, statement := range []string{`
		INSERT INTO carlina.asset_location_authority_states (asset_id, library_id)
		SELECT asset_id, library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[])
		ON CONFLICT DO NOTHING`, `
		INSERT INTO carlina.asset_location_authority_revisions (asset_id, library_id, observed_revision_id, generation,
			coordinate_mode, manual_point, release_policy, supersedes_authority_revision_id, ` + entryColumns + `)
		SELECT asset.asset_id, asset.library_id, asset.current_revision_id, state.generation + 1,
			CASE WHEN wanted.latitude IS NULL THEN 'source' ELSE 'manual' END, ST_SetSRID(ST_MakePoint(wanted.longitude, wanted.latitude), 4326), wanted.release,
			state.head_authority_revision_id, ` + entryValues + `
		FROM unnest(@photos::uuid[], @releases::text[], @latitudes::float8[], @longitudes::float8[]) AS wanted (asset_id, release, latitude, longitude)
		JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id
		JOIN carlina.asset_location_authority_states AS state ON state.asset_id = wanted.asset_id`, `
		UPDATE carlina.asset_location_authority_states AS state
		SET generation = entry.generation, head_authority_revision_id = entry.authority_revision_id, updated_at = clock_timestamp()
		FROM carlina.asset_location_authority_revisions AS entry
		WHERE state.asset_id = ANY(@photos::uuid[]) AND entry.asset_id = state.asset_id AND entry.generation = state.generation + 1`,
	} {
		if _, err := batch.Exec(ctx, statement, arguments); err != nil {
			return err
		}
	}
	return photoplaces.Refresh(ctx, batch.Tx, ids)
}
