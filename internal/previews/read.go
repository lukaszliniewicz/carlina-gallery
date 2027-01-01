package previews

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// Preview is what a page needs to show a picture.
type Preview struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Set holds the finished previews of one photo.
type Set struct {
	Small  *Preview `json:"small,omitempty"`
	Medium *Preview `json:"medium,omitempty"`
	Large  *Preview `json:"large,omitempty"`
	Full   *Preview `json:"full,omitempty"`
	// Failed says that the last attempt to make previews was given up.
	Failed bool `json:"failed,omitempty"`
}

// Complete says whether all pictures up to this size are there.
func (set Set) Complete(upTo media.PreviewSize) bool {
	wanted := payloadFor(upTo)
	return set.Small != nil && set.Medium != nil && (set.Large != nil || !wanted.Large) && (set.Full != nil || !wanted.Full)
}

// ForRevisions returns the previews of photos that the caller may show. A
// revision without any is missing in the answer.
func ForRevisions(ctx context.Context, transaction pgx.Tx, revisionIDs []string) (map[string]Set, error) {
	rows, err := transaction.Query(ctx, `
		SELECT revision_id::text, size, preview_id::text, width, height
		FROM carlina.previews WHERE revision_id = ANY($1::uuid[])
		UNION ALL
		SELECT revision.revision_id::text, 'failed', '', 0, 0
		FROM carlina.asset_revisions AS revision
		JOIN carlina.jobs AS job ON job.idempotency_key = 'preview:' || revision.asset_id
		WHERE revision.revision_id = ANY($1::uuid[]) AND job.state = 'dead' AND job.finished_at > revision.created_at`, revisionIDs)
	if err != nil {
		return nil, fmt.Errorf("read previews: %w", err)
	}
	sets := make(map[string]Set, len(revisionIDs))
	var revisionID, size string
	var preview Preview
	if _, err := pgx.ForEachRow(rows, []any{&revisionID, &size, &preview.ID, &preview.Width, &preview.Height}, func() error {
		found, set := preview, sets[revisionID]
		switch size {
		case string(media.PreviewSmall):
			set.Small = &found
		case string(media.PreviewMedium):
			set.Medium = &found
		case string(media.PreviewLarge):
			set.Large = &found
		case string(media.PreviewFull):
			set.Full = &found
		default:
			set.Failed = true
		}
		sets[revisionID] = set
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read previews: %w", err)
	}
	return sets, nil
}

// File is a finished preview and where it lies.
type File struct {
	ID         string
	Format     media.PreviewFormat
	Width      int
	Height     int
	BackendKey string
	ObjectKey  string
	SHA256     string
	Bytes      int64
}

// Find returns the picture of a revision in one size, or ErrNotFound. The caller
// has made sure that the photo may be read.
func Find(ctx context.Context, database interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, revisionID string, size media.PreviewSize) (File, error) {
	var file File
	err := database.QueryRow(ctx, `
		SELECT preview.preview_id::text, preview.format, preview.width, preview.height,
			store.backend_key, `+fileKey+`, preview.sha256, preview.byte_length
		FROM carlina.previews AS preview
		JOIN carlina.stores AS store ON store.store_id = preview.store_id
		WHERE preview.revision_id = $1::uuid AND preview.size = $2`, revisionID, size).Scan(
		&file.ID, &file.Format, &file.Width, &file.Height, &file.BackendKey, &file.ObjectKey, &file.SHA256, &file.Bytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, fmt.Errorf("find preview: %w", err)
	}
	return file, nil
}

// Authorize returns the file of a preview if this user may see the photo now.
// Everything else, a picture that was just replaced included, is ErrNotFound.
func (repository *Repository) Authorize(ctx context.Context, userID, previewID string) (File, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(previewID) {
		return File{}, ErrNotFound
	}
	file := File{ID: previewID}
	// The joins are in the order in which PostgreSQL should go. With currentPhoto
	// as one block, it would first put all photos of the gallery together.
	err := repository.pool.QueryRow(ctx, `
		SELECT preview.format, preview.width, preview.height, store.backend_key, `+fileKey+`, preview.sha256, preview.byte_length
		FROM carlina.previews AS preview
		JOIN carlina.stores AS store ON store.store_id = preview.store_id AND store.state IN ('active', 'read_only')
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = preview.library_id AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		JOIN carlina.assets AS asset ON asset.asset_id = preview.asset_id AND asset.current_revision_id = preview.revision_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		WHERE preview.preview_id = $1::uuid AND `+mayBeSeen, previewID, userID).Scan(
		&file.Format, &file.Width, &file.Height, &file.BackendKey, &file.ObjectKey, &file.SHA256, &file.Bytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, fmt.Errorf("authorize preview: %w", err)
	}
	return file, nil
}

// MissingFile makes a preview again whose file is not in its store. Delivery
// calls it when it cannot open the file.
func (repository *Repository) MissingFile(ctx context.Context, previewID string) error {
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		var assetID string
		var size media.PreviewSize
		err := transaction.QueryRow(ctx, `
			SELECT asset_id::text, size FROM carlina.previews WHERE preview_id = $1::uuid`, previewID).Scan(&assetID, &size)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// The picture could be made once, so an earlier failure is no reason to
		// leave it out now. The job is locked before the row, as in Publish.
		if _, err := request(ctx, transaction, []string{assetID}, payloadFor(size), PriorityOpen, true); err != nil {
			return err
		}
		return files.Remove(ctx, transaction, `preview_id = $1::uuid`, previewID)
	})
	if err != nil {
		return fmt.Errorf("replace missing preview file: %w", err)
	}
	return nil
}

// Forget removes the previews of photos that are about to be purged. The
// caller holds the locks on the photos.
func Forget(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	if err := backlog.Forget(ctx, transaction, assetIDs); err != nil {
		return fmt.Errorf("forget failed previews: %w", err)
	}
	if err := files.Remove(ctx, transaction, `asset_id = ANY($1::uuid[])`, assetIDs); err != nil {
		return fmt.Errorf("forget previews: %w", err)
	}
	return nil
}
