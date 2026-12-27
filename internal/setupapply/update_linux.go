//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type preparedUpdate struct {
	bundle                  preparedPublishBundle
	baseState               setup.ReleaseState
	mediaStackUpgrade       bool
	mediaStackUpgradeMarker bool
}

type updateLinuxConfig struct {
	publisher     releasePublisherConfig
	media         mediaStackConfig
	activation    releaseActivationConfig
	upgrade       mediaStackUpgradeConfig
	latestSchema  func() (int64, error)
	newOperation  func() (string, error)
	initializer   ReleaseDatabaseInitializer
	verifyLocalAI func(context.Context) error
}

func applyUpdateProduction(ctx context.Context, sourceDirectory string, initializer ReleaseDatabaseInitializer) (UpdateResult, error) {
	if initializer == nil || os.Geteuid() != 0 {
		return newUpdateResult(), ErrUnavailable
	}
	config := productionUpdateConfig(initializer)
	return applyUpdateWithConfig(ctx, sourceDirectory, updateLockedPrimitives(config))
}

func productionUpdateConfig(initializer ReleaseDatabaseInitializer) updateLinuxConfig {
	publisher := productionReleasePublisherConfig()
	media := productionMediaStackConfig()
	media.publisher = publisher
	runtime := productionRuntimeFilesConfig()
	activation := productionReleaseActivationConfig()
	activation.publisher = publisher
	activation.transition.publisher = publisher
	activation.database.publisher = publisher
	return updateLinuxConfig{
		verifyLocalAI: cpuinstall.Verify,
		publisher:     publisher,
		media:         media,
		activation:    activation,
		upgrade: mediaStackUpgradeConfig{
			publisher: publisher, media: media, runtime: runtime, lifecycle: activation.lifecycle, mediaProbe: productionReleaseMediaConfig(),
		},
		latestSchema: func() (int64, error) {
			migrations, err := database.LoadMigrations()
			if err != nil || len(migrations) == 0 {
				return 0, ErrUnavailable
			}
			return migrations[len(migrations)-1].Version, nil
		},
		newOperation: func() (string, error) { return newInitialApplyOperationID(rand.Reader) },
		initializer:  initializer,
	}
}

func recoverUpdateProduction(ctx context.Context, runner ReleaseDatabaseInitializer) (ReleaseTransitionResult, error) {
	probe, ok := runner.(ReleaseDatabaseProbe)
	if os.Geteuid() != 0 || !ok || probe == nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	update := productionUpdateConfig(nil)
	publisher := update.publisher
	plan, state, err := loadInstalledUpdatePlan(ctx, publisher)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	// An activation rollback can crash after the predecessor root/runtime is
	// restored but before the switched/forward/ready candidate link and state are
	// recovered. This is a private continuation of the sealed migration, not
	// a broadening of ordinary RecoverUpdate admission.
	marker, markerExists, markerErr := loadMediaStackUpgradeMarker(plan, publisher)
	if markerErr != nil {
		return ReleaseTransitionResult{}, markerErr
	}
	if markerExists && (marker.Phase == mediaStackUpgradeOldRestored || marker.Phase == mediaStackUpgradeFailedNewRetained) {
		if result, handled, err := recoverFailedMediaStackUpgradeActivation(ctx, plan, update.activation, update.upgrade, probe); handled {
			if err != nil {
				return ReleaseTransitionResult{}, err
			}
			return result, nil
		}
	}
	if markerExists && marker.Phase == mediaStackUpgradeRuntimeConverged {
		return recoverRuntimeConvergedMediaCandidate(ctx, plan, update, runner, probe)
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if !ordinaryUpdateRecoveryCandidate(state.Candidate) {
		return ReleaseTransitionResult{}, ErrConflict
	}
	recovery := productionReleaseRecoveryConfig()
	recovery.initializer = runner
	recovery.probe = probe
	activation := productionReleaseActivationConfig()
	recovery.activation = &activation
	return recoverSwitchedReleaseWithRuntimeConfig(ctx, plan, recovery)
}

// recoverRuntimeConvergedMediaCandidate is the sole target-free continuation
// for the candidate media root. It deliberately never invokes predecessor
// recovery: runtime-converged means the candidate media stack is live and is
// bound to one exact ordinary candidate under the publisher lock.
func recoverRuntimeConvergedMediaCandidate(
	ctx context.Context,
	plan InitialPlan,
	update updateLinuxConfig,
	runner ReleaseDatabaseInitializer,
	probe ReleaseDatabaseProbe,
) (ReleaseTransitionResult, error) {
	lock, err := update.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseTransitionResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	stateBytes, stateVersion, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, update.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	marker, exists, err := loadMediaStackUpgradeMarker(plan, update.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	if !exists || !activeRuntimeConvergedCandidateMatches(marker, state.Candidate) || state.Current == nil {
		// The pre-lock marker selected this continuation.  A changed, absent, or
		// mismatched marker/state must not fall through to generic predecessor
		// recovery on stale observations.
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	activation := update.activation
	activation.transition.allowExactMediaStackPredecessor = true
	activation.database.allowExactMediaStackPredecessor = true
	transition, databaseConfig, err := validateReleaseActivationInvocation(ctx, plan, state.Candidate.OperationID, runner, activation)
	if err != nil || verifyTransitionStateTrees(ctx, plan, state, transition) != nil || verifyReleaseDatabaseCurrentLink(plan.Authority.Installation, state.Candidate, transition) != nil {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	manifest, digest, err := loadExactMediaStackUpgradeCandidateManifest(ctx, plan, state.Candidate, update.publisher)
	if err != nil || digest != marker.Candidate.Digest {
		return ReleaseTransitionResult{}, ErrUnavailable
	}
	if state.Candidate.Phase == setup.CandidatePhaseSwitched {
		policy, ok := releaseDatabaseSchemaPolicy(state)
		if !ok || (policy.ForwardAware && probe == nil) {
			return ReleaseTransitionResult{}, ErrUnavailable
		}
		if policy.ForwardAware {
			observed, probeErr := probeSwitchedReleaseDatabaseLocked(ctx, plan, state, probe, databaseConfig)
			if probeErr != nil {
				return ReleaseTransitionResult{}, ErrUnavailable
			}
			if observed.SchemaVersion > state.Current.SchemaMax {
				if !policy.AcceptsForwardResume(int64(observed.SchemaVersion)) {
					return ReleaseTransitionResult{}, ErrUnavailable
				}
				_, encoded, forwardErr := forwardTransitionSuccessor(state)
				if forwardErr != nil {
					return ReleaseTransitionResult{}, ErrUnavailable
				}
				if _, persistErr := persistTransitionState(ctx, plan.Authority.Installation.ReleaseStateFile, stateBytes, stateVersion, encoded, transition); persistErr != nil {
					return ReleaseTransitionResult{}, ErrUnavailable
				}
			}
		}
	}
	result, err := activateInitialCandidateLocked(ctx, plan, state.Candidate.OperationID, runner, activation, transition, databaseConfig)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := finalizeMediaStackUpgradeLocked(ctx, plan, state.Candidate.OperationID, manifest, digest, update.upgrade); err != nil {
		return ReleaseTransitionResult{}, err
	}
	link, stateStatus := result.Link, result.AcceptedState
	if link == "" {
		link = ReleaseTransitionStatusUnchanged
	}
	if stateStatus == "" {
		stateStatus = ReleaseTransitionStatusUnchanged
	}
	return ReleaseTransitionResult{Link: link, State: stateStatus}, nil
}

func applyRollbackProduction(ctx context.Context, initializer ReleaseDatabaseInitializer) (UpdateResult, error) {
	if initializer == nil || os.Geteuid() != 0 {
		return newUpdateResult(), ErrUnavailable
	}
	config := productionUpdateConfig(initializer)
	source, err := prepareInstalledRollback(ctx, config)
	if err != nil {
		return newUpdateResult(), err
	}
	defer source.close()
	return applyPreparedUpdateWithConfig(ctx, source, updateLockedPrimitives(config))
}

func updateLockedPrimitives(config updateLinuxConfig) updateConfig {
	return updateConfig{
		prepareSource: func(ctx context.Context, sourceDirectory string) (updateSource, error) {
			plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
			if err != nil {
				return updateSource{}, err
			}
			if !validInitialAdmissionReleaseDirectory(sourceDirectory, plan.Authority.Installation) {
				return updateSource{}, ErrInvalidInput
			}
			bundle, err := preparePublishSignedRelease(ctx, plan, sourceDirectory, config.publisher)
			if err != nil {
				return updateSource{}, err
			}
			prepared := preparedUpdate{bundle: bundle, baseState: state}
			if err := validatePreparedUpdate(ctx, plan, prepared, config); err != nil {
				bundle.close()
				return updateSource{}, err
			}
			upgrade, marker, err := preparedUpdateMediaStackUpgrade(ctx, plan, state, bundle.manifest, bundle.digest, config.publisher)
			if err != nil {
				bundle.close()
				return updateSource{}, err
			}
			prepared.mediaStackUpgrade = upgrade
			prepared.mediaStackUpgradeMarker = marker
			return updateSource{plan: plan, opaque: prepared, close: bundle.close}, nil
		},
		acquireLock: func(ctx context.Context) (initialApplyLock, error) {
			return config.publisher.acquireLock(ctx)
		},
		selectOperation: func(ctx context.Context, source updateSource) (string, updateProgress, error) {
			prepared, ok := source.opaque.(preparedUpdate)
			if !ok {
				return "", 0, ErrUnavailable
			}
			return selectUpdateOperationLocked(ctx, source.plan, prepared, config)
		},
		publishRelease: func(ctx context.Context, source updateSource, operationID string) (UpdateStageStatus, error) {
			prepared, ok := source.opaque.(preparedUpdate)
			if !ok {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			result, err := publishSignedReleaseLocked(ctx, source.plan, operationID, config.publisher, prepared.bundle)
			if err != nil {
				return UpdateStageNotApplicable, err
			}
			if result.State == ReleasePublishStatusUnchanged && result.Tree == ReleasePublishStatusUnchanged {
				return UpdateStageUnchanged, nil
			}
			return UpdateStageCompleted, nil
		},
		convergeMedia: func(ctx context.Context, source updateSource, operationID string) (UpdateStageStatus, error) {
			prepared, ok := source.opaque.(preparedUpdate)
			if !ok {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			var result MediaStackResult
			var err error
			if prepared.mediaStackUpgrade {
				result, err = convergeCandidateAwareMediaStackUpgradeLocked(ctx, source.plan, operationID, prepared.bundle.manifest, prepared.bundle.digest, config.upgrade)
			} else {
				result, err = convergeReleaseMediaStackLocked(ctx, source.plan, operationID, mediaStackTargetPrepared, config.media)
			}
			if err != nil {
				return UpdateStageNotApplicable, err
			}
			if result.Status == StatusUnchanged {
				return UpdateStageUnchanged, nil
			}
			if result.Status != StatusCreated {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			return UpdateStageCompleted, nil
		},
		activate: func(ctx context.Context, source updateSource, operationID string) (UpdateStageStatus, error) {
			prepared, ok := source.opaque.(preparedUpdate)
			if !ok {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			activation := config.activation
			if prepared.mediaStackUpgrade {
				// This invocation already owns the one setup lock. If a prior
				// activation rollback restored the old root/runtime but crashed
				// before link/state recovery, complete only that locked recovery
				// and ask the caller to retry rather than reactivating the failed
				// candidate.
				probe, probeOK := config.initializer.(ReleaseDatabaseProbe)
				if !probeOK || probe == nil {
					return UpdateStageNotApplicable, ErrUnavailable
				}
				if _, handled, err := recoverFailedMediaStackUpgradeActivationLocked(ctx, source.plan, activation, config.upgrade, probe); err != nil {
					return UpdateStageNotApplicable, err
				} else if handled {
					return UpdateStageNotApplicable, ErrUnavailable
				}
				activation.transition.allowExactMediaStackPredecessor = true
				activation.database.allowExactMediaStackPredecessor = true
			}
			transition, databaseConfig, err := validateReleaseActivationInvocation(ctx, source.plan, operationID, config.initializer, activation)
			if err != nil {
				return UpdateStageNotApplicable, err
			}
			result, err := activateInitialCandidateLocked(ctx, source.plan, operationID, config.initializer, activation, transition, databaseConfig)
			if err != nil {
				if prepared.mediaStackUpgrade {
					_ = rollbackActivatedMediaStackUpgrade(ctx, source.plan, operationID, prepared.bundle.manifest, prepared.bundle.digest, activation, config.upgrade, config.initializer)
					return UpdateStageNotApplicable, ErrUnavailable
				}
				return UpdateStageNotApplicable, err
			}
			if result.AcceptedState != ReleaseTransitionStatusUpdated && result.AcceptedState != ReleaseTransitionStatusUnchanged {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			if prepared.mediaStackUpgrade {
				if err := finalizeMediaStackUpgradeLocked(ctx, source.plan, operationID, prepared.bundle.manifest, prepared.bundle.digest, config.upgrade); err != nil {
					return UpdateStageNotApplicable, err
				}
			}
			return UpdateStageCompleted, nil
		},
		finalize: func(ctx context.Context, source updateSource, operationID string) (UpdateStageStatus, error) {
			prepared, ok := source.opaque.(preparedUpdate)
			if !ok {
				return UpdateStageNotApplicable, ErrUnavailable
			}
			if !prepared.mediaStackUpgradeMarker {
				return UpdateStageUnchanged, nil
			}
			if err := finalizeMediaStackUpgradeLocked(ctx, source.plan, operationID, prepared.bundle.manifest, prepared.bundle.digest, config.upgrade); err != nil {
				return UpdateStageNotApplicable, err
			}
			return UpdateStageCompleted, nil
		},
	}
}

func prepareInstalledRollback(ctx context.Context, config updateLinuxConfig) (updateSource, error) {
	plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil {
		return updateSource{}, err
	}
	var binding transitionReleaseBinding
	if state.Candidate != nil {
		if state.Candidate.Purpose != "" || state.Previous == nil || !updateCandidateMatchesRecord(state.Candidate, state.Previous) {
			return updateSource{}, ErrConflict
		}
		binding = transitionCandidateBinding(state.Candidate)
	} else {
		if state.Previous == nil {
			return updateSource{}, ErrConflict
		}
		binding = transitionRecordBinding(state.Previous)
	}
	bundle, err := prepareInstalledUpdateBundle(ctx, plan, binding, config.publisher)
	if err != nil {
		return updateSource{}, err
	}
	prepared := preparedUpdate{bundle: bundle, baseState: state}
	if err := validatePreparedUpdate(ctx, plan, prepared, config); err != nil {
		bundle.close()
		return updateSource{}, err
	}
	return updateSource{plan: plan, opaque: prepared, close: bundle.close}, nil
}

func prepareInstalledUpdateBundle(ctx context.Context, plan InitialPlan, binding transitionReleaseBinding, publisher releasePublisherConfig) (preparedPublishBundle, error) {
	if ctx == nil || ctx.Err() != nil || binding.revision == "" || binding.digest == "" {
		return preparedPublishBundle{}, ErrUnavailable
	}
	root := filepath.Join(plan.Authority.Installation.ReleaseRoot, binding.revision)
	source, err := openPublishSourceRoot(root)
	if err != nil {
		return preparedPublishBundle{}, ErrConflict
	}
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) ||
		setup.VerifyReleaseManifest(manifest, signature, plan.Authority.Installation.ReleaseTrustKeyID, cloneReleaseTrust(publisher.trustKeys)) != nil ||
		ValidateReleaseRuntimePayloadManifest(plan, manifest) != nil ||
		validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		_ = unix.Close(source.fd)
		return preparedPublishBundle{}, ErrConflict
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != binding.revision || digest != binding.digest || manifest.SchemaMin != binding.schemaMin || manifest.SchemaMax != binding.schemaMax ||
		!publisher.verifyTree(ctx, root, manifestBytes, signature, manifest) {
		_ = unix.Close(source.fd)
		return preparedPublishBundle{}, ErrConflict
	}
	return preparedPublishBundle{source: source, manifestBytes: manifestBytes, signature: signature, manifest: manifest, digest: digest}, nil
}

func loadInstalledUpdatePlan(ctx context.Context, publisher releasePublisherConfig) (InitialPlan, setup.ReleaseState, error) {
	if ctx == nil || ctx.Err() != nil {
		return InitialPlan{}, setup.ReleaseState{}, ErrUnavailable
	}
	encoded, _, err := readPublishProtectedFile(publisher.installation, configurationDirectoryMode, publisher)
	if err != nil {
		return InitialPlan{}, setup.ReleaseState{}, err
	}
	document, err := setup.ParseInstallationDocument(encoded)
	if err != nil {
		return InitialPlan{}, setup.ReleaseState{}, ErrConflict
	}
	plan, err := updatePlanFromInstalledDocument(document)
	if err != nil {
		return InitialPlan{}, setup.ReleaseState{}, err
	}
	if err := validatePublishInvocation(ctx, plan, publisher); err != nil {
		return InitialPlan{}, setup.ReleaseState{}, err
	}
	if err := validateInstalledPublishAuthority(plan, publisher); err != nil {
		return InitialPlan{}, setup.ReleaseState{}, err
	}
	_, _, state, err := readPublishState(document.ReleaseStateFile, publisher)
	if err != nil {
		return InitialPlan{}, setup.ReleaseState{}, err
	}
	if state.Current == nil || state.Generation == 0 {
		return InitialPlan{}, setup.ReleaseState{}, ErrConflict
	}
	return plan, state, nil
}

func updatePlanFromInstalledDocument(document setup.InstallationDocument) (InitialPlan, error) {
	if _, err := setup.MarshalInstallationDocument(document); err != nil {
		return InitialPlan{}, ErrConflict
	}
	releaseState, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 0})
	if err != nil {
		return InitialPlan{}, ErrUnavailable
	}
	localRoots, err := setup.SealLocalRootManifestDocument(setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 0, Roots: []setup.LocalRootEntry{},
	})
	if err != nil {
		return InitialPlan{}, ErrUnavailable
	}
	plan := InitialPlan{Authority: Input{Installation: document, ReleaseState: releaseState, LocalRootManifest: localRoots}}
	if err := validateInitialPlan(plan); err != nil {
		return InitialPlan{}, ErrConflict
	}
	return plan, nil
}

func validatePreparedUpdate(ctx context.Context, plan InitialPlan, prepared preparedUpdate, config updateLinuxConfig) error {
	if plan.Authority.Installation.LocalAI && (config.verifyLocalAI == nil || config.verifyLocalAI(ctx) != nil) {
		return ErrUnavailable
	}
	state := prepared.baseState
	manifest := prepared.bundle.manifest
	if state.Current == nil || state.Generation == 0 {
		return ErrConflict
	}
	if state.Candidate != nil && !updateCandidateMatches(state.Candidate, manifest, prepared.bundle.digest) {
		return ErrConflict
	}
	if state.Candidate == nil && publishRecordMatches(state.Current, manifest, prepared.bundle.digest) {
		return verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: config.publisher})
	}
	if err := validateUpdateSchema(state.Current, manifest, config.latestSchema); err != nil {
		return err
	}
	return verifyUpdateCurrentRelease(ctx, plan, state.Current, manifest, config.publisher)
}

// verifyUpdateCurrentRelease keeps ordinary update validation exactly as it
// was, except while the authenticated candidate is the deep-zoom release and
// the installed current tree proves to be the one named predecessor. The
// fallback cannot admit a source artifact and is not exposed to generic
// transition, repair, restore, or release publication code.
func verifyUpdateCurrentRelease(ctx context.Context, plan InitialPlan, current *setup.ReleaseRecord, candidate setup.ReleaseManifest, publisher releasePublisherConfig) error {
	regular := verifyTransitionRelease(ctx, plan, transitionRecordBinding(current), releaseTransitionConfig{publisher: publisher})
	if regular == nil {
		return nil
	}
	if candidate.MediaStackIdentity != runtimecontract.MediaStackIdentity {
		return regular
	}
	if err := verifyTransitionReleaseWithPredecessor(ctx, plan, transitionRecordBinding(current), releaseTransitionConfig{publisher: publisher}, true); err != nil {
		return regular
	}
	return nil
}

// preparedUpdateMediaStackUpgrade determines whether this exact update needs
// the migration, or whether a previous accepted update only needs to durably
// finalize its retained-old marker. It reads no caller path and does not
// allocate/release any candidate; those operations remain under the setup
// lock in the update coordinator.
func preparedUpdateMediaStackUpgrade(
	ctx context.Context,
	plan InitialPlan,
	state setup.ReleaseState,
	manifest setup.ReleaseManifest,
	digest string,
	publisher releasePublisherConfig,
) (bool, bool, error) {
	marker, exists, err := loadMediaStackUpgradeMarker(plan, publisher)
	if err != nil {
		return false, false, err
	}
	if exists && marker.Candidate == (mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}) {
		if marker.Phase == mediaStackUpgradeRetainedOld {
			return false, false, nil
		}
		if state.Current != nil && publishRecordMatches(state.Current, manifest, digest) && state.Candidate == nil {
			return false, true, nil
		}
		return true, true, nil
	}
	if exists && marker.Phase != mediaStackUpgradeRetainedOld {
		return false, false, ErrConflict
	}
	if state.Current == nil || manifest.MediaStackIdentity != runtimecontract.MediaStackIdentity {
		return false, false, nil
	}
	if verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: publisher}) == nil {
		return false, false, nil
	}
	if err := verifyTransitionReleaseWithPredecessor(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: publisher}, true); err != nil {
		return false, false, ErrConflict
	}
	return true, false, nil
}

func selectUpdateOperationLocked(ctx context.Context, plan InitialPlan, prepared preparedUpdate, config updateLinuxConfig) (string, updateProgress, error) {
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return "", 0, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return "", 0, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil {
		return "", 0, err
	}
	manifest, digest := prepared.bundle.manifest, prepared.bundle.digest
	targetAccepted := state.Candidate == nil && publishRecordMatches(state.Current, manifest, digest)
	targetCandidate := updateCandidateMatches(state.Candidate, manifest, digest) && updateRecordEqual(state.Current, prepared.baseState.Current)
	if state.Digest != prepared.baseState.Digest && !targetAccepted && !targetCandidate {
		return "", 0, ErrConflict
	}
	if state.Current == nil || state.Generation == 0 {
		return "", 0, ErrConflict
	}
	if targetAccepted {
		if err := verifyUpdateCurrentRelease(ctx, plan, state.Current, manifest, config.publisher); err != nil {
			return "", 0, err
		}
		return state.Current.OperationID, updateAccepted, nil
	}
	marker, markerExists, markerErr := loadMediaStackUpgradeMarker(plan, config.publisher)
	if markerErr != nil {
		return "", 0, markerErr
	}
	if markerExists && marker.Phase != mediaStackUpgradeRetainedOld {
		if marker.Candidate != (mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}) {
			// A marker can be resumed only by its own authenticated candidate,
			// never merely by a matching release revision.
			return "", 0, ErrConflict
		}
	}
	if state.Candidate != nil {
		if !targetCandidate {
			return "", 0, ErrConflict
		}
		if markerExists && marker.Phase != mediaStackUpgradeRetainedOld && marker.OperationID != state.Candidate.OperationID {
			return "", 0, ErrConflict
		}
		if err := validateUpdateSchema(state.Current, manifest, config.latestSchema); err != nil {
			return "", 0, err
		}
		if err := verifyUpdateCurrentRelease(ctx, plan, state.Current, manifest, config.publisher); err != nil {
			return "", 0, err
		}
		switch state.Candidate.Phase {
		case setup.CandidatePhasePrepared:
			return state.Candidate.OperationID, updateNeedsPublish, nil
		case setup.CandidatePhaseSwitched, setup.CandidatePhaseForward, setup.CandidatePhaseReady:
			// A predecessor-backed candidate can reach switched/forward/ready only after
			// the migration has durably published and qualified the new root and
			// runtime.  Never infer that authority from release state alone: the
			// sealed marker is the recovery evidence binding the retained old
			// root and the exact operation.
			if verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: config.publisher}) != nil {
				if !markerExists || (marker.Phase != mediaStackUpgradeRuntimeConverged && marker.Phase != mediaStackUpgradeOldRestored && marker.Phase != mediaStackUpgradeFailedNewRetained) || marker.OperationID != state.Candidate.OperationID ||
					marker.Candidate != (mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}) {
					return "", 0, ErrConflict
				}
			}
			return state.Candidate.OperationID, updateNeedsActivation, nil
		default:
			return "", 0, ErrConflict
		}
	}
	if markerExists && marker.Phase != mediaStackUpgradeRetainedOld {
		if state.Candidate != nil || state.Current == nil || marker.OperationID == "" ||
			marker.Candidate != (mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}) ||
			(marker.Phase != mediaStackUpgradeOldRestored && marker.Phase != mediaStackUpgradeFailedNewRetained) {
			return "", 0, ErrConflict
		}
		if err := verifyUpdateCurrentRelease(ctx, plan, state.Current, manifest, config.publisher); err != nil {
			return "", 0, err
		}
		return marker.OperationID, updateNeedsPublish, nil
	}
	if !updateRecordEqual(state.Current, prepared.baseState.Current) {
		return "", 0, ErrConflict
	}
	if err := validateUpdateSchema(state.Current, manifest, config.latestSchema); err != nil {
		return "", 0, err
	}
	if err := verifyUpdateCurrentRelease(ctx, plan, state.Current, manifest, config.publisher); err != nil {
		return "", 0, err
	}
	if config.newOperation == nil {
		return "", 0, ErrUnavailable
	}
	operationID, err := config.newOperation()
	if err != nil || operationID == "" {
		return "", 0, ErrUnavailable
	}
	return operationID, updateNeedsPublish, nil
}

func validateUpdateSchema(current *setup.ReleaseRecord, candidate setup.ReleaseManifest, latest func() (int64, error)) error {
	if current == nil || latest == nil {
		return ErrUnavailable
	}
	version, err := latest()
	if err != nil {
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrUnavailable) {
			return err
		}
		return ErrUnavailable
	}
	policy := ReleaseDatabaseSchemaPolicy{
		CandidateMinimum: candidate.SchemaMin, CandidateMaximum: candidate.SchemaMax,
		HasAcceptedCurrent: true, CurrentMinimum: current.SchemaMin, CurrentMaximum: current.SchemaMax,
	}
	if !policy.Accepts(version) {
		return ErrConflict
	}
	return nil
}

func updateCandidateMatches(candidate *setup.CandidateRelease, manifest setup.ReleaseManifest, digest string) bool {
	return candidate != nil && candidate.Purpose == "" && candidate.Revision == manifest.Revision && candidate.ManifestSHA256 == digest &&
		candidate.SchemaMin == manifest.SchemaMin && candidate.SchemaMax == manifest.SchemaMax
}

func updateCandidateMatchesRecord(candidate *setup.CandidateRelease, record *setup.ReleaseRecord) bool {
	return candidate != nil && candidate.Purpose == "" && record != nil && candidate.Revision == record.Revision && candidate.ManifestSHA256 == record.ManifestSHA256 &&
		candidate.SchemaMin == record.SchemaMin && candidate.SchemaMax == record.SchemaMax
}

func updateRecordEqual(first, second *setup.ReleaseRecord) bool {
	if first == nil || second == nil {
		return first == second
	}
	return first.Revision == second.Revision && first.ManifestSHA256 == second.ManifestSHA256 &&
		first.SchemaMin == second.SchemaMin && first.SchemaMax == second.SchemaMax &&
		first.AcceptedAt.Equal(second.AcceptedAt) && first.OperationID == second.OperationID
}
