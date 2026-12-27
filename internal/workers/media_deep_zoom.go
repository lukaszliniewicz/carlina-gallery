package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const mediaDeepZoomPyramidJobKind = "media.deep_zoom_pyramid"

type deepZoomPyramidPayload struct {
	PyramidID string `json:"pyramid_id"`
}

func decodeDeepZoomPyramidPayload(document json.RawMessage) (deepZoomPyramidPayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload deepZoomPyramidPayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.PyramidID) == "" {
		return deepZoomPyramidPayload{}, fmt.Errorf("invalid media deep-zoom pyramid payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return deepZoomPyramidPayload{}, fmt.Errorf("invalid media deep-zoom pyramid payload")
	}
	return payload, nil
}

// processDeepZoomPyramid creates one private complete pyramid from one source
// open, then stages, commits, and publishes just the durable rows still
// missing. The catalog target has already fenced the lease and source
// authority; this worker revalidates its fixed geometry/key contract before
// touching either store.
func (worker *MediaWorker) processDeepZoomPyramid(ctx context.Context, job jobs.Job, summary *MediaSummary) (result error) {
	lease := job.CurrentLease()
	payload, err := decodeDeepZoomPyramidPayload(job.Payload)
	if err != nil {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.invalid_payload", Message: "media deep-zoom pyramid payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	target, err := worker.catalog.LoadDeepZoomPyramidTarget(jobContext, lease, payload.PyramidID)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceAuthorityLost) {
			return worker.cancelDeepZoomForLostSourceAuthority(ctx, lease, summary)
		}
		failure := jobs.Failure{Code: "media.target_unavailable", Message: "media deep-zoom pyramid target is unavailable", Retryable: true}
		if errors.Is(err, catalog.ErrNotFound) {
			failure = jobs.Failure{Code: "media.target_invalid", Message: "media deep-zoom pyramid target is invalid", Retryable: false}
		} else if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
			failure = jobs.Failure{Code: "media.target_stale", Message: "media deep-zoom pyramid target is no longer current", Retryable: false}
		}
		return worker.recordDeepZoomPyramidFailure(ctx, lease, failure, summary)
	}
	if !worker.sourceWithinActiveRuntimeLimits(target.SourceWidth, target.SourceHeight) {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, activeRuntimeSourceLimitFailure(), summary)
	}
	plan, tiles, err := validateDeepZoomWorkerTarget(target)
	if err != nil {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.target_invalid", Message: "media deep-zoom pyramid target is invalid", Retryable: false,
		}, summary)
	}
	if target.MemoryEstimateBytes < 1 || target.MemoryEstimateBytes > worker.derivativeDecodeLimit() {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.memory_budget", Message: "media deep-zoom pyramid exceeds the configured decode budget", Retryable: false,
		}, summary)
	}
	if cancelled, err := worker.heartbeatDeepZoomPyramid(jobContext, lease, target.CompletedTiles, target.TotalTiles); err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		return fmt.Errorf("heartbeat media deep-zoom pyramid: %w", err)
	} else if cancelled {
		return worker.acknowledgeDeepZoomPyramidCancellation(ctx, lease, summary)
	}
	if len(target.Tiles) == 0 {
		return worker.completeDeepZoomPyramid(jobContext, lease, target, summary)
	}
	if worker.deepZoomTransformer == nil {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.transformer_unavailable", Message: "media deep-zoom transformer is unavailable", Retryable: true,
		}, summary)
	}
	sourceInput, err := worker.catalog.AcquireRevisionSourceInput(jobContext, lease, target.RevisionID)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		return worker.recordMediaSourceInputAcquireError(ctx, lease, err, summary,
			func(failureContext context.Context, failure jobs.Failure) error {
				return worker.recordDeepZoomPyramidFailure(failureContext, lease, failure, summary)
			})
	}
	defer releaseMediaSourceInput(&result, worker.catalog, sourceInput.Hold)
	if sourceInput.DeferredJob != nil {
		return countMediaFailure(*sourceInput.DeferredJob, summary)
	}
	target.SourceBackendKey, target.SourceObjectKey = sourceInput.BackendKey, sourceInput.ObjectKey
	sourceStore, exists := worker.stores[target.SourceBackendKey]
	if !exists {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media source store is not configured on this worker", Retryable: true,
		}, summary)
	}
	destinationStore, exists := worker.stores[target.DestinationBackendKey]
	if !exists {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media derivative store is not configured on this worker", Retryable: true,
		}, summary)
	}
	releaseDecode, err := worker.reserveDerivativeDecodeBytes(jobContext, target.MemoryEstimateBytes)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.memory_budget", Message: "media deep-zoom pyramid exceeds the configured decode budget", Retryable: false,
		}, summary)
	}
	defer releaseDecode()
	object, err := sourceStore.Open(jobContext, target.SourceObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		failure := jobs.Failure{Code: "media.object_read", Message: "media source object could not be read", Retryable: true}
		if errors.Is(err, storage.ErrObjectNotFound) {
			failure = jobs.Failure{Code: "media.object_missing", Message: "media source object is missing", Retryable: false}
		}
		return worker.recordDeepZoomPyramidFailure(ctx, lease, failure, summary)
	}
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = object.Reader.Close()
		}
	}()
	pyramid, beginErr := worker.deepZoomTransformer.BeginDeepZoom(jobContext, media.DerivativeSource{
		Reader: object.Reader, Bytes: target.SourceBytes, SHA256: target.SourceSHA256,
		Width: target.SourceWidth, Height: target.SourceHeight, Format: target.SourceFormat,
	}, plan)
	sourceCloseErr := object.Reader.Close()
	readerClosed = true
	if beginErr == nil && sourceCloseErr != nil {
		beginErr = &media.DerivativeError{Code: "media.object_read", Message: "media source object could not be read", Retryable: true}
	}
	if beginErr != nil {
		if pyramid != nil {
			_ = pyramid.Close()
		}
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		code, message, retryable := media.ClassifyDerivativeError(beginErr)
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{Code: code, Message: message, Retryable: retryable}, summary)
	}
	if !validDeepZoomWorkerPyramid(pyramid, plan) {
		_ = pyramid.Close()
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.deep_zoom_output", Message: "media deep-zoom pyramid output is invalid", Retryable: false,
		}, summary)
	}
	pyramidClosed := false
	defer func() {
		if !pyramidClosed {
			_ = pyramid.Close()
		}
	}()

	completed := target.CompletedTiles
	for _, targetTile := range target.Tiles {
		if cancelled, heartbeatErr := worker.heartbeatDeepZoomPyramid(jobContext, lease, completed, target.TotalTiles); heartbeatErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDeepZoomPyramidInterruption(lease, summary)
			}
			return fmt.Errorf("heartbeat media deep-zoom pyramid: %w", heartbeatErr)
		} else if cancelled {
			return worker.acknowledgeDeepZoomPyramidCancellation(ctx, lease, summary)
		}
		mediaTile := tiles[deepZoomWorkerCoordinate(targetTile.ScaleFactor, targetTile.X, targetTile.Y)]
		if err := validateDeepZoomWorkerTileKey(target, targetTile); err != nil {
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
				Code: "media.target_invalid", Message: "media deep-zoom pyramid target is invalid", Retryable: false,
			}, summary)
		}
		reader, openErr := pyramid.OpenTile(jobContext, mediaTile)
		if openErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDeepZoomPyramidInterruption(lease, summary)
			}
			code, message, retryable := media.ClassifyDerivativeError(openErr)
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{Code: code, Message: message, Retryable: retryable}, summary)
		}
		staged, stageErr := destinationStore.Stage(jobContext, reader, worker.options.MaximumDerivativeBytes)
		readerCloseErr := reader.Close()
		if stageErr == nil && readerCloseErr != nil {
			stageErr = readerCloseErr
		}
		if stageErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDeepZoomPyramidInterruption(lease, summary)
			}
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
				Code: "media.derivative_store", Message: "media deep-zoom tile could not be staged", Retryable: true,
			}, summary)
		}
		committed, commitErr := destinationStore.Commit(jobContext, staged, targetTile.ObjectKey)
		abortStage(destinationStore, staged)
		if commitErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDeepZoomPyramidInterruption(lease, summary)
			}
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
				Code: "media.derivative_store", Message: "media deep-zoom tile could not be committed", Retryable: true,
			}, summary)
		}
		if committed.Key != targetTile.ObjectKey {
			summary.UnreferencedDerivativeArtifacts++
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
				Code: "media.derivative_store", Message: "media deep-zoom tile could not be committed", Retryable: true,
			}, summary)
		}
		if jobContext.Err() != nil {
			summary.UnreferencedDerivativeArtifacts++
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		publication, publishErr := worker.catalog.PublishDeepZoomTile(jobContext, lease, target, targetTile, catalog.DeepZoomTileArtifact{
			BackendKey: destinationStore.BackendKey(), ObjectKey: committed.Key, SHA256: staged.SHA256, Bytes: staged.Bytes,
			MediaType: "image/jpeg", Width: mediaTile.Width, Height: mediaTile.Height,
		})
		if errors.Is(publishErr, jobs.ErrCancellationRequested) {
			summary.UnreferencedDerivativeArtifacts++
			return worker.acknowledgeDeepZoomPyramidCancellation(ctx, lease, summary)
		}
		if errors.Is(publishErr, catalog.ErrSourceAuthorityLost) {
			summary.UnreferencedDerivativeArtifacts++
			return worker.cancelDeepZoomForLostSourceAuthority(ctx, lease, summary)
		}
		if errors.Is(publishErr, catalog.ErrDerivativeTargetStale) || errors.Is(publishErr, catalog.ErrConfigurationConflict) {
			summary.UnreferencedDerivativeArtifacts++
			return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
				Code: "media.target_stale", Message: "media deep-zoom pyramid target is no longer current", Retryable: false,
			}, summary)
		}
		if publishErr != nil {
			summary.UnreferencedDerivativeArtifacts++
			if jobContext.Err() != nil {
				return worker.recordDeepZoomPyramidInterruption(lease, summary)
			}
			return fmt.Errorf("publish media deep-zoom tile: %w", publishErr)
		}
		worker.cleanupDeduplicatedDeepZoomObject(destinationStore, committed.Key, publication.RetainedObjectKey, summary)
		completed++
	}
	if err := pyramid.Close(); err != nil {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.temporary_storage", Message: "media deep-zoom temporary storage could not be cleaned", Retryable: true,
		}, summary)
	}
	pyramidClosed = true
	if cancelled, err := worker.heartbeatDeepZoomPyramid(jobContext, lease, completed, target.TotalTiles); err != nil {
		if jobContext.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		return fmt.Errorf("heartbeat media deep-zoom pyramid: %w", err)
	} else if cancelled {
		return worker.acknowledgeDeepZoomPyramidCancellation(ctx, lease, summary)
	}
	return worker.completeDeepZoomPyramid(jobContext, lease, target, summary)
}

func (worker *MediaWorker) cancelDeepZoomForLostSourceAuthority(
	ctx context.Context,
	lease jobs.Lease,
	summary *MediaSummary,
) error {
	requested, err := worker.jobs.RequestCancellation(ctx, lease.JobID)
	if err != nil {
		return fmt.Errorf("request media deep-zoom pyramid cancellation after source authority loss: %w", err)
	}
	switch requested.State {
	case jobs.StateRunning:
		cancelled, acknowledgeErr := worker.jobs.AcknowledgeCancellation(ctx, lease)
		if acknowledgeErr != nil {
			return fmt.Errorf("acknowledge media deep-zoom pyramid source-authority cancellation: %w", acknowledgeErr)
		}
		if cancelled.State != jobs.StateCancelled {
			return fmt.Errorf("media deep-zoom pyramid source-authority cancellation returned state %q", cancelled.State)
		}
		summary.Cancelled++
	case jobs.StateCancelled:
		summary.Cancelled++
	case jobs.StateSucceeded, jobs.StateDead:
		// A concurrent terminal transition wins; cancellation is intentionally
		// idempotent and there is no live lease left to acknowledge.
	default:
		return fmt.Errorf("media deep-zoom pyramid source-authority cancellation returned state %q", requested.State)
	}
	return nil
}

// cleanupDeduplicatedDeepZoomObject removes only the newly committed
// coordinate key when catalog publication retained an older identical cache
// object. Publication is already durable, so cleanup is intentionally best
// effort: a failure contributes GC work but never reopens the tile result.
func (worker *MediaWorker) cleanupDeduplicatedDeepZoomObject(
	store storage.ObjectStore,
	committedObjectKey, retainedObjectKey string,
	summary *MediaSummary,
) {
	if committedObjectKey == retainedObjectKey {
		return
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.Delete(cleanupContext, committedObjectKey); err != nil {
		summary.UnreferencedDerivativeArtifacts++
	}
}

func validateDeepZoomWorkerTarget(target catalog.DeepZoomPyramidTarget) (media.DeepZoomPlan, map[string]media.DeepZoomTile, error) {
	plan, err := media.DeepZoomPlanForDimensions(target.SourceWidth, target.SourceHeight)
	if err != nil || target.Generation < 1 || target.TotalTiles != plan.TileCount || target.CompletedTiles < 0 ||
		target.CompletedTiles > target.TotalTiles || !equalDeepZoomWorkerPlans(target.Plan, plan) {
		return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
	}
	mediaTiles, err := deepZoomWorkerPlanTiles(plan)
	if err != nil {
		return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
	}
	byCoordinate := make(map[string]media.DeepZoomTile, len(mediaTiles))
	for _, mediaTile := range mediaTiles {
		byCoordinate[deepZoomWorkerCoordinate(mediaTile.ScaleFactor, mediaTile.X, mediaTile.Y)] = mediaTile
	}
	if len(target.Tiles) != target.TotalTiles-target.CompletedTiles {
		return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
	}
	seen := make(map[string]struct{}, len(target.Tiles))
	for index, tile := range target.Tiles {
		coordinate := deepZoomWorkerCoordinate(tile.ScaleFactor, tile.X, tile.Y)
		mediaTile, exists := byCoordinate[coordinate]
		if !exists {
			return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
		}
		span := mediaTile.ScaleFactor * media.DeepZoomTileSize
		expectedRegionWidth := min(span, plan.Width-mediaTile.X*span)
		expectedRegionHeight := min(span, plan.Height-mediaTile.Y*span)
		if strings.TrimSpace(tile.TileID) == "" || mediaTile.Width != tile.OutputWidth || mediaTile.Height != tile.OutputHeight ||
			tile.RegionX != mediaTile.X*span || tile.RegionY != mediaTile.Y*span ||
			tile.RegionWidth != expectedRegionWidth || tile.RegionHeight != expectedRegionHeight {
			return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
		}
		if _, duplicate := seen[coordinate]; duplicate {
			return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
		}
		if index > 0 && !deepZoomWorkerTilesOrdered(target.Tiles[index-1], tile) {
			return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
		}
		if err := validateDeepZoomWorkerTileKey(target, tile); err != nil {
			return media.DeepZoomPlan{}, nil, fmt.Errorf("invalid deep-zoom target")
		}
		seen[coordinate] = struct{}{}
	}
	return plan, byCoordinate, nil
}

func deepZoomWorkerTilesOrdered(previous, next catalog.DeepZoomTileTarget) bool {
	if previous.ScaleFactor != next.ScaleFactor {
		return previous.ScaleFactor > next.ScaleFactor
	}
	if previous.Y != next.Y {
		return previous.Y < next.Y
	}
	return previous.X < next.X
}

func equalDeepZoomWorkerPlans(first, second media.DeepZoomPlan) bool {
	if first.Contract != second.Contract || first.RenderContract != second.RenderContract || first.Width != second.Width ||
		first.Height != second.Height || first.TileSize != second.TileSize || first.Overlap != second.Overlap ||
		first.TileCount != second.TileCount || len(first.ScaleFactors) != len(second.ScaleFactors) {
		return false
	}
	for index := range first.ScaleFactors {
		if first.ScaleFactors[index] != second.ScaleFactors[index] {
			return false
		}
	}
	return true
}

func validDeepZoomWorkerPyramid(pyramid media.DeepZoomPyramid, plan media.DeepZoomPlan) bool {
	if pyramid == nil || !equalDeepZoomWorkerPlans(pyramid.Plan(), plan) || strings.TrimSpace(pyramid.EncoderVersion()) == "" {
		return false
	}
	tiles := pyramid.Tiles()
	expected, err := deepZoomWorkerPlanTiles(plan)
	if err != nil || len(tiles) != len(expected) {
		return false
	}
	for index, tile := range tiles {
		if expected[index] != tile {
			return false
		}
	}
	return true
}

func deepZoomWorkerPlanTiles(plan media.DeepZoomPlan) ([]media.DeepZoomTile, error) {
	tiles := make([]media.DeepZoomTile, 0, plan.TileCount)
	seenRequests := make(map[string]struct{}, plan.TileCount)
	for _, scale := range plan.ScaleFactors {
		span := scale * media.DeepZoomTileSize
		columns := 1 + (plan.Width-1)/span
		rows := 1 + (plan.Height-1)/span
		for y := 0; y < rows; y++ {
			for x := 0; x < columns; x++ {
				remainingWidth := min(span, plan.Width-x*span)
				remainingHeight := min(span, plan.Height-y*span)
				tile := media.DeepZoomTile{ScaleFactor: scale, X: x, Y: y,
					Width: (remainingWidth + scale - 1) / scale, Height: (remainingHeight + scale - 1) / scale}
				region := fmt.Sprintf("%d,%d,%d,%d", x*span, y*span, remainingWidth, remainingHeight)
				if x == 0 && y == 0 && remainingWidth == plan.Width && remainingHeight == plan.Height {
					region = "full"
				}
				request := fmt.Sprintf("%s/%d,%d", region, tile.Width, tile.Height)
				if _, duplicate := seenRequests[request]; duplicate {
					continue
				}
				seenRequests[request] = struct{}{}
				tiles = append(tiles, tile)
			}
		}
	}
	if len(tiles) != plan.TileCount {
		return nil, fmt.Errorf("invalid deep-zoom plan")
	}
	return tiles, nil
}

func deepZoomWorkerCoordinate(scaleFactor, x, y int) string {
	return fmt.Sprintf("%d:%d:%d", scaleFactor, x, y)
}

func validateDeepZoomWorkerTileKey(target catalog.DeepZoomPyramidTarget, tile catalog.DeepZoomTileTarget) error {
	key, err := storage.DeepZoomTileObjectKey(target.LibraryID, target.PyramidID, target.Generation, tile.ScaleFactor, tile.X, tile.Y)
	if err != nil || key != tile.ObjectKey {
		return fmt.Errorf("invalid deep-zoom tile object key")
	}
	return nil
}

func (worker *MediaWorker) heartbeatDeepZoomPyramid(ctx context.Context, lease jobs.Lease, completed, total int) (bool, error) {
	progress, err := json.Marshal(map[string]int{"completed": completed, "total": total})
	if err != nil {
		return false, err
	}
	job, err := worker.jobs.Heartbeat(ctx, lease, progress)
	if err != nil {
		return false, err
	}
	return job.CancelRequestedAt != nil, nil
}

func (worker *MediaWorker) acknowledgeDeepZoomPyramidCancellation(ctx context.Context, lease jobs.Lease, summary *MediaSummary) error {
	job, err := worker.jobs.AcknowledgeCancellation(ctx, lease)
	if err != nil {
		return fmt.Errorf("acknowledge media deep-zoom pyramid cancellation: %w", err)
	}
	if job.State != jobs.StateCancelled {
		return fmt.Errorf("media deep-zoom pyramid cancellation returned state %q", job.State)
	}
	summary.Cancelled++
	return nil
}

func (worker *MediaWorker) completeDeepZoomPyramid(ctx context.Context, lease jobs.Lease, target catalog.DeepZoomPyramidTarget, summary *MediaSummary) error {
	completed, err := worker.catalog.CompleteDeepZoomPyramid(ctx, lease, target)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeDeepZoomPyramidCancellation(ctx, lease, summary)
	}
	if errors.Is(err, catalog.ErrSourceAuthorityLost) {
		return worker.cancelDeepZoomForLostSourceAuthority(ctx, lease, summary)
	}
	if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
		return worker.recordDeepZoomPyramidFailure(ctx, lease, jobs.Failure{
			Code: "media.target_stale", Message: "media deep-zoom pyramid target is no longer current", Retryable: false,
		}, summary)
	}
	if err != nil {
		if ctx.Err() != nil {
			return worker.recordDeepZoomPyramidInterruption(lease, summary)
		}
		return fmt.Errorf("complete media deep-zoom pyramid: %w", err)
	}
	if completed.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media deep-zoom pyramid returned state %q", completed.State)
	}
	summary.Succeeded++
	return nil
}

func (worker *MediaWorker) recordDeepZoomPyramidInterruption(lease jobs.Lease, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordDeepZoomPyramidFailure(cleanupContext, lease, jobs.Failure{
		Code: "media.worker_stopped", Message: "media worker stopped before deep-zoom pyramid completion", Retryable: true,
	}, summary)
}

func (worker *MediaWorker) recordDeepZoomPyramidFailure(ctx context.Context, lease jobs.Lease, failure jobs.Failure, summary *MediaSummary) error {
	job, err := worker.catalog.FailDeepZoomPyramid(ctx, lease, failure)
	if err != nil {
		return fmt.Errorf("record media deep-zoom pyramid failure: %w", err)
	}
	return countMediaFailure(job, summary)
}

// abortStage removes a staged file, also when the job was stopped.
func abortStage(store storage.ObjectStore, staged storage.StagedObject) {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = store.Abort(cleanupContext, staged)
}
