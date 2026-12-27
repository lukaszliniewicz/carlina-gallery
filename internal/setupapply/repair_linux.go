//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const repairServiceObservationTimeout = 30 * time.Second

type repairLinuxSource struct {
	plan    InitialPlan
	current *setup.ReleaseRecord
}

type repairLinuxConfig struct {
	publisher      releasePublisherConfig
	transition     releaseTransitionConfig
	runtime        runtimeFilesConfig
	lifecycle      InitialBaselineServiceLifecycle
	readiness      candidateReadinessConfig
	observe        func(context.Context) (bool, error)
	observeFor     func(context.Context, setup.InstallationDocument) (bool, error)
	installLocalAI func(context.Context) (InitialApplyStageStatus, error)
	verifyLocalAI  func(context.Context) error
}

func repairInstalled(ctx context.Context) (RepairResult, error) {
	return repairInstalledWithLinuxConfig(ctx, productionRepairLinuxConfig())
}

func productionRepairLinuxConfig() repairLinuxConfig {
	publisher := productionReleasePublisherConfig()
	return repairLinuxConfig{
		publisher:  publisher,
		transition: productionReleaseTransitionConfig(),
		runtime:    productionRuntimeFilesConfig(),
		lifecycle:  NewInitialBaselineServiceLifecycleController(),
		readiness:  productionCandidateReadinessConfig(),
		observeFor: observeRepairBaselineLifecycleFor, installLocalAI: installManagedCPU, verifyLocalAI: cpuinstall.Verify,
	}
}

func repairInstalledWithLinuxConfig(ctx context.Context, linux repairLinuxConfig) (RepairResult, error) {
	config := repairConfig{
		acquireLock: func(ctx context.Context) (initialApplyLock, error) {
			if linux.publisher.acquireLock == nil {
				return nil, ErrUnavailable
			}
			return linux.publisher.acquireLock(ctx)
		},
		prepare: func(ctx context.Context) (repairSource, error) {
			return prepareInstalledRepair(ctx, linux)
		},
		readiness: func(ctx context.Context, source repairSource) error {
			selected, ok := source.opaque.(repairLinuxSource)
			if !ok || selected.current == nil {
				return ErrUnavailable
			}
			if selected.plan.Authority.Installation.LocalAI && (linux.verifyLocalAI == nil || linux.verifyLocalAI(ctx) != nil) {
				return ErrUnavailable
			}
			result, err := observeCandidateReadiness(ctx, selected.plan, selected.current.Revision, linux.readiness)
			if err != nil {
				return err
			}
			if result.Status != CandidateReadinessStatusReady {
				return ErrUnavailable
			}
			return nil
		},
		repairRuntime: func(ctx context.Context, source repairSource) (RepairStageStatus, error) {
			selected, ok := source.opaque.(repairLinuxSource)
			if !ok {
				return RepairStageNotApplicable, ErrUnavailable
			}
			if selected.plan.Authority.Installation.LocalAI {
				if linux.installLocalAI == nil {
					return RepairStageNotApplicable, ErrUnavailable
				}
				if _, err := linux.installLocalAI(ctx); err != nil {
					return RepairStageNotApplicable, err
				}
			}
			result, err := convergeRuntimeFilesLocked(ctx, selected.plan, linux.runtime)
			if err != nil {
				return RepairStageNotApplicable, err
			}
			return repairRuntimeStatus(result)
		},
		quiesce: func(ctx context.Context, source repairSource) error {
			selected, ok := source.opaque.(repairLinuxSource)
			if !ok || linux.lifecycle == nil {
				return ErrUnavailable
			}
			if _, err := linux.lifecycle.DaemonReloadInitialBaseline(ctx, selected.plan.Authority.Installation); err != nil {
				return err
			}
			_, err := linux.lifecycle.StopInitialBaseline(ctx, selected.plan.Authority.Installation)
			return err
		},
		repairLink: func(ctx context.Context, source repairSource) (RepairStageStatus, error) {
			selected, ok := source.opaque.(repairLinuxSource)
			if !ok {
				return RepairStageNotApplicable, ErrUnavailable
			}
			return repairAcceptedCurrentLink(ctx, selected, linux.transition)
		},
		start: func(ctx context.Context, source repairSource) error {
			selected, ok := source.opaque.(repairLinuxSource)
			if !ok || linux.lifecycle == nil {
				return ErrUnavailable
			}
			if _, err := linux.lifecycle.EnableInitialBaseline(ctx, selected.plan.Authority.Installation); err != nil {
				return err
			}
			_, err := linux.lifecycle.StartInitialBaseline(ctx, selected.plan.Authority.Installation)
			return err
		},
	}
	return repairInstalledWithConfig(ctx, config)
}

func prepareInstalledRepair(ctx context.Context, config repairLinuxConfig) (repairSource, error) {
	if ctx == nil || ctx.Err() != nil || config.lifecycle == nil || (config.observe == nil && config.observeFor == nil) ||
		config.runtime.isRoot == nil || (config.runtime.requireRoot && !config.runtime.isRoot()) {
		return repairSource{}, ErrUnavailable
	}
	plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil || state.Current == nil || state.Candidate != nil {
		if err != nil {
			return repairSource{}, err
		}
		return repairSource{}, ErrConflict
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return repairSource{}, err
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, config.publisher); err != nil {
		return repairSource{}, err
	}
	if err := verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), config.transition); err != nil {
		return repairSource{}, err
	}
	runtimeExact, err := preflightRepairRuntime(plan, config.runtime)
	if err != nil {
		return repairSource{}, err
	}
	linkExact, err := preflightRepairCurrentLink(plan.Authority.Installation, state.Current, config.transition)
	if err != nil {
		return repairSource{}, err
	}
	var lifecycleHealthy bool
	if config.observeFor != nil {
		lifecycleHealthy, err = config.observeFor(ctx, plan.Authority.Installation)
	} else {
		lifecycleHealthy, err = config.observe(ctx)
	}
	if err != nil {
		return repairSource{}, ErrUnavailable
	}
	selected := repairLinuxSource{plan: plan, current: copyPublishRecord(state.Current)}
	return repairSource{opaque: selected, runtimeExact: runtimeExact, linkExact: linkExact, lifecycleHealthy: lifecycleHealthy}, nil
}

func preflightRepairRuntime(plan InitialPlan, config runtimeFilesConfig) (bool, error) {
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return false, err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return false, err
	}
	exact := true
	for _, artifact := range artifacts {
		parent, err := openRuntimeParent(artifact, config)
		if err != nil {
			return false, err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, config.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil {
			return false, inspectErr
		}
		if closeErr != nil {
			return false, ErrUnavailable
		}
		exact = exact && status == RuntimeStatusUnchanged
	}
	return exact, nil
}

func preflightRepairCurrentLink(document setup.InstallationDocument, current *setup.ReleaseRecord, config releaseTransitionConfig) (bool, error) {
	desired, err := canonicalTransitionTarget(document, current.Revision)
	if err != nil {
		return false, err
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent) //nolint:errcheck
	observed, err := observeTransitionLink(parent, name, config.publisher.root)
	if err != nil {
		return false, err
	}
	absolute := transitionRecordAbsoluteTarget(document, current)
	return observed.exists && transitionTargetMatches(observed.target, desired, absolute, "", ""), nil
}

func repairAcceptedCurrentLink(ctx context.Context, source repairLinuxSource, config releaseTransitionConfig) (RepairStageStatus, error) {
	if source.current == nil || source.current.OperationID == "" {
		return RepairStageNotApplicable, ErrConflict
	}
	document := source.plan.Authority.Installation
	desired, err := canonicalTransitionTarget(document, source.current.Revision)
	if err != nil {
		return RepairStageNotApplicable, err
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return RepairStageNotApplicable, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := cleanupInterruptedTransitionTemps(ctx, parent, source.current.OperationID, desired, config); err != nil {
		return RepairStageNotApplicable, err
	}
	observed, err := observeTransitionLink(parent, name, config.publisher.root)
	if err != nil {
		return RepairStageNotApplicable, err
	}
	absolute := transitionRecordAbsoluteTarget(document, source.current)
	status, err := ensureTransitionLink(ctx, parent, name, observed, desired, absolute, source.current.OperationID, config)
	if err != nil {
		return RepairStageNotApplicable, err
	}
	if status == ReleaseTransitionStatusUnchanged {
		return RepairStageUnchanged, nil
	}
	if status == ReleaseTransitionStatusUpdated {
		return RepairStageCompleted, nil
	}
	return RepairStageNotApplicable, ErrUnavailable
}

func repairRuntimeStatus(result RuntimeFilesResult) (RepairStageStatus, error) {
	statuses := []RuntimeStatus{result.Environment, result.APIUnit, result.SourceWorkerUnit, result.MediaWorkerUnit, result.CredentialUnit}
	if result.ModelUnit != "" || result.EmbeddingWorkerUnit != "" {
		statuses = append(statuses, result.ModelUnit, result.EmbeddingWorkerUnit)
	}
	allUnchanged := true
	for _, status := range statuses {
		switch status {
		case RuntimeStatusUnchanged:
		case RuntimeStatusCreated, RuntimeStatusUpdated:
			allUnchanged = false
		default:
			return RepairStageNotApplicable, ErrUnavailable
		}
	}
	if allUnchanged {
		return RepairStageUnchanged, nil
	}
	return RepairStageCompleted, nil
}

func observeRepairBaselineLifecycleFor(ctx context.Context, document setup.InstallationDocument) (bool, error) {
	names, err := runtimecontract.InitialBaselineLifecycleUnitsFor(document)
	if err != nil {
		return false, ErrInvalidInput
	}
	return observeRepairUnits(ctx, names)
}
func observeRepairUnits(ctx context.Context, names []string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, ErrUnavailable
	}
	healthy := true
	for _, unit := range names {
		unitHealthy, err := observeRepairService(ctx, unit)
		if err != nil {
			return false, err
		}
		healthy = healthy && unitHealthy
	}
	return healthy, nil
}

func observeRepairService(ctx context.Context, unit string) (bool, error) {
	known := unit == runtimecontract.ModelUnitName || unit == runtimecontract.EmbeddingWorkerUnitName
	for _, candidate := range runtimecontract.InitialBaselineLifecycleUnits() {
		known = known || unit == candidate
	}
	if !known {
		return false, ErrUnavailable
	}
	commandContext, cancel := context.WithTimeout(ctx, repairServiceObservationTimeout)
	defer cancel()
	stdout := newInitialBaselineBoundedOutput(maxInitialBaselineCommandOutput)
	stderr := newInitialBaselineBoundedOutput(maxInitialBaselineCommandOutput)
	command := exec.CommandContext(commandContext, initialBaselineSystemctlCommand, "--no-pager", "show",
		"--property=LoadState", "--property=UnitFileState", "--property=ActiveState", unit)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil || commandContext.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return false, ErrUnavailable
	}
	return parseRepairServiceObservation(stdout.data)
}

func parseRepairServiceObservation(output []byte) (bool, error) {
	if len(output) == 0 || !bytes.HasSuffix(output, []byte("\n")) {
		return false, ErrUnavailable
	}
	values := map[string]string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(output), "\n"), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || seen[key] {
			return false, ErrUnavailable
		}
		switch key {
		case "LoadState", "UnitFileState", "ActiveState":
			values[key] = value
			seen[key] = true
		default:
			return false, ErrUnavailable
		}
	}
	if len(values) != 3 {
		return false, ErrUnavailable
	}
	return values["LoadState"] == "loaded" && values["UnitFileState"] == "enabled" && values["ActiveState"] == "active", nil
}
