//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const bootstrapProofRotationDomain = "carlina-gallery.bootstrap-proof.rotate.v1\x00"

func rotateInstalledBootstrapProof(ctx context.Context, rotator BootstrapProofRotator) (BootstrapProofResult, error) {
	return rotateInstalledBootstrapProofWithConfig(ctx, rotator, productionBootstrapProofConfig())
}

func rotateInstalledBootstrapProofWithConfig(ctx context.Context, rotator BootstrapProofRotator, config bootstrapProofConfig) (BootstrapProofResult, error) {
	if err := validateBootstrapProofRotationInvocation(ctx, rotator, config); err != nil {
		return BootstrapProofResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return BootstrapProofResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if state.Current == nil || state.Candidate != nil {
		return BootstrapProofResult{}, ErrConflict
	}
	return rotateBootstrapProofLocked(ctx, plan, state.Current.OperationID, rotator, config)
}

func validateBootstrapProofRotationInvocation(ctx context.Context, rotator BootstrapProofRotator, config bootstrapProofConfig) error {
	if ctx == nil || ctx.Err() != nil || rotator == nil || config.publisher.isRoot == nil || config.publisher.anchor == "" ||
		config.publisher.installation == "" || config.publisher.lockPath == "" || config.publisher.acquireLock == nil ||
		config.publisher.syncFile == nil || config.publisher.syncDirectory == nil || config.publisher.renameReplace == nil ||
		config.publisher.verifyTree == nil || config.openSink == nil || config.link == nil || config.unlink == nil {
		return ErrUnavailable
	}
	if config.publisher.requireRoot && !config.publisher.isRoot() {
		return ErrUnavailable
	}
	return checkConvergeContext(ctx)
}

func rotateBootstrapProofLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	rotator BootstrapProofRotator,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return BootstrapProofResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return BootstrapProofResult{}, err
	}
	document := plan.Authority.Installation
	_, _, state, err := readPublishState(document.ReleaseStateFile, config.publisher)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if state.Current == nil || state.Candidate != nil || state.Current.OperationID != operationID {
		return BootstrapProofResult{}, ErrConflict
	}
	transition := releaseTransitionConfig{publisher: config.publisher}
	if err := verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), transition); err != nil {
		return BootstrapProofResult{}, err
	}
	if err := verifyBootstrapProofCurrentLink(document, state.Current, transition); err != nil {
		return BootstrapProofResult{}, err
	}
	executable, err := openVerifiedBootstrapProofExecutable(ctx, plan, state.Current, config)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	defer executable.Close() //nolint:errcheck

	parent, finalName, err := openBootstrapProofParent(document, config)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	defer unix.Close(parent) //nolint:errcheck

	final, err := observeBootstrapProofFile(parent, finalName, config.publisher.root, true)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	defer clearBootstrapProof(final.proof)

	temporaryName := bootstrapProofRotationTemporaryName(operationID)
	recoveryName := bootstrapProofRotationRecoveryName(operationID)
	recovery, err := observeBootstrapProofFile(parent, recoveryName, config.publisher.root, true)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if recovery.exists {
		defer clearBootstrapProof(recovery.proof)
		return resumeBootstrapProofRotationRecovery(ctx, document, executable, rotator, parent, temporaryName, recoveryName, finalName, final, recovery, config)
	}
	temporary, err := observeBootstrapProofFile(parent, temporaryName, config.publisher.root, false)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if temporary.exists {
		result, handled := resumeOrSupersedeBootstrapProofRotation(ctx, document, executable, rotator, parent, temporaryName, recoveryName, finalName, final, temporary, config)
		clearBootstrapProof(temporary.proof)
		if handled {
			return result.result, result.err
		}
	}

	sink, err := config.openSink(parent, temporaryName, config.publisher.root)
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			return BootstrapProofResult{}, ErrConflict
		}
		return BootstrapProofResult{}, ErrUnavailable
	}
	defer sink.Close() //nolint:errcheck
	if err := config.publisher.syncFile(int(sink.Fd())); err != nil || config.publisher.syncDirectory(parent) != nil {
		if removeErr := removeBootstrapProofTemporary(parent, temporaryName, config); removeErr != nil {
			return BootstrapProofResult{}, ErrUnavailable
		}
		return BootstrapProofResult{}, ErrUnavailable
	}

	issued, issueErr := rotator.RotateBootstrapProof(ctx, document, executable, sink)
	if issueErr != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	switch issued.Status {
	case BootstrapProofIssueStatusIssued:
		return publishRotatedBootstrapProof(ctx, document, executable, rotator, parent, temporaryName, recoveryName, finalName, final, sink, config)
	case BootstrapProofIssueStatusClosed:
		if err := removeEmptyBootstrapProofTemporary(parent, temporaryName, config); err != nil {
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
	case BootstrapProofIssueStatusPending:
		if err := removeEmptyBootstrapProofTemporary(parent, temporaryName, config); err != nil {
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	default:
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
}

type bootstrapProofRotationResume struct {
	result BootstrapProofResult
	err    error
}

func resumeOrSupersedeBootstrapProofRotation(
	ctx context.Context,
	document setup.InstallationDocument,
	executable *os.File,
	rotator BootstrapProofRotator,
	parent int,
	temporaryName, recoveryName, finalName string,
	final, temporary bootstrapProofFile,
	config bootstrapProofConfig,
) (bootstrapProofRotationResume, bool) {
	if validBootstrapProof(temporary.proof) {
		proof, _, err := openExactBootstrapProof(parent, temporaryName, config.publisher.root, temporary.proof)
		if err != nil {
			return bootstrapProofRotationResume{err: err}, true
		}
		verification, verifyErr := verifyOpenBootstrapProofArtifact(ctx, rotator, document, executable, proof)
		if verification == BootstrapProofVerificationStatusUsable && verifyErr == nil {
			if syncErr := config.publisher.syncFile(int(proof.Fd())); syncErr != nil {
				_ = proof.Close()
				return bootstrapProofRotationResume{result: BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, err: ErrBootstrapPending}, true
			}
			_ = proof.Close()
			if err := replaceBootstrapProofTemporary(parent, temporaryName, recoveryName, finalName, temporary.proof, final, config); err != nil {
				return bootstrapProofRotationResume{err: err}, true
			}
			return bootstrapProofRotationResume{result: BootstrapProofResult{Status: BootstrapProofStatusCreated}}, true
		}
		_ = proof.Close()
		if verifyErr != nil {
			return bootstrapProofRotationResume{result: BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, err: ErrBootstrapPending}, true
		}
		if verification == BootstrapProofVerificationStatusClosed {
			return bootstrapProofRotationResume{result: BootstrapProofResult{Status: BootstrapProofStatusClosed}}, true
		}
	}
	// This is an explicit destructive rotation. An exact root-owned, mode-0600
	// operation temporary that is incomplete or no longer usable may be removed
	// and superseded; the next database rotation invalidates every earlier proof.
	if err := removeObservedBootstrapProof(parent, temporaryName, temporary, config); err != nil {
		return bootstrapProofRotationResume{err: err}, true
	}
	return bootstrapProofRotationResume{}, false
}

func publishRotatedBootstrapProof(
	ctx context.Context,
	document setup.InstallationDocument,
	executable *os.File,
	rotator BootstrapProofRotator,
	parent int,
	temporaryName, recoveryName, finalName string,
	final bootstrapProofFile,
	sink *os.File,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	if ctx == nil || ctx.Err() != nil || sink == nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	proof, err := validateBootstrapProofSink(parent, temporaryName, sink, config.publisher.root)
	if err != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	defer clearBootstrapProof(proof)
	if err := config.publisher.syncFile(int(sink.Fd())); err != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	verification, verifyErr := verifyOpenBootstrapProofArtifact(ctx, rotator, document, executable, sink)
	if verifyErr != nil || verification == BootstrapProofVerificationStatusPending {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if verification == BootstrapProofVerificationStatusClosed {
		return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
	}
	if verification != BootstrapProofVerificationStatusUsable {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if err := replaceBootstrapProofTemporary(parent, temporaryName, recoveryName, finalName, proof, final, config); err != nil {
		return BootstrapProofResult{}, err
	}
	return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
}

func replaceBootstrapProofTemporary(parent int, temporaryName, recoveryName, finalName string, expectedProof []byte, previousFinal bootstrapProofFile, config bootstrapProofConfig) error {
	temporary, err := observeBootstrapProofFile(parent, temporaryName, config.publisher.root, true)
	if err != nil || !temporary.exists || !bytes.Equal(temporary.proof, expectedProof) {
		clearBootstrapProof(temporary.proof)
		return ErrConflict
	}
	clearBootstrapProof(temporary.proof)
	if err := ensureBootstrapProofRotationRecovery(parent, temporaryName, recoveryName, expectedProof, config); err != nil {
		return err
	}
	currentFinal, err := observeBootstrapProofFile(parent, finalName, config.publisher.root, true)
	if err != nil || currentFinal.exists != previousFinal.exists || (currentFinal.exists &&
		(!sameFileVersion(currentFinal.stat, previousFinal.stat) || !bytes.Equal(currentFinal.proof, previousFinal.proof))) {
		clearBootstrapProof(currentFinal.proof)
		return ErrConflict
	}
	clearBootstrapProof(currentFinal.proof)
	if err := config.publisher.renameReplace(parent, temporaryName, parent, finalName); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	if err := resyncBootstrapProofFile(parent, finalName, expectedProof, config); err != nil {
		return err
	}
	return removePublishedBootstrapProofTemporary(parent, recoveryName, expectedProof, config)
}

func resumeBootstrapProofRotationRecovery(
	ctx context.Context,
	document setup.InstallationDocument,
	executable *os.File,
	rotator BootstrapProofRotator,
	parent int,
	temporaryName, recoveryName, finalName string,
	final, recovery bootstrapProofFile,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	proof, _, err := openExactBootstrapProof(parent, recoveryName, config.publisher.root, recovery.proof)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	verification, verifyErr := verifyOpenBootstrapProofArtifact(ctx, rotator, document, executable, proof)
	if verifyErr != nil {
		_ = proof.Close()
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if verification == BootstrapProofVerificationStatusClosed {
		_ = proof.Close()
		return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
	}
	if verification != BootstrapProofVerificationStatusUsable {
		_ = proof.Close()
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if err := config.publisher.syncFile(int(proof.Fd())); err != nil {
		_ = proof.Close()
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	_ = proof.Close()

	if final.exists && sameBootstrapProofInode(final.stat, recovery.stat) && bytes.Equal(final.proof, recovery.proof) {
		if err := resyncBootstrapProofFile(parent, finalName, recovery.proof, config); err != nil {
			return BootstrapProofResult{}, err
		}
		if err := removePublishedBootstrapProofTemporary(parent, recoveryName, recovery.proof, config); err != nil {
			return BootstrapProofResult{}, err
		}
		return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
	}

	temporary, err := observeBootstrapProofFile(parent, temporaryName, config.publisher.root, false)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if temporary.exists {
		defer clearBootstrapProof(temporary.proof)
		if !sameBootstrapProofInode(temporary.stat, recovery.stat) || !bytes.Equal(temporary.proof, recovery.proof) {
			return BootstrapProofResult{}, ErrConflict
		}
	} else {
		if err := config.link(parent, recoveryName, parent, temporaryName); err != nil {
			return BootstrapProofResult{}, ErrUnavailable
		}
		if err := config.publisher.syncDirectory(parent); err != nil {
			return BootstrapProofResult{}, ErrUnavailable
		}
	}
	if err := replaceBootstrapProofTemporary(parent, temporaryName, recoveryName, finalName, recovery.proof, final, config); err != nil {
		return BootstrapProofResult{}, err
	}
	return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
}

func ensureBootstrapProofRotationRecovery(parent int, sourceName, recoveryName string, expectedProof []byte, config bootstrapProofConfig) error {
	source, err := observeBootstrapProofFile(parent, sourceName, config.publisher.root, true)
	if err != nil || !source.exists || !bytes.Equal(source.proof, expectedProof) {
		clearBootstrapProof(source.proof)
		return ErrConflict
	}
	defer clearBootstrapProof(source.proof)
	recovery, err := observeBootstrapProofFile(parent, recoveryName, config.publisher.root, true)
	if err != nil {
		return err
	}
	if recovery.exists {
		defer clearBootstrapProof(recovery.proof)
		if !sameBootstrapProofInode(source.stat, recovery.stat) || !bytes.Equal(source.proof, recovery.proof) {
			return ErrConflict
		}
		return nil
	}
	if err := config.link(parent, sourceName, parent, recoveryName); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	recovery, err = observeBootstrapProofFile(parent, recoveryName, config.publisher.root, true)
	if err != nil || !recovery.exists || !sameBootstrapProofInode(source.stat, recovery.stat) || !bytes.Equal(source.proof, recovery.proof) {
		clearBootstrapProof(recovery.proof)
		return ErrConflict
	}
	clearBootstrapProof(recovery.proof)
	return nil
}

func sameBootstrapProofInode(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev && first.Ino == second.Ino && first.Mode == second.Mode && first.Uid == second.Uid && first.Gid == second.Gid && first.Size == second.Size
}

func removeObservedBootstrapProof(parent int, name string, observed bootstrapProofFile, config bootstrapProofConfig) error {
	if !observed.exists {
		return nil
	}
	current, err := observeBootstrapProofFile(parent, name, config.publisher.root, false)
	if err != nil || !current.exists || !sameFileVersion(current.stat, observed.stat) || !bytes.Equal(current.proof, observed.proof) {
		clearBootstrapProof(current.proof)
		return ErrConflict
	}
	clearBootstrapProof(current.proof)
	if err := config.unlink(parent, name); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func bootstrapProofRotationTemporaryName(operationID string) string {
	sum := sha256.Sum256([]byte(bootstrapProofRotationDomain + operationID))
	return ".carlina-bootstrap-proof-rotate-" + hex.EncodeToString(sum[:])
}

func bootstrapProofRotationRecoveryName(operationID string) string {
	sum := sha256.Sum256([]byte(bootstrapProofRotationDomain + "recovery\x00" + operationID))
	return ".carlina-bootstrap-proof-rotate-recovery-" + hex.EncodeToString(sum[:])
}
