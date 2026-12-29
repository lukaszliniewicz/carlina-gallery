//go:build integration

package photoplaces_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photoplaces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The map has the position from the present version of the file, or what a person
// has said, which stays when the file changes.
func TestWhereAPhotoIsOnTheMap(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photo-places")
	person := gallery.SignIn(t, gallery.UserID)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.places (place_id, name, other_names, search, country, region_id, population, position) VALUES
			(1, 'Region', '{}', 'region', 'PL', 1, 0, NULL),
			(11, 'Camera town', '{}', 'camera town', 'PL', 1, 1000, ST_MakePoint(20.0, 51.0)::geography),
			(12, 'Other town', '{}', 'other town', 'PL', 1, 1000, ST_MakePoint(19.5, 50.1)::geography)`)
	photo := gallery.AddPhoto(t, testsupport.Original{})

	read := func(found *photodetails.Location) {
		t.Helper()
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			return photoplaces.SaveFromFile(ctx, tx, photo.AssetID, gallery.LibraryID, photo.RevisionID, "media-inspection-v1", found)
		})
	}
	// say is what a person says. Without a point it is the place from the file.
	say := func(point *string, release string) {
		t.Helper()
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO carlina.asset_location_authority_states (asset_id, library_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING`,
				photo.AssetID, gallery.LibraryID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				WITH entry AS (
					INSERT INTO carlina.asset_location_authority_revisions (asset_id, library_id, observed_revision_id, generation, coordinate_mode, manual_point,
						release_policy, supersedes_authority_revision_id, created_by_user_id, created_by_session_id, request_id)
					SELECT asset_id, library_id, $2::uuid, generation + 1, CASE WHEN $3::text IS NULL THEN 'source' ELSE 'manual' END, ST_GeomFromEWKT($3),
						$4, head_authority_revision_id, $5::uuid, $6::uuid, 'test'
					FROM carlina.asset_location_authority_states WHERE asset_id = $1::uuid
					RETURNING *
				)
				UPDATE carlina.asset_location_authority_states AS state SET generation = entry.generation, head_authority_revision_id = entry.authority_revision_id
				FROM entry WHERE state.asset_id = entry.asset_id`,
				photo.AssetID, photo.RevisionID, point, release, person.UserID, person.SessionID); err != nil {
				return err
			}
			return photoplaces.Refresh(ctx, tx, []string{photo.AssetID})
		})
	}
	is := func(when, want string) {
		t.Helper()
		var shown string
		err := pool.QueryRow(t.Context(), `
			SELECT concat_ws(' ', source, release_policy, ST_X(point), ST_Y(point), COALESCE(place.name, 'nowhere'))
			FROM carlina.asset_locations LEFT JOIN carlina.places AS place USING (place_id) WHERE asset_id = $1::uuid`, photo.AssetID).Scan(&shown)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		if shown != want {
			t.Errorf("%s the photo is at %q, want %q", when, shown, want)
		}
	}

	read(&photodetails.Location{Latitude: 50, Longitude: 19})
	is("with a position in the file", "exif exact 19 50 nowhere")
	say(new("SRID=4326;POINT(19.5 50.1)"), "coarse")
	is("with a rounded place", "manual coarse 19.5 50.1 Region")
	photo = gallery.ReplaceOriginal(t, photo.AssetID, testsupport.Original{})
	read(&photodetails.Location{Latitude: 51, Longitude: 20})
	is("with another file", "manual coarse 19.5 50.1 Region")
	say(nil, "exact")
	is("with the place of the file again", "exif exact 20 51 Camera town")
	say(nil, "hidden")
	is("without a place", "")
	say(nil, "exact")
	photo = gallery.ReplaceOriginal(t, photo.AssetID, testsupport.Original{})
	read(nil)
	is("with a file without a position", "")
	say(new("SRID=4326;POINT(151.2 -33.9)"), "exact")
	is("far away from every town", "manual exact 151.2 -33.9 nowhere")

	// Two photos at the same place, of which others may only know the region of one.
	first := photo
	say(new("SRID=4326;POINT(19.5 50.1)"), "exact")
	photo = gallery.AddPhoto(t, testsupport.Original{})
	say(new("SRID=4326;POINT(19.5 50.1)"), "coarse")
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		return photoplaces.Refresh(ctx, tx, []string{first.AssetID, photo.AssetID})
	})
	is("rounded, together with another,", "manual coarse 19.5 50.1 Region")
	photo = first
	is("together with a rounded one,", "manual exact 19.5 50.1 Other town")

	for _, statement := range []string{
		`UPDATE carlina.asset_revision_location_facts SET source_revision = 'rewritten-v1'`,
		`UPDATE carlina.asset_location_authority_revisions SET release_policy = 'hidden'`,
		`DELETE FROM carlina.asset_location_authority_revisions`,
	} {
		if _, err := pool.Exec(t.Context(), statement); err == nil {
			t.Errorf("history can be changed: %s", statement)
		}
	}
}
