//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const maximumTransitionLinkBytes = 4096

// releaseTransitionConfig deliberately embeds the publisher configuration so
// activation uses the same protected state, lock, trust, and exact-tree
// boundaries as publication without creating a second host authority model.
type releaseTransitionConfig struct {
	publisher     releasePublisherConfig
	temporaryName func(string) (string, error)
	createSymlink func(string, int, string) error
	// allowExactMediaStackPredecessor is set only by the sealed update
	// migration while its candidate is bound by a protected marker. It never
	// changes ordinary release admission or standalone transition behavior.
	allowExactMediaStackPredecessor bool
}

func switchPreparedRelease(ctx context.Context, plan InitialPlan, operationID string) (ReleaseTransitionResult, error) {
	return switchPreparedReleaseWithConfig(ctx, plan, operationID, productionReleaseTransitionConfig())
}

func recoverSwitchedRelease(ctx context.Context, plan InitialPlan) (ReleaseTransitionResult, error) {
	return recoverSwitchedReleaseWithRuntimeConfig(ctx, plan, productionReleaseRecoveryConfig())
}

func productionReleaseTransitionConfig() releaseTransitionConfig {
	return releaseTransitionConfig{
		publisher: productionReleasePublisherConfig(),
		temporaryName: func(operationID string) (string, error) {
			return transitionTemporaryName(operationID)
		},
		createSymlink: unix.Symlinkat,
	}
}

func switchPreparedReleaseWithConfig(ctx context.Context, plan InitialPlan, operationID string, config releaseTransitionConfig) (ReleaseTransitionResult, error) {
	if err := validateTransitionInvocation(ctx, plan, config); err != nil {
		return ReleaseTransitionResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseTransitionResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return switchPreparedReleaseLocked(ctx, plan, operationID, "", config)
}

// switchPreparedReleaseLocked is the lock-held branch primitive used by the
// activation coordinator. Its caller must have already acquired the same
// validated setup lock used by the public wrapper above.
func switchPreparedReleaseLocked(ctx context.Context, plan InitialPlan, operationID string, purpose setup.CandidatePurpose, config releaseTransitionConfig) (ReleaseTransitionResult, error) {
	document := plan.Authority.Installation
	if err := checkConvergeContext(ctx); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}

	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Purpose != purpose {
		return ReleaseTransitionResult{}, ErrConflict
	}
	if state.Candidate.Phase != setup.CandidatePhasePrepared && state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseReady {
		return ReleaseTransitionResult{}, ErrConflict
	}
	if err := verifyTransitionStateTrees(ctx, plan, state, config); err != nil {
		return ReleaseTransitionResult{}, err
	}

	oldTarget, candidateTarget, err := transitionTargets(document, state.Current, state.Candidate)
	if err != nil {
		return ReleaseTransitionResult{}, ErrConflict
	}
	parent, linkName, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := cleanupInterruptedTransitionTemps(ctx, parent, operationID, candidateTarget, config); err != nil {
		return ReleaseTransitionResult{}, err
	}

	link, err := observeTransitionLink(parent, linkName, config.publisher.root)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if state.Candidate.Phase == setup.CandidatePhasePrepared {
		if !link.exists && state.Current != nil {
			return ReleaseTransitionResult{}, ErrConflict
		}
		if link.exists && !transitionTargetMatches(link.target, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
			return ReleaseTransitionResult{}, ErrConflict
		}
		linkStatus, err := ensureTransitionLink(ctx, parent, linkName, link, candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate), operationID, config)
		if err != nil {
			return ReleaseTransitionResult{}, err
		}
		_, encoded, err := switchedTransitionSuccessor(state)
		if err != nil {
			return ReleaseTransitionResult{}, err
		}
		stateStatus, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config)
		if err != nil {
			return ReleaseTransitionResult{}, err
		}
		return ReleaseTransitionResult{Link: linkStatus, State: stateStatus}, nil
	}

	// A state write may have completed before its durability acknowledgement.
	// The switched/ready candidate link is consequently an exact idempotent
	// outcome, but it is still re-synced before success is reported.
	if !link.exists || !transitionTargetMatches(link.target, "", "", candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
		return ReleaseTransitionResult{}, ErrConflict
	}
	if err := resyncObservedTransitionLink(parent, linkName, config, candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := resyncPublishState(ctx, document.ReleaseStateFile, stateBytes, config.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}
	return ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUnchanged}, nil
}

// recoverSwitchedReleaseWithConfig is the private link/state-only branch
// primitive retained for focused descriptor tests. Exported recovery uses the
// lifecycle-aware coordinator so it cannot clear the candidate before runtime
// coheres with the restored accepted release.
func recoverSwitchedReleaseWithConfig(ctx context.Context, plan InitialPlan, config releaseTransitionConfig) (ReleaseTransitionResult, error) {
	if err := validateTransitionInvocation(ctx, plan, config); err != nil {
		return ReleaseTransitionResult{}, err
	}
	document := plan.Authority.Installation
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseTransitionResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	if err := checkConvergeContext(ctx); err != nil {
		return ReleaseTransitionResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return ReleaseTransitionResult{}, err
	}

	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if state.Current == nil || state.Candidate == nil || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseReady) {
		return ReleaseTransitionResult{}, ErrConflict
	}
	if err := verifyTransitionStateTrees(ctx, plan, state, config); err != nil {
		return ReleaseTransitionResult{}, err
	}

	oldTarget, candidateTarget, err := transitionTargets(document, state.Current, state.Candidate)
	if err != nil {
		return ReleaseTransitionResult{}, ErrConflict
	}
	parent, linkName, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := cleanupInterruptedTransitionTemps(ctx, parent, state.Candidate.OperationID, oldTarget, config); err != nil {
		return ReleaseTransitionResult{}, err
	}
	link, err := observeTransitionLink(parent, linkName, config.publisher.root)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	if !link.exists || !transitionTargetMatches(link.target, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), candidateTarget, transitionCandidateAbsoluteTarget(document, state.Candidate)) {
		return ReleaseTransitionResult{}, ErrConflict
	}
	linkStatus, err := ensureTransitionLink(ctx, parent, linkName, link, oldTarget, transitionRecordAbsoluteTarget(document, state.Current), state.Candidate.OperationID, config)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	_, encoded, err := recoveryTransitionSuccessor(state)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	stateStatus, err := persistTransitionState(ctx, document.ReleaseStateFile, stateBytes, stateVersion, encoded, config)
	if err != nil {
		return ReleaseTransitionResult{}, err
	}
	return ReleaseTransitionResult{Link: linkStatus, State: stateStatus}, nil
}

func validateTransitionInvocation(ctx context.Context, plan InitialPlan, config releaseTransitionConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || config.publisher.isRoot == nil || config.publisher.anchor == "" || config.publisher.installation == "" || config.publisher.lockPath == "" ||
		config.publisher.acquireLock == nil || config.publisher.syncFile == nil || config.publisher.syncDirectory == nil || config.publisher.renameReplace == nil ||
		config.publisher.stagingName == nil || config.publisher.verifyTree == nil || config.temporaryName == nil || config.createSymlink == nil {
		return ErrUnavailable
	}
	if config.publisher.requireRoot && !config.publisher.isRoot() {
		return ErrUnavailable
	}
	document := plan.Authority.Installation
	if config.publisher.production && (config.publisher.anchor != "/" || config.publisher.root != (owner{}) || config.publisher.installation != installationAuthorityPath || config.publisher.lockPath != setupLockPath ||
		document.ReleaseRoot != initialReleaseRoot || document.ReleaseStateFile != initialReleaseStateFile || document.CurrentReleaseLink != initialCurrentReleaseLink ||
		document.RecoveryDirectory != initialRecoveryDirectory) {
		return ErrInvalidInput
	}
	return checkConvergeContext(ctx)
}

func verifyTransitionStateTrees(ctx context.Context, plan InitialPlan, state setup.ReleaseState, config releaseTransitionConfig) error {
	if state.Current != nil {
		if err := verifyTransitionReleaseWithPredecessor(ctx, plan, transitionRecordBinding(state.Current), config, config.allowExactMediaStackPredecessor); err != nil {
			return err
		}
	}
	if state.Candidate == nil {
		return ErrConflict
	}
	return verifyTransitionReleaseWithPredecessor(ctx, plan, transitionCandidateBinding(state.Candidate), config, false)
}

type transitionReleaseBinding struct {
	revision  string
	digest    string
	schemaMin uint32
	schemaMax uint32
}

func transitionRecordBinding(record *setup.ReleaseRecord) transitionReleaseBinding {
	return transitionReleaseBinding{revision: record.Revision, digest: record.ManifestSHA256, schemaMin: record.SchemaMin, schemaMax: record.SchemaMax}
}

func transitionCandidateBinding(candidate *setup.CandidateRelease) transitionReleaseBinding {
	return transitionReleaseBinding{revision: candidate.Revision, digest: candidate.ManifestSHA256, schemaMin: candidate.SchemaMin, schemaMax: candidate.SchemaMax}
}

// verifyTransitionRelease reads the signed envelope through stable no-follow
// descriptors and then delegates the final immutable-tree proof to the same
// verifier used by publishing. This is intentionally before every link/state
// mutation.
func verifyTransitionRelease(ctx context.Context, plan InitialPlan, binding transitionReleaseBinding, config releaseTransitionConfig) error {
	return verifyTransitionReleaseWithPredecessor(ctx, plan, binding, config, false)
}

// verifyTransitionReleaseWithPredecessor is a private migration-only
// extension of ordinary release-tree verification. The boolean must be true
// only while an authenticated deep-zoom update has independently proven that
// this binding is its exact installed predecessor; callers outside that path
// use verifyTransitionRelease and retain the normal payload identity gate.
func verifyTransitionReleaseWithPredecessor(
	ctx context.Context,
	plan InitialPlan,
	binding transitionReleaseBinding,
	config releaseTransitionConfig,
	allowExactPredecessor bool,
) error {
	document := plan.Authority.Installation
	if ctx == nil || ctx.Err() != nil || binding.revision == "" || binding.digest == "" {
		return ErrUnavailable
	}
	root := filepath.Join(document.ReleaseRoot, binding.revision)
	source, err := openPublishSourceRoot(root)
	if err != nil {
		return ErrConflict
	}
	defer unix.Close(source.fd) //nolint:errcheck
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	payloadErr := ValidateReleaseRuntimePayloadManifest(plan, manifest)
	if payloadErr != nil && allowExactPredecessor {
		payloadErr = validateExactMediaStackPredecessorPayload(plan, manifest)
	}
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) ||
		setup.VerifyReleaseManifest(manifest, signature, document.ReleaseTrustKeyID, cloneReleaseTrust(config.publisher.trustKeys)) != nil ||
		payloadErr != nil || validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		return ErrConflict
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != binding.revision || digest != binding.digest || manifest.SchemaMin != binding.schemaMin || manifest.SchemaMax != binding.schemaMax {
		return ErrConflict
	}
	if !config.publisher.verifyTree(ctx, root, manifestBytes, signature, manifest) {
		return ErrConflict
	}
	return nil
}

func transitionTargets(document setup.InstallationDocument, current *setup.ReleaseRecord, candidate *setup.CandidateRelease) (string, string, error) {
	if candidate == nil {
		return "", "", errors.New("missing candidate")
	}
	candidateTarget, err := canonicalTransitionTarget(document, candidate.Revision)
	if err != nil {
		return "", "", err
	}
	if current == nil {
		return "", candidateTarget, nil
	}
	oldTarget, err := canonicalTransitionTarget(document, current.Revision)
	if err != nil {
		return "", "", err
	}
	return oldTarget, candidateTarget, nil
}

func canonicalTransitionTarget(document setup.InstallationDocument, revision string) (string, error) {
	if revision == "" || filepath.Base(revision) != revision || filepath.Clean(revision) != revision {
		return "", ErrConflict
	}
	absolute := filepath.Join(document.ReleaseRoot, revision)
	relative, err := filepath.Rel(filepath.Dir(document.CurrentReleaseLink), absolute)
	if err != nil || relative == "." || filepath.IsAbs(relative) || filepath.Clean(relative) != relative || filepath.Join(filepath.Dir(document.CurrentReleaseLink), relative) != absolute {
		return "", ErrConflict
	}
	return relative, nil
}

func transitionRecordAbsoluteTarget(document setup.InstallationDocument, record *setup.ReleaseRecord) string {
	if record == nil {
		return ""
	}
	return filepath.Join(document.ReleaseRoot, record.Revision)
}

func transitionCandidateAbsoluteTarget(document setup.InstallationDocument, candidate *setup.CandidateRelease) string {
	if candidate == nil {
		return ""
	}
	return filepath.Join(document.ReleaseRoot, candidate.Revision)
}

func openTransitionLinkParent(link string, config releaseTransitionConfig) (int, string, error) {
	parent, name, err := openParent(link, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: publishDirectoryMode})
	if err != nil {
		return -1, "", normalizeError(err)
	}
	return parent, name, nil
}

type transitionLink struct {
	exists  bool
	target  string
	version unix.Stat_t
}

func observeTransitionLink(parent int, name string, expected owner) (transitionLink, error) {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return transitionLink{}, nil
	}
	if err != nil {
		return transitionLink{}, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return transitionLink{}, ErrUnavailable
	}
	if nodeType(before.Mode) != unix.S_IFLNK || int(before.Uid) != expected.uid || int(before.Gid) != expected.gid {
		return transitionLink{}, ErrConflict
	}
	target, err := readTransitionLinkAt(parent, name)
	if err != nil {
		return transitionLink{}, err
	}
	verifyFD, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return transitionLink{}, ErrConflict
	}
	defer unix.Close(verifyFD) //nolint:errcheck
	var after unix.Stat_t
	if err := unix.Fstat(verifyFD, &after); err != nil || !sameFileVersion(before, after) {
		return transitionLink{}, ErrConflict
	}
	return transitionLink{exists: true, target: target, version: before}, nil
}

func readTransitionLinkAt(parent int, name string) (string, error) {
	buffer := make([]byte, maximumTransitionLinkBytes)
	length, err := unix.Readlinkat(parent, name, buffer)
	if err != nil || length <= 0 || length >= len(buffer) {
		return "", ErrConflict
	}
	return string(buffer[:length]), nil
}

func transitionTargetMatches(actual, oldRelative, oldAbsolute, candidateRelative, candidateAbsolute string) bool {
	return actual == candidateRelative || actual == candidateAbsolute || (oldRelative != "" && (actual == oldRelative || actual == oldAbsolute))
}

func ensureTransitionLink(ctx context.Context, parent int, finalName string, observed transitionLink, desired, absoluteDesired, operationID string, config releaseTransitionConfig) (status ReleaseTransitionStatus, resultErr error) {
	if ctx == nil || ctx.Err() != nil {
		return "", ErrUnavailable
	}
	if observed.exists && transitionTargetMatches(observed.target, desired, absoluteDesired, "", "") {
		if err := resyncObservedTransitionLink(parent, finalName, config, desired, absoluteDesired); err != nil {
			return "", err
		}
		return ReleaseTransitionStatusUnchanged, nil
	}
	temporary, err := config.temporaryName(operationID)
	if err != nil || filepath.Base(temporary) != temporary || !strings.HasPrefix(temporary, transitionTempPrefix(operationID)) || temporary == transitionTempPrefix(operationID) {
		return "", ErrUnavailable
	}
	if err := config.createSymlink(desired, parent, temporary); err != nil {
		return "", ErrUnavailable
	}
	owned := true
	defer func() {
		if owned {
			if err := removeOwnedTransitionTemporary(parent, temporary, desired, config); err != nil {
				status, resultErr = "", ErrUnavailable
			}
		}
	}()
	if err := checkTransitionTemporary(parent, temporary, desired, config.publisher.root); err != nil {
		return "", err
	}
	current, err := observeTransitionLink(parent, finalName, config.publisher.root)
	if err != nil {
		return "", err
	}
	if current.exists && transitionTargetMatches(current.target, desired, absoluteDesired, "", "") {
		if err := resyncObservedTransitionLink(parent, finalName, config, desired, absoluteDesired); err != nil {
			return "", err
		}
		return ReleaseTransitionStatusUnchanged, nil
	}
	if current.exists && !sameFileVersion(current.version, observed.version) {
		return "", ErrConflict
	}
	if !current.exists && observed.exists {
		return "", ErrConflict
	}
	if err := config.publisher.renameReplace(parent, temporary, parent, finalName); err != nil {
		return "", ErrUnavailable
	}
	owned = false
	if err := config.publisher.syncDirectory(parent); err != nil {
		return "", ErrUnavailable
	}
	if err := resyncObservedTransitionLink(parent, finalName, config, desired); err != nil {
		return "", err
	}
	return ReleaseTransitionStatusUpdated, nil
}

func removeOwnedTransitionTemporary(parent int, name, desired string, config releaseTransitionConfig) error {
	if err := checkTransitionTemporary(parent, name, desired, config.publisher.root); err != nil {
		return err
	}
	if err := unix.Unlinkat(parent, name, 0); err != nil {
		return err
	}
	return config.publisher.syncDirectory(parent)
}

func resyncObservedTransitionLink(parent int, name string, config releaseTransitionConfig, expected ...string) error {
	link, err := observeTransitionLink(parent, name, config.publisher.root)
	matched := false
	for _, target := range expected {
		matched = matched || link.target == target
	}
	if err != nil || !link.exists || !matched {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func checkTransitionTemporary(parent int, name, desired string, expected owner) error {
	link, err := observeTransitionLink(parent, name, expected)
	if err != nil || !link.exists || link.target != desired {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}

func transitionTemporaryName(operationID string) (string, error) {
	randomName, err := temporaryName(time.Now)
	if err != nil {
		return "", err
	}
	return transitionTempPrefix(operationID) + strings.TrimPrefix(randomName, ".carlina-authority-"), nil
}

func transitionTempPrefix(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return ".carlina-transition-" + hex.EncodeToString(sum[:]) + "-"
}

func cleanupInterruptedTransitionTemps(ctx context.Context, parent int, operationID, desired string, config releaseTransitionConfig) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	directoryFD, err := unix.Openat(parent, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(directoryFD), "carlina-release-transition-recovery")
	if directory == nil {
		_ = unix.Close(directoryFD)
		return ErrUnavailable
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return ErrUnavailable
	}
	prefix := transitionTempPrefix(operationID)
	names := make([]string, 0)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		if err := checkTransitionTemporary(parent, name, desired, config.publisher.root); err != nil {
			return ErrUnavailable
		}
		if err := unix.Unlinkat(parent, name, 0); err != nil {
			return ErrUnavailable
		}
	}
	if len(names) > 0 && config.publisher.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func switchedTransitionSuccessor(previous setup.ReleaseState) (setup.ReleaseState, []byte, error) {
	if previous.Candidate == nil || previous.Candidate.Phase != setup.CandidatePhasePrepared || previous.Generation == ^uint64(0) {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: previous.Generation + 1, Current: copyPublishRecord(previous.Current), Previous: copyPublishRecord(previous.Previous), Candidate: &setup.CandidateRelease{
		Revision: previous.Candidate.Revision, ManifestSHA256: previous.Candidate.ManifestSHA256, SchemaMin: previous.Candidate.SchemaMin, SchemaMax: previous.Candidate.SchemaMax,
		PreparedAt: previous.Candidate.PreparedAt, OperationID: previous.Candidate.OperationID, Purpose: previous.Candidate.Purpose, Phase: setup.CandidatePhaseSwitched,
	}}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateSuccessor(previous, sealed) != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	return sealed, encoded, nil
}

func readyTransitionSuccessor(previous setup.ReleaseState) (setup.ReleaseState, []byte, error) {
	if previous.Candidate == nil || (previous.Candidate.Phase != setup.CandidatePhaseSwitched && previous.Candidate.Phase != setup.CandidatePhaseForward) || previous.Generation == ^uint64(0) {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: copyPublishRecord(previous.Current), Previous: copyPublishRecord(previous.Previous), Candidate: &setup.CandidateRelease{
			Revision: previous.Candidate.Revision, ManifestSHA256: previous.Candidate.ManifestSHA256, SchemaMin: previous.Candidate.SchemaMin, SchemaMax: previous.Candidate.SchemaMax,
			PreparedAt: previous.Candidate.PreparedAt, OperationID: previous.Candidate.OperationID, Purpose: previous.Candidate.Purpose, Phase: setup.CandidatePhaseReady,
		}}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateSuccessor(previous, sealed) != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	return sealed, encoded, nil
}

// forwardTransitionSuccessor is the irreversible release-state checkpoint
// written after the candidate migration ledger crosses the predecessor's
// declared compatibility maximum.  It intentionally carries no schema value:
// the sealed candidate range and candidate-bound database probe remain the
// authority for that fact.
func forwardTransitionSuccessor(previous setup.ReleaseState) (setup.ReleaseState, []byte, error) {
	if previous.Candidate == nil || previous.Candidate.Phase != setup.CandidatePhaseSwitched || previous.Current == nil || previous.Generation == ^uint64(0) {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: copyPublishRecord(previous.Current), Previous: copyPublishRecord(previous.Previous), Candidate: &setup.CandidateRelease{
			Revision: previous.Candidate.Revision, ManifestSHA256: previous.Candidate.ManifestSHA256, SchemaMin: previous.Candidate.SchemaMin, SchemaMax: previous.Candidate.SchemaMax,
			PreparedAt: previous.Candidate.PreparedAt, OperationID: previous.Candidate.OperationID, Purpose: previous.Candidate.Purpose, Phase: setup.CandidatePhaseForward,
		}}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateSuccessor(previous, sealed) != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	return sealed, encoded, nil
}

func acceptedTransitionSuccessor(previous setup.ReleaseState, acceptedAt time.Time) (setup.ReleaseState, []byte, error) {
	if previous.Candidate == nil || previous.Candidate.Phase != setup.CandidatePhaseReady || previous.Generation == ^uint64(0) ||
		acceptedAt.IsZero() || acceptedAt.Location() != time.UTC || acceptedAt.Before(previous.Candidate.PreparedAt) ||
		(previous.Current != nil && !previous.Current.AcceptedAt.Before(acceptedAt)) {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	candidate := previous.Candidate
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: &setup.ReleaseRecord{Revision: candidate.Revision, ManifestSHA256: candidate.ManifestSHA256, SchemaMin: candidate.SchemaMin, SchemaMax: candidate.SchemaMax,
			AcceptedAt: acceptedAt, OperationID: candidate.OperationID},
		Previous: copyPublishRecord(previous.Current)}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateSuccessor(previous, sealed) != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	return sealed, encoded, nil
}

func recoveryTransitionSuccessor(previous setup.ReleaseState) (setup.ReleaseState, []byte, error) {
	if previous.Current == nil || previous.Candidate == nil || (previous.Candidate.Phase != setup.CandidatePhaseSwitched && previous.Candidate.Phase != setup.CandidatePhaseReady) || previous.Generation == ^uint64(0) {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: previous.Generation + 1, Current: copyPublishRecord(previous.Current), Previous: copyPublishRecord(previous.Previous)}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateRecoverySuccessor(previous, sealed) != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return setup.ReleaseState{}, nil, ErrConflict
	}
	return sealed, encoded, nil
}

func persistTransitionState(ctx context.Context, statePath string, expected []byte, version unix.Stat_t, next []byte, config releaseTransitionConfig) (ReleaseTransitionStatus, error) {
	err := persistPublishStateCAS(ctx, statePath, expected, version, next, config.publisher)
	if err == nil {
		return ReleaseTransitionStatusUpdated, nil
	}
	if !errors.Is(err, ErrUnavailable) {
		return "", err
	}
	actual, _, _, readErr := readPublishState(statePath, config.publisher)
	if readErr != nil || !bytes.Equal(actual, next) {
		return "", ErrUnavailable
	}
	if err := resyncPublishState(ctx, statePath, next, config.publisher); err != nil {
		return "", err
	}
	return ReleaseTransitionStatusUnchanged, nil
}
