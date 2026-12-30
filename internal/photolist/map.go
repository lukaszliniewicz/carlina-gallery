package photolist

import (
	"context"
	"fmt"
	"math"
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

// wholeCells is the box with the rest of the cells that it cuts through. There are
// so many cells in each direction.
func (box Box) wholeCells(cells float64) Box {
	column := func(longitude float64) float64 { return math.Floor((longitude + 180) / 360 * cells) }
	meridian := func(column float64) float64 { return min(180, column/cells*360-180) }
	row := func(latitude float64) float64 {
		latitude = max(-endOfMap, min(endOfMap, latitude))
		return math.Floor((0.5 - math.Asinh(math.Tan(latitude*math.Pi/180))/(2*math.Pi)) * cells)
	}
	parallel := func(row float64) float64 { return math.Atan(math.Sinh(2*math.Pi*(0.5-row/cells))) * 180 / math.Pi }

	whole := Box{West: meridian(column(box.West)), East: meridian(column(box.East) + 1), North: 90, South: -90}
	if first := row(box.North); first > row(90) {
		whole.North = parallel(first)
	}
	if last := row(box.South); last < row(-90) {
		whole.South = parallel(last + 1)
	}
	// Rounding must not leave out the edge of the box itself.
	whole.West, whole.East = min(whole.West, box.West), max(whole.East, box.East)
	whole.South, whole.North = min(whole.South, box.South), max(whole.North, box.North)
	if box.West > box.East && whole.West <= whole.East { // it goes round the whole world
		whole.West, whole.East = -180, 180
	}
	return whole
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
	// Web Mercator ends at this latitude, where the world is a square.
	endOfMap = 85.05
)

// Map puts the photos in a box into groups, the largest first. The groups are fixed
// cells of the world, and one at the edge of the box also has its photos outside, so
// they stay the same while somebody moves the map. Whoever only gets rounded
// positions gets groups of those.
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
		inWorld := cellsOfWorld * float64(int(1)<<zoom)
		inside, near := box.contains(search), box.wholeCells(inWorld).contains(search)
		viewer, cells, end := search.argument(userID), search.argument(inWorld), fmt.Sprint(endOfMap)
		rows, _ := search.query(ctx, `
			WITH located AS MATERIALIZED (
				SELECT photo.asset_id, photo.taken_at, ST_X(shown.point) AS x, ST_Y(shown.point) AS y, `+inside+` AS inside
				FROM carlina.listed_photos AS photo
				JOIN carlina.asset_locations AS location ON location.revision_id = photo.revision_id
				JOIN carlina.library_memberships AS membership ON membership.library_id = location.library_id AND membership.user_id = `+viewer+`::uuid
				CROSS JOIN LATERAL (SELECT `+shownPointSQL+` AS point) AS shown
				WHERE `+search.where+` AND `+notHiddenSQL+` AND `+near+`
			)
			SELECT sum(count(*) FILTER (WHERE inside)) OVER ()::integer, count(*)::integer, avg(y), avg(x), min(x), min(y), max(x), max(y),
				(array_agg(asset_id::text ORDER BY taken_at DESC, asset_id))[1]
			FROM located
			GROUP BY floor((x + 180) / 360 * `+cells+`), floor((0.5 - asinh(tan(radians(greatest(-`+end+`, least(`+end+`, y))))) / (2 * pi())) * `+cells+`)
			HAVING bool_or(inside)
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
