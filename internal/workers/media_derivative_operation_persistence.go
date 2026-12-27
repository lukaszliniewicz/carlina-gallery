package workers

import (
	"context"
	"errors"
	"fmt"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type stagedDerivativeOperationOutput struct {
	item     catalog.DerivativeOperationItem
	staged   storage.StagedObject
	artifact catalog.DerivativeArtifact
}

type derivativeOperationCommitError struct{ cause error }

func (*derivativeOperationCommitError) Error() string {
	return "media derivative could not be committed"
}
func (err *derivativeOperationCommitError) Unwrap() error { return err.cause }

// This executor owns at most one staged secondary output. The first output is
// always committed and published before the tail can be buffered. Publication
// remains individual, with the caller's current catalog and lease fences.
type derivativeOperationPersistence struct {
	store        storage.ObjectStore
	pair         storage.PairCommitter
	pending      *stagedDerivativeOperationOutput
	abort        func(storage.StagedObject)
	publish      func(context.Context, stagedDerivativeOperationOutput, storage.ObjectInfo) error
	unreferenced func(int)
}

func (p *derivativeOperationPersistence) write(ctx context.Context, output stagedDerivativeOperationOutput, buffer bool) error {
	if buffer && p.pair != nil {
		if p.pending != nil {
			p.abort(output.staged)
			return &derivativeOperationCommitError{cause: fmt.Errorf("a derivative output is already pending")}
		}
		p.pending = &output
		return nil
	}
	if p.pending == nil {
		return p.single(ctx, output)
	}
	first := *p.pending
	p.pending = nil
	commitContext, finish := observability.Start(ctx, observability.MediaCommit)
	objects, err := p.pair.CommitPair(commitContext,
		[2]storage.StagedObject{first.staged, output.staged},
		[2]string{first.artifact.ObjectKey, output.artifact.ObjectKey})
	finish(observability.OutcomeForError(err))
	p.abort(first.staged)
	p.abort(output.staged)
	if err != nil {
		return &derivativeOperationCommitError{cause: err}
	}
	for index, item := range [2]stagedDerivativeOperationOutput{first, output} {
		if err := p.publish(ctx, item, objects[index]); err != nil {
			p.unreferenced(2 - index)
			return err
		}
	}
	return nil
}

func (p *derivativeOperationPersistence) single(ctx context.Context, output stagedDerivativeOperationOutput) error {
	commitContext, finish := observability.Start(ctx, observability.MediaCommit)
	object, err := p.store.Commit(commitContext, output.staged, output.artifact.ObjectKey)
	finish(observability.OutcomeForError(err))
	p.abort(output.staged)
	if err != nil {
		return &derivativeOperationCommitError{cause: err}
	}
	if err := p.publish(ctx, output, object); err != nil {
		p.unreferenced(1)
		return err
	}
	return nil
}

// Preserve a completed secondary output when a subsequent transform fails.
// The normal publication callback still rejects cancellation or lost authority.
func (p *derivativeOperationPersistence) flush(ctx context.Context) error {
	if p.pending == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	output := *p.pending
	p.pending = nil
	return p.single(ctx, output)
}

func (p *derivativeOperationPersistence) abortPending() {
	if p.pending != nil {
		p.abort(p.pending.staged)
		p.pending = nil
	}
}

// Restrict batching to one complete small-JPEG card group. Partial resumes,
// mixed service levels, larger previews and other stores retain the ordinary
// per-target path. In particular, the first missing preview is never delayed.
func derivativeOperationPairCommitter(store storage.ObjectStore, items []catalog.DerivativeOperationItem) storage.PairCommitter {
	pair, ok := store.(storage.PairCommitter)
	if !ok || len(items) != 3 {
		return nil
	}
	var recipes uint8
	for _, item := range items {
		if item.Format.Key != "jpeg" || item.ServiceLevel != items[0].ServiceLevel ||
			item.Recipe.Width < 1 || item.Recipe.Height < 1 || item.Recipe.Width > 768 || item.Recipe.Height > 768 {
			return nil
		}
		var recipe uint8
		switch item.Recipe.Key {
		case "dense":
			recipe = 1
		case "catalogue":
			recipe = 2
		case "micro":
			recipe = 4
		default:
			return nil
		}
		if recipes&recipe != 0 {
			return nil
		}
		recipes |= recipe
	}
	return pair
}

func (worker *MediaWorker) recordDerivativeOperationPersistenceError(ctx, jobContext context.Context, lease jobs.Lease, summary *MediaSummary, err error) error {
	var commitError *derivativeOperationCommitError
	if errors.As(err, &commitError) {
		if jobContext.Err() != nil {
			return worker.recordDerivativeOperationInterruption(lease, summary)
		}
		return worker.recordDerivativeOperationFailure(ctx, lease, jobs.Failure{
			Code: "media.derivative_store", Message: "media derivative could not be committed", Retryable: true,
		}, summary)
	}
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
	if jobContext.Err() != nil {
		return worker.recordDerivativeOperationInterruption(lease, summary)
	}
	return fmt.Errorf("publish media derivative operation target: %w", err)
}
