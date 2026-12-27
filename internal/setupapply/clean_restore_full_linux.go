//go:build linux

package setupapply

import (
	"context"
	"errors"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type cleanRestoreFullConfig struct {
	prepare        cleanRestoreCoordinatorConfig
	lifecycle      InitialBaselineServiceLifecycle
	media          mediaStackConfig
	runtime        runtimeFilesConfig
	transition     releaseTransitionConfig
	readiness      func(context.Context, InitialPlan, string) (CandidateReadinessResult, error)
	now            func() time.Time
	bootstrap      bootstrapProofConfig
	issuer         BootstrapProofIssuer
	installLocalAI func(context.Context) (InitialApplyStageStatus, error)
	verifyLocalAI  func(context.Context) error
}

type cleanRestoreProgress uint8

const (
	cleanRestoreProgressFresh cleanRestoreProgress = iota + 1
	cleanRestoreProgressPrepared
	cleanRestoreProgressSwitched
	cleanRestoreProgressReady
	cleanRestoreProgressAccepted
)

func restoreCleanHost(ctx context.Context, bundlePath, receiptPath, releaseDirectory string,
	controller CleanRestoreDatabaseController, issuer BootstrapProofIssuer,
) (RestoreResult, error) {
	publisher := productionReleasePublisherConfig()
	media := productionMediaStackConfig()
	media.publisher = publisher
	runtime := productionRuntimeFilesConfig()
	transition := productionReleaseTransitionConfig()
	transition.publisher = publisher
	bootstrap := productionBootstrapProofConfig()
	bootstrap.publisher = publisher
	return restoreCleanHostWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, cleanRestoreFullConfig{
		prepare: cleanRestoreCoordinatorConfig{
			authority: productionCleanRestoreAuthorityConfig(), controller: controller,
			verifyAuthority: func(ctx context.Context, backup authenticatedCleanRestore, authority cleanRestoreAuthorityConfig) (userObservation, error) {
				return verifyCleanRestoreAuthorityForRuntimeResume(ctx, backup, authority, runtime)
			},
		},
		installLocalAI: installManagedCPU, verifyLocalAI: cpuinstall.Verify,
		lifecycle: NewInitialBaselineServiceLifecycleController(), media: media, runtime: runtime, transition: transition,
		readiness: ObserveCandidateReadiness, now: func() time.Time { return time.Now().UTC() }, bootstrap: bootstrap, issuer: issuer,
	})
}

// restoreCleanHostWithConfig retains all injected seams privately for tests.
// The public API cannot choose a release source beyond the admitted directory,
// or any command, lock, trust, operation identifier, or filesystem policy.
func restoreCleanHostWithConfig(ctx context.Context, bundlePath, receiptPath, releaseDirectory string,
	config cleanRestoreFullConfig,
) (RestoreResult, error) {
	result := newCleanHostRestoreResult()
	if ctx == nil || ctx.Err() != nil || config.prepare.controller == nil || config.lifecycle == nil || config.readiness == nil || config.now == nil ||
		!validCleanRestoreAuthorityConfig(config.prepare.authority) || !validCleanRestoreFullConfig(config) {
		return result, ErrUnavailable
	}
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, config.prepare.authority.admission)
	if err != nil {
		return result, normalizeCleanRestoreError(err)
	}
	defer cleanup()
	result.BackupID = backup.manifest.BackupID

	lock, err := config.prepare.authority.admission.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return result, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return restoreCleanHostLocked(ctx, backup, config, result)
}

func validCleanRestoreFullConfig(config cleanRestoreFullConfig) bool {
	publisher := config.prepare.authority.admission.publisher
	if config.lifecycle == nil || config.readiness == nil || config.now == nil || config.media.runner == nil || config.media.qualify == nil ||
		config.media.publisher.anchor != publisher.anchor || config.media.publisher.installation != publisher.installation ||
		config.runtime.anchor != publisher.anchor || config.runtime.root != publisher.root || config.transition.publisher.anchor != publisher.anchor ||
		config.transition.publisher.installation != publisher.installation || config.transition.temporaryName == nil || config.transition.createSymlink == nil {
		return false
	}
	if config.issuer != nil && (config.bootstrap.openSink == nil || config.bootstrap.unlink == nil ||
		config.bootstrap.publisher.anchor != publisher.anchor || config.bootstrap.publisher.installation != publisher.installation) {
		return false
	}
	return true
}

// restoreCleanHostLocked is the complete protocol-2 state machine. Marker,
// sealed release state, deterministic database topology, and deterministic
// managed-originals topology are deliberately its only progress record.
func restoreCleanHostLocked(ctx context.Context, backup authenticatedCleanRestore, config cleanRestoreFullConfig,
	result RestoreResult,
) (RestoreResult, error) {
	publisher := config.prepare.authority.admission.publisher
	progress, state, err := cleanRestoreProgressLocked(backup, publisher)
	if err != nil {
		return result, err
	}
	var service userObservation
	if progress == cleanRestoreProgressFresh || progress == cleanRestoreProgressPrepared {
		prepared, prepareErr := prepareCleanRestoreCoordinatorLocked(ctx, backup, config.prepare)
		if prepareErr != nil {
			return result, normalizeCleanRestoreError(prepareErr)
		}
		if prepared.Database != RestoreDatabasePrepared && prepared.Database != RestoreDatabaseUnchanged {
			return result, ErrRestorePending
		}
		result.Database = RestoreStageCompleted
		result.Files = prepared.Files
		_, err = verifyCleanRestoreAuthorityForRuntimeResume(ctx, backup, config.prepare.authority, config.runtime)
		if err != nil {
			// Runtime does not exist yet on the first pass; the strict verifier is
			// the correct recovery foundation in that case.
			_, err = verifyCleanRestoreAuthorityLocked(ctx, backup, config.prepare.authority)
		}
		if err != nil {
			return result, err
		}
		progress, state, err = cleanRestoreProgressLocked(backup, publisher)
		if err != nil || progress != cleanRestoreProgressPrepared {
			return result, ErrConflict
		}
	} else {
		// Proof artifacts are recoverable only when this invocation supplies the
		// verifier/issuer that can validate them. With issuer nil, the closed
		// authority inventory deliberately treats either proof name as conflict.
		_, err = verifyCleanRestoreAuthorityWithRuntimeLocked(ctx, backup, config.prepare.authority, config.runtime,
			progress == cleanRestoreProgressAccepted && config.issuer != nil, true)
		if err != nil {
			return result, err
		}
	}

	if progress == cleanRestoreProgressAccepted {
		if backup.authority.Installation.LocalAI && (config.verifyLocalAI == nil || config.verifyLocalAI(ctx) != nil) {
			return result, ErrUnavailable
		}
		if err := verifyAcceptedCleanRestoreLink(ctx, backup, state, config.transition); err != nil {
			return result, err
		}
		result.Database, result.Files, result.Release, result.Lifecycle = RestoreStageCompleted, RestoreStageCompleted, RestoreStageCompleted, RestoreStageCompleted
		return finishCleanRestoreProof(ctx, backup, config, result)
	}

	localAIConverged := false
	if progress == cleanRestoreProgressPrepared {
		if err := convergeCleanRestoreMedia(ctx, backup, config.media); err != nil {
			return result, err
		}
		if backup.authority.Installation.LocalAI {
			if config.installLocalAI == nil {
				return result, ErrUnavailable
			}
			if _, err := config.installLocalAI(ctx); err != nil {
				return result, ErrUnavailable
			}
			localAIConverged = true
		}
		if _, err := convergeRuntimeFilesLocked(ctx, backup.plan, config.runtime); err != nil {
			return result, err
		}
		if stopped, stopErr := config.lifecycle.StopInitialBaseline(ctx, backup.plan.Authority.Installation); stopErr != nil || stopped.Status != InitialBaselineServiceLifecycleStatusCompleted {
			return result, ErrUnavailable
		}
		if _, err := switchPreparedReleaseLocked(ctx, backup.plan, backup.manifest.BackupID, setup.CandidatePurposeRestore, config.transition); err != nil {
			return result, err
		}
		progress, state, err = cleanRestoreProgressLocked(backup, publisher)
		if err != nil || progress != cleanRestoreProgressSwitched {
			return result, ErrConflict
		}
	}

	if progress == cleanRestoreProgressSwitched || progress == cleanRestoreProgressReady {
		// The current link now selects the candidate. Re-qualify media before
		// every promotion attempt, including the uninterrupted first pass, and
		// require runtime to remain byte-for-byte exact rather than recreating
		// a missing or different post-switch artifact.
		if err := convergeCleanRestoreMedia(ctx, backup, config.media); err != nil {
			return result, err
		}
		if backup.authority.Installation.LocalAI {
			if !localAIConverged {
				if config.installLocalAI == nil {
					return result, ErrUnavailable
				}
				status, err := config.installLocalAI(ctx)
				if err != nil || (status != InitialApplyStageCompleted && status != InitialApplyStageUnchanged) {
					return result, ErrUnavailable
				}
			}
			if config.verifyLocalAI == nil || config.verifyLocalAI(ctx) != nil {
				return result, ErrUnavailable
			}
		}
		service, err = verifyCleanRestoreAuthorityWithRuntimeLocked(ctx, backup, config.prepare.authority, config.runtime, false, true)
		if err != nil {
			return result, err
		}
		if err := promoteCleanRestoreDatabaseAndFiles(ctx, backup, service, config.prepare.controller, publisher); err != nil {
			return result, err
		}
		result.Database, result.Files = RestoreStageCompleted, RestoreStageCompleted
		if err := startInitialBaseline(ctx, backup.plan.Authority.Installation, config.lifecycle); err != nil {
			return result, ErrRestorePending
		}
		if readiness, readinessErr := config.readiness(ctx, backup.plan, backup.release.manifest.Revision); readinessErr != nil || readiness.Status != CandidateReadinessStatusReady {
			return result, normalizeCleanRestoreError(readinessErr)
		}
		result.Lifecycle = RestoreStageCompleted
	}

	if progress == cleanRestoreProgressSwitched {
		if err := persistCleanRestoreReadyState(ctx, backup, state, config.transition); err != nil {
			return result, err
		}
		progress, state, err = cleanRestoreProgressLocked(backup, publisher)
		if err != nil || progress != cleanRestoreProgressReady {
			return result, ErrConflict
		}
	}

	if progress != cleanRestoreProgressReady {
		return result, ErrConflict
	}
	// Ready is durable, but neither readiness nor the shared media stack is.
	// Repeat both gates immediately before acceptance so a prior observation
	// cannot be promoted into the accepted support claim.
	if err := convergeCleanRestoreMedia(ctx, backup, config.media); err != nil {
		return result, err
	}
	if readiness, readinessErr := config.readiness(ctx, backup.plan, backup.release.manifest.Revision); readinessErr != nil || readiness.Status != CandidateReadinessStatusReady {
		return result, normalizeCleanRestoreError(readinessErr)
	}
	if err := acceptCleanRestoreReadyState(ctx, backup, state, config); err != nil {
		return result, err
	}
	result.Database, result.Files, result.Release, result.Lifecycle = RestoreStageCompleted, RestoreStageCompleted, RestoreStageCompleted, RestoreStageCompleted
	return finishCleanRestoreProof(ctx, backup, config, result)
}

func cleanRestoreProgressLocked(backup authenticatedCleanRestore, publisher releasePublisherConfig) (cleanRestoreProgress, setup.ReleaseState, error) {
	present, err := cleanRestoreReleaseStateExists(backup.authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return 0, setup.ReleaseState{}, err
	}
	if !present {
		return cleanRestoreProgressFresh, setup.ReleaseState{}, nil
	}
	_, _, state, err := readPublishState(backup.authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return 0, setup.ReleaseState{}, err
	}
	if state.Generation == 0 && state.Current == nil && state.Previous == nil && state.Candidate == nil {
		return cleanRestoreProgressFresh, state, nil
	}
	if state.Candidate != nil && state.Current == nil && state.Previous == nil &&
		publishCandidateMatches(state.Candidate, backup.release.manifest, backup.release.digest, backup.manifest.BackupID, setup.CandidatePurposeRestore) {
		switch state.Candidate.Phase {
		case setup.CandidatePhasePrepared:
			if state.Generation == 1 {
				return cleanRestoreProgressPrepared, state, nil
			}
		case setup.CandidatePhaseSwitched:
			if state.Generation == 2 {
				return cleanRestoreProgressSwitched, state, nil
			}
		case setup.CandidatePhaseReady:
			if state.Generation == 3 {
				return cleanRestoreProgressReady, state, nil
			}
		}
	}
	if state.Candidate == nil && state.Previous == nil && state.Current != nil && state.Generation == 4 &&
		publishRecordMatches(state.Current, backup.release.manifest, backup.release.digest) && state.Current.OperationID == backup.manifest.BackupID {
		return cleanRestoreProgressAccepted, state, nil
	}
	return 0, setup.ReleaseState{}, ErrConflict
}

func convergeCleanRestoreMedia(ctx context.Context, backup authenticatedCleanRestore, config mediaStackConfig) error {
	result, err := convergeReleaseMediaStackLocked(ctx, backup.plan, backup.manifest.BackupID, mediaStackTargetRestoreCandidate, config)
	if err != nil || (result.Status != StatusCreated && result.Status != StatusUnchanged) {
		if err != nil {
			return normalizeCleanRestoreError(err)
		}
		return ErrUnavailable
	}
	return nil
}

func promoteCleanRestoreDatabaseAndFiles(ctx context.Context, backup authenticatedCleanRestore, service userObservation,
	controller CleanRestoreDatabaseController, publisher releasePublisherConfig,
) error {
	executable, err := openCleanRestorePreparedExecutable(ctx, backup, publisher)
	if err != nil {
		return err
	}
	defer executable.Close() //nolint:errcheck
	archive, err := openAuthenticatedRestoreBackupDatabase(ctx, backup.root, backup.rootMountID, backup.manifest, publisher.root)
	if err != nil {
		return err
	}
	defer archive.Close() //nolint:errcheck
	promoted, err := controller.PromoteCleanDatabase(ctx, backup.authority.Installation, executable, archive, backup.manifest)
	if err != nil || (promoted.Status != RestoreDatabasePromoted && promoted.Status != RestoreDatabaseActivated) || !restoreFactsMatchBackup(promoted.Facts, backup.manifest) {
		if err != nil {
			return normalizeCleanRestoreError(err)
		}
		return ErrRestorePending
	}
	prepared, err := prepareCleanRestoreManagedOriginals(ctx, cleanRestoreManagedBackup(backup, service), publisher)
	if err != nil {
		return err
	}
	return promoteCleanRestoreManagedOriginals(ctx, cleanRestoreManagedBackup(backup, service), prepared, publisher)
}

func persistCleanRestoreReadyState(ctx context.Context, backup authenticatedCleanRestore, state setup.ReleaseState,
	transition releaseTransitionConfig,
) error {
	if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseSwitched {
		return ErrConflict
	}
	_, encoded, err := readyTransitionSuccessor(state)
	if err != nil {
		return err
	}
	bytes, version, actual, err := readPublishState(backup.authority.Installation.ReleaseStateFile, transition.publisher)
	if err != nil || actual.Candidate == nil || actual.Candidate.Phase != setup.CandidatePhaseSwitched || actual.Candidate.OperationID != backup.manifest.BackupID {
		return ErrConflict
	}
	_, err = persistTransitionState(ctx, backup.authority.Installation.ReleaseStateFile, bytes, version, encoded, transition)
	return err
}

func acceptCleanRestoreReadyState(ctx context.Context, backup authenticatedCleanRestore, state setup.ReleaseState, config cleanRestoreFullConfig) error {
	if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseReady || state.Current != nil || state.Previous != nil {
		return ErrConflict
	}
	acceptedAt, ok := acceptedCandidateTime(config.now)
	if !ok || acceptedAt.Before(state.Candidate.PreparedAt) {
		return ErrUnavailable
	}
	_, encoded, err := acceptedTransitionSuccessor(state, acceptedAt)
	if err != nil {
		return err
	}
	bytes, version, actual, err := readPublishState(backup.authority.Installation.ReleaseStateFile, config.transition.publisher)
	if err != nil || actual.Candidate == nil || actual.Candidate.Phase != setup.CandidatePhaseReady || actual.Candidate.OperationID != backup.manifest.BackupID {
		return ErrConflict
	}
	_, err = persistTransitionState(ctx, backup.authority.Installation.ReleaseStateFile, bytes, version, encoded, config.transition)
	return err
}

func verifyAcceptedCleanRestoreLink(ctx context.Context, backup authenticatedCleanRestore, state setup.ReleaseState,
	transition releaseTransitionConfig,
) error {
	if state.Current == nil || state.Candidate != nil || state.Previous != nil || !publishRecordMatches(state.Current, backup.release.manifest, backup.release.digest) ||
		state.Current.OperationID != backup.manifest.BackupID {
		return ErrConflict
	}
	return verifyTransitionRelease(ctx, backup.plan, transitionRecordBinding(state.Current), transition)
}

func finishCleanRestoreProof(ctx context.Context, backup authenticatedCleanRestore, config cleanRestoreFullConfig, result RestoreResult) (RestoreResult, error) {
	if config.issuer == nil {
		return result, nil
	}
	proof, err := provisionBootstrapProofLocked(ctx, backup.plan, backup.manifest.BackupID, config.issuer, config.bootstrap)
	if err != nil {
		if errors.Is(err, ErrBootstrapPending) || proof.Status == BootstrapProofStatusPendingRecovery {
			return result, ErrBootstrapPending
		}
		return result, normalizeCleanRestoreError(err)
	}
	if proof.Status != BootstrapProofStatusCreated && proof.Status != BootstrapProofStatusUnchanged && proof.Status != BootstrapProofStatusClosed {
		return result, ErrUnavailable
	}
	return result, nil
}

func newCleanHostRestoreResult() RestoreResult {
	return RestoreResult{Database: RestoreStageNotApplicable, Files: RestoreStageNotApplicable,
		Release: RestoreStageNotApplicable, Lifecycle: RestoreStageNotApplicable}
}

func normalizeCleanRestoreError(err error) error {
	if err == nil {
		return ErrUnavailable
	}
	if errors.Is(err, ErrRestorePending) || errors.Is(err, ErrRestoreConflict) {
		return err
	}
	return normalizeActivationError(err)
}
