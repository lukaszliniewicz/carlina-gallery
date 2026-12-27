package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// PreviewedPhoto is a photo with the previews it has at the moment.
type PreviewedPhoto struct {
	AssetID    string       `json:"asset_id"`
	RevisionID string       `json:"revision_id"`
	Previews   previews.Set `json:"previews"`
}

// loadPreviews adds the previews to photos that the user may see.
func loadPreviews(ctx context.Context, transaction pgx.Tx, items []TimelineItem) error {
	revisionIDs := make([]string, len(items))
	for index, item := range items {
		revisionIDs[index] = item.RevisionID
	}
	sets, err := previews.ForRevisions(ctx, transaction, revisionIDs)
	if err != nil {
		return err
	}
	for index := range items {
		items[index].Previews = sets[items[index].RevisionID]
	}
	return nil
}

// RequestPreviews asks for the missing previews of photos that somebody looks
// at, and returns what is there already. Photos that this user may not see are
// missing in the answer.
func (catalog *BrowserCatalog) RequestPreviews(
	ctx context.Context, userID string, assetIDs []string, large bool, priority int16,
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
		_, err = previews.Request(ctx, transaction, incomplete, large, priority)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("request gallery previews: %w", err)
	}
	return photos, nil
}

// OpenPreview opens the file of a preview if this user may see the photo now. If
// the file is gone it returns storage.ErrObjectNotFound, and the preview is
// already being made again.
func (catalog *BrowserCatalog) OpenPreview(ctx context.Context, userID, previewID string) (Delivery, error) {
	file, err := catalog.previews.Authorize(ctx, userID, previewID)
	if errors.Is(err, previews.ErrNotFound) {
		return Delivery{}, ErrNotFound
	}
	if err != nil {
		return Delivery{}, err
	}
	store, exists := catalog.stores[file.BackendKey]
	if !exists {
		return Delivery{}, fmt.Errorf("preview store is unavailable")
	}
	object, err := store.Open(ctx, file.ObjectKey, 0, -1)
	if errors.Is(err, storage.ErrObjectNotFound) {
		if err := catalog.previews.MissingFile(ctx, previewID); err != nil {
			return Delivery{}, err
		}
	}
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{
		Reader: object.Reader, MediaType: "image/jpeg", SHA256: file.SHA256, Bytes: file.Bytes, Length: object.Length,
	}, nil
}

// PrepareAnalysisInputs makes the pictures that an analysis of these photos
// reads. The caller has checked that the user may analyse them. An analysis still
// takes its pictures from the older derivatives; this goes when it reads the
// previews.
func (catalog *BrowserCatalog) PrepareAnalysisInputs(ctx context.Context, libraryID, recipe string, assetIDs []string) error {
	scope, err := loadExecutableDerivativePolicyScope(ctx, catalog.pool, libraryID)
	if err != nil {
		return err
	}
	rows, err := catalog.pool.Query(ctx, `
		SELECT asset_id::text, current_revision_id::text FROM carlina.assets
		WHERE library_id = $1::uuid AND asset_id = ANY($2::uuid[]) AND state = 'active' AND current_revision_id IS NOT NULL
		ORDER BY asset_id`, libraryID, assetIDs)
	if err != nil {
		return fmt.Errorf("list photos for an analysis: %w", err)
	}
	photos, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ AssetID, RevisionID string }])
	if err != nil {
		return fmt.Errorf("list photos for an analysis: %w", err)
	}
	for _, photo := range photos {
		err := pgx.BeginFunc(ctx, catalog.pool, func(transaction pgx.Tx) error {
			_, err := EnsureDerivativeDependencyTx(ctx, transaction, catalog.jobs, DerivativeDependencyRequest{
				RevisionID: photo.RevisionID, AssetID: photo.AssetID, LibraryID: libraryID, PolicyID: scope.PolicyID,
				PolicyBindingID: scope.BindingID, PolicyBindingGeneration: scope.Generation,
				PolicyDefinitionDigest: scope.DefinitionDigest, RecipeKey: recipe, FormatKey: "jpeg",
			})
			return err
		})
		if err != nil && !errors.Is(err, ErrSourceAuthorityLost) {
			return fmt.Errorf("prepare the picture for an analysis: %w", err)
		}
	}
	return nil
}
