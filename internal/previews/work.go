package previews

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// Work is what one job has to do.
type Work struct {
	AssetID    string
	LibraryID  string
	RevisionID string
	// Source describes the original. Its Reader is empty.
	Source media.Original
	// Sizes are the pictures to make. It is empty when nothing is missing.
	Sizes []media.PreviewSize
	// Encoding is how to write them.
	Encoding media.PreviewEncoding
	// StoreID and BackendKey name the store for the pictures. They are empty
	// while the library has no store that takes new files.
	StoreID    string
	BackendKey string

	round int
	again bool
}

// Load works out what a job has to do. It returns ErrGone when the photo no
// longer gets previews.
func (repository *Repository) Load(ctx context.Context, job jobs.Job) (Work, error) {
	wanted, err := decodePayload(job)
	if err != nil {
		return Work{}, err
	}
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return Work{}, err
	}
	work, err := repository.LoadPhoto(ctx, wanted.AssetID)
	if err != nil {
		return Work{}, err
	}
	work.Encoding, work.round, work.again = chosen.PreviewEncoding, chosen.Round, wanted.Again
	have, err := readMade(ctx, repository.pool, work.RevisionID)
	if err != nil {
		return Work{}, err
	}
	work.Sizes = missing(have, wanted, chosen)
	return work, nil
}

// LoadPhoto describes a photo and the store for what is made of it. It returns
// ErrGone when nothing is made of the photo any more.
func (repository *Repository) LoadPhoto(ctx context.Context, assetID string) (Work, error) {
	var work Work
	var filename, mediaType string
	err := repository.pool.QueryRow(ctx, `
		SELECT asset.asset_id::text, asset.library_id::text, revision.revision_id::text,
			revision.sha256, revision.byte_length, revision.width, revision.height,
			revision.source_filename, revision.media_type, revision.camera_picture,
			COALESCE(store.store_id::text, ''), COALESCE(store.backend_key, '')
		FROM `+currentPhoto+`
		JOIN carlina.libraries AS library ON library.library_id = asset.library_id
		LEFT JOIN carlina.stores AS store ON store.store_id = library.preview_store_id AND store.state = 'active'
		WHERE asset.asset_id = $1::uuid AND `+mayHavePreviews, assetID).Scan(
		&work.AssetID, &work.LibraryID, &work.RevisionID,
		&work.Source.SHA256, &work.Source.Bytes, &work.Source.Width, &work.Source.Height,
		&filename, &mediaType, &work.Source.CameraPicture, &work.StoreID, &work.BackendKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return Work{}, ErrGone
	}
	if err != nil {
		return Work{}, fmt.Errorf("load a photo for its previews: %w", err)
	}
	// An unknown format stays empty here and fails when the photo is rendered.
	descriptor, _ := imageformat.Resolve(filename, mediaType)
	work.Source.Format = descriptor.Format
	return work, nil
}

// Finished holds the pictures that were made while a photo was read. It is
// empty if there are none.
type Finished struct {
	Work     Work
	Pictures []Picture
}

// LoadNew works out the previews of a photo that is being read, so that they are
// made from the copy of the original that the reader has. A photo whose older
// version had a large preview gets one again. There are no sizes while the
// library has no store that takes new files.
func (repository *Repository) LoadNew(ctx context.Context, assetID, libraryID, revisionID string) (Work, error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return Work{}, err
	}
	work := Work{AssetID: assetID, LibraryID: libraryID, RevisionID: revisionID, Encoding: chosen.PreviewEncoding, round: chosen.Round}
	var large bool
	err = repository.pool.QueryRow(ctx, `
		SELECT store.store_id::text, store.backend_key,
			EXISTS (SELECT FROM carlina.previews WHERE asset_id = $2::uuid AND size = 'large')
		FROM carlina.libraries AS library
		JOIN carlina.stores AS store ON store.store_id = library.preview_store_id AND store.state = 'active'
		WHERE library.library_id = $1::uuid`, libraryID, assetID).Scan(&work.StoreID, &work.BackendKey, &large)
	if errors.Is(err, pgx.ErrNoRows) {
		return work, nil
	}
	if err != nil {
		return Work{}, fmt.Errorf("load previews of a new photo: %w", err)
	}
	work.Sizes = missing(nil, jobPayload{Large: large}, chosen)
	return work, nil
}

// PublishNew shows the new pictures in the transaction that shows the photo. If
// there are none, a job makes them.
func PublishNew(ctx context.Context, transaction pgx.Tx, assetID string, made Finished) error {
	if len(made.Pictures) == 0 {
		// As in LoadNew.
		var large bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.previews WHERE asset_id = $1::uuid AND size = 'large')`, assetID).Scan(&large); err != nil {
			return fmt.Errorf("look for a large preview: %w", err)
		}
		upTo := media.PreviewMedium
		if large {
			upTo = media.PreviewLarge
		}
		_, err := Request(ctx, transaction, []string{assetID}, upTo, PriorityNew)
		return err
	}
	return replace(ctx, transaction, made.Work, made.Pictures)
}

// Reserve returns the IDs for the new pictures.
func (repository *Repository) Reserve(ctx context.Context, work Work) ([]string, error) {
	return files.Reserve(ctx, repository.pool, work.StoreID, work.endings(work.Sizes))
}

// endings are those of the names of the files for these sizes.
func (work Work) endings(sizes []media.PreviewSize) []string {
	endings := make([]string, len(sizes))
	for index, size := range sizes {
		endings[index] = work.Encoding.For(size).Format.Ending()
	}
	return endings
}

// Publish shows the finished pictures instead of older ones and ends the job.
// The job goes back to the queue if more was asked for in the meantime. It
// returns ErrGone, and publishes nothing, when the photo has changed.
func (repository *Repository) Publish(ctx context.Context, lease jobs.Lease, work Work, pictures []Picture) (jobs.Job, error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	var job jobs.Job
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := LockPhoto(ctx, transaction, work); err != nil {
			return err
		}
		current, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease)
		if err != nil {
			return err
		}
		if err := replace(ctx, transaction, work, pictures); err != nil {
			return err
		}
		have, err := readMade(ctx, transaction, work.RevisionID)
		if err != nil {
			return err
		}
		wanted, err := decodePayload(current)
		if err != nil {
			return err
		}
		wanted.Again = wanted.Again && !work.again
		if len(missing(have, wanted, chosen)) == 0 {
			job, err = repository.Complete(ctx, transaction, lease)
			return err
		}
		if _, err := transaction.Exec(ctx, `UPDATE carlina.jobs SET payload = $2 WHERE job_id = $1::uuid`, lease.JobID, wanted); err != nil {
			return fmt.Errorf("update preview job: %w", err)
		}
		job, err = repository.jobs.ContinueTx(ctx, transaction, lease, jobs.Failure{
			Code: "media.preview_wanted", Message: "another preview was asked for", Retryable: true,
		})
		return err
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("publish previews: %w", err)
	}
	return job, nil
}

// Complete ends a job that has done its work. The next request for the photo makes
// a new one.
func (repository *Repository) Complete(ctx context.Context, transaction pgx.Tx, lease jobs.Lease) (jobs.Job, error) {
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{})
	if err != nil {
		return jobs.Job{}, err
	}
	return job, releaseKey(ctx, transaction, lease.JobID)
}

// Cancel ends a job for whose photo there is nothing to do any more. If something else
// was asked for while it ran, for example for a new version of the photo, it goes back
// to the queue for that.
func (repository *Repository) Cancel(ctx context.Context, job jobs.Job) (ended jobs.Job, err error) {
	lease := job.CurrentLease()
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		current, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease)
		if err != nil {
			return err
		}
		if current.CancelRequestedAt == nil && !bytes.Equal(current.Payload, job.Payload) {
			ended, err = repository.jobs.ContinueTx(ctx, transaction, lease, jobs.Failure{
				Code: "media.preview_wanted", Message: "something else was asked for", Retryable: true,
			})
			return err
		}
		if ended, err = repository.jobs.CancelTx(ctx, transaction, lease); err != nil {
			return err
		}
		return releaseKey(ctx, transaction, lease.JobID)
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("cancel preview job: %w", err)
	}
	return ended, nil
}

// Fail counts an attempt that failed because of the photo. If the photo has
// another version by now, the failure says nothing about that one, and the job
// ends like that of a photo that is gone.
func (repository *Repository) Fail(ctx context.Context, job jobs.Job, work Work, failure jobs.Failure) (failed jobs.Job, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) (err error) {
		if err := LockPhoto(ctx, transaction, work); err != nil {
			return err
		}
		failed, err = repository.jobs.FailTx(ctx, transaction, job.CurrentLease(), failure)
		return err
	})
	if errors.Is(err, ErrGone) {
		return repository.Cancel(ctx, job)
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("record that previews failed: %w", err)
	}
	return failed, nil
}

// LockPhoto keeps the photo and its source as they are until the end of the
// transaction, or returns ErrGone. The order of the locks is that of
// catalog.AcquireRevisionSourceInput.
func LockPhoto(ctx context.Context, transaction pgx.Tx, work Work) error {
	kind, err := access.LockInspectionSourceBinding(ctx, transaction, work.AssetID, work.LibraryID)
	if err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.libraries WHERE library_id = $1::uuid FOR SHARE`, work.LibraryID); err != nil {
		return fmt.Errorf("lock library of previews: %w", err)
	}
	locked, err := transaction.Exec(ctx, `
		SELECT FROM `+currentPhoto+`
		WHERE asset.asset_id = $1::uuid AND revision.revision_id = $2::uuid
		  AND asset.state = 'active' AND revision.state = 'ready'
		FOR SHARE OF asset, revision, current_revision_blob`, work.AssetID, work.RevisionID)
	if err != nil {
		return fmt.Errorf("lock photo of previews: %w", err)
	}
	if locked.RowsAffected() == 0 {
		return ErrGone
	}
	err = access.LockCurrentAssetSourceAuthority(ctx, transaction, work.AssetID, work.LibraryID, kind)
	if err == nil {
		err = access.RequireCurrentAssetSourceAuthority(ctx, transaction, work.AssetID, work.LibraryID)
	}
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrGone
	}
	return err
}

// replace puts the new pictures in the place of older ones of the same size and
// of all pictures of older revisions.
func replace(ctx context.Context, transaction pgx.Tx, work Work, pictures []Picture) error {
	sizes, ids := make([]media.PreviewSize, len(pictures)), make([]string, len(pictures))
	for index, picture := range pictures {
		sizes[index], ids[index] = picture.Size, picture.ID
	}
	if err := files.Remove(ctx, transaction, `asset_id = $1::uuid AND (revision_id <> $2::uuid OR size = ANY($3::text[]))`,
		work.AssetID, work.RevisionID, sizes); err != nil {
		return fmt.Errorf("remove replaced previews: %w", err)
	}
	if err := files.Keep(ctx, transaction, work.StoreID, ids, work.endings(sizes)); err != nil {
		return err
	}
	for _, picture := range pictures {
		var fingerprint *int64 // PostgreSQL has no numbers without a sign
		if picture.Fingerprint != nil {
			fingerprint = new(int64(*picture.Fingerprint))
		}
		encoding := work.Encoding.For(picture.Size)
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.previews (
				preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with, fingerprint,
				format, quality
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			picture.ID, work.LibraryID, work.AssetID, work.RevisionID, work.StoreID, picture.Size,
			picture.Width, picture.Height, picture.Bytes, picture.SHA256, work.round, fingerprint,
			encoding.Format, encoding.Quality); err != nil {
			return fmt.Errorf("record preview: %w", err)
		}
	}
	return nil
}

func readMade(ctx context.Context, query interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, revisionID string) (map[media.PreviewSize]made, error) {
	rows, err := query.Query(ctx, `SELECT size, format, quality, made_with FROM carlina.previews WHERE revision_id = $1::uuid`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("read previews of a photo: %w", err)
	}
	have := make(map[media.PreviewSize]made)
	var size media.PreviewSize
	var picture made
	if _, err := pgx.ForEachRow(rows, []any{&size, &picture.encoding.Format, &picture.encoding.Quality, &picture.round}, func() error {
		have[size] = picture
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read previews of a photo: %w", err)
	}
	return have, nil
}

// releaseKey lets the next request for this photo make a new job.
func releaseKey(ctx context.Context, transaction pgx.Tx, jobID string) error {
	_, err := transaction.Exec(ctx, `UPDATE carlina.jobs SET idempotency_key = NULL WHERE job_id = $1::uuid`, jobID)
	return err
}

func decodePayload(job jobs.Job) (jobPayload, error) {
	var wanted jobPayload
	if err := json.Unmarshal(job.Payload, &wanted); err != nil || !uuidPattern.MatchString(wanted.AssetID) {
		return jobPayload{}, errors.New("preview job has no valid payload")
	}
	return wanted, nil
}
