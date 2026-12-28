package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrSourceAuthorityLost is the neutral shared sentinel for a current asset
// whose source-backed visibility no longer holds. Domain packages may expose
// this exact value through their established error contracts.
var ErrSourceAuthorityLost = errors.New("asset source authority is no longer live")

type SourceAuthorityQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// RequireCurrentAssetSourceAuthority rechecks the shared current-source
// predicate after callers have locked its mutable witnesses.
func RequireCurrentAssetSourceAuthority(ctx context.Context, query SourceAuthorityQueryRower, assetID, libraryID string) error {
	var found bool
	err := query.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND `+CurrentAssetSourceVisibilitySQL, assetID, libraryID).Scan(&found)
	return sourceAuthority("check current asset source authority", found, err)
}

func sourceAuthority(step string, found bool, err error) error {
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !found) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	return nil
}

// LockAssetSourceBinding preserves the canonical source-binding before
// asset order. A managed-local result locks the asset exclusively so a source
// attachment cannot race the no-source decision.
func LockAssetSourceBinding(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (string, error) {
	var bindingKind string
	err := transaction.QueryRow(ctx, `
		SELECT binding.kind
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		WHERE source_asset.asset_id = $1::uuid AND source_asset.library_id = $2::uuid
		FOR UPDATE OF binding
	`, assetID, libraryID).Scan(&bindingKind)
	if errors.Is(err, pgx.ErrNoRows) {
		var managed bool
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.assets AS asset
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.source_attachment_generation = 0
			  AND NOT EXISTS (
				SELECT 1 FROM carlina.source_assets AS source_asset
				WHERE source_asset.asset_id = asset.asset_id
				  AND source_asset.library_id = asset.library_id
			  )
			FOR UPDATE OF asset
		`, assetID, libraryID).Scan(&managed)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrSourceAuthorityLost
		}
		if err != nil {
			return "", fmt.Errorf("lock managed source authority: %w", err)
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("identify source authority: %w", err)
	}
	return bindingKind, nil
}

// LockInspectionSourceBinding locks a present binding before an inspection
// publisher takes its library lock. An asset with no attached source returns
// an empty kind without taking the asset lock, preserving library-before-asset
// order for managed originals.
func LockInspectionSourceBinding(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (string, error) {
	var bindingKind string
	err := transaction.QueryRow(ctx, `
		SELECT binding.kind
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		WHERE source_asset.asset_id = $1::uuid AND source_asset.library_id = $2::uuid
		FOR UPDATE OF binding
	`, assetID, libraryID).Scan(&bindingKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("identify inspection source binding: %w", err)
	}
	return bindingKind, nil
}

// LockCurrentAssetSourceAuthority locks each mutable witness used by the
// source-visibility predicate. Binding (or the managed asset) must already be
// locked through LockAssetSourceBinding.
func LockCurrentAssetSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string) error {
	if bindingKind == "" {
		return nil
	}
	return lockSource(ctx, transaction, assetID, libraryID, `
		AND EXISTS (
			SELECT FROM carlina.asset_revisions AS revision
			WHERE revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
			  AND revision.library_id = asset.library_id AND revision.state = 'ready'
		)`)
}

// LockPermittedSource makes sure that a photo may come in from its source, and
// that this stays so until the end of the transaction. It does not matter
// whether the photo has a picture yet. The binding must already be locked. Photos
// from Nextcloud stay when their owner may only look from now on, but no new ones
// come in.
func LockPermittedSource(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) error {
	return lockSource(ctx, transaction, assetID, libraryID, `
		AND source_owner_membership.role IN ('owner', 'manager', 'contributor')`)
}

func lockSource(ctx context.Context, transaction pgx.Tx, assetID, libraryID, condition string) error {
	var locked bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.assets AS asset
		CROSS JOIN (`+permittedSourceFrom+`)
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
		  AND asset.state = 'active' AND `+permittedSourceWhere+condition+`
		FOR SHARE OF source_asset, source_object, source_binding, source_selection_decision,
			source_owner, source_owner_membership
	`, assetID, libraryID).Scan(&locked)
	return sourceAuthority("lock source authority", locked, err)
}

// LockInspectionSourceAuthority is for a revision that was not inspected yet.
// The binding must already be locked through LockInspectionSourceBinding, whose
// answer is bindingKind.
func LockInspectionSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string) error {
	if bindingKind != "" {
		return LockPermittedSource(ctx, transaction, assetID, libraryID)
	}
	var locked bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
		  AND asset.state = 'active' AND revision.state = 'pending_metadata'
		  AND asset.source_attachment_generation = 0
		  AND current_revision_blob.state = 'available'
		  AND current_revision_blob.purpose = 'original'
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.source_assets AS source_asset
			WHERE source_asset.asset_id = asset.asset_id
			  AND source_asset.library_id = asset.library_id
		  )
		FOR SHARE OF asset
	`, assetID, libraryID).Scan(&locked)
	return sourceAuthority("lock managed source authority", locked, err)
}
