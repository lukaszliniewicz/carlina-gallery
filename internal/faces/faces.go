// Package faces keeps where the faces in photos are, a cut-out of each, and the
// vectors by which a model tells them apart. Package people says whose they are. An
// administrator has to switch the search on.
//
// The faces are found while a photo is read for the first time. A job in the media
// queue makes their vectors, after everything else, and also searches the photos
// that the gallery had before. The jobs and the files work like those of the
// previews.
package faces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// JobKind is the kind of the jobs in the media queue that search a photo and make
// the vectors of its faces.
const JobKind = "media.faces"

var (
	files = previews.Faces

	// backlog has the photos that the detector $1 has not seen in their current
	// version, and those with a face that one of the models $2 does not know.
	backlog = previews.Backlog{Kind: JobKind, With: []string{media.FaceMarkJobKind}, Key: "faces:", Priority: 50, Incomplete: `
		SELECT asset.asset_id, asset.library_id, revision.blob_id,
			revision.created_at AS revision_created_at, COALESCE(revision.captured_local AT TIME ZONE 'UTC', asset.created_at) AS taken_at
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
		LEFT JOIN carlina.face_searches AS search
		  ON search.revision_id = asset.current_revision_id AND search.detector = $1::text
		LEFT JOIN (
			SELECT DISTINCT face.revision_id
			FROM carlina.faces AS face CROSS JOIN unnest($2::text[]) AS wanted (model)
			WHERE (NOT face.by_hand OR face.landmarks IS NOT NULL)
			  AND NOT EXISTS (
				SELECT FROM carlina.face_vectors AS vector WHERE vector.face_id = face.face_id AND vector.model = wanted.model)
		) AS undescribed ON undescribed.revision_id = asset.current_revision_id
		WHERE asset.state = 'active' AND revision.state = 'ready'
		  AND (search.revision_id IS NULL OR undescribed.revision_id IS NOT NULL)`}
)

// Repository reads and writes everything about faces in the database.
type Repository struct {
	pool     *pgxpool.Pool
	jobs     *jobs.Repository
	previews *previews.Repository
	records  *settings.Records
}

func New(pool *pgxpool.Pool, queue *jobs.Repository, pictures *previews.Repository) *Repository {
	return &Repository{pool: pool, jobs: queue, previews: pictures, records: settings.NewRecords(pool)}
}

// Face is one face whose cut-out is in its store.
type Face struct {
	media.Face
	ID     string
	Bytes  int64
	SHA256 string
}

// Work is what one job has to do.
type Work struct {
	previews.Work
	// Searched says that the faces are known already.
	Searched bool
	// Preview is the large preview, which is searched instead of the original. It is
	// empty if there is none.
	Preview previews.File
	// Models are to have a vector of every face, the most important one first.
	Models []string
}

// Load works out what a job has to do. It returns previews.ErrGone when there is
// nothing to search any more.
func (repository *Repository) Load(ctx context.Context, job jobs.Job) (Work, error) {
	var wanted struct {
		AssetID string `json:"asset_id"`
	}
	if err := json.Unmarshal(job.Payload, &wanted); err != nil {
		return Work{}, errors.New("face job has no valid payload")
	}
	chosen, err := repository.settings(ctx)
	if err != nil {
		return Work{}, err
	}
	if !chosen.Enabled {
		return Work{}, previews.ErrGone
	}
	photo, err := repository.previews.LoadPhoto(ctx, wanted.AssetID)
	if err != nil {
		return Work{}, err
	}
	work := Work{Work: photo, Models: chosen.models()}
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.face_searches WHERE revision_id = $1::uuid AND detector = $2)`,
		work.RevisionID, media.FaceDetector).Scan(&work.Searched); err != nil {
		return work, fmt.Errorf("load face work: %w", err)
	}
	if work.Searched {
		return work, nil
	}
	work.Preview, err = previews.Find(ctx, repository.pool, work.RevisionID, media.PreviewLarge)
	if err != nil && !errors.Is(err, previews.ErrNotFound) {
		return work, err
	}
	return work, nil
}

// Reserve returns the IDs for new faces, see previews.Files.
func (repository *Repository) Reserve(ctx context.Context, storeID string, count int) ([]string, error) {
	return files.Reserve(ctx, repository.pool, storeID, slices.Repeat([]string{".jpg"}, count))
}

// step is a transaction of a job. It returns previews.ErrGone, and changes nothing,
// when the photo has changed or the search was switched off. A job that was stopped
// changes nothing either, because the next one may have been there already.
func (repository *Repository) step(
	ctx context.Context, lease jobs.Lease, work previews.Work, change func(pgx.Tx, record) error,
) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := previews.LockPhoto(ctx, transaction, work); err != nil {
			return err
		}
		chosen, err := lockSettings(ctx, transaction)
		if err != nil {
			return err
		}
		if !chosen.Enabled {
			return previews.ErrGone
		}
		job, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease)
		if err != nil {
			return err
		}
		if job.CancelRequestedAt != nil {
			return jobs.ErrCancellationRequested
		}
		return change(transaction, chosen)
	})
}

// Publish keeps what was found, see step.
func (repository *Repository) Publish(ctx context.Context, lease jobs.Lease, work previews.Work, found []Face) error {
	err := repository.step(ctx, lease, work, func(transaction pgx.Tx, _ record) error {
		return replace(ctx, transaction, work, found)
	})
	if err != nil {
		return fmt.Errorf("publish faces: %w", err)
	}
	return nil
}

// Complete ends a job that has done its work, see step.
func (repository *Repository) Complete(ctx context.Context, lease jobs.Lease, work previews.Work) (job jobs.Job, err error) {
	err = repository.step(ctx, lease, work, func(transaction pgx.Tx, _ record) (err error) {
		job, err = repository.previews.Complete(ctx, transaction, lease)
		return err
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("complete a job for faces: %w", err)
	}
	return job, nil
}

// Finished is what was found while a photo was read. If the photo was not
// searched, or that failed, it is empty, and a job does it later.
type Finished struct {
	Searched bool
	Work     previews.Work
	Faces    []Face
}

// PublishNew keeps the faces of a new version of a photo in the transaction that
// shows it, and removes those of the version before. A job makes the vectors. If the
// photo was not searched, the faces from before stay until it is, because somebody
// may have said whose they are.
func PublishNew(ctx context.Context, transaction pgx.Tx, assetID string, found Finished) error {
	chosen, err := lockSettings(ctx, transaction)
	if err != nil {
		return err
	}
	if err := backlog.Forget(ctx, transaction, []string{assetID}); err != nil {
		return fmt.Errorf("forget a failed search for faces: %w", err)
	}
	if !found.Searched || !chosen.Enabled {
		return nil
	}
	if err := replace(ctx, transaction, found.Work, found.Faces); err != nil || len(found.Faces) == 0 {
		return err
	}
	return request(ctx, transaction, []string{assetID})
}

// request makes a job for each photo that has none.
func request(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	_, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs (queue, kind, idempotency_key, priority, payload)
		SELECT 'media', $2, $3 || asset_id, $4, jsonb_build_object('asset_id', asset_id)
		FROM unnest($1::uuid[]) AS asset_id ORDER BY asset_id
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`,
		assetIDs, backlog.Kind, backlog.Key, backlog.Priority)
	if err != nil {
		return fmt.Errorf("request work on faces: %w", err)
	}
	return nil
}

// Lost asks for the cut-out of a face again whose file is gone. A mark is made like a new
// one. Any other face loses its vectors, because the job that makes them again needs the
// cut-out for that. Nothing happens while the search is off. As with a lost preview, the
// gallery repairs this by itself: the file is gone for everybody, whoever has noticed it.
func (repository *Repository) Lost(ctx context.Context, faceID string) error {
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		chosen, err := lockSettings(ctx, transaction)
		if err != nil || !chosen.Enabled {
			return err
		}
		var assetID, revisionID string
		var byHand bool
		err = transaction.QueryRow(ctx, `
			SELECT asset.asset_id::text, face.revision_id::text, face.by_hand
			FROM carlina.faces AS face JOIN carlina.assets AS asset ON asset.current_revision_id = face.revision_id
			WHERE face.face_id = $1::uuid`, faceID).Scan(&assetID, &revisionID, &byHand)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if byHand {
			return people.QueueMark(ctx, transaction, assetID, faceID, revisionID)
		}
		// The job is locked before the vectors, as in PublishVectors.
		if err := request(ctx, transaction, []string{assetID}); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `DELETE FROM carlina.face_vectors WHERE face_id = $1::uuid`, faceID)
		return err
	})
	if err != nil {
		return fmt.Errorf("ask for a lost cut-out: %w", err)
	}
	return nil
}

// Forget removes the faces of photos that are about to be purged. The caller holds
// the locks on the photos.
func Forget(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	if _, err := lockSettings(ctx, transaction); err != nil {
		return err
	}
	if err := backlog.Forget(ctx, transaction, assetIDs); err != nil {
		return fmt.Errorf("forget failed searches for faces: %w", err)
	}
	memory, err := remove(ctx, transaction, assetIDs, false)
	if err != nil {
		return err
	}
	return memory.GiveBack(ctx, transaction, "")
}

// replace keeps what was found in a photo instead of the faces that it had. A face
// in the same place belongs to the same person.
func replace(ctx context.Context, transaction pgx.Tx, work previews.Work, found []Face) error {
	memory, err := remove(ctx, transaction, []string{work.AssetID}, true)
	if err != nil {
		return err
	}
	if err := save(ctx, transaction, work, found); err != nil {
		return err
	}
	return memory.GiveBack(ctx, transaction, work.RevisionID)
}

func remove(ctx context.Context, transaction pgx.Tx, assetIDs []string, keepMarks bool) (people.Memory, error) {
	memory, err := people.Remember(ctx, transaction, assetIDs)
	if err != nil {
		return memory, err
	}
	condition := `revision_id IN (SELECT revision_id FROM carlina.asset_revisions WHERE asset_id = ANY($1::uuid[]))`
	if keepMarks {
		condition = `NOT by_hand AND ` + condition
	}
	err = files.Remove(ctx, transaction, condition, assetIDs)
	if err == nil {
		_, err = transaction.Exec(ctx, `DELETE FROM carlina.face_searches WHERE asset_id = ANY($1::uuid[])`, assetIDs)
	}
	if err != nil {
		return memory, fmt.Errorf("remove faces: %w", err)
	}
	return memory, nil
}

// save records that a photo was searched, and its faces if it has any.
func save(ctx context.Context, transaction pgx.Tx, work previews.Work, found []Face) error {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector) VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`,
		work.RevisionID, work.AssetID, work.LibraryID, media.FaceDetector); err != nil {
		return fmt.Errorf("record the search for faces: %w", err)
	}
	if len(found) == 0 {
		return nil
	}
	ids := make([]string, len(found))
	for index, face := range found {
		ids[index] = face.ID
	}
	if err := files.Keep(ctx, transaction, work.StoreID, ids, slices.Repeat([]string{".jpg"}, len(ids))); err != nil {
		return err
	}
	for _, face := range found {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.faces (
				face_id, revision_id, x, y, width, height, landmarks, score, pixels,
				store_id, cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256
			) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10::uuid, $11, $12, $13, $14, $15, $16)`,
			face.ID, work.RevisionID, face.Box.X, face.Box.Y, face.Box.Width, face.Box.Height, face.Landmarks[:], face.Score, face.Pixels,
			work.StoreID, face.CutOut.X, face.CutOut.Y, face.CutOut.Width, face.CutOut.Height, face.Bytes, face.SHA256); err != nil {
			return fmt.Errorf("record a face: %w", err)
		}
	}
	return nil
}
