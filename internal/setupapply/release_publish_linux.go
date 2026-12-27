//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
	"golang.org/x/sys/unix"
)

const (
	maximumPublishManifestBytes int64 = 1 << 20
	maximumPublishStateBytes    int64 = 1 << 20
	publishDirectoryMode              = 0o755
	publishStateMode                  = 0o600
	// Keep descriptor enumeration bounded. The total inventory budget is
	// derived from the signed manifest's payload files, their expected parent
	// directories, and the two root sidecars; each ReadDir call is also kept
	// small so an untrusted directory cannot force one unbounded allocation.
	publishSourceDirectoryReadBatch = 128
)

type releasePublisherConfig struct {
	requireRoot     bool
	isRoot          func() bool
	production      bool
	anchor          string
	root            owner
	installation    string
	lockPath        string
	trustKeys       map[string]ed25519.PublicKey
	now             func() time.Time
	acquireLock     func(context.Context) (*os.File, error)
	syncFile        func(int) error
	syncDirectory   func(int) error
	mkdirDirectory  func(int, string, uint32) error
	renameNoReplace func(int, string, int, string) error
	renameReplace   func(int, string, int, string) error
	stagingName     func(string) (string, error)
	verifyTree      func(context.Context, string, []byte, []byte, setup.ReleaseManifest) bool
}

// preparedPublishBundle pins the source descriptor and its complete verified
// release identity from the read-only pre-lock phase. It is package-private so
// no caller can inject a manifest, trust selection, or source descriptor.
type preparedPublishBundle struct {
	source        publishSourceRoot
	manifestBytes []byte
	signature     []byte
	manifest      setup.ReleaseManifest
	digest        string
}

func (bundle preparedPublishBundle) close() {
	_ = unix.Close(bundle.source.fd)
}

// publishSignedRelease is intentionally root-only in production. Its private
// configuration supports unprivileged descriptor tests without creating a
// second public authority or trust-key input surface.
func publishSignedRelease(ctx context.Context, plan InitialPlan, bundleRoot, operationID string) (ReleasePublishResult, error) {
	return publishSignedReleaseWithConfig(ctx, plan, bundleRoot, operationID, productionReleasePublisherConfig())
}

func productionReleasePublisherConfig() releasePublisherConfig {
	return releasePublisherConfig{
		requireRoot:  true,
		isRoot:       func() bool { return os.Geteuid() == 0 },
		production:   true,
		anchor:       "/",
		root:         owner{},
		installation: installationAuthorityPath,
		lockPath:     setupLockPath,
		trustKeys:    releasetrust.OfficialPublicKeys(),
		now:          time.Now,
		acquireLock: func(ctx context.Context) (*os.File, error) {
			return acquireLock(ctx, applyConfig{lockPath: setupLockPath, anchor: "/", owner: owner{}, syncDirectory: unix.Fsync})
		},
		syncFile:        unix.Fsync,
		syncDirectory:   unix.Fsync,
		mkdirDirectory:  unix.Mkdirat,
		renameNoReplace: renameNoReplace,
		renameReplace:   unix.Renameat,
		stagingName:     publishStagingName,
		verifyTree: func(ctx context.Context, root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) bool {
			observation, err := setupcheck.NewLinuxProbe().ReleaseTree(ctx, root, manifestBytes, signature, manifest)
			return err == nil && observation.Valid
		},
	}
}

func publishSignedReleaseWithConfig(ctx context.Context, plan InitialPlan, bundleRoot, operationID string, config releasePublisherConfig) (ReleasePublishResult, error) {
	bundle, err := preparePublishSignedRelease(ctx, plan, bundleRoot, config)
	if err != nil {
		return ReleasePublishResult{}, err
	}
	defer bundle.close()
	if !validPublishOperation(bundle.manifest, bundle.digest, operationID, config.now) {
		return ReleasePublishResult{}, ErrInvalidInput
	}
	lock, err := config.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleasePublishResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	// The update coordinator calls the lock-held primitive directly after it
	// has matched the exact migration marker.  The standalone publisher has no
	// such recovery authority and must not reserve a different candidate while
	// the predecessor/new-root topology is incomplete.
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, config); err != nil {
		return ReleasePublishResult{}, err
	}
	return publishSignedReleaseLocked(ctx, plan, operationID, config, bundle)
}

func validatePublishInvocation(ctx context.Context, plan InitialPlan, config releasePublisherConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.anchor == "" || config.installation == "" || config.lockPath == "" ||
		config.now == nil || config.acquireLock == nil || config.syncFile == nil || config.syncDirectory == nil || config.renameNoReplace == nil ||
		config.renameReplace == nil || config.mkdirDirectory == nil || config.stagingName == nil || config.verifyTree == nil {
		return ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return ErrUnavailable
	}
	document := plan.Authority.Installation
	if config.production && (config.anchor != "/" || config.root != (owner{}) || config.installation != installationAuthorityPath || config.lockPath != setupLockPath ||
		document.ReleaseRoot != initialReleaseRoot || document.ReleaseStateFile != initialReleaseStateFile || document.CurrentReleaseLink != initialCurrentReleaseLink ||
		document.RecoveryDirectory != initialRecoveryDirectory) {
		return ErrInvalidInput
	}
	if err := checkConvergeContext(ctx); err != nil {
		return err
	}
	return nil
}

// preparePublishSignedRelease performs all source/trust/runtime/tree checks
// before the setup lock is acquired. It intentionally leaves operation-ID
// selection for the locked coordinator, which may resume a recorded candidate.
func preparePublishSignedRelease(ctx context.Context, plan InitialPlan, bundleRoot string, config releasePublisherConfig) (preparedPublishBundle, error) {
	if err := validatePublishInvocation(ctx, plan, config); err != nil {
		return preparedPublishBundle{}, err
	}
	document := plan.Authority.Installation
	if !validPublishBundleRoot(bundleRoot, document) {
		return preparedPublishBundle{}, ErrInvalidInput
	}
	source, err := openPublishSourceRoot(bundleRoot)
	if err != nil {
		return preparedPublishBundle{}, normalizeError(err)
	}
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	payloadErr := ValidateReleaseRuntimePayloadManifest(plan, manifest)
	if err != nil || len(signature) != ed25519.SignatureSize ||
		setup.VerifyReleaseManifest(manifest, signature, document.ReleaseTrustKeyID, cloneReleaseTrust(config.trustKeys)) != nil ||
		payloadErr != nil ||
		validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		_ = unix.Close(source.fd)
		return preparedPublishBundle{}, ErrConflict
	}
	manifestDigest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		_ = unix.Close(source.fd)
		return preparedPublishBundle{}, ErrConflict
	}
	if !validPublishManifestBounds(manifest) {
		_ = unix.Close(source.fd)
		return preparedPublishBundle{}, ErrInvalidInput
	}
	return preparedPublishBundle{source: source, manifestBytes: manifestBytes, signature: signature, manifest: manifest, digest: manifestDigest}, nil
}

// publishSignedReleaseLocked reserves and copies a previously verified source
// while the common setup lock is already held. It never reacquires that lock.
func publishSignedReleaseLocked(ctx context.Context, plan InitialPlan, operationID string, config releasePublisherConfig, bundle preparedPublishBundle) (ReleasePublishResult, error) {
	if err := validatePublishInvocation(ctx, plan, config); err != nil {
		return ReleasePublishResult{}, err
	}
	if bundle.source.fd < 0 || !validPublishManifestBounds(bundle.manifest) || !validPublishOperation(bundle.manifest, bundle.digest, operationID, config.now) {
		return ReleasePublishResult{}, ErrInvalidInput
	}
	document := plan.Authority.Installation
	manifest, manifestBytes, signature, manifestDigest, source := bundle.manifest, bundle.manifestBytes, bundle.signature, bundle.digest, bundle.source
	if err := checkConvergeContext(ctx); err != nil {
		return ReleasePublishResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config); err != nil {
		return ReleasePublishResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config); err != nil {
		return ReleasePublishResult{}, err
	}
	if err := convergePublishReleaseLayout(ctx, document.ReleaseRoot, config); err != nil {
		return ReleasePublishResult{}, err
	}

	stateBytes, stateVersion, state, err := readPublishState(document.ReleaseStateFile, config)
	if err != nil {
		return ReleasePublishResult{}, err
	}
	if _, err := preflightPublishTarget(ctx, document.ReleaseRoot, manifest, manifestBytes, signature, config); err != nil {
		return ReleasePublishResult{}, err
	}
	stateStatus, state, err := reservePublishCandidate(ctx, stateBytes, stateVersion, state, manifest, manifestDigest, operationID, "", document.ReleaseStateFile, config)
	if err != nil {
		return ReleasePublishResult{}, err
	}

	// A current record can be reused only for the exact immutable artifact. It
	// still receives the same tree verification as a newly published release.
	if state.Current != nil && publishRecordMatches(state.Current, manifest, manifestDigest) && state.Candidate == nil {
		if err := resyncExactPublishTarget(ctx, document.ReleaseRoot, manifest, manifestBytes, signature, config); err != nil {
			return ReleasePublishResult{}, err
		}
		return ReleasePublishResult{State: stateStatus, Tree: ReleasePublishStatusUnchanged}, nil
	}

	treeStatus, err := publishImmutableTree(ctx, source, document.ReleaseRoot, manifest, manifestBytes, signature, operationID, config)
	if err != nil {
		return ReleasePublishResult{}, err
	}
	return ReleasePublishResult{State: stateStatus, Tree: treeStatus}, nil
}

// convergePublishReleaseLayout owns exactly the supported release container
// and its releases child. It does not invent arbitrary ancestors: the parent
// of the container must already be a protected root-owned directory.
func convergePublishReleaseLayout(ctx context.Context, releaseRoot string, config releasePublisherConfig) error {
	if ctx == nil || ctx.Err() != nil || releaseRoot == "" || filepath.Clean(releaseRoot) != releaseRoot {
		return ErrUnavailable
	}
	container := filepath.Dir(releaseRoot)
	if container == releaseRoot || !validPathWithinAnchor(container, config.anchor) || !validPathWithinAnchor(releaseRoot, config.anchor) {
		return ErrInvalidInput
	}
	for _, directory := range []string{container, releaseRoot} {
		if err := convergePublishDirectory(directory, config); err != nil {
			return err
		}
	}
	return nil
}

func convergePublishDirectory(directory string, config releasePublisherConfig) error {
	parent, name, err := openParent(directory, applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: publishDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	created := false
	if err != nil && errors.Is(err, unix.ENOENT) {
		mkdirErr := config.mkdirDirectory(parent, name, publishDirectoryMode)
		if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
			return ErrUnavailable
		}
		fd, err = unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		created = mkdirErr == nil
	}
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR {
		return ErrUnsafe
	}
	if created {
		if err := unix.Fchown(fd, config.root.uid, config.root.gid); err != nil || unix.Fchmod(fd, publishDirectoryMode) != nil ||
			config.syncDirectory(fd) != nil || config.syncDirectory(parent) != nil {
			return ErrUnavailable
		}
		return nil
	}
	if int(stat.Uid) != config.root.uid || int(stat.Gid) != config.root.gid || uint32(stat.Mode&0o7777) != publishDirectoryMode {
		return ErrConflict
	}
	// A previous mkdir may have become visible before its parent directory fsync
	// reported failure. An exact rerun repairs that ambiguity instead of treating
	// mere visibility as durable success.
	if config.syncDirectory(fd) != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func validPublishManifestBounds(manifest setup.ReleaseManifest) bool {
	if len(manifest.Files) == 0 || len(manifest.Files) > 100000 {
		return false
	}
	var total int64
	for _, entry := range manifest.Files {
		if entry.Length < 0 || entry.Length > maxPublishPayloadBytes() || total > maxPublishPayloadBytes()-entry.Length {
			return false
		}
		total += entry.Length
	}
	return true
}

func validPublishOperation(manifest setup.ReleaseManifest, digest, operationID string, now func() time.Time) bool {
	state, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Candidate: &setup.CandidateRelease{
		Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
		PreparedAt: now().UTC(), OperationID: operationID, Phase: setup.CandidatePhasePrepared,
	}})
	return err == nil && state.Candidate != nil
}

func validPublishBundleRoot(bundleRoot string, document setup.InstallationDocument) bool {
	if !filepath.IsAbs(bundleRoot) || filepath.Clean(bundleRoot) != bundleRoot || bundleRoot == "/" {
		return false
	}
	for _, protected := range []string{document.ReleaseRoot, document.CurrentReleaseLink, document.DataRoot, document.ManagedOriginalsRoot} {
		if lexicalPublishOverlap(bundleRoot, protected) {
			return false
		}
	}
	return true
}

func validateInstalledPublishAuthority(plan InitialPlan, config releasePublisherConfig) error {
	expected, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil {
		return ErrInvalidInput
	}
	actual, _, err := readPublishProtectedFile(config.installation, configurationDirectoryMode, config)
	if err != nil || !bytes.Equal(actual, expected) {
		return ErrConflict
	}
	return nil
}

func readPublishState(statePath string, config releasePublisherConfig) ([]byte, unix.Stat_t, setup.ReleaseState, error) {
	contents, version, err := readPublishProtectedFile(statePath, privateDirectoryMode, config)
	if err != nil {
		return nil, unix.Stat_t{}, setup.ReleaseState{}, err
	}
	if int64(len(contents)) > maximumPublishStateBytes {
		return nil, unix.Stat_t{}, setup.ReleaseState{}, ErrConflict
	}
	state, err := setup.ParseReleaseState(contents)
	if err != nil {
		return nil, unix.Stat_t{}, setup.ReleaseState{}, ErrConflict
	}
	return contents, version, state, nil
}

func readPublishProtectedFile(target string, parentMode uint32, config releasePublisherConfig) ([]byte, unix.Stat_t, error) {
	parent, name, err := openParent(target, applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: parentMode})
	if err != nil {
		return nil, unix.Stat_t{}, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	metaFD, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, unix.Stat_t{}, ErrUnsafe
	}
	var before unix.Stat_t
	if err := unix.Fstat(metaFD, &before); err != nil {
		_ = unix.Close(metaFD)
		return nil, unix.Stat_t{}, ErrUnavailable
	}
	if err := unix.Close(metaFD); err != nil {
		return nil, unix.Stat_t{}, ErrUnavailable
	}
	if nodeType(before.Mode) != unix.S_IFREG || int(before.Uid) != config.root.uid || int(before.Gid) != config.root.gid ||
		uint32(before.Mode&0o7777) != publishStateMode || before.Size < 0 || before.Size > maximumPublishStateBytes {
		return nil, unix.Stat_t{}, ErrConflict
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, unix.Stat_t{}, ErrConflict
	}
	defer unix.Close(fd) //nolint:errcheck
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil || !sameFileVersion(before, opened) {
		return nil, unix.Stat_t{}, ErrConflict
	}
	contents, err := readExactFD(fd, int(before.Size))
	if err != nil {
		return nil, unix.Stat_t{}, ErrConflict
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) || !sameFileVersion(opened, after) {
		return nil, unix.Stat_t{}, ErrConflict
	}
	return contents, before, nil
}

func reservePublishCandidate(ctx context.Context, stateBytes []byte, stateVersion unix.Stat_t, state setup.ReleaseState, manifest setup.ReleaseManifest, digest, operationID string, purpose setup.CandidatePurpose, statePath string, config releasePublisherConfig) (ReleasePublishStatus, setup.ReleaseState, error) {
	if state.Candidate != nil {
		if publishCandidateMatches(state.Candidate, manifest, digest, operationID, purpose) {
			if err := resyncPublishState(ctx, statePath, stateBytes, config); err != nil {
				return "", setup.ReleaseState{}, err
			}
			return ReleasePublishStatusUnchanged, state, nil
		}
		return "", setup.ReleaseState{}, ErrConflict
	}
	if state.Current != nil && publishRecordMatches(state.Current, manifest, digest) {
		return ReleasePublishStatusUnchanged, state, nil
	}
	next := setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 1,
		Current: copyPublishRecord(state.Current), Previous: copyPublishRecord(state.Previous),
		Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: config.now().UTC(), OperationID: operationID, Purpose: purpose, Phase: setup.CandidatePhasePrepared}}
	sealed, err := setup.SealReleaseState(next)
	if err != nil || setup.ValidateReleaseStateSuccessor(state, sealed) != nil {
		return "", setup.ReleaseState{}, ErrInvalidInput
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		return "", setup.ReleaseState{}, ErrInvalidInput
	}
	if err := persistPublishStateCAS(ctx, statePath, stateBytes, stateVersion, encoded, config); err != nil {
		return "", setup.ReleaseState{}, err
	}
	return ReleasePublishStatusCreated, sealed, nil
}

func copyPublishRecord(record *setup.ReleaseRecord) *setup.ReleaseRecord {
	if record == nil {
		return nil
	}
	copy := *record
	return &copy
}

func publishCandidateMatches(candidate *setup.CandidateRelease, manifest setup.ReleaseManifest, digest, operationID string, purpose setup.CandidatePurpose) bool {
	return candidate != nil && candidate.Revision == manifest.Revision && candidate.ManifestSHA256 == digest &&
		candidate.SchemaMin == manifest.SchemaMin && candidate.SchemaMax == manifest.SchemaMax && candidate.OperationID == operationID && candidate.Purpose == purpose
}

func publishRecordMatches(record *setup.ReleaseRecord, manifest setup.ReleaseManifest, digest string) bool {
	return record != nil && record.Revision == manifest.Revision && record.ManifestSHA256 == digest && record.SchemaMin == manifest.SchemaMin && record.SchemaMax == manifest.SchemaMax
}

func persistPublishStateCAS(ctx context.Context, statePath string, expected []byte, version unix.Stat_t, next []byte, config releasePublisherConfig) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	parent, name, err := openParent(statePath, applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: privateDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	temporary, err := config.stagingName("state")
	if err != nil || filepath.Base(temporary) != temporary || !strings.HasPrefix(temporary, ".") {
		return ErrUnavailable
	}
	fd, err := unix.Openat(parent, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, publishStateMode)
	if err != nil {
		return ErrUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			_ = unix.Unlinkat(parent, temporary, 0)
		}
	}()
	if err := unix.Fchown(fd, config.root.uid, config.root.gid); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := unix.Fchmod(fd, publishStateMode); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-release-state")
	if file == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := writeAll(file, next); err != nil || config.syncFile(fd) != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := checkAuthorityFile(fd, int64(len(next)), config.root); err != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := file.Close(); err != nil {
		return ErrUnavailable
	}
	actual, actualVersion, err := readPublishProtectedFile(statePath, privateDirectoryMode, config)
	if err != nil || !bytes.Equal(actual, expected) || !sameFileVersion(actualVersion, version) {
		return ErrConflict
	}
	if err := config.renameReplace(parent, temporary, parent, name); err != nil {
		return ErrUnavailable
	}
	committed = true
	if err := config.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func resyncPublishState(ctx context.Context, statePath string, expected []byte, config releasePublisherConfig) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	actual, _, err := readPublishProtectedFile(statePath, privateDirectoryMode, config)
	if err != nil || !bytes.Equal(actual, expected) {
		return ErrConflict
	}
	parent, name, err := openParent(statePath, applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: privateDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnsafe
	}
	if err := config.syncFile(fd); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := unix.Close(fd); err != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func publishImmutableTree(ctx context.Context, source publishSourceRoot, releaseRoot string, manifest setup.ReleaseManifest, manifestBytes, signature []byte, operationID string, config releasePublisherConfig) (status ReleasePublishStatus, resultErr error) {
	parent, name, err := openParent(filepath.Join(releaseRoot, manifest.Revision), applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: publishDirectoryMode})
	if err != nil {
		return "", normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	// A SIGKILL or power loss cannot run the ordinary deferred cleanup below.
	// Under the shared setup lock, recover only our operation's hidden stages
	// through the same closed manifest inventory before allocating another one.
	if err := cleanupInterruptedPublishStages(ctx, parent, operationID, manifest, config); err != nil {
		return "", err
	}
	if exists, exact, err := publishTargetExists(ctx, parent, name, releaseRoot, manifest, manifestBytes, signature, config); err != nil {
		return "", err
	} else if exists {
		if !exact {
			return "", ErrConflict
		}
		if err := config.syncDirectory(parent); err != nil {
			return "", ErrUnavailable
		}
		return ReleasePublishStatusUnchanged, nil
	}
	stageName, err := config.stagingName(operationID)
	if err != nil || filepath.Base(stageName) != stageName || !strings.HasPrefix(stageName, publishStagingPrefix(operationID)) || stageName == publishStagingPrefix(operationID) {
		return "", ErrUnavailable
	}
	if err := unix.Mkdirat(parent, stageName, publishDirectoryMode); err != nil {
		return "", ErrUnavailable
	}
	stageOwned := true
	winner := false
	defer func() {
		if !stageOwned {
			return
		}
		if err := cleanupPublishStage(parent, stageName, manifest, config); err != nil {
			status, resultErr = "", ErrUnavailable
			return
		}
		if winner && config.syncDirectory(parent) != nil {
			status, resultErr = "", ErrUnavailable
		}
	}()
	stageFD, err := unix.Openat(parent, stageName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", ErrUnavailable
	}
	defer unix.Close(stageFD) //nolint:errcheck
	if err := unix.Fchown(stageFD, config.root.uid, config.root.gid); err != nil || unix.Fchmod(stageFD, publishDirectoryMode) != nil || config.syncDirectory(stageFD) != nil || config.syncDirectory(parent) != nil {
		return "", ErrUnavailable
	}
	if err := populatePublishStage(ctx, source, stageFD, manifest, manifestBytes, signature, config); err != nil {
		return "", err
	}
	if err := validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature); err != nil {
		return "", ErrConflict
	}
	stagePath := filepath.Join(releaseRoot, stageName)
	if !config.verifyTree(ctx, stagePath, manifestBytes, signature, manifest) {
		return "", ErrConflict
	}
	if err := config.renameNoReplace(parent, stageName, parent, name); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			if verifyPublishTarget(ctx, releaseRoot, manifest.Revision, manifestBytes, signature, manifest, config) {
				winner = true
				return ReleasePublishStatusUnchanged, nil
			}
			return "", ErrConflict
		}
		return "", ErrUnavailable
	}
	stageOwned = false
	if err := config.syncDirectory(parent); err != nil {
		return "", ErrUnavailable
	}
	if !verifyPublishTarget(ctx, releaseRoot, manifest.Revision, manifestBytes, signature, manifest, config) {
		return "", ErrConflict
	}
	return ReleasePublishStatusCreated, nil
}

// cleanupInterruptedPublishStages recovers only hidden stages named by this
// operation's fixed hash prefix. It deliberately ignores other operations and
// accepted revision trees. cleanupPublishStage verifies and removes only the
// known signed-manifest inventory, so an unsafe or unrecognized entry fails
// closed rather than becoming a directory-cleaning capability.
func cleanupInterruptedPublishStages(ctx context.Context, releaseParent int, operationID string, manifest setup.ReleaseManifest, config releasePublisherConfig) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	directoryFD, err := unix.Openat(releaseParent, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(directoryFD), "carlina-release-stage-recovery")
	if directory == nil {
		_ = unix.Close(directoryFD)
		return ErrUnavailable
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return ErrUnavailable
	}
	prefix := publishStagingPrefix(operationID)
	names := make([]string, 0)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		if err := cleanupPublishStage(releaseParent, name, manifest, config); err != nil {
			return ErrUnavailable
		}
	}
	if len(names) > 0 && config.syncDirectory(releaseParent) != nil {
		return ErrUnavailable
	}
	return nil
}

// cleanupPublishStage removes only the known contents of the stage this call
// created. Missing known files are acceptable after a partial write; a link,
// special node, owner/mode mismatch, or any unknown leftover fails closed.
func cleanupPublishStage(releaseParent int, stageName string, manifest setup.ReleaseManifest, config releasePublisherConfig) error {
	stageFD, err := unix.Openat(releaseParent, stageName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(stageFD) //nolint:errcheck
	var stageStat unix.Stat_t
	if err := unix.Fstat(stageFD, &stageStat); err != nil || nodeType(stageStat.Mode) != unix.S_IFDIR || int(stageStat.Uid) != config.root.uid || int(stageStat.Gid) != config.root.gid || uint32(stageStat.Mode&0o7777) != publishDirectoryMode {
		return ErrUnavailable
	}
	files := make([]struct {
		path string
		mode uint32
	}, 0, len(manifest.Files)+2)
	files = append(files, struct {
		path string
		mode uint32
	}{setup.ReleaseManifestFilename, 0o644}, struct {
		path string
		mode uint32
	}{setup.ReleaseManifestSignatureFilename, 0o644})
	for _, entry := range manifest.Files {
		files = append(files, struct {
			path string
			mode uint32
		}{entry.Path, entry.Mode})
	}
	for _, file := range files {
		if err := removeKnownPublishFile(stageFD, file.path, file.mode, config); err != nil {
			return err
		}
	}
	directories := publishDirectories(manifest.Files)
	for index := len(directories) - 1; index >= 0; index-- {
		if err := removeKnownPublishDirectory(stageFD, directories[index], config); err != nil {
			return err
		}
	}
	if err := unix.Unlinkat(releaseParent, stageName, unix.AT_REMOVEDIR); err != nil {
		return ErrUnavailable
	}
	if err := config.syncDirectory(releaseParent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func removeKnownPublishFile(root int, relative string, mode uint32, config releasePublisherConfig) error {
	parent, name, err := openPublishRelativeParent(root, relative)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	_ = unix.Close(fd)
	if statErr != nil || nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != config.root.uid || int(stat.Gid) != config.root.gid || uint32(stat.Mode&0o7777) != mode {
		return ErrUnavailable
	}
	if err := unix.Unlinkat(parent, name, 0); err != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func removeKnownPublishDirectory(root int, relative string, config releasePublisherConfig) error {
	parent, name, err := openPublishRelativeParent(root, relative)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	_ = unix.Close(fd)
	if statErr != nil || nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != config.root.uid || int(stat.Gid) != config.root.gid || uint32(stat.Mode&0o7777) != publishDirectoryMode {
		return ErrUnavailable
	}
	if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func preflightPublishTarget(ctx context.Context, releaseRoot string, manifest setup.ReleaseManifest, manifestBytes, signature []byte, config releasePublisherConfig) (bool, error) {
	parent, name, err := openParent(filepath.Join(releaseRoot, manifest.Revision), applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: publishDirectoryMode})
	if err != nil {
		return false, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	exists, exact, err := publishTargetExists(ctx, parent, name, releaseRoot, manifest, manifestBytes, signature, config)
	if err != nil {
		return false, err
	}
	if exists && !exact {
		return false, ErrConflict
	}
	return exists, nil
}

func resyncExactPublishTarget(ctx context.Context, releaseRoot string, manifest setup.ReleaseManifest, manifestBytes, signature []byte, config releasePublisherConfig) error {
	parent, name, err := openParent(filepath.Join(releaseRoot, manifest.Revision), applyConfig{anchor: config.anchor, owner: config.root}, false, parentContract{owner: config.root, mode: publishDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	exists, exact, err := publishTargetExists(ctx, parent, name, releaseRoot, manifest, manifestBytes, signature, config)
	if err != nil || !exists || !exact {
		return ErrConflict
	}
	if err := config.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func publishTargetExists(ctx context.Context, parent int, name, releaseRoot string, manifest setup.ReleaseManifest, manifestBytes, signature []byte, config releasePublisherConfig) (bool, bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, false, nil
		}
		return false, false, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || nodeType(stat.Mode) != unix.S_IFDIR {
		return true, false, nil
	}
	return true, verifyPublishTarget(ctx, releaseRoot, manifest.Revision, manifestBytes, signature, manifest, config), nil
}

func verifyPublishTarget(ctx context.Context, releaseRoot, revision string, manifestBytes, signature []byte, manifest setup.ReleaseManifest, config releasePublisherConfig) bool {
	return ctx != nil && ctx.Err() == nil && config.verifyTree(ctx, filepath.Join(releaseRoot, revision), manifestBytes, signature, manifest)
}

func publishStagingName(operationID string) (string, error) {
	randomName, err := temporaryName(time.Now)
	if err != nil {
		return "", err
	}
	return publishStagingPrefix(operationID) + strings.TrimPrefix(randomName, ".carlina-authority-"), nil
}

func publishStagingPrefix(operationID string) string {
	operationHash := sha256.Sum256([]byte(operationID))
	return ".carlina-release-" + hex.EncodeToString(operationHash[:]) + "-"
}

func populatePublishStage(ctx context.Context, source publishSourceRoot, stageFD int, manifest setup.ReleaseManifest, manifestBytes, signature []byte, config releasePublisherConfig) error {
	for _, directory := range publishDirectories(manifest.Files) {
		if err := createPublishDirectory(stageFD, directory, config); err != nil {
			return err
		}
	}
	if err := copyPublishSidecar(ctx, source, stageFD, setup.ReleaseManifestFilename, manifestBytes, config); err != nil {
		return err
	}
	if err := copyPublishSidecar(ctx, source, stageFD, setup.ReleaseManifestSignatureFilename, signature, config); err != nil {
		return err
	}
	for _, entry := range manifest.Files {
		if err := copyPublishPayload(ctx, source, stageFD, entry, config); err != nil {
			return err
		}
	}
	return config.syncDirectory(stageFD)
}

func publishDirectories(files []setup.ReleaseFileEntry) []string {
	set := make(map[string]struct{})
	for _, file := range files {
		for directory := path.Dir(file.Path); directory != "."; directory = path.Dir(directory) {
			set[directory] = struct{}{}
		}
	}
	directories := make([]string, 0, len(set))
	for directory := range set {
		directories = append(directories, directory)
	}
	sort.Slice(directories, func(first, second int) bool {
		firstDepth, secondDepth := strings.Count(directories[first], "/"), strings.Count(directories[second], "/")
		return firstDepth < secondDepth || (firstDepth == secondDepth && directories[first] < directories[second])
	})
	return directories
}

func createPublishDirectory(root int, relative string, config releasePublisherConfig) error {
	parent, name, err := openPublishRelativeParent(root, relative)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := unix.Mkdirat(parent, name, publishDirectoryMode); err != nil {
		return ErrConflict
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(fd) //nolint:errcheck
	if err := unix.Fchown(fd, config.root.uid, config.root.gid); err != nil || unix.Fchmod(fd, publishDirectoryMode) != nil || config.syncDirectory(fd) != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func copyPublishSidecar(ctx context.Context, source publishSourceRoot, stageFD int, name string, expected []byte, config releasePublisherConfig) error {
	contents, identity, err := readPublishSourceFile(ctx, source.fd, name, int64(len(expected)), 0o644)
	if err != nil || !bytes.Equal(contents, expected) || identity.mode != 0o644 {
		return ErrConflict
	}
	return writePublishFile(ctx, stageFD, name, 0o644, contents, config)
}

func copyPublishPayload(ctx context.Context, source publishSourceRoot, stageFD int, entry setup.ReleaseFileEntry, config releasePublisherConfig) error {
	sourceFD, err := openPublishRelative(source.fd, entry.Path)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(sourceFD) //nolint:errcheck
	before, err := publishIdentityForFD(sourceFD)
	if err != nil || before.kind != unix.S_IFREG || before.mountID != source.mountID || before.mode != entry.Mode || before.size != entry.Length {
		return ErrConflict
	}
	readerFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(sourceFD), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnavailable
	}
	reader := os.NewFile(uintptr(readerFD), "carlina-release-source-payload")
	if reader == nil {
		_ = unix.Close(readerFD)
		return ErrUnavailable
	}
	defer reader.Close() //nolint:errcheck
	parent, name, err := openPublishRelativeParent(stageFD, entry.Path)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(parent) //nolint:errcheck
	destinationFD, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, entry.Mode)
	if err != nil {
		return ErrUnavailable
	}
	destination := os.NewFile(uintptr(destinationFD), "carlina-release-payload")
	if destination == nil {
		_ = unix.Close(destinationFD)
		return ErrUnavailable
	}
	if err := unix.Fchown(destinationFD, config.root.uid, config.root.gid); err != nil || unix.Fchmod(destinationFD, entry.Mode) != nil {
		_ = destination.Close()
		return ErrUnavailable
	}
	digest := sha256.New()
	if err := copyPublishPayloadBytes(ctx, destination, digest, reader, entry.Length); err != nil || config.syncFile(destinationFD) != nil {
		_ = destination.Close()
		return ErrUnavailable
	}
	var destinationStat unix.Stat_t
	if err := unix.Fstat(destinationFD, &destinationStat); err != nil || nodeType(destinationStat.Mode) != unix.S_IFREG ||
		int(destinationStat.Uid) != config.root.uid || int(destinationStat.Gid) != config.root.gid || uint32(destinationStat.Mode&0o7777) != entry.Mode || destinationStat.Size != entry.Length {
		_ = destination.Close()
		return ErrUnavailable
	}
	if err := destination.Close(); err != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	after, err := publishIdentityForFD(sourceFD)
	if err != nil || !samePublishIdentity(before, after) || !bytes.Equal(digest.Sum(nil), decodePublishDigest(entry.SHA256)) {
		return ErrConflict
	}
	return nil
}

func copyPublishPayloadBytes(ctx context.Context, destination io.Writer, digest io.Writer, source io.Reader, expected int64) error {
	if expected < 0 || expected > maxPublishPayloadBytes() {
		return ErrConflict
	}
	buffer := make([]byte, 32<<10)
	var copied int64
	for copied < expected {
		if ctx == nil || ctx.Err() != nil {
			return ErrUnavailable
		}
		limit := int64(len(buffer))
		if remaining := expected - copied; remaining < limit {
			limit = remaining
		}
		read, readErr := source.Read(buffer[:int(limit)])
		if read > 0 {
			if written, writeErr := destination.Write(buffer[:read]); writeErr != nil || written != read {
				return ErrUnavailable
			}
			if written, writeErr := digest.Write(buffer[:read]); writeErr != nil || written != read {
				return ErrUnavailable
			}
			copied += int64(read)
		}
		if readErr != nil && !(readErr == io.EOF && copied == expected) {
			return ErrConflict
		}
		if read == 0 {
			return ErrConflict
		}
	}
	var extra [1]byte
	if count, readErr := source.Read(extra[:]); readErr != io.EOF || count != 0 {
		return ErrConflict
	}
	return nil
}

func decodePublishDigest(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size {
		return nil
	}
	return decoded
}

func writePublishFile(ctx context.Context, root int, relative string, mode uint32, contents []byte, config releasePublisherConfig) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	parent, name, err := openPublishRelativeParent(root, relative)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		return ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-release-payload")
	if file == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := unix.Fchown(fd, config.root.uid, config.root.gid); err != nil || unix.Fchmod(fd, mode) != nil || writeAll(file, contents) != nil || config.syncFile(fd) != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != config.root.uid || int(stat.Gid) != config.root.gid || uint32(stat.Mode&0o7777) != mode || stat.Size != int64(len(contents)) {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := file.Close(); err != nil || config.syncDirectory(parent) != nil {
		return ErrUnavailable
	}
	return nil
}

func openPublishRelativeParent(root int, relative string) (int, string, error) {
	if relative == "" || path.Clean(relative) != relative || path.IsAbs(relative) {
		return -1, "", ErrUnsafe
	}
	components := strings.Split(relative, "/")
	current, err := unix.Dup(root)
	if err != nil {
		return -1, "", err
	}
	for _, component := range components[:len(components)-1] {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(current)
			return -1, "", ErrUnsafe
		}
		next, err := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if err != nil {
			return -1, "", err
		}
		current = next
	}
	name := components[len(components)-1]
	if name == "" || name == "." || name == ".." {
		_ = unix.Close(current)
		return -1, "", ErrUnsafe
	}
	return current, name, nil
}

func openPublishRelative(root int, relative string) (int, error) {
	parent, name, err := openPublishRelativeParent(root, relative)
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent) //nolint:errcheck
	return unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

type publishSourceRoot struct {
	fd      int
	mountID uint64
}

type publishIdentity struct {
	kind       uint32
	mode       uint32
	size       int64
	inode      uint64
	mtimeSec   int64
	mtimeNsec  int64
	ctimeSec   int64
	ctimeNsec  int64
	mountID    uint64
	mountKnown bool
}

func openPublishSourceRoot(root string) (publishSourceRoot, error) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return publishSourceRoot{}, ErrUnsafe
	}
	current := fd
	for _, component := range strings.Split(strings.TrimPrefix(root, "/"), "/") {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(current)
			return publishSourceRoot{}, ErrUnsafe
		}
		next, openErr := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if openErr != nil {
			return publishSourceRoot{}, ErrUnsafe
		}
		current = next
	}
	identity, err := publishIdentityForFD(current)
	if err != nil || identity.kind != unix.S_IFDIR || !identity.mountKnown {
		_ = unix.Close(current)
		return publishSourceRoot{}, ErrUnsafe
	}
	return publishSourceRoot{fd: current, mountID: identity.mountID}, nil
}

func publishIdentityForFD(fd int) (publishIdentity, error) {
	var stat unix.Statx_t
	mask := uint32(unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID)
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_FORCE_SYNC, int(mask), &stat); err != nil || stat.Mask&mask != mask || stat.Ino == 0 || stat.Mnt_id == 0 {
		return publishIdentity{}, ErrUnavailable
	}
	return publishIdentity{kind: uint32(stat.Mode) & unix.S_IFMT, mode: uint32(stat.Mode) & 0o7777, size: int64(stat.Size), inode: stat.Ino,
		mtimeSec: stat.Mtime.Sec, mtimeNsec: int64(stat.Mtime.Nsec), ctimeSec: stat.Ctime.Sec, ctimeNsec: int64(stat.Ctime.Nsec), mountID: stat.Mnt_id, mountKnown: true}, nil
}

func samePublishIdentity(first, second publishIdentity) bool {
	return first.kind == second.kind && first.mode == second.mode && first.size == second.size && first.inode == second.inode && first.mountID == second.mountID &&
		first.mtimeSec == second.mtimeSec && first.mtimeNsec == second.mtimeNsec && first.ctimeSec == second.ctimeSec && first.ctimeNsec == second.ctimeNsec
}

func readPublishEnvelope(ctx context.Context, source publishSourceRoot) ([]byte, []byte, setup.ReleaseManifest, error) {
	manifestBytes, _, err := readPublishSourceFile(ctx, source.fd, setup.ReleaseManifestFilename, -1, 0o644)
	if err != nil || int64(len(manifestBytes)) > maximumPublishManifestBytes {
		return nil, nil, setup.ReleaseManifest{}, ErrConflict
	}
	manifest, err := setup.ParseReleaseManifest(manifestBytes)
	if err != nil {
		return nil, nil, setup.ReleaseManifest{}, ErrConflict
	}
	signature, _, err := readPublishSourceFile(ctx, source.fd, setup.ReleaseManifestSignatureFilename, ed25519.SignatureSize, 0o644)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, nil, setup.ReleaseManifest{}, ErrConflict
	}
	return manifestBytes, signature, manifest, nil
}

func readPublishSourceFile(ctx context.Context, root int, relative string, expectedSize int64, expectedMode uint32) ([]byte, publishIdentity, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, publishIdentity{}, ErrUnavailable
	}
	fd, err := openPublishRelative(root, relative)
	if err != nil {
		return nil, publishIdentity{}, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	before, err := publishIdentityForFD(fd)
	if err != nil || before.kind != unix.S_IFREG || !before.mountKnown || (expectedSize >= 0 && before.size != expectedSize) || (expectedMode != 0 && before.mode != expectedMode) || before.size < 0 || before.size > maximumPublishManifestBytes {
		return nil, publishIdentity{}, ErrConflict
	}
	readFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, publishIdentity{}, ErrUnavailable
	}
	file := os.NewFile(uintptr(readFD), "carlina-release-source")
	if file == nil {
		_ = unix.Close(readFD)
		return nil, publishIdentity{}, ErrUnavailable
	}
	contents, err := readPublishContents(ctx, file, before.size)
	closeErr := file.Close()
	after, statErr := publishIdentityForFD(fd)
	if err != nil || closeErr != nil || statErr != nil || !samePublishIdentity(before, after) {
		return nil, publishIdentity{}, ErrConflict
	}
	return contents, before, nil
}

func maxPublishPayloadBytes() int64 { return 1 << 40 }

func readPublishContents(ctx context.Context, file *os.File, expected int64) ([]byte, error) {
	if expected < 0 || expected > maxPublishPayloadBytes() {
		return nil, ErrConflict
	}
	contents := make([]byte, expected)
	var offset int64
	for offset < expected {
		if ctx.Err() != nil {
			return nil, ErrUnavailable
		}
		read, err := file.Read(contents[offset:])
		offset += int64(read)
		if err != nil && !(err == io.EOF && offset == expected) {
			return nil, ErrConflict
		}
		if read == 0 {
			return nil, ErrConflict
		}
	}
	var extra [1]byte
	if count, err := file.Read(extra[:]); err != io.EOF || count != 0 {
		return nil, ErrConflict
	}
	return contents, nil
}

func validatePublishSourceTree(ctx context.Context, source publishSourceRoot, manifest setup.ReleaseManifest, manifestBytes, signature []byte) error {
	expectedFiles := make(map[string]setup.ReleaseFileEntry, len(manifest.Files))
	for _, entry := range manifest.Files {
		expectedFiles[entry.Path] = entry
	}
	expectedDirectories := make(map[string]struct{})
	for _, directory := range publishDirectories(manifest.Files) {
		expectedDirectories[directory] = struct{}{}
	}
	seen := make(map[string]struct{}, len(expectedFiles))
	remainingEntries := len(expectedFiles) + len(expectedDirectories) + 2 // manifest and detached signature at the root
	if remainingEntries < len(expectedFiles) || remainingEntries < len(expectedDirectories) {
		return ErrConflict
	}
	if err := validatePublishSourceDirectory(ctx, source.fd, "", source.mountID, expectedFiles, expectedDirectories, seen, manifestBytes, signature, &remainingEntries); err != nil {
		return err
	}
	if len(seen) != len(expectedFiles) || remainingEntries != 0 {
		return ErrConflict
	}
	return nil
}

func validatePublishSourceDirectory(ctx context.Context, fd int, relative string, mountID uint64, expectedFiles map[string]setup.ReleaseFileEntry, expectedDirectories map[string]struct{}, seen map[string]struct{}, manifestBytes, signature []byte, remainingEntries *int) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	before, err := publishIdentityForFD(fd)
	if err != nil || before.kind != unix.S_IFDIR || before.mountID != mountID {
		return ErrConflict
	}
	readFD, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnsafe
	}
	directory := os.NewFile(uintptr(readFD), "carlina-release-source-directory")
	if directory == nil {
		_ = unix.Close(readFD)
		return ErrUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = directory.Close()
		}
	}()
	for {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		entries, readErr := directory.ReadDir(publishSourceDirectoryReadBatch)
		if readErr != nil && readErr != io.EOF {
			return ErrUnavailable
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return ErrUnavailable
			}
			if remainingEntries == nil {
				return ErrConflict
			}
			name := entry.Name()
			if name == "" || name == "." || name == ".." || path.Base(name) != name {
				return ErrUnsafe
			}
			if *remainingEntries <= 0 {
				// Do not open an over-budget entry. The kernel-provided type is
				// used only to retain the existing unsafe classification for links
				// and special nodes; no admission decision accepts it.
				if entry.Type()&(os.ModeSymlink|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice|os.ModeSocket|os.ModeIrregular) != 0 {
					return ErrUnsafe
				}
				return ErrConflict
			}
			childRelative := name
			if relative != "" {
				childRelative = relative + "/" + name
			}
			if relative != "" && (name == setup.ReleaseManifestFilename || name == setup.ReleaseManifestSignatureFilename) {
				return ErrConflict
			}
			childFD, err := unix.Openat(fd, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return ErrUnsafe
			}
			identity, identityErr := publishIdentityForFD(childFD)
			if identityErr != nil || identity.mountID != mountID {
				_ = unix.Close(childFD)
				return ErrUnsafe
			}
			*remainingEntries = *remainingEntries - 1
			switch identity.kind {
			case unix.S_IFDIR:
				if _, ok := expectedDirectories[childRelative]; !ok {
					_ = unix.Close(childFD)
					return ErrConflict
				}
				err = validatePublishSourceDirectory(ctx, childFD, childRelative, mountID, expectedFiles, expectedDirectories, seen, manifestBytes, signature, remainingEntries)
			case unix.S_IFREG:
				if relative == "" && name == setup.ReleaseManifestFilename {
					if identity.mode != 0o644 || identity.size != int64(len(manifestBytes)) {
						err = ErrConflict
					}
				} else if relative == "" && name == setup.ReleaseManifestSignatureFilename {
					if identity.mode != 0o644 || identity.size != int64(len(signature)) {
						err = ErrConflict
					}
				} else if expected, ok := expectedFiles[childRelative]; !ok || identity.mode != expected.Mode || identity.size != expected.Length {
					err = ErrConflict
				} else if _, duplicate := seen[childRelative]; duplicate {
					err = ErrConflict
				} else {
					seen[childRelative] = struct{}{}
				}
			default:
				err = ErrUnsafe
			}
			_ = unix.Close(childFD)
			if err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if len(entries) == 0 {
			return ErrUnavailable
		}
	}
	if err := directory.Close(); err != nil {
		return ErrUnavailable
	}
	closed = true
	after, statErr := publishIdentityForFD(fd)
	if statErr != nil || !samePublishIdentity(before, after) {
		return ErrConflict
	}
	return nil
}
