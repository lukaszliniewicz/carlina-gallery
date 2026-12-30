// Package placenames says where a photo was taken, from a list of places that is
// part of the program. No position leaves the server.
//
// scripts/make_places.py makes the list from GeoNames.
package placenames

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"
)

//go:embed places.tsv.gz
var list []byte

// PhotoPlaceSQL finds the place of a photo. "location" has its point and its
// release_policy, as in carlina.asset_locations.
//
// A town is a circle. Its radius is 1 km, and 6 m more for the root of its
// population: 1.1 km for a village of 500, 3 km for 100,000 people and 7 km for a
// million. A photo belongs to the place whose centre is the fewest radii away.
// So it is in Warsaw 11 km from the centre, if there is no village within 2 km.
// More than 20 km from everything, a photo has no place.
//
// If the photo may only be released roughly, its place is the region.
const PhotoPlaceSQL = `(
	SELECT CASE location.release_policy WHEN 'exact' THEN place.place_id WHEN 'coarse' THEN place.region_id END
	FROM carlina.places AS place
	WHERE ST_DWithin(place.position, location.point::geography, 20000, false)
	ORDER BY ST_Distance(place.position, location.point::geography, false) / (1000 + 6 * sqrt(place.population)), place.place_id
	LIMIT 1)`

// ShownPlaceSQL is the ID of what a person may know of "place", the place of a
// photo, as a member of its library ("membership"). A person who gets rounded
// positions sees the region, because the name of a village would say more.
//
// Names, searches, suggestions and numbers all have to start from this ID.
const ShownPlaceSQL = `CASE membership.location_precision WHEN 'exact' THEN place.place_id WHEN 'coarse' THEN place.region_id END`

// Fill brings carlina.places up to date with the list in this program, and the
// place of every photo with it.
func Fill(ctx context.Context, pool *pgxpool.Pool) error {
	return fill(ctx, pool, list)
}

func fill(ctx context.Context, pool *pgxpool.Pool, list []byte) error {
	sum := sha256.Sum256(list)
	version := hex.EncodeToString(sum[:])
	err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
		var present *string
		// The lock lets a second program wait, and then find the work done.
		if err := transaction.QueryRow(ctx, `SELECT places_version FROM carlina.installation FOR UPDATE`).Scan(&present); err != nil {
			return err
		}
		if present != nil && *present == version {
			return nil
		}
		if _, err := transaction.Exec(ctx, `
			CREATE TEMPORARY TABLE listed (place_id integer, name text, other_names jsonb, search text, country text,
				region_id integer, population integer, latitude double precision, longitude double precision) ON COMMIT DROP`); err != nil {
			return err
		}
		places, err := read(list)
		if err != nil {
			return err
		}
		if _, err := transaction.CopyFrom(ctx, pgx.Identifier{"listed"}, []string{"place_id", "name", "other_names", "search",
			"country", "region_id", "population", "latitude", "longitude"}, pgx.CopyFromFunc(places)); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `
			INSERT INTO carlina.places AS present (place_id, name, other_names, search, country, region_id, population, position)
			SELECT place_id, name, other_names, search, country, region_id, population, ST_MakePoint(longitude, latitude)::geography
			FROM listed
			ON CONFLICT (place_id) DO UPDATE
			SET (name, other_names, search, country, region_id, population, position) = ROW (EXCLUDED.name, EXCLUDED.other_names,
				EXCLUDED.search, EXCLUDED.country, EXCLUDED.region_id, EXCLUDED.population, EXCLUDED.position)
			WHERE present IS DISTINCT FROM EXCLUDED;
			UPDATE carlina.places SET position = NULL
			WHERE position IS NOT NULL AND place_id NOT IN (SELECT place_id FROM listed);
			ANALYZE carlina.places`)
		if err != nil {
			return err
		}
		// A photo that is imported at this moment has a place of the former list. The lock
		// waits for it, and whatever comes later waits for the new list.
		if _, err := transaction.Exec(ctx, `LOCK TABLE carlina.asset_locations IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.asset_locations AS photo SET place_id = found.place_id
			FROM (SELECT revision_id, `+PhotoPlaceSQL+` AS place_id FROM carlina.asset_locations AS location) AS found
			WHERE found.revision_id = photo.revision_id AND found.place_id IS DISTINCT FROM photo.place_id`); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `UPDATE carlina.installation SET places_version = $1`, version)
		return err
	})
	if err != nil {
		return fmt.Errorf("fill the list of places: %w", err)
	}
	return nil
}

// read returns a function that gives the next row of the list, and nil at the
// end. A line has the ID, the name, other names as JSON and the country. A town
// also has the ID of its region, its population, latitude and longitude.
func read(list []byte) (func() ([]any, error), error) {
	unpacked, err := gzip.NewReader(bytes.NewReader(list))
	if err != nil {
		return nil, err
	}
	lines := bufio.NewScanner(unpacked)
	number := 0
	return func() ([]any, error) {
		for lines.Scan() {
			number++
			if strings.HasPrefix(lines.Text(), "#") {
				continue
			}
			row, err := parse(strings.Split(lines.Text(), "\t"))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", number, err)
			}
			return row, nil
		}
		return nil, lines.Err()
	}, nil
}

func parse(fields []string) ([]any, error) {
	if len(fields) != 4 && len(fields) != 8 {
		return nil, fmt.Errorf("%d fields", len(fields))
	}
	id, err := strconv.Atoi(fields[0])
	if err != nil {
		return nil, err
	}
	other := map[string]string{}
	if fields[2] != "" {
		if err := json.Unmarshal([]byte(fields[2]), &other); err != nil {
			return nil, err
		}
	}
	names := []string{Searchable(fields[1])}
	for _, name := range other {
		names = append(names, Searchable(name))
	}
	slices.Sort(names)
	row := []any{id, fields[1], other, strings.Join(slices.Compact(names), "\n"), fields[3], id, 0, nil, nil}
	if len(fields) == 4 {
		return row, nil
	}
	population, err := strconv.Atoi(fields[5])
	latitude, latitudeErr := strconv.ParseFloat(fields[6], 64)
	longitude, longitudeErr := strconv.ParseFloat(fields[7], 64)
	if err := errors.Join(err, latitudeErr, longitudeErr); err != nil {
		return nil, err
	}
	row[5], row[6], row[7], row[8] = nil, population, latitude, longitude
	if fields[4] != "" {
		if row[5], err = strconv.Atoi(fields[4]); err != nil {
			return nil, err
		}
	}
	return row, nil
}

var letters = strings.NewReplacer("ł", "l", "ø", "o", "đ", "d", "ð", "d", "ı", "i", "ə", "a", "ħ", "h",
	"ß", "ss", "æ", "ae", "œ", "oe", "þ", "th", "-", " ", "–", " ", "’", "'", "‘", "'", "ʻ", "'")

// Searchable is how carlina.places.search has a name: "Łódź" is "lodz". What a
// person looks for has to be written in the same way.
func Searchable(name string) string {
	return letters.Replace(strings.Map(func(letter rune) rune {
		if unicode.Is(unicode.Mn, letter) {
			return -1
		}
		return letter
	}, norm.NFD.String(strings.ToLower(name))))
}

// Place is a town or village that a person can choose.
type Place struct {
	ID      int32  `json:"id"`
	Name    string `json:"name"`
	Region  string `json:"region,omitempty"`
	Country string `json:"country"`
}

// Find returns the largest places with a name that begins with the text, in any
// language. Regions are not among them, because they have no position.
func Find(ctx context.Context, pool *pgxpool.Pool, text string) ([]Place, error) {
	text = Searchable(strings.Join(strings.Fields(text), " "))
	if text == "" {
		return []Place{}, nil
	}
	rows, _ := pool.Query(ctx, `
		SELECT place.place_id, place.name, COALESCE(region.name, ''), place.country
		FROM carlina.places AS place LEFT JOIN carlina.places AS region ON region.place_id = place.region_id
		WHERE place.position IS NOT NULL AND strpos(E'\n' || place.search, E'\n' || $1) > 0
		ORDER BY place.population DESC, place.place_id LIMIT 8`, text)
	places, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Place])
	if err != nil {
		return nil, fmt.Errorf("find places by name: %w", err)
	}
	return places, nil
}
