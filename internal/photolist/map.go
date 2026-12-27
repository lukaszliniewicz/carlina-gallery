package photolist

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A Box is an area between two meridians and two parallels, in degrees. West can
// be larger than East, then it lies across the date line. What is on its edge is
// in it.
type Box struct{ West, South, East, North float64 }

var world = Box{-180, -90, 180, 90}

// ParseBox reads "west,south,east,north". No text means the whole world.
func ParseBox(text string) (Box, error) {
	if text == "" {
		return world, nil
	}
	box := world
	sides := []*float64{&box.West, &box.South, &box.East, &box.North}
	parts := strings.Split(text, ",")
	valid := len(parts) == len(sides)
	for index := 0; valid && index < len(sides); index++ {
		var err error
		*sides[index], err = strconv.ParseFloat(parts[index], 64)
		valid = err == nil
	}
	if !valid || !box.valid() {
		return Box{}, InputError(`the box has to be "west,south,east,north" in degrees`)
	}
	return box, nil
}

func (box Box) valid() bool {
	within := func(value, limit float64) bool { return value >= -limit && value <= limit }
	return within(box.West, 180) && within(box.East, 180) && within(box.South, 90) && within(box.North, 90) && box.South <= box.North
}

// contains is about the position "shown.point".
func (box Box) contains(search *search) string {
	operator := "AND"
	if box.West > box.East {
		operator = "OR"
	}
	return fmt.Sprintf("ST_Y(shown.point) BETWEEN %s AND %s AND (ST_X(shown.point) >= %s %s ST_X(shown.point) <= %s)",
		search.argument(box.South), search.argument(box.North), search.argument(box.West), operator, search.argument(box.East))
}

type Map struct {
	// Photos counts all in the box, also those that are in no group.
	Photos int     `json:"photos"`
	Groups []Group `json:"groups"`
}

// Group is some photos that lie near each other.
type Group struct {
	Photos int `json:"photos"`
	// Latitude and Longitude are the middle of the photos.
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	// Box holds all of them, as west, south, east and north. As a condition it finds
	// them again.
	Box [4]float64 `json:"box"`
	// Photo is the newest one.
	Photo Photo `json:"photo"`
}

const (
	maximumZoom   = 20
	maximumGroups = 500
	// A cell has 80 pixels of a world that has 512 pixels and doubles with each zoom,
	// as in the map of the pages.
	cellsOfWorld = 512.0 / 80
)

// Map puts the photos in a box into groups, the largest first. The groups are fixed
// cells of the world, so they stay the same while somebody moves the map. Whoever
// only gets rounded positions gets groups of those.
func (repository *Repository) Map(ctx context.Context, userID string, selection Selection, box Box, zoom int) (Map, error) {
	if zoom < 0 || zoom > maximumZoom {
		return Map{}, InputError(fmt.Sprintf("the zoom has to be from 0 to %d", maximumZoom))
	}
	found := Map{Groups: []Group{}}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		inside, viewer, cells := box.contains(search), search.argument(userID), search.argument(cellsOfWorld*float64(int(1)<<zoom))
		rows, _ := search.query(ctx, `
			WITH located AS MATERIALIZED (
				SELECT photo.asset_id, photo.taken_at, ST_X(shown.point) AS x, ST_Y(shown.point) AS y
				FROM carlina.listed_photos AS photo
				JOIN carlina.asset_locations AS location ON location.revision_id = photo.revision_id
				JOIN carlina.library_memberships AS membership ON membership.library_id = location.library_id AND membership.user_id = `+viewer+`::uuid
				CROSS JOIN LATERAL (SELECT `+shownPointSQL+` AS point) AS shown
				WHERE `+search.where+` AND `+notHiddenSQL+` AND `+inside+`
			)
			SELECT sum(count(*)) OVER ()::integer, count(*)::integer, avg(y), avg(x), min(x), min(y), max(x), max(y),
				(array_agg(asset_id::text ORDER BY taken_at DESC, asset_id))[1]
			FROM located
			-- Web Mercator ends at 85.05 degrees, where the world is a square.
			GROUP BY floor((x + 180) / 360 * `+cells+`), floor((0.5 - asinh(tan(radians(greatest(-85.05, least(85.05, y))))) / (2 * pi())) * `+cells+`)
			ORDER BY count(*) DESC, min(x), min(y) LIMIT `+strconv.Itoa(maximumGroups))
		var newest []string
		var group Group
		var id string
		if _, err := pgx.ForEachRow(rows, []any{&found.Photos, &group.Photos, &group.Latitude, &group.Longitude,
			&group.Box[0], &group.Box[1], &group.Box[2], &group.Box[3], &id}, func() error {
			found.Groups, newest = append(found.Groups, group), append(newest, id)
			return nil
		}); err != nil {
			return fmt.Errorf("put the photos of a map into groups: %w", err)
		}
		photos, err := Load(ctx, transaction, userID, newest)
		if err != nil {
			return err
		}
		loaded := map[string]Photo{}
		for _, photo := range photos {
			loaded[photo.ID] = photo
		}
		// If the list of photos is behind, the loader can leave one out.
		groups := found.Groups[:0]
		for index, group := range found.Groups {
			var shown bool
			if group.Photo, shown = loaded[newest[index]]; shown {
				groups = append(groups, group)
			}
		}
		found.Groups = groups
		return nil
	})
	return found, err
}
