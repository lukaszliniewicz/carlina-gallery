package people

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

var (
	// ErrNotAllowed is the answer to somebody who may only look.
	ErrNotAllowed = errors.New("this person may not change people")
	// ErrNameTaken says that somebody else in the library has the name.
	ErrNameTaken = errors.New("somebody else has this name")
	// ErrChangedSince says that a step cannot be taken back.
	ErrChangedSince = errors.New("this cannot be taken back, because it has been changed since")
	// ErrFacesOff says that the gallery does not look for faces now.
	ErrFacesOff = errors.New("the search for faces is switched off")
	// ErrSomebodyThere says that somebody with a name already has a face in this place.
	ErrSomebodyThere = errors.New("somebody with a name is there already")
	// ErrFoundByGallery says that a face was found by the gallery and cannot be deleted as a mark.
	ErrFoundByGallery = errors.New("this face was found by the gallery")
)

const maximumName = 120

// Repository has what people see of other people, and what they change about them.
// To somebody who sees no photo of a person, that person does not exist.
type Repository struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repository { return &Repository{pool} }

// Faces are what somebody says about faces that they have looked at. Those in Are
// belong to the person, and those in AreNot do not.
type Faces struct {
	Are    []string `json:"are"`
	AreNot []string `json:"are_not"`
}

// Change has what is to become different about a person.
type Change struct {
	Name *string `json:"name"`
	// Cover is a photo with the face that stands for the person.
	Cover  *string `json:"cover"`
	Hidden *bool   `json:"hidden"`
	Faces
}

// Change names or hides somebody, or chooses another face for them. Like all others
// that change something, it returns the ID of the step for Undo.
func (repository *Repository) Change(ctx context.Context, actor changelog.Actor, id string, change Change) (undo string, err error) {
	if change.Name != nil {
		if *change.Name, err = tidy(*change.Name); err != nil {
			return "", err
		}
	}
	return repository.step(ctx, actor, ofPerson, id, func(ctx context.Context, step *step) error {
		if _, err := step.person(ctx, id); err != nil {
			return err
		}
		if err := step.check(ctx, id, change.Faces); err != nil {
			return err
		}
		if change.Name != nil {
			if err := step.nameIsFree(ctx, *change.Name, id); err != nil {
				return err
			}
		}
		var cover *string
		if change.Cover != nil {
			if err := step.QueryRow(ctx, `
				SELECT face_id::text FROM carlina.person_faces WHERE person_id = $1::uuid AND asset_id = $2::uuid AND origin_id = ANY($3::uuid[])
				ORDER BY likeness DESC, face_id LIMIT 1`, id, only(*change.Cover), step.origins).Scan(&cover); err != nil {
				return missing(err)
			}
		}
		if change.Name == nil && cover == nil && change.Hidden == nil {
			return nil
		}
		step.changed = []string{id}
		_, err := step.Exec(ctx, `
			UPDATE carlina.people SET name = COALESCE($2, name), hidden = COALESCE($3, hidden), cover_id = COALESCE($4::uuid, cover_id)
			WHERE person_id = $1::uuid`, id, change.Name, change.Hidden, cover)
		return err
	})
}

// Check says about faces of a person whether it is them. notIn are photos in which the
// person is not.
func (repository *Repository) Check(ctx context.Context, actor changelog.Actor, id string, faces Faces, notIn []string) (undo string, err error) {
	return repository.step(ctx, actor, ofPerson, id, func(ctx context.Context, step *step) error {
		if _, err := step.person(ctx, id); err != nil {
			return err
		}
		faces := faces
		if len(notIn) > 0 {
			rows, _ := step.Query(ctx, `
				SELECT face_id::text FROM carlina.person_faces WHERE person_id = $1::uuid AND asset_id = ANY($2::uuid[])`, id, valid(notIn))
			there, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			faces.AreNot = slices.Concat(faces.AreNot, there)
		}
		return step.check(ctx, id, faces)
	})
}

// Join gives the faces of somebody to another person, who stays. Those that somebody
// has taken from the other one before are on their own then, unless they are in Are. The
// ID of the one who goes leads to the other one from now on.
func (repository *Repository) Join(ctx context.Context, actor changelog.Actor, id, other string, faces Faces) (undo string, err error) {
	if !isID(other) {
		return "", photolist.ErrNotFound
	}
	if sameID(id, other) {
		return "", photolist.InputError("this is the same person already")
	}
	return repository.step(ctx, actor, ofPerson, id, func(ctx context.Context, step *step) error {
		for _, person := range []string{id, other} {
			if _, err := step.person(ctx, person); err != nil {
				return err
			}
		}
		return step.join(ctx, id, other, faces)
	})
}

// Answer answers the question whether two people are the same one. If they are,
// whoever has a name stays, or else the larger one.
func (repository *Repository) Answer(ctx context.Context, actor changelog.Actor, question string, same bool) (undo string, err error) {
	return repository.step(ctx, actor, `
		SELECT person.library_id::text FROM carlina.people_pairs AS pair JOIN carlina.people AS person ON person.person_id = pair.one
		WHERE pair.pair_id = $1::uuid AND NOT pair.different`, question, func(ctx context.Context, step *step) error {
		var pair [2]string
		if err := step.QueryRow(ctx, `
			SELECT one::text, other::text FROM carlina.people_pairs WHERE pair_id = $1::uuid AND NOT different`, question).Scan(&pair[0], &pair[1]); err != nil {
			return missing(err)
		}
		var people [2]person
		for index, id := range pair {
			var err error
			if people[index], err = step.person(ctx, id); err != nil {
				return err
			}
			if step.about == "" || people[index].Name != "" {
				step.about = id
			}
		}
		if !same {
			if err := step.touch(ctx, pair[:], nil); err != nil {
				return err
			}
			step.changed = pair[:]
			_, err := step.Exec(ctx, `UPDATE carlina.people_pairs SET different = TRUE WHERE pair_id = $1::uuid`, question)
			return err
		}
		goes, stays := people[0], people[1]
		if goes.Name != "" && stays.Name == "" || (goes.Name == "") == (stays.Name == "") && goes.Faces > stays.Faces {
			goes, stays = stays, goes
		}
		return step.join(ctx, goes.ID, stays.ID, Faces{})
	})
}

// check is all that a step does with faces of a person whom it leaves in place.
func (step *step) check(ctx context.Context, id string, faces Faces) error {
	step.about = id
	faces, err := step.seen(ctx, faces)
	if err != nil {
		return err
	}
	if err := step.touch(ctx, []string{id}, slices.Concat(faces.Are, faces.AreNot)); err != nil {
		return err
	}
	return step.sortOut(ctx, id, faces)
}

// sortOut confirms faces of a person and takes others away. A face that somebody else
// has given to another person in the meantime stays there.
func (step *step) sortOut(ctx context.Context, id string, faces Faces) error {
	if len(faces.Are)+len(faces.AreNot) == 0 {
		return nil
	}
	for _, change := range []struct {
		sql       string
		arguments []any
	}{
		{`UPDATE carlina.person_faces SET confirmed = TRUE WHERE person_id = $1::uuid AND face_id = ANY($2::uuid[])`, []any{id, faces.Are}},
		{`INSERT INTO carlina.faces_taken_away (face_id, person_id) SELECT unnest($2::uuid[]), $1::uuid ON CONFLICT DO NOTHING`, []any{id, faces.AreNot}},
	} {
		if _, err := step.Exec(ctx, change.sql, change.arguments...); err != nil {
			return err
		}
	}
	step.waiting = append(step.waiting, id)
	return step.leave(ctx, id, faces.AreNot)
}

// leave makes a group of its own of each of the faces that are with a person, and
// the job looks for somebody else.
func (step *step) leave(ctx context.Context, id string, faces []string) error {
	_, err := step.Exec(ctx, `
		WITH leaving AS MATERIALIZED (
			SELECT face_id, gen_random_uuid() AS person_id FROM carlina.person_faces WHERE person_id = $1::uuid AND face_id = ANY($2::uuid[])
		), person AS (
			INSERT INTO carlina.people (person_id, library_id, waiting_since) SELECT person_id, $3::uuid, clock_timestamp() FROM leaving
		)
		UPDATE carlina.person_faces AS face SET person_id = leaving.person_id, confirmed = FALSE, likeness = 0
		FROM leaving WHERE face.face_id = leaving.face_id`, id, faces, step.library)
	return err
}

// pairsFollow gives the questions about $1, and the answers, to $2.
var pairsFollow = []string{
	`DELETE FROM carlina.people_pairs WHERE one IN ($1::uuid, $2::uuid) AND other IN ($1::uuid, $2::uuid)`,
	`INSERT INTO carlina.people_pairs AS pair (one, other, likeness, different)
	SELECT least(third.id, $2::uuid), greatest(third.id, $2::uuid), given.likeness, given.different
	FROM carlina.people_pairs AS given CROSS JOIN LATERAL (SELECT CASE WHEN given.one = $1::uuid THEN given.other ELSE given.one END AS id) AS third
	WHERE $1::uuid IN (given.one, given.other)
	ON CONFLICT (one, other) DO UPDATE
	SET likeness = greatest(pair.likeness, excluded.likeness), different = pair.different OR excluded.different`,
}

// join puts two people together. What somebody has said about either of them holds
// for the one who stays.
func (step *step) join(ctx context.Context, goes, stays string, faces Faces) error {
	step.about = stays
	faces, err := step.seen(ctx, faces)
	if err != nil {
		return err
	}
	// The faces that move, and those that somebody has taken from the one who goes and
	// the gallery has given to the one who stays.
	rows, _ := step.Query(ctx, `
		SELECT face_id::text FROM carlina.person_faces AS face WHERE person_id = $1::uuid
		UNION
		SELECT face_id::text FROM carlina.person_faces AS face JOIN carlina.faces_taken_away AS taken USING (face_id)
		WHERE face.person_id = $2::uuid AND NOT face.confirmed AND taken.person_id = $1::uuid`, goes, stays)
	moving, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := step.touch(ctx, []string{goes, stays}, slices.Concat(moving, faces.Are, faces.AreNot)); err != nil {
		return err
	}
	step.changed = []string{goes, stays}
	if err := step.sortOut(ctx, goes, faces); err != nil {
		return err
	}
	if _, err := step.Exec(ctx, `
		DELETE FROM carlina.faces_taken_away WHERE person_id = $1::uuid AND face_id = ANY($2::uuid[])`, stays, faces.Are); err != nil {
		return err
	}
	for _, change := range slices.Concat([]string{
		`UPDATE carlina.people AS person SET name = gone.name FROM carlina.people AS gone
		WHERE person.person_id = $2::uuid AND gone.person_id = $1::uuid AND person.name = ''`,
		`UPDATE carlina.person_faces SET person_id = $2::uuid WHERE person_id = $1::uuid`,
		`UPDATE carlina.people_joined SET person_id = $2::uuid WHERE person_id = $1::uuid`,
		`INSERT INTO carlina.people_joined (gone_id, person_id) VALUES ($1::uuid, $2::uuid)`,
		`INSERT INTO carlina.faces_taken_away (face_id, person_id)
		SELECT taken.face_id, $2::uuid FROM carlina.faces_taken_away AS taken JOIN carlina.person_faces AS face USING (face_id)
		WHERE taken.person_id = $1::uuid AND NOT (face.person_id = $2::uuid AND face.confirmed)
		ON CONFLICT DO NOTHING`,
	}, pairsFollow) {
		if _, err := step.Exec(ctx, change, goes, stays); err != nil {
			return err
		}
	}
	rows, _ = step.Query(ctx, `
		SELECT face_id::text FROM carlina.person_faces JOIN carlina.faces_taken_away USING (face_id, person_id) WHERE person_id = $1::uuid`, stays)
	wrong, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	step.waiting = append(step.waiting, stays)
	return step.leave(ctx, stays, wrong)
}

// nameIsFree says whether nobody in the library but some people has a name, as far as the
// person who asks can see.
func (step *step) nameIsFree(ctx context.Context, name string, except ...string) error {
	var taken bool
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM carlina.people AS person
			WHERE library_id = $1::uuid AND person_id <> ALL($2::uuid[]) AND name <> '' AND lower(name) = lower($3)
			  AND EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.person_id = person.person_id AND face.origin_id = ANY($4::uuid[])))`,
		step.library, except, name, step.origins).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrNameTaken
	}
	return nil
}

// tidy is how names are kept.
func tidy(name string) (string, error) {
	name = norm.NFC.String(strings.TrimSpace(name))
	if len([]rune(name)) > maximumName {
		return "", photolist.InputError("a name has at most 120 letters")
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", photolist.InputError("the name has characters that cannot be shown")
	}
	return name, nil
}

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }

// sameID compares two IDs as the database does, which takes capital letters too.
func sameID(one, other string) bool {
	var first, second pgtype.UUID
	return first.Scan(one) == nil && second.Scan(other) == nil && first == second
}

// valid leaves out what cannot be an ID. There is nothing with such an ID either.
func valid(ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !isID(id) })
}

// only is an ID, or nothing if it cannot be one.
func only(id string) *string {
	if !isID(id) {
		return nil
	}
	return &id
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return photolist.ErrNotFound
	}
	return err
}
