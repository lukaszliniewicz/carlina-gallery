package workers

import (
	"context"
	"fmt"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

func (worker *MediaWorker) reserveDecode(ctx context.Context, bytes int64) (release func(), resultErr error) {
	ctx, finish := observability.Start(ctx, observability.MediaAdmission)
	defer func() { finish(observability.OutcomeForError(resultErr)) }()

	if bytes < 1 || bytes > worker.options.MaximumDecodeBytes {
		return nil, fmt.Errorf("media decode reservation is outside the configured budget")
	}
	if err := worker.decodeBudget.Acquire(ctx, bytes); err != nil {
		return nil, err
	}
	return func() { worker.decodeBudget.Release(bytes) }, nil
}

func (worker *MediaWorker) reserveDerivativeDecode(ctx context.Context, width, height int) (func(), error) {
	estimate, err := media.EstimateDerivativeDecodeMemory(width, height)
	if err != nil {
		return nil, err
	}
	return worker.reserveDerivativeDecodeBytes(ctx, estimate)
}

func (worker *MediaWorker) reserveDerivativeDecodeBytes(ctx context.Context, bytes int64) (func(), error) {
	if bytes > worker.derivativeDecodeLimit() {
		return nil, fmt.Errorf("media derivative decode reservation would consume inspection headroom")
	}
	return worker.reserveDecode(ctx, bytes)
}

func (worker *MediaWorker) reserveInspectionDecode(ctx context.Context) (release func(), resultErr error) {
	ctx, finish := observability.Start(ctx, observability.MediaAdmission)
	defer func() { finish(observability.OutcomeForError(resultErr)) }()

	bytes := worker.options.MaximumDecodeBytes
	if worker.options.MaximumConcurrentJobs >= 2 {
		bytes = mediaruntime.InspectionDecodeReservationBytes
	}
	if worker.inspectionBudget == nil {
		return nil, fmt.Errorf("media inspection decode budget is not configured")
	}
	if worker.options.MaximumConcurrentJobs >= 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if worker.inspectionBudget.TryAcquire(bytes) {
			if err := ctx.Err(); err != nil {
				worker.inspectionBudget.Release(bytes)
				return nil, err
			}
			return func() { worker.inspectionBudget.Release(bytes) }, nil
		}
		if worker.decodeBudget != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if worker.decodeBudget.TryAcquire(bytes) {
				if err := ctx.Err(); err != nil {
					worker.decodeBudget.Release(bytes)
					return nil, err
				}
				return func() { worker.decodeBudget.Release(bytes) }, nil
			}
		}
	}
	if err := worker.inspectionBudget.Acquire(ctx, bytes); err != nil {
		return nil, err
	}
	return func() { worker.inspectionBudget.Release(bytes) }, nil
}

func (worker *MediaWorker) derivativeDecodeLimit() int64 {
	if worker.options.MaximumConcurrentJobs < 2 {
		return worker.options.MaximumDecodeBytes
	}
	return worker.options.MaximumDecodeBytes - mediaruntime.InspectionDecodeReservationBytes
}

// sourceWithinActiveRuntimeLimits gates sources inspected under an older
// runtime before any derivative-oriented native decode. Zero limits are used
// only by focused legacy unit fixtures; production MediaOptions always carry
// the resolved immutable runtime profile values.
func (worker *MediaWorker) sourceWithinActiveRuntimeLimits(width, height int) bool {
	if worker.options.MaximumSourcePixels == 0 && worker.options.MaximumSourceDimension == 0 {
		return true
	}
	if width < 1 || height < 1 || width > worker.options.MaximumSourceDimension || height > worker.options.MaximumSourceDimension {
		return false
	}
	return int64(width) <= worker.options.MaximumSourcePixels/int64(height)
}

func activeRuntimeSourceLimitFailure() jobs.Failure {
	return jobs.Failure{
		Code: "media.runtime_source_limits", Message: "media source exceeds active runtime limits", Retryable: false,
	}
}
