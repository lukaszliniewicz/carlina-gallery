//go:build linux

package setupapply

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

// releaseRecoveryConfig is the narrow runtime seam for exported recovery. It
// has no caller-selected action, unit, command, source, or release identity.
type releaseRecoveryConfig struct {
	transition     releaseTransitionConfig
	lifecycle      InitialBaselineServiceLifecycle
	qualify        func(context.Context, InitialPlan) error
	readiness      func(context.Context, InitialPlan, string) (CandidateReadinessResult, error)
	initializer    ReleaseDatabaseInitializer
	probe          ReleaseDatabaseProbe
	activation     *releaseActivationConfig
	verifyLocalAI  func(context.Context) error
	installLocalAI func(context.Context) (InitialApplyStageStatus, error)
}

func productionReleaseRecoveryConfig() releaseRecoveryConfig {
	return releaseRecoveryConfig{
		verifyLocalAI: cpuinstall.Verify, installLocalAI: installManagedCPU,
		transition: productionReleaseTransitionConfig(),
		lifecycle:  NewInitialBaselineServiceLifecycleController(),
		qualify: func(ctx context.Context, plan InitialPlan) error {
			return qualifyCandidateMedia(ctx, plan, productionReleaseMediaConfig())
		},
		readiness: ObserveCandidateReadiness,
	}
}

func recoverSwitchedReleaseWithRuntimeConfig(ctx context.Context, plan InitialPlan, config releaseRecoveryConfig) (ReleaseTransitionResult, error) {
	if err := validateTransitionInvocation(ctx, plan, config.transition); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if config.lifecycle == nil || config.qualify == nil || config.readiness == nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	lock, err := config.transition.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseTransitionResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return recoverSwitchedReleaseRuntimeLocked(ctx, plan, config)
}

func recoverSwitchedReleaseRuntimeLocked(ctx context.Context, plan InitialPlan, config releaseRecoveryConfig) (ReleaseTransitionResult, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.transition.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.transition.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}
	document := plan.Authority.Installation
	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config.transition.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if state.Current == nil || state.Candidate == nil || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseForward && state.Candidate.Phase != setup.CandidatePhaseReady) {
		return ReleaseTransitionResult{}, ErrConflict
	}
	// This preflight covers both accepted and candidate signed v3 trees,
	// including the runtime payload and exact media-stack identity, before any
	// lifecycle or link mutation.
	if err := verifyTransitionStateTrees(ctx, plan, state, config.transition); err != nil {
		return ReleaseTransitionResult{}, err
	}
	oldTarget, candidateTarget, err := transitionTargets(document, state.Current, state.Candidate)
	if err != nil {
		return ReleaseTransitionResult{}, ErrConflict
	}
	parent, linkName, err := openTransitionLinkParent(document.CurrentReleaseLink, config.transition)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := cleanupInterruptedTransitionTemps(ctx, parent, state.Candidate.OperationID, oldTarget, config.transition); err != nil {
		return ReleaseTransitionResult{}, err
	}
	link, err := observeTransitionLink(parent, linkName, config.transition.publisher.root)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if !link.exists || !transitionTargetMatches(link.target, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
		return ReleaseTransitionResult{}, ErrConflict
	}

	// Only this validated pending recovery authority may reconstruct the
	// fixed regenerable payload. Credentials remain untouched.
	if document.LocalAI {
		if config.installLocalAI == nil || config.verifyLocalAI == nil {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
		status, err := config.installLocalAI(ctx)
		if err != nil || (status != InitialApplyStageCompleted && status != InitialApplyStageUnchanged) || config.verifyLocalAI(ctx) != nil {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
	}

	// A forward checkpoint is permanent: the predecessor may no longer be
	// reactivated, even if candidate qualification or service start failed.
	if state.Candidate.Phase == setup.CandidatePhaseForward {
		return resumeForwardCandidateLocked(ctx, plan, state.Candidate.OperationID, config)
	}
	policy, policyOK := releaseDatabaseSchemaPolicy(state)
	if !policyOK {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	if policy.ForwardAware {
		if config.probe == nil {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
		observed, err := probeSwitchedReleaseDatabaseLocked(ctx, plan, state, config.probe, releaseDatabaseConfig{publisher: config.transition.publisher})
		if err != nil {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
		if observed.SchemaVersion > state.Current.SchemaMax {
			if !policy.AcceptsForwardResume(int64(observed.SchemaVersion)) {
				return ReleaseTransitionResult{}, ErrUnavailable
			}
			if state.Candidate.Phase == setup.CandidatePhaseReady {
				// Ready may be the durable successor of forward. Its schema
				// provenance is established by the candidate-bound probe, so do
				// not attempt the invalid Ready→Forward transition.
				return resumeForwardCandidateLocked(ctx, plan, state.Candidate.OperationID, config)
			}
			_, encoded, err := forwardTransitionSuccessor(state)
			if err != nil {
				return ReleaseTransitionResult{}, err
			}
			if _, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config.transition); err != nil {
				return ReleaseTransitionResult{}, err
			}
			return resumeForwardCandidateLocked(ctx, plan, state.Candidate.OperationID, config)
		}
		if !policy.AcceptsPredecessorSafeStart(int64(observed.SchemaVersion)) {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
	}

	if lifecycle, err := config.lifecycle.StopInitialBaseline(ctx, plan.Authority.Installation); err != nil || lifecycle.Status != InitialBaselineServiceLifecycleStatusCompleted {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	linkStatus, err := ensureTransitionLink(ctx, parent, linkName, link, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), state.Candidate.OperationID, config.transition)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := config.qualify(ctx, plan); err != nil {
		return ReleaseTransitionResult{}, normalizeActivationError(err)
	}
	if readiness, err := config.readiness(ctx, plan, state.Current.Revision); err != nil || readiness.Status != CandidateReadinessStatusReady {
		return ReleaseTransitionResult{}, normalizeActivationError(err)
	}
	// Recheck the exact bound trees and restored link immediately before the
	// irreversible state clear. A recovery rerun after a post-link failure sees
	// the accepted old target and safely repeats only fixed idempotent actions.
	if err := verifyTransitionStateTrees(ctx, plan, state, config.transition); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := resyncObservedTransitionLink(parent, linkName, config.transition, oldTarget, transitionRecordAbsoluteTarget(document, state.Current)); err != nil {
		return ReleaseTransitionResult{}, err
	}
	_, encoded, err := recoveryTransitionSuccessor(state)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	stateStatus, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config.transition)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	return ReleaseTransitionResult{Link: linkStatus, State: stateStatus}, nil
}

func probeSwitchedReleaseDatabaseLocked(
	ctx context.Context,
	plan InitialPlan,
	state setup.ReleaseState,
	probe ReleaseDatabaseProbe,
	config releaseDatabaseConfig,
) (ReleaseDatabaseResult, error) {
	if probe == nil || state.Candidate == nil {
		return ReleaseDatabaseResult{}, ErrUnavailable
	}
	policy, ok := releaseDatabaseSchemaPolicy(state)
	if !ok || !policy.ForwardAware {
		return ReleaseDatabaseResult{}, ErrUnavailable
	}
	candidate, err := openVerifiedReleaseDatabaseExecutable(ctx, plan, state.Candidate, config)
	if err != nil {
		return ReleaseDatabaseResult{}, err
	}
	defer candidate.Close() //nolint:errcheck
	result, err := probe.ProbeReleaseDatabase(ctx, plan.Authority.Installation, candidate, policy)
	if err != nil || result.SchemaVersion == 0 || !policy.AcceptsForwardResume(int64(result.SchemaVersion)) {
		return ReleaseDatabaseResult{}, ErrUnavailable
	}
	return result, nil
}

func resumeForwardCandidateLocked(ctx context.Context, plan InitialPlan, operationID string, config releaseRecoveryConfig) (ReleaseTransitionResult, error) {
	if config.initializer == nil || config.activation == nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	activation := *config.activation
	activation.publisher = config.transition.publisher
	activation.transition = config.transition
	activation.database.publisher = config.transition.publisher
	result, err := activateInitialCandidateLocked(ctx, plan, operationID, config.initializer, activation, activation.transition, activation.database)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	link, state := result.Link, result.AcceptedState
	if link == "" {
		link = ReleaseTransitionStatusUnchanged
	}
	if state == "" {
		state = ReleaseTransitionStatusUnchanged
	}
	return ReleaseTransitionResult{Link: link, State: state}, nil
}
