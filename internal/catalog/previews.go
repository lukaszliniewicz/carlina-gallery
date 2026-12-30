package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// PreviewedPhoto is a photo with the previews it has at the moment.
type PreviewedPhoto struct {
	AssetID    string       `json:"asset_id"`
	RevisionID string       `json:"revision_id"`
	Previews   previews.Set `json:"previews"`
}

// RequestPreviews asks for the missing previews of photos that somebody looks
// at, and returns what is there already. Photos that this user may not see are
// missing in the answer. If something has to be made and the session has ended in the
// meantime, it returns access.ErrSignedOut.
func (catalog *BrowserCatalog) RequestPreviews(
	ctx context.Context, userID, sessionID string, assetIDs []string, large bool, priority int16,
) ([]PreviewedPhoto, error) {
	var photos []PreviewedPhoto
	err := pgx.BeginFunc(ctx, catalog.pool, func(transaction pgx.Tx) error {
		rows, err := transaction.Query(ctx, `
			SELECT asset.asset_id::text, revision.revision_id::text
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
			JOIN carlina.blobs AS current_revision_blob
			  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = asset.library_id AND membership.user_id = $1::uuid AND membership.state = 'active'
			WHERE asset.asset_id = ANY($2::uuid[]) AND asset.state = 'active' AND revision.state = 'ready'
			  AND `+access.CurrentAssetSourceVisibilitySQL+`
			ORDER BY array_position($2::uuid[], asset.asset_id)`, userID, assetIDs)
		if err != nil {
			return err
		}
		photos, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (photo PreviewedPhoto, err error) {
			err = row.Scan(&photo.AssetID, &photo.RevisionID)
			return photo, err
		})
		if err != nil {
			return err
		}
		revisionIDs := make([]string, len(photos))
		for index, photo := range photos {
			revisionIDs[index] = photo.RevisionID
		}
		sets, err := previews.ForRevisions(ctx, transaction, revisionIDs)
		if err != nil {
			return err
		}
		// A page asks until it has what it needs, so its last question is about
		// photos that are complete.
		var incomplete []string
		for index := range photos {
			set := sets[photos[index].RevisionID]
			photos[index].Previews = set
			if !set.Failed && (set.Small == nil || set.Medium == nil || (large && set.Large == nil)) {
				incomplete = append(incomplete, photos[index].AssetID)
			}
		}
		if len(incomplete) == 0 {
			return nil
		}
		if err := access.RequireSession(ctx, transaction, userID, sessionID); err != nil {
			return err
		}
		_, err = previews.Request(ctx, transaction, incomplete, large, priority)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("request gallery previews: %w", err)
	}
	return photos, nil
}

// OpenPreview opens a preview if this user may see the photo now. A JPEG XL comes as
// it is only if jxl says that the caller can read it, and otherwise as a JPEG. If the
// file is gone it returns storage.ErrObjectNotFound, and the preview is already being
// made again.
func (catalog *BrowserCatalog) OpenPreview(ctx context.Context, userID, previewID string, jxl bool) (Delivery, error) {
	file, err := catalog.previews.Authorize(ctx, userID, previewID)
	if errors.Is(err, previews.ErrNotFound) {
		return Delivery{}, ErrNotFound
	}
	if err != nil {
		return Delivery{}, err
	}
	if file.Format == media.PreviewJXL && !jxl {
		return catalog.convertPreview(ctx, file)
	}
	return catalog.OpenPreviewFile(ctx, file)
}

// OpenPreviewFile opens the file of a preview as it is, or the cut-out of a face, for a
// caller that may read the photo.
func (catalog *BrowserCatalog) OpenPreviewFile(ctx context.Context, file previews.File) (Delivery, error) {
	object, err := catalog.openPreviewFile(ctx, file)
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{
		Reader: object.Reader, MediaType: "image/" + string(file.Format), SHA256: file.SHA256, Bytes: file.Bytes, Length: object.Length,
	}, nil
}

func (catalog *BrowserCatalog) convertPreview(ctx context.Context, file previews.File) (Delivery, error) {
	picture, err := catalog.converter.JPEG(ctx, file.ID, func(ctx context.Context) ([]byte, error) {
		object, err := catalog.openPreviewFile(ctx, file)
		if err != nil {
			return nil, err
		}
		defer object.Reader.Close() //nolint:errcheck // Only read.
		return io.ReadAll(object.Reader)
	})
	if err != nil {
		return Delivery{}, fmt.Errorf("convert a preview: %w", err)
	}
	digest, length := sha256.Sum256(picture), int64(len(picture))
	return Delivery{
		Reader: io.NopCloser(bytes.NewReader(picture)), MediaType: "image/jpeg", SHA256: hex.EncodeToString(digest[:]), Bytes: length, Length: length,
	}, nil
}

// openPreviewFile makes a preview again whose file is gone.
func (catalog *BrowserCatalog) openPreviewFile(ctx context.Context, file previews.File) (storage.ReadResult, error) {
	store, exists := catalog.stores[file.BackendKey]
	if !exists {
		return storage.ReadResult{}, fmt.Errorf("preview store is unavailable")
	}
	object, err := store.Open(ctx, file.ObjectKey, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		if err := catalog.previews.MissingFile(ctx, file.ID); err != nil {
			return storage.ReadResult{}, err
		}
	}
	return object, err
}
