package workers

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// somebodyWaits says whether a job is for somebody in front of a screen. New photos
// come first in the queue as well, but there can be thousands of them.
func somebodyWaits(job jobs.Job) bool {
	return job.Priority >= previews.PriorityNext && job.Kind != mediaInspectionJobKind
}

// reserveMemory waits until there is memory for a photo. A photo that needs more than
// there is, or nobody knows how much, is read while no other is, apart from those
// that somebody waits for. So is one for which the memory was not enough before:
// its estimate was wrong, and it would take others down with it again.
func (worker *MediaWorker) reserveMemory(ctx context.Context, job jobs.Job, bytes int64) (release func(), resultErr error) {
	ctx, finish := observability.Start(ctx, observability.MediaAdmission)
	defer func() { finish(observability.OutcomeForError(resultErr)) }()

	memory := worker.options.Memory
	alone := bytes < 1 || bytes > memory.Shared
	if !alone && job.AttemptCount > 1 {
		failed, err := worker.jobs.HasFailedWith(ctx, job, media.CodeToolResources)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		alone = failed || err != nil
	}
	if alone {
		bytes = memory.Shared
	}
	budget := worker.sharedMemory
	if somebodyWaits(job) && bytes <= memory.Waited {
		if budget.TryAcquire(bytes) {
			return func() { budget.Release(bytes) }, nil
		}
		budget = worker.waitedMemory
	}
	if budget == worker.sharedMemory {
		worker.waiting.Add(1)
		defer worker.waiting.Add(-1)
	}
	if err := budget.Acquire(ctx, bytes); err != nil {
		return nil, err
	}
	return func() { budget.Release(bytes) }, nil
}

// reserveForModel gets memory for something that every photo goes before. It returns
// nothing if photos need the memory now. With more than there is, no photo is read
// meanwhile, apart from those that somebody waits for.
func (worker *MediaWorker) reserveForModel(bytes int64) (release func()) {
	bytes = min(bytes, worker.options.Memory.Shared)
	if !worker.sharedMemory.TryAcquire(bytes) {
		return nil
	}
	return func() { worker.sharedMemory.Release(bytes) }
}

// sourceWithinActiveRuntimeLimits stops photos that were read under other limits
// before they are decoded for previews. Only small unit tests leave the limits
// at zero.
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
