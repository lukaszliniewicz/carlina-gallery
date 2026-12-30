package people

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// batch is how many faces one transaction sorts in. Whoever changes something in the
// meantime waits for it.
const batch = 10

// maximumCandidates is far more than are ever like one face. It is there for the
// database, which would prepare for thousands otherwise and read all people.
const maximumCandidates = 100

// untouchedSQL matches somebody about whom nobody has said anything, but for confirmed
// faces.
func untouchedSQL(person string) string {
	return strings.ReplaceAll(`(
	person.name = '' AND NOT person.hidden AND person.cover_id IS NULL
	AND NOT EXISTS (SELECT FROM carlina.faces_taken_away AS taken WHERE taken.person_id = person.person_id)
	AND NOT EXISTS (SELECT FROM carlina.people_joined AS joined WHERE joined.person_id = person.person_id AND NOT joined.by_gallery)
	AND NOT EXISTS (SELECT FROM carlina.people_pairs AS pair WHERE pair.different AND person.person_id IN (pair.one, pair.other)))`, "person.", person+".")
}

// aloneSQL matches a group of one face about which nobody has said anything. Only
// such faces move by themselves. The query around it calls the group person.
var aloneSQL = `(` + untouchedSQL("person") + `
	AND (SELECT count(*) = 1 AND NOT bool_or(member.confirmed) FROM (
		SELECT confirmed FROM carlina.person_faces WHERE person_id = person.person_id LIMIT 2) AS member))`

// standsSQL says whether a face is large and clear enough to stand for somebody. One
// that somebody has marked by hand has no score.
func standsSQL(face string) string {
	return fmt.Sprintf(`(%[1]s.pixels >= %[2]d AND (%[1]s.by_hand OR %[1]s.score >= %[3]g))`, face, exemplarPixels, exemplarScore)
}

// exemplarsSQL says how many exemplars of a model somebody has, and whether these are
// the faces that somebody has confirmed.
func exemplarsSQL(person, model string) string {
	return fmt.Sprintf(`(SELECT count(*) AS number, count(*) >= %d AND bool_and(exemplar.confirmed) AS decided
		FROM carlina.exemplars AS exemplar WHERE exemplar.person_id = %s AND exemplar.model = %s)`, several, person, model)
}

// decidedSQL says whether several faces that can be exemplars of somebody are confirmed. The
// vectors of some may still be missing, as those of a new version of a photo are at first.
func decidedSQL(person string) string {
	return fmt.Sprintf(`(SELECT count(*) = %[1]d FROM (
		SELECT FROM carlina.person_faces AS sure JOIN carlina.faces AS clear USING (face_id)
		WHERE sure.person_id = %[2]s AND sure.confirmed AND %[3]s LIMIT %[1]d) AS confirmed)`, several, person, standsSQL("clear"))
}

// chosenSQL chooses the exemplars of the people $1 for the model $2. As soon as
// several faces are confirmed, only those count.
var chosenSQL = fmt.Sprintf(`
	SELECT member.face_id, member.person_id, member.confirmed, vector.embedding
	FROM (
		SELECT face_id, person_id, confirmed, count(*) OVER (PARTITION BY person_id) AS number,
			row_number() OVER (PARTITION BY person_id ORDER BY photo.taken_at, face_id) AS place
		FROM (
			SELECT member.*, count(*) FILTER (WHERE member.confirmed) OVER (PARTITION BY member.person_id) >= %d AS decided
			FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id)
			WHERE member.person_id = ANY($1::uuid[]) AND %s
			  AND EXISTS (SELECT FROM carlina.face_vectors AS vector WHERE vector.face_id = member.face_id AND vector.model = $2)
		) AS member LEFT JOIN carlina.listed_photos AS photo USING (asset_id)
		WHERE confirmed OR NOT decided
	) AS member JOIN carlina.face_vectors AS vector ON vector.face_id = member.face_id AND vector.model = $2
	WHERE member.place * %[3]d / member.number > (member.place - 1) * %[3]d / member.number`,
	several, standsSQL("face"), maximumExemplars)

// sorter gives the faces of a library to people.
type sorter struct {
	pgx.Tx
	limits
	model, library string
}

// SortSome looks at those in a library who have been waiting for longest, and says
// whether nobody was. model is the one in use.
func SortSome(ctx context.Context, transaction pgx.Tx, model, libraryID string) (done bool, err error) {
	sorter := sorter{Tx: transaction, limits: ofModel[model], model: model, library: libraryID}
	var person string
	var since time.Time
	var alone bool
	err = sorter.QueryRow(ctx, `
		SELECT person_id::text, waiting_since, `+aloneSQL+` FROM carlina.people AS person
		WHERE library_id = $1::uuid AND waiting_since IS NOT NULL ORDER BY waiting_since, person_id LIMIT 1`, libraryID).Scan(&person, &since, &alone)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err == nil && alone {
		err = sorter.sortIn(ctx)
	} else if err == nil {
		err = sorter.lookAround(ctx, person, since)
	}
	if err != nil {
		return false, fmt.Errorf("sort faces: %w", err)
	}
	return false, nil
}

// lookAround follows what somebody has decided about a person: other faces stand for
// them now, and faces that are alone may be theirs. The search takes about a second in
// a large library, so it comes before the lock.
func (sorter sorter) lookAround(ctx context.Context, person string, since time.Time) error {
	var found []string
	if sorter.near > 0 {
		rows, _ := sorter.Query(ctx, `
			WITH chosen AS MATERIALIZED (`+chosenSQL+`), alone AS MATERIALIZED (
				SELECT person.person_id, member.face_id FROM carlina.people AS person JOIN carlina.person_faces AS member USING (person_id)
				WHERE person.library_id = $3::uuid AND `+aloneSQL+`
			)
			SELECT alone.person_id::text
			FROM alone JOIN carlina.face_vectors AS vector ON vector.face_id = alone.face_id AND vector.model = $2
			WHERE (SELECT count(*) FROM chosen WHERE chosen.embedding <#> vector.embedding <= -$4::float8) >= $5`,
			[]string{person}, sorter.model, sorter.library, sorter.near, several)
		var err error
		if found, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("look for faces of a person: %w", err)
		}
	}
	if err := lock(ctx, sorter, sorter.library); err != nil {
		return err
	}
	if err := chooseExemplars(ctx, sorter, sorter.model, []string{person}); err != nil {
		return err
	}
	if err := sorter.await(ctx, found); err != nil {
		return err
	}
	// Somebody may have changed something else during the search.
	_, err := sorter.Exec(ctx, `UPDATE carlina.people SET waiting_since = NULL WHERE person_id = $1::uuid AND waiting_since = $2`, person, since)
	return err
}

// await has the sorter look at people later, if they are not waiting already.
func (sorter sorter) await(ctx context.Context, people []string) error {
	if len(people) == 0 {
		return nil
	}
	_, err := sorter.Exec(ctx, `
		UPDATE carlina.people SET waiting_since = clock_timestamp() WHERE person_id = ANY($1::uuid[]) AND waiting_since IS NULL`, people)
	return err
}

// chooseExemplars chooses again the faces that stand for people. The transaction
// holds the lock of their library.
func chooseExemplars(ctx context.Context, transaction pgx.Tx, model string, people []string) error {
	_, err := transaction.Exec(ctx, `DELETE FROM carlina.exemplars WHERE person_id = ANY($1::uuid[])`, people)
	if err == nil {
		_, err = transaction.Exec(ctx, `
			INSERT INTO carlina.exemplars (face_id, person_id, library_id, confirmed, model, embedding)
			SELECT chosen.face_id, chosen.person_id, person.library_id, chosen.confirmed, $2, chosen.embedding
			FROM (`+chosenSQL+`) AS chosen JOIN carlina.people AS person USING (person_id)`, people, model)
	}
	if err != nil {
		return fmt.Errorf("choose the faces that stand for a person: %w", err)
	}
	return nil
}

// sortIn looks for somebody for each of the faces that are alone and waiting.
func (sorter sorter) sortIn(ctx context.Context) error {
	if err := lock(ctx, sorter, sorter.library); err != nil {
		return err
	}
	rows, _ := sorter.Query(ctx, `
		SELECT person_id::text FROM carlina.people AS person
		WHERE library_id = $1::uuid AND waiting_since IS NOT NULL AND `+aloneSQL+` ORDER BY waiting_since, person_id LIMIT $2`, sorter.library, batch)
	waiting, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if _, err := sorter.Exec(ctx, `UPDATE carlina.people SET waiting_since = NULL WHERE person_id = ANY($1::uuid[])`, waiting); err != nil {
		return err
	}
	if err := chooseExemplars(ctx, sorter, sorter.model, waiting); err != nil {
		return err
	}
	if sorter.near == 0 {
		return nil
	}
	for _, person := range waiting {
		if err := sorter.settle(ctx, person); err != nil {
			return err
		}
	}
	return nil
}

// candidate is somebody whose exemplars are like a face.
type candidate struct {
	ID string
	// Likenesses are those to the exemplars that are not too different, the most
	// alike first.
	Likenesses []float64
	Exemplars  int
	// Decided says that the exemplars are confirmed faces.
	Decided       bool
	Alone         bool
	Named, Hidden bool
	Faces         int // or several, if there are more
}

// closeness is how alike a face is to somebody.
func (candidate candidate) closeness() float64 {
	nearest := candidate.Likenesses[:min(several, len(candidate.Likenesses))]
	var sum float64
	for _, likeness := range nearest {
		sum += likeness
	}
	return sum / float64(len(nearest))
}

func (candidate candidate) atLeast(limit float64) (number int) {
	for number < len(candidate.Likenesses) && candidate.Likenesses[number] >= limit {
		number++
	}
	return number
}

// takes says whether a face is like enough for this one. For somebody whom nobody
// has confirmed, it has to be like half of the faces and not too different from four
// fifths. Otherwise, a chain of faces between two people would make them one.
func (candidate candidate) takes(limits limits) bool {
	switch {
	case candidate.Decided:
		return candidate.atLeast(limits.near) >= several
	case candidate.Exemplars >= several:
		return candidate.atLeast(limits.near) >= max(several, (candidate.Exemplars+1)/2) && 5*candidate.atLeast(limits.ask) >= 4*candidate.Exemplars
	default:
		return candidate.Exemplars > 1 && candidate.atLeast(limits.start) == candidate.Exemplars
	}
}

// choose returns the one to whom a face belongs, if that is clear. The candidates
// are sorted, the closest first.
func choose(limits limits, candidates []candidate) (candidate, bool) {
	if len(candidates) == 0 || !candidates[0].takes(limits) {
		return candidate{}, false
	}
	first := candidates[0]
	if first.Decided && len(candidates) > 1 && first.closeness()-candidates[1].closeness() < limits.ahead {
		return candidate{}, false
	}
	return first, true
}

// settle finds somebody for a face that is alone. It stays alone if that is not clear.
func (sorter sorter) settle(ctx context.Context, alone string) error {
	found, err := sorter.candidates(ctx, alone)
	if err != nil || len(found) == 0 {
		return err
	}
	slices.SortStableFunc(found, func(one, other candidate) int { return cmp.Compare(other.closeness(), one.closeness()) })
	var others, single []candidate
	for _, candidate := range found {
		if candidate.Alone {
			single = append(single, candidate)
		} else {
			others = append(others, candidate)
		}
	}
	if taker, clear := choose(sorter.limits, others); clear {
		others[0].Faces++
		err = sorter.join(ctx, alone, taker.ID, taker.closeness())
	} else if members, groupErr := sorter.group(ctx, alone, single); groupErr != nil || len(members) == 0 {
		return errors.Join(groupErr, sorter.compare(ctx, others, single))
	} else {
		others = append([]candidate{{ID: members[0], Faces: len(members)}}, others...)
	}
	if err == nil {
		err = sorter.follow(ctx, others[0].ID, single)
	}
	if err != nil {
		return err
	}
	return sorter.compare(ctx, others, single)
}

// candidates are the closest of all whose exemplars are like the only face of a
// group. Nobody has two faces in a photo, and nobody gets back what somebody has
// taken from them.
func (sorter sorter) candidates(ctx context.Context, alone string) ([]candidate, error) {
	rows, _ := sorter.Query(ctx, `
		WITH face AS MATERIALIZED (
			SELECT member.face_id, member.asset_id, vector.embedding
			FROM carlina.people AS person JOIN carlina.person_faces AS member USING (person_id) JOIN carlina.faces AS face USING (face_id)
			JOIN carlina.face_vectors AS vector ON vector.face_id = member.face_id AND vector.model = $2
			WHERE person.person_id = $1::uuid AND face.pixels >= $5 AND `+aloneSQL+`
		), near AS MATERIALIZED (
			SELECT exemplar.person_id, array_agg(-(exemplar.embedding <#> face.embedding) ORDER BY exemplar.embedding <#> face.embedding) AS likenesses
			FROM face JOIN carlina.exemplars AS exemplar ON exemplar.embedding <#> face.embedding <= -$4::float8
			WHERE exemplar.library_id = $3::uuid AND exemplar.model = $2 AND exemplar.person_id <> $1::uuid
			GROUP BY exemplar.person_id ORDER BY min(exemplar.embedding <#> face.embedding) LIMIT $7
		)
		SELECT near.person_id::text, near.likenesses, present.number, present.decided, `+aloneSQL+`, person.name <> '', person.hidden,
			(SELECT count(*) FROM (SELECT FROM carlina.person_faces WHERE person_id = person.person_id LIMIT $6) AS member)
		FROM near JOIN carlina.people AS person USING (person_id) CROSS JOIN face
		CROSS JOIN LATERAL `+exemplarsSQL("near.person_id", "$2")+` AS present
		WHERE NOT EXISTS (
			SELECT FROM carlina.person_faces AS member
			WHERE member.asset_id = face.asset_id AND member.person_id = near.person_id AND NOT member.unseen)
		  AND NOT EXISTS (SELECT FROM carlina.faces_taken_away AS taken WHERE taken.face_id = face.face_id AND taken.person_id = near.person_id)
		ORDER BY near.person_id`,
		alone, sorter.model, sorter.library, sorter.ask, smallestFace, several, maximumCandidates)
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil {
		return nil, fmt.Errorf("compare a face: %w", err)
	}
	return found, nil
}

// join gives the only face of a group to somebody else, and the group is gone.
func (sorter sorter) join(ctx context.Context, alone, person string, likeness float64) error {
	for _, change := range []struct {
		sql       string
		arguments []any
	}{
		// Somebody may have said before that the person is in this photo, without a face.
		{`UPDATE carlina.person_faces AS face SET person_id = $2::uuid, likeness = $3,
			again = EXISTS (SELECT FROM carlina.person_faces AS beside WHERE beside.asset_id = face.asset_id AND beside.person_id = $2::uuid)
			WHERE person_id = $1::uuid`, []any{alone, person, likeness}},
		{`UPDATE carlina.exemplars SET person_id = $2::uuid WHERE person_id = $1::uuid
			AND (SELECT present.number < $3 AND NOT present.decided FROM ` + exemplarsSQL("$2::uuid", "$4") + ` AS present)
			AND NOT ` + decidedSQL("$2::uuid"), []any{alone, person, maximumExemplars, sorter.model}},
		// The gallery may have joined others with it when it had more faces.
		{`UPDATE carlina.people_joined SET person_id = $2::uuid WHERE person_id = $1::uuid`, []any{alone, person}},
		{`DELETE FROM carlina.people WHERE person_id = $1::uuid`, []any{alone}},
	} {
		if _, err := sorter.Exec(ctx, change.sql, change.arguments...); err != nil {
			return fmt.Errorf("give a face to somebody: %w", err)
		}
	}
	return nil
}

// group makes one group of a face and others that are alone, if all of them are like
// each other. It returns whom it has put together, or nobody. The first one stays, so
// the group keeps that number.
func (sorter sorter) group(ctx context.Context, alone string, others []candidate) ([]string, error) {
	members := []string{alone}
	for _, other := range others {
		if other.atLeast(sorter.start) > 0 && len(members) <= batch {
			members = append(members, other.ID)
		}
	}
	if len(members) == 1 {
		return nil, nil
	}
	rows, _ := sorter.Query(ctx, `
		SELECT one.person_id::text, other.person_id::text, -(one.embedding <#> other.embedding)
		FROM carlina.exemplars AS one JOIN carlina.person_faces AS face ON face.face_id = one.face_id
		JOIN carlina.exemplars AS other ON other.person_id <> one.person_id JOIN carlina.person_faces AS other_face ON other_face.face_id = other.face_id
		WHERE one.person_id = ANY($1::uuid[]) AND other.person_id = ANY($1::uuid[]) AND one.model = $3 AND other.model = $3
		  AND one.embedding <#> other.embedding <= -$2::float8 AND face.asset_id <> other_face.asset_id`, members, sorter.start, sorter.model)
	alike := map[[2]string]float64{}
	var pair [2]string
	var likeness float64
	if _, err := pgx.ForEachRow(rows, []any{&pair[0], &pair[1], &likeness}, func() error { alike[pair] = likeness; return nil }); err != nil {
		return nil, fmt.Errorf("compare faces that are alone: %w", err)
	}
	together := members[:1:1]
	for _, member := range members[1:] {
		if !slices.ContainsFunc(together, func(other string) bool { return alike[[2]string{member, other}] == 0 }) {
			together = append(together, member)
		}
	}
	if len(together) < several && (len(together) < 2 || alike[[2]string{together[0], together[1]}] < sorter.twins) {
		return nil, nil
	}
	together[0], together[1] = together[1], together[0]
	stays := together[0]
	for _, member := range together {
		var sum float64
		for _, other := range together {
			sum += alike[[2]string{member, other}]
		}
		average := sum / float64(len(together)-1)
		if member != stays {
			if err := sorter.join(ctx, member, stays, average); err != nil {
				return nil, err
			}
		} else if _, err := sorter.Exec(ctx, `UPDATE carlina.person_faces SET likeness = $2 WHERE person_id = $1::uuid`, stays, average); err != nil {
			return nil, fmt.Errorf("make a group: %w", err)
		}
	}
	return together, nil
}

// follow has faces that are still alone looked at again if they are like somebody
// who has just got another one. They came when there were not enough others.
func (sorter sorter) follow(ctx context.Context, person string, single []candidate) error {
	var people []string
	for _, other := range single {
		if other.atLeast(sorter.near) > 0 {
			people = append(people, other.ID)
		}
	}
	if len(people) == 0 {
		return nil
	}
	rows, _ := sorter.Query(ctx, `
		SELECT single.person_id::text
		FROM carlina.exemplars AS single JOIN carlina.exemplars AS exemplar ON exemplar.person_id = $2::uuid
		CROSS JOIN `+exemplarsSQL("$2::uuid", "$5")+` AS present
		WHERE single.person_id = ANY($1::uuid[]) AND single.person_id <> $2::uuid AND single.model = $5 AND exemplar.model = $5 AND exemplar.embedding <#> single.embedding <= -$3::float8
		GROUP BY single.person_id, present.number, present.decided
		HAVING count(*) >= CASE WHEN present.decided THEN $4 ELSE greatest($4, (present.number + 1) / 2) END`,
		people, person, sorter.near, several, sorter.model)
	like, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("compare faces that are still alone: %w", err)
	}
	return sorter.await(ctx, like)
}

// likely is two people who may be the same one.
type likely struct {
	One, Other string
	Likeness   float64
	// OneMoves and OtherMoves say that nobody has said anything about them or their faces.
	OneMoves, OtherMoves bool
	OneNamed, OtherNamed bool
	// So many faces stand for them.
	OneExemplars, OtherExemplars int
}

// union makes a group part of somebody else.
type union struct {
	Goes, Stays string
	Likeness    float64
	Named       bool // whoever stays
}

// doubtful says whether the group is nearly as much like somebody else with a name.
func (union union) doubtful(limits limits, pairs []likely) bool {
	return union.Named && slices.ContainsFunc(pairs, func(rival likely) bool {
		return rival.Likeness > union.Likeness-limits.ahead &&
			(rival.One == union.Goes && rival.Other != union.Stays && rival.OtherNamed || rival.Other == union.Goes && rival.One != union.Stays && rival.OneNamed)
	})
}

// moves returns who becomes part of whom, if one of the pairs is certainly one person. The
// most alike are first. A group with a decision of somebody never goes, and a doubtful one
// stays a question.
func moves(limits limits, pairs []likely) (clear union, found bool) {
	for _, pair := range pairs {
		if pair.Likeness < limits.same {
			break
		}
		if !pair.OneMoves && !pair.OtherMoves || min(pair.OneExemplars, pair.OtherExemplars) < several {
			continue
		}
		clear := union{pair.One, pair.Other, pair.Likeness, pair.OtherNamed}
		if !pair.OneMoves || pair.OtherMoves && pair.OneExemplars > pair.OtherExemplars {
			clear = union{pair.Other, pair.One, pair.Likeness, pair.OneNamed}
		}
		if !clear.doubtful(limits, pairs) {
			return clear, true
		}
	}
	return union{}, false
}

// compare looks whether some of the closest people are the same one. If that is certain,
// they become one, and otherwise it is a question for somebody. single are faces that are
// alone and may be theirs.
func (sorter sorter) compare(ctx context.Context, closest, single []candidate) error {
	var people, furtherNamed []string
	for _, candidate := range closest {
		if !candidate.Hidden && (candidate.Named || candidate.Faces >= several) {
			if len(people) < several {
				people = append(people, candidate.ID)
			} else if candidate.Named {
				furtherNamed = append(furtherNamed, candidate.ID)
			}
		}
	}
	for len(people) > 1 {
		pairs, err := sorter.likely(ctx, people)
		if err != nil {
			return err
		}
		clear, found := moves(sorter.limits, pairs)
		if found && clear.Named && len(furtherNamed) > 0 {
			// The face is less like these, but the group may be as much like them.
			rivals, err := sorter.likely(ctx, append([]string{clear.Goes}, furtherNamed...))
			if err != nil {
				return err
			}
			found = !clear.doubtful(sorter.limits, rivals)
		}
		if !found {
			return sorter.question(ctx, pairs)
		}
		if err := sorter.unite(ctx, clear.Goes, clear.Stays); err != nil {
			return err
		}
		if err := sorter.follow(ctx, clear.Stays, single); err != nil {
			return err
		}
		people = slices.DeleteFunc(people, func(person string) bool { return person == clear.Goes })
	}
	return nil
}

// alikeSQL is how alike the people one and other are. The query around it has their exemplars
// in exemplar. Each face of one of them is compared with those of the other that it is most
// like. The better one of the two directions counts, because one may have photos of a few
// weeks and the other of thirty years.
var alikeSQL = fmt.Sprintf(`(
	SELECT max(likeness) AS likeness FROM (
		SELECT avg(best.likeness) AS likeness
		FROM exemplar AS face CROSS JOIN LATERAL (
			SELECT -(face.embedding <#> exemplar.embedding) AS likeness FROM exemplar
			WHERE exemplar.person_id IN (one.person_id, other.person_id) AND exemplar.person_id <> face.person_id
			ORDER BY face.embedding <#> exemplar.embedding LIMIT %d
		) AS best
		WHERE face.person_id IN (one.person_id, other.person_id) GROUP BY face.person_id
	) AS direction)`, several)

// maybeSameSQL says that nothing speaks against one and other being the same person: there
// is no photo with a face of both, and nobody has said that they are different.
const maybeSameSQL = `
	NOT EXISTS (
		SELECT FROM carlina.people_pairs AS pair
		WHERE pair.one = least(one.person_id, other.person_id) AND pair.other = greatest(one.person_id, other.person_id) AND pair.different)
	AND NOT EXISTS (
		SELECT FROM carlina.person_faces AS face JOIN carlina.person_faces AS beside USING (asset_id)
		WHERE face.person_id = one.person_id AND beside.person_id = other.person_id AND NOT face.unseen AND NOT beside.unseen)
	AND NOT EXISTS (
		SELECT FROM carlina.faces_taken_away AS taken JOIN carlina.person_faces AS face USING (face_id)
		WHERE (taken.person_id, face.person_id) IN ((one.person_id, other.person_id), (other.person_id, one.person_id)))`

// likely returns those of the people who may be the same one, the most alike first.
func (sorter sorter) likely(ctx context.Context, people []string) ([]likely, error) {
	moves := func(person string) string {
		return untouchedSQL(person) + ` AND NOT EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.person_id = ` + person + `.person_id AND member.confirmed)`
	}
	// Every exemplar is compared with many others, but read only once.
	rows, _ := sorter.Query(ctx, `
		WITH exemplar AS MATERIALIZED (
			SELECT person_id, embedding FROM carlina.exemplars WHERE person_id = ANY($1::uuid[]) AND model = $3
		)
		SELECT one.person_id::text, other.person_id::text, alike.likeness, `+moves("one")+`, `+moves("other")+`, one.name <> '', other.name <> '',
			(SELECT count(*) FROM exemplar WHERE person_id = one.person_id), (SELECT count(*) FROM exemplar WHERE person_id = other.person_id)
		FROM carlina.people AS one JOIN carlina.people AS other ON one.person_id < other.person_id
		CROSS JOIN LATERAL `+alikeSQL+` AS alike
		WHERE one.person_id = ANY($1::uuid[]) AND other.person_id = ANY($1::uuid[]) AND (one.name = '' OR other.name = '') AND alike.likeness >= $2
		  AND `+maybeSameSQL+`
		ORDER BY alike.likeness DESC, one.person_id, other.person_id`,
		people, sorter.ask, sorter.model)
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[likely])
	if err != nil {
		return nil, fmt.Errorf("compare people: %w", err)
	}
	return pairs, nil
}

// question asks whether two people are the same one, unless that is a question already.
func (sorter sorter) question(ctx context.Context, pairs []likely) error {
	for _, pair := range pairs {
		if _, err := sorter.Exec(ctx, `
			INSERT INTO carlina.people_pairs (one, other, likeness) VALUES ($1::uuid, $2::uuid, $3) ON CONFLICT (one, other) DO NOTHING`,
			pair.One, pair.Other, pair.Likeness); err != nil {
			return fmt.Errorf("ask about two people: %w", err)
		}
	}
	return nil
}

// unite makes a group part of somebody else. Whoever has a page with its number still
// gets there, because the gallery does this while people look at their groups.
func (sorter sorter) unite(ctx context.Context, goes, stays string) error {
	for _, change := range slices.Concat([]string{
		`UPDATE carlina.person_faces AS face SET person_id = $2::uuid,
			again = again OR EXISTS (SELECT FROM carlina.person_faces AS beside WHERE beside.asset_id = face.asset_id AND beside.person_id = $2::uuid)
			WHERE person_id = ANY($1::uuid[])`,
		`UPDATE carlina.people_joined SET person_id = $2::uuid WHERE person_id = ANY($1::uuid[])`,
		`INSERT INTO carlina.people_joined (gone_id, person_id, by_gallery) SELECT unnest($1::uuid[]), $2::uuid, TRUE`,
	}, pairsFollow, []string{
		`UPDATE carlina.people AS person SET waiting_since = COALESCE(person.waiting_since, gone.waiting_since)
		FROM carlina.people AS gone WHERE person.person_id = $2::uuid AND gone.person_id = ANY($1::uuid[])`,
	}) {
		if _, err := sorter.Exec(ctx, change, []string{goes}, stays); err != nil {
			return fmt.Errorf("make two groups one: %w", err)
		}
	}
	if _, err := sorter.Exec(ctx, `DELETE FROM carlina.people WHERE person_id = $1::uuid`, goes); err != nil {
		return fmt.Errorf("make two groups one: %w", err)
	}
	return chooseExemplars(ctx, sorter, sorter.model, []string{stays})
}
