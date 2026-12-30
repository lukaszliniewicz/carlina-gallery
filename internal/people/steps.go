package people

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// keepSteps is how long somebody can take back what they have done.
const keepSteps = "90 days"

const ofPerson = `SELECT library_id::text FROM carlina.people WHERE person_id = $1::uuid`

// step is one thing that somebody does to people of a library.
type step struct {
	pgx.Tx
	id, library string
	// about is the person whose name the log has if a program does it.
	about string
	// origins are those whose photos the person who does it may see.
	origins   []string
	mayChange bool
	before    before
	// changed are the people about whom more is different than whose some faces are.
	changed []string
	// waiting are those whom the job has to look at.
	waiting []string
}

// before is what a step has changed, as it was. What it has added is there too.
type before struct {
	People []person `json:"people"`
	Faces  []face   `json:"faces"`
	Said   said     `json:"said"`
	Added  said     `json:"added"`
	// Marks and faces made or removed by a step that marks a face by hand.
	AddedPeople  []string     `json:"added_people,omitempty"`
	AddedMarks   []markedFace `json:"added_marks,omitempty"`
	AddedMembers []string     `json:"added_members,omitempty"`
	AddedIn      []string     `json:"added_in,omitempty"` // the photos of AddedMembers
	RemovedMarks []markedFace `json:"removed_marks,omitempty"`
}

// markedFace is a row of carlina.faces that somebody has marked by hand, as it
// is needed to make it again or take it away.
type markedFace struct {
	ID         string  `json:"id"`
	Asset      string  `json:"asset"`
	Revision   string  `json:"revision"`
	X          float32 `json:"x"`
	Y          float32 `json:"y"`
	Width      float32 `json:"width"`
	Height     float32 `json:"height"`
	SkipPoints bool    `json:"skip_points"`
	// Nowhere says that it is somebody without a face in the photo.
	Nowhere bool `json:"nowhere,omitempty"`
}

type person struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Hidden bool   `json:"hidden"`
	Cover  string `json:"cover"`
	Step   string `json:"step"` // that had changed them before
	Faces  int    `json:"-"`
	// Gone says that the step has left nothing of them.
	Gone bool `json:"gone"`
}

type face struct {
	ID        string  `json:"id"`
	Person    string  `json:"person"`
	Confirmed bool    `json:"confirmed"`
	Likeness  float32 `json:"likeness"`
	Step      string  `json:"step"`
	Asset     string  `json:"asset,omitempty"`
	Origin    string  `json:"origin,omitempty"`
	Again     bool    `json:"again,omitempty"`
	Unseen    bool    `json:"unseen,omitempty"`
}

// said is what somebody has said that is not about one face of one person, and the
// open questions.
type said struct {
	TakenAway []takenAway `json:"taken_away"`
	Pairs     []pair      `json:"pairs"`
	Joined    []joined    `json:"joined"`
}

type takenAway struct {
	Face   string `json:"face"`
	Person string `json:"person"`
}

type pair struct {
	ID        string  `json:"id"`
	One       string  `json:"one"`
	Other     string  `json:"other"`
	Likeness  float32 `json:"likeness"`
	Different bool    `json:"different"`
	Reason    string  `json:"reason,omitempty"`
}

// joined is the ID of somebody who is part of another person now.
type joined struct {
	Gone      string `json:"gone"`
	Person    string `json:"person"`
	ByGallery bool   `json:"by_gallery,omitempty"`
}

// step runs a change and returns the ID under which it can be taken back. That of a
// program is in the log under the same ID. find is the query for the library of what
// the ID stands for.
func (repository *Repository) step(
	ctx context.Context, actor changelog.Actor, find, id string, change func(context.Context, *step) error,
) (undo string, err error) {
	if !isID(id) {
		return "", photolist.ErrNotFound
	}
	return repository.stepIn(ctx, actor, func(transaction pgx.Tx) (library string, err error) {
		err = transaction.QueryRow(ctx, find, id).Scan(&library)
		return library, missing(err)
	}, change)
}

// stepIn is a step in the library that prepare returns. The locks on photos and
// settings that a change needs come before those on people, so prepare takes them.
func (repository *Repository) stepIn(
	ctx context.Context, actor changelog.Actor, prepare func(pgx.Tx) (library string, err error), change func(context.Context, *step) error,
) (undo string, err error) {
	undo, err = database.Retry(ctx, func() (undo string, err error) {
		err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
			if err := changelog.Hold(ctx, transaction, actor); err != nil {
				return err
			}
			library, err := prepare(transaction)
			if err != nil {
				return err
			}
			step, err := begin(ctx, transaction, actor, library)
			if err != nil {
				return err
			}
			if err := step.QueryRow(ctx, `
				WITH old AS (DELETE FROM carlina.people_steps WHERE at < now() - $3::interval)
				INSERT INTO carlina.people_steps (user_id, library_id) VALUES ($1::uuid, $2::uuid) RETURNING step_id::text`,
				actor.UserID, step.library, keepSteps).Scan(&step.id); err != nil {
				return err
			}
			if err := change(ctx, step); err != nil {
				return err
			}
			undo = step.id
			if err := step.finish(ctx); err != nil || actor.ProgramID == "" {
				return err
			}
			return step.log(ctx, actor)
		})
		return undo, err
	})
	if err != nil {
		return "", failed("change people", err)
	}
	return undo, nil
}

// begin locks the people of a library for somebody who belongs to it.
func begin(ctx context.Context, transaction pgx.Tx, actor changelog.Actor, library string) (*step, error) {
	step := &step{Tx: transaction, library: library}
	if err := lock(ctx, step, step.library); err != nil {
		return nil, err
	}
	if err := step.QueryRow(ctx, `
		SELECT membership.role <> 'viewer' FROM carlina.library_memberships AS membership JOIN carlina.users AS person USING (user_id)
		WHERE membership.library_id = $1::uuid AND membership.user_id = $2::uuid AND membership.state = 'active' AND person.state = 'active'
		FOR SHARE`, step.library, actor.UserID).Scan(&step.mayChange); err != nil {
		return nil, missing(err)
	}
	var err error
	step.origins, err = photolist.Origins(ctx, step, actor.UserID)
	return step, err
}

// person returns somebody whom the person who asks may change.
func (step *step) person(ctx context.Context, id string) (person, error) {
	person := person{ID: id}
	if err := step.QueryRow(ctx, `
		SELECT name, (SELECT count(*) FROM carlina.person_faces WHERE person_id = $1::uuid) FROM carlina.people
		WHERE person_id = $1::uuid AND library_id = $2::uuid
		  AND EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.person_id = $1::uuid AND face.origin_id = ANY($3::uuid[]))`,
		id, step.library, step.origins).Scan(&person.Name, &person.Faces); err != nil {
		return person, missing(err)
	}
	if !step.mayChange && person.Name == "" { // Those who may only look do not see groups.
		return person, photolist.ErrNotFound
	}
	if !step.mayChange {
		return person, ErrNotAllowed
	}
	return person, nil
}

// seen leaves out the faces that the person who asks does not see. Some may be gone
// since they have opened the page.
func (step *step) seen(ctx context.Context, faces Faces) (Faces, error) {
	for _, list := range []*[]string{&faces.Are, &faces.AreNot} {
		if len(*list) == 0 {
			continue
		}
		rows, _ := step.Query(ctx, `
			SELECT face.face_id::text FROM carlina.person_faces AS face JOIN carlina.people AS person USING (person_id)
			WHERE face.face_id = ANY($1::uuid[]) AND face.origin_id = ANY($2::uuid[]) AND person.library_id = $3::uuid`,
			valid(*list), step.origins, step.library)
		var err error
		if *list, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return faces, err
		}
	}
	return faces, nil
}

// touch remembers people and faces that are about to change.
func (step *step) touch(ctx context.Context, people, faces []string) (err error) {
	rows, _ := step.Query(ctx, `
		SELECT person_id::text, name, hidden, COALESCE(cover_id::text, ''), COALESCE(step_id::text, '') FROM carlina.people
		WHERE person_id = ANY($1::uuid[]) ORDER BY person_id`, people)
	if step.before.People, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (person person, err error) {
		err = row.Scan(&person.ID, &person.Name, &person.Hidden, &person.Cover, &person.Step)
		return person, err
	}); err != nil {
		return err
	}
	rows, _ = step.Query(ctx, `
		SELECT face_id::text, person_id::text, confirmed, likeness, COALESCE(step_id::text, ''),
			asset_id::text, COALESCE(origin_id::text, ''), again, unseen FROM carlina.person_faces
		WHERE face_id = ANY($1::uuid[]) ORDER BY face_id FOR UPDATE`, faces)
	if step.before.Faces, err = pgx.CollectRows(rows, pgx.RowToStructByPos[face]); err != nil {
		return err
	}
	step.before.Said, err = step.said(ctx)
	return err
}

func (step *step) people() []string {
	return each(step.before.People, func(person person) string { return person.ID })
}

func (step *step) faces() []string {
	ids := each(step.before.Faces, func(face face) string { return face.ID })
	ids = append(ids, step.before.AddedMembers...)
	for _, mark := range step.before.AddedMarks {
		ids = append(ids, mark.ID)
	}
	return ids
}

// assets are the photos in which a step has marked a face or taken a mark away.
func (step *step) assets() []string { return step.before.assets() }

func (before before) assets() []string {
	assets := slices.Clone(before.AddedIn)
	for _, mark := range slices.Concat(before.AddedMarks, before.RemovedMarks) {
		if mark.Asset != "" && !slices.Contains(assets, mark.Asset) {
			assets = append(assets, mark.Asset)
		}
	}
	return assets
}

// said reads what is known about the people and faces of the step.
func (step *step) said(ctx context.Context) (known said, err error) {
	rows, _ := step.Query(ctx, `
		SELECT face_id::text, person_id::text FROM carlina.faces_taken_away WHERE face_id = ANY($1::uuid[]) OR person_id = ANY($2::uuid[])`,
		step.faces(), step.people())
	if known.TakenAway, err = pgx.CollectRows(rows, pgx.RowToStructByPos[takenAway]); err != nil {
		return known, err
	}
	rows, _ = step.Query(ctx, `
		SELECT pair_id::text, one::text, other::text, likeness, different, reason FROM carlina.people_pairs WHERE one = ANY($1::uuid[]) OR other = ANY($1::uuid[])`,
		step.people())
	if known.Pairs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[pair]); err != nil {
		return known, err
	}
	rows, _ = step.Query(ctx, `SELECT gone_id::text, person_id::text, by_gallery FROM carlina.people_joined WHERE person_id = ANY($1::uuid[])`, step.people())
	known.Joined, err = pgx.CollectRows(rows, pgx.RowToStructByPos[joined])
	return known, err
}

// finish keeps what the step needs to be taken back.
func (step *step) finish(ctx context.Context) error {
	if err := step.settle(ctx, step.people()); err != nil {
		return err
	}
	after, err := step.said(ctx)
	if err != nil {
		return err
	}
	step.before.Said, step.before.Added = step.before.Said.without(after), after.without(step.before.Said)

	covers := map[string]string{}
	var id, cover string
	rows, _ := step.Query(ctx, `SELECT person_id::text, COALESCE(cover_id::text, '') FROM carlina.people WHERE person_id = ANY($1::uuid[])`, step.people())
	if _, err := pgx.ForEachRow(rows, []any{&id, &cover}, func() error { covers[id] = cover; return nil }); err != nil {
		return err
	}
	people := []person{}
	for _, person := range step.before.People {
		cover, left := covers[person.ID]
		if person.Gone = !left; !left || cover != person.Cover || slices.Contains(step.changed, person.ID) {
			people = append(people, person)
		}
	}
	step.before.People = people
	peopleTouched := slices.Concat(step.people(), step.before.AddedPeople)
	for _, change := range []struct {
		sql       string
		arguments []any
	}{
		{`UPDATE carlina.people SET step_id = $1::uuid WHERE person_id = ANY($2::uuid[])`, []any{step.id, peopleTouched}},
		{`UPDATE carlina.person_faces SET step_id = $1::uuid WHERE face_id = ANY($2::uuid[])`, []any{step.id, step.faces()}},
		{`UPDATE carlina.people_steps SET before = $2 WHERE step_id = $1::uuid`, []any{step.id, step.before}},
	} {
		if _, err := step.Exec(ctx, change.sql, change.arguments...); err != nil {
			return err
		}
	}
	return nil
}

// log writes down what a program has done.
func (step *step) log(ctx context.Context, actor changelog.Actor) error {
	var name string
	for _, person := range step.before.People {
		if person.ID == step.about { // Whoever has lost all faces is gone by now.
			name = person.Name
		}
	}
	if err := step.QueryRow(ctx, `SELECT COALESCE((SELECT name FROM carlina.people WHERE person_id = $1::uuid), $2)`, step.about, name).Scan(&name); err != nil {
		return err
	}
	return changelog.Write(ctx, step, actor, changelog.Entry{
		ID: step.id, About: changelog.Person, Change: map[string]string{"what": "changed", "name": name},
		// What is needed for that is in the step.
		Undo: []changelog.Step{{Photos: []string{}, Change: json.RawMessage("{}")}},
	})
}

// settle puts right what follows from the people of faces that the step has touched,
// and calls the job. people are those who may have lost all of theirs.
func (step *step) settle(ctx context.Context, people []string) error {
	for _, change := range []struct {
		sql       string
		arguments []any
	}{
		{`UPDATE carlina.person_faces AS face SET again = counted.again
			FROM (
				SELECT face_id, row_number() OVER (PARTITION BY asset_id, person_id ORDER BY face_id) > 1 AS again
				FROM carlina.person_faces
				WHERE asset_id IN (SELECT asset_id FROM carlina.person_faces WHERE face_id = ANY($1::uuid[]))
				   OR asset_id = ANY($2::uuid[])
			) AS counted
			WHERE counted.face_id = face.face_id AND counted.again <> face.again`, []any{step.faces(), step.assets()}},
		{`DELETE FROM carlina.exemplars AS exemplar USING carlina.person_faces AS face
			WHERE exemplar.face_id = ANY($1::uuid[]) AND face.face_id = exemplar.face_id AND face.person_id <> exemplar.person_id`, []any{step.faces()}},
		{`UPDATE carlina.people AS person SET cover_id = NULL
			WHERE person_id = ANY($1::uuid[]) AND cover_id IS NOT NULL
			  AND NOT EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.face_id = person.cover_id AND face.person_id = person.person_id)`, []any{people}},
		{`UPDATE carlina.people SET waiting_since = clock_timestamp() WHERE person_id = ANY($1::uuid[])`, []any{step.waiting}},
	} {
		if _, err := step.Exec(ctx, change.sql, change.arguments...); err != nil {
			return err
		}
	}
	if err := forgetEmpty(ctx, step, people); err != nil {
		return err
	}
	if len(step.waiting) == 0 {
		return nil
	}
	return wake(ctx, step, step.library)
}

// Undo takes back what somebody has done. It is refused if somebody has decided
// something else since about one of the faces or people. What the gallery has done by
// itself since does not matter, unless it has found a face where somebody had marked one.
func (repository *Repository) Undo(ctx context.Context, actor changelog.Actor, id string) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
			if !isID(id) {
				return photolist.ErrNotFound
			}
			if err := changelog.Hold(ctx, transaction, actor); err != nil {
				return err
			}
			var library string
			var then before
			if err := transaction.QueryRow(ctx, `
				SELECT library_id::text, before FROM carlina.people_steps WHERE step_id = $1::uuid AND user_id = $2::uuid`,
				id, actor.UserID).Scan(&library, &then); err != nil {
				return missing(err)
			}
			if marked := then.assets(); len(marked) > 0 {
				if err := lockMarkPhotos(ctx, transaction, marked); err != nil {
					return err
				}
			}
			step, err := begin(ctx, transaction, actor, library)
			if err != nil {
				return err
			}
			if err := step.QueryRow(ctx, `
				DELETE FROM carlina.people_steps WHERE step_id = $1::uuid AND user_id = $2::uuid RETURNING before`, id, actor.UserID).Scan(&step.before); err != nil {
				return missing(err)
			}
			if !step.mayChange {
				return ErrNotAllowed
			}
			step.id = id
			if err := step.undo(ctx); err != nil {
				return err
			}
			return changelog.Done(ctx, step, changelog.Entry{ID: id, LastStep: math.MaxInt64})
		})
	})
	return failed("take back a change of people", err)
}

// maySeeAgain makes sure that whoever takes a step back still sees a photo of each person whom
// it is about, and the photos with marks. Those in the trash count, too.
func (step *step) maySeeAgain(ctx context.Context) error {
	var hidden bool
	if err := step.QueryRow(ctx, `
		WITH back AS MATERIALIZED (
			SELECT was.person AS person_id, COALESCE(face.asset_id, was.asset) AS asset_id
			FROM jsonb_to_recordset($2::jsonb) AS was (id uuid, person uuid, asset uuid) LEFT JOIN carlina.person_faces AS face ON face.face_id = was.id
			WHERE face.face_id IS NOT NULL OR was.id = ANY($5::uuid[]) -- A mark that was deleted comes back, too.
		)
		SELECT EXISTS (
			SELECT FROM (SELECT unnest($1::uuid[]) AS id UNION SELECT person_id FROM back) AS person
			CROSS JOIN LATERAL (
				SELECT asset_id FROM carlina.person_faces WHERE person_id = person.id
				UNION ALL SELECT asset_id FROM back WHERE person_id = person.id
			) AS face
			LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = face.asset_id AND photo.origin_id = ANY($3::uuid[])
			GROUP BY person.id HAVING count(photo.asset_id) = 0
		) OR EXISTS (
			SELECT FROM unnest($4::uuid[]) AS marked (asset_id)
			WHERE NOT EXISTS (SELECT FROM carlina.listed_photos AS photo WHERE photo.asset_id = marked.asset_id AND photo.origin_id = ANY($3::uuid[])))`,
		step.people(), step.before.Faces, step.origins, step.assets(), markedIDs(step.before.RemovedMarks)).Scan(&hidden); err != nil {
		return err
	}
	if hidden {
		return photolist.ErrNotFound
	}
	return nil
}

func (step *step) undo(ctx context.Context) error {
	if err := step.maySeeAgain(ctx); err != nil {
		return err
	}
	changed := slices.DeleteFunc(slices.Clone(step.before.People), func(person person) bool { return person.Gone })
	if _, err := step.Exec(ctx, `SELECT FROM carlina.person_faces WHERE face_id = ANY($1::uuid[]) ORDER BY face_id FOR UPDATE`, step.faces()); err != nil {
		return err
	}
	addedMarks := markedIDs(step.before.AddedMarks)
	removedMarks := markedIDs(step.before.RemovedMarks)
	var same bool
	if err := step.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.people WHERE person_id = ANY($2::uuid[]) AND step_id = $1::uuid) = cardinality($2::uuid[])
			AND (SELECT count(*) FROM carlina.people WHERE person_id = ANY(COALESCE($4::uuid[], '{}'::uuid[])) AND step_id = $1::uuid) = cardinality(COALESCE($4::uuid[], '{}'::uuid[]))
			AND NOT EXISTS (SELECT FROM carlina.person_faces WHERE face_id = ANY($3::uuid[]) AND step_id IS DISTINCT FROM $1::uuid)
			AND (SELECT count(*) FROM carlina.person_faces WHERE face_id = ANY(COALESCE($5::uuid[], '{}'::uuid[])) AND step_id = $1::uuid) = cardinality(COALESCE($5::uuid[], '{}'::uuid[]))
			AND (SELECT count(*) FROM carlina.person_faces WHERE face_id = ANY(COALESCE($6::uuid[], '{}'::uuid[])) AND step_id = $1::uuid) = cardinality(COALESCE($6::uuid[], '{}'::uuid[]))
			AND (SELECT count(*) FROM carlina.faces WHERE by_hand AND face_id = ANY(COALESCE($7::uuid[], '{}'::uuid[]))) = cardinality(COALESCE($7::uuid[], '{}'::uuid[]))
			AND NOT EXISTS (SELECT FROM carlina.faces WHERE face_id = ANY(COALESCE($8::uuid[], '{}'::uuid[])))`,
		step.id, each(changed, func(person person) string { return person.ID }), step.faces(),
		step.before.AddedPeople, step.before.AddedMembers, addedMarks, addedMarks, removedMarks).Scan(&same); err != nil {
		return err
	}
	if !same {
		return ErrChangedSince
	}
	if err := restoreRemovedMarks(ctx, step); err != nil {
		return err
	}
	for _, person := range step.before.People {
		// Each of them gets back their own name.
		if err := step.nameIsFree(ctx, person.Name, step.people()...); errors.Is(err, ErrNameTaken) {
			return ErrChangedSince
		} else if err != nil {
			return err
		}
	}
	rows, _ := step.Query(ctx, `SELECT DISTINCT person_id::text FROM carlina.person_faces WHERE face_id = ANY($1::uuid[])`, step.faces())
	holders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if _, err := step.Exec(ctx, `
		INSERT INTO carlina.people AS person (person_id, library_id, name, hidden, cover_id, step_id)
		SELECT was.id, $2::uuid, was.name, was.hidden, cover.face_id, NULLIF(was.step, '')::uuid
		FROM jsonb_to_recordset($1::jsonb) AS was (id uuid, name text, hidden boolean, cover text, step text)
		LEFT JOIN carlina.faces AS cover ON cover.face_id = NULLIF(was.cover, '')::uuid
		ON CONFLICT (person_id) DO UPDATE SET name = excluded.name, hidden = excluded.hidden, cover_id = excluded.cover_id, step_id = excluded.step_id`,
		step.before.People, step.library); err != nil {
		return err
	}
	var lost bool // Somebody may have been put together with another person since.
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM jsonb_to_recordset($1::jsonb) AS was (id uuid, person uuid) JOIN carlina.person_faces AS face ON face.face_id = was.id
			WHERE NOT EXISTS (SELECT FROM carlina.people AS person WHERE person.person_id = was.person))`, step.before.Faces).Scan(&lost); err != nil {
		return err
	}
	if lost {
		return ErrChangedSince
	}
	for _, change := range []struct {
		sql       string
		arguments []any
	}{
		{`UPDATE carlina.person_faces AS face SET person_id = was.person, confirmed = was.confirmed, likeness = was.likeness, step_id = NULLIF(was.step, '')::uuid
			FROM jsonb_to_recordset($1::jsonb) AS was (id uuid, person uuid, confirmed boolean, likeness real, step text) WHERE face.face_id = was.id`, []any{step.before.Faces}},
		{`INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, likeness, again, unseen, step_id)
			SELECT was.id, was.person, was.asset, NULLIF(was.origin, '')::uuid, was.confirmed, was.likeness, COALESCE(was.again, FALSE), COALESCE(was.unseen, FALSE), NULLIF(was.step, '')::uuid
			FROM jsonb_to_recordset($1::jsonb) AS was (id uuid, person uuid, asset uuid, origin text, confirmed boolean, likeness real, again boolean, unseen boolean, step text)
			WHERE was.asset IS NOT NULL AND NOT EXISTS (SELECT FROM carlina.person_faces WHERE face_id = was.id)
			  AND EXISTS (SELECT FROM carlina.faces WHERE face_id = was.id)`, []any{step.before.Faces}},
		{`DELETE FROM carlina.faces_taken_away AS taken USING jsonb_to_recordset($1::jsonb) AS added (face uuid, person uuid)
			WHERE taken.face_id = added.face AND taken.person_id = added.person`, []any{step.before.Added.TakenAway}},
		{`INSERT INTO carlina.faces_taken_away (face_id, person_id)
			SELECT face.face_id, person.person_id FROM jsonb_to_recordset($1::jsonb) AS was (face uuid, person uuid)
			JOIN carlina.faces AS face ON face.face_id = was.face JOIN carlina.people AS person ON person.person_id = was.person
			ON CONFLICT DO NOTHING`, []any{step.before.Said.TakenAway}},
		{`DELETE FROM carlina.people_pairs WHERE pair_id IN (SELECT id FROM jsonb_to_recordset($1::jsonb) AS added (id uuid))`, []any{step.before.Added.Pairs}},
		{`INSERT INTO carlina.people_pairs (pair_id, one, other, likeness, different, reason)
			SELECT was.id, was.one, was.other, was.likeness, was.different, COALESCE(was.reason, '')
			FROM jsonb_to_recordset($1::jsonb) AS was (id uuid, one uuid, other uuid, likeness real, different boolean, reason text)
			JOIN carlina.people AS one ON one.person_id = was.one JOIN carlina.people AS other ON other.person_id = was.other
			ON CONFLICT (one, other) DO NOTHING`, []any{step.before.Said.Pairs}},
		{`DELETE FROM carlina.people_joined WHERE gone_id IN (SELECT gone FROM jsonb_to_recordset($1::jsonb) AS added (gone uuid))`, []any{step.before.Added.Joined}},
		{`INSERT INTO carlina.people_joined (gone_id, person_id, by_gallery)
			SELECT was.gone, person.person_id, COALESCE(was.by_gallery, FALSE) FROM jsonb_to_recordset($1::jsonb) AS was (gone uuid, person uuid, by_gallery boolean)
			JOIN carlina.people AS person ON person.person_id = was.person`, []any{step.before.Said.Joined}},
	} {
		if _, err := step.Exec(ctx, change.sql, change.arguments...); err != nil {
			return err
		}
	}
	var decided bool // Somebody may have given a name to a face that is about to leave.
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.people AS person WHERE person_id = ANY($1::uuid[])
			AND NOT person_id = ANY(COALESCE($2::uuid[], '{}'::uuid[])) AND (name <> '' OR hidden)
			AND NOT EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.person_id = person.person_id))`,
		holders, step.before.AddedPeople).Scan(&decided); err != nil {
		return err
	}
	if decided {
		return ErrChangedSince
	}
	if err := deleteAddedFaces(ctx, step); err != nil {
		return err
	}
	if err := requeueRestoredMarks(ctx, step); err != nil {
		return err
	}
	for _, face := range step.before.Faces {
		step.waiting = append(step.waiting, face.Person)
	}
	step.waiting = append(step.waiting, holders...)
	slices.Sort(step.waiting)
	step.waiting = slices.Compact(step.waiting)
	return step.settle(ctx, slices.Concat(holders, step.people()))
}

func each[T any](list []T, of func(T) string) []string {
	ids := make([]string, len(list))
	for index, item := range list {
		ids[index] = of(item)
	}
	return ids
}

func (known said) without(other said) said {
	return said{without(known.TakenAway, other.TakenAway), without(known.Pairs, other.Pairs), without(known.Joined, other.Joined)}
}

// without returns what is in a list and not in another one.
func without[T comparable](list, other []T) []T {
	known := make(map[T]bool, len(other))
	for _, item := range other {
		known[item] = true
	}
	return slices.DeleteFunc(slices.Clone(list), func(item T) bool { return known[item] })
}

// failed adds what was going on to an error, but not to one that is an answer.
func failed(what string, err error) error {
	var wrong photolist.InputError
	for _, answer := range []error{photolist.ErrNotFound, ErrNotAllowed, ErrNameTaken, ErrNamesDiffer, ErrSaidDifferent, ErrChangedSince, ErrFacesOff, ErrSomebodyThere, ErrFoundByGallery, access.ErrSignedOut, changelog.ErrEnded} {
		if errors.Is(err, answer) {
			return err
		}
	}
	if err == nil || errors.As(err, &wrong) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
}
