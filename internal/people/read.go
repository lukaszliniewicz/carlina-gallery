package people

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

const (
	// largest is how many groups the page begins with, and pageOfGroups how many
	// come each time that somebody asks for others.
	largest, pageOfGroups = 60, 60
	// sampleOfGroup is enough to see who it is.
	sampleOfGroup = 12
	maximumDoubts = 5
	maximumFaces  = 200
)

// Person is somebody as one member of the library sees them.
type Person struct {
	ID      string `json:"id"`
	Library string `json:"library"`
	// Name is empty for a group of faces without one.
	Name  string          `json:"name"`
	Cover *photolist.Face `json:"cover,omitempty"`
	// Photos counts those that the member sees, and Unsure the faces in them that
	// nobody has confirmed.
	Photos int  `json:"photos"`
	Unsure int  `json:"unsure"`
	Hidden bool `json:"hidden"`
}

// Group is a person with their most typical faces.
type Group struct {
	Person
	Sample []photolist.Face `json:"sample"`
}

// Doubt is the question whether two are the same person.
type Doubt struct {
	ID    string `json:"id"`
	One   Group  `json:"one"`
	Other Group  `json:"other"`
	// Reason is what a program says that has asked, and empty if the gallery asks.
	Reason string `json:"reason,omitempty"`
}

// Everybody is what the page with all people begins with.
type Everybody struct {
	// People have a name. Those with the most photos come first.
	People []Person `json:"people"`
	// Groups are the largest ones without a name.
	Groups []Group `json:"groups"`
	// Small is how many groups have too few faces to be among them, and Hidden how
	// many people and groups somebody has hidden.
	Small  int     `json:"small"`
	Hidden int     `json:"hidden"`
	Doubts []Doubt `json:"doubts"`
}

type PageOfGroups struct {
	Groups []Group `json:"groups"`
	// Next is where the next page begins, if there is one.
	Next string `json:"next,omitempty"`
}

// reader reads what one member sees.
type reader struct {
	pgx.Tx
	userID  string
	origins []string
}

func (repository *Repository) read(ctx context.Context, userID string, read func(reader) error) error {
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		origins, err := photolist.Origins(ctx, transaction, userID)
		if err != nil {
			return err
		}
		return read(reader{transaction, userID, origins})
	})
	return failed("read people", err)
}

// knownSQL begins a query with the people whom the user $1 sees by the origins $2.
// Those in faces, which is a condition, are enough to count.
func knownSQL(faces string) string {
	return `
		WITH seen AS (
			SELECT person_id, count(*)::integer AS faces, count(*) FILTER (WHERE NOT again)::integer AS photos,
				count(*) FILTER (WHERE NOT confirmed)::integer AS unsure
			FROM carlina.person_faces WHERE origin_id = ANY($2::uuid[]) AND ` + faces + ` GROUP BY person_id
		), known AS (
			SELECT person_id, person.library_id, person.name, person.hidden, seen.faces, seen.photos, seen.unsure
			FROM seen JOIN carlina.people AS person USING (person_id)
			JOIN carlina.library_memberships AS membership ON membership.library_id = person.library_id AND membership.user_id = $1::uuid
			WHERE ` + photolist.VisiblePersonSQL + `
		)`
}

// fields are ID, library, name, photos, unsure faces and hidden.
func (person *Person) fields() []any {
	return []any{&person.ID, &person.Library, &person.Name, &person.Photos, &person.Unsure, &person.Hidden}
}

// Everybody returns the people of all libraries that a member sees.
func (repository *Repository) Everybody(ctx context.Context, userID string) (Everybody, error) {
	everybody := Everybody{People: []Person{}, Groups: []Group{}, Doubts: []Doubt{}}
	err := repository.read(ctx, userID, func(reader reader) (err error) {
		if everybody.Doubts, err = reader.doubts(ctx); err != nil {
			return err
		}
		asked := []string{}
		for _, doubt := range everybody.Doubts {
			asked = append(asked, doubt.One.ID, doubt.Other.ID)
		}
		// A large library has 50,000 groups of one or two faces. Everybody who is only a
		// number here comes in one row, without an ID.
		rows, _ := reader.Query(ctx, knownSQL("TRUE")+fmt.Sprintf(`
			SELECT count(*) FILTER (WHERE name = '' AND NOT hidden AND faces < %[1]d), count(*) FILTER (WHERE hidden), any_value(faces),
				COALESCE(id::text, ''), any_value(library_id)::text, any_value(name), any_value(photos) AS photos, any_value(unsure), bool_or(hidden)
			FROM known, LATERAL (SELECT CASE WHEN person_id = ANY($3::uuid[]) OR NOT hidden AND (name <> '' OR faces >= %[1]d) THEN person_id END AS id) AS shown
			GROUP BY id ORDER BY photos DESC, id`, several), userID, reader.origins, asked)
		known := map[string]Group{}
		var person Person
		var small, hidden, faces int
		if _, err := pgx.ForEachRow(rows, append([]any{&small, &hidden, &faces}, person.fields()...), func() error {
			everybody.Small += small
			everybody.Hidden += hidden
			switch {
			case person.ID == "":
			case person.Name != "" && !person.Hidden:
				everybody.People = append(everybody.People, person)
			case person.Name == "" && !person.Hidden && faces >= several && len(everybody.Groups) < largest:
				everybody.Groups = append(everybody.Groups, Group{Person: person})
			}
			known[person.ID] = Group{Person: person}
			return nil
		}); err != nil {
			return err
		}
		var groups []*Group
		for index := range everybody.Groups {
			groups = append(groups, &everybody.Groups[index])
		}
		for index := range everybody.Doubts {
			doubt := &everybody.Doubts[index]
			doubt.One, doubt.Other = known[doubt.One.ID], known[doubt.Other.ID]
			groups = append(groups, &doubt.One, &doubt.Other)
		}
		return reader.show(ctx, everybody.People, groups...)
	})
	return everybody, err
}

// Others returns groups that Everybody only counts: "small" ones, or everybody who is
// "hidden". after is Next of the page before.
func (repository *Repository) Others(ctx context.Context, userID, which, after string) (PageOfGroups, error) {
	condition := map[string]string{"small": fmt.Sprintf("name = '' AND NOT hidden AND faces < %d", several), "hidden": "hidden"}[which]
	if condition == "" {
		return PageOfGroups{}, photolist.InputError(`"which" has to be small or hidden`)
	}
	photos, id := math.MaxInt32, "00000000-0000-0000-0000-000000000000"
	if after != "" {
		number, last, _ := strings.Cut(after, "_")
		var err error
		if photos, err = strconv.Atoi(number); err != nil || !isID(last) {
			return PageOfGroups{}, photolist.InputError("this page does not exist")
		}
		id = last
	}
	page := PageOfGroups{Groups: []Group{}}
	err := repository.read(ctx, userID, func(reader reader) error {
		groups, err := reader.groups(ctx, "TRUE", condition+` AND (photos < $3 OR photos = $3 AND person_id > $4::uuid)
			ORDER BY photos DESC, person_id LIMIT `+strconv.Itoa(pageOfGroups+1), photos, id)
		if len(groups) > pageOfGroups {
			groups = groups[:pageOfGroups]
			last := groups[pageOfGroups-1]
			page.Next = strconv.Itoa(last.Photos) + "_" + last.ID
		}
		page.Groups = append(page.Groups, groups...)
		return err
	})
	return page, err
}

// Person returns one person or group. The ID can be that of somebody who was joined
// into them.
func (repository *Repository) Person(ctx context.Context, userID, id string) (person Group, err error) {
	err = repository.read(ctx, userID, func(reader reader) error {
		person, err = reader.person(ctx, id)
		return err
	})
	return person, err
}

// Unsure returns faces of a person that nobody has confirmed, the least certain first.
func (repository *Repository) Unsure(ctx context.Context, userID, id string, limit int) ([]photolist.Face, error) {
	if limit < 1 || limit > maximumFaces {
		return nil, photolist.InputError(fmt.Sprintf("the limit has to be between 1 and %d", maximumFaces))
	}
	faces := []photolist.Face{}
	err := repository.read(ctx, userID, func(reader reader) error {
		person, err := reader.person(ctx, id)
		if err != nil {
			return err
		}
		rows, _ := reader.Query(ctx, `
			SELECT `+photolist.FaceSQL+` FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id)
			WHERE member.person_id = $1::uuid AND member.origin_id = ANY($2::uuid[]) AND NOT member.confirmed
			ORDER BY member.likeness, member.face_id LIMIT $3`, person.ID, reader.origins, limit)
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[photolist.Face])
		faces = append(faces, found...)
		return err
	})
	return faces, err
}

// Picture returns where the cut-out of a face is.
func (repository *Repository) Picture(ctx context.Context, userID, faceID string) (previews.File, error) {
	file := previews.File{ID: faceID, Format: media.PreviewJPEG}
	if !isID(faceID) {
		return file, photolist.ErrNotFound
	}
	err := repository.read(ctx, userID, func(reader reader) error {
		return missing(reader.QueryRow(ctx, `
			SELECT store.backend_key, `+previews.Faces.Key()+`, face.sha256, face.byte_length
			FROM carlina.faces AS face
			JOIN carlina.stores AS store ON store.store_id = face.store_id AND store.state IN ('active', 'read_only')
			JOIN carlina.person_faces AS member USING (face_id)
			JOIN carlina.people AS person USING (person_id)
			JOIN carlina.library_memberships AS membership ON membership.library_id = person.library_id AND membership.user_id = $2::uuid
			WHERE face.face_id = $1::uuid AND face.sha256 IS NOT NULL AND face.byte_length IS NOT NULL
			  AND member.origin_id = ANY($3::uuid[]) AND `+photolist.VisiblePersonSQL,
			faceID, userID, reader.origins).Scan(&file.BackendKey, &file.ObjectKey, &file.SHA256, &file.Bytes))
	})
	return file, err
}

func (reader reader) person(ctx context.Context, id string) (Group, error) {
	if !isID(id) {
		return Group{}, photolist.ErrNotFound
	}
	id, err := photolist.PersonNow(ctx, reader, id)
	if err != nil {
		return Group{}, err
	}
	groups, err := reader.groups(ctx, "person_id = $3::uuid", "TRUE", id)
	if err != nil {
		return Group{}, err
	}
	if len(groups) == 0 {
		return Group{}, photolist.ErrNotFound
	}
	return groups[0], nil
}

// groups returns those of the known people who meet a condition, with their faces.
func (reader reader) groups(ctx context.Context, faces, condition string, arguments ...any) ([]Group, error) {
	rows, _ := reader.Query(ctx, knownSQL(faces)+`
		SELECT person_id::text, library_id::text, name, photos, unsure, hidden FROM known WHERE `+condition,
		slices.Concat([]any{reader.userID, reader.origins}, arguments)...)
	groups, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (group Group, err error) {
		err = row.Scan(group.fields()...)
		return group, err
	})
	if err != nil {
		return nil, err
	}
	shown := make([]*Group, len(groups))
	for index := range groups {
		shown[index] = &groups[index]
	}
	return groups, reader.show(ctx, nil, shown...)
}

// doubts returns what programs ask and then the most likely ones, with the IDs of the two.
func (reader reader) doubts(ctx context.Context) ([]Doubt, error) {
	rows, _ := reader.Query(ctx, `
		SELECT pair.pair_id::text, pair.one::text, pair.other::text, pair.reason
		FROM carlina.people_pairs AS pair
		JOIN carlina.people AS one ON one.person_id = pair.one
		JOIN carlina.people AS other ON other.person_id = pair.other
		JOIN carlina.library_memberships AS membership ON membership.library_id = one.library_id AND membership.user_id = $1::uuid
		WHERE NOT pair.different AND membership.role <> 'viewer' AND NOT one.hidden AND NOT other.hidden AND (pair.reason <> '' OR '' IN (one.name, other.name))
		  AND EXISTS (SELECT FROM carlina.person_faces WHERE person_id = pair.one AND origin_id = ANY($2::uuid[]))
		  AND EXISTS (SELECT FROM carlina.person_faces WHERE person_id = pair.other AND origin_id = ANY($2::uuid[]))
		ORDER BY pair.reason = '', pair.likeness DESC, pair.pair_id LIMIT $3`, reader.userID, reader.origins, maximumDoubts)
	return pgx.AppendRows([]Doubt{}, rows, func(row pgx.CollectableRow) (doubt Doubt, err error) {
		err = row.Scan(&doubt.ID, &doubt.One.ID, &doubt.Other.ID, &doubt.Reason)
		return doubt, err
	})
}

// show adds the faces that stand for people, and the most typical ones of groups. If the
// member does not see the face that somebody has chosen, they get the most typical one.
func (reader reader) show(ctx context.Context, people []Person, groups ...*Group) error {
	ids, numbers := make([]string, 0, len(people)+len(groups)), make([]int, 0, len(people)+len(groups))
	for _, person := range people {
		ids, numbers = append(ids, person.ID), append(numbers, 1)
	}
	for _, group := range groups {
		ids, numbers = append(ids, group.ID), append(numbers, sampleOfGroup)
		group.Sample = []photolist.Face{}
	}
	rows, _ := reader.Query(ctx, `
		SELECT wanted.place, member.chosen, `+photolist.FaceSQL+`
		FROM unnest($1::uuid[], $2::integer[]) WITH ORDINALITY AS wanted (person_id, number, place)
		JOIN carlina.people AS person USING (person_id)
		CROSS JOIN LATERAL (
			SELECT face_id, asset_id, likeness, TRUE AS chosen FROM carlina.person_faces
			WHERE face_id = person.cover_id AND person_id = person.person_id AND origin_id = ANY($3::uuid[])
			UNION ALL
			(SELECT face_id, asset_id, likeness, FALSE FROM carlina.person_faces
			WHERE person_id = person.person_id AND origin_id = ANY($3::uuid[]) AND NOT unseen ORDER BY likeness DESC, face_id LIMIT wanted.number)
		) AS member
		JOIN carlina.faces AS face USING (face_id)
		ORDER BY wanted.place, member.chosen DESC, member.likeness DESC, member.face_id`, ids, numbers, reader.origins)
	var place int
	var chosen bool
	var face photolist.Face
	_, err := pgx.ForEachRow(rows, []any{&place, &chosen, &face.ID, &face.Photo, &face.Picture}, func() error {
		face := face
		if place <= len(people) {
			if person := &people[place-1]; person.Cover == nil {
				person.Cover = &face
			}
			return nil
		}
		group := groups[place-len(people)-1]
		if group.Cover == nil {
			group.Cover = &face
		}
		if !chosen {
			group.Sample = append(group.Sample, face)
		}
		return nil
	})
	return err
}
