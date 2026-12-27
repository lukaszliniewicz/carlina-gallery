//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const releaseDatabaseGallerydPath = "galleryd"

type releaseDatabaseConfig struct {
	publisher           releasePublisherConfig
	beforeCandidateHash func()
	// Set only by the candidate-aware media-stack update while the protected
	// current release is the exact retained predecessor. Normal database
	// initialization keeps the ordinary current identity check.
	allowExactMediaStackPredecessor bool
}

func initializeSwitchedReleaseDatabase(ctx context.Context, plan InitialPlan, operationID string, initializer ReleaseDatabaseInitializer) (ReleaseDatabaseResult, error) {
	return initializeSwitchedReleaseDatabaseWithConfig(ctx, plan, operationID, initializer, productionReleaseDatabaseConfig())
}

func productionReleaseDatabaseConfig() releaseDatabaseConfig {
	return releaseDatabaseConfig{publisher: productionReleasePublisherConfig()}
}

func initializeSwitchedReleaseDatabaseWithConfig(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	initializer ReleaseDatabaseInitializer,
	config releaseDatabaseConfig,
) (ReleaseDatabaseResult, error) {
	if err := validateReleaseDatabaseInvocation(ctx, plan, operationID, initializer, config); err != nil {
		return ReleaseDatabaseResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseDatabaseResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return initializeSwitchedReleaseDatabaseLocked(ctx, plan, operationID, initializer, config)
}

// initializeSwitchedReleaseDatabaseLocked is the lock-held candidate database
// primitive used by activation composition. It intentionally leaves state and
// link mutation to its caller; the public wrapper retains standalone locking.
func initializeSwitchedReleaseDatabaseLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	initializer ReleaseDatabaseInitializer,
	config releaseDatabaseConfig,
) (ReleaseDatabaseResult, error) {
	document := plan.Authority.Installation
	if err := checkConvergeContext(ctx); err != nil {
		return ReleaseDatabaseResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return ReleaseDatabaseResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return ReleaseDatabaseResult{}, err
	}

	_, _, state, err := readPublishState(document.ReleaseStateFile, config.publisher)
	if err != nil {
		return ReleaseDatabaseResult{}, err
	}
	if state.Candidate == nil || state.Candidate.OperationID != operationID || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseForward && state.Candidate.Phase != setup.CandidatePhaseReady) {
		return ReleaseDatabaseResult{}, ErrConflict
	}
	transitionConfig := releaseTransitionConfig{publisher: config.publisher, allowExactMediaStackPredecessor: config.allowExactMediaStackPredecessor}
	if err := verifyTransitionStateTrees(ctx, plan, state, transitionConfig); err != nil {
		return ReleaseDatabaseResult{}, err
	}
	if err := verifyReleaseDatabaseCurrentLink(document, state.Candidate, transitionConfig); err != nil {
		return ReleaseDatabaseResult{}, err
	}
	policy, ok := releaseDatabaseSchemaPolicy(state)
	if !ok {
		return ReleaseDatabaseResult{}, ErrConflict
	}
	candidate, err := openVerifiedReleaseDatabaseExecutable(ctx, plan, state.Candidate, config)
	if err != nil {
		return ReleaseDatabaseResult{}, err
	}
	defer candidate.Close() //nolint:errcheck
	result, err := initializer.InitializeReleaseDatabase(ctx, document, candidate, policy)
	if err != nil {
		return ReleaseDatabaseResult{}, ErrUnavailable
	}
	if !policy.AcceptsCandidateTarget(int64(result.SchemaVersion)) {
		return ReleaseDatabaseResult{}, ErrConflict
	}
	return result, nil
}

func validateReleaseDatabaseInvocation(ctx context.Context, plan InitialPlan, operationID string, initializer ReleaseDatabaseInitializer, config releaseDatabaseConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || operationID == "" || initializer == nil || config.publisher.isRoot == nil || config.publisher.anchor == "" ||
		config.publisher.installation == "" || config.publisher.lockPath == "" || config.publisher.acquireLock == nil || config.publisher.verifyTree == nil {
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

func releaseDatabaseSchemaPolicy(state setup.ReleaseState) (ReleaseDatabaseSchemaPolicy, bool) {
	if state.Candidate == nil {
		return ReleaseDatabaseSchemaPolicy{}, false
	}
	policy := ReleaseDatabaseSchemaPolicy{CandidateMinimum: state.Candidate.SchemaMin, CandidateMaximum: state.Candidate.SchemaMax}
	if state.Current != nil {
		policy.HasAcceptedCurrent = true
		policy.CurrentMinimum = state.Current.SchemaMin
		policy.CurrentMaximum = state.Current.SchemaMax
		policy.ForwardAware = state.Candidate.Phase == setup.CandidatePhaseForward || state.Candidate.SchemaMax > state.Current.SchemaMax
	}
	return policy, policy.Valid()
}

func verifyReleaseDatabaseCurrentLink(document setup.InstallationDocument, candidate *setup.CandidateRelease, config releaseTransitionConfig) error {
	if candidate == nil {
		return ErrConflict
	}
	target, err := canonicalTransitionTarget(document, candidate.Revision)
	if err != nil {
		return ErrConflict
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, config.publisher.root)
	if err != nil || !link.exists || !transitionTargetMatches(link.target, "", "", target, transitionCandidateAbsoluteTarget(document, candidate)) {
		return ErrConflict
	}
	return nil
}

func openVerifiedReleaseDatabaseExecutable(ctx context.Context, plan InitialPlan, candidate *setup.CandidateRelease, config releaseDatabaseConfig) (*os.File, error) {
	if ctx == nil || ctx.Err() != nil || candidate == nil {
		return nil, ErrUnavailable
	}
	root := filepath.Join(plan.Authority.Installation.ReleaseRoot, candidate.Revision)
	source, err := openPublishSourceRoot(root)
	if err != nil {
		return nil, ErrConflict
	}
	defer unix.Close(source.fd) //nolint:errcheck
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) ||
		setup.VerifyReleaseManifest(manifest, signature, plan.Authority.Installation.ReleaseTrustKeyID, cloneReleaseTrust(config.publisher.trustKeys)) != nil ||
		ValidateReleaseRuntimePayloadManifest(plan, manifest) != nil ||
		validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		return nil, ErrConflict
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != candidate.Revision || digest != candidate.ManifestSHA256 ||
		manifest.SchemaMin != candidate.SchemaMin || manifest.SchemaMax != candidate.SchemaMax ||
		!config.publisher.verifyTree(ctx, root, manifestBytes, signature, manifest) {
		return nil, ErrConflict
	}
	entry, ok := releaseDatabaseGallerydEntry(manifest)
	if !ok {
		return nil, ErrConflict
	}
	fd, err := unix.Openat(source.fd, releaseDatabaseGallerydPath, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	if !validReleaseDatabaseExecutable(before, entry, config.publisher.root) {
		_ = unix.Close(fd)
		return nil, ErrConflict
	}
	if config.beforeCandidateHash != nil {
		config.beforeCandidateHash()
	}
	matched, hashErr := hashReleaseDatabaseExecutable(ctx, fd, entry)
	var after unix.Stat_t
	if hashErr != nil {
		_ = unix.Close(fd)
		return nil, hashErr
	}
	if unix.Fstat(fd, &after) != nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	if !sameFileVersion(before, after) || !matched {
		_ = unix.Close(fd)
		return nil, ErrConflict
	}
	file := os.NewFile(uintptr(fd), "carlina-release-galleryd")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	return file, nil
}

func releaseDatabaseGallerydEntry(manifest setup.ReleaseManifest) (setup.ReleaseFileEntry, bool) {
	for _, entry := range manifest.Files {
		if entry.Path == releaseDatabaseGallerydPath {
			return entry, entry.Mode == 0o755 && entry.Length > 0
		}
	}
	return setup.ReleaseFileEntry{}, false
}

func validReleaseDatabaseExecutable(stat unix.Stat_t, entry setup.ReleaseFileEntry, expected owner) bool {
	return nodeType(stat.Mode) == unix.S_IFREG && int(stat.Uid) == expected.uid && int(stat.Gid) == expected.gid &&
		uint32(stat.Mode&0o7777) == 0o755 && stat.Size == entry.Length && stat.Ino != 0
}

func hashReleaseDatabaseExecutable(ctx context.Context, fd int, entry setup.ReleaseFileEntry) (bool, error) {
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return false, ErrUnavailable
	}
	reader := os.NewFile(uintptr(duplicate), "carlina-release-galleryd-hash")
	if reader == nil {
		_ = unix.Close(duplicate)
		return false, ErrUnavailable
	}
	defer reader.Close() //nolint:errcheck
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	var copied int64
	for copied < entry.Length {
		if ctx.Err() != nil {
			return false, ErrUnavailable
		}
		limit := int64(len(buffer))
		if remaining := entry.Length - copied; remaining < limit {
			limit = remaining
		}
		read, readErr := reader.Read(buffer[:limit])
		if read > 0 {
			if _, writeErr := hash.Write(buffer[:read]); writeErr != nil {
				return false, ErrUnavailable
			}
			copied += int64(read)
		}
		if readErr != nil && !(readErr == io.EOF && copied == entry.Length) {
			if readErr == io.EOF {
				return false, ErrConflict
			}
			return false, ErrUnavailable
		}
		if read == 0 {
			return false, ErrConflict
		}
	}
	var extra [1]byte
	if count, readErr := reader.Read(extra[:]); count != 0 || readErr != io.EOF {
		if readErr != nil && readErr != io.EOF {
			return false, ErrUnavailable
		}
		return false, ErrConflict
	}
	return hex.EncodeToString(hash.Sum(nil)) == entry.SHA256, nil
}
