//go:build linux

package setupapply

import (
	"context"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type releaseActivationConfig struct {
	publisher  releasePublisherConfig
	transition releaseTransitionConfig
	database   releaseDatabaseConfig
	lifecycle  InitialBaselineServiceLifecycle
	qualify    func(context.Context, InitialPlan) error
	readiness  func(context.Context, InitialPlan, string) (CandidateReadinessResult, error)
	now        func() time.Time
}

func activateInitialCandidate(ctx context.Context, plan InitialPlan, operationID string, initializer ReleaseDatabaseInitializer) (CandidateActivationResult, error) {
	return activateInitialCandidateWithConfig(ctx, plan, operationID, initializer, productionReleaseActivationConfig())
}

func productionReleaseActivationConfig() releaseActivationConfig {
	publisher := productionReleasePublisherConfig()
	return releaseActivationConfig{
		publisher: publisher,
		transition: releaseTransitionConfig{
			publisher: publisher,
			temporaryName: func(operationID string) (string, error) {
				return transitionTemporaryName(operationID)
			},
			createSymlink: unix.Symlinkat,
		},
		database:  releaseDatabaseConfig{publisher: publisher},
		lifecycle: NewInitialBaselineServiceLifecycleController(),
		qualify: func(ctx context.Context, plan InitialPlan) error {
			return qualifyCandidateMedia(ctx, plan, productionReleaseMediaConfig())
		},
		readiness: ObserveCandidateReadiness,
		now: func() time.Time {
			return time.Now().UTC()
		},
	}
}

func activateInitialCandidateWithConfig(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	initializer ReleaseDatabaseInitializer,
	config releaseActivationConfig,
) (CandidateActivationResult, error) {
	transition, database, err := validateReleaseActivationInvocation(ctx, plan, operationID, initializer, config)
	if err != nil {
		return CandidateActivationResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return CandidateActivationResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return activateInitialCandidateLocked(ctx, plan, operationID, initializer, config, transition, database)
}

func validateReleaseActivationInvocation(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	initializer ReleaseDatabaseInitializer,
	config releaseActivationConfig,
) (releaseTransitionConfig, releaseDatabaseConfig, error) {
	transition := config.transition
	transition.publisher = config.publisher
	database := config.database
	database.publisher = config.publisher
	if err := validateTransitionInvocation(ctx, plan, transition); err != nil {
		return releaseTransitionConfig{}, releaseDatabaseConfig{}, err
	}
	if err := validateReleaseDatabaseInvocation(ctx, plan, operationID, initializer, database); err != nil {
		return releaseTransitionConfig{}, releaseDatabaseConfig{}, err
	}
	if config.lifecycle == nil || config.qualify == nil || config.readiness == nil || config.now == nil {
		return releaseTransitionConfig{}, releaseDatabaseConfig{}, ErrUnavailable
	}
	return transition, database, nil
}

func activateInitialCandidateLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	initializer ReleaseDatabaseInitializer,
	config releaseActivationConfig,
	transition releaseTransitionConfig,
	database releaseDatabaseConfig,
) (CandidateActivationResult, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return CandidateActivationResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return CandidateActivationResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return CandidateActivationResult{}, err
	}
	document := plan.Authority.Installation
	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config.publisher)
	if err != nil {
		return CandidateActivationResult{}, err
	}
	if state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Purpose != "" {
		return CandidateActivationResult{}, ErrConflict
	}
	result := CandidateActivationResult{Database: CandidateActivationStageNotApplicable}
	if state.Candidate.Phase == setup.CandidatePhasePrepared {
		switched, err := switchPreparedReleaseLocked(ctx, plan, operationID, "", transition)
		if err != nil {
			return CandidateActivationResult{}, err
		}
		result.Link = switched.Link
		stateBytes, stateVersion, state, err = readPublishState(document.ReleaseStateFile, config.publisher)
		if err != nil {
			return CandidateActivationResult{}, err
		}
		if state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Phase != setup.CandidatePhaseSwitched {
			return CandidateActivationResult{}, ErrConflict
		}
	} else {
		result.Link = ReleaseTransitionStatusUnchanged
	}

	if state.Candidate.Phase == setup.CandidatePhaseSwitched || state.Candidate.Phase == setup.CandidatePhaseForward {
		if err := validateActivationCandidate(ctx, plan, state, transition); err != nil {
			return CandidateActivationResult{}, err
		}
		if lifecycleResult, err := config.lifecycle.StopInitialBaseline(ctx, plan.Authority.Installation); err != nil || lifecycleResult.Status != InitialBaselineServiceLifecycleStatusCompleted {
			return CandidateActivationResult{}, ErrUnavailable
		}
		databaseResult, err := initializeSwitchedReleaseDatabaseLocked(ctx, plan, operationID, initializer, database)
		if err != nil {
			return CandidateActivationResult{}, err
		}
		if !releaseDatabaseResultMatchesState(databaseResult, state) {
			return CandidateActivationResult{}, ErrConflict
		}
		result.Database = CandidateActivationStageCompleted
		if state.Candidate.Phase == setup.CandidatePhaseSwitched && state.Current != nil && databaseResult.SchemaVersion > state.Current.SchemaMax {
			forward, encoded, err := forwardTransitionSuccessor(state)
			if err != nil {
				return CandidateActivationResult{}, err
			}
			if _, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, transition); err != nil {
				return CandidateActivationResult{}, err
			}
			stateBytes, stateVersion, state, err = readPublishState(document.ReleaseStateFile, config.publisher)
			if err != nil || state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Phase != setup.CandidatePhaseForward || state.Generation != forward.Generation {
				return CandidateActivationResult{}, ErrUnavailable
			}
		}
		if err := config.qualify(ctx, plan); err != nil {
			return CandidateActivationResult{}, normalizeActivationError(err)
		}
		result.Media = CandidateActivationStageCompleted
		if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
			return CandidateActivationResult{}, err
		}
		result.Lifecycle = CandidateActivationStageCompleted
		if readiness, err := config.readiness(ctx, plan, state.Candidate.Revision); err != nil || readiness.Status != CandidateReadinessStatusReady {
			return CandidateActivationResult{}, normalizeActivationError(err)
		}
		result.Readiness = CandidateActivationStageCompleted
		ready, encoded, err := readyTransitionSuccessor(state)
		if err != nil {
			return CandidateActivationResult{}, err
		}
		readyStatus, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, transition)
		if err != nil {
			return CandidateActivationResult{}, err
		}
		result.ReadyState = readyStatus
		state = ready
	}
	if state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Phase != setup.CandidatePhaseReady {
		return CandidateActivationResult{}, ErrConflict
	}
	return acceptReadyInitialCandidate(ctx, plan, state, config, transition, result)
}

func acceptReadyInitialCandidate(
	ctx context.Context,
	plan InitialPlan,
	state setup.ReleaseState,
	config releaseActivationConfig,
	transition releaseTransitionConfig,
	result CandidateActivationResult,
) (CandidateActivationResult, error) {
	if err := validateActivationCandidate(ctx, plan, state, transition); err != nil {
		return CandidateActivationResult{}, err
	}
	if result.Lifecycle == "" {
		if err := config.qualify(ctx, plan); err != nil {
			return CandidateActivationResult{}, normalizeActivationError(err)
		}
		result.Media = CandidateActivationStageCompleted
		if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
			return CandidateActivationResult{}, err
		}
		result.Lifecycle = CandidateActivationStageCompleted
		if readiness, err := config.readiness(ctx, plan, state.Candidate.Revision); err != nil || readiness.Status != CandidateReadinessStatusReady {
			return CandidateActivationResult{}, normalizeActivationError(err)
		}
		result.Readiness = CandidateActivationStageCompleted
	}
	// Re-run the two gates immediately before accepting so a ready state cannot
	// be accepted based only on an earlier probe or media process observation.
	if err := config.qualify(ctx, plan); err != nil {
		return CandidateActivationResult{}, normalizeActivationError(err)
	}
	result.Media = CandidateActivationStageCompleted
	if readiness, err := config.readiness(ctx, plan, state.Candidate.Revision); err != nil || readiness.Status != CandidateReadinessStatusReady {
		return CandidateActivationResult{}, normalizeActivationError(err)
	}
	result.Readiness = CandidateActivationStageCompleted
	acceptedAt, ok := acceptedCandidateTime(config.now)
	if !ok || acceptedAt.Before(state.Candidate.PreparedAt) || (state.Current != nil && !state.Current.AcceptedAt.Before(acceptedAt)) {
		return CandidateActivationResult{}, ErrUnavailable
	}
	_, encoded, err := acceptedTransitionSuccessor(state, acceptedAt)
	if err != nil {
		return CandidateActivationResult{}, err
	}
	stateBytes, stateVersion, _, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil {
		return CandidateActivationResult{}, err
	}
	status, err := persistTransitionState(ctx, plan.Authority.Installation.ReleaseStateFile, stateBytes, stateVersion, encoded, transition)
	if err != nil {
		return CandidateActivationResult{}, err
	}
	result.AcceptedState = status
	if result.ReadyState == "" {
		result.ReadyState = ReleaseTransitionStatusUnchanged
	}
	return result, nil
}

func validateActivationCandidate(ctx context.Context, plan InitialPlan, state setup.ReleaseState, transition releaseTransitionConfig) error {
	if state.Candidate == nil || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseForward && state.Candidate.Phase != setup.CandidatePhaseReady) {
		return ErrConflict
	}
	if err := verifyTransitionStateTrees(ctx, plan, state, transition); err != nil {
		return err
	}
	return verifyReleaseDatabaseCurrentLink(plan.Authority.Installation, state.Candidate, transition)
}

func releaseDatabaseResultMatchesState(result ReleaseDatabaseResult, state setup.ReleaseState) bool {
	policy, ok := releaseDatabaseSchemaPolicy(state)
	return ok && policy.AcceptsCandidateTarget(int64(result.SchemaVersion))
}

func startInitialBaseline(ctx context.Context, document setup.InstallationDocument, lifecycle InitialBaselineServiceLifecycle) error {
	if lifecycle == nil {
		return ErrUnavailable
	}
	if result, err := lifecycle.DaemonReloadInitialBaseline(ctx, document); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
		return ErrUnavailable
	}
	if result, err := lifecycle.EnableInitialBaseline(ctx, document); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
		return ErrUnavailable
	}
	if result, err := lifecycle.StartInitialBaseline(ctx, document); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
		return ErrUnavailable
	}
	return nil
}

func normalizeActivationError(err error) error {
	if err == nil {
		return ErrUnavailable
	}
	if err == ErrInvalidInput || err == ErrConflict || err == ErrUnsafe || err == ErrUnavailable || err == ErrUnsupported || err == ErrLockUnavailable {
		return err
	}
	return ErrUnavailable
}
