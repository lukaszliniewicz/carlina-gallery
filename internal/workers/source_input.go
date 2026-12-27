package workers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const sourceInputRetryDelay = 2 * time.Second

var errMediaSourceInputRelease = errors.New("media source input hold release failed")

// releaseMediaSourceInput runs from a function defer so any native decoder or
// batch cleanup registered later runs first. Keep catalog/storage diagnostics
// out of the worker's aggregate error surface.
func releaseMediaSourceInput(result *error, repository *catalog.Repository, hold *catalog.SourceInputHold) {
	if result == nil || repository == nil || hold == nil {
		return
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := repository.ReleaseSourceInput(cleanupContext, *hold); err != nil {
		*result = errors.Join(*result, errMediaSourceInputRelease)
	}
}

func (worker *MediaWorker) deferMediaSourceInput(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure, summary *MediaSummary,
) error {
	job, err := worker.jobs.DeferFor(ctx, lease, failure, sourceInputRetryDelay)
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeMediaSourceInputCancellation(lease, summary)
	}
	if err != nil {
		return fmt.Errorf("defer media source input: %w", err)
	}
	return countMediaFailure(job, summary)
}

func (worker *MediaWorker) recordMediaSourceInputAcquireError(ctx context.Context, lease jobs.Lease,
	err error, summary *MediaSummary, recordFailure func(context.Context, jobs.Failure) error,
) error {
	if errors.Is(err, jobs.ErrCancellationRequested) {
		return worker.acknowledgeMediaSourceInputCancellation(lease, summary)
	}
	switch {
	case errors.Is(err, catalog.ErrSourceInputUnavailable):
		return worker.deferMediaSourceInput(ctx, lease, jobs.Failure{
			Code: "media.source_input_unavailable", Message: "temporary source input is unavailable", Retryable: true,
		}, summary)
	case errors.Is(err, catalog.ErrSourceInputCapacity):
		return worker.deferMediaSourceInput(ctx, lease, jobs.Failure{
			Code: "media.source_input_capacity", Message: "temporary source input capacity is exhausted", Retryable: true,
		}, summary)
	default:
		return recordFailure(ctx, mediaSourceInputAcquireFailure(err))
	}
}

func (worker *MediaWorker) acknowledgeMediaSourceInputCancellation(lease jobs.Lease, summary *MediaSummary) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := worker.jobs.AcknowledgeCancellation(cleanupContext, lease)
	if err != nil {
		return fmt.Errorf("acknowledge media source input cancellation: %w", err)
	}
	if job.State != jobs.StateCancelled {
		return fmt.Errorf("media source input cancellation returned state %q", job.State)
	}
	summary.Cancelled++
	return nil
}

func mediaSourceInputAcquireFailure(err error) jobs.Failure {
	switch {
	case isMediaRuntimeStale(err):
		return mediaRuntimeStaleFailure()
	case errors.Is(err, catalog.ErrSourceAuthorityLost), errors.Is(err, catalog.ErrNotFound),
		errors.Is(err, catalog.ErrInvalidSourceInput), errors.Is(err, catalog.ErrSourceVersionChanged),
		errors.Is(err, catalog.ErrDerivativeTargetStale), errors.Is(err, catalog.ErrConfigurationConflict):
		return jobs.Failure{Code: "media.target_invalid", Message: "media source target is invalid", Retryable: false}
	default:
		return jobs.Failure{Code: "media.source_input_unavailable", Message: "temporary source input is unavailable", Retryable: true}
	}
}
