// Package people knows whose the faces in photos are. A person without a name is a
// group of faces that the gallery takes for one person.
//
// A new face starts as a group of its own. One job for each library sorts it in: it
// gives the face to somebody whom it is like, or makes a group of several such
// faces. What somebody has said always counts for more, and only they can put two
// people together.
//
// All changes to the people of a library hold the lock of that library, except that
// new faces are added without it.
package people

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// JobKind is the kind of the jobs in the media queue that sort faces. There is at
// most one for each library.
const JobKind = "media.people"

// jobPriority comes after what somebody is looking at, and before everything that is
// done in advance.
const jobPriority = 800

// lock keeps everybody else from changing the people of a library until the end of
// the transaction. It comes after the locks on photos and settings.
func lock(ctx context.Context, transaction pgx.Tx, libraryID string) error {
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('people:' || $1, 0))`, libraryID); err != nil {
		return fmt.Errorf("lock the people of a library: %w", err)
	}
	return nil
}

// wake makes sure that a job sees who is waiting in a library. If there is one, this
// holds it until the end of the transaction, so that it cannot end just before.
func wake(ctx context.Context, transaction pgx.Tx, libraryID string) error {
	return wakeIf(ctx, transaction, libraryID, "TRUE")
}

// wakeIf leaves a job alone for which the condition is not true once it is locked.
func wakeIf(ctx context.Context, transaction pgx.Tx, libraryID, condition string) error {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs AS job (queue, kind, idempotency_key, priority, payload)
		VALUES ('media', $2, 'people:' || $1, $3, jsonb_build_object('library_id', $1::text))
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO UPDATE
		SET state = CASE WHEN job.finished_at IS NULL THEN job.state ELSE 'queued' END,
			available_at = CASE WHEN job.finished_at IS NULL THEN job.available_at ELSE statement_timestamp() END,
			failure_count = CASE WHEN job.finished_at IS NULL THEN job.failure_count ELSE 0 END,
			last_error_code = CASE WHEN job.finished_at IS NULL THEN job.last_error_code END,
			last_error_message = CASE WHEN job.finished_at IS NULL THEN job.last_error_message END,
			cancel_requested_at = CASE WHEN job.finished_at IS NULL THEN job.cancel_requested_at END,
			finished_at = NULL, updated_at = statement_timestamp()
		WHERE `+condition, libraryID, JobKind, jobPriority); err != nil {
		return fmt.Errorf("ask for the sorting of faces: %w", err)
	}
	return nil
}

// Arrived takes in faces of a photo of which the model in use has just got the
// vectors. Finds that may be no faces are left out.
func Arrived(ctx context.Context, transaction pgx.Tx, model, libraryID string, faceIDs []string) error {
	compared, err := compare(ctx, transaction, model, libraryID, faceIDs)
	if err != nil {
		return fmt.Errorf("compare with a face that is known: %w", err)
	}
	added, err := transaction.Exec(ctx, `
		WITH added AS MATERIALIZED (
			SELECT face.face_id, search.asset_id, gen_random_uuid() AS person_id
			FROM carlina.faces AS face JOIN carlina.face_searches AS search USING (revision_id)
			WHERE face.face_id = ANY($1::uuid[]) AND NOT face.by_hand AND face.score >= $3
			  AND NOT EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.face_id = face.face_id)
		), person AS (
			INSERT INTO carlina.people (person_id, library_id, waiting_since) SELECT person_id, $2::uuid, clock_timestamp() FROM added
		)
		INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id)
		SELECT added.face_id, added.person_id, added.asset_id, photo.origin_id
		FROM added LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = added.asset_id AND photo.trashed_at IS NULL`,
		faceIDs, libraryID, media.CertainFace)
	if err != nil {
		return fmt.Errorf("take in new faces: %w", err)
	}
	if added.RowsAffected() == 0 && !compared {
		return nil
	}
	return wake(ctx, transaction, libraryID)
}

// compare lets those of the faces stand for a person that belong to somebody already. They
// come from a new version of a photo, see Memory, or were known to an older model. Those
// that are alone are looked at again. It says whether there is something to do.
func compare(ctx context.Context, transaction pgx.Tx, model, libraryID string, faceIDs []string) (compared bool, err error) {
	var known bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM carlina.person_faces WHERE face_id = ANY($1::uuid[]))`, faceIDs).Scan(&known); err != nil || !known {
		return false, err
	}
	// Somebody may be giving them to another person now.
	if err := lock(ctx, transaction, libraryID); err != nil {
		return false, err
	}
	exemplars, err := transaction.Exec(ctx, `
		INSERT INTO carlina.exemplars (face_id, person_id, library_id, confirmed, model, embedding)
		SELECT face_id, person_id, $3::uuid, confirmed, $2, embedding
		FROM (
			SELECT member.face_id, member.person_id, member.confirmed, vector.embedding,
				present.number + row_number() OVER (PARTITION BY member.person_id ORDER BY member.confirmed DESC, member.face_id) AS number
			FROM carlina.person_faces AS member
			JOIN carlina.faces AS face USING (face_id)
			JOIN carlina.face_vectors AS vector ON vector.face_id = member.face_id AND vector.model = $2
			CROSS JOIN LATERAL `+exemplarsSQL("member.person_id", "$2")+` AS present
			WHERE member.face_id = ANY($1::uuid[]) AND `+standsSQL("face")+` AND (member.confirmed OR NOT present.decided AND NOT `+decidedSQL("member.person_id")+`)
		) AS member WHERE number <= $4
		ON CONFLICT (face_id) DO UPDATE SET model = excluded.model, embedding = excluded.embedding`,
		faceIDs, model, libraryID, maximumExemplars)
	if err != nil {
		return false, err
	}
	alone, err := transaction.Exec(ctx, `
		UPDATE carlina.people AS person SET waiting_since = clock_timestamp()
		WHERE waiting_since IS NULL AND person_id IN (SELECT person_id FROM carlina.person_faces WHERE face_id = ANY($1::uuid[])) AND `+aloneSQL, faceIDs)
	return exemplars.RowsAffected()+alone.RowsAffected() > 0, err
}

// Resume calls the job again for whoever has been waiting since it has failed for good.
// It leaves ten minutes for whatever was wrong to pass.
func Resume(ctx context.Context, transaction pgx.Tx) error {
	const rested = `finished_at <= statement_timestamp() - interval '10 minutes'`
	rows, _ := transaction.Query(ctx, `
		SELECT library_id::text FROM carlina.libraries AS library
		WHERE EXISTS (SELECT FROM carlina.people AS person WHERE person.library_id = library.library_id AND waiting_since IS NOT NULL)
		  AND NOT EXISTS (
			SELECT FROM carlina.jobs WHERE idempotency_key = 'people:' || library_id AND (`+rested+`) IS NOT TRUE)
		ORDER BY library_id`)
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("look for faces that are waiting: %w", err)
	}
	for _, library := range libraries {
		// Somebody else may have called it meanwhile, and it has failed once more.
		if err := wakeIf(ctx, transaction, library, "job."+rested); err != nil {
			return err
		}
	}
	return nil
}

// Waiting says whether a job has something to do in a library.
func Waiting(ctx context.Context, transaction pgx.Tx, libraryID string) (waiting bool, err error) {
	err = transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.people WHERE library_id = $1::uuid AND waiting_since IS NOT NULL)`, libraryID).Scan(&waiting)
	return waiting, err
}

// lockAll is lock for all libraries.
func lockAll(ctx context.Context, transaction pgx.Tx) error {
	rows, _ := transaction.Query(ctx, `SELECT library_id::text FROM carlina.libraries ORDER BY library_id`)
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("lock all people: %w", err)
	}
	for _, library := range libraries {
		if err := lock(ctx, transaction, library); err != nil {
			return err
		}
	}
	return nil
}

// Known says whether somebody has given a person a name or confirmed a face.
func Known(ctx context.Context, transaction pgx.Tx) (known bool, err error) {
	err = transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.people WHERE name <> '') OR EXISTS (SELECT FROM carlina.person_faces WHERE confirmed)`).Scan(&known)
	return known, err
}

// UseModel compares faces by the vectors of another model from now on. Nobody loses a face.
// Those that are still alone are looked at again.
func UseModel(ctx context.Context, transaction pgx.Tx, model string) error {
	if err := lockAll(ctx, transaction); err != nil {
		return err
	}
	rows, _ := transaction.Query(ctx, `SELECT person_id::text FROM carlina.people`)
	people, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("compare people by another model: %w", err)
	}
	if err := chooseExemplars(ctx, transaction, model, people); err != nil {
		return err
	}
	rows, _ = transaction.Query(ctx, `
		WITH alone AS (
			UPDATE carlina.people AS person SET waiting_since = COALESCE(waiting_since, statement_timestamp()) WHERE `+aloneSQL+` RETURNING library_id
		)
		SELECT DISTINCT library_id::text FROM alone ORDER BY library_id`)
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("look again at the faces that are alone: %w", err)
	}
	for _, library := range libraries {
		if err := wake(ctx, transaction, library); err != nil {
			return err
		}
	}
	return nil
}

// DeleteAll forgets all people. Their faces go in the same transaction.
func DeleteAll(ctx context.Context, transaction pgx.Tx) error {
	if err := lockAll(ctx, transaction); err != nil {
		return err
	}
	for _, table := range []string{"people_steps", "person_faces", "people"} {
		if _, err := transaction.Exec(ctx, `DELETE FROM carlina.`+table); err != nil {
			return fmt.Errorf("delete all people: %w", err)
		}
	}
	return nil
}

// Memory has whose the faces of some photos were before they were removed. A new
// version of a photo, or a better detector, finds other faces in the same places.
type Memory struct {
	libraryID string
	faces     []remembered
}

type remembered struct {
	FaceID        string
	AssetID       string
	RevisionID    string
	Box           media.Box
	Width, Height int // of the photo
	PersonID      string
	Confirmed     bool
	Likeness      float32
	Cover         bool
	TakenFrom     []string
	ByHand        bool
	SkipPoints    bool
	Nowhere       bool   // Somebody without a face, so the box is empty.
	Step          string // the last one that has changed this
}

// Remember is called before the faces of photos in one library are removed.
func Remember(ctx context.Context, transaction pgx.Tx, assetIDs []string) (Memory, error) {
	var memory Memory
	failed := func(err error) (Memory, error) {
		return Memory{}, fmt.Errorf("remember whose faces these are: %w", err)
	}
	rows, _ := transaction.Query(ctx, `
		SELECT DISTINCT person.library_id::text FROM carlina.person_faces AS member JOIN carlina.people AS person USING (person_id)
		WHERE member.asset_id = ANY($1::uuid[])`, assetIDs)
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(libraries) == 0 {
		if err != nil {
			return failed(err)
		}
		return memory, nil
	}
	memory.libraryID = libraries[0]
	if err := lock(ctx, transaction, memory.libraryID); err != nil {
		return memory, err
	}
	rows, _ = transaction.Query(ctx, `
		SELECT face.face_id::text, member.asset_id::text, face.revision_id::text,
			COALESCE(face.x, 0), COALESCE(face.y, 0), COALESCE(face.width, 0), COALESCE(face.height, 0), revision.width, revision.height,
			member.person_id::text, member.confirmed, member.likeness,
			person.cover_id IS NOT DISTINCT FROM member.face_id,
			ARRAY(SELECT person_id::text FROM carlina.faces_taken_away AS taken WHERE taken.face_id = member.face_id),
			face.by_hand, face.skip_points, face.x IS NULL, COALESCE(member.step_id::text, '')
		FROM carlina.person_faces AS member
		JOIN carlina.people AS person USING (person_id)
		JOIN carlina.faces AS face USING (face_id)
		JOIN carlina.asset_revisions AS revision USING (revision_id)
		WHERE member.asset_id = ANY($1::uuid[])
		ORDER BY member.confirmed DESC, member.face_id`, assetIDs)
	memory.faces, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (face remembered, err error) {
		err = row.Scan(&face.FaceID, &face.AssetID, &face.RevisionID,
			&face.Box.X, &face.Box.Y, &face.Box.Width, &face.Box.Height, &face.Width, &face.Height,
			&face.PersonID, &face.Confirmed, &face.Likeness, &face.Cover, &face.TakenFrom, &face.ByHand, &face.SkipPoints, &face.Nowhere, &face.Step)
		return face, err
	})
	if err != nil {
		return failed(err)
	}
	return memory, nil
}

// GiveBack gives the faces that were found instead to the same people, and forgets
// those who have no face any more. Without a new version of the photo, revisionID is
// empty. If the photo has got another size, somebody may have cut it, and the places
// say nothing.
func (memory Memory) GiveBack(ctx context.Context, transaction pgx.Tx, revisionID string) error {
	if len(memory.faces) == 0 {
		return nil
	}
	if revisionID != "" {
		if err := memory.giveBack(ctx, transaction, revisionID); err != nil {
			return fmt.Errorf("give new faces to the same people: %w", err)
		}
	}
	people := make([]string, len(memory.faces))
	for index, face := range memory.faces {
		people[index] = face.PersonID
	}
	return forgetEmpty(ctx, transaction, people)
}

type foundFace struct {
	id    string
	box   media.Box
	score float64
}

func (memory Memory) giveBack(ctx context.Context, transaction pgx.Tx, revisionID string) error {
	var assetID string
	var newWidth, newHeight int
	err := transaction.QueryRow(ctx, `
		SELECT asset_id::text, width, height FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, revisionID).Scan(&assetID, &newWidth, &newHeight)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	rows, _ := transaction.Query(ctx, `
		SELECT face.face_id::text, face.x, face.y, face.width, face.height, face.score
		FROM carlina.faces AS face
		WHERE face.revision_id = $1::uuid AND NOT face.by_hand ORDER BY face.face_id`, revisionID)
	faces, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (face foundFace, err error) {
		err = row.Scan(&face.id, &face.box.X, &face.box.Y, &face.box.Width, &face.box.Height, &face.score)
		return face, err
	})
	if err != nil {
		return err
	}
	for _, old := range memory.faces {
		if old.Nowhere {
			if _, err := transaction.Exec(ctx, `UPDATE carlina.faces SET revision_id = $2::uuid WHERE face_id = $1::uuid`, old.FaceID, revisionID); err != nil {
				return err
			}
			continue
		}
		sameSize := newWidth == old.Width && newHeight == old.Height
		best := -1
		var bestOverlap float64
		if sameSize {
			for index, face := range faces {
				matches := media.Overlap(old.Box, face.box) >= 0.5 && (old.Confirmed || face.score >= media.CertainFace)
				if old.ByHand {
					matches = media.MarkMatches(old.Box, face.box)
				}
				if !matches {
					continue
				}
				covered := media.Overlap(old.Box, face.box)
				certain := face.score >= media.CertainFace
				bestCertain := best >= 0 && faces[best].score >= media.CertainFace
				if best < 0 || covered > bestOverlap || covered == bestOverlap && certain && !bestCertain {
					best, bestOverlap = index, covered
				}
			}
		}
		if best < 0 {
			if old.ByHand && old.RevisionID != revisionID {
				if err := resetMark(ctx, transaction, old.FaceID, assetID, revisionID, !sameSize); err != nil {
					return err
				}
			}
			continue
		}
		id := faces[best].id
		faces = slices.Delete(faces, best, best+1)
		if old.ByHand {
			if err := previews.Faces.Remove(ctx, transaction, `face_id = $1::uuid`, old.FaceID); err != nil {
				return err
			}
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, likeness, again, step_id)
			SELECT $1::uuid, $2::uuid, search.asset_id, photo.origin_id, $4, $5,
				EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.asset_id = search.asset_id AND member.person_id = $2::uuid), NULLIF($6, '')::uuid
			FROM carlina.face_searches AS search
			LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = search.asset_id AND photo.trashed_at IS NULL
			WHERE search.revision_id = $3::uuid`, id, old.PersonID, revisionID, old.Confirmed, old.Likeness, old.Step); err != nil {
			return err
		}
		if old.Step != "" {
			// What somebody has said about the old face can still be taken back. A name stays as
			// it is, whatever is in it.
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.people_steps SET before = regexp_replace(before::text, '(?<!\\|"name": )"' || $2 || '"', '"' || $3 || '"', 'g')::jsonb
				WHERE library_id = $1::uuid AND before::text LIKE '%' || $2 || '%'`, memory.libraryID, old.FaceID, id); err != nil {
				return err
			}
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.faces_taken_away (face_id, person_id) SELECT $1::uuid, unnest($2::uuid[])`, id, old.TakenFrom); err != nil {
			return err
		}
		if old.Cover {
			if _, err := transaction.Exec(ctx, `UPDATE carlina.people SET cover_id = $2::uuid WHERE person_id = $1::uuid`, old.PersonID, id); err != nil {
				return err
			}
		}
	}
	_, err = transaction.Exec(ctx, `
		UPDATE carlina.person_faces AS face SET again = counted.again
		FROM (
			SELECT face_id, row_number() OVER (PARTITION BY asset_id, person_id ORDER BY face_id) > 1 AS again
			FROM carlina.person_faces WHERE asset_id = $1::uuid
		) AS counted
		WHERE counted.face_id = face.face_id AND counted.again <> face.again`, assetID)
	return err
}

// forgetEmpty deletes those of the people who have no face left.
func forgetEmpty(ctx context.Context, transaction pgx.Tx, people []string) error {
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.people AS person WHERE person_id = ANY($1::uuid[])
		  AND NOT EXISTS (SELECT FROM carlina.person_faces AS member WHERE member.person_id = person.person_id)`, people); err != nil {
		return fmt.Errorf("forget people without a face: %w", err)
	}
	return nil
}
