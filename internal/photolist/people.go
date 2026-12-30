package photolist

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// Face is a face in a photo, with the address of a square cut-out. A face that
// somebody has just marked may not have one yet.
type Face struct {
	ID      string `json:"id"`
	Photo   string `json:"photo"`
	Picture string `json:"picture,omitempty"`
}

// Area is a part of a photo as it is shown, in shares of its width and height.
type Area struct {
	X      float32 `json:"x"`
	Y      float32 `json:"y"`
	Width  float32 `json:"width"`
	Height float32 `json:"height"`
}

// FaceSQL are the columns of a Face, from "face" and the "member" that says whose it
// is. The version in the address changes with the picture.
const FaceSQL = `face.face_id::text, member.asset_id::text, CASE WHEN face.sha256 IS NULL THEN '' ELSE '/api/v1/faces/' || face.face_id || '/picture?v=' || left(face.sha256, 16) END`

// VisiblePersonSQL is the rule for "person" as a member of its library ("membership").
// Those who may only look see people with a name. Nobody sees a person without seeing a
// photo of them, see internal/people.
const VisiblePersonSQL = `(person.name <> '' OR membership.role <> 'viewer')`

// PersonNow returns the ID of the person into whom somebody was joined, or the same one
// if they were not.
func PersonNow(ctx context.Context, transaction pgx.Tx, id string) (now string, err error) {
	err = transaction.QueryRow(ctx, `
		SELECT COALESCE((SELECT person_id FROM carlina.people_joined WHERE gone_id = $1::uuid), $1::uuid)::text`, id).Scan(&now)
	return now, err
}

// PhotoFace is a face in the details of a photo.
type PhotoFace struct {
	Face Face `json:"face"`
	// Area is missing for somebody who is in the photo without a face.
	Area   *Area      `json:"area,omitempty"`
	Person FacePerson `json:"person"`
	ByHand bool       `json:"by_hand"`
}

// FacePerson is whose a face is. The name is empty if nobody has given one.
type FacePerson struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Hidden bool   `json:"hidden,omitempty"`
}

// PhotoFaceSQL is the beginning of a query for ReadPhotoFace.
const PhotoFaceSQL = `
		SELECT ` + FaceSQL + `, face.x, face.y, face.width, face.height, person.person_id::text, person.name, person.hidden, face.by_hand
		FROM carlina.person_faces AS member
		JOIN carlina.faces AS face USING (face_id)
		JOIN carlina.people AS person USING (person_id)`

func ReadPhotoFace(row pgx.CollectableRow) (face PhotoFace, err error) {
	var x, y, width, height *float32
	err = row.Scan(&face.Face.ID, &face.Face.Photo, &face.Face.Picture, &x, &y, &width, &height,
		&face.Person.ID, &face.Person.Name, &face.Person.Hidden, &face.ByHand)
	if err == nil && x != nil {
		face.Area = &Area{*x, *y, *width, *height}
	}
	return face, err
}

// readFaces adds the faces of a photo from left to right, and then those who are in it
// without one. In the trash it has none.
func (details *Details) readFaces(ctx context.Context, transaction pgx.Tx, userID string) error {
	rows, _ := transaction.Query(ctx, PhotoFaceSQL+`
		JOIN carlina.library_memberships AS membership ON membership.library_id = person.library_id AND membership.user_id = $2::uuid
		WHERE member.asset_id = $1::uuid AND member.origin_id IS NOT NULL AND `+VisiblePersonSQL+`
		  -- If a face of the same person was found later, it says enough. Two marks are left of two people who became one.
		  AND NOT (member.unseen AND EXISTS (
			SELECT FROM carlina.person_faces AS beside
			WHERE beside.asset_id = member.asset_id AND beside.person_id = member.person_id AND (NOT beside.unseen OR beside.face_id < member.face_id)))
		ORDER BY face.x, face.face_id`, details.Photo.ID, userID)
	var err error
	details.Faces, err = pgx.CollectRows(rows, ReadPhotoFace)
	return err
}

// withPerson reads {"person": ID}, or null for the faces that still need a name.
func withPerson(given fields) (condition, error) {
	if string(given["person"]) != "null" {
		return withID(given, "person", (*search).person)
	}
	delete(given, "person")
	return func(ctx context.Context, search *search) (string, error) {
		libraries, err := search.ids(ctx, `
			SELECT library_id::text FROM carlina.library_memberships WHERE user_id = $1::uuid AND library_id = ANY($2::uuid[]) AND role <> 'viewer'`,
			search.userID, search.libraries())
		return exists("person_faces AS member JOIN carlina.people AS person USING (person_id)",
			"member.asset_id = photo.asset_id AND person.name = '' AND NOT person.hidden AND person.library_id = ANY("+
				search.argument(libraries)+"::uuid[])"), err
	}, nil
}

func (search *search) person(ctx context.Context, id string) (string, error) {
	now, _, err := search.personNow(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return search.gone("person", id), nil
	} else if err != nil {
		return "", err
	}
	return exists("person_faces AS member", "member.asset_id = photo.asset_id AND member.person_id = "+search.argument(now)+"::uuid"), nil
}

// seenFaceSQL is about "person", with the IDs of all origins of whoever asks.
const seenFaceSQL = `EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.person_id = person.person_id AND member.origin_id = ANY(%s::uuid[]))`

// personNow returns the ID and the name of whoever has an ID now, or ErrNotFound if this
// person does not see them. The name can be empty.
func (search *search) personNow(ctx context.Context, id string) (now, name string, err error) {
	if now, err = PersonNow(ctx, search.transaction, id); err != nil {
		return "", "", err
	}
	err = search.transaction.QueryRow(ctx, `
		SELECT person.name FROM carlina.people AS person
		JOIN carlina.library_memberships AS membership ON membership.library_id = person.library_id AND membership.user_id = $2::uuid
		WHERE person.person_id = $1::uuid AND `+VisiblePersonSQL+` AND `+fmt.Sprintf(seenFaceSQL, "$3"),
		now, search.userID, search.originIDs(anyOrigin)).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return now, name, err
}

// personLabel is the name as suggestions have it.
func (search *search) personLabel(ctx context.Context, id string) (string, error) {
	id, name, err := search.personNow(ctx, id)
	if err != nil || name == "" {
		return "", err
	}
	people, err := search.people(ctx)
	for _, person := range people {
		if person.keys[0] == id {
			name = person.label
		}
	}
	return name, err
}

// people are those with a name of whom this person sees a photo. Their labels say in
// which library they are if there are two of the same name.
func (search *search) people(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT person.person_id::text, person.name, library.name FROM carlina.people AS person JOIN carlina.libraries AS library USING (library_id)
		WHERE library_id = ANY($1::uuid[]) AND person.name <> '' AND NOT person.hidden AND `+fmt.Sprintf(seenFaceSQL, "$2")+`
		ORDER BY 2, 1`, search.libraries(), search.originIDs(anyOrigin))
	var things []thing
	var libraries []string
	var id, name, library string
	_, err := pgx.ForEachRow(rows, []any{&id, &name, &library}, func() error {
		things = append(things, thing{label: name, search: placenames.Searchable(name), condition: map[string]any{"person": id}, keys: []string{id}})
		libraries = append(libraries, library)
		return nil
	})
	distinguish(things, libraries)
	return things, err
}
