package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	deepZoomReclaimJobKind     = "media.deep_zoom_reclaim"
	deepZoomReclaimJobPriority = int16(950)
	deepZoomReclaimMaxAttempts = int16(5)
	deepZoomReclaimBatchSize   = 128
)

var (
	// ErrDeepZoomReclaimBusy means an eligible pyramid is still generating or
	// an earlier reclamation checkpoint owns this asset.
	ErrDeepZoomReclaimBusy = errors.New("deep zoom cache reclamation is busy")
	// ErrDeepZoomReclaimUnavailable deliberately covers only operational
	// unavailability. It never exposes a backend key or object identity.
	ErrDeepZoomReclaimUnavailable = errors.New("deep zoom cache reclamation is unavailable")
)

// DeepZoomReclaimResult is the closed browser projection of an asset-scoped
// reclamation request. It intentionally carries neither a pyramid nor a job
// identity: neither is a browser authority or a stable public resource.
type DeepZoomReclaimResult struct {
	State string `json:"state"`
}

type deepZoomReclaimPayload struct {
	EvictionID string `json:"eviction_id"`
}

// DeepZoomReclaimAction is the worker's one bounded step. ObjectKey comes
// from the retained blob row, never from a tile coordinate or a computed key.
type DeepZoomReclaimAction struct {
	EvictionID string
	Delete     bool
	BackendKey string
	ObjectKey  string
	Completed  bool
	Continue   bool
}

// ReclaimDeepZoomCache schedules one bounded page of currently eligible,
// private pyramids for one asset. A running generation is never cancelled or
// reinterpreted as reclaimable work. The request is asset-scoped; callers
// cannot name a historical pyramid or storage object.
func (catalog *BrowserCatalog) ReclaimDeepZoomCache(ctx context.Context, userID, assetID string) (DeepZoomReclaimResult, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return DeepZoomReclaimResult{}, ErrNotFound
	}
	transaction, err := catalog.pool.Begin(ctx)
	if err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("begin deep zoom cache reclamation: %w", err)
	}
	defer rollback(transaction)

	var revisionID, libraryID string
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, asset.library_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL,
		assetID, userID).Scan(&revisionID, &libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomReclaimResult{}, ErrNotFound
	}
	if err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("authorize deep zoom cache reclamation: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, "media.deep_zoom_pyramid:"+revisionID, deepZoomAdvisorySeed); err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("lock deep zoom reclamation identity: %w", err)
	}
	// The mutable source binding is the first locked catalog witness after the
	// deep-zoom identity. The authorization/source facts are rechecked below,
	// after the eviction/pyramid/job rows are locked in publication order.
	bindingKind, err := lockDerivativeSourceBinding(ctx, transaction, assetID, libraryID)
	if err != nil {
		return DeepZoomReclaimResult{}, err
	}

	var active bool
	err = transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.deep_zoom_evictions AS eviction
			JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
			WHERE eviction.asset_id = $1::uuid
			  AND eviction.state IN ('queued', 'deleting')
			  AND job.state NOT IN ('cancelled', 'dead')
		)
	`, assetID).Scan(&active)
	if err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("check deep zoom reclamation checkpoint: %w", err)
	}
	if active {
		return DeepZoomReclaimResult{}, ErrDeepZoomReclaimBusy
	}

	var currentState string
	err = transaction.QueryRow(ctx, `
		SELECT job.state
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		WHERE pyramid.asset_id = $1::uuid AND pyramid.revision_id = $2::uuid
		ORDER BY pyramid.generation DESC
		LIMIT 1
		FOR UPDATE OF pyramid, job
	`, assetID, revisionID).Scan(&currentState)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomReclaimResult{}, fmt.Errorf("load current deep zoom generation: %w", err)
	}
	if currentState == string(jobs.StateQueued) || currentState == string(jobs.StateWaiting) || currentState == string(jobs.StateRunning) {
		return DeepZoomReclaimResult{}, ErrDeepZoomReclaimBusy
	}
	resumable, err := listResumableDeepZoomReclaims(ctx, transaction, assetID)
	if err != nil {
		return DeepZoomReclaimResult{}, err
	}

	rows, err := transaction.Query(ctx, `
		SELECT pyramid.pyramid_id::text, pyramid.revision_id::text, pyramid.asset_id::text, pyramid.library_id::text
		FROM carlina.deep_zoom_pyramids AS pyramid
		JOIN carlina.jobs AS job ON job.job_id = pyramid.job_id
		LEFT JOIN carlina.deep_zoom_evictions AS eviction ON eviction.pyramid_id = pyramid.pyramid_id
		WHERE pyramid.asset_id = $1::uuid
		  AND eviction.eviction_id IS NULL
		  AND job.state IN ('succeeded', 'cancelled', 'dead')
		  AND (
			pyramid.revision_id <> $2::uuid
			OR job.state IN ('cancelled', 'dead')
			OR NOT EXISTS (
				SELECT 1
				FROM carlina.deep_zoom_tiles AS tile
				WHERE tile.pyramid_id = pyramid.pyramid_id AND tile.blob_id IS NULL
			)
		  )
		ORDER BY pyramid.revision_id, pyramid.generation, pyramid.pyramid_id
		LIMIT 32
		FOR UPDATE OF pyramid, job
	`, assetID, revisionID)
	if err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("list reclaimable deep zoom pyramids: %w", err)
	}
	defer rows.Close()
	type candidate struct{ pyramidID, revisionID, assetID, libraryID string }
	candidates := make([]candidate, 0, 4)
	for rows.Next() {
		var value candidate
		if err := rows.Scan(&value.pyramidID, &value.revisionID, &value.assetID, &value.libraryID); err != nil {
			return DeepZoomReclaimResult{}, fmt.Errorf("scan reclaimable deep zoom pyramid: %w", err)
		}
		candidates = append(candidates, value)
	}
	if err := rows.Err(); err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("iterate reclaimable deep zoom pyramids: %w", err)
	}
	// The un-locked identity lookup above established only the advisory key.
	// Recheck authorization/currentness after the pyramid locks, before any job
	// or eviction can be created. A changed current revision takes the closed
	// busy path so this request cannot jump to a different asset generation.
	var lockedRevisionID, lockedLibraryID string
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, asset.library_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		FOR SHARE OF asset, revision, current_revision_blob, membership, gallery_user
	`, assetID, userID).Scan(&lockedRevisionID, &lockedLibraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomReclaimResult{}, ErrNotFound
	}
	if err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("recheck deep zoom cache reclamation access: %w", err)
	}
	if lockedRevisionID != revisionID || lockedLibraryID != libraryID {
		return DeepZoomReclaimResult{}, ErrDeepZoomReclaimBusy
	}
	if err := lockCurrentAssetSourceAuthority(ctx, transaction, assetID, libraryID, bindingKind); err != nil {
		return DeepZoomReclaimResult{}, err
	}
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, assetID, libraryID); err != nil {
		return DeepZoomReclaimResult{}, err
	}
	if err := resumeDeepZoomReclaims(ctx, transaction, resumable); err != nil {
		return DeepZoomReclaimResult{}, err
	}
	if len(candidates) == 0 && len(resumable) == 0 {
		if err := transaction.Commit(ctx); err != nil {
			return DeepZoomReclaimResult{}, fmt.Errorf("commit unchanged deep zoom reclamation: %w", err)
		}
		return DeepZoomReclaimResult{State: "unchanged"}, nil
	}
	for _, value := range candidates {
		// The current-revision advisory lock closes the only concurrent prepare
		// path. Historical pyramids cannot be newly prepared, so taking another
		// identity lock after their row lock would invert publication's order.
		var evictionID string
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&evictionID); err != nil {
			return DeepZoomReclaimResult{}, fmt.Errorf("allocate deep zoom eviction identity: %w", err)
		}
		payload, err := json.Marshal(deepZoomReclaimPayload{EvictionID: evictionID})
		if err != nil {
			return DeepZoomReclaimResult{}, fmt.Errorf("encode deep zoom reclaim job payload: %w", err)
		}
		job, err := catalog.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: "media", Kind: deepZoomReclaimJobKind, Payload: payload, Priority: deepZoomReclaimJobPriority,
			IdempotencyKey: "media.deep_zoom_reclaim:" + value.pyramidID, MaxAttempts: deepZoomReclaimMaxAttempts,
		})
		if err != nil || !job.Created {
			if err == nil {
				err = ErrConfigurationConflict
			}
			return DeepZoomReclaimResult{}, fmt.Errorf("enqueue deep zoom reclaim job: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.deep_zoom_evictions (
				eviction_id, pyramid_id, revision_id, asset_id, library_id, job_id
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid)
		`, evictionID, value.pyramidID, value.revisionID, value.assetID, value.libraryID, job.Job.ID); err != nil {
			return DeepZoomReclaimResult{}, fmt.Errorf("create deep zoom eviction checkpoint: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return DeepZoomReclaimResult{}, fmt.Errorf("commit deep zoom cache reclamation: %w", err)
	}
	return DeepZoomReclaimResult{State: "queued"}, nil
}

type deepZoomResumableReclaim struct {
	evictionID string
	jobID      string
}

// listResumableDeepZoomReclaims selects checkpoints whose durable job is
// terminal after either retry exhaustion or cancellation. The caller already
// owns the source-binding lock; this takes the eviction/pyramid/job rows in
// the same position as a new reclamation before authority is rechecked.
func listResumableDeepZoomReclaims(ctx context.Context, transaction pgx.Tx, assetID string) ([]deepZoomResumableReclaim, error) {
	rows, err := transaction.Query(ctx, `
		SELECT eviction.eviction_id::text, eviction.job_id::text
		FROM carlina.deep_zoom_evictions AS eviction
		JOIN carlina.deep_zoom_pyramids AS pyramid
		  ON pyramid.pyramid_id = eviction.pyramid_id AND pyramid.revision_id = eviction.revision_id
		 AND pyramid.asset_id = eviction.asset_id AND pyramid.library_id = eviction.library_id
		JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
		WHERE eviction.asset_id = $1::uuid
		  AND eviction.state IN ('queued', 'deleting', 'failed')
		  AND job.state IN ('cancelled', 'dead')
		  AND job.queue = 'media' AND job.kind = 'media.deep_zoom_reclaim'
		ORDER BY eviction.created_at, eviction.eviction_id
		LIMIT 32
		FOR UPDATE OF eviction, pyramid, job
	`, assetID)
	if err != nil {
		return nil, fmt.Errorf("list failed deep zoom reclamation checkpoints: %w", err)
	}
	defer rows.Close()
	resumable := make([]deepZoomResumableReclaim, 0, 1)
	for rows.Next() {
		var value deepZoomResumableReclaim
		if err := rows.Scan(&value.evictionID, &value.jobID); err != nil {
			return nil, fmt.Errorf("scan failed deep zoom reclamation checkpoint: %w", err)
		}
		resumable = append(resumable, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate failed deep zoom reclamation checkpoints: %w", err)
	}
	return resumable, nil
}

// resumeDeepZoomReclaims starts a fresh bounded failure budget for the same
// terminal durable job. The eviction and child-ledger cursors deliberately
// remain untouched: a deleting child repeats its retained object key and an
// already-deleted object remains a successful ObjectStore boundary.
func resumeDeepZoomReclaims(ctx context.Context, transaction pgx.Tx, checkpoints []deepZoomResumableReclaim) error {
	for _, checkpoint := range checkpoints {
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = 'queued', failure_count = 0, available_at = clock_timestamp(),
				lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
				cancel_requested_at = NULL, finished_at = NULL, updated_at = clock_timestamp()
			WHERE job_id = $1::uuid AND queue = 'media' AND kind = 'media.deep_zoom_reclaim'
			  AND state IN ('cancelled', 'dead') AND max_attempts = $2
		`, checkpoint.jobID, deepZoomReclaimMaxAttempts)
		if err != nil {
			return fmt.Errorf("requeue failed deep zoom reclaim job: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ErrConfigurationConflict
		}
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_evictions
			SET state = 'deleting', updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid AND job_id = $2::uuid
			  AND state IN ('queued', 'deleting', 'failed')
		`, checkpoint.evictionID, checkpoint.jobID)
		if err != nil {
			return fmt.Errorf("resume failed deep zoom reclaim checkpoint: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ErrConfigurationConflict
		}
	}
	return nil
}

type deepZoomReclaimState struct {
	evictionID, pyramidID, revisionID, assetID, libraryID, jobID string
	state                                                        string
	scanAfterTileID, activeBlobID, nextBlobID                    *string
	scanComplete                                                 bool
	attemptCount                                                 int32
	cancelRequested                                              bool
}

func (repository *Repository) NextDeepZoomReclaimAction(ctx context.Context, lease jobs.Lease, evictionID string) (DeepZoomReclaimAction, error) {
	if !uuidPattern.MatchString(evictionID) || strings.TrimSpace(lease.WorkerID) == "" || !uuidPattern.MatchString(lease.Token) {
		return DeepZoomReclaimAction{}, ErrNotFound
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("begin deep zoom reclaim step: %w", err)
	}
	defer rollback(transaction)
	state, err := lockDeepZoomReclaim(ctx, transaction, lease, evictionID)
	if err != nil {
		return DeepZoomReclaimAction{}, err
	}
	if state.state == "completed" {
		return DeepZoomReclaimAction{}, ErrNotFound
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil)
	if err != nil {
		return DeepZoomReclaimAction{}, err
	}
	if heartbeat.CancelRequestedAt != nil {
		return DeepZoomReclaimAction{}, jobs.ErrCancellationRequested
	}
	if !state.scanComplete {
		advanced, err := enrollDeepZoomReclaimBlobs(ctx, transaction, state)
		if err != nil {
			return DeepZoomReclaimAction{}, err
		}
		if advanced {
			if err := transaction.Commit(ctx); err != nil {
				return DeepZoomReclaimAction{}, fmt.Errorf("commit deep zoom reclaim enrollment: %w", err)
			}
			return DeepZoomReclaimAction{EvictionID: evictionID, Continue: true}, nil
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_evictions
			SET state = 'deleting', scan_completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid
		`, evictionID); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("complete deep zoom reclaim enrollment: %w", err)
		}
		state.scanComplete = true
	}
	if state.activeBlobID == nil {
		var blobID string
		err := transaction.QueryRow(ctx, `
			SELECT child.blob_id::text
			FROM carlina.deep_zoom_eviction_blobs AS child
			WHERE child.eviction_id = $1::uuid AND child.state <> 'completed'
			  AND ($2::uuid IS NULL OR child.blob_id > $2::uuid)
			ORDER BY child.blob_id
			LIMIT 1
			FOR UPDATE OF child
		`, evictionID, state.nextBlobID).Scan(&blobID)
		if errors.Is(err, pgx.ErrNoRows) {
			job, completionErr := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: []byte(`{"state":"completed"}`)})
			if completionErr != nil {
				return DeepZoomReclaimAction{}, completionErr
			}
			if job.State != jobs.StateSucceeded {
				return DeepZoomReclaimAction{}, ErrConfigurationConflict
			}
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.deep_zoom_evictions
				SET state = 'completed', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
					active_blob_id = NULL
				WHERE eviction_id = $1::uuid
			`, evictionID); err != nil {
				return DeepZoomReclaimAction{}, fmt.Errorf("complete deep zoom eviction: %w", err)
			}
			if err := transaction.Commit(ctx); err != nil {
				return DeepZoomReclaimAction{}, fmt.Errorf("commit deep zoom eviction completion: %w", err)
			}
			return DeepZoomReclaimAction{EvictionID: evictionID, Completed: true}, nil
		}
		if err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("select deep zoom eviction blob: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_evictions
			SET active_blob_id = $2::uuid, updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid
		`, evictionID, blobID); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("activate deep zoom eviction blob: %w", err)
		}
		if err := transaction.Commit(ctx); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("commit deep zoom eviction blob activation: %w", err)
		}
		return DeepZoomReclaimAction{EvictionID: evictionID, Continue: true}, nil
	}
	action, err := advanceDeepZoomReclaimBlob(ctx, transaction, state)
	if err != nil {
		return DeepZoomReclaimAction{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("commit deep zoom reclaim blob step: %w", err)
	}
	return action, nil
}

func lockDeepZoomReclaim(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, evictionID string) (deepZoomReclaimState, error) {
	var revisionID string
	err := transaction.QueryRow(ctx, `
		SELECT revision_id::text FROM carlina.deep_zoom_evictions WHERE eviction_id = $1::uuid
	`, evictionID).Scan(&revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return deepZoomReclaimState{}, ErrNotFound
	}
	if err != nil {
		return deepZoomReclaimState{}, fmt.Errorf("identify deep zoom reclaim identity: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, "media.deep_zoom_pyramid:"+revisionID, deepZoomAdvisorySeed); err != nil {
		return deepZoomReclaimState{}, fmt.Errorf("lock deep zoom reclaim identity: %w", err)
	}
	var state deepZoomReclaimState
	var scanCompletedAt *string
	err = transaction.QueryRow(ctx, `
		SELECT eviction.eviction_id::text, eviction.pyramid_id::text, eviction.revision_id::text,
			eviction.asset_id::text, eviction.library_id::text, eviction.job_id::text, eviction.state,
			eviction.scan_after_tile_id::text, eviction.active_blob_id::text, eviction.next_blob_id::text,
			eviction.scan_completed_at::text, job.attempt_count, job.cancel_requested_at IS NOT NULL
		FROM carlina.deep_zoom_evictions AS eviction
		JOIN carlina.deep_zoom_pyramids AS pyramid
		  ON pyramid.pyramid_id = eviction.pyramid_id AND pyramid.revision_id = eviction.revision_id
		 AND pyramid.asset_id = eviction.asset_id AND pyramid.library_id = eviction.library_id
		JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
		WHERE eviction.eviction_id = $1::uuid AND eviction.job_id = $2::uuid
		  AND job.state = 'running' AND job.lease_owner = $3 AND job.lease_token = $4::uuid
		FOR UPDATE OF eviction, pyramid, job
	`, evictionID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&state.evictionID, &state.pyramidID, &state.revisionID, &state.assetID, &state.libraryID, &state.jobID, &state.state,
		&state.scanAfterTileID, &state.activeBlobID, &state.nextBlobID, &scanCompletedAt, &state.attemptCount, &state.cancelRequested,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return deepZoomReclaimState{}, jobs.ErrLeaseLost
	}
	if err != nil {
		return deepZoomReclaimState{}, fmt.Errorf("lock deep zoom reclaim checkpoint: %w", err)
	}
	state.scanComplete = scanCompletedAt != nil
	return state, nil
}

func enrollDeepZoomReclaimBlobs(ctx context.Context, transaction pgx.Tx, state deepZoomReclaimState) (bool, error) {
	rows, err := transaction.Query(ctx, `
		SELECT tile.tile_id::text, blob.blob_id::text, tile.library_id::text, store.backend_key, blob.object_key
		FROM carlina.deep_zoom_tiles AS tile
		JOIN carlina.blobs AS blob ON blob.blob_id = tile.blob_id AND blob.library_id = tile.library_id
		JOIN carlina.stores AS store ON store.store_id = blob.store_id
		WHERE tile.pyramid_id = $1::uuid AND tile.blob_id IS NOT NULL
		  AND ($2::uuid IS NULL OR tile.tile_id > $2::uuid)
		ORDER BY tile.tile_id
		LIMIT $3
		FOR UPDATE OF tile
	`, state.pyramidID, state.scanAfterTileID, deepZoomReclaimBatchSize)
	if err != nil {
		return false, fmt.Errorf("list deep zoom reclaim tiles: %w", err)
	}
	type enrolledTile struct {
		tileID, blobID, libraryID, backendKey, objectKey string
	}
	tiles := make([]enrolledTile, 0, deepZoomReclaimBatchSize)
	for rows.Next() {
		var tile enrolledTile
		if err := rows.Scan(&tile.tileID, &tile.blobID, &tile.libraryID, &tile.backendKey, &tile.objectKey); err != nil {
			rows.Close()
			return false, fmt.Errorf("scan deep zoom reclaim tile: %w", err)
		}
		tiles = append(tiles, tile)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("iterate deep zoom reclaim tiles: %w", err)
	}
	rows.Close()
	if len(tiles) == 0 {
		return false, nil
	}
	for _, tile := range tiles {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.deep_zoom_eviction_blobs (
				eviction_id, blob_id, library_id, backend_key, object_key
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5)
			ON CONFLICT (eviction_id, blob_id) DO NOTHING
		`, state.evictionID, tile.blobID, tile.libraryID, tile.backendKey, tile.objectKey); err != nil {
			return false, fmt.Errorf("record deep zoom reclaim blob: %w", err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_evictions
		SET state = 'deleting', scan_after_tile_id = $2::uuid, updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid
	`, state.evictionID, tiles[len(tiles)-1].tileID); err != nil {
		return false, fmt.Errorf("advance deep zoom reclaim cursor: %w", err)
	}
	return true, nil
}

func advanceDeepZoomReclaimBlob(ctx context.Context, transaction pgx.Tx, state deepZoomReclaimState) (DeepZoomReclaimAction, error) {
	var blobID, backendKey, objectKey, childState string
	var detachAfter *string
	err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, backend_key, object_key, state, detach_after_tile_id::text
		FROM carlina.deep_zoom_eviction_blobs
		WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
		FOR UPDATE
	`, state.evictionID, state.activeBlobID).Scan(&blobID, &backendKey, &objectKey, &childState, &detachAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeepZoomReclaimAction{}, ErrConfigurationConflict
	}
	if err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("lock deep zoom reclaim blob: %w", err)
	}
	if childState == "pending" {
		// Publication takes a key-share lock while it proves an existing cache
		// blob is available, then attaches its tile. Take the stronger blob lock
		// before the reference witness so an in-flight publication finishes
		// first, and a later one observes the deleting state instead of gaining
		// a reference after the object-store delete has been scheduled.
		var blobState string
		if err := transaction.QueryRow(ctx, `
			SELECT state
			FROM carlina.blobs
			WHERE blob_id = $1::uuid AND library_id = $2::uuid AND purpose = 'cache'
			FOR UPDATE
		`, blobID, state.libraryID).Scan(&blobState); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return DeepZoomReclaimAction{}, ErrConfigurationConflict
			}
			return DeepZoomReclaimAction{}, fmt.Errorf("lock deep zoom cache blob: %w", err)
		}
		if blobState != "available" {
			return DeepZoomReclaimAction{}, ErrConfigurationConflict
		}
		externalReferences, err := deepZoomBlobHasReferences(ctx, transaction, blobID, &state.pyramidID)
		if err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("check deep zoom cache blob references: %w", err)
		}
		if externalReferences {
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.deep_zoom_eviction_blobs
				SET state = 'shared', updated_at = clock_timestamp()
				WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
			`, state.evictionID, blobID); err != nil {
				return DeepZoomReclaimAction{}, fmt.Errorf("mark shared deep zoom cache blob: %w", err)
			}
			return DeepZoomReclaimAction{EvictionID: state.evictionID, Continue: true}, nil
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.blobs
			SET state = 'deleting'
			WHERE blob_id = $1::uuid AND library_id = $2::uuid
			  AND purpose = 'cache' AND state = 'available'
		`, blobID, state.libraryID)
		if err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("mark deep zoom cache blob deleting: %w", err)
		}
		if command.RowsAffected() != 1 {
			return DeepZoomReclaimAction{}, ErrConfigurationConflict
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_eviction_blobs
			SET state = 'deleting', updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
		`, state.evictionID, blobID); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("mark deep zoom cache external deletion pending: %w", err)
		}
		return DeepZoomReclaimAction{EvictionID: state.evictionID, Delete: true, BackendKey: backendKey, ObjectKey: objectKey}, nil
	}
	if childState == "deleting" {
		return DeepZoomReclaimAction{EvictionID: state.evictionID, Delete: true, BackendKey: backendKey, ObjectKey: objectKey}, nil
	}
	if childState != "deleted" && childState != "shared" {
		return DeepZoomReclaimAction{}, ErrConfigurationConflict
	}
	rows, err := transaction.Query(ctx, `
		SELECT tile_id::text
		FROM carlina.deep_zoom_tiles
		WHERE pyramid_id = $1::uuid AND blob_id = $2::uuid
		  AND ($3::uuid IS NULL OR tile_id > $3::uuid)
		ORDER BY tile_id
		LIMIT $4
		FOR UPDATE
	`, state.pyramidID, blobID, detachAfter, deepZoomReclaimBatchSize)
	if err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("list deep zoom cache tile detach batch: %w", err)
	}
	tileIDs := make([]string, 0, deepZoomReclaimBatchSize)
	for rows.Next() {
		var tileID string
		if err := rows.Scan(&tileID); err != nil {
			rows.Close()
			return DeepZoomReclaimAction{}, fmt.Errorf("scan deep zoom cache tile detach: %w", err)
		}
		tileIDs = append(tileIDs, tileID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return DeepZoomReclaimAction{}, fmt.Errorf("iterate deep zoom cache tile detach: %w", err)
	}
	rows.Close()
	if len(tileIDs) != 0 {
		if _, err := transaction.Exec(ctx, `
			DELETE FROM carlina.deep_zoom_tiles
			WHERE pyramid_id = $1::uuid AND blob_id = $2::uuid AND tile_id::text = ANY($3::text[])
		`, state.pyramidID, blobID, tileIDs); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("detach deep zoom cache tile batch: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_eviction_blobs
			SET detach_after_tile_id = $3::uuid, updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
		`, state.evictionID, blobID, tileIDs[len(tileIDs)-1]); err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("advance deep zoom cache detach cursor: %w", err)
		}
		return DeepZoomReclaimAction{EvictionID: state.evictionID, Continue: true}, nil
	}
	if childState == "shared" {
		// A shared child is not terminal until its own tile rows are gone and
		// the blob is rechecked under an exclusive lock. Two pyramids can both
		// initially see each other as references; this final serialized sweep
		// makes the last detacher take ownership of the retained delete ledger.
		var blobState string
		err := transaction.QueryRow(ctx, `
			SELECT state
			FROM carlina.blobs
			WHERE blob_id = $1::uuid AND library_id = $2::uuid AND purpose = 'cache'
			FOR UPDATE
		`, blobID, state.libraryID).Scan(&blobState)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return DeepZoomReclaimAction{}, fmt.Errorf("lock shared deep zoom cache blob: %w", err)
		}
		if err == nil {
			referenced, referenceErr := deepZoomBlobHasReferences(ctx, transaction, blobID, nil)
			if referenceErr != nil {
				return DeepZoomReclaimAction{}, fmt.Errorf("recheck shared deep zoom cache blob references: %w", referenceErr)
			}
			if blobState == "available" && !referenced {
				command, updateErr := transaction.Exec(ctx, `
					UPDATE carlina.blobs
					SET state = 'deleting'
					WHERE blob_id = $1::uuid AND library_id = $2::uuid
					  AND purpose = 'cache' AND state = 'available'
				`, blobID, state.libraryID)
				if updateErr != nil {
					return DeepZoomReclaimAction{}, fmt.Errorf("mark last shared deep zoom cache blob deleting: %w", updateErr)
				}
				if command.RowsAffected() != 1 {
					return DeepZoomReclaimAction{}, ErrConfigurationConflict
				}
				command, updateErr = transaction.Exec(ctx, `
					UPDATE carlina.deep_zoom_eviction_blobs
					SET state = 'deleting', updated_at = clock_timestamp()
					WHERE eviction_id = $1::uuid AND blob_id = $2::uuid AND state = 'shared'
				`, state.evictionID, blobID)
				if updateErr != nil {
					return DeepZoomReclaimAction{}, fmt.Errorf("record last shared deep zoom cache deletion: %w", updateErr)
				}
				if command.RowsAffected() != 1 {
					return DeepZoomReclaimAction{}, ErrConfigurationConflict
				}
				return DeepZoomReclaimAction{EvictionID: state.evictionID, Delete: true, BackendKey: backendKey, ObjectKey: objectKey}, nil
			}
		}
	}
	if childState == "deleted" {
		command, err := transaction.Exec(ctx, `
			DELETE FROM carlina.blobs AS blob
			WHERE blob.blob_id = $1::uuid AND blob.library_id = $2::uuid AND blob.purpose = 'cache'
			  AND NOT EXISTS (SELECT 1 FROM carlina.deep_zoom_tiles WHERE blob_id = blob.blob_id)
			  AND NOT EXISTS (SELECT 1 FROM carlina.source_materializations WHERE cache_blob_id = blob.blob_id)
			  AND NOT EXISTS (SELECT 1 FROM carlina.asset_revisions WHERE blob_id = blob.blob_id)
			  AND NOT EXISTS (SELECT 1 FROM carlina.derivatives WHERE blob_id = blob.blob_id)
			  AND NOT EXISTS (SELECT 1 FROM carlina.deep_zoom_pyramids WHERE source_blob_id = blob.blob_id)
			  AND NOT EXISTS (SELECT 1 FROM carlina.derivative_operations WHERE source_blob_id = blob.blob_id)
		`, blobID, state.libraryID)
		if err != nil {
			return DeepZoomReclaimAction{}, fmt.Errorf("delete reclaimed deep zoom cache blob record: %w", err)
		}
		if command.RowsAffected() != 1 {
			return DeepZoomReclaimAction{}, ErrConfigurationConflict
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_eviction_blobs
		SET state = 'completed', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
	`, state.evictionID, blobID); err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("complete deep zoom reclaim blob: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_evictions
		SET active_blob_id = NULL, next_blob_id = $2::uuid, updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid
	`, state.evictionID, blobID); err != nil {
		return DeepZoomReclaimAction{}, fmt.Errorf("advance deep zoom reclaim blob cursor: %w", err)
	}
	return DeepZoomReclaimAction{EvictionID: state.evictionID, Continue: true}, nil
}

// deepZoomBlobHasReferences is the global safety witness for a retained cache
// blob. When excludedPyramidID is set, a candidate may ignore only its own
// tile rows while deciding whether to begin external deletion. Final sweeps
// pass nil and therefore prove every reference class is absent.
func deepZoomBlobHasReferences(ctx context.Context, transaction pgx.Tx, blobID string, excludedPyramidID *string) (bool, error) {
	var referenced bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.deep_zoom_tiles AS tile
			WHERE tile.blob_id = $1::uuid
			  AND ($2::uuid IS NULL OR tile.pyramid_id <> $2::uuid)
			UNION ALL
			SELECT 1 FROM carlina.source_materializations WHERE cache_blob_id = $1::uuid
			UNION ALL
			SELECT 1 FROM carlina.asset_revisions WHERE blob_id = $1::uuid
			UNION ALL
			SELECT 1 FROM carlina.derivatives WHERE blob_id = $1::uuid
			UNION ALL
			SELECT 1 FROM carlina.deep_zoom_pyramids WHERE source_blob_id = $1::uuid
			UNION ALL
			SELECT 1 FROM carlina.derivative_operations WHERE source_blob_id = $1::uuid
		)
	`, blobID, excludedPyramidID).Scan(&referenced)
	if err != nil {
		return false, err
	}
	return referenced, nil
}

func (repository *Repository) MarkDeepZoomReclaimObjectDeleted(ctx context.Context, lease jobs.Lease, evictionID string) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin deep zoom reclaim external delete acknowledgement: %w", err)
	}
	defer rollback(transaction)
	state, err := lockDeepZoomReclaim(ctx, transaction, lease, evictionID)
	if err != nil {
		return err
	}
	if state.activeBlobID == nil {
		return ErrConfigurationConflict
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil)
	if err != nil {
		return err
	}
	if heartbeat.CancelRequestedAt != nil {
		return jobs.ErrCancellationRequested
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_eviction_blobs
		SET state = 'deleted', external_deleted_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid AND blob_id = $2::uuid AND state = 'deleting'
	`, evictionID, state.activeBlobID)
	if err != nil {
		return fmt.Errorf("record deep zoom cache external deletion: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConfigurationConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit deep zoom cache external deletion: %w", err)
	}
	return nil
}

// AcknowledgeDeepZoomReclaimCancellation closes the exact leased attempt and
// keeps its eviction ledger recoverable in the same transaction. It never
// clears a retained object key or cursor: an authorized later reclaim resumes
// the cancelled job rather than creating a replacement checkpoint.
func (repository *Repository) AcknowledgeDeepZoomReclaimCancellation(ctx context.Context, lease jobs.Lease, evictionID string) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin deep zoom reclaim cancellation acknowledgement: %w", err)
	}
	defer rollback(transaction)
	state, err := lockDeepZoomReclaim(ctx, transaction, lease, evictionID)
	if err != nil {
		return err
	}
	if !state.cancelRequested {
		return jobs.ErrCancellationNotRequested
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.job_attempts
		SET status = 'cancelled', finished_at = clock_timestamp(), last_heartbeat_at = clock_timestamp(),
			error_code = NULL, error_message = NULL
		WHERE job_id = $1::uuid AND attempt_number = $2 AND lease_token = $3::uuid AND status = 'running'
	`, state.jobID, state.attemptCount, lease.Token)
	if err != nil {
		return fmt.Errorf("finish cancelled deep zoom reclaim attempt: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConfigurationConflict
	}
	command, err = transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'cancelled', cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()),
			lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid
	`, state.jobID, lease.WorkerID, lease.Token)
	if err != nil {
		return fmt.Errorf("cancel deep zoom reclaim job: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConfigurationConflict
	}
	command, err = transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_evictions
		SET state = 'failed', updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid AND job_id = $2::uuid
		  AND state IN ('queued', 'deleting', 'failed')
	`, state.evictionID, state.jobID)
	if err != nil {
		return fmt.Errorf("preserve cancelled deep zoom reclaim checkpoint: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConfigurationConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit deep zoom reclaim cancellation acknowledgement: %w", err)
	}
	return nil
}

func (repository *Repository) DeferDeepZoomReclaim(ctx context.Context, lease jobs.Lease, evictionID string) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin deep zoom reclaim defer: %w", err)
	}
	defer rollback(transaction)
	if _, err := lockDeepZoomReclaim(ctx, transaction, lease, evictionID); err != nil {
		return err
	}
	if _, err := repository.jobs.DeferTx(ctx, transaction, lease, jobs.Failure{
		Code: "media.reclaim_continue", Message: "media deep-zoom reclamation has more bounded work", Retryable: true,
	}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit deep zoom reclaim defer: %w", err)
	}
	return nil
}

func (repository *Repository) FailDeepZoomReclaim(ctx context.Context, lease jobs.Lease, evictionID string, failure jobs.Failure) (jobs.Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin deep zoom reclaim failure: %w", err)
	}
	defer rollback(transaction)
	if _, err := lockDeepZoomReclaim(ctx, transaction, lease, evictionID); err != nil {
		return jobs.Job{}, err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.deep_zoom_evictions
		SET state = 'failed', last_error_code = $2, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE eviction_id = $1::uuid
	`, evictionID, failure.Code); err != nil {
		return jobs.Job{}, fmt.Errorf("record deep zoom reclaim failure: %w", err)
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateQueued {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.deep_zoom_evictions
			SET state = 'deleting', updated_at = clock_timestamp()
			WHERE eviction_id = $1::uuid
		`, evictionID); err != nil {
			return jobs.Job{}, fmt.Errorf("preserve retrying deep zoom reclaim checkpoint: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit deep zoom reclaim failure: %w", err)
	}
	return job, nil
}
