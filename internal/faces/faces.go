// Package faces keeps where the faces in photos are, and a cut-out of each. It
// does not know who somebody is. An administrator has to switch it on.
//
// The faces are found while a photo is read for the first time. Photos that the
// gallery had before are searched by jobs in the media queue, after everything
// else. The jobs and the files work like those of the previews.
package faces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// JobKind is the kind of the jobs in the media queue that search a photo.
const JobKind = "media.faces"

var (
	files = previews.Files{Table: "carlina.faces", ID: "face_id", Folder: "faces"}

	// backlog has the photos that the detector $1 has not seen in their current
	// version.
	backlog = previews.Backlog{Kind: JobKind, Key: "faces:", Priority: 50, Incomplete: `
		SELECT asset.asset_id, asset.library_id, revision.blob_id,
			revision.created_at AS revision_created_at, COALESCE(revision.captured_local AT TIME ZONE 'UTC', asset.created_at) AS taken_at
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
		LEFT JOIN carlina.face_searches AS search
		  ON search.revision_id = asset.current_revision_id AND search.detector = $1::text
		WHERE asset.state = 'active' AND revision.state = 'ready' AND search.revision_id IS NULL`}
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
	// Preview is the large preview, which is searched instead of the original. It is
	// empty if there is none.
	Preview previews.File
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
	if enabled, err := repository.Enabled(ctx); err != nil {
		return Work{}, err
	} else if !enabled {
		return Work{}, previews.ErrGone
	}
	photo, err := repository.previews.LoadPhoto(ctx, wanted.AssetID)
	if err != nil {
		return Work{}, err
	}
	work := Work{Work: photo}
	var searched bool
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.face_searches WHERE revision_id = $1::uuid AND detector = $2)`,
		work.RevisionID, media.FaceDetector).Scan(&searched); err != nil {
		return work, fmt.Errorf("load face work: %w", err)
	}
	if searched {
		return work, previews.ErrGone
	}
	work.Preview, err = previews.Find(ctx, repository.pool, work.RevisionID, media.PreviewLarge)
	if err != nil && !errors.Is(err, previews.ErrNotFound) {
		return work, err
	}
	return work, nil
}

// Reserve returns the IDs for new faces, see previews.Files.
func (repository *Repository) Reserve(ctx context.Context, storeID string, count int) ([]string, error) {
	return files.Reserve(ctx, repository.pool, storeID, count)
}

// Publish keeps what was found and ends the job. It returns previews.ErrGone, and
// keeps nothing, when the photo has changed or the search was switched off.
func (repository *Repository) Publish(ctx context.Context, lease jobs.Lease, work previews.Work, found []Face) (jobs.Job, error) {
	var job jobs.Job
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := previews.LockPhoto(ctx, transaction, work); err != nil {
			return err
		}
		if chosen, err := lockSettings(ctx, transaction); err != nil {
			return err
		} else if !chosen.Enabled {
			return previews.ErrGone
		}
		if _, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease); err != nil {
			return err
		}
		if err := remove(ctx, transaction, []string{work.AssetID}); err != nil {
			return err
		}
		if err := save(ctx, transaction, work, found); err != nil {
			return err
		}
		var err error
		job, err = repository.previews.Complete(ctx, transaction, lease)
		return err
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("publish faces: %w", err)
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
// shows it, and removes those of the version before.
func PublishNew(ctx context.Context, transaction pgx.Tx, assetID string, found Finished) error {
	chosen, err := lockSettings(ctx, transaction)
	if err != nil {
		return err
	}
	if err := forget(ctx, transaction, []string{assetID}); err != nil {
		return err
	}
	if !found.Searched || !chosen.Enabled {
		return nil
	}
	return save(ctx, transaction, found.Work, found.Faces)
}

// Forget removes the faces of photos that are about to be purged. The caller holds
// the locks on the photos.
func Forget(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	if _, err := lockSettings(ctx, transaction); err != nil {
		return err
	}
	return forget(ctx, transaction, assetIDs)
}

func forget(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	if err := backlog.Forget(ctx, transaction, assetIDs); err != nil {
		return fmt.Errorf("forget failed searches for faces: %w", err)
	}
	return remove(ctx, transaction, assetIDs)
}

func remove(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	err := files.Remove(ctx, transaction, `revision_id IN (
		SELECT revision_id FROM carlina.face_searches WHERE asset_id = ANY($1::uuid[]))`, assetIDs)
	if err == nil {
		_, err = transaction.Exec(ctx, `DELETE FROM carlina.face_searches WHERE asset_id = ANY($1::uuid[])`, assetIDs)
	}
	if err != nil {
		return fmt.Errorf("remove faces: %w", err)
	}
	return nil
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
	if err := files.Keep(ctx, transaction, work.StoreID, ids); err != nil {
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
