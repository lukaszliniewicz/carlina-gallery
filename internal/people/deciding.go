package people

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

var (
	// ErrNotAllowed is the answer to somebody who may only look.
	ErrNotAllowed = errors.New("this person may not change people")
	// ErrNameTaken says that somebody else in the library has the name.
	ErrNameTaken = errors.New("somebody else has this name")
	// ErrChangedSince says that a step cannot be taken back.
	ErrChangedSince = errors.New("this cannot be taken back, because it has been changed since")
	// ErrNamesDiffer says that people who are to become one have different names.
	ErrNamesDiffer = errors.New("they have different names, so say who stays")
	// ErrSaidDifferent says that a program wants to put people together about whom somebody
	// has said that they are different.
	ErrSaidDifferent = errors.New("somebody has said that they are different people")
	// ErrFacesOff says that the gallery does not look for faces now.
	ErrFacesOff = errors.New("the search for faces is switched off")
	// ErrSomebodyThere says that somebody with a name already has a face in this place.
	ErrSomebodyThere = errors.New("somebody with a name is there already")
	// ErrFoundByGallery says that a face was found by the gallery and cannot be deleted as a mark.
	ErrFoundByGallery = errors.New("this face was found by the gallery")
)

const (
	maximumName = 120
	// maximumJoined is how many people somebody can put together in one step.
	maximumJoined = 100
	maximumReason = 500
)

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
				SELECT face_id::text FROM carlina.person_faces
				WHERE person_id = $1::uuid AND asset_id = $2::uuid AND origin_id = ANY($3::uuid[]) AND NOT unseen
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
		return step.join(ctx, []string{id}, other, faces)
	})
}

// Union says that people are the same one.
type Union struct {
	People []string `json:"people"`
	// Stays is the one whose number stays, and whose name if they have one. Without it,
	// that is whoever has a name, or else the largest.
	Stays string `json:"stays"`
	// Name is for the one who stays.
	Name string `json:"name"`
}

// people returns everybody whom the union is about, in the order of their IDs.
func (union Union) people() ([]string, error) {
	ids := slices.Clone(union.People)
	if union.Stays != "" {
		ids = append(ids, union.Stays)
	}
	for index, id := range ids {
		var number pgtype.UUID
		if number.Scan(id) != nil {
			return nil, photolist.ErrNotFound
		}
		ids[index] = number.String()
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) < 2 || len(ids) > maximumJoined {
		return nil, photolist.InputError(fmt.Sprintf("name between 2 and %d people", maximumJoined))
	}
	return ids, nil
}

// known finds out who stays, and refuses what a program may not decide.
func (step *step) known(ctx context.Context, actor changelog.Actor, union Union, ids []string) (stays person, named bool, err error) {
	names := map[string]bool{}
	for _, id := range ids {
		somebody, err := step.person(ctx, id)
		if err != nil {
			return stays, false, err
		}
		if somebody.Name != "" {
			names[strings.ToLower(somebody.Name)] = true
		}
		switch {
		case union.Stays != "":
			if sameID(id, union.Stays) {
				stays = somebody
			}
		case stays.ID == "", stays.Name == "" && somebody.Name != "", (stays.Name == "") == (somebody.Name == "") && somebody.Faces > stays.Faces:
			stays = somebody
		}
	}
	if actor.ProgramID == "" {
		return stays, len(names) > 1, nil
	}
	var different bool
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.people_pairs WHERE different AND one = ANY($1::uuid[]) AND other = ANY($1::uuid[]))`, ids).Scan(&different); err != nil {
		return stays, false, err
	}
	if different {
		return stays, false, ErrSaidDifferent
	}
	return stays, len(names) > 1, nil
}

// Unite puts any number of people together.
func (repository *Repository) Unite(ctx context.Context, actor changelog.Actor, union Union) (undo string, err error) {
	if union.Name, err = tidy(union.Name); err != nil {
		return "", err
	}
	ids, err := union.people()
	if err != nil {
		return "", err
	}
	return repository.step(ctx, actor, ofPerson, ids[0], func(ctx context.Context, step *step) error {
		stays, differ, err := step.known(ctx, actor, union, ids)
		if err != nil {
			return err
		}
		if differ && union.Stays == "" && union.Name == "" {
			return ErrNamesDiffer
		}
		if union.Name != "" {
			if err := step.nameIsFree(ctx, union.Name, ids...); err != nil {
				return err
			}
		}
		gone := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == stays.ID })
		if err := step.join(ctx, gone, stays.ID, Faces{}); err != nil || union.Name == "" {
			return err
		}
		_, err = step.Exec(ctx, `UPDATE carlina.people SET name = $2 WHERE person_id = $1::uuid`, stays.ID, union.Name)
		return err
	})
}

// Ask leaves it to somebody else whether people are the same one: each of them and the one
// who would stay. reason is what they read with the question.
func (repository *Repository) Ask(ctx context.Context, actor changelog.Actor, union Union, reason string) (undo string, err error) {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" || len([]rune(reason)) > maximumReason || strings.ContainsFunc(reason, unicode.IsControl) {
		return "", photolist.InputError(fmt.Sprintf("a question needs a reason of up to %d letters", maximumReason))
	}
	ids, err := union.people()
	if err != nil {
		return "", err
	}
	return repository.step(ctx, actor, ofPerson, ids[0], func(ctx context.Context, step *step) error {
		stays, _, err := step.known(ctx, actor, union, ids)
		if err != nil {
			return err
		}
		step.about = stays.ID
		if err := step.touch(ctx, ids, nil); err != nil {
			return err
		}
		if slices.ContainsFunc(step.before.People, func(person person) bool { return person.Hidden }) {
			return photolist.InputError("nobody gets a question about somebody who is hidden")
		}
		step.changed = ids // An answer that comes later must not go with the question.
		// Without exemplars, nobody knows how alike they are.
		_, err = step.Exec(ctx, `
			WITH exemplar AS MATERIALIZED (SELECT person_id, embedding FROM carlina.exemplars WHERE person_id = ANY($1::uuid[]))
			INSERT INTO carlina.people_pairs (one, other, likeness, reason)
			SELECT least(one.person_id, other.person_id), greatest(one.person_id, other.person_id), COALESCE(alike.likeness, 0), $3
			FROM (SELECT $2::uuid AS person_id) AS one JOIN (SELECT unnest($1::uuid[]) AS person_id) AS other ON other.person_id <> one.person_id
			CROSS JOIN LATERAL `+alikeSQL+` AS alike
			ON CONFLICT (one, other) DO UPDATE SET reason = excluded.reason`, ids, stays.ID, reason)
		return err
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
		if one, other := people[0].Name, people[1].Name; one != "" && other != "" && !strings.EqualFold(one, other) {
			return ErrNamesDiffer
		}
		goes, stays := people[0], people[1]
		if goes.Name != "" && stays.Name == "" || (goes.Name == "") == (stays.Name == "") && goes.Faces > stays.Faces {
			goes, stays = stays, goes
		}
		return step.join(ctx, []string{goes.ID}, stays.ID, Faces{})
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
// the job looks for somebody else. Where there is no face to see, nobody is left.
func (step *step) leave(ctx context.Context, id string, faces []string) error {
	if err := step.removeUnseen(ctx, id, faces); err != nil {
		return err
	}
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

// removeUnseen deletes those of the marks of a person that have no face to see.
func (step *step) removeUnseen(ctx context.Context, id string, faces []string) error {
	rows, _ := step.Query(ctx, `
		SELECT face.face_id::text, face.revision_id::text, member.asset_id::text
		FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id)
		WHERE member.person_id = $1::uuid AND member.face_id = ANY($2::uuid[]) AND member.unseen`, id, faces)
	unseen, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (markedFace, error) {
		mark := markedFace{Nowhere: true}
		err := row.Scan(&mark.ID, &mark.Revision, &mark.Asset)
		return mark, err
	})
	if err != nil || len(unseen) == 0 {
		return err
	}
	step.before.RemovedMarks = append(step.before.RemovedMarks, unseen...)
	step.changed = append(step.changed, id) // They come back only to somebody who is still the same.
	return previews.Faces.Remove(ctx, step, `face_id = ANY($1::uuid[])`, markedIDs(unseen))
}

// pairsFollow gives the questions about the people $1, and the answers, to $2.
var pairsFollow = []string{
	`DELETE FROM carlina.people_pairs WHERE one = ANY($1::uuid[] || $2::uuid) AND other = ANY($1::uuid[] || $2::uuid)`,
	`INSERT INTO carlina.people_pairs AS pair (one, other, likeness, different, reason)
	SELECT least(third.id, $2::uuid), greatest(third.id, $2::uuid), max(given.likeness), bool_or(given.different), max(given.reason)
	FROM carlina.people_pairs AS given CROSS JOIN LATERAL (SELECT CASE WHEN given.one = ANY($1::uuid[]) THEN given.other ELSE given.one END AS id) AS third
	WHERE given.one = ANY($1::uuid[]) OR given.other = ANY($1::uuid[])
	GROUP BY third.id
	ON CONFLICT (one, other) DO UPDATE
	SET likeness = greatest(pair.likeness, excluded.likeness), different = pair.different OR excluded.different,
		reason = CASE pair.reason WHEN '' THEN excluded.reason ELSE pair.reason END`,
}

// join makes people part of another one. What somebody has said about any of them holds for
// the one who stays.
func (step *step) join(ctx context.Context, gone []string, stays string, faces Faces) error {
	step.about = stays
	faces, err := step.seen(ctx, faces)
	if err != nil {
		return err
	}
	// The faces that move, and those that somebody has taken from one who goes and the
	// gallery has given to the one who stays.
	rows, _ := step.Query(ctx, `
		SELECT face_id::text FROM carlina.person_faces AS face WHERE person_id = ANY($1::uuid[])
		UNION
		SELECT face_id::text FROM carlina.person_faces AS face JOIN carlina.faces_taken_away AS taken USING (face_id)
		WHERE face.person_id = $2::uuid AND NOT face.confirmed AND taken.person_id = ANY($1::uuid[])`, gone, stays)
	moving, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := step.touch(ctx, append(slices.Clone(gone), stays), slices.Concat(moving, faces.Are, faces.AreNot)); err != nil {
		return err
	}
	step.changed = append(slices.Clone(gone), stays)
	for _, goes := range gone {
		if err := step.sortOut(ctx, goes, faces); err != nil {
			return err
		}
	}
	if _, err := step.Exec(ctx, `
		DELETE FROM carlina.faces_taken_away WHERE person_id = $1::uuid AND face_id = ANY($2::uuid[])`, stays, faces.Are); err != nil {
		return err
	}
	for _, change := range slices.Concat([]string{
		`UPDATE carlina.people AS person SET name = given.name
		FROM (SELECT name FROM carlina.people WHERE person_id = ANY($1::uuid[]) AND name <> '' ORDER BY person_id LIMIT 1) AS given
		WHERE person.person_id = $2::uuid AND person.name = ''`,
		`UPDATE carlina.person_faces SET person_id = $2::uuid WHERE person_id = ANY($1::uuid[])`,
		`UPDATE carlina.people_joined SET person_id = $2::uuid WHERE person_id = ANY($1::uuid[])`,
		`INSERT INTO carlina.people_joined (gone_id, person_id) SELECT unnest($1::uuid[]), $2::uuid`,
		`INSERT INTO carlina.faces_taken_away (face_id, person_id)
		SELECT taken.face_id, $2::uuid FROM carlina.faces_taken_away AS taken JOIN carlina.person_faces AS face USING (face_id)
		WHERE taken.person_id = ANY($1::uuid[]) AND NOT (face.person_id = $2::uuid AND face.confirmed)
		ON CONFLICT DO NOTHING`,
	}, pairsFollow) {
		if _, err := step.Exec(ctx, change, gone, stays); err != nil {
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
