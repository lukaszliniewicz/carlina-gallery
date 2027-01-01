package faces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// MarkWork is what a job that refines a face somebody marked has to do.
type MarkWork struct {
	previews.Work
	FaceID     string
	Area       media.Box
	SkipPoints bool
	// Models are to have a vector of the face, the most important one first.
	Models []string
	// Preview is the large preview, if there is one.
	Preview previews.File
}

// LoadMark works out what a job has to do for a marked face. It returns
// previews.ErrGone when the mark or its photo's version is gone.
func (repository *Repository) LoadMark(ctx context.Context, job jobs.Job) (MarkWork, error) {
	var wanted struct {
		AssetID    string `json:"asset_id"`
		FaceID     string `json:"face_id"`
		RevisionID string `json:"revision_id"`
	}
	if err := json.Unmarshal(job.Payload, &wanted); err != nil || wanted.AssetID == "" || wanted.FaceID == "" {
		return MarkWork{}, errors.New("marked face job has no valid payload")
	}
	chosen, err := repository.settings(ctx)
	if err != nil {
		return MarkWork{}, err
	}
	if !chosen.Enabled {
		return MarkWork{}, previews.ErrGone
	}
	photo, err := repository.previews.LoadPhoto(ctx, wanted.AssetID)
	if err != nil {
		return MarkWork{Work: photo}, err
	}
	if wanted.RevisionID != "" && wanted.RevisionID != photo.RevisionID {
		return MarkWork{Work: photo}, previews.ErrGone
	}
	work := MarkWork{Work: photo, FaceID: wanted.FaceID, Models: chosen.models()}
	err = repository.pool.QueryRow(ctx, `
		SELECT face.x, face.y, face.width, face.height, face.skip_points
		FROM carlina.faces AS face
		WHERE face.face_id = $1::uuid AND face.by_hand AND face.revision_id = $2::uuid`,
		wanted.FaceID, photo.RevisionID).Scan(&work.Area.X, &work.Area.Y, &work.Area.Width, &work.Area.Height, &work.SkipPoints)
	if errors.Is(err, pgx.ErrNoRows) {
		return MarkWork{Work: photo}, previews.ErrGone
	}
	if err != nil {
		return work, fmt.Errorf("load a marked face: %w", err)
	}
	work.Preview, err = previews.Find(ctx, repository.pool, work.RevisionID, media.PreviewLarge)
	if err != nil && !errors.Is(err, previews.ErrNotFound) {
		return work, err
	}
	if errors.Is(err, previews.ErrNotFound) {
		work.Preview = previews.File{}
	}
	return work, nil
}

// PrepareMarkCutout reserves the file of a marked face before the worker writes it.
// The name of the file is the same each time, so from here until PublishMark the mark
// has no cut-out: if the worker stops in between, the file is deleted a day later, and
// nothing may refer to it. It returns previews.ErrGone if the mark is not in this
// version of the photo any more.
func (repository *Repository) PrepareMarkCutout(ctx context.Context, lease jobs.Lease, work previews.Work, faceID string) error {
	err := repository.step(ctx, lease, work, func(transaction pgx.Tx, _ record) error {
		if work.StoreID == "" {
			return errors.New("the library has no store for cut-outs")
		}
		mark, err := transaction.Exec(ctx, `
			UPDATE carlina.faces SET landmarks = NULL, pixels = NULL, store_id = NULL,
				cutout_x = NULL, cutout_y = NULL, cutout_width = NULL, cutout_height = NULL, byte_length = NULL, sha256 = NULL
			WHERE face_id = $1::uuid AND by_hand AND revision_id = $2::uuid`, faceID, work.RevisionID)
		if err != nil {
			return err
		}
		if mark.RowsAffected() == 0 {
			return previews.ErrGone
		}
		_, err = transaction.Exec(ctx, `
			INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
			SELECT $1::uuid, `+files.Key()+`, statement_timestamp() + interval '1 day'
			FROM (SELECT $2::uuid AS face_id) AS given
			ON CONFLICT (store_id, object_key) DO UPDATE SET delete_after = excluded.delete_after`, work.StoreID, faceID)
		return err
	})
	if err != nil {
		return fmt.Errorf("prepare a marked face's cut-out: %w", err)
	}
	return nil
}

// PublishMark keeps the cut-out and, if the detector found the points, the
// vectors of a marked face. It changes nothing when the mark is gone, the photo
// is another version, or the search is off.
func (repository *Repository) PublishMark(
	ctx context.Context, lease jobs.Lease, work previews.Work, faceID string,
	marked media.MarkedFace, bytes int64, sha256 string, vectors map[string][]float32,
) error {
	err := repository.step(ctx, lease, work, func(transaction pgx.Tx, chosen record) error {
		var exists bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.faces WHERE face_id = $1::uuid AND by_hand AND revision_id = $2::uuid)`,
			faceID, work.RevisionID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return previews.ErrGone
		}
		if err := files.Keep(ctx, transaction, work.StoreID, []string{faceID}, []string{".jpg"}); err != nil {
			return err
		}
		var landmarks any
		var pixels any
		if marked.Found {
			landmarks = marked.Face.Landmarks[:]
			pixels = marked.Face.Pixels
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.faces SET landmarks = $2, pixels = $3, store_id = $4::uuid,
				cutout_x = $5, cutout_y = $6, cutout_width = $7, cutout_height = $8, byte_length = $9, sha256 = $10
			WHERE face_id = $1::uuid AND by_hand AND revision_id = $11::uuid`,
			faceID, landmarks, pixels, work.StoreID,
			marked.Face.CutOut.X, marked.Face.CutOut.Y, marked.Face.CutOut.Width, marked.Face.CutOut.Height, bytes, sha256, work.RevisionID); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `DELETE FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID); err != nil {
			return err
		}
		if !marked.Found {
			return nil
		}
		for _, model := range chosen.models() {
			vector, ok := vectors[model]
			if !ok {
				return errors.New("a model has not described the marked face")
			}
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.face_vectors (face_id, model, embedding)
				VALUES ($1::uuid, $2::text, $3::real[]::halfvec)`,
				faceID, model, vector); err != nil {
				return err
			}
		}
		return people.Arrived(ctx, transaction, chosen.models()[0], work.LibraryID, []string{faceID})
	})
	if err != nil {
		return fmt.Errorf("publish a marked face: %w", err)
	}
	return nil
}
