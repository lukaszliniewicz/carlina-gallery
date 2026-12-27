package setupapply

import (
	"context"
	"path/filepath"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// UpdateStageStatus is the closed outcome of one signed update stage. It
// deliberately carries no release identity, operation identifier, path,
// command output, or host diagnostic.
type UpdateStageStatus string

const (
	UpdateStageNotApplicable UpdateStageStatus = "not_applicable"
	UpdateStageCompleted     UpdateStageStatus = "completed"
	UpdateStageUnchanged     UpdateStageStatus = "unchanged"
)

// UpdateResult reports only the three durable update stages. A non-nil error
// means a rerun or explicit recovery must re-observe protected release state;
// it never implies that an automatic rollback occurred.
type UpdateResult struct {
	Release    UpdateStageStatus
	Media      UpdateStageStatus
	Activation UpdateStageStatus
}

// ApplyUpdate authenticates and applies one local unpacked signed release
// against the fixed installed setup authority. Callers select only the source
// directory; trust, operation identity, current/previous release, filesystem,
// lock, lifecycle, database policy, and service commands remain derived from
// protected installed state.
//
// Rollback is intentionally not expressed through this path: ApplyRollback
// derives its target from protected previous-release state and accepts no
// caller-selected artifact.
func ApplyUpdate(ctx context.Context, sourceDirectory string, initializer ReleaseDatabaseInitializer) (UpdateResult, error) {
	return applyUpdateProduction(ctx, sourceDirectory, initializer)
}

// RecoverUpdate reconciles an interrupted switched/forward/ready update. A
// forward candidate is resumed rather than restoring its predecessor. It
// derives the candidate operation exclusively from protected state and reuses
// the lifecycle-aware recovery path; callers provide no release, operation,
// trust, link, service, or database value.
func RecoverUpdate(ctx context.Context, runner ReleaseDatabaseInitializer) (ReleaseTransitionResult, error) {
	return recoverUpdateProduction(ctx, runner)
}

// ordinaryUpdateRecoveryCandidate is the closed public-recovery admission.
// Restore and media-stack rollback candidates remain deliberately excluded:
// forward is an ordinary-update-only phase.
func ordinaryUpdateRecoveryCandidate(candidate *setup.CandidateRelease) bool {
	return candidate != nil && candidate.Purpose == "" &&
		(candidate.Phase == setup.CandidatePhaseSwitched || candidate.Phase == setup.CandidatePhaseForward || candidate.Phase == setup.CandidatePhaseReady)
}

// ApplyRollback reactivates the exact previously accepted immutable release.
// It accepts no path or release identity: the target comes only from protected
// release state and receives a fresh internal operation ID unless an exact
// rollback candidate is already resumable.
func ApplyRollback(ctx context.Context, initializer ReleaseDatabaseInitializer) (UpdateResult, error) {
	return applyRollbackProduction(ctx, initializer)
}

type updateProgress uint8

const (
	updateNeedsPublish updateProgress = iota + 1
	updateNeedsActivation
	updateAccepted
)

type updateSource struct {
	plan   InitialPlan
	opaque any
	close  func()
}

type updateConfig struct {
	prepareSource   func(context.Context, string) (updateSource, error)
	acquireLock     func(context.Context) (initialApplyLock, error)
	selectOperation func(context.Context, updateSource) (string, updateProgress, error)
	publishRelease  func(context.Context, updateSource, string) (UpdateStageStatus, error)
	convergeMedia   func(context.Context, updateSource, string) (UpdateStageStatus, error)
	activate        func(context.Context, updateSource, string) (UpdateStageStatus, error)
	// finalize is intentionally optional so the ordinary release-update state
	// machine remains unchanged. The sealed media-stack migration uses it only
	// to close an already accepted candidate's retained-old marker after a
	// crash between release acceptance and marker durability.
	finalize func(context.Context, updateSource, string) (UpdateStageStatus, error)
}

func applyUpdateWithConfig(ctx context.Context, sourceDirectory string, config updateConfig) (UpdateResult, error) {
	result := newUpdateResult()
	if !filepath.IsAbs(sourceDirectory) || filepath.Clean(sourceDirectory) != sourceDirectory || sourceDirectory == "/" {
		return result, ErrInvalidInput
	}
	if ctx == nil || ctx.Err() != nil {
		return result, ErrUnavailable
	}
	if config.prepareSource == nil || config.acquireLock == nil || config.selectOperation == nil || config.publishRelease == nil ||
		config.convergeMedia == nil || config.activate == nil {
		return result, ErrUnavailable
	}

	source, err := config.prepareSource(ctx, sourceDirectory)
	if err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if source.close != nil {
		defer source.close()
	}
	return applyPreparedUpdateWithConfig(ctx, source, config)
}

func applyPreparedUpdateWithConfig(ctx context.Context, source updateSource, config updateConfig) (UpdateResult, error) {
	result := newUpdateResult()
	if ctx == nil || ctx.Err() != nil || config.acquireLock == nil || config.selectOperation == nil || config.publishRelease == nil ||
		config.convergeMedia == nil || config.activate == nil {
		return result, ErrUnavailable
	}
	if err := validateInitialPlan(source.plan); err != nil {
		return result, ErrConflict
	}
	if err := checkInitialApplyContext(ctx); err != nil {
		return result, err
	}

	lock, err := config.acquireLock(ctx)
	if err != nil || lock == nil {
		return result, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	operationID, progress, err := config.selectOperation(ctx, source)
	if err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if operationID == "" {
		return result, ErrUnavailable
	}

	switch progress {
	case updateAccepted:
		result.Release = UpdateStageUnchanged
		if config.finalize != nil {
			if result.Media, err = runUpdateStage(ctx, source, operationID, config.finalize); err != nil {
				return result, err
			}
		}
		return result, nil
	case updateNeedsPublish:
		if result.Release, err = runUpdateStage(ctx, source, operationID, config.publishRelease); err != nil {
			return result, err
		}
		if result.Media, err = runUpdateStage(ctx, source, operationID, config.convergeMedia); err != nil {
			return result, err
		}
		if result.Activation, err = runUpdateStage(ctx, source, operationID, config.activate); err != nil {
			return result, err
		}
		return result, nil
	case updateNeedsActivation:
		result.Release = UpdateStageUnchanged
		if result.Activation, err = runUpdateStage(ctx, source, operationID, config.activate); err != nil {
			return result, err
		}
		return result, nil
	default:
		return result, ErrUnavailable
	}
}

func runUpdateStage(
	ctx context.Context,
	source updateSource,
	operationID string,
	run func(context.Context, updateSource, string) (UpdateStageStatus, error),
) (UpdateStageStatus, error) {
	if err := checkInitialApplyContext(ctx); err != nil {
		return UpdateStageNotApplicable, err
	}
	status, err := run(ctx, source, operationID)
	if err != nil {
		return UpdateStageNotApplicable, normalizeInitialApplyError(err)
	}
	if status != UpdateStageCompleted && status != UpdateStageUnchanged {
		return UpdateStageNotApplicable, ErrUnavailable
	}
	return status, nil
}

func newUpdateResult() UpdateResult {
	return UpdateResult{Release: UpdateStageNotApplicable, Media: UpdateStageNotApplicable, Activation: UpdateStageNotApplicable}
}
