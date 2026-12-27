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
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	mediaDeepZoomReclaimJobKind  = "media.deep_zoom_reclaim"
	deepZoomReclaimActionsPerRun = 32
)

type deepZoomReclaimPayload struct {
	EvictionID string `json:"eviction_id"`
}

func decodeDeepZoomReclaimPayload(document json.RawMessage) (deepZoomReclaimPayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload deepZoomReclaimPayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.EvictionID) == "" {
		return deepZoomReclaimPayload{}, fmt.Errorf("invalid media deep-zoom reclaim payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return deepZoomReclaimPayload{}, fmt.Errorf("invalid media deep-zoom reclaim payload")
	}
	return payload, nil
}

// processDeepZoomReclaim advances a bounded durable checkpoint. The catalog
// marks an unshared blob deleting before the external delete, and this worker
// only supplies the existing ObjectStore boundary; it never derives a key from
// a tile coordinate.
func (worker *MediaWorker) processDeepZoomReclaim(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
	lease := job.CurrentLease()
	payload, err := decodeDeepZoomReclaimPayload(job.Payload)
	if err != nil {
		return worker.recordDeepZoomReclaimFailure(ctx, lease, "", jobs.Failure{
			Code: "media.invalid_payload", Message: "media deep-zoom reclaim payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	for range deepZoomReclaimActionsPerRun {
		action, err := worker.catalog.NextDeepZoomReclaimAction(jobContext, lease, payload.EvictionID)
		if err != nil {
			if errors.Is(err, jobs.ErrCancellationRequested) {
				return worker.acknowledgeDeepZoomReclaimCancellation(lease, payload.EvictionID, summary)
			}
			if jobContext.Err() != nil {
				return worker.recordDeepZoomReclaimInterruption(lease, payload.EvictionID, summary)
			}
			failure := jobs.Failure{Code: "media.reclaim_unavailable", Message: "media deep-zoom reclamation is unavailable", Retryable: true}
			if errors.Is(err, catalog.ErrNotFound) || errors.Is(err, catalog.ErrConfigurationConflict) {
				failure = jobs.Failure{Code: "media.reclaim_invalid", Message: "media deep-zoom reclamation target is invalid", Retryable: false}
			}
			return worker.recordDeepZoomReclaimFailure(ctx, lease, payload.EvictionID, failure, summary)
		}
		if action.Completed {
			summary.Succeeded++
			return nil
		}
		if action.Delete {
			store, exists := worker.stores[action.BackendKey]
			if !exists {
				return worker.recordDeepZoomReclaimFailure(ctx, lease, payload.EvictionID, jobs.Failure{
					Code: "media.store_unavailable", Message: "media cache store is not configured on this worker", Retryable: true,
				}, summary)
			}
			if err := store.Delete(jobContext, action.ObjectKey); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
				if jobContext.Err() != nil {
					return worker.recordDeepZoomReclaimInterruption(lease, payload.EvictionID, summary)
				}
				return worker.recordDeepZoomReclaimFailure(ctx, lease, payload.EvictionID, jobs.Failure{
					Code: "media.cache_delete", Message: "media deep-zoom cache object could not be deleted", Retryable: true,
				}, summary)
			}
			if err := worker.catalog.MarkDeepZoomReclaimObjectDeleted(jobContext, lease, payload.EvictionID); err != nil {
				if errors.Is(err, jobs.ErrCancellationRequested) {
					return worker.acknowledgeDeepZoomReclaimCancellation(lease, payload.EvictionID, summary)
				}
				if jobContext.Err() != nil {
					return worker.recordDeepZoomReclaimInterruption(lease, payload.EvictionID, summary)
				}
				return worker.recordDeepZoomReclaimFailure(ctx, lease, payload.EvictionID, jobs.Failure{
					Code: "media.reclaim_finalize", Message: "media deep-zoom cache deletion could not be finalized", Retryable: true,
				}, summary)
			}
			continue
		}
		if !action.Continue {
			return worker.recordDeepZoomReclaimFailure(ctx, lease, payload.EvictionID, jobs.Failure{
				Code: "media.reclaim_invalid", Message: "media deep-zoom reclamation action is invalid", Retryable: false,
			}, summary)
		}
	}
	if err := worker.catalog.DeferDeepZoomReclaim(ctx, lease, payload.EvictionID); err != nil {
		if errors.Is(err, jobs.ErrCancellationRequested) {
			return worker.acknowledgeDeepZoomReclaimCancellation(lease, payload.EvictionID, summary)
		}
		return fmt.Errorf("defer media deep-zoom reclamation: %w", err)
	}
	return nil
}

func (worker *MediaWorker) recordDeepZoomReclaimInterruption(lease jobs.Lease, evictionID string, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordDeepZoomReclaimFailure(cleanupContext, lease, evictionID, jobs.Failure{
		Code: "media.worker_stopped", Message: "media worker stopped before deep-zoom reclamation completed", Retryable: true,
	}, summary)
}

func (worker *MediaWorker) recordDeepZoomReclaimFailure(ctx context.Context, lease jobs.Lease, evictionID string, failure jobs.Failure, summary *MediaSummary) error {
	if evictionID == "" {
		job, err := worker.jobs.Fail(ctx, lease, failure)
		if err != nil {
			return fmt.Errorf("record invalid deep zoom reclaim job: %w", err)
		}
		return countMediaFailure(job, summary)
	}
	job, err := worker.catalog.FailDeepZoomReclaim(ctx, lease, evictionID, failure)
	if err != nil {
		return fmt.Errorf("record media deep-zoom reclamation failure: %w", err)
	}
	return countMediaFailure(job, summary)
}

func (worker *MediaWorker) acknowledgeDeepZoomReclaimCancellation(lease jobs.Lease, evictionID string, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := worker.catalog.AcknowledgeDeepZoomReclaimCancellation(cleanupContext, lease, evictionID); err != nil {
		return fmt.Errorf("acknowledge media deep-zoom reclamation cancellation: %w", err)
	}
	summary.Cancelled++
	return nil
}
