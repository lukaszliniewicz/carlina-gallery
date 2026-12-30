package people

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

const (
	// sampleOfPerson is enough of somebody's exemplars to find out who may be like them.
	sampleOfPerson = 20
	// closestPeople is how many of those are compared properly, and maximumAlike how many
	// somebody gets to see.
	closestPeople, maximumAlike = 80, 24
	placesOfPerson              = 3
)

// Setting says when and where the photos of somebody were taken, as far as a member of
// the library may know it.
type Setting struct {
	// First and Last are days, and empty if no photo has a date.
	First string `json:"first,omitempty"`
	Last  string `json:"last,omitempty"`
	// Places are the towns with the most photos.
	Places []string `json:"places,omitempty"`
}

// Alike is somebody who may be the same person as another one.
type Alike struct {
	Group
	Setting
	// Likeness is 1 for the same face. What it says depends on the model.
	Likeness float64 `json:"likeness"`
}

// Alikes are those who may be the same person as somebody.
type Alikes struct {
	// Ask is how alike two are if the gallery asks by itself whether they are the same.
	Ask    float64 `json:"ask"`
	People []Alike `json:"people"`
}

// Alike returns those who are most like a person or group, also if they are not enough alike
// for a question. For somebody with a name, these are only groups without one.
func (repository *Repository) Alike(ctx context.Context, userID, id string) (Alikes, error) {
	found := Alikes{People: []Alike{}}
	err := repository.read(ctx, userID, func(reader reader) error {
		person, err := reader.person(ctx, id)
		if err != nil {
			return err
		}
		var model string
		likeness, err := reader.alike(ctx, person, &model)
		if err != nil {
			return err
		}
		found.Ask = ofModel[model].ask
		ids := slices.Collect(maps.Keys(likeness))
		settings, err := reader.settings(ctx, ids)
		if err != nil {
			return err
		}
		groups, err := reader.groups(ctx, "person_id = ANY($3::uuid[])", "NOT hidden", ids)
		if err != nil {
			return err
		}
		for _, group := range groups {
			found.People = append(found.People, Alike{group, settings[group.ID], likeness[group.ID]})
		}
		slices.SortFunc(found.People, func(one, other Alike) int {
			if one.Likeness > other.Likeness || one.Likeness == other.Likeness && one.ID < other.ID {
				return -1
			}
			return 1
		})
		return nil
	})
	return found, err
}

// alike returns how alike others in the library are. The database reads the exemplars of all
// of them once, compares each with some of the person, and then properly the closest ones of
// those whom the member sees.
func (reader reader) alike(ctx context.Context, person Group, model *string) (map[string]float64, error) {
	rows, _ := reader.Query(ctx, `
		WITH mine AS MATERIALIZED (
			SELECT model, embedding FROM carlina.exemplars WHERE person_id = $1::uuid ORDER BY face_id LIMIT $4
		), near AS MATERIALIZED (
			SELECT closest.person_id
			FROM (
				SELECT exemplar.person_id, min(exemplar.embedding <#> mine.embedding) AS distance
				FROM mine JOIN carlina.exemplars AS exemplar ON exemplar.model = mine.model JOIN carlina.people AS person ON person.person_id = exemplar.person_id
				WHERE exemplar.library_id = $2::uuid AND exemplar.person_id <> $1::uuid AND NOT person.hidden AND '' IN (person.name, $3)
				GROUP BY exemplar.person_id ORDER BY distance, exemplar.person_id
			) AS closest CROSS JOIN LATERAL (
				SELECT FROM carlina.person_faces WHERE person_id = closest.person_id AND origin_id = ANY($7::uuid[]) LIMIT 1
			) AS seen
			ORDER BY closest.distance, closest.person_id LIMIT $5
		), exemplar AS MATERIALIZED (
			SELECT person_id, embedding FROM carlina.exemplars WHERE person_id = $1::uuid OR person_id IN (SELECT person_id FROM near)
		)
		SELECT other.person_id::text, alike.likeness, (SELECT min(model) FROM mine)
		FROM (SELECT $1::uuid AS person_id) AS one CROSS JOIN near AS other CROSS JOIN LATERAL `+alikeSQL+` AS alike
		WHERE `+maybeSameSQL+`
		ORDER BY alike.likeness DESC, other.person_id LIMIT $6`,
		person.ID, person.Library, person.Name, sampleOfPerson, closestPeople, maximumAlike, reader.origins)
	likeness := map[string]float64{}
	var id string
	var like float64
	_, err := pgx.ForEachRow(rows, []any{&id, &like, model}, func() error { likeness[id] = like; return nil })
	return likeness, err
}

// settings says for people when and where their photos were taken.
func (reader reader) settings(ctx context.Context, people []string) (map[string]Setting, error) {
	settings := map[string]Setting{}
	var id string
	var setting Setting
	rows, _ := reader.Query(ctx, `
		SELECT member.person_id::text, COALESCE(min(photo.taken_at)::date::text, ''), COALESCE(max(photo.taken_at)::date::text, '')
		FROM carlina.person_faces AS member JOIN carlina.listed_photos AS photo USING (asset_id)
		WHERE member.person_id = ANY($1::uuid[]) AND member.origin_id = ANY($2::uuid[]) AND photo.taken_from <> 'import'
		GROUP BY member.person_id`, people, reader.origins)
	if _, err := pgx.ForEachRow(rows, []any{&id, &setting.First, &setting.Last}, func() error { settings[id] = setting; return nil }); err != nil {
		return nil, fmt.Errorf("read when photos were taken: %w", err)
	}
	var place string
	rows, _ = reader.Query(ctx, `
		SELECT person_id, name FROM (
			SELECT member.person_id::text, shown.name, row_number() OVER (PARTITION BY member.person_id ORDER BY count(*) DESC, shown.name) AS number
			FROM carlina.person_faces AS member JOIN carlina.listed_photos AS photo USING (asset_id)
			JOIN carlina.asset_locations AS location USING (revision_id)
			JOIN carlina.library_memberships AS membership ON membership.library_id = location.library_id AND membership.user_id = $3::uuid
			JOIN carlina.places AS place ON place.place_id = location.place_id
			JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
			WHERE member.person_id = ANY($1::uuid[]) AND member.origin_id = ANY($2::uuid[]) AND NOT member.again
			GROUP BY member.person_id, shown.place_id, shown.name
		) AS town WHERE number <= $4 ORDER BY person_id, number`, people, reader.origins, reader.userID, placesOfPerson)
	if _, err := pgx.ForEachRow(rows, []any{&id, &place}, func() error {
		setting := settings[id]
		setting.Places = append(setting.Places, place)
		settings[id] = setting
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read where photos were taken: %w", err)
	}
	return settings, nil
}
