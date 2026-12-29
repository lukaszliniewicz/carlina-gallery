package photolist

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// PlaceName is a place without its photos.
type PlaceName struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
}

// Town has the photos of a town or village. Who may only know the region sees the
// photos of all its towns as those of the region.
type Town struct {
	PlaceName
	Region  *PlaceName `json:"region,omitempty"`
	Country string     `json:"country"`
	Photos  int        `json:"photos"`
}

// PlacesOfPhotos returns all places where a person has photos, those with the most first.
func (repository *Repository) PlacesOfPhotos(ctx context.Context, userID string) ([]Town, error) {
	towns := []Town{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		person := search.argument(userID)
		rows, _ := search.query(ctx, `
			SELECT shown.place_id, shown.name, region.place_id, region.name, shown.country, sum(used.photos)
			FROM (
				SELECT location.library_id, location.place_id, count(*) AS photos
				FROM carlina.listed_photos AS photo JOIN carlina.asset_locations AS location USING (revision_id)
				WHERE `+search.where+` GROUP BY 1, 2
			) AS used
			JOIN carlina.library_memberships AS membership ON membership.library_id = used.library_id AND membership.user_id = `+person+`::uuid
			JOIN carlina.places AS place ON place.place_id = used.place_id
			JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
			LEFT JOIN carlina.places AS region ON region.place_id = shown.region_id AND region.place_id <> shown.place_id
			GROUP BY 1, 2, 3, 4, 5 ORDER BY 6 DESC, 2, 1`)
		var town Town
		var region *int32
		var regionName *string
		_, err = pgx.ForEachRow(rows, []any{&town.ID, &town.Name, &region, &regionName, &town.Country, &town.Photos}, func() error {
			if town.Region = nil; region != nil {
				town.Region = &PlaceName{*region, *regionName}
			}
			towns = append(towns, town)
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list the places of photos: %w", err)
	}
	return towns, nil
}
