package setupapply

import (
	"context"
	"errors"
)

// RepairStageStatus is the closed outcome of one bounded derived-state repair
// stage. Repair never reports paths, release identities, service output, or
// protected document content.
type RepairStageStatus string

const (
	RepairStageNotApplicable RepairStageStatus = "not_applicable"
	RepairStageUnchanged     RepairStageStatus = "unchanged"
	RepairStageCompleted     RepairStageStatus = "completed"
)

// RepairResult contains only the four derived stages that setup repair may
// mutate. Installation authority, keys, PostgreSQL, release records, backups,
// and immutable release trees are deliberately absent.
type RepairResult struct {
	Runtime   RepairStageStatus
	Link      RepairStageStatus
	Lifecycle RepairStageStatus
	Readiness RepairStageStatus
}

// RepairInstalled repairs only deterministic runtime files, the accepted
// current link, and the fixed service lifecycle, then proves loopback
// readiness. It derives every value from protected installed authority and
// accepts no caller-selected path, release, unit, or operation identity.
func RepairInstalled(ctx context.Context) (RepairResult, error) {
	return repairInstalled(ctx)
}

type repairSource struct {
	opaque           any
	runtimeExact     bool
	linkExact        bool
	lifecycleHealthy bool
}

type repairConfig struct {
	acquireLock   func(context.Context) (initialApplyLock, error)
	prepare       func(context.Context) (repairSource, error)
	readiness     func(context.Context, repairSource) error
	repairRuntime func(context.Context, repairSource) (RepairStageStatus, error)
	quiesce       func(context.Context, repairSource) error
	repairLink    func(context.Context, repairSource) (RepairStageStatus, error)
	start         func(context.Context, repairSource) error
}

func repairInstalledWithConfig(ctx context.Context, config repairConfig) (RepairResult, error) {
	result := RepairResult{Runtime: RepairStageNotApplicable, Link: RepairStageNotApplicable,
		Lifecycle: RepairStageNotApplicable, Readiness: RepairStageNotApplicable}
	if ctx == nil || ctx.Err() != nil || config.acquireLock == nil || config.prepare == nil || config.readiness == nil ||
		config.repairRuntime == nil || config.quiesce == nil || config.repairLink == nil || config.start == nil {
		return result, ErrUnavailable
	}
	lock, err := config.acquireLock(ctx)
	if err != nil || lock == nil {
		return result, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	source, err := config.prepare(ctx)
	if err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if source.runtimeExact && source.linkExact && source.lifecycleHealthy {
		readinessErr := config.readiness(ctx, source)
		if readinessErr == nil {
			result.Runtime = RepairStageUnchanged
			result.Link = RepairStageUnchanged
			result.Lifecycle = RepairStageUnchanged
			result.Readiness = RepairStageCompleted
			return result, nil
		}
		if !errors.Is(readinessErr, ErrUnavailable) {
			return result, normalizeInitialApplyError(readinessErr)
		}
	}
	if result.Runtime, err = config.repairRuntime(ctx, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if err := config.quiesce(ctx, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if result.Link, err = config.repairLink(ctx, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if err := config.start(ctx, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	result.Lifecycle = RepairStageCompleted
	if err := config.readiness(ctx, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	result.Readiness = RepairStageCompleted
	return result, nil
}
