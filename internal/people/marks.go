package people

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const maximumMarks = 100

// maximumAdded is in how many photos somebody can put a person at once.
const maximumAdded = 1000

// Who says who somebody is: a name, which can be new, or the ID of a person.
type Who struct {
	Name   *string `json:"name"`
	Person *string `json:"person"`
}

func (who Who) checked() (Who, error) {
	if (who.Name == nil) == (who.Person == nil) {
		return who, photolist.InputError(`say either "name" or "person"`)
	}
	if who.Name == nil {
		if !isID(*who.Person) {
			return who, photolist.ErrNotFound
		}
		return who, nil
	}
	name, err := tidy(*who.Name)
	if err == nil && name == "" {
		err = photolist.InputError("the name cannot be empty")
	}
	return Who{Name: &name}, err
}

// MarkInput is a box that somebody has drawn around a face, and who it is.
type MarkInput struct {
	Area photolist.Area `json:"area"`
	Who
}

type faceSettings struct {
	Enabled bool `json:"enabled"`
}

func lockFaceSettings(ctx context.Context, transaction pgx.Tx) (bool, error) {
	var chosen faceSettings
	if err := settings.ReadForShare(ctx, transaction, "faces", &chosen); err != nil {
		return false, fmt.Errorf("read the settings for faces: %w", err)
	}
	return chosen.Enabled, nil
}

// markedPhoto is the present version of a photo in which somebody marks a face.
type markedPhoto struct {
	library, revision string
	width, height     int
}

// lockPhoto locks a photo in the order of the other work on photos: source, library,
// photo, revision and blob. That comes before the lock on the people of its library.
func lockPhoto(ctx context.Context, transaction pgx.Tx, assetID string) (photo markedPhoto, err error) {
	if err := transaction.QueryRow(ctx, `
		SELECT asset.library_id::text, revision.revision_id::text, revision.width, revision.height
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active' AND revision.state = 'ready'`, assetID).Scan(
		&photo.library, &photo.revision, &photo.width, &photo.height); err != nil {
		return photo, missing(err)
	}
	err = previews.LockPhoto(ctx, transaction, previews.Work{AssetID: assetID, LibraryID: photo.library, RevisionID: photo.revision})
	if errors.Is(err, previews.ErrGone) {
		return photo, photolist.ErrNotFound
	}
	return photo, err
}

// lockPhotoForMark locks a photo and makes sure that the gallery looks for faces.
func lockPhotoForMark(ctx context.Context, transaction pgx.Tx, assetID string) (markedPhoto, error) {
	photo, err := lockPhoto(ctx, transaction, assetID)
	if err != nil {
		return photo, err
	}
	enabled, err := lockFaceSettings(ctx, transaction)
	if err == nil && !enabled {
		err = ErrFacesOff
	}
	return photo, err
}

// lockMarkPhotos locks the photos of marks that an undo brings back or takes away.
func lockMarkPhotos(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	for _, assetID := range slices.Sorted(slices.Values(assetIDs)) {
		if _, err := lockPhoto(ctx, transaction, assetID); errors.Is(err, photolist.ErrNotFound) {
			return ErrChangedSince
		} else if err != nil {
			return err
		}
	}
	_, err := lockFaceSettings(ctx, transaction)
	return err
}

// validateArea checks a frame in shares of the upright photo and cuts it off
// to the photo. A frame at a corner may be a half or a quarter of what somebody
// drew, so the size is checked before the cut at the edges.
func validateArea(area photolist.Area, width, height int) (photolist.Area, error) {
	values := []float32{area.X, area.Y, area.Width, area.Height}
	for _, value := range values {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return photolist.Area{}, photolist.InputError("the area has a number that is not finite")
		}
	}
	if area.Width <= 0 || area.Height <= 0 {
		return photolist.Area{}, photolist.InputError("the area has no width or height")
	}
	const slack = 0.001
	if area.X < -slack || area.Y < -slack || area.X+area.Width > 1+slack || area.Y+area.Height > 1+slack {
		return photolist.Area{}, photolist.InputError("the area is outside the photo")
	}
	x, y := max(float64(area.X), 0), max(float64(area.Y), 0)
	right := min(float64(area.X)+float64(area.Width), 1)
	bottom := min(float64(area.Y)+float64(area.Height), 1)
	w, h := right-x, bottom-y
	if w <= 0 || h <= 0 {
		return photolist.Area{}, photolist.InputError("the area is outside the photo")
	}
	shortPhoto := float64(min(width, height))
	wpx, hpx := w*float64(width), h*float64(height)
	shorter, longer := min(wpx, hpx), max(wpx, hpx)
	if shorter < 0.005*shortPhoto {
		return photolist.Area{}, photolist.InputError("the area is too small")
	}
	if longer > shortPhoto*1.001 {
		return photolist.Area{}, photolist.InputError("the area is too large")
	}
	return photolist.Area{X: float32(x), Y: float32(y), Width: float32(w), Height: float32(h)}, nil
}

// Mark puts a face that somebody drew in a photo, or takes a find of the
// gallery that is in the same place. It returns the face as the details of the
// photo show it, and the ID of the step that takes it back.
func (repository *Repository) Mark(
	ctx context.Context, actor changelog.Actor, photoID string, input MarkInput,
) (face photolist.PhotoFace, undo string, err error) {
	if input.Who, err = input.checked(); err != nil {
		return face, "", err
	}
	if !isID(photoID) {
		return face, "", photolist.ErrNotFound
	}

	var photo markedPhoto
	undo, err = repository.stepIn(ctx, actor, func(transaction pgx.Tx) (library string, err error) {
		photo, err = lockPhotoForMark(ctx, transaction, photoID)
		return photo.library, err
	}, func(ctx context.Context, step *step) error {
		if err := step.mayMarkIn(ctx, photoID); err != nil {
			return err
		}
		area, err := validateArea(input.Area, photo.width, photo.height)
		if err != nil {
			return err
		}
		who, isNew, err := step.marked(ctx, input.Who)
		if err != nil {
			return err
		}
		there, err := step.faceAt(ctx, photo.revision, boxOf(area))
		if err != nil {
			return err
		}
		if there.name != "" {
			return ErrSomebodyThere
		}

		var people, faces []string // that are there already
		if there.id != "" {
			faces = append(faces, there.id)
		}
		if there.person != "" {
			people = append(people, there.person)
		}
		if !isNew {
			people = append(people, who)
		}
		if err := step.touch(ctx, people, faces); err != nil {
			return err
		}
		if isNew {
			if err := step.addPerson(ctx, who, *input.Name); err != nil {
				return err
			}
		}
		switch {
		case there.id == "":
			if there.id, err = step.addMark(ctx, photoID, photo.revision, area); err != nil {
				return err
			}
		case there.person == "":
			step.before.AddedMembers, step.before.AddedIn = append(step.before.AddedMembers, there.id), append(step.before.AddedIn, photoID)
		}
		if err := step.giveTo(ctx, photoID, there, who); err != nil {
			return err
		}
		step.about, step.waiting = who, append(append(step.waiting, people...), who)
		face, err = loadPhotoFace(ctx, step, there.id, photoID)
		return err
	})
	return face, undo, err
}

// Give says whose some faces are, whoever had them before. They are certain then.
func (repository *Repository) Give(ctx context.Context, actor changelog.Actor, faceIDs []string, who Who) (undo string, err error) {
	if who, err = who.checked(); err != nil {
		return "", err
	}
	if len(faceIDs) == 0 || len(faceIDs) > maximumFaces {
		return "", photolist.InputError(fmt.Sprintf("name between 1 and %d faces", maximumFaces))
	}
	return repository.step(ctx, actor, `
		SELECT person.library_id::text FROM carlina.person_faces AS face JOIN carlina.people AS person USING (person_id)
		WHERE face.face_id = $1::uuid`, faceIDs[0], func(ctx context.Context, step *step) error {
		seen, err := step.seen(ctx, Faces{Are: faceIDs})
		if err != nil {
			return err
		}
		rows, _ := step.Query(ctx, `
			SELECT face.face_id::text, face.asset_id::text, face.person_id::text, person.name, face.unseen
			FROM carlina.person_faces AS face JOIN carlina.people AS person USING (person_id) WHERE face.face_id = ANY($1::uuid[]) ORDER BY face.face_id`, seen.Are)
		given, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (face presentFace, err error) {
			err = row.Scan(&face.id, &face.photo, &face.person, &face.name, &face.unseen)
			return face, err
		})
		if err != nil {
			return err
		}
		// Those who may only look do not see groups.
		given = slices.DeleteFunc(given, func(face presentFace) bool { return !step.mayChange && face.name == "" })
		if len(given) == 0 {
			return photolist.ErrNotFound
		}
		if !step.mayChange {
			return ErrNotAllowed
		}
		to, isNew, err := step.marked(ctx, who)
		if err != nil {
			return err
		}
		people := each(given, func(face presentFace) string { return face.person })
		if !isNew {
			people = append(people, to)
		}
		if err := step.touch(ctx, people, each(given, func(face presentFace) string { return face.id })); err != nil {
			return err
		}
		if isNew {
			if err := step.addPerson(ctx, to, *who.Name); err != nil {
				return err
			}
		}
		for _, face := range given {
			if err := step.giveTo(ctx, face.photo, face, to); err != nil {
				return err
			}
		}
		step.about, step.waiting = to, append(append(step.waiting, people...), to)
		return nil
	})
}

// AddTo says that somebody is in photos, without a place. Photos in which the person is
// already stay as they are, and so do those that are gone.
func (repository *Repository) AddTo(ctx context.Context, actor changelog.Actor, photoIDs []string, who Who) (undo string, err error) {
	if who, err = who.checked(); err != nil {
		return "", err
	}
	photoIDs = slices.Clone(valid(photoIDs))
	slices.Sort(photoIDs)
	photoIDs = slices.Compact(photoIDs)
	if len(photoIDs) == 0 || len(photoIDs) > maximumAdded {
		return "", photolist.InputError(fmt.Sprintf("name between 1 and %d photos", maximumAdded))
	}
	var locked []string
	return repository.stepIn(ctx, actor, func(transaction pgx.Tx) (library string, err error) {
		locked = nil // The step can begin again.
		rows, _ := transaction.Query(ctx, `
			SELECT asset.library_id::text, array_agg(asset.asset_id::text ORDER BY asset.asset_id)
			FROM carlina.assets AS asset JOIN carlina.library_memberships AS membership USING (library_id)
			WHERE asset.asset_id = ANY($1::uuid[]) AND membership.user_id = $2::uuid GROUP BY asset.library_id`, photoIDs, actor.UserID)
		var inIt []string
		found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (id string, err error) {
			err = row.Scan(&id, &inIt)
			return id, err
		})
		switch {
		case err != nil:
			return "", err
		case len(found) == 0:
			return "", photolist.ErrNotFound
		case len(found) > 1:
			return "", photolist.InputError("these photos are in several libraries")
		}
		library = found[0]
		for _, photoID := range inIt {
			_, err := lockPhoto(ctx, transaction, photoID)
			if err == nil {
				locked = append(locked, photoID)
			} else if !errors.Is(err, photolist.ErrNotFound) {
				return "", err
			}
		}
		enabled, err := lockFaceSettings(ctx, transaction)
		if err == nil && !enabled {
			err = ErrFacesOff
		}
		return library, err
	}, func(ctx context.Context, step *step) error {
		rows, _ := step.Query(ctx, `
			SELECT photo.asset_id::text FROM carlina.listed_photos AS photo JOIN carlina.assets AS asset USING (asset_id)
			WHERE photo.asset_id = ANY($1::uuid[]) AND photo.trashed_at IS NULL AND photo.origin_id = ANY($2::uuid[]) AND asset.library_id = $3::uuid
			ORDER BY photo.asset_id`, locked, step.origins, step.library)
		visible, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(visible) == 0 {
			return photolist.ErrNotFound
		}
		if !step.mayChange {
			return ErrNotAllowed
		}
		to, isNew, err := step.marked(ctx, who)
		if err != nil {
			return err
		}
		if isNew {
			if err := step.addPerson(ctx, to, *who.Name); err != nil {
				return err
			}
		} else if err := step.touch(ctx, []string{to}, nil); err != nil {
			return err
		}
		rows, _ = step.Query(ctx, `
			INSERT INTO carlina.faces (face_id, revision_id, by_hand)
			SELECT gen_random_uuid(), asset.current_revision_id, TRUE FROM carlina.assets AS asset
			WHERE asset.asset_id = ANY($1::uuid[]) AND NOT EXISTS (
				SELECT FROM carlina.person_faces AS member WHERE member.asset_id = asset.asset_id AND member.person_id = $2::uuid)
			RETURNING face_id::text, revision_id::text, (SELECT asset_id::text FROM carlina.asset_revisions AS revision WHERE revision.revision_id = faces.revision_id)`,
			visible, to)
		added, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (markedFace, error) {
			mark := markedFace{Nowhere: true}
			err := row.Scan(&mark.ID, &mark.Revision, &mark.Asset)
			return mark, err
		})
		if err != nil {
			return fmt.Errorf("add somebody to photos: %w", err)
		}
		step.before.AddedMarks = added
		step.about, step.waiting = to, append(step.waiting, to)
		_, err = step.Exec(ctx, `
			INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, unseen, step_id)
			SELECT added.id, $2::uuid, photo.asset_id, photo.origin_id, TRUE, TRUE, $3::uuid
			FROM jsonb_to_recordset($1::jsonb) AS added (id uuid, asset uuid) JOIN carlina.listed_photos AS photo ON photo.asset_id = added.asset`, added, to, step.id)
		return err
	})
}

// addPerson adds somebody whom the step takes away again if it is taken back.
func (step *step) addPerson(ctx context.Context, id, name string) error {
	_, err := step.Exec(ctx, `
		INSERT INTO carlina.people (person_id, library_id, name) VALUES ($1::uuid, $2::uuid, $3)`, id, step.library, name)
	step.before.AddedPeople = append(step.before.AddedPeople, id)
	return err
}

// mayMarkIn makes sure that the person sees a photo and may change people.
func (step *step) mayMarkIn(ctx context.Context, photoID string) error {
	var visible bool
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.listed_photos WHERE asset_id = $1::uuid AND trashed_at IS NULL AND origin_id = ANY($2::uuid[]))`,
		photoID, step.origins).Scan(&visible); err != nil {
		return err
	}
	if !visible {
		return photolist.ErrNotFound
	}
	if !step.mayChange {
		return ErrNotAllowed
	}
	return nil
}

// marked returns who has been marked. With a name that nobody has, it is the ID of
// somebody new.
func (step *step) marked(ctx context.Context, who Who) (id string, isNew bool, err error) {
	if who.Person != nil {
		person, err := step.person(ctx, *who.Person)
		return person.ID, false, err
	}
	err = step.QueryRow(ctx, `
		SELECT person_id::text FROM carlina.people AS person
		WHERE library_id = $1::uuid AND name <> '' AND lower(name) = lower($2)
		  AND EXISTS (SELECT FROM carlina.person_faces AS face WHERE face.person_id = person.person_id AND face.origin_id = ANY($3::uuid[]))
		ORDER BY hidden, person_id LIMIT 1`, step.library, *who.Name, step.origins).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, true, step.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	}
	return id, false, err
}

// presentFace is a face that is in a photo already, and whose it is.
type presentFace struct {
	id, photo, person, name string
	overlap                 float64
	certain                 bool
	score                   float64
	unseen                  bool
}

// faceAt returns the face that is in the place of a frame, or an empty one. If there
// are more, it is the one that fits best.
func (step *step) faceAt(ctx context.Context, revisionID string, frame media.Box) (best presentFace, err error) {
	rows, _ := step.Query(ctx, `
		SELECT face.face_id::text, face.x, face.y, face.width, face.height, face.by_hand OR face.score >= $2, COALESCE(face.score, 0),
			COALESCE(member.person_id::text, ''), COALESCE(person.name, '')
		FROM carlina.faces AS face
		LEFT JOIN carlina.person_faces AS member USING (face_id)
		LEFT JOIN carlina.people AS person USING (person_id)
		WHERE face.revision_id = $1::uuid AND face.x IS NOT NULL ORDER BY face.face_id`, revisionID, media.CertainFace)
	var face presentFace
	var box media.Box
	_, err = pgx.ForEachRow(rows, []any{&face.id, &box.X, &box.Y, &box.Width, &box.Height, &face.certain, &face.score, &face.person, &face.name}, func() error {
		if !media.MarkMatches(frame, box) {
			return nil
		}
		face.overlap = media.Overlap(frame, box)
		if best.id == "" || face.fitsBetterThan(best) {
			best = face
		}
		return nil
	})
	return best, err
}

func (face presentFace) fitsBetterThan(other presentFace) bool {
	switch {
	case face.overlap != other.overlap:
		return face.overlap > other.overlap
	case face.certain != other.certain:
		return face.certain
	}
	return face.score > other.score
}

// addMark adds a face without what a detector finds, and asks for its cut-out.
func (step *step) addMark(ctx context.Context, photoID, revisionID string, area photolist.Area) (faceID string, err error) {
	var count int
	if err := step.QueryRow(ctx, `
		SELECT count(*) FROM carlina.person_faces AS member JOIN carlina.faces AS face USING (face_id)
		WHERE member.asset_id = $1::uuid AND face.by_hand`, photoID).Scan(&count); err != nil {
		return "", err
	}
	if count >= maximumMarks {
		return "", photolist.InputError(fmt.Sprintf("a photo has at most %d marks", maximumMarks))
	}
	if err := step.QueryRow(ctx, `
		INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, by_hand)
		VALUES (gen_random_uuid(), $1::uuid, $2, $3, $4, $5, TRUE)
		RETURNING face_id::text`, revisionID, area.X, area.Y, area.Width, area.Height).Scan(&faceID); err != nil {
		return "", err
	}
	step.before.AddedMarks = append(step.before.AddedMarks, markedFace{
		ID: faceID, Asset: photoID, Revision: revisionID, X: area.X, Y: area.Y, Width: area.Width, Height: area.Height,
	})
	return faceID, QueueMark(ctx, step, photoID, faceID, revisionID)
}

// giveTo says for good whose a face is. A group that had it before does not get it back.
// Without a face to see, nobody would get it by themselves, and one mark for each person in
// a photo is enough.
func (step *step) giveTo(ctx context.Context, photoID string, face presentFace, who string) error {
	if face.unseen && face.person != who {
		var there bool
		if err := step.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.person_faces WHERE asset_id = $1::uuid AND person_id = $2::uuid)`, photoID, who).Scan(&there); err != nil {
			return err
		}
		if there {
			return step.removeUnseen(ctx, face.person, []string{face.id})
		}
	}
	if face.person == "" {
		if _, err := step.Exec(ctx, `
			INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, likeness, step_id)
			SELECT $1::uuid, $2::uuid, asset_id, origin_id, TRUE, 0, $4::uuid FROM carlina.listed_photos WHERE asset_id = $3::uuid`,
			face.id, who, photoID, step.id); err != nil {
			return err
		}
	} else {
		if _, err := step.Exec(ctx, `
			UPDATE carlina.person_faces SET person_id = $2::uuid, confirmed = TRUE, likeness = 0 WHERE face_id = $1::uuid`, face.id, who); err != nil {
			return err
		}
		if face.person != who && !face.unseen {
			if _, err := step.Exec(ctx, `
				INSERT INTO carlina.faces_taken_away (face_id, person_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING`, face.id, face.person); err != nil {
				return err
			}
		}
	}
	_, err := step.Exec(ctx, `DELETE FROM carlina.faces_taken_away WHERE face_id = $1::uuid AND person_id = $2::uuid`, face.id, who)
	return err
}

// DeleteMark takes away a face that somebody marked by hand. It returns the ID
// of the step that brings it back.
func (repository *Repository) DeleteMark(ctx context.Context, actor changelog.Actor, faceID string) (undo string, err error) {
	if !isID(faceID) {
		return "", photolist.ErrNotFound
	}
	var photoID string
	if err := repository.pool.QueryRow(ctx, `
		SELECT asset_id::text FROM carlina.asset_revisions AS revision JOIN carlina.faces AS face USING (revision_id)
		WHERE face.face_id = $1::uuid`, faceID).Scan(&photoID); err != nil {
		return "", missing(err)
	}
	return repository.stepIn(ctx, actor, func(transaction pgx.Tx) (string, error) {
		photo, err := lockPhotoForMark(ctx, transaction, photoID)
		return photo.library, err
	}, func(ctx context.Context, step *step) error {
		if err := step.mayMarkIn(ctx, photoID); err != nil {
			return err
		}
		mark := markedFace{ID: faceID, Asset: photoID}
		var x, y, width, height *float32
		var byHand bool
		var personID string
		if err := step.QueryRow(ctx, `
			SELECT face.by_hand, face.revision_id::text, face.x, face.y, face.width, face.height, face.skip_points, member.person_id::text
			FROM carlina.faces AS face JOIN carlina.person_faces AS member USING (face_id)
			WHERE face.face_id = $1::uuid AND member.asset_id = $2::uuid`, faceID, photoID).Scan(
			&byHand, &mark.Revision, &x, &y, &width, &height, &mark.SkipPoints, &personID); err != nil {
			return missing(err)
		}
		if mark.Nowhere = x == nil; !mark.Nowhere {
			mark.X, mark.Y, mark.Width, mark.Height = *x, *y, *width, *height
		}
		if !byHand {
			return ErrFoundByGallery
		}
		if err := step.touch(ctx, []string{personID}, []string{faceID}); err != nil {
			return err
		}
		step.before.RemovedMarks = append(step.before.RemovedMarks, mark)
		if err := previews.Faces.Remove(ctx, step, `face_id = $1::uuid`, faceID); err != nil {
			return fmt.Errorf("delete a marked face: %w", err)
		}
		step.changed, step.waiting = append(step.changed, personID), append(step.waiting, personID)
		return nil
	})
}

func loadPhotoFace(ctx context.Context, step *step, faceID, assetID string) (photolist.PhotoFace, error) {
	rows, _ := step.Query(ctx, photolist.PhotoFaceSQL+` WHERE face.face_id = $1::uuid AND member.asset_id = $2::uuid`, faceID, assetID)
	face, err := pgx.CollectExactlyOneRow(rows, photolist.ReadPhotoFace)
	return face, missing(err)
}

func markedIDs(marks []markedFace) []string {
	ids := make([]string, len(marks))
	for index, mark := range marks {
		ids[index] = mark.ID
	}
	return ids
}

// QueueMark asks the media worker to make the cut-out and, if allowed, the
// points and vectors of a mark. A job that has finished comes back to the queue.
func QueueMark(ctx context.Context, transaction pgx.Tx, assetID, faceID, revisionID string) error {
	_, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs AS job (queue, kind, idempotency_key, priority, payload)
		VALUES ('media', $1, 'mark:' || $2, $3, jsonb_build_object('asset_id', $4::text, 'face_id', $2::text, 'revision_id', $5::text))
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO UPDATE
		SET state = CASE WHEN job.finished_at IS NULL THEN job.state ELSE 'queued' END,
			available_at = CASE WHEN job.finished_at IS NULL THEN job.available_at ELSE statement_timestamp() END,
			failure_count = CASE WHEN job.finished_at IS NULL THEN job.failure_count ELSE 0 END,
			last_error_code = CASE WHEN job.finished_at IS NULL THEN job.last_error_code END,
			last_error_message = CASE WHEN job.finished_at IS NULL THEN job.last_error_message END,
			cancel_requested_at = CASE WHEN job.finished_at IS NULL THEN job.cancel_requested_at END,
			finished_at = NULL, priority = excluded.priority, payload = excluded.payload, updated_at = statement_timestamp()`,
		media.FaceMarkJobKind, faceID, media.FaceMarkJobPriority, assetID, revisionID)
	if err != nil {
		return fmt.Errorf("ask for a marked face to be made: %w", err)
	}
	return nil
}

// scheduleFaceFile puts the cut-out of a face on the list of files to delete.
func scheduleFaceFile(ctx context.Context, transaction pgx.Tx, faceID string) error {
	_, err := transaction.Exec(ctx, `
		INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
		SELECT store_id, `+previews.Faces.Key()+`, statement_timestamp() + interval '7 days'
		FROM carlina.faces WHERE face_id = $1::uuid AND store_id IS NOT NULL
		ON CONFLICT (store_id, object_key) DO NOTHING`, faceID)
	return err
}

// resetMark moves a mark to a new version of its photo, forgets what was made
// from the old one and asks for it again.
func resetMark(ctx context.Context, transaction pgx.Tx, faceID, assetID, revisionID string, skipPoints bool) error {
	if err := scheduleFaceFile(ctx, transaction, faceID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.exemplars WHERE face_id = $1::uuid`, faceID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.faces SET revision_id = $2::uuid, score = NULL, landmarks = NULL, pixels = NULL,
			store_id = NULL, cutout_x = NULL, cutout_y = NULL, cutout_width = NULL, cutout_height = NULL,
			byte_length = NULL, sha256 = NULL, skip_points = skip_points OR $3
		WHERE face_id = $1::uuid`, faceID, revisionID, skipPoints); err != nil {
		return err
	}
	return QueueMark(ctx, transaction, assetID, faceID, revisionID)
}

func restoreRemovedMarks(ctx context.Context, step *step) error {
	if len(step.before.RemovedMarks) == 0 {
		return nil
	}
	var replaced bool // In another version of the photo, somebody else may be in that place.
	if err := step.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM jsonb_to_recordset($1::jsonb) AS mark (asset uuid, revision uuid)
			WHERE NOT EXISTS (SELECT FROM carlina.assets WHERE asset_id = mark.asset AND current_revision_id = mark.revision))`,
		step.before.RemovedMarks).Scan(&replaced); err != nil {
		return err
	}
	if replaced {
		return ErrChangedSince
	}
	_, err := step.Exec(ctx, `
		INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, by_hand, skip_points)
		SELECT mark.id, mark.revision, place.x, place.y, place.width, place.height, TRUE, COALESCE(mark.skip_points, FALSE)
		FROM jsonb_to_recordset($1::jsonb) AS mark (id uuid, revision uuid, x real, y real, width real, height real, skip_points boolean, nowhere boolean)
		LEFT JOIN LATERAL (SELECT mark.x, mark.y, mark.width, mark.height WHERE mark.nowhere IS NOT TRUE) AS place ON TRUE
		WHERE NOT EXISTS (SELECT FROM carlina.faces WHERE face_id = mark.id)`, step.before.RemovedMarks)
	if err != nil {
		return fmt.Errorf("put a marked face back: %w", err)
	}
	return nil
}

func deleteAddedFaces(ctx context.Context, step *step) error {
	if len(step.before.AddedMembers) > 0 {
		if _, err := step.Exec(ctx, `DELETE FROM carlina.person_faces WHERE face_id = ANY($1::uuid[])`, step.before.AddedMembers); err != nil {
			return err
		}
	}
	if ids := markedIDs(step.before.AddedMarks); len(ids) > 0 {
		if err := previews.Faces.Remove(ctx, step, `face_id = ANY($1::uuid[])`, ids); err != nil {
			return err
		}
	}
	return nil
}

func requeueRestoredMarks(ctx context.Context, step *step) error {
	for _, mark := range step.before.RemovedMarks {
		if mark.Nowhere {
			continue
		}
		if err := QueueMark(ctx, step, mark.Asset, mark.ID, mark.Revision); err != nil {
			return err
		}
	}
	return nil
}

func boxOf(area photolist.Area) media.Box {
	return media.Box{X: float64(area.X), Y: float64(area.Y), Width: float64(area.Width), Height: float64(area.Height)}
}
