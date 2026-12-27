package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	deepZoomJobKind      = "media.deep_zoom_pyramid"
	deepZoomJobPriority  = int16(950)
	deepZoomMaxAttempts  = int16(5)
	deepZoomAdvisorySeed = int64(0x446565705a6f6f6d)
)

// DeepZoomInfo is the safe, authenticated IIIF Image API 3 Level 0
// descriptor. It deliberately excludes a storage key, job identity, source
// information, render configuration beyond the public fixed profile, and any
// URI whose authority could be confused with a public-share capability.
type DeepZoomInfo struct {
	Context          string             `json:"@context"`
	Protocol         string             `json:"protocol"`
	Type             string             `json:"type"`
	Profile          string             `json:"profile"`
	ID               string             `json:"id,omitempty"`
	AssetID          string             `json:"asset_id"`
	RevisionID       string             `json:"revision_id"`
	Width            int                `json:"width"`
	Height           int                `json:"height"`
	Tiles            []DeepZoomTileInfo `json:"tiles"`
	PreferredFormats []string           `json:"preferredFormats"`
	State            string             `json:"state"`
	TilesTotal       int                `json:"tiles_total"`
	TilesReady       int                `json:"tiles_ready"`
	Created          bool               `json:"created,omitempty"`
}

// DeepZoomTileInfo is the one fixed 512px, no-overlap tile description. Its
// scale factors are a public representation fact rather than a storage plan.
type DeepZoomTileInfo struct {
	Width        int   `json:"width"`
	ScaleFactors []int `json:"scaleFactors"`
}

// DeepZoomPyramidTarget is the closed worker input for one claimed deep-zoom
// job. Every source/destination fact is revalidated against the current asset
// revision and source authority before native decoding starts. Tiles contains
// only durable rows that still need publication.
type DeepZoomPyramidTarget struct {
	JobID                 string
	PyramidID             string
	RevisionID            string
	AssetID               string
	LibraryID             string
	SourceBlobID          string
	SourceBackendKey      string
	SourceObjectKey       string
	SourceSHA256          string
	SourceBytes           int64
	SourceWidth           int
	SourceHeight          int
	SourceFormat          imageformat.Format
	DestinationBackendKey string
	MemoryEstimateBytes   int64
	Generation            int
	Plan                  media.DeepZoomPlan
	TotalTiles            int
	CompletedTiles        int
	Tiles                 []DeepZoomTileTarget
}

// DeepZoomTileTarget names one exact missing coordinate and its server-owned
// storage key. Workers may not choose an alternate IIIF transform or object
// namespace.
type DeepZoomTileTarget struct {
	TileID       string
	ScaleFactor  int
	X            int
	Y            int
	RegionX      int
	RegionY      int
	RegionWidth  int
	RegionHeight int
	OutputWidth  int
	OutputHeight int
	ObjectKey    string
}

// DeepZoomTileArtifact is a deliberately narrow verified JPEG publication.
// The media worker stages and commits bytes before this catalog method binds
// the exact immutable object to a precomputed tile row.
type DeepZoomTileArtifact struct {
	BackendKey string
	ObjectKey  string
	SHA256     string
	Bytes      int64
	MediaType  string
	Width      int
	Height     int
}

// DeepZoomTilePublication is the closed result of attaching one tile. The
// worker must retain this exact object key and delete its just-committed
// candidate when it differs: cache blobs are content-addressed per library and
// store, so byte-identical tiles safely share the first durable object.
type DeepZoomTilePublication struct {
	RetainedObjectKey string
}

type deepZoomPreparation struct {
	RevisionID            string
	AssetID               string
	LibraryID             string
	SourceBlobID          string
	SourceSHA256          string
	SourceBackendKey      string
	SourceObjectKey       string
	SourceBytes           int64
	SourceWidth           int
	SourceHeight          int
	SourceFilename        string
	SourceMediaType       string
	DestinationBackendKey string
}

type deepZoomPyramidState struct {
	PyramidID       string
	RevisionID      string
	AssetID         string
	LibraryID       string
	SourceBlobID    string
	SourceSHA256    string
	Width           int
	Height          int
	MaximumScale    int
	TileCount       int
	MemoryMiB       int
	Generation      int
	JobID           string
	JobState        string
	EvictionState   string
	ReadyTileCount  int
	StoredTileCount int
}

// PrepareDeepZoom schedules one fixed pyramid for the asset's current ready
// revision, or returns its live/ready predecessor. A terminal incomplete
// predecessor is superseded in the next generation; partial work is resumed
// by normal queue retry before a terminal state is reached.
func (catalog *BrowserCatalog) PrepareDeepZoom(ctx context.Context, userID, assetID string) (DeepZoomInfo, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return DeepZoomInfo{}, ErrNotFound
	}
	transaction, err := catalog.pool.Begin(ctx)
	if err != nil {
		return DeepZoomInfo{}, fmt.Errorf("begin deep zoom preparation: %w", err)
	}
	defer rollback(transaction)

	// This preliminary, un-locked lookup establishes only the advisory key and
	// reveals no fact to an unauthorized caller. The locked preparation query
	// below rechecks every currentness and authority witness before scheduling.
	var revisionID, libraryID string
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, asset.library_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active' AND revision.state = 'ready'
		  AND `+access.CurrentAssetSourceVisibilitySQL,
		assetID, userID,
	).Scan(&revisionID, &libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomInfo{}, ErrNotFound
	}
	if err != nil {
		return DeepZoomInfo{}, fmt.Errorf("identify deep zoom revision: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, "media.deep_zoom_pyramid:"+revisionID, deepZoomAdvisorySeed); err != nil {
		return DeepZoomInfo{}, fmt.Errorf("lock deep zoom identity: %w", err)
	}
	// The source binding must be the first mutable catalog witness locked after
	// the advisory identity, before pyramid/job/tile or revision/store rows.
	bindingKind, err := access.LockDerivativeSourceBinding(ctx, transaction, assetID, libraryID)
	if err != nil {
		return DeepZoomInfo{}, err
	}
	previous, previousFound, err := loadLatestDeepZoomPyramid(ctx, transaction, revisionID)
	if err != nil {
		return DeepZoomInfo{}, err
	}
	preparation, err := loadDeepZoomPreparation(ctx, transaction, userID, assetID, revisionID)
	if err != nil {
		return DeepZoomInfo{}, err
	}
	if err := access.LockCurrentAssetSourceAuthority(ctx, transaction, preparation.AssetID, preparation.LibraryID, bindingKind); err != nil {
		return DeepZoomInfo{}, err
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, transaction, preparation.AssetID, preparation.LibraryID); err != nil {
		return DeepZoomInfo{}, err
	}
	plan, err := PlanDeepZoom(preparation.SourceWidth, preparation.SourceHeight)
	if err != nil {
		return DeepZoomInfo{}, err
	}
	if !media.SupportsDeepZoomDimensions(preparation.SourceWidth, preparation.SourceHeight) {
		return DeepZoomInfo{}, ErrUnsupportedDeepZoom
	}
	workerPlan, err := media.DeepZoomPlanForDimensions(preparation.SourceWidth, preparation.SourceHeight)
	if err != nil || !deepZoomMediaPlanMatchesCatalogPlan(plan, workerPlan) {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	memoryBytes, memoryMiB, err := deepZoomMemoryEstimate(preparation.SourceWidth, preparation.SourceHeight)
	if err != nil {
		return DeepZoomInfo{}, err
	}

	generation := 1
	if previousFound {
		if err := validateStoredDeepZoomPyramid(previous, preparation, plan, memoryMiB); err != nil {
			return DeepZoomInfo{}, err
		}
		switch previous.JobState {
		case string(jobs.StateQueued), string(jobs.StateWaiting), string(jobs.StateRunning):
			if previous.EvictionState != "" && previous.EvictionState != "completed" {
				return DeepZoomInfo{}, ErrDeepZoomReclaimBusy
			}
			info, err := deepZoomInfoFromPyramid(previous, plan)
			if err != nil {
				return DeepZoomInfo{}, err
			}
			if err := transaction.Commit(ctx); err != nil {
				return DeepZoomInfo{}, fmt.Errorf("commit reused deep zoom preparation: %w", err)
			}
			return info, nil
		case string(jobs.StateSucceeded):
			if previous.EvictionState == "completed" {
				generation = previous.Generation + 1
				break
			}
			if previous.EvictionState != "" {
				return DeepZoomInfo{}, ErrDeepZoomReclaimBusy
			}
			if previous.ReadyTileCount != previous.TileCount || previous.StoredTileCount != previous.TileCount {
				return DeepZoomInfo{}, ErrConfigurationConflict
			}
			info, err := deepZoomInfoFromPyramid(previous, plan)
			if err != nil {
				return DeepZoomInfo{}, err
			}
			if err := transaction.Commit(ctx); err != nil {
				return DeepZoomInfo{}, fmt.Errorf("commit reused ready deep zoom: %w", err)
			}
			return info, nil
		case string(jobs.StateCancelled), string(jobs.StateDead):
			generation = previous.Generation + 1
		default:
			return DeepZoomInfo{}, ErrConfigurationConflict
		}
	}

	var pyramidID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&pyramidID); err != nil {
		return DeepZoomInfo{}, fmt.Errorf("allocate deep zoom pyramid identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"pyramid_id": pyramidID})
	if err != nil {
		return DeepZoomInfo{}, fmt.Errorf("encode deep zoom job payload: %w", err)
	}
	job, err := catalog.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: deepZoomJobKind, Payload: payload, Priority: deepZoomJobPriority,
		IdempotencyKey: "media.deep_zoom_pyramid:" + preparation.RevisionID + ":" + fmt.Sprint(generation),
		MaxAttempts:    deepZoomMaxAttempts,
	})
	if err != nil {
		return DeepZoomInfo{}, fmt.Errorf("enqueue deep zoom job: %w", err)
	}
	if !job.Created {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.deep_zoom_pyramids (
			pyramid_id, revision_id, asset_id, library_id, source_blob_id, source_sha256,
			representation_contract, render_contract, tile_size, tile_overlap,
			width, height, maximum_scale_factor, tile_count, memory_mib, generation, job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6,
			$7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17::uuid)
	`, pyramidID, preparation.RevisionID, preparation.AssetID, preparation.LibraryID,
		preparation.SourceBlobID, preparation.SourceSHA256, DeepZoomRepresentationContract, DeepZoomRenderContract,
		DeepZoomTileSize, DeepZoomTileOverlap, plan.Width, plan.Height, plan.MaximumScale, len(plan.Tiles), memoryMiB,
		generation, job.Job.ID,
	); err != nil {
		return DeepZoomInfo{}, fmt.Errorf("create deep zoom pyramid: %w", err)
	}
	for _, tile := range plan.Tiles {
		objectKey, err := storage.DeepZoomTileObjectKey(preparation.LibraryID, pyramidID, generation, tile.ScaleFactor, tile.X, tile.Y)
		if err != nil {
			return DeepZoomInfo{}, fmt.Errorf("build deep zoom tile object key: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.deep_zoom_tiles (
				pyramid_id, revision_id, asset_id, library_id, scale_factor, tile_x, tile_y,
				region_x, region_y, region_width, region_height, output_width, output_height, object_key
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7,
				$8, $9, $10, $11, $12, $13, $14)
		`, pyramidID, preparation.RevisionID, preparation.AssetID, preparation.LibraryID,
			tile.ScaleFactor, tile.X, tile.Y, tile.RegionX, tile.RegionY, tile.RegionWidth,
			tile.RegionHeight, tile.OutputWidth, tile.OutputHeight, objectKey,
		); err != nil {
			return DeepZoomInfo{}, fmt.Errorf("create deep zoom tile coordinate: %w", err)
		}
	}
	state := deepZoomPyramidState{
		PyramidID: pyramidID, RevisionID: preparation.RevisionID, AssetID: preparation.AssetID,
		LibraryID: preparation.LibraryID, SourceBlobID: preparation.SourceBlobID, SourceSHA256: preparation.SourceSHA256,
		Width: plan.Width, Height: plan.Height, MaximumScale: plan.MaximumScale, TileCount: len(plan.Tiles),
		MemoryMiB: memoryMiB, Generation: generation, JobID: job.Job.ID, JobState: string(jobs.StateQueued),
		StoredTileCount: len(plan.Tiles),
	}
	info, err := deepZoomInfoFromPyramid(state, plan)
	if err != nil {
		return DeepZoomInfo{}, err
	}
	info.Created = true
	if err := transaction.Commit(ctx); err != nil {
		return DeepZoomInfo{}, fmt.Errorf("commit deep zoom preparation: %w", err)
	}
	_ = memoryBytes // validates the same estimate stored in worker targets.
	return info, nil
}

func deepZoomMemoryEstimate(width, height int) (int64, int, error) {
	estimate, err := media.EstimateDerivativeDecodeMemory(width, height)
	if err != nil || estimate < 1 || estimate > math.MaxInt64-(1<<20)+1 {
		return 0, 0, ErrUnsupportedDeepZoom
	}
	mib := (estimate + (1 << 20) - 1) / (1 << 20)
	if mib < 1 || mib > math.MaxInt {
		return 0, 0, ErrUnsupportedDeepZoom
	}
	return estimate, int(mib), nil
}

func loadDeepZoomPreparation(ctx context.Context, transaction pgx.Tx, userID, assetID, revisionID string) (deepZoomPreparation, error) {
	var preparation deepZoomPreparation
	err := transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, asset.asset_id::text, asset.library_id::text,
			revision.blob_id::text, revision.sha256, source_store.backend_key, current_revision_blob.object_key,
			revision.byte_length, revision.width, revision.height, revision.source_filename, revision.media_type,
			destination_store.backend_key
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = current_revision_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND revision.revision_id = $3::uuid
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND asset.current_revision_id = revision.revision_id
		  AND current_revision_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
		  AND destination_store.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		FOR SHARE OF revision, asset, current_revision_blob, source_store, library, destination_store, membership, gallery_user
	`, assetID, userID, revisionID).Scan(
		&preparation.RevisionID, &preparation.AssetID, &preparation.LibraryID,
		&preparation.SourceBlobID, &preparation.SourceSHA256, &preparation.SourceBackendKey,
		&preparation.SourceObjectKey, &preparation.SourceBytes, &preparation.SourceWidth,
		&preparation.SourceHeight, &preparation.SourceFilename, &preparation.SourceMediaType,
		&preparation.DestinationBackendKey,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return deepZoomPreparation{}, ErrNotFound
	}
	if err != nil {
		return deepZoomPreparation{}, fmt.Errorf("load deep zoom preparation: %w", err)
	}
	if preparation.SourceWidth < 1 || preparation.SourceHeight < 1 || preparation.SourceBytes < 1 ||
		!digestPattern.MatchString(preparation.SourceSHA256) {
		return deepZoomPreparation{}, ErrConfigurationConflict
	}
	return preparation, nil
}

func loadLatestDeepZoomPyramid(ctx context.Context, transaction pgx.Tx, revisionID string) (deepZoomPyramidState, bool, error) {
	var state deepZoomPyramidState
	err := transaction.QueryRow(ctx, `
		SELECT pyramid.pyramid_id::text, pyramid.revision_id::text, pyramid.asset_id::text, pyramid.library_id::text,
			pyramid.source_blob_id::text, pyramid.source_sha256, pyramid.width, pyramid.height,
			pyramid.maximum_scale_factor, pyramid.tile_count, pyramid.memory_mib, pyramid.generation,
			pyramid.job_id::text, job.state, COALESCE(eviction.state, ''),
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id AND tile.blob_id IS NOT NULL),
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id)
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		LEFT JOIN carlina.deep_zoom_evictions AS eviction ON eviction.pyramid_id = pyramid.pyramid_id
		WHERE pyramid.revision_id = $1::uuid
		ORDER BY pyramid.generation DESC
		LIMIT 1
		FOR UPDATE OF pyramid, job
	`, revisionID).Scan(
		&state.PyramidID, &state.RevisionID, &state.AssetID, &state.LibraryID,
		&state.SourceBlobID, &state.SourceSHA256, &state.Width, &state.Height,
		&state.MaximumScale, &state.TileCount, &state.MemoryMiB, &state.Generation,
		&state.JobID, &state.JobState, &state.EvictionState, &state.ReadyTileCount, &state.StoredTileCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return deepZoomPyramidState{}, false, nil
	}
	if err != nil {
		return deepZoomPyramidState{}, false, fmt.Errorf("read latest deep zoom pyramid: %w", err)
	}
	return state, true, nil
}

func validateStoredDeepZoomPyramid(state deepZoomPyramidState, preparation deepZoomPreparation, plan DeepZoomPlan, memoryMiB int) error {
	if state.RevisionID != preparation.RevisionID || state.AssetID != preparation.AssetID || state.LibraryID != preparation.LibraryID ||
		state.SourceBlobID != preparation.SourceBlobID || state.SourceSHA256 != preparation.SourceSHA256 ||
		state.Width != plan.Width || state.Height != plan.Height || state.MaximumScale != plan.MaximumScale ||
		state.TileCount != len(plan.Tiles) ||
		(state.StoredTileCount != state.TileCount && !(state.EvictionState == "completed" && state.StoredTileCount == 0)) ||
		state.MemoryMiB != memoryMiB ||
		state.Generation < 1 || state.TileCount < 1 || state.TileCount > maximumDeepZoomTiles {
		return ErrConfigurationConflict
	}
	return nil
}

func deepZoomInfoFromPyramid(state deepZoomPyramidState, plan DeepZoomPlan) (DeepZoomInfo, error) {
	if state.TileCount != len(plan.Tiles) || state.ReadyTileCount < 0 || state.ReadyTileCount > state.TileCount ||
		state.StoredTileCount != state.TileCount {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	status, ok := deepZoomPublicState(state.JobState, state.ReadyTileCount, state.TileCount)
	if !ok {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	return DeepZoomInfo{
		Context: "http://iiif.io/api/image/3/context.json", Protocol: "http://iiif.io/api/image", Type: "ImageService3", Profile: "level0",
		AssetID: state.AssetID, RevisionID: state.RevisionID, Width: plan.Width, Height: plan.Height,
		Tiles:            []DeepZoomTileInfo{{Width: DeepZoomTileSize, ScaleFactors: append([]int(nil), plan.ScaleFactors...)}},
		PreferredFormats: []string{"jpg"}, State: status, TilesTotal: state.TileCount, TilesReady: state.ReadyTileCount,
	}, nil
}

func deepZoomPublicState(jobState string, ready, total int) (string, bool) {
	switch jobState {
	case string(jobs.StateQueued), string(jobs.StateWaiting):
		return "queued", ready < total
	case string(jobs.StateRunning):
		return "processing", ready < total
	case string(jobs.StateSucceeded):
		return "ready", ready == total
	case string(jobs.StateCancelled):
		return "cancelled", ready < total
	case string(jobs.StateDead):
		return "failed", ready < total
	default:
		return "", false
	}
}

// DeepZoomInfo returns the current authority-checked descriptor only for a
// prepared pyramid. No unprepared/probing response is exposed, so callers
// cannot use this route to distinguish non-membership from asset existence.
func (catalog *BrowserCatalog) DeepZoomInfo(ctx context.Context, userID, assetID string) (DeepZoomInfo, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return DeepZoomInfo{}, ErrNotFound
	}
	var state deepZoomPyramidState
	err := catalog.pool.QueryRow(ctx, `
		SELECT pyramid.pyramid_id::text, pyramid.revision_id::text, pyramid.asset_id::text, pyramid.library_id::text,
			pyramid.source_blob_id::text, pyramid.source_sha256, pyramid.width, pyramid.height,
			pyramid.maximum_scale_factor, pyramid.tile_count, pyramid.memory_mib, pyramid.generation,
			pyramid.job_id::text, job.state,
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id AND tile.blob_id IS NOT NULL),
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles AS tile WHERE tile.pyramid_id = pyramid.pyramid_id)
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = pyramid.revision_id AND revision.asset_id = pyramid.asset_id
		 AND revision.library_id = pyramid.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = pyramid.asset_id AND asset.library_id = pyramid.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = pyramid.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE pyramid.asset_id = $1::uuid AND pyramid.revision_id = asset.current_revision_id
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.deep_zoom_evictions AS eviction
			WHERE eviction.pyramid_id = pyramid.pyramid_id
		  )
		ORDER BY pyramid.generation DESC
		LIMIT 1
		FOR SHARE OF pyramid, job, revision, asset, current_revision_blob, membership, gallery_user
	`, assetID, userID).Scan(
		&state.PyramidID, &state.RevisionID, &state.AssetID, &state.LibraryID,
		&state.SourceBlobID, &state.SourceSHA256, &state.Width, &state.Height,
		&state.MaximumScale, &state.TileCount, &state.MemoryMiB, &state.Generation,
		&state.JobID, &state.JobState, &state.ReadyTileCount, &state.StoredTileCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomInfo{}, ErrNotFound
	}
	if err != nil {
		return DeepZoomInfo{}, fmt.Errorf("load deep zoom info: %w", err)
	}
	plan, err := PlanDeepZoom(state.Width, state.Height)
	if err != nil {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	if state.MaximumScale != plan.MaximumScale || state.TileCount != len(plan.Tiles) || state.MemoryMiB < 1 {
		return DeepZoomInfo{}, ErrConfigurationConflict
	}
	return deepZoomInfoFromPyramid(state, plan)
}

// OpenDeepZoomTile opens only a ready, precomputed exact coordinate under the
// asset's current revision and live source authority. Pending coordinates are
// deliberately indistinguishable from an absent object.
func (catalog *BrowserCatalog) OpenDeepZoomTile(ctx context.Context, userID, assetID string, request DeepZoomIIIFRequest) (Delivery, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return Delivery{}, ErrNotFound
	}
	if request.Max {
		if !request.Full || request.RegionX != 0 || request.RegionY != 0 || request.RegionWidth != 0 || request.RegionHeight != 0 ||
			request.OutputWidth != 0 || request.OutputHeight != 0 {
			return Delivery{}, ErrNotFound
		}
	} else if request.OutputWidth < 1 || request.OutputHeight < 1 {
		return Delivery{}, ErrNotFound
	}
	if !request.Full && (request.RegionWidth < 1 || request.RegionHeight < 1) {
		return Delivery{}, ErrNotFound
	}
	if request.Full && (request.RegionX != 0 || request.RegionY != 0 || request.RegionWidth != 0 || request.RegionHeight != 0) {
		return Delivery{}, ErrNotFound
	}
	return catalog.openAuthorized(ctx, ByteRange{}, false, `
		SELECT tile_store.backend_key, tile_blob.object_key, tile_blob.sha256, tile_blob.byte_length,
			tile_blob.media_type, ''
		FROM carlina.deep_zoom_tiles AS tile
		JOIN carlina.deep_zoom_pyramids AS pyramid
		  ON pyramid.pyramid_id = tile.pyramid_id AND pyramid.revision_id = tile.revision_id
		 AND pyramid.asset_id = tile.asset_id AND pyramid.library_id = tile.library_id
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = pyramid.revision_id AND revision.asset_id = pyramid.asset_id
		 AND revision.library_id = pyramid.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = pyramid.asset_id AND asset.library_id = pyramid.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.blobs AS tile_blob
		  ON tile_blob.blob_id = tile.blob_id AND tile_blob.library_id = tile.library_id
		JOIN carlina.stores AS tile_store ON tile_store.store_id = tile_blob.store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = pyramid.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE pyramid.asset_id = $1::uuid AND pyramid.revision_id = asset.current_revision_id
		  AND pyramid.representation_contract = 'iiif3-jpeg-v1' AND pyramid.render_contract = 'libvips-v1'
		  AND pyramid.tile_size = 512 AND pyramid.tile_overlap = 0
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND job.queue = 'media' AND job.kind = 'media.deep_zoom_pyramid' AND job.state = 'succeeded'
		  AND (
			($4::boolean AND tile.region_x = 0 AND tile.region_y = 0
			 AND tile.region_width = pyramid.width AND tile.region_height = pyramid.height
			 AND tile.output_width = pyramid.width AND tile.output_height = pyramid.height)
			OR (NOT $4::boolean AND (
				($3::boolean AND tile.region_x = 0 AND tile.region_y = 0
				 AND tile.region_width = pyramid.width AND tile.region_height = pyramid.height)
				OR (NOT $3::boolean AND tile.region_x = $5 AND tile.region_y = $6
				 AND tile.region_width = $7 AND tile.region_height = $8)
			) AND tile.output_width = $9 AND tile.output_height = $10)
		  )
		  AND tile.object_key = tile_blob.object_key
		  AND tile_blob.purpose = 'cache' AND tile_blob.state = 'available' AND tile_blob.media_type = 'image/jpeg'
		  AND tile_store.state IN ('active', 'read_only')
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.deep_zoom_evictions AS eviction
			WHERE eviction.pyramid_id = pyramid.pyramid_id
		  )
		FOR SHARE OF tile, pyramid, job, revision, asset, current_revision_blob, tile_blob,
			tile_store, membership, gallery_user
	`, assetID, userID, request.Full, request.Max, request.RegionX, request.RegionY, request.RegionWidth, request.RegionHeight, request.OutputWidth, request.OutputHeight)
}
