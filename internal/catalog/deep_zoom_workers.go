package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// LoadDeepZoomPyramidTarget returns only the current, leased, missing work for
// a fixed pyramid. The native worker receives no source path, policy data, or
// authorization credentials.
func (repository *Repository) LoadDeepZoomPyramidTarget(ctx context.Context, lease jobs.Lease, pyramidID string) (DeepZoomPyramidTarget, error) {
	if !uuidPattern.MatchString(pyramidID) || !uuidPattern.MatchString(lease.JobID) ||
		strings.TrimSpace(lease.WorkerID) == "" || !uuidPattern.MatchString(lease.Token) {
		return DeepZoomPyramidTarget{}, ErrNotFound
	}
	var target DeepZoomPyramidTarget
	var sourceFilename, sourceMediaType string
	var memoryMiB, maximumScale int
	err := repository.pool.QueryRow(ctx, `
		SELECT pyramid.job_id::text, pyramid.pyramid_id::text, pyramid.revision_id::text,
			pyramid.asset_id::text, pyramid.library_id::text, pyramid.source_blob_id::text,
			source_store.backend_key, source_blob.object_key, pyramid.source_sha256,
			revision.byte_length, pyramid.width, pyramid.height, revision.source_filename, revision.media_type,
			destination_store.backend_key, pyramid.memory_mib, pyramid.generation, pyramid.maximum_scale_factor,
			pyramid.tile_count,
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile
			 WHERE tile.pyramid_id = pyramid.pyramid_id AND tile.blob_id IS NOT NULL)
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = pyramid.revision_id AND revision.asset_id = pyramid.asset_id
		 AND revision.library_id = pyramid.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = pyramid.asset_id AND asset.library_id = pyramid.library_id
		JOIN carlina.blobs AS source_blob
		  ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = pyramid.library_id
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		WHERE pyramid.pyramid_id = $1::uuid AND pyramid.job_id = $2::uuid
		  AND pyramid.representation_contract = 'iiif3-jpeg-v1' AND pyramid.render_contract = 'libvips-v1'
		  AND pyramid.tile_size = 512 AND pyramid.tile_overlap = 0
		  AND revision.blob_id = pyramid.source_blob_id AND revision.sha256 = pyramid.source_sha256
		  AND revision.width = pyramid.width AND revision.height = pyramid.height
		  AND revision.state = 'ready' AND asset.state = 'active'
		  AND asset.current_revision_id = revision.revision_id
		  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
		  AND destination_store.state = 'active'
		  AND job.queue = 'media' AND job.kind = 'media.deep_zoom_pyramid'
		  AND job.state = 'running' AND job.lease_owner = $3 AND job.lease_token = $4::uuid
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.deep_zoom_evictions AS eviction
			WHERE eviction.pyramid_id = pyramid.pyramid_id AND eviction.state <> 'completed'
		  )
	`, pyramidID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.JobID, &target.PyramidID, &target.RevisionID, &target.AssetID, &target.LibraryID,
		&target.SourceBlobID, &target.SourceBackendKey, &target.SourceObjectKey, &target.SourceSHA256,
		&target.SourceBytes, &target.SourceWidth, &target.SourceHeight, &sourceFilename, &sourceMediaType,
		&target.DestinationBackendKey, &memoryMiB, &target.Generation, &maximumScale, &target.TotalTiles, &target.CompletedTiles,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomPyramidTarget{}, ErrNotFound
	}
	if err != nil {
		return DeepZoomPyramidTarget{}, fmt.Errorf("load deep zoom pyramid target: %w", err)
	}
	plan, err := PlanDeepZoom(target.SourceWidth, target.SourceHeight)
	if err != nil {
		return DeepZoomPyramidTarget{}, err
	}
	workerPlan, err := media.DeepZoomPlanForDimensions(target.SourceWidth, target.SourceHeight)
	if err != nil || !deepZoomMediaPlanMatchesCatalogPlan(plan, workerPlan) {
		return DeepZoomPyramidTarget{}, ErrConfigurationConflict
	}
	if target.TotalTiles != len(plan.Tiles) || target.CompletedTiles < 0 || target.CompletedTiles > target.TotalTiles ||
		maximumScale != plan.MaximumScale || target.Generation < 1 || target.SourceBytes < 1 || !digestPattern.MatchString(target.SourceSHA256) {
		return DeepZoomPyramidTarget{}, ErrConfigurationConflict
	}
	memoryBytes, computedMemoryMiB, err := deepZoomMemoryEstimate(target.SourceWidth, target.SourceHeight)
	if err != nil || computedMemoryMiB != memoryMiB {
		return DeepZoomPyramidTarget{}, ErrConfigurationConflict
	}
	sourceFormat, err := resolveTargetSourceFormat(sourceFilename, sourceMediaType)
	if err != nil {
		return DeepZoomPyramidTarget{}, ErrNotFound
	}
	if err := requireCurrentAssetSourceAuthority(ctx, repository.pool, target.AssetID, target.LibraryID); err != nil {
		return DeepZoomPyramidTarget{}, err
	}
	if err := validateDeepZoomStoredPlan(ctx, repository.pool, target.PyramidID, plan); err != nil {
		return DeepZoomPyramidTarget{}, err
	}
	tiles, err := loadDeepZoomMissingTiles(ctx, repository.pool, target.PyramidID)
	if err != nil {
		return DeepZoomPyramidTarget{}, err
	}
	if len(tiles) != target.TotalTiles-target.CompletedTiles {
		return DeepZoomPyramidTarget{}, ErrConfigurationConflict
	}
	target.MemoryEstimateBytes = memoryBytes
	target.Plan = workerPlan
	target.SourceFormat = sourceFormat
	target.Tiles = tiles
	return target, nil
}

type deepZoomRowsQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// validateDeepZoomStoredPlan prevents a corrupted coordinate row from turning
// the static route into an arbitrary IIIF transform. There are at most 4,096
// rows, so an exact comparison is intentional and bounded.
func validateDeepZoomStoredPlan(ctx context.Context, queryer deepZoomRowsQueryer, pyramidID string, plan DeepZoomPlan) error {
	rows, err := queryer.Query(ctx, `
		SELECT scale_factor, tile_x, tile_y, region_x, region_y, region_width, region_height,
			output_width, output_height
		FROM carlina.deep_zoom_tiles
		WHERE pyramid_id = $1::uuid
		ORDER BY scale_factor, tile_y, tile_x
	`, pyramidID)
	if err != nil {
		return fmt.Errorf("list deep zoom tile plan: %w", err)
	}
	defer rows.Close()
	expected := make(map[string]DeepZoomTile, len(plan.Tiles))
	for _, tile := range plan.Tiles {
		expected[deepZoomCoordinateKey(tile.ScaleFactor, tile.X, tile.Y)] = tile
	}
	count := 0
	for rows.Next() {
		var tile DeepZoomTile
		if err := rows.Scan(&tile.ScaleFactor, &tile.X, &tile.Y, &tile.RegionX, &tile.RegionY,
			&tile.RegionWidth, &tile.RegionHeight, &tile.OutputWidth, &tile.OutputHeight); err != nil {
			return fmt.Errorf("scan deep zoom tile plan: %w", err)
		}
		want, exists := expected[deepZoomCoordinateKey(tile.ScaleFactor, tile.X, tile.Y)]
		if !exists || tile != want {
			return ErrConfigurationConflict
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate deep zoom tile plan: %w", err)
	}
	if count != len(plan.Tiles) {
		return ErrConfigurationConflict
	}
	return nil
}

func deepZoomCoordinateKey(scaleFactor, x, y int) string {
	return fmt.Sprintf("%d:%d:%d", scaleFactor, x, y)
}

func loadDeepZoomMissingTiles(ctx context.Context, queryer deepZoomRowsQueryer, pyramidID string) ([]DeepZoomTileTarget, error) {
	rows, err := queryer.Query(ctx, `
		SELECT tile_id::text, scale_factor, tile_x, tile_y,
			region_x, region_y, region_width, region_height, output_width, output_height, object_key
		FROM carlina.deep_zoom_tiles
		WHERE pyramid_id = $1::uuid AND blob_id IS NULL
		ORDER BY scale_factor DESC, tile_y, tile_x
	`, pyramidID)
	if err != nil {
		return nil, fmt.Errorf("list missing deep zoom tiles: %w", err)
	}
	defer rows.Close()
	tiles := make([]DeepZoomTileTarget, 0, 32)
	for rows.Next() {
		var tile DeepZoomTileTarget
		if err := rows.Scan(&tile.TileID, &tile.ScaleFactor, &tile.X, &tile.Y,
			&tile.RegionX, &tile.RegionY, &tile.RegionWidth, &tile.RegionHeight,
			&tile.OutputWidth, &tile.OutputHeight, &tile.ObjectKey); err != nil {
			return nil, fmt.Errorf("scan missing deep zoom tile: %w", err)
		}
		tiles = append(tiles, tile)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate missing deep zoom tiles: %w", err)
	}
	return tiles, nil
}

func validateDeepZoomTargetShape(target DeepZoomPyramidTarget, lease jobs.Lease) error {
	if target.JobID != lease.JobID || !uuidPattern.MatchString(target.PyramidID) ||
		!uuidPattern.MatchString(target.RevisionID) || !uuidPattern.MatchString(target.AssetID) ||
		!uuidPattern.MatchString(target.LibraryID) || !uuidPattern.MatchString(target.SourceBlobID) ||
		!digestPattern.MatchString(target.SourceSHA256) || target.SourceBytes < 1 ||
		!identifierPattern.MatchString(target.SourceBackendKey) || !identifierPattern.MatchString(target.DestinationBackendKey) ||
		target.Generation < 1 || target.TotalTiles != target.Plan.TileCount ||
		target.CompletedTiles < 0 || target.CompletedTiles > target.TotalTiles {
		return fmt.Errorf("deep zoom pyramid target does not match the claimed job")
	}
	plan, err := PlanDeepZoom(target.SourceWidth, target.SourceHeight)
	workerPlan, workerErr := media.DeepZoomPlanForDimensions(target.SourceWidth, target.SourceHeight)
	if err != nil || workerErr != nil || target.TotalTiles != len(plan.Tiles) ||
		!deepZoomMediaPlanMatchesCatalogPlan(plan, workerPlan) ||
		!deepZoomMediaPlanEqual(workerPlan, target.Plan) {
		return fmt.Errorf("deep zoom pyramid target does not match the fixed plan")
	}
	return nil
}

// deepZoomMediaPlanMatchesCatalogPlan compares the complete fixed plan. The
// media transformer and catalog independently remove cross-level duplicate
// public requests, while retaining every truthful scale factor.
func deepZoomMediaPlanMatchesCatalogPlan(plan DeepZoomPlan, workerPlan media.DeepZoomPlan) bool {
	if workerPlan.Contract != DeepZoomRepresentationContract || workerPlan.RenderContract != DeepZoomRenderContract ||
		workerPlan.Width != plan.Width || workerPlan.Height != plan.Height || workerPlan.TileSize != DeepZoomTileSize ||
		workerPlan.Overlap != DeepZoomTileOverlap || workerPlan.TileCount != len(plan.Tiles) ||
		len(workerPlan.ScaleFactors) != len(plan.ScaleFactors) {
		return false
	}
	for index := range plan.ScaleFactors {
		if workerPlan.ScaleFactors[index] != plan.ScaleFactors[index] {
			return false
		}
	}
	return true
}

func deepZoomMediaPlanEqual(first, second media.DeepZoomPlan) bool {
	if first.Contract != second.Contract || first.RenderContract != second.RenderContract ||
		first.Width != second.Width || first.Height != second.Height || first.TileSize != second.TileSize ||
		first.Overlap != second.Overlap || first.TileCount != second.TileCount ||
		len(first.ScaleFactors) != len(second.ScaleFactors) {
		return false
	}
	for index := range first.ScaleFactors {
		if first.ScaleFactors[index] != second.ScaleFactors[index] {
			return false
		}
	}
	return true
}

// validateDeepZoomPyramidCurrentness follows the required publication order:
// source binding, pyramid/job/tile state, revision/asset/source blob/store/
// library/destination, then every mutable source-authority witness and the
// live lease. It is reused for publication and completion.
func (repository *Repository) validateDeepZoomPyramidCurrentness(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, target DeepZoomPyramidTarget, lock bool) (string, error) {
	if err := validateDeepZoomTargetShape(target, lease); err != nil {
		return "", err
	}
	bindingKind := ""
	if lock {
		var err error
		bindingKind, err = lockDerivativeSourceBinding(ctx, transaction, target.AssetID, target.LibraryID)
		if err != nil {
			return "", err
		}
	}
	lockSuffix := ""
	if lock {
		lockSuffix = ` FOR UPDATE OF pyramid, job
			FOR SHARE OF revision, asset, source_blob, source_store, library, destination_store`
	}
	var destinationStoreID string
	err := transaction.QueryRow(ctx, `
		SELECT destination_store.store_id::text
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = pyramid.revision_id AND revision.asset_id = pyramid.asset_id
		 AND revision.library_id = pyramid.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = pyramid.asset_id AND asset.library_id = pyramid.library_id
		JOIN carlina.blobs AS source_blob
		  ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = pyramid.library_id
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		WHERE pyramid.pyramid_id = $1::uuid AND pyramid.job_id = $2::uuid
		  AND pyramid.revision_id = $3::uuid AND pyramid.asset_id = $4::uuid AND pyramid.library_id = $5::uuid
		  AND pyramid.source_blob_id = $6::uuid AND pyramid.source_sha256 = $7
		  AND pyramid.representation_contract = 'iiif3-jpeg-v1' AND pyramid.render_contract = 'libvips-v1'
		  AND pyramid.tile_size = 512 AND pyramid.tile_overlap = 0
		  AND pyramid.width = $8 AND pyramid.height = $9 AND pyramid.tile_count = $10
		  AND revision.blob_id = pyramid.source_blob_id AND revision.sha256 = pyramid.source_sha256
		  AND revision.width = pyramid.width AND revision.height = pyramid.height
		  AND revision.state = 'ready' AND asset.state = 'active' AND asset.current_revision_id = revision.revision_id
		  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
		  AND destination_store.backend_key = $11 AND destination_store.state = 'active'
		  AND job.queue = 'media' AND job.kind = 'media.deep_zoom_pyramid'
		  AND job.state = 'running' AND job.lease_owner = $12 AND job.lease_token = $13::uuid`+lockSuffix,
		target.PyramidID, lease.JobID, target.RevisionID, target.AssetID, target.LibraryID,
		target.SourceBlobID, target.SourceSHA256, target.SourceWidth, target.SourceHeight, target.TotalTiles,
		target.DestinationBackendKey, lease.WorkerID, lease.Token,
	).Scan(&destinationStoreID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrDerivativeTargetStale
	}
	if err != nil {
		return "", fmt.Errorf("validate deep zoom pyramid currentness: %w", err)
	}
	if lock {
		if err := lockCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind); err != nil {
			return "", err
		}
	}
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID); err != nil {
		return "", err
	}
	return destinationStoreID, nil
}

// PublishDeepZoomTile attaches one verified artifact to its exact precreated
// coordinate. It returns the catalog-retained object key so the worker can
// delete a just-committed candidate that lost content-addressed cache reuse.
// A crash after immutable object commit but before this call is harmless; the
// next lease renders/publishes only the missing row.
func (repository *Repository) PublishDeepZoomTile(ctx context.Context, lease jobs.Lease, target DeepZoomPyramidTarget, tile DeepZoomTileTarget, artifact DeepZoomTileArtifact) (DeepZoomTilePublication, error) {
	if err := validateDeepZoomTargetShape(target, lease); err != nil {
		return DeepZoomTilePublication{}, err
	}
	if err := validateDeepZoomTileArtifact(target, tile, artifact); err != nil {
		return DeepZoomTilePublication{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return DeepZoomTilePublication{}, fmt.Errorf("begin deep zoom tile publication: %w", err)
	}
	defer rollback(transaction)
	if err := repository.checkMediaRuntime(ctx, transaction); err != nil {
		return DeepZoomTilePublication{}, err
	}
	destinationStoreID, err := repository.validateDeepZoomPyramidCurrentness(ctx, transaction, lease, target, true)
	if err != nil {
		return DeepZoomTilePublication{}, err
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil)
	if err != nil {
		return DeepZoomTilePublication{}, err
	}
	if heartbeat.CancelRequestedAt != nil {
		return DeepZoomTilePublication{}, jobs.ErrCancellationRequested
	}
	published, _, err := lockDeepZoomTileTarget(ctx, transaction, target, tile)
	if err != nil {
		return DeepZoomTilePublication{}, err
	}
	if published {
		retainedObjectKey, err := validateDeepZoomTilePublicationReplay(ctx, transaction, target, tile, artifact)
		if err != nil {
			return DeepZoomTilePublication{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return DeepZoomTilePublication{}, fmt.Errorf("commit deep zoom tile publication replay: %w", err)
		}
		return DeepZoomTilePublication{RetainedObjectKey: retainedObjectKey}, nil
	}
	blobID, storedObjectKey, err := ensureDeepZoomBlob(ctx, transaction, target.LibraryID, destinationStoreID, artifact)
	if err != nil {
		return DeepZoomTilePublication{}, err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_tiles AS tile
		SET blob_id = $3::uuid, object_key = $4, published_at = clock_timestamp()
		WHERE tile.tile_id = $1::uuid AND tile.pyramid_id = $2::uuid
		  AND tile.blob_id IS NULL
	`, tile.TileID, target.PyramidID, blobID, storedObjectKey)
	if err != nil {
		return DeepZoomTilePublication{}, fmt.Errorf("publish deep zoom tile artifact: %w", err)
	}
	if command.RowsAffected() == 0 {
		return DeepZoomTilePublication{}, ErrDerivativeTargetStale
	} else if command.RowsAffected() != 1 {
		return DeepZoomTilePublication{}, ErrConfigurationConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return DeepZoomTilePublication{}, fmt.Errorf("commit deep zoom tile publication: %w", err)
	}
	return DeepZoomTilePublication{RetainedObjectKey: storedObjectKey}, nil
}

func validateDeepZoomTileArtifact(target DeepZoomPyramidTarget, tile DeepZoomTileTarget, artifact DeepZoomTileArtifact) error {
	artifact.BackendKey = strings.TrimSpace(artifact.BackendKey)
	artifact.ObjectKey = strings.TrimSpace(artifact.ObjectKey)
	artifact.SHA256 = strings.ToLower(strings.TrimSpace(artifact.SHA256))
	artifact.MediaType = strings.TrimSpace(artifact.MediaType)
	if !uuidPattern.MatchString(tile.TileID) || artifact.BackendKey != target.DestinationBackendKey ||
		artifact.ObjectKey != tile.ObjectKey || !digestPattern.MatchString(artifact.SHA256) || artifact.Bytes < 1 ||
		artifact.MediaType != "image/jpeg" || artifact.Width != tile.OutputWidth || artifact.Height != tile.OutputHeight ||
		tile.ScaleFactor < 1 || tile.ScaleFactor&(tile.ScaleFactor-1) != 0 || tile.X < 0 || tile.Y < 0 ||
		tile.RegionWidth < 1 || tile.RegionHeight < 1 || tile.OutputWidth < 1 || tile.OutputHeight < 1 {
		return fmt.Errorf("deep zoom tile artifact facts are invalid")
	}
	return nil
}

// lockDeepZoomTileTarget locks the exact precomputed coordinate. An already
// published row need not retain its original coordinate object key because a
// byte-identical cache blob can be shared by multiple coordinates; unfinished
// rows must still hold the worker's deterministic key.
func lockDeepZoomTileTarget(ctx context.Context, transaction pgx.Tx, target DeepZoomPyramidTarget, tile DeepZoomTileTarget) (bool, string, error) {
	var blobID *string
	var objectKey string
	err := transaction.QueryRow(ctx, `
		SELECT tile.blob_id::text, tile.object_key
		FROM carlina.deep_zoom_tiles AS tile
		JOIN carlina.deep_zoom_pyramids AS pyramid
		  ON pyramid.pyramid_id = tile.pyramid_id AND pyramid.revision_id = tile.revision_id
		 AND pyramid.asset_id = tile.asset_id AND pyramid.library_id = tile.library_id
		WHERE tile.tile_id = $1::uuid AND tile.pyramid_id = $2::uuid
		  AND pyramid.revision_id = $3::uuid AND pyramid.asset_id = $4::uuid AND pyramid.library_id = $5::uuid
		  AND tile.scale_factor = $6 AND tile.tile_x = $7 AND tile.tile_y = $8
		  AND tile.region_x = $9 AND tile.region_y = $10 AND tile.region_width = $11 AND tile.region_height = $12
		  AND tile.output_width = $13 AND tile.output_height = $14
		FOR UPDATE OF tile
	`, tile.TileID, target.PyramidID, target.RevisionID, target.AssetID, target.LibraryID,
		tile.ScaleFactor, tile.X, tile.Y, tile.RegionX, tile.RegionY, tile.RegionWidth, tile.RegionHeight,
		tile.OutputWidth, tile.OutputHeight,
	).Scan(&blobID, &objectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", ErrDerivativeTargetStale
	}
	if err != nil {
		return false, "", fmt.Errorf("lock deep zoom tile target: %w", err)
	}
	if blobID != nil {
		return true, objectKey, nil
	}
	if objectKey != tile.ObjectKey {
		return false, "", ErrDerivativeTargetStale
	}
	return false, objectKey, nil
}

func ensureDeepZoomBlob(ctx context.Context, transaction pgx.Tx, libraryID, storeID string, artifact DeepZoomTileArtifact) (string, string, error) {
	var blobID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		VALUES ($1::uuid, $2::uuid, 'cache', $3, $4, $5, 'image/jpeg')
		ON CONFLICT (library_id, store_id, purpose, sha256) DO NOTHING
		RETURNING blob_id::text
	`, libraryID, storeID, artifact.ObjectKey, artifact.SHA256, artifact.Bytes).Scan(&blobID)
	if err == nil {
		return blobID, artifact.ObjectKey, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("create deep zoom cache blob record: %w", err)
	}
	var objectKey, digest, mediaType, state string
	var bytes int64
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, object_key, sha256, byte_length, media_type, state
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND store_id = $2::uuid
		  AND purpose = 'cache' AND sha256 = $3
		FOR KEY SHARE
	`, libraryID, storeID, artifact.SHA256).Scan(&blobID, &objectKey, &digest, &bytes, &mediaType, &state); err != nil {
		return "", "", fmt.Errorf("read existing deep zoom cache blob record: %w", err)
	}
	if digest != artifact.SHA256 || bytes != artifact.Bytes || mediaType != "image/jpeg" || state != "available" {
		return "", "", ErrConfigurationConflict
	}
	return blobID, objectKey, nil
}

func validateDeepZoomTilePublicationReplay(ctx context.Context, transaction pgx.Tx, target DeepZoomPyramidTarget, tile DeepZoomTileTarget, artifact DeepZoomTileArtifact) (string, error) {
	var objectKey, digest, mediaType string
	var bytes int64
	var width, height int
	err := transaction.QueryRow(ctx, `
		SELECT blob.object_key, blob.sha256, blob.byte_length, blob.media_type,
			tile.output_width, tile.output_height
		FROM carlina.deep_zoom_tiles AS tile
		JOIN carlina.blobs AS blob ON blob.blob_id = tile.blob_id AND blob.library_id = tile.library_id
		WHERE tile.tile_id = $1::uuid AND tile.pyramid_id = $2::uuid
		  AND tile.scale_factor = $3 AND tile.tile_x = $4 AND tile.tile_y = $5
		  AND tile.region_x = $6 AND tile.region_y = $7 AND tile.region_width = $8 AND tile.region_height = $9
		  AND tile.output_width = $10 AND tile.output_height = $11 AND tile.blob_id IS NOT NULL
	`, tile.TileID, target.PyramidID, tile.ScaleFactor, tile.X, tile.Y,
		tile.RegionX, tile.RegionY, tile.RegionWidth, tile.RegionHeight, tile.OutputWidth, tile.OutputHeight,
	).Scan(&objectKey, &digest, &bytes, &mediaType, &width, &height)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrDerivativeTargetStale
	}
	if err != nil {
		return "", fmt.Errorf("read deep zoom tile publication replay: %w", err)
	}
	if objectKey == "" || digest != strings.ToLower(strings.TrimSpace(artifact.SHA256)) || bytes != artifact.Bytes ||
		mediaType != "image/jpeg" || width != artifact.Width || height != artifact.Height {
		return "", ErrConfigurationConflict
	}
	return objectKey, nil
}

// CompleteDeepZoomPyramid succeeds the parent only when every precreated
// coordinate has a cache blob and all current authority witnesses still hold.
func (repository *Repository) CompleteDeepZoomPyramid(ctx context.Context, lease jobs.Lease, target DeepZoomPyramidTarget) (jobs.Job, error) {
	if err := validateDeepZoomTargetShape(target, lease); err != nil {
		return jobs.Job{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin deep zoom pyramid completion: %w", err)
	}
	defer rollback(transaction)
	if err := repository.checkMediaRuntime(ctx, transaction); err != nil {
		return jobs.Job{}, err
	}
	if _, err := repository.validateDeepZoomPyramidCurrentness(ctx, transaction, lease, target, true); err != nil {
		return jobs.Job{}, err
	}
	var targetCount, storedCount, readyCount int
	err = transaction.QueryRow(ctx, `
		SELECT pyramid.tile_count,
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id),
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id AND tile.blob_id IS NOT NULL)
		FROM carlina.deep_zoom_pyramids AS pyramid
		WHERE pyramid.pyramid_id = $1::uuid AND pyramid.job_id = $2::uuid
		FOR UPDATE OF pyramid
	`, target.PyramidID, lease.JobID).Scan(&targetCount, &storedCount, &readyCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("check deep zoom pyramid completion: %w", err)
	}
	if targetCount != target.TotalTiles || storedCount != targetCount || readyCount != targetCount {
		return jobs.Job{}, ErrConfigurationConflict
	}
	result, err := json.Marshal(map[string]any{
		"pyramid_id": target.PyramidID, "revision_id": target.RevisionID, "tile_count": targetCount,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("encode deep zoom pyramid result: %w", err)
	}
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: result})
	if err != nil {
		return jobs.Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit deep zoom pyramid completion: %w", err)
	}
	return job, nil
}

// FailDeepZoomPyramid uses the queue's fenced retry/cancellation semantics.
// Published tiles remain durable, so a recovered lease resumes only missing
// coordinates and a terminal prepare creates an isolated next generation.
func (repository *Repository) FailDeepZoomPyramid(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	return repository.FailDerivative(ctx, lease, failure)
}
