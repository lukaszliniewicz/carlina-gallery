//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

// cleanRestoreCoordinatorConfig is a private composition seam for the first
// half of protocol-2 recovery. The marker, release state, and deterministic
// database/files staging topology are the recovery record; there is no second
// progress ledger to keep in sync with them.
type cleanRestoreCoordinatorConfig struct {
	authority  cleanRestoreAuthorityConfig
	controller CleanRestoreDatabaseController
	// verifyAuthority is a private full-coordinator seam. The preparation-only
	// entry leaves it nil and therefore accepts only pristine foundation
	// parents; the full coordinator can recognise its exact deterministic
	// runtime artifacts on a post-runtime retry.
	verifyAuthority func(context.Context, authenticatedCleanRestore, cleanRestoreAuthorityConfig) (userObservation, error)
	// publish is a locked, private test seam. Production leaves it nil and
	// calls the concrete publisher below; it cannot introduce a caller-chosen
	// release source, operation, or state authority.
	publish func(context.Context, authenticatedCleanRestore, []byte, unix.Stat_t, setup.ReleaseState, releasePublisherConfig) (ReleasePublishResult, error)
}

// cleanRestorePreparationResult remains package-private because this half has
// not made the recovered database or originals live. It contains only closed
// statuses and cannot be turned into a path or a partially-ready public API.
type cleanRestorePreparationResult struct {
	Database RestoreDatabaseStatus
	Files    RestoreStageStatus
}

func prepareCleanRestoreCoordinatorWithConfig(ctx context.Context, bundlePath, receiptPath, releaseDirectory string,
	config cleanRestoreCoordinatorConfig,
) (cleanRestorePreparationResult, error) {
	if ctx == nil || ctx.Err() != nil || config.controller == nil || !validCleanRestoreAuthorityConfig(config.authority) {
		return cleanRestorePreparationResult{}, ErrUnavailable
	}
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(ctx, bundlePath, receiptPath, releaseDirectory, config.authority.admission)
	if err != nil {
		return cleanRestorePreparationResult{}, normalizeError(err)
	}
	defer cleanup()

	lock, err := config.authority.admission.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return cleanRestorePreparationResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return prepareCleanRestoreCoordinatorLocked(ctx, backup, config)
}

// prepareCleanRestoreCoordinatorLocked owns exactly one setup lock and never
// calls a public wrapper. It establishes authority before publishing the
// generation-zero state, records the restore candidate before staging mutable
// data, and intentionally stops before either promotion or current-link work.
func prepareCleanRestoreCoordinatorLocked(ctx context.Context, backup authenticatedCleanRestore,
	config cleanRestoreCoordinatorConfig,
) (cleanRestorePreparationResult, error) {
	result := cleanRestorePreparationResult{Files: RestoreStageCompleted}
	if ctx == nil || ctx.Err() != nil || config.controller == nil || !validCleanRestoreAuthorityConfig(config.authority) ||
		!validCleanRestoreAuthorityBackup(backup, config.authority) {
		return cleanRestorePreparationResult{}, ErrConflict
	}
	publisher := config.authority.admission.publisher
	statePresent, err := cleanRestoreReleaseStateExists(backup.authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return cleanRestorePreparationResult{}, err
	}
	// A clean host starts with no current link. The one deliberate exception is
	// an exact candidate link that won the no-replace rename just before an
	// interrupted switched-state CAS; the locked transition primitive below is
	// the only code allowed to reconcile that shape.
	if err := requireCleanRestorePreparationLink(ctx, backup, statePresent, publisher); err != nil {
		return cleanRestorePreparationResult{}, err
	}
	if !statePresent {
		if err := bootstrapCleanRestoreAuthorityLocked(ctx, backup, config.authority); err != nil {
			return cleanRestorePreparationResult{}, err
		}
	}
	allowRuntimeResume := false
	if statePresent && config.verifyAuthority != nil {
		_, _, observedState, readErr := readPublishState(backup.authority.Installation.ReleaseStateFile, publisher)
		if readErr != nil {
			return cleanRestorePreparationResult{}, readErr
		}
		allowRuntimeResume = observedState.Generation == 1 && observedState.Current == nil && observedState.Previous == nil &&
			observedState.Candidate != nil && observedState.Candidate.Phase == setup.CandidatePhasePrepared &&
			publishCandidateMatches(observedState.Candidate, backup.release.manifest, backup.release.digest,
				backup.manifest.BackupID, setup.CandidatePurposeRestore)
	}
	verifyAuthority := verifyCleanRestoreAuthorityLocked
	if allowRuntimeResume {
		verifyAuthority = config.verifyAuthority
	}
	service, err := verifyAuthority(ctx, backup, config.authority)
	if err != nil {
		return cleanRestorePreparationResult{}, err
	}
	if !allowRuntimeResume {
		if err := preflightCleanRestoreRuntimeUnitsAbsent(backup.authority.Installation, config.authority.authority); err != nil {
			return cleanRestorePreparationResult{}, err
		}
	}
	// Role convergence is deliberately the first mutable prerequisite after
	// exact authority verification. A role conflict must not leave a prepared
	// release candidate or copied immutable tree behind.
	if err := config.controller.EnsureCleanRestoreRole(ctx, backup.authority.Installation); err != nil {
		return cleanRestorePreparationResult{}, normalizeError(err)
	}
	if !statePresent {
		if err := persistCleanRestoreGenesisState(ctx, backup, config.authority); err != nil {
			return cleanRestorePreparationResult{}, err
		}
	}

	stateBytes, stateVersion, state, err := readPublishState(backup.authority.Installation.ReleaseStateFile, publisher)
	if err != nil || !validCleanRestorePreparationState(state, backup) {
		return cleanRestorePreparationResult{}, ErrConflict
	}
	publish := config.publish
	if publish == nil {
		publish = publishCleanRestorePreparedReleaseLocked
	}
	if _, err := publish(ctx, backup, stateBytes, stateVersion, state, publisher); err != nil {
		return cleanRestorePreparationResult{}, err
	}

	executable, err := openCleanRestorePreparedExecutable(ctx, backup, publisher)
	if err != nil {
		return cleanRestorePreparationResult{}, err
	}
	defer executable.Close() //nolint:errcheck
	archive, err := openAuthenticatedRestoreBackupDatabase(ctx, backup.root, backup.rootMountID, backup.manifest, publisher.root)
	if err != nil {
		return cleanRestorePreparationResult{}, err
	}
	defer archive.Close() //nolint:errcheck
	database, err := config.controller.RestoreDatabase(ctx, backup.authority.Installation, executable, archive, backup.manifest)
	if err != nil || (database.Status != RestoreDatabasePrepared && database.Status != RestoreDatabaseUnchanged) ||
		!restoreFactsMatchBackup(database.Facts, backup.manifest) {
		if err != nil {
			return cleanRestorePreparationResult{}, normalizeError(err)
		}
		return cleanRestorePreparationResult{}, ErrRestorePending
	}
	result.Database = database.Status

	prepared, err := prepareCleanRestoreManagedOriginals(ctx, cleanRestoreManagedBackup(backup, service), publisher)
	if err != nil {
		return cleanRestorePreparationResult{}, err
	}
	prepared.close()
	return result, nil
}

func cleanRestoreManagedBackup(backup authenticatedCleanRestore, service userObservation) authenticatedBackup {
	release := &setup.ReleaseRecord{Revision: backup.release.manifest.Revision, ManifestSHA256: backup.release.digest,
		SchemaMin: backup.release.manifest.SchemaMin, SchemaMax: backup.release.manifest.SchemaMax}
	return authenticatedBackup{manifest: backup.manifest, root: backup.root, rootPath: backup.rootPath, plan: backup.plan, release: release, service: service}
}

func cleanRestoreReleaseStateExists(path string, publisher releasePublisherConfig) (bool, error) {
	parent, name, err := openParent(path, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false,
		parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if errors.Is(err, syscall.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, ErrUnsafe
	}
	if closeErr := unix.Close(fd); closeErr != nil {
		return false, ErrUnavailable
	}
	return true, nil
}

func persistCleanRestoreGenesisState(ctx context.Context, backup authenticatedCleanRestore, config cleanRestoreAuthorityConfig) error {
	encoded, err := setup.MarshalReleaseState(backup.plan.Authority.ReleaseState)
	if err != nil || backup.plan.Authority.ReleaseState.Generation != 0 {
		return ErrConflict
	}
	_, err = convergeCleanRestoreAuthorityTarget(ctx, target{stage: StageReleaseState,
		path: backup.authority.Installation.ReleaseStateFile, bytes: encoded}, config.authority)
	return err
}

func validCleanRestorePreparationState(state setup.ReleaseState, backup authenticatedCleanRestore) bool {
	if state.Current != nil || state.Previous != nil {
		return false
	}
	if state.Generation == 0 {
		return state.Candidate == nil
	}
	return state.Generation == 1 && state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhasePrepared &&
		publishCandidateMatches(state.Candidate, backup.release.manifest, backup.release.digest, backup.manifest.BackupID, setup.CandidatePurposeRestore)
}

func requireCleanRestoreCurrentLinkAbsent(document setup.InstallationDocument, publisher releasePublisherConfig) error {
	parent, name, err := openParent(document.CurrentReleaseLink, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false,
		parentContract{owner: publisher.root, mode: publishDirectoryMode})
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err == nil {
		_ = unix.Close(fd)
		return ErrConflict
	}
	return ErrUnsafe
}

func requireCleanRestorePreparationLink(ctx context.Context, backup authenticatedCleanRestore, statePresent bool,
	publisher releasePublisherConfig,
) error {
	if !statePresent {
		return requireCleanRestoreCurrentLinkAbsent(backup.authority.Installation, publisher)
	}
	_, _, state, err := readPublishState(backup.authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return err
	}
	if state.Generation == 0 && state.Current == nil && state.Previous == nil && state.Candidate == nil {
		return requireCleanRestoreCurrentLinkAbsent(backup.authority.Installation, publisher)
	}
	if state.Current != nil || state.Previous != nil || state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhasePrepared ||
		!publishCandidateMatches(state.Candidate, backup.release.manifest, backup.release.digest, backup.manifest.BackupID, setup.CandidatePurposeRestore) {
		return ErrConflict
	}
	transition := releaseTransitionConfig{publisher: publisher}
	parent, name, err := openTransitionLinkParent(backup.authority.Installation.CurrentReleaseLink, transition)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, publisher.root)
	if err != nil {
		return err
	}
	if !link.exists {
		return nil
	}
	target, targetErr := canonicalTransitionTarget(backup.authority.Installation, state.Candidate.Revision)
	if targetErr != nil || !transitionTargetMatches(link.target, "", "", target, transitionCandidateAbsoluteTarget(backup.authority.Installation, state.Candidate)) {
		return ErrConflict
	}
	if err := verifyTransitionRelease(ctx, backup.plan, transitionCandidateBinding(state.Candidate), transition); err != nil {
		return err
	}
	return nil
}

func publishCleanRestorePreparedReleaseLocked(ctx context.Context, backup authenticatedCleanRestore, stateBytes []byte, stateVersion unix.Stat_t,
	state setup.ReleaseState, publisher releasePublisherConfig,
) (ReleasePublishResult, error) {
	if ctx == nil || ctx.Err() != nil || !validCleanRestorePreparationState(state, backup) ||
		!validPublishManifestBounds(backup.release.manifest) || !validPublishOperation(backup.release.manifest, backup.release.digest, backup.manifest.BackupID, publisher.now) {
		return ReleasePublishResult{}, ErrConflict
	}
	if err := validateInstalledPublishAuthority(backup.plan, publisher); err != nil {
		return ReleasePublishResult{}, err
	}
	document := backup.authority.Installation
	if err := convergePublishReleaseLayout(ctx, document.ReleaseRoot, publisher); err != nil {
		return ReleasePublishResult{}, err
	}
	if _, err := preflightPublishTarget(ctx, document.ReleaseRoot, backup.release.manifest, backup.release.manifestBytes, backup.release.signature, publisher); err != nil {
		return ReleasePublishResult{}, err
	}
	stateStatus, state, err := reservePublishCandidate(ctx, stateBytes, stateVersion, state, backup.release.manifest, backup.release.digest,
		backup.manifest.BackupID, setup.CandidatePurposeRestore, document.ReleaseStateFile, publisher)
	if err != nil {
		return ReleasePublishResult{}, err
	}
	if !validCleanRestorePreparationState(state, backup) {
		return ReleasePublishResult{}, ErrConflict
	}
	treeStatus, err := publishImmutableTree(ctx, backup.release.source, document.ReleaseRoot, backup.release.manifest, backup.release.manifestBytes,
		backup.release.signature, backup.manifest.BackupID, publisher)
	if err != nil {
		return ReleasePublishResult{}, err
	}
	return ReleasePublishResult{State: stateStatus, Tree: treeStatus}, nil
}

func openCleanRestorePreparedExecutable(ctx context.Context, backup authenticatedCleanRestore, publisher releasePublisherConfig) (*os.File, error) {
	candidate := &setup.CandidateRelease{Revision: backup.release.manifest.Revision, ManifestSHA256: backup.release.digest,
		SchemaMin: backup.release.manifest.SchemaMin, SchemaMax: backup.release.manifest.SchemaMax}
	return openVerifiedReleaseDatabaseExecutable(ctx, backup.plan, candidate, releaseDatabaseConfig{publisher: publisher})
}

// verifyCleanRestoreAuthorityForRuntimeResume permits exactly the sealed
// environment/unit set after it has been checked byte-for-byte. A first run
// still takes the strict foundation path; this fallback exists only to resume
// an interruption after runtime persistence but before the link switch.
func verifyCleanRestoreAuthorityForRuntimeResume(ctx context.Context, backup authenticatedCleanRestore,
	config cleanRestoreAuthorityConfig, runtime runtimeFilesConfig,
) (userObservation, error) {
	return verifyCleanRestoreAuthorityWithRuntimeLocked(ctx, backup, config, runtime, false, false)
}

func verifyCleanRestoreAuthorityWithRuntimeLocked(ctx context.Context, backup authenticatedCleanRestore,
	config cleanRestoreAuthorityConfig, runtime runtimeFilesConfig, allowBootstrapProof, requireCompleteRuntime bool,
) (userObservation, error) {
	if err := validateRuntimeFilesInvocation(ctx, backup.plan, runtime); err != nil {
		return userObservation{}, err
	}
	rendered, err := RenderRuntimeFiles(backup.plan)
	if err != nil {
		return userObservation{}, err
	}
	artifacts, err := runtimeArtifacts(backup.plan, rendered)
	if err != nil {
		return userObservation{}, err
	}
	allowed := make([]cleanRestoreAuthorityPreflightPath, 0, len(artifacts)+1)
	for _, artifact := range artifacts {
		// Only the environment file shares the authority-owned configuration
		// parent. UnitDirectory is not a recovery-owned inventory parent (a
		// real host may have unrelated units), so its four fixed names are
		// verified below without broadening the foundation enumeration.
		if artifact.parent == filepath.Dir(backup.authority.Installation.EnvironmentFile) {
			allowed = append(allowed, cleanRestoreAuthorityPreflightPath{path: artifact.path,
				contract: parentContract{owner: config.authority.owner, mode: configurationDirectoryMode}, allowOnResume: true})
		}
	}
	if allowBootstrapProof {
		for _, name := range []string{bootstrapProofFilename, bootstrapProofTemporaryName(backup.manifest.BackupID)} {
			allowed = append(allowed, cleanRestoreAuthorityPreflightPath{
				path:     filepath.Join(backup.authority.Installation.RecoveryDirectory, name),
				contract: parentContract{owner: config.authority.owner, mode: privateDirectoryMode}, allowOnResume: true,
			})
		}
	}
	service, err := verifyCleanRestoreAuthorityLockedWithAllowed(ctx, backup, config, allowed)
	if err != nil {
		return userObservation{}, err
	}
	for _, artifact := range artifacts {
		parent, openErr := openRuntimeParent(artifact, runtime)
		if openErr != nil {
			return userObservation{}, openErr
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, runtime.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil || closeErr != nil || (requireCompleteRuntime && status != RuntimeStatusUnchanged) ||
			(!requireCompleteRuntime && status != RuntimeStatusUnchanged && status != RuntimeStatusCreated) {
			if inspectErr != nil {
				return userObservation{}, inspectErr
			}
			return userObservation{}, ErrConflict
		}
	}
	return service, nil
}
