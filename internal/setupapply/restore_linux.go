//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type restoreLinuxConfig struct {
	inspection       backupInspectionConfig
	lifecycle        InitialBaselineServiceLifecycle
	observeReadiness func(context.Context, InitialPlan, string) error
	convergeMedia    func(context.Context, InitialPlan, string) error
	transition       releaseTransitionConfig
	now              func() time.Time
	controller       BackupDatabaseController
}

func restoreInstalled(ctx context.Context, bundlePath, receiptPath string, controller BackupDatabaseController) (RestoreResult, error) {
	inspection := productionBackupInspectionConfig()
	transition := productionReleaseTransitionConfig()
	transition.publisher = inspection.publisher
	media := productionMediaStackConfig()
	media.publisher = inspection.publisher
	return restoreInstalledWithConfig(ctx, bundlePath, receiptPath, restoreLinuxConfig{
		inspection: inspection, lifecycle: NewInitialBaselineServiceLifecycleController(), controller: controller, transition: transition,
		observeReadiness: func(ctx context.Context, plan InitialPlan, revision string) error {
			result, err := observeCandidateReadiness(ctx, plan, revision, productionCandidateReadinessConfig())
			if err != nil || result.Status != CandidateReadinessStatusReady {
				return ErrUnavailable
			}
			return nil
		},
		convergeMedia: func(ctx context.Context, plan InitialPlan, operationID string) error {
			result, err := convergeReleaseMediaStackLocked(ctx, plan, operationID, mediaStackTargetRestoreCandidate, media)
			if err != nil || (result.Status != StatusCreated && result.Status != StatusUnchanged) {
				if err != nil {
					return err
				}
				return ErrUnavailable
			}
			return nil
		},
		now: func() time.Time { return time.Now().UTC() },
	})
}

func restoreInstalledWithConfig(ctx context.Context, bundlePath, receiptPath string, config restoreLinuxConfig) (RestoreResult, error) {
	result := RestoreResult{Database: RestoreStageNotApplicable, Files: RestoreStageNotApplicable,
		Release: RestoreStageNotApplicable, Lifecycle: RestoreStageNotApplicable}
	if ctx == nil || ctx.Err() != nil || config.controller == nil || config.lifecycle == nil || config.observeReadiness == nil || config.convergeMedia == nil || config.now == nil ||
		config.inspection.publisher.acquireLock == nil || config.inspection.publisher.syncFile == nil || config.inspection.publisher.syncDirectory == nil ||
		config.inspection.publisher.renameReplace == nil {
		return result, ErrUnavailable
	}
	backup, cleanup, err := authenticateInstalledBackup(ctx, bundlePath, receiptPath, config.inspection)
	if err != nil {
		return result, err
	}
	defer cleanup()
	result.BackupID = backup.manifest.BackupID
	// Installed restore mutates release state/link, media, database, managed
	// originals, and service lifecycle. authenticateInstalledBackup already
	// acquired and retained this one publisher flock through cleanup, so these
	// checks and mutations stay serialized without a non-reentrant second
	// flock acquisition on a distinct descriptor.
	if backup.lock == nil {
		return result, ErrLockUnavailable
	}
	if err := rejectIncompleteDefaultUninstallLocked(backup.plan, config.inspection.publisher); err != nil {
		return result, err
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(backup.plan, config.inspection.publisher); err != nil {
		return result, err
	}
	historical, err := prepareRestoreRelease(ctx, backup, config)
	if err != nil {
		return result, err
	}
	executable, archive, err := openAuthenticatedRestoreInputs(ctx, backup, config.inspection)
	if err != nil {
		return result, err
	}
	defer executable.Close() //nolint:errcheck
	defer archive.Close()    //nolint:errcheck
	if historical {
		if err := config.convergeMedia(ctx, backup.plan, backup.manifest.BackupID); err != nil {
			return result, normalizeActivationError(err)
		}
	}
	prepared, err := config.controller.RestoreDatabase(ctx, backup.plan.Authority.Installation, executable, archive, backup.manifest)
	if err != nil || (prepared.Status != RestoreDatabasePrepared && prepared.Status != RestoreDatabaseUnchanged) ||
		!restoreFactsMatchBackup(prepared.Facts, backup.manifest) {
		if err != nil {
			return result, err
		}
		return result, ErrRestorePending
	}
	files, err := prepareRestoreManagedOriginals(ctx, backup, config.inspection.publisher)
	if err != nil {
		return result, err
	}
	if _, err := config.lifecycle.StopInitialBaseline(ctx, backup.plan.Authority.Installation); err != nil {
		return result, ErrUnavailable
	}
	if err := restoreManagedCPUKey(ctx, backup, config.inspection.publisher); err != nil {
		return result, err
	}
	if historical {
		if _, err := switchPreparedReleaseLocked(ctx, backup.plan, backup.manifest.BackupID, setup.CandidatePurposeRestore, config.transition); err != nil {
			return result, err
		}
	}
	promoted, err := config.controller.PromoteDatabase(ctx, backup.plan.Authority.Installation, executable, archive, backup.manifest)
	if err != nil || (promoted.Status != RestoreDatabasePromoted && promoted.Status != RestoreDatabaseActivated) ||
		!restoreFactsMatchBackup(promoted.Facts, backup.manifest) {
		if err != nil {
			return result, err
		}
		return result, ErrRestorePending
	}
	result.Database = RestoreStageCompleted
	if err := promoteRestoreManagedOriginals(ctx, backup, files, config.inspection.publisher); err != nil {
		return result, err
	}
	result.Files = RestoreStageCompleted
	if err := startInitialBaseline(ctx, backup.plan.Authority.Installation, config.lifecycle); err != nil {
		return result, ErrRestorePending
	}
	if err := config.observeReadiness(ctx, backup.plan, backup.release.Revision); err != nil {
		return result, ErrRestorePending
	}
	if historical {
		if err := acceptHistoricalRestoreRelease(ctx, backup, config); err != nil {
			return result, err
		}
	}
	result.Release = RestoreStageCompleted
	result.Lifecycle = RestoreStageCompleted
	return result, nil
}

func openAuthenticatedRestoreInputs(ctx context.Context, backup authenticatedBackup, inspection backupInspectionConfig) (*os.File, *os.File, error) {
	if backup.release == nil {
		return nil, nil, ErrRestoreConflict
	}
	executable, err := openVerifiedBootstrapProofExecutable(ctx, backup.plan, backup.release, bootstrapProofConfig{publisher: inspection.publisher})
	if err != nil {
		return nil, nil, ErrRestoreConflict
	}
	archive, err := openAuthenticatedBackupDatabase(ctx, backup, inspection.publisher.root)
	if err != nil {
		_ = executable.Close()
		return nil, nil, err
	}
	return executable, archive, nil
}

func prepareRestoreRelease(ctx context.Context, backup authenticatedBackup, config restoreLinuxConfig) (bool, error) {
	want := backup.release
	if want == nil || config.transition.temporaryName == nil || config.transition.createSymlink == nil {
		return false, ErrUnavailable
	}
	stateBytes, stateVersion, state, err := readPublishState(backup.plan.Authority.Installation.ReleaseStateFile, config.inspection.publisher)
	if err != nil || state.Current == nil {
		return false, ErrRestoreConflict
	}
	if restoreRecordMatches(state.Current, want) && state.Candidate == nil {
		return false, verifyBootstrapProofCurrentLink(backup.plan.Authority.Installation, state.Current, config.transition)
	}
	if backup.manifest.RestoreProtocol != backupRestoreProtocol {
		return false, ErrRestoreConflict
	}
	target, err := prepareInstalledUpdateBundle(ctx, backup.plan, transitionRecordBinding(want), config.inspection.publisher)
	if err != nil {
		return false, err
	}
	defer target.close()
	if state.Candidate == nil {
		if err := verifyBootstrapProofCurrentLink(backup.plan.Authority.Installation, state.Current, config.transition); err != nil {
			return false, err
		}
		if _, _, err := reservePublishCandidate(ctx, stateBytes, stateVersion, state, target.manifest, target.digest, backup.manifest.BackupID, setup.CandidatePurposeRestore,
			backup.plan.Authority.Installation.ReleaseStateFile, config.inspection.publisher); err != nil {
			return false, normalizeRestoreReleaseError(err)
		}
		_, _, state, err = readPublishState(backup.plan.Authority.Installation.ReleaseStateFile, config.inspection.publisher)
		if err != nil {
			return false, err
		}
	}
	if !restoreCandidateMatches(state.Candidate, want, backup.manifest.BackupID) {
		return false, ErrRestoreConflict
	}
	if err := verifyRestoreReleaseLink(backup.plan.Authority.Installation, state, config.transition); err != nil {
		return false, err
	}
	return true, nil
}

func acceptHistoricalRestoreRelease(ctx context.Context, backup authenticatedBackup, config restoreLinuxConfig) error {
	document := backup.plan.Authority.Installation
	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config.inspection.publisher)
	if err != nil || !restoreCandidateMatches(state.Candidate, backup.release, backup.manifest.BackupID) {
		return ErrRestoreConflict
	}
	if state.Candidate.Phase == setup.CandidatePhaseSwitched {
		ready, encoded, err := readyTransitionSuccessor(state)
		if err != nil {
			return err
		}
		if _, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config.transition); err != nil {
			return err
		}
		state = ready
	} else if state.Candidate.Phase != setup.CandidatePhaseReady {
		return ErrRestoreConflict
	}
	acceptedAt, ok := acceptedCandidateTime(config.now)
	if !ok {
		return ErrUnavailable
	}
	_, encoded, err := acceptedTransitionSuccessor(state, acceptedAt)
	if err != nil {
		return err
	}
	stateBytes, stateVersion, actual, err := readPublishState(document.ReleaseStateFile, config.inspection.publisher)
	if err != nil || !restoreCandidateMatches(actual.Candidate, backup.release, backup.manifest.BackupID) || actual.Candidate.Phase != setup.CandidatePhaseReady {
		return ErrRestoreConflict
	}
	_, err = persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config.transition)
	return err
}

func verifyRestoreReleaseLink(document setup.InstallationDocument, state setup.ReleaseState, config releaseTransitionConfig) error {
	if state.Current == nil || state.Candidate == nil {
		return ErrRestoreConflict
	}
	oldTarget, candidateTarget, err := transitionTargets(document, state.Current, state.Candidate)
	if err != nil {
		return ErrRestoreConflict
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, config.publisher.root)
	if err != nil || !link.exists {
		return ErrRestoreConflict
	}
	switch state.Candidate.Phase {
	case setup.CandidatePhasePrepared:
		if !transitionTargetMatches(link.target, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
			return ErrRestoreConflict
		}
	case setup.CandidatePhaseSwitched, setup.CandidatePhaseReady:
		if !transitionTargetMatches(link.target, "", "", candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
			return ErrRestoreConflict
		}
	default:
		return ErrRestoreConflict
	}
	return nil
}

func restoreRecordMatches(first, second *setup.ReleaseRecord) bool {
	return first != nil && second != nil && first.Revision == second.Revision && first.ManifestSHA256 == second.ManifestSHA256 &&
		first.SchemaMin == second.SchemaMin && first.SchemaMax == second.SchemaMax
}

func restoreCandidateMatches(candidate *setup.CandidateRelease, target *setup.ReleaseRecord, operationID string) bool {
	return candidate != nil && target != nil && candidate.OperationID == operationID && candidate.Revision == target.Revision &&
		candidate.ManifestSHA256 == target.ManifestSHA256 && candidate.SchemaMin == target.SchemaMin && candidate.SchemaMax == target.SchemaMax &&
		candidate.Purpose == setup.CandidatePurposeRestore
}

func normalizeRestoreReleaseError(err error) error {
	if errors.Is(err, ErrInvalidInput) {
		return ErrRestoreConflict
	}
	return err
}
