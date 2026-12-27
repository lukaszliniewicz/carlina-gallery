//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	bootstrapProofFilename     = "bootstrap-proof"
	bootstrapProofMode         = 0o600
	bootstrapProofLength       = 43
	maximumBootstrapProofBytes = 128
)

var bootstrapProofPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// bootstrapProofConfig is a private test seam around the existing publisher
// authority. It deliberately adds no operator-controlled path, executable, or
// database setting.
type bootstrapProofConfig struct {
	publisher releasePublisherConfig
	openSink  func(int, string, owner) (*os.File, error)
	link      func(int, string, int, string) error
	unlink    func(int, string) error
}

func productionBootstrapProofConfig() bootstrapProofConfig {
	return bootstrapProofConfig{
		publisher: productionReleasePublisherConfig(),
		openSink:  openBootstrapProofSink,
		link: func(oldParent int, oldName string, newParent int, newName string) error {
			return unix.Linkat(oldParent, oldName, newParent, newName, 0)
		},
		unlink: func(parent int, name string) error {
			return unix.Unlinkat(parent, name, 0)
		},
	}
}

func provisionBootstrapProof(ctx context.Context, plan InitialPlan, operationID string, issuer BootstrapProofIssuer) (BootstrapProofResult, error) {
	return provisionBootstrapProofWithConfig(ctx, plan, operationID, issuer, productionBootstrapProofConfig())
}

func provisionBootstrapProofWithConfig(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	issuer BootstrapProofIssuer,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	if err := validateBootstrapProofInvocation(ctx, plan, operationID, issuer, config); err != nil {
		return BootstrapProofResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return BootstrapProofResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return provisionBootstrapProofLocked(ctx, plan, operationID, issuer, config)
}

// provisionBootstrapProofLocked intentionally keeps the common setup lock
// through release re-observation, proof-sink creation, service issuance, and
// no-replace publication. A second bootstrap request cannot race this path.
func provisionBootstrapProofLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	issuer BootstrapProofIssuer,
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
	current, err := openVerifiedBootstrapProofExecutable(ctx, plan, state.Current, config)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	defer current.Close() //nolint:errcheck

	parent, finalName, err := openBootstrapProofParent(document, config)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	defer unix.Close(parent) //nolint:errcheck

	final, err := observeBootstrapProofFile(parent, finalName, config.publisher.root, true)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if final.exists {
		defer clearBootstrapProof(final.proof)
		verification, verifyErr := verifyBootstrapProofArtifact(ctx, issuer, document, current, parent, finalName, final.proof, config.publisher.root)
		if verifyErr != nil {
			if errors.Is(verifyErr, ErrConflict) {
				return BootstrapProofResult{}, ErrConflict
			}
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		if verification != BootstrapProofVerificationStatusUsable {
			if verification == BootstrapProofVerificationStatusClosed {
				return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
			}
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		if err := resyncBootstrapProofFile(parent, finalName, final.proof, config); err != nil {
			return BootstrapProofResult{}, err
		}
		return BootstrapProofResult{Status: BootstrapProofStatusUnchanged}, nil
	}

	temporary := bootstrapProofTemporaryName(operationID)
	temporaryFile, err := observeBootstrapProofFile(parent, temporary, config.publisher.root, false)
	if err != nil {
		return BootstrapProofResult{}, err
	}
	if temporaryFile.exists {
		return resumeBootstrapProofTemporary(ctx, document, current, issuer, parent, temporary, finalName, temporaryFile, config)
	}

	sink, err := config.openSink(parent, temporary, config.publisher.root)
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			// The shared lock fences cooperating setup callers; an external root
			// writer is treated as a conflict and is never adopted implicitly.
			return BootstrapProofResult{}, ErrConflict
		}
		return BootstrapProofResult{}, ErrUnavailable
	}
	defer sink.Close() //nolint:errcheck
	if err := config.publisher.syncFile(int(sink.Fd())); err != nil || config.publisher.syncDirectory(parent) != nil {
		// No issuer has been called; this is the one fresh known sink that may
		// be removed. If cleanup acknowledgement fails, report only unavailable
		// rather than leaving a success-like result behind.
		if removeErr := removeBootstrapProofTemporary(parent, temporary, config); removeErr != nil {
			return BootstrapProofResult{}, ErrUnavailable
		}
		return BootstrapProofResult{}, ErrUnavailable
	}

	issued, issueErr := issuer.IssueBootstrapProof(ctx, document, current, sink)
	if issueErr != nil {
		// IssueBootstrapProof has no commit-certainty channel. A child loss after
		// the database commit must never cause a second issue, even when the sink
		// is still empty. Preserve the exact operation-owned evidence for explicit
		// recovery/rotation instead of guessing from an error string.
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	switch issued.Status {
	case BootstrapProofIssueStatusIssued:
		return publishIssuedBootstrapProof(ctx, document, current, issuer, parent, temporary, finalName, sink, config)
	case BootstrapProofIssueStatusClosed:
		if err := removeEmptyBootstrapProofTemporary(parent, temporary, config); err != nil {
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
	case BootstrapProofIssueStatusPending:
		if err := removeEmptyBootstrapProofTemporary(parent, temporary, config); err != nil {
			return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	default:
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
}

func validateBootstrapProofInvocation(ctx context.Context, plan InitialPlan, operationID string, issuer BootstrapProofIssuer, config bootstrapProofConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || operationID == "" || issuer == nil || config.publisher.isRoot == nil || config.publisher.anchor == "" ||
		config.publisher.installation == "" || config.publisher.lockPath == "" || config.publisher.acquireLock == nil || config.publisher.syncFile == nil ||
		config.publisher.syncDirectory == nil || config.publisher.renameNoReplace == nil || config.publisher.verifyTree == nil || config.openSink == nil || config.link == nil || config.unlink == nil {
		return ErrUnavailable
	}
	if config.publisher.requireRoot && !config.publisher.isRoot() {
		return ErrUnavailable
	}
	document := plan.Authority.Installation
	if config.publisher.production && (config.publisher.anchor != "/" || config.publisher.root != (owner{}) || config.publisher.installation != installationAuthorityPath ||
		config.publisher.lockPath != setupLockPath || document.ReleaseRoot != initialReleaseRoot || document.ReleaseStateFile != initialReleaseStateFile ||
		document.CurrentReleaseLink != initialCurrentReleaseLink || document.RecoveryDirectory != initialRecoveryDirectory) {
		return ErrInvalidInput
	}
	return checkConvergeContext(ctx)
}

func verifyBootstrapProofCurrentLink(document setup.InstallationDocument, current *setup.ReleaseRecord, config releaseTransitionConfig) error {
	if current == nil {
		return ErrConflict
	}
	target, err := canonicalTransitionTarget(document, current.Revision)
	if err != nil {
		return ErrConflict
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, config.publisher.root)
	if err != nil || !link.exists || !transitionTargetMatches(link.target, "", "", target, transitionRecordAbsoluteTarget(document, current)) {
		return ErrConflict
	}
	return nil
}

func openVerifiedBootstrapProofExecutable(ctx context.Context, plan InitialPlan, current *setup.ReleaseRecord, config bootstrapProofConfig) (*os.File, error) {
	if current == nil {
		return nil, ErrConflict
	}
	// The existing verifier hashes the descriptor against the signed v3 current
	// manifest. Its candidate-shaped argument carries only the sealed current
	// binding fields and does not mutate or interpret candidate state.
	return openVerifiedReleaseDatabaseExecutable(ctx, plan, &setup.CandidateRelease{
		Revision: current.Revision, ManifestSHA256: current.ManifestSHA256, SchemaMin: current.SchemaMin, SchemaMax: current.SchemaMax,
	}, releaseDatabaseConfig{publisher: config.publisher})
}

func openBootstrapProofParent(document setup.InstallationDocument, config bootstrapProofConfig) (int, string, error) {
	path := filepath.Join(document.RecoveryDirectory, bootstrapProofFilename)
	parent, name, err := openParent(path, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return -1, "", normalizeError(err)
	}
	return parent, name, nil
}

func bootstrapProofTemporaryName(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return ".carlina-bootstrap-proof-" + hex.EncodeToString(sum[:])
}

func openBootstrapProofSink(parent int, name string, expected owner) (*os.File, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, bootstrapProofMode)
	if err != nil {
		return nil, err
	}
	created := true
	defer func() {
		if created {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(parent, name, 0)
		}
	}()
	if err := unix.Fchmod(fd, bootstrapProofMode); err != nil || unix.Fchown(fd, expected.uid, expected.gid) != nil {
		return nil, unix.EIO
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || !validBootstrapProofStat(stat, expected, 0) {
		return nil, unix.EIO
	}
	file := os.NewFile(uintptr(fd), "carlina-bootstrap-proof-sink")
	if file == nil {
		return nil, unix.EIO
	}
	created = false
	return file, nil
}

type bootstrapProofFile struct {
	exists bool
	proof  []byte
	stat   unix.Stat_t
}

func observeBootstrapProofFile(parent int, name string, expected owner, requireToken bool) (bootstrapProofFile, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return bootstrapProofFile{}, nil
	}
	if err != nil {
		return bootstrapProofFile{}, ErrConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validBootstrapProofStat(before, expected, -1) {
		return bootstrapProofFile{}, ErrConflict
	}
	if before.Size > maximumBootstrapProofBytes || (requireToken && before.Size != bootstrapProofLength) {
		return bootstrapProofFile{}, ErrConflict
	}
	proof, err := readBootstrapProofFD(fd)
	if err != nil || (requireToken && !validBootstrapProof(proof)) {
		clearBootstrapProof(proof)
		return bootstrapProofFile{}, ErrConflict
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) {
		clearBootstrapProof(proof)
		return bootstrapProofFile{}, ErrConflict
	}
	return bootstrapProofFile{exists: true, proof: proof, stat: before}, nil
}

func validBootstrapProofStat(stat unix.Stat_t, expected owner, size int64) bool {
	if nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid ||
		uint32(stat.Mode&0o7777) != bootstrapProofMode || stat.Ino == 0 || stat.Size < 0 || stat.Size > maximumBootstrapProofBytes {
		return false
	}
	return size < 0 || stat.Size == size
}

func readBootstrapProofFD(fd int) ([]byte, error) {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return nil, ErrUnavailable
	}
	reader := os.NewFile(uintptr(duplicate), "carlina-bootstrap-proof-read")
	if reader == nil {
		_ = unix.Close(duplicate)
		return nil, ErrUnavailable
	}
	defer reader.Close() //nolint:errcheck
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return nil, ErrUnavailable
	}
	proof, err := io.ReadAll(io.LimitReader(reader, maximumBootstrapProofBytes+1))
	if err != nil || len(proof) > maximumBootstrapProofBytes {
		clearBootstrapProof(proof)
		return nil, ErrUnavailable
	}
	return proof, nil
}

// openExactBootstrapProof opens a named artifact descriptor-relatively with
// no-follow semantics and proves that it still contains exactly expectedProof.
// The returned descriptor remains open for the protected service verifier; it
// is never reopened by a path after that verifier has started.
func openExactBootstrapProof(parent int, name string, expected owner, expectedProof []byte) (*os.File, unix.Stat_t, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, unix.Stat_t{}, ErrConflict
	}
	closeFD := true
	defer func() {
		if closeFD {
			_ = unix.Close(fd)
		}
	}()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validBootstrapProofStat(before, expected, bootstrapProofLength) {
		return nil, unix.Stat_t{}, ErrConflict
	}
	proof, err := readBootstrapProofFD(fd)
	if err != nil || !validBootstrapProof(proof) || !bytes.Equal(proof, expectedProof) {
		clearBootstrapProof(proof)
		return nil, unix.Stat_t{}, ErrConflict
	}
	clearBootstrapProof(proof)
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) {
		return nil, unix.Stat_t{}, ErrConflict
	}
	file := os.NewFile(uintptr(fd), "carlina-bootstrap-proof-verify")
	if file == nil {
		return nil, unix.Stat_t{}, ErrUnavailable
	}
	closeFD = false
	return file, before, nil
}

func verifyBootstrapProofArtifact(
	ctx context.Context,
	issuer bootstrapProofVerifier,
	document setup.InstallationDocument,
	executable *os.File,
	parent int,
	name string,
	proof []byte,
	expected owner,
) (BootstrapProofVerificationStatus, error) {
	file, _, err := openExactBootstrapProof(parent, name, expected, proof)
	if err != nil {
		return "", err
	}
	defer file.Close() //nolint:errcheck
	return verifyOpenBootstrapProofArtifact(ctx, issuer, document, executable, file)
}

func verifyOpenBootstrapProofArtifact(
	ctx context.Context,
	issuer bootstrapProofVerifier,
	document setup.InstallationDocument,
	executable *os.File,
	proof *os.File,
) (BootstrapProofVerificationStatus, error) {
	if ctx == nil || ctx.Err() != nil || issuer == nil || executable == nil || proof == nil {
		return "", ErrUnavailable
	}
	result, err := issuer.VerifyBootstrapProof(ctx, document, executable, proof)
	if err != nil {
		return "", ErrUnavailable
	}
	switch result.Status {
	case BootstrapProofVerificationStatusUsable, BootstrapProofVerificationStatusPending, BootstrapProofVerificationStatusClosed:
		return result.Status, nil
	default:
		return "", ErrUnavailable
	}
}

func validBootstrapProof(proof []byte) bool {
	return len(proof) == bootstrapProofLength && bootstrapProofPattern.Match(proof)
}

func clearBootstrapProof(proof []byte) {
	for index := range proof {
		proof[index] = 0
	}
}

func resumeBootstrapProofTemporary(
	ctx context.Context,
	document setup.InstallationDocument,
	executable *os.File,
	issuer BootstrapProofIssuer,
	parent int,
	temporary, finalName string,
	temporaryFile bootstrapProofFile,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	defer clearBootstrapProof(temporaryFile.proof)
	if ctx == nil || ctx.Err() != nil {
		return BootstrapProofResult{}, ErrUnavailable
	}
	// A valid deterministic temp is the only evidence that can safely be
	// published after a root crash between child success and rename. Anything
	// else may follow a database commit with an incomplete sink and remains an
	// explicit pending-recovery condition.
	if !temporaryFile.exists || !validBootstrapProof(temporaryFile.proof) {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	sink, before, err := openExactBootstrapProof(parent, temporary, config.publisher.root, temporaryFile.proof)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return BootstrapProofResult{}, ErrConflict
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	defer sink.Close() //nolint:errcheck
	verification, verifyErr := verifyOpenBootstrapProofArtifact(ctx, issuer, document, executable, sink)
	if verifyErr != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if verification != BootstrapProofVerificationStatusUsable {
		if verification == BootstrapProofVerificationStatusClosed {
			return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	// A child can die after writing all 43 bytes but before its fd5 fsync. Never
	// publish that superficially complete evidence until root has durably synced
	// this exact descriptor and then re-observed its named inode and bytes.
	if err := config.publisher.syncFile(int(sink.Fd())); err != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	reobserved, err := observeBootstrapProofFile(parent, temporary, config.publisher.root, true)
	if err != nil || !reobserved.exists || !sameFileVersion(before, reobserved.stat) || !bytes.Equal(reobserved.proof, temporaryFile.proof) {
		clearBootstrapProof(reobserved.proof)
		return BootstrapProofResult{}, ErrConflict
	}
	clearBootstrapProof(reobserved.proof)
	// Re-check after the durability boundary. The database authority is separate
	// from the filesystem, so this closes the practical rotation/claim race
	// without ever interpreting a non-usable result as permission to reissue.
	verification, verifyErr = verifyOpenBootstrapProofArtifact(ctx, issuer, document, executable, sink)
	if verifyErr != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if verification != BootstrapProofVerificationStatusUsable {
		if verification == BootstrapProofVerificationStatusClosed {
			return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if err := renameBootstrapProofTemporary(parent, temporary, finalName, temporaryFile.proof, config); err != nil {
		return BootstrapProofResult{}, err
	}
	return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
}

func publishIssuedBootstrapProof(
	ctx context.Context,
	document setup.InstallationDocument,
	executable *os.File,
	issuer BootstrapProofIssuer,
	parent int,
	temporary, finalName string,
	sink *os.File,
	config bootstrapProofConfig,
) (BootstrapProofResult, error) {
	if ctx == nil || ctx.Err() != nil || sink == nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	proof, err := validateBootstrapProofSink(parent, temporary, sink, config.publisher.root)
	if err != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	defer clearBootstrapProof(proof)
	if err := config.publisher.syncFile(int(sink.Fd())); err != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	verification, verifyErr := verifyOpenBootstrapProofArtifact(ctx, issuer, document, executable, sink)
	if verifyErr != nil {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if verification != BootstrapProofVerificationStatusUsable {
		if verification == BootstrapProofVerificationStatusClosed {
			return BootstrapProofResult{Status: BootstrapProofStatusClosed}, nil
		}
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	if err := renameBootstrapProofTemporary(parent, temporary, finalName, proof, config); err != nil {
		return BootstrapProofResult{}, err
	}
	return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
}

func validateBootstrapProofSink(parent int, name string, sink *os.File, expected owner) ([]byte, error) {
	if sink == nil {
		return nil, ErrConflict
	}
	fd := int(sink.Fd())
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validBootstrapProofStat(before, expected, bootstrapProofLength) {
		return nil, ErrConflict
	}
	named, err := observeBootstrapProofFile(parent, name, expected, true)
	if err != nil || !named.exists || !sameFileVersion(before, named.stat) {
		clearBootstrapProof(named.proof)
		return nil, ErrConflict
	}
	proof, err := readBootstrapProofFD(fd)
	if err != nil || !validBootstrapProof(proof) || !bytes.Equal(proof, named.proof) {
		clearBootstrapProof(proof)
		clearBootstrapProof(named.proof)
		return nil, ErrConflict
	}
	clearBootstrapProof(named.proof)
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) {
		clearBootstrapProof(proof)
		return nil, ErrConflict
	}
	return proof, nil
}

func renameBootstrapProofTemporary(parent int, temporary, finalName string, expectedProof []byte, config bootstrapProofConfig) error {
	current, err := observeBootstrapProofFile(parent, temporary, config.publisher.root, true)
	if err != nil || !current.exists || !bytes.Equal(current.proof, expectedProof) {
		clearBootstrapProof(current.proof)
		return ErrConflict
	}
	clearBootstrapProof(current.proof)
	if err := config.publisher.renameNoReplace(parent, temporary, parent, finalName); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			// A non-cooperating root writer may have won the final-name race. It
			// is safe to recognize only an already exact publication of this same
			// sink; anything else remains a no-overwrite conflict.
			final, finalErr := observeBootstrapProofFile(parent, finalName, config.publisher.root, true)
			if finalErr != nil || !final.exists || !bytes.Equal(final.proof, expectedProof) {
				clearBootstrapProof(final.proof)
				return ErrConflict
			}
			clearBootstrapProof(final.proof)
			if err := resyncBootstrapProofFile(parent, finalName, expectedProof, config); err != nil {
				return err
			}
			if err := removePublishedBootstrapProofTemporary(parent, temporary, expectedProof, config); err != nil {
				return err
			}
			return nil
		}
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return resyncBootstrapProofFile(parent, finalName, expectedProof, config)
}

func resyncBootstrapProofFile(parent int, name string, expectedProof []byte, config bootstrapProofConfig) error {
	observed, err := observeBootstrapProofFile(parent, name, config.publisher.root, true)
	if err != nil || !observed.exists || !bytes.Equal(observed.proof, expectedProof) {
		clearBootstrapProof(observed.proof)
		return ErrConflict
	}
	clearBootstrapProof(observed.proof)
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func removeEmptyBootstrapProofTemporary(parent int, name string, config bootstrapProofConfig) error {
	return removeBootstrapProofTemporary(parent, name, config)
}

func removePublishedBootstrapProofTemporary(parent int, name string, expectedProof []byte, config bootstrapProofConfig) error {
	observed, err := observeBootstrapProofFile(parent, name, config.publisher.root, true)
	if err != nil || !observed.exists || !bytes.Equal(observed.proof, expectedProof) {
		clearBootstrapProof(observed.proof)
		return ErrConflict
	}
	clearBootstrapProof(observed.proof)
	if err := config.unlink(parent, name); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

// removeBootstrapProofTemporary removes only the fresh, exact empty sink that
// this operation created before the issuer could run. It deliberately refuses
// a partial, written, replaced, symlinked, special, wrong-owner, or wrong-mode
// name so ambiguity can never turn cleanup into deletion of operator evidence.
func removeBootstrapProofTemporary(parent int, name string, config bootstrapProofConfig) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || !validBootstrapProofStat(stat, config.publisher.root, 0) {
		return ErrConflict
	}
	if err := config.unlink(parent, name); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}
