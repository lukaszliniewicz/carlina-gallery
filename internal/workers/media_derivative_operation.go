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
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type derivativeOperationPayload struct {
	OperationID string `json:"operation_id"`
}

func decodeDerivativeOperationPayload(document json.RawMessage) (derivativeOperationPayload, error) {
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var payload derivativeOperationPayload
	if err := decoder.Decode(&payload); err != nil || strings.TrimSpace(payload.OperationID) == "" {
		return derivativeOperationPayload{}, fmt.Errorf("invalid media derivative operation payload")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return derivativeOperationPayload{}, fmt.Errorf("invalid media derivative operation payload")
	}
	return payload, nil
}

func (worker *MediaWorker) processDerivativeOperation(ctx context.Context, job jobs.Job, summary *MediaSummary) (result error) {
	lease := job.CurrentLease()
	payload, err := decodeDerivativeOperationPayload(job.Payload)
	if err != nil {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.invalid_payload", Message: "media derivative operation payload is invalid", Retryable: false,
		}, summary)
	}
	jobContext, cancel := context.WithTimeout(ctx, worker.options.JobTimeout)
	defer cancel()
	target, err := worker.catalog.LoadDerivativeOperationTarget(jobContext, lease, payload.OperationID)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		if errors.Is(err, catalog.ErrSourceAuthorityLost) {
			return worker.cancelDerivativeForLostSourceAuthority(ctx, lease, summary)
		}
		failure := jobs.Failure{
			Code: "media.target_unavailable", Message: "media derivative operation target is unavailable", Retryable: true,
		}
		if errors.Is(err, catalog.ErrNotFound) {
			failure = jobs.Failure{Code: "media.target_invalid", Message: "media derivative operation target is invalid", Retryable: false}
		} else if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
			failure = jobs.Failure{Code: "media.target_stale", Message: "media derivative operation target is no longer current", Retryable: false}
		}
		return worker.recordDerivativeOperationFailure(ctx, lease, failure, summary)
	}
	if !worker.sourceWithinActiveRuntimeLimits(target.SourceWidth, target.SourceHeight) {
		return worker.recordDerivativeOperationFailure(ctx, lease, activeRuntimeSourceLimitFailure(), summary)
	}
	if target.MemoryEstimateBytes < 512<<20 || target.MemoryEstimateBytes > worker.derivativeDecodeLimit() {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.memory_budget", Message: "media derivative operation exceeds the configured decode budget", Retryable: false,
		}, summary)
	}
	if cancelled, err := worker.heartbeatDerivativeOperation(jobContext, lease, target.CompletedTargets, target.TotalTargets); err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return fmt.Errorf("heartbeat media derivative operation: %w", err)
	} else if cancelled {
		return worker.acknowledgeDerivativeOperationCancellation(ctx, lease, summary)
	}

	if len(target.Items) == 0 {
		return worker.completeDerivativeOperation(jobContext, lease, target, summary)
	}
	if worker.batchTransformer == nil {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.transformer_unavailable", Message: "media derivative batch transformer is unavailable", Retryable: true,
		}, summary)
	}
	holdContext, finishHold := observability.Start(jobContext, observability.InputHold)
	sourceInput, err := worker.catalog.AcquireRevisionSourceInput(holdContext, lease, target.RevisionID)
	holdOutcome := observability.OutcomeForError(err)
	if err == nil && sourceInput.DeferredJob != nil {
		holdOutcome = observability.Deferred
	}
	finishHold(holdOutcome)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return worker.recordMediaSourceInputAcquireError(ctx, lease, err, summary,
			func(failureContext context.Context, failure jobs.Failure) error {
				return worker.recordDerivativeOperationFailure(failureContext, lease, failure, summary)
			})
	}
	defer releaseMediaSourceInput(&result, worker.catalog, sourceInput.Hold)
	if sourceInput.DeferredJob != nil {
		return countMediaFailure(*sourceInput.DeferredJob, summary)
	}
	target.SourceBackendKey, target.SourceObjectKey = sourceInput.BackendKey, sourceInput.ObjectKey
	sourceStore, exists := worker.stores[target.SourceBackendKey]
	if !exists {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media source store is not configured on this worker", Retryable: true,
		}, summary)
	}
	destinationStore, exists := worker.stores[target.DestinationBackendKey]
	if !exists {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.store_unavailable", Message: "media derivative store is not configured on this worker", Retryable: true,
		}, summary)
	}
	releaseDecode, err := worker.reserveDerivativeDecodeBytes(jobContext, target.MemoryEstimateBytes)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.memory_budget", Message: "media derivative operation exceeds the configured decode budget", Retryable: false,
		}, summary)
	}
	defer releaseDecode()
	object, err := sourceStore.Open(jobContext, target.SourceObjectKey, 0, -1)
	if err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		failure := jobs.Failure{Code: "media.object_read", Message: "media source object could not be read", Retryable: true}
		if errors.Is(err, storage.ErrObjectNotFound) {
			failure = jobs.Failure{Code: "media.object_missing", Message: "media source object is missing", Retryable: false}
		}
		return worker.recordDerivativeOperationFailure(ctx, lease, failure, summary)
	}
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = object.Reader.Close()
		}
	}()
	plannedTargets := make([]media.DerivativeBatchTarget, len(target.Items))
	for index, item := range target.Items {
		plannedTargets[index] = media.DerivativeBatchTarget{Recipe: item.Recipe, Format: item.Format, Focal: target.Focal}
	}
	transformContext, finishBegin := observability.Start(jobContext, observability.MediaDerivative)
	batch, beginErr := worker.batchTransformer.BeginBatch(transformContext, media.DerivativeSource{
		Reader: object.Reader, Bytes: target.SourceBytes, SHA256: target.SourceSHA256,
		Width: target.SourceWidth, Height: target.SourceHeight, Format: target.SourceFormat,
	}, plannedTargets)
	finishBegin(observability.OutcomeForError(beginErr))
	sourceCloseErr := object.Reader.Close()
	readerClosed = true
	if beginErr == nil && sourceCloseErr != nil {
		beginErr = &media.DerivativeError{
			Code: "media.object_read", Message: "media source object could not be read", Retryable: true,
		}
	}
	if beginErr != nil {
		if batch != nil {
			_ = batch.Close()
		}
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		code, message, retryable := media.ClassifyDerivativeError(beginErr)
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: code, Message: message, Retryable: retryable,
		}, summary)
	}
	closedBatch := false
	defer func() {
		if !closedBatch {
			_ = batch.Close()
		}
	}()

	completed := target.CompletedTargets
	persistence := derivativeOperationPersistence{
		store:        destinationStore,
		pair:         derivativeOperationPairCommitter(destinationStore, target.Items),
		abort:        func(staged storage.StagedObject) { worker.abortDerivativeStage(destinationStore, staged) },
		unreferenced: func(count int) { summary.UnreferencedDerivativeArtifacts += count },
		publish: func(publishContext context.Context, output stagedDerivativeOperationOutput, committed storage.ObjectInfo) error {
			if err := publishContext.Err(); err != nil {
				return err
			}
			artifact := output.artifact
			artifact.ObjectKey = committed.Key
			publishContext, finishPublish := observability.Start(publishContext, observability.MediaPublish)
			err := worker.catalog.PublishDerivativeOperationTarget(publishContext, lease, target, output.item, artifact)
			finishPublish(observability.OutcomeForError(err))
			if err == nil {
				completed++
			}
			return err
		},
	}
	defer persistence.abortPending()
	for index, item := range target.Items {
		if cancelled, heartbeatErr := worker.heartbeatDerivativeOperation(jobContext, lease, completed, target.TotalTargets); heartbeatErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDerivativeOperationInterruption(lease, summary)
			}
			if err := persistence.flush(jobContext); err != nil {
				return worker.recordDerivativeOperationPersistenceError(ctx, jobContext, lease, summary, err)
			}
			return fmt.Errorf("heartbeat media derivative operation: %w", heartbeatErr)
		} else if cancelled {
			return worker.acknowledgeDerivativeOperationCancellation(ctx, lease, summary)
		}
		transformContext, finishTransform := observability.Start(jobContext, observability.MediaDerivative)
		output, transformErr := batch.Transform(transformContext, plannedTargets[index])
		finishTransform(observability.OutcomeForError(transformErr))
		if transformErr != nil {
			if jobContext.Err() != nil {
				return worker.recordDerivativeOperationInterruption(lease, summary)
			}
			if err := persistence.flush(jobContext); err != nil {
				return worker.recordDerivativeOperationPersistenceError(ctx, jobContext, lease, summary, err)
			}
			code, message, retryable := media.ClassifyDerivativeError(transformErr)
			return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
				Code: code, Message: message, Retryable: retryable,
			}, summary)
		}
		stageContext, finishStage := observability.Start(jobContext, observability.MediaStage)
		staged, stageErr := destinationStore.Stage(stageContext, output.Reader, worker.options.MaximumDerivativeBytes)
		finishStage(observability.OutcomeForError(stageErr))
		stageSucceeded := stageErr == nil
		outputCloseErr := output.Reader.Close()
		if stageErr == nil && outputCloseErr != nil {
			stageErr = outputCloseErr
		}
		if stageErr != nil {
			if stageSucceeded {
				worker.abortDerivativeStage(destinationStore, staged)
			}
			if jobContext.Err() != nil {
				return worker.recordDerivativeOperationInterruption(lease, summary)
			}
			if err := persistence.flush(jobContext); err != nil {
				return worker.recordDerivativeOperationPersistenceError(ctx, jobContext, lease, summary, err)
			}
			return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
				Code: "media.derivative_store", Message: "media derivative could not be staged", Retryable: true,
			}, summary)
		}
		objectKey, keyErr := storage.DerivativeObjectKey(target.LibraryID, item.Format.Key, item.Format.Extension, staged.SHA256)
		if keyErr != nil {
			worker.abortDerivativeStage(destinationStore, staged)
			if err := persistence.flush(jobContext); err != nil {
				return worker.recordDerivativeOperationPersistenceError(ctx, jobContext, lease, summary, err)
			}
			return fmt.Errorf("build media derivative operation object key: %w", keyErr)
		}
		entry := stagedDerivativeOperationOutput{
			item: item, staged: staged,
			artifact: catalog.DerivativeArtifact{
				BackendKey: destinationStore.BackendKey(), ObjectKey: objectKey,
				SHA256: staged.SHA256, Bytes: staged.Bytes, MediaType: output.MediaType,
				Width: output.Width, Height: output.Height, Encoder: output.Encoder,
				EncoderVersion: output.EncoderVersion, ProfileSHA256: output.ProfileSHA256,
			},
		}
		if err := persistence.write(jobContext, entry, persistence.pair != nil && index == 1); err != nil {
			return worker.recordDerivativeOperationPersistenceError(ctx, jobContext, lease, summary, err)
		}
	}
	if err := batch.Close(); err != nil {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.temporary_storage", Message: "media derivative temporary storage could not be cleaned", Retryable: true,
		}, summary)
	}
	closedBatch = true
	if cancelled, err := worker.heartbeatDerivativeOperation(jobContext, lease, completed, target.TotalTargets); err != nil {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return fmt.Errorf("heartbeat media derivative operation: %w", err)
	} else if cancelled {
		return worker.acknowledgeDerivativeOperationCancellation(ctx, lease, summary)
	}
	return worker.completeDerivativeOperation(jobContext, lease, target, summary)
}

func (worker *MediaWorker) heartbeatDerivativeOperation(
	ctx context.Context,
	lease jobs.Lease,
	completed int,
	total int,
) (bool, error) {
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

func (worker *MediaWorker) acknowledgeDerivativeOperationCancellation(
	ctx context.Context,
	lease jobs.Lease,
	summary *MediaSummary,
) error {
	job, err := worker.jobs.AcknowledgeCancellation(ctx, lease)
	if err != nil {
		return fmt.Errorf("acknowledge media derivative operation cancellation: %w", err)
	}
	if job.State != jobs.StateCancelled {
		return fmt.Errorf("media derivative operation cancellation returned state %q", job.State)
	}
	summary.Cancelled++
	return nil
}

func (worker *MediaWorker) completeDerivativeOperation(
	ctx context.Context,
	lease jobs.Lease,
	target catalog.DerivativeOperationTarget,
	summary *MediaSummary,
) error {
	publishContext, finishPublish := observability.Start(ctx, observability.MediaPublish)
	completed, err := worker.catalog.CompleteDerivativeOperation(publishContext, lease, target)
	finishPublish(observability.OutcomeForError(err))
	if isMediaRuntimeStale(err) {
		return worker.recordDerivativeOperationFailure(ctx, lease, mediaRuntimeStaleFailure(), summary)
	}
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeDerivativeOperationCancellation(ctx, lease, summary)
	}
	if errors.Is(err, catalog.ErrSourceAuthorityLost) {
		return worker.cancelDerivativeForLostSourceAuthority(ctx, lease, summary)
	}
	if errors.Is(err, catalog.ErrDerivativeTargetStale) || errors.Is(err, catalog.ErrConfigurationConflict) {
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.target_stale", Message: "media derivative operation target is no longer current", Retryable: false,
		}, summary)
	}
	if err != nil {
		if ctx.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return fmt.Errorf("complete media derivative operation: %w", err)
	}
	if completed.State != jobs.StateSucceeded {
		return fmt.Errorf("complete media derivative operation returned state %q", completed.State)
	}
	summary.Succeeded++
	return nil
}

func (worker *MediaWorker) recordDerivativeOperationInterruption(lease jobs.Lease, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return worker.recordDerivativeOperationFailure(cleanupContext, lease, jobs.Failure{
		Code: "media.worker_stopped", Message: "media worker stopped before derivative operation completion", Retryable: true,
	}, summary)
}

func (worker *MediaWorker) recordDerivativeOperationFailure(
	ctx context.Context,
	lease jobs.Lease,
	failure jobs.Failure,
	summary *MediaSummary,
) error {
	return recordDerivativeOperationFailureWith(ctx, lease, failure, summary, worker.catalog.FailDerivativeOperation)
}

func recordDerivativeOperationFailureWith(
	ctx context.Context,
	lease jobs.Lease,
	failure jobs.Failure,
	summary *MediaSummary,
	fail func(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error),
) error {
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	job, err := fail(cleanupContext, lease, failure)
	if err != nil {
		return fmt.Errorf("record media derivative operation failure: %w", err)
	}
	return countMediaFailure(job, summary)
}

func (worker *MediaWorker) abortDerivativeStage(store storage.ObjectStore, staged storage.StagedObject) {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = store.Abort(cleanupContext, staged)
}
