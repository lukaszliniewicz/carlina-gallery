package faces

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// Unknown is a face of which a model has no vector yet.
type Unknown struct {
	ID         string
	BackendKey string // the store of its cut-out
	Pixels     int
	// CutOut comes without the picture.
	CutOut media.CutOut
}

// Unknown lists the faces of a photo that a model does not know.
func (repository *Repository) Unknown(ctx context.Context, work previews.Work, model string) ([]Unknown, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT face.face_id::text, store.backend_key, face.pixels, face.cutout_x, face.cutout_y, face.cutout_width, face.cutout_height, face.landmarks
		FROM carlina.faces AS face
		JOIN carlina.stores AS store ON store.store_id = face.store_id
		WHERE face.revision_id = $1::uuid AND (NOT face.by_hand OR face.landmarks IS NOT NULL)
		  AND NOT EXISTS (
			SELECT FROM carlina.face_vectors AS vector WHERE vector.face_id = face.face_id AND vector.model = $2)
		ORDER BY face.face_id`, work.RevisionID, model)
	if err != nil {
		return nil, fmt.Errorf("list faces without a vector: %w", err)
	}
	unknown, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (face Unknown, err error) {
		var landmarks []float64
		area := &face.CutOut.Area
		err = row.Scan(&face.ID, &face.BackendKey, &face.Pixels, &area.X, &area.Y, &area.Width, &area.Height, &landmarks)
		copy(face.CutOut.Landmarks[:], landmarks)
		return face, err
	})
	if err != nil {
		return nil, fmt.Errorf("list faces without a vector: %w", err)
	}
	return unknown, nil
}

// Renew notes the new files of cut-outs that were lost, see step.
func (repository *Repository) Renew(ctx context.Context, lease jobs.Lease, work previews.Work, made []Face) error {
	err := repository.step(ctx, lease, work, func(transaction pgx.Tx, _ record) error {
		for _, face := range made {
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.faces SET byte_length = $2, sha256 = $3 WHERE face_id = $1::uuid`, face.ID, face.Bytes, face.SHA256); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("renew the cut-outs of faces: %w", err)
	}
	return nil
}

// PublishVectors keeps one vector for each of the faces, see step. It keeps none if
// the model was given up in the meantime. Those of models from before go.
func (repository *Repository) PublishVectors(
	ctx context.Context, lease jobs.Lease, work previews.Work, model string, described []Unknown, vectors [][]float32,
) error {
	if len(vectors) != len(described) {
		return errors.New("a model has not described every face")
	}
	err := repository.step(ctx, lease, work, func(transaction pgx.Tx, chosen record) error {
		ids := make([]string, len(described))
		for index, face := range described {
			ids[index] = face.ID
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.face_vectors (face_id, model, embedding)
				SELECT $1::uuid, $2::text, $3::real[]::halfvec WHERE $2::text = ANY($4::text[])`,
				face.ID, model, vectors[index], chosen.models()); err != nil {
				return err
			}
		}
		if _, err := transaction.Exec(ctx, `
			DELETE FROM carlina.face_vectors WHERE face_id = ANY($1::uuid[]) AND model <> ALL($2::text[])`, ids, chosen.models()); err != nil {
			return err
		}
		if model != chosen.models()[0] {
			return nil
		}
		return people.Arrived(ctx, transaction, model, work.LibraryID, ids)
	})
	if err != nil {
		return fmt.Errorf("publish the vectors of faces: %w", err)
	}
	return nil
}
