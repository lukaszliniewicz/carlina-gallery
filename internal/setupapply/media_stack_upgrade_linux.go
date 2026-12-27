//go:build linux

package setupapply

// This file owns the sealed recovery evidence for the one supported media
// stack identity update. It is deliberately narrower than a generic upgrade
// engine: the release update already authenticates the candidate and holds the
// one setup lock; this marker only records the deterministic filesystem
// topology which that authenticated candidate may transition.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	mediaStackUpgradeMarkerName      = ".carlina-media-stack-upgrade.json"
	mediaStackUpgradeMarkerVersion   = 1
	mediaStackUpgradeReceiptName     = "stack-manifest.json"
	mediaStackUpgradeReceiptMaxBytes = 64 << 10
)

type mediaStackUpgradePhase string

const (
	mediaStackUpgradePrepared               mediaStackUpgradePhase = "prepared"
	mediaStackUpgradeServicesStopped        mediaStackUpgradePhase = "services-stopped"
	mediaStackUpgradePredecessorQuarantined mediaStackUpgradePhase = "predecessor-quarantined"
	mediaStackUpgradeNewVerified            mediaStackUpgradePhase = "new-verified"
	mediaStackUpgradeRuntimeConverged       mediaStackUpgradePhase = "runtime-converged"
	mediaStackUpgradeRetainedOld            mediaStackUpgradePhase = "retained-old"
	// Failure phases are resumable only through the exact marker/candidate
	// binding. They retain every published tree; no phase ever authorizes a
	// deletion or replacement of either old or new material.
	mediaStackUpgradeOldRestored       mediaStackUpgradePhase = "old-restored"
	mediaStackUpgradeFailedNewRetained mediaStackUpgradePhase = "failed-new-retained"
)

type mediaStackUpgradeReleaseBinding struct {
	Revision string `json:"revision"`
	Digest   string `json:"digest"`
}

func activeRuntimeConvergedCandidateMatches(marker mediaStackUpgradeMarker, candidate *setup.CandidateRelease) bool {
	return candidate != nil && candidate.Purpose == "" && marker.Phase == mediaStackUpgradeRuntimeConverged &&
		marker.OperationID == candidate.OperationID && marker.Candidate.Revision == candidate.Revision && marker.Candidate.Digest == candidate.ManifestSHA256 &&
		(candidate.Phase == setup.CandidatePhaseSwitched || candidate.Phase == setup.CandidatePhaseForward || candidate.Phase == setup.CandidatePhaseReady)
}

// mediaStackUpgradePredecessorEvidence is captured only while the predecessor
// still occupies the one root the signed v1 builder may verify.  A no-replace
// same-parent rename preserves its inode and mount identity, while the
// receipt digest gives the retained tree a bounded, root-independent proof
// without executing relocated v1 binaries with fixed /opt RPATHs.
type mediaStackUpgradePredecessorEvidence struct {
	RootInode     uint64 `json:"root_inode"`
	RootMountID   uint64 `json:"root_mount_id"`
	ReceiptSHA256 string `json:"receipt_sha256"`
}

type mediaStackUpgradeReceiptComponent struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type mediaStackUpgradeReceiptBuild struct {
	Jobs    int    `json:"jobs"`
	Modules string `json:"modules"`
	Raw     string `json:"raw"`
	RPath   string `json:"rpath"`
}

type mediaStackUpgradeReceipt struct {
	Version               int                               `json:"version"`
	Architecture          string                            `json:"architecture"`
	Identity              string                            `json:"identity"`
	VIPS                  mediaStackUpgradeReceiptComponent `json:"vips"`
	LibJXL                mediaStackUpgradeReceiptComponent `json:"libjxl"`
	LibRaw                mediaStackUpgradeReceiptComponent `json:"libraw"`
	Build                 mediaStackUpgradeReceiptBuild     `json:"build"`
	OutputInventorySHA256 string                            `json:"output_inventory_sha256"`
}

// mediaStackUpgradeMarker stores no caller-controlled filesystem path. The
// two retained directory names are deterministic sibling basenames derived
// from the installation/candidate binding, so a crashed update can prove the
// only topology it may resume.
type mediaStackUpgradeMarker struct {
	Version               int                                  `json:"version"`
	InstallationSHA256    string                               `json:"installation_sha256"`
	OperationID           string                               `json:"operation_id"`
	Candidate             mediaStackUpgradeReleaseBinding      `json:"candidate"`
	PredecessorEvidence   mediaStackUpgradePredecessorEvidence `json:"predecessor_evidence"`
	PredecessorIdentity   string                               `json:"predecessor_identity"`
	CurrentIdentity       string                               `json:"current_identity"`
	PredecessorQuarantine string                               `json:"predecessor_quarantine"`
	FailedNewQuarantine   string                               `json:"failed_new_quarantine"`
	Phase                 mediaStackUpgradePhase               `json:"phase"`
}

// mediaStackUpgradeConfig exposes only already-pinned setup primitives. It
// deliberately has no source path, command, service-name, or caller-defined
// filesystem policy.
type mediaStackUpgradeConfig struct {
	publisher  releasePublisherConfig
	media      mediaStackConfig
	runtime    runtimeFilesConfig
	lifecycle  InitialBaselineServiceLifecycle
	mediaProbe releaseMediaConfig
}

func mediaStackUpgradeMarkerPath(plan InitialPlan) string {
	return filepath.Join(plan.Authority.Installation.RecoveryDirectory, mediaStackUpgradeMarkerName)
}

func prepareMediaStackUpgradeMarker(plan InitialPlan, operationID string, manifest setup.ReleaseManifest, digest string, evidence mediaStackUpgradePredecessorEvidence) (mediaStackUpgradeMarker, error) {
	if operationID == "" || manifest.Revision == "" || digest == "" || manifest.MediaStackIdentity != runtimecontract.MediaStackIdentity {
		return mediaStackUpgradeMarker{}, ErrConflict
	}
	installation, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil {
		return mediaStackUpgradeMarker{}, ErrConflict
	}
	installationDigest := sha256.Sum256(installation)
	installationSHA := hex.EncodeToString(installationDigest[:])
	binding := mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}
	predecessor, failed, err := mediaStackUpgradeQuarantineNames(installationSHA, operationID, binding)
	if err != nil {
		return mediaStackUpgradeMarker{}, err
	}
	marker := mediaStackUpgradeMarker{
		Version:               mediaStackUpgradeMarkerVersion,
		InstallationSHA256:    installationSHA,
		OperationID:           operationID,
		Candidate:             binding,
		PredecessorEvidence:   evidence,
		PredecessorIdentity:   mediaStackPredecessorIdentity,
		CurrentIdentity:       runtimecontract.MediaStackIdentity,
		PredecessorQuarantine: predecessor,
		FailedNewQuarantine:   failed,
		Phase:                 mediaStackUpgradePrepared,
	}
	if err := validateMediaStackUpgradeMarker(plan, marker); err != nil {
		return mediaStackUpgradeMarker{}, err
	}
	return marker, nil
}

func mediaStackUpgradeQuarantineNames(installationSHA, operationID string, candidate mediaStackUpgradeReleaseBinding) (string, string, error) {
	if !validMediaStackUpgradeDigest(installationSHA) || operationID == "" || !validMediaStackUpgradeBinding(candidate) {
		return "", "", ErrConflict
	}
	sum := sha256.Sum256([]byte(installationSHA + "\x00" + operationID + "\x00" + candidate.Revision + "\x00" + candidate.Digest))
	tag := hex.EncodeToString(sum[:16])
	return ".carlina-media-stack-predecessor-" + tag, ".carlina-media-stack-failed-new-" + tag, nil
}

func validMediaStackUpgradeDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validMediaStackUpgradeBinding(binding mediaStackUpgradeReleaseBinding) bool {
	return binding.Revision != "" && filepath.Base(binding.Revision) == binding.Revision && filepath.Clean(binding.Revision) == binding.Revision &&
		validMediaStackUpgradeDigest(binding.Digest)
}

func validMediaStackUpgradePredecessorEvidence(evidence mediaStackUpgradePredecessorEvidence) bool {
	return evidence.RootInode != 0 && evidence.RootMountID != 0 && validMediaStackUpgradeDigest(evidence.ReceiptSHA256)
}

func validMediaStackUpgradeBasename(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && filepath.Clean(name) == name
}

func validMediaStackUpgradePhase(phase mediaStackUpgradePhase) bool {
	switch phase {
	case mediaStackUpgradePrepared, mediaStackUpgradeServicesStopped, mediaStackUpgradePredecessorQuarantined,
		mediaStackUpgradeNewVerified, mediaStackUpgradeRuntimeConverged, mediaStackUpgradeRetainedOld,
		mediaStackUpgradeOldRestored, mediaStackUpgradeFailedNewRetained:
		return true
	default:
		return false
	}
}

func validateMediaStackUpgradeMarker(plan InitialPlan, marker mediaStackUpgradeMarker) error {
	installation, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil {
		return ErrConflict
	}
	digest := sha256.Sum256(installation)
	if marker.Version != mediaStackUpgradeMarkerVersion || marker.InstallationSHA256 != hex.EncodeToString(digest[:]) || marker.OperationID == "" ||
		!validMediaStackUpgradeBinding(marker.Candidate) || !validMediaStackUpgradePredecessorEvidence(marker.PredecessorEvidence) || marker.PredecessorIdentity != mediaStackPredecessorIdentity ||
		marker.CurrentIdentity != runtimecontract.MediaStackIdentity || !validMediaStackUpgradeBasename(marker.PredecessorQuarantine) ||
		!validMediaStackUpgradeBasename(marker.FailedNewQuarantine) || marker.PredecessorQuarantine == marker.FailedNewQuarantine || !validMediaStackUpgradePhase(marker.Phase) {
		return ErrConflict
	}
	predecessor, failed, err := mediaStackUpgradeQuarantineNames(marker.InstallationSHA256, marker.OperationID, marker.Candidate)
	if err != nil || marker.PredecessorQuarantine != predecessor || marker.FailedNewQuarantine != failed {
		return ErrConflict
	}
	return nil
}

func mediaStackUpgradeMarkerMatches(marker mediaStackUpgradeMarker, operationID string, manifest setup.ReleaseManifest, digest string) bool {
	return marker.OperationID == operationID && marker.Candidate == (mediaStackUpgradeReleaseBinding{Revision: manifest.Revision, Digest: digest}) &&
		marker.CurrentIdentity == manifest.MediaStackIdentity
}

func loadMediaStackUpgradeMarker(plan InitialPlan, publisher releasePublisherConfig) (mediaStackUpgradeMarker, bool, error) {
	parent, name, err := openParent(mediaStackUpgradeMarkerPath(plan), applyConfig{anchor: publisher.anchor, owner: publisher.root}, false, parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return mediaStackUpgradeMarker{}, false, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return mediaStackUpgradeMarker{}, false, nil
	}
	if err != nil {
		return mediaStackUpgradeMarker{}, false, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid ||
		uint32(stat.Mode&0o7777) != publishStateMode || stat.Size < 0 || stat.Size > maximumPublishStateBytes {
		return mediaStackUpgradeMarker{}, false, ErrConflict
	}
	encoded, err := readExactFD(fd, int(stat.Size))
	if err != nil {
		return mediaStackUpgradeMarker{}, false, ErrConflict
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var marker mediaStackUpgradeMarker
	if decoder.Decode(&marker) != nil || decoder.Decode(&struct{}{}) != io.EOF || validateMediaStackUpgradeMarker(plan, marker) != nil {
		return mediaStackUpgradeMarker{}, false, ErrConflict
	}
	return marker, true, nil
}

func marshalMediaStackUpgradeMarker(marker mediaStackUpgradeMarker) ([]byte, error) {
	encoded, err := json.Marshal(marker)
	if err != nil || int64(len(encoded)) > maximumPublishStateBytes {
		return nil, ErrUnavailable
	}
	return encoded, nil
}

// persistMediaStackUpgradeMarker is a strict marker CAS. Initial creation is
// no-replace; every successor reads and compares the exact old bytes before
// using the already-reviewed protected-file replacement primitive.
func persistMediaStackUpgradeMarker(ctx context.Context, plan InitialPlan, expected *mediaStackUpgradeMarker, marker mediaStackUpgradeMarker, publisher releasePublisherConfig) error {
	if err := validateMediaStackUpgradeMarker(plan, marker); err != nil {
		return err
	}
	encoded, err := marshalMediaStackUpgradeMarker(marker)
	if err != nil {
		return err
	}
	if expected == nil {
		if _, exists, err := loadMediaStackUpgradeMarker(plan, publisher); err != nil {
			return err
		} else if exists {
			return ErrConflict
		}
		status, err := convergeCleanRestoreAuthorityTarget(ctx, target{stage: StageReleaseState, path: mediaStackUpgradeMarkerPath(plan), bytes: encoded}, applyConfig{
			anchor: publisher.anchor, owner: publisher.root, syncFile: publisher.syncFile, syncDirectory: publisher.syncDirectory,
			renameNoReplace: publisher.renameNoReplace, now: publisher.now,
		})
		if err != nil {
			return err
		}
		if status != StatusCreated {
			return ErrConflict
		}
		return nil
	}
	if err := validateMediaStackUpgradeMarker(plan, *expected); err != nil {
		return err
	}
	old, err := marshalMediaStackUpgradeMarker(*expected)
	if err != nil {
		return err
	}
	contents, version, err := readPublishProtectedFile(mediaStackUpgradeMarkerPath(plan), privateDirectoryMode, publisher)
	if err != nil || !bytes.Equal(contents, old) {
		return ErrConflict
	}
	return persistPublishStateCAS(ctx, mediaStackUpgradeMarkerPath(plan), contents, version, encoded, publisher)
}

// rejectIncompleteMediaStackUpgradeLocked fences any independent topology
// mutation while the migration has stopped services or retained a candidate
// root. The update coordinator has a separate exact-marker resume path.
func rejectIncompleteMediaStackUpgradeLocked(plan InitialPlan, publisher releasePublisherConfig) error {
	marker, exists, err := loadMediaStackUpgradeMarker(plan, publisher)
	if err != nil || !exists {
		return err
	}
	if marker.Phase != mediaStackUpgradeRetainedOld {
		return ErrConflict
	}
	return nil
}

// rejectIncompleteMediaStackUpgradeIfPresentLocked is for the standalone
// runtime-file converger only.  First-install runtime convergence legitimately
// precedes creation of RecoveryDirectory, so a missing protected marker parent
// proves that no installed migration exists yet.  Once that parent exists, it
// receives the same no-follow owner/mode checks as the ordinary strict fence;
// an unsafe or malformed parent is never treated as absence.
func rejectIncompleteMediaStackUpgradeIfPresentLocked(plan InitialPlan, publisher releasePublisherConfig) error {
	parent, _, err := openParent(mediaStackUpgradeMarkerPath(plan), applyConfig{anchor: publisher.anchor, owner: publisher.root}, false, parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return normalizeError(err)
	}
	if err := unix.Close(parent); err != nil {
		return ErrUnavailable
	}
	return rejectIncompleteMediaStackUpgradeLocked(plan, publisher)
}

func mediaStackUpgradeNext(marker mediaStackUpgradeMarker, phase mediaStackUpgradePhase) (mediaStackUpgradeMarker, error) {
	if !validMediaStackUpgradePhase(phase) {
		return mediaStackUpgradeMarker{}, ErrConflict
	}
	next := marker
	next.Phase = phase
	return next, nil
}

func validateMediaStackUpgradeInvocation(ctx context.Context, plan InitialPlan, operationID string, manifest setup.ReleaseManifest, digest string, config mediaStackUpgradeConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || operationID == "" || digest == "" || manifest.MediaStackIdentity != runtimecontract.MediaStackIdentity ||
		config.lifecycle == nil || config.media.runner == nil || config.media.qualify == nil || config.mediaProbe.probe == nil || config.mediaProbe.headerProbe == nil ||
		config.publisher.acquireLock == nil || config.publisher.syncDirectory == nil || config.publisher.renameNoReplace == nil {
		return ErrUnavailable
	}
	if err := validateMediaStackInvocation(ctx, plan, operationID, mediaStackTargetPrepared, config.media); err != nil {
		return err
	}
	if err := validateRuntimeFilesInvocation(ctx, plan, config.runtime); err != nil {
		return err
	}
	return nil
}

func mediaStackUpgradeCandidateBinding(state setup.ReleaseState, operationID string, manifest setup.ReleaseManifest, digest string) error {
	if state.Candidate == nil || state.Candidate.Purpose != "" || state.Candidate.Phase != setup.CandidatePhasePrepared ||
		state.Candidate.OperationID != operationID || !updateCandidateMatches(state.Candidate, manifest, digest) {
		return ErrConflict
	}
	return nil
}

// convergeCandidateAwareMediaStackUpgradeLocked replaces only the sealed
// predecessor identity. It is entered by setup update after the candidate has
// been authenticated and published, while the one setup lock is held and the
// candidate remains prepared. The normal media convergence path stays exact
// current-or-absent and never calls this function.
func convergeCandidateAwareMediaStackUpgradeLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	manifest setup.ReleaseManifest,
	digest string,
	config mediaStackUpgradeConfig,
) (MediaStackResult, error) {
	if err := validateMediaStackUpgradeInvocation(ctx, plan, operationID, manifest, digest, config); err != nil {
		return MediaStackResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return MediaStackResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return MediaStackResult{}, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil {
		return MediaStackResult{}, err
	}
	if err := mediaStackUpgradeCandidateBinding(state, operationID, manifest, digest); err != nil {
		return MediaStackResult{}, err
	}
	if state.Current == nil {
		return MediaStackResult{}, ErrConflict
	}

	marker, exists, err := loadMediaStackUpgradeMarker(plan, config.publisher)
	if err != nil {
		return MediaStackResult{}, err
	}
	if !exists {
		if err := verifyTransitionReleaseWithPredecessor(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: config.publisher}, true); err != nil {
			return MediaStackResult{}, err
		}
		if err := verifyMediaStackUpgradePredecessor(ctx, plan, state.Current, config, plan.Authority.Installation.MediaStackRoot); err != nil {
			return MediaStackResult{}, err
		}
		if err := verifyMediaStackUpgradeRuntime(plan, config, true); err != nil {
			return MediaStackResult{}, err
		}
		evidence, err := readMediaStackUpgradePredecessorEvidence(plan, config, plan.Authority.Installation.MediaStackRoot)
		if err != nil {
			return MediaStackResult{}, err
		}
		marker, err = prepareMediaStackUpgradeMarker(plan, operationID, manifest, digest, evidence)
		if err != nil {
			return MediaStackResult{}, err
		}
		if err := persistMediaStackUpgradeMarker(ctx, plan, nil, marker, config.publisher); err != nil {
			return MediaStackResult{}, err
		}
	} else if !mediaStackUpgradeMarkerMatches(marker, operationID, manifest, digest) || marker.Phase == mediaStackUpgradeRetainedOld {
		return MediaStackResult{}, ErrConflict
	}

	for {
		if err := checkConvergeContext(ctx); err != nil {
			return MediaStackResult{}, err
		}
		// A process can die after a descriptor-relative rename (whose parent was
		// already synced) or after the candidate builder published its verified
		// root, but before the adjacent marker successor is durable.  The one
		// reversible edge also needs a narrow reconciliation: a verified old root
		// can be back at the canonical fixed execution location before the
		// failure phase is durable.  Every recognized topology is bound to this
		// marker; all other states remain closed conflicts below.
		if next, advanced, err := reconcileMediaStackUpgradePublishedTopology(ctx, plan, state.Current, marker, manifest, config); err != nil {
			return MediaStackResult{}, err
		} else if advanced {
			marker = next
			continue
		}
		switch marker.Phase {
		case mediaStackUpgradePrepared, mediaStackUpgradeOldRestored:
			if err := verifyMediaStackUpgradePredecessor(ctx, plan, state.Current, config, plan.Authority.Installation.MediaStackRoot); err != nil {
				return MediaStackResult{}, err
			}
			if err := verifyMediaStackUpgradeRuntime(plan, config, true); err != nil {
				return MediaStackResult{}, err
			}
			if result, err := config.lifecycle.StopInitialBaseline(ctx, plan.Authority.Installation); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
				return MediaStackResult{}, ErrUnavailable
			}
			next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeServicesStopped)
			if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
				return MediaStackResult{}, err
			}
			marker = next
		case mediaStackUpgradeServicesStopped:
			if err := verifyMediaStackUpgradePredecessor(ctx, plan, state.Current, config, plan.Authority.Installation.MediaStackRoot); err != nil {
				return MediaStackResult{}, err
			}
			if err := renameMediaStackUpgradeRoot(plan, config, filepath.Base(plan.Authority.Installation.MediaStackRoot), marker.PredecessorQuarantine); err != nil {
				return MediaStackResult{}, err
			}
			next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradePredecessorQuarantined)
			if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
				return MediaStackResult{}, err
			}
			marker = next
		case mediaStackUpgradePredecessorQuarantined:
			if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
				return MediaStackResult{}, err
			}
			if err := buildAndVerifyMediaStackUpgradeCandidate(ctx, plan, manifest, digest, config); err != nil {
				return MediaStackResult{}, rollbackMediaStackUpgrade(ctx, plan, state.Current, marker, manifest, config, true)
			}
			next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeNewVerified)
			if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
				return MediaStackResult{}, rollbackMediaStackUpgrade(ctx, plan, state.Current, marker, manifest, config, true)
			}
			marker = next
		case mediaStackUpgradeNewVerified:
			if err := convergeMediaStackUpgradeRuntime(ctx, plan, config, false); err != nil {
				return MediaStackResult{}, rollbackMediaStackUpgrade(ctx, plan, state.Current, marker, manifest, config, true)
			}
			next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeRuntimeConverged)
			if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
				return MediaStackResult{}, rollbackMediaStackUpgrade(ctx, plan, state.Current, marker, manifest, config, true)
			}
			return MediaStackResult{Status: StatusCreated}, nil
		case mediaStackUpgradeRuntimeConverged:
			if err := verifyMediaStackUpgradeCandidate(ctx, plan, manifest, digest, config, plan.Authority.Installation.MediaStackRoot); err != nil ||
				verifyMediaStackUpgradeRuntime(plan, config, false) != nil {
				return MediaStackResult{}, ErrConflict
			}
			return MediaStackResult{Status: StatusUnchanged}, nil
		case mediaStackUpgradeFailedNewRetained:
			// A failed candidate is retained as evidence.  This slice has no
			// replacement/cleanup authority, so never mint another build while
			// that deterministic sibling exists. A crash can happen after the
			// failure marker CAS but before the baseline restart, however, so a
			// rerun must prove the old canonical topology/runtime and complete
			// that idempotent service recovery before it reports the retained
			// failure to the caller.
			if err := verifyMediaStackUpgradeRestoredFailureTopology(plan, marker, config); err != nil {
				return MediaStackResult{}, err
			}
			if err := verifyMediaStackUpgradePredecessor(ctx, plan, state.Current, config, plan.Authority.Installation.MediaStackRoot); err != nil {
				return MediaStackResult{}, err
			}
			if err := verifyMediaStackUpgradeRuntime(plan, config, true); err != nil {
				return MediaStackResult{}, err
			}
			if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
				return MediaStackResult{}, ErrUnavailable
			}
			return MediaStackResult{}, ErrUnavailable
		default:
			return MediaStackResult{}, ErrConflict
		}
	}
}

// reconcileMediaStackUpgradePublishedTopology recognizes the durable-but-
// unrecorded forward edges plus the two exact rollback topologies that can
// result after a no-replace rename succeeds but before the marker successor is
// persisted.  It never infers a path from candidate contents alone: the old
// root must match the static evidence captured while it still occupied the
// fixed execution root, and every sibling is deterministic from this marker.
func reconcileMediaStackUpgradePublishedTopology(
	ctx context.Context,
	plan InitialPlan,
	current *setup.ReleaseRecord,
	marker mediaStackUpgradeMarker,
	manifest setup.ReleaseManifest,
	config mediaStackUpgradeConfig,
) (mediaStackUpgradeMarker, bool, error) {
	if next, reconciled, err := reconcileMediaStackUpgradeRollbackTopology(ctx, plan, current, marker, manifest, config); err != nil || reconciled {
		return next, reconciled, err
	}
	canonical := plan.Authority.Installation.MediaStackRoot
	switch marker.Phase {
	case mediaStackUpgradeServicesStopped:
		if err := verifyMediaStackUpgradeRootTopology(plan, config, canonical); err == nil {
			return marker, false, nil
		}
		if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
			return marker, false, err
		}
		if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
			return marker, false, err
		}
		next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradePredecessorQuarantined)
		if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
			return marker, false, err
		}
		return next, true, nil
	case mediaStackUpgradePredecessorQuarantined:
		if err := verifyMediaStackUpgradeRootTopology(plan, config, canonical); err == nil {
			if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
				return marker, false, err
			}
			if err := verifyMediaStackUpgradeCandidate(ctx, plan, manifest, marker.Candidate.Digest, config, canonical); err != nil {
				return marker, false, err
			}
			next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeNewVerified)
			if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
				return marker, false, err
			}
			return next, true, nil
		}
		if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
			return marker, false, err
		}
	}
	return marker, false, nil
}

// reconcileMediaStackUpgradeRollbackTopology accepts only a pre-terminal
// marker whose immutable predecessor is again at the canonical root and whose
// predecessor sibling is absent, or the preceding candidate-to-failed rename
// crash where the old sibling remains untouched.  The failed-new evidence is
// never executed: its protected directory topology is enough to retain it.
func reconcileMediaStackUpgradeRollbackTopology(
	ctx context.Context,
	plan InitialPlan,
	current *setup.ReleaseRecord,
	marker mediaStackUpgradeMarker,
	manifest setup.ReleaseManifest,
	config mediaStackUpgradeConfig,
) (mediaStackUpgradeMarker, bool, error) {
	switch marker.Phase {
	case mediaStackUpgradePredecessorQuarantined, mediaStackUpgradeNewVerified, mediaStackUpgradeRuntimeConverged:
	default:
		return marker, false, nil
	}

	canonical := plan.Authority.Installation.MediaStackRoot
	if err := verifyMediaStackUpgradePredecessorEvidenceAtRoot(plan, marker, config, canonical); err == nil {
		parent, _, err := openMediaStackUpgradeParent(plan, config)
		if err != nil {
			return marker, false, err
		}
		absentErr := verifyMediaStackUpgradeEntryAbsent(parent, marker.PredecessorQuarantine)
		closeErr := unix.Close(parent)
		if absentErr != nil {
			return marker, false, absentErr
		}
		if closeErr != nil {
			return marker, false, ErrUnavailable
		}
		retainedNew, err := mediaStackUpgradeFailedNewExists(plan, marker, config)
		if err != nil {
			return marker, false, err
		}
		// The static evidence proves the relocated tree; canonical execution
		// is still requalified with the signed fixed-root verifier before its
		// runtime files or a failure phase are converged.
		if err := verifyMediaStackUpgradePredecessor(ctx, plan, current, config, canonical); err != nil {
			return marker, false, err
		}
		if err := convergeMediaStackUpgradeRuntime(ctx, plan, config, true); err != nil {
			return marker, false, err
		}
		phase := mediaStackUpgradeOldRestored
		if retainedNew {
			phase = mediaStackUpgradeFailedNewRetained
		}
		next, _ := mediaStackUpgradeNext(marker, phase)
		if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
			return marker, false, err
		}
		if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
			return next, true, ErrUnavailable
		}
		// Return a recoverable outcome instead of immediately trying another
		// candidate operation after an ambiguous rollback crash.
		return next, true, ErrUnavailable
	}
	// A protected canonical directory that is not the old evidence is valid
	// only while its deterministic predecessor sibling remains an exact safe
	// directory. The normal forward phase consumes the candidate verification
	// itself; avoiding a duplicate candidate doctor here keeps an unchanged
	// runtime-converged rerun idempotent rather than doing the same expensive
	// verification twice.
	if err := verifyMediaStackUpgradeRootTopology(plan, config, canonical); err == nil {
		parent, _, openErr := openMediaStackUpgradeParent(plan, config)
		if openErr != nil {
			return marker, false, openErr
		}
		quarantineErr := mediaStackUpgradeEntryIsDirectory(parent, marker.PredecessorQuarantine, config.publisher.root)
		closeErr := unix.Close(parent)
		if closeErr != nil {
			return marker, false, ErrUnavailable
		}
		if quarantineErr != nil {
			return marker, false, quarantineErr
		}
		return marker, false, nil
	}

	// A builder/activation failure can be interrupted after the verified
	// candidate was renamed to its retained sibling but before the old root is
	// restored.  Only that exact absence/Q/failed topology is resumable.
	if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
		return marker, false, err
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
		return marker, false, err
	}
	retainedNew, err := mediaStackUpgradeFailedNewExists(plan, marker, config)
	if err != nil || !retainedNew {
		return marker, false, err
	}
	if err := restoreMediaStackUpgradeRoots(ctx, plan, current, marker, manifest, config, true); err != nil {
		return marker, false, err
	}
	next, exists, err := loadMediaStackUpgradeMarker(plan, config.publisher)
	if err != nil || !exists {
		if err != nil {
			return marker, false, err
		}
		return marker, false, ErrConflict
	}
	if next.Phase != mediaStackUpgradeFailedNewRetained {
		return marker, false, ErrConflict
	}
	if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
		return next, true, ErrUnavailable
	}
	return next, true, ErrUnavailable
}

func mediaStackUpgradeSiblingPath(plan InitialPlan, name string) string {
	return filepath.Join(filepath.Dir(plan.Authority.Installation.MediaStackRoot), name)
}

func mediaStackUpgradeMediaBinding(record *setup.ReleaseRecord) (mediaStackReleaseBinding, error) {
	if record == nil || record.Revision == "" || record.ManifestSHA256 == "" {
		return mediaStackReleaseBinding{}, ErrConflict
	}
	return mediaStackReleaseBinding{revision: record.Revision, digest: record.ManifestSHA256, schemaMin: record.SchemaMin, schemaMax: record.SchemaMax}, nil
}

func verifyMediaStackUpgradePredecessor(ctx context.Context, plan InitialPlan, record *setup.ReleaseRecord, config mediaStackUpgradeConfig, root string) error {
	// The signed predecessor builder and LibRaw helper are intentionally bound
	// to the canonical /opt root.  Quarantined verification must use the
	// marker-bound static evidence below; never redirect this request.
	if root != plan.Authority.Installation.MediaStackRoot {
		return ErrConflict
	}
	binding, err := mediaStackUpgradeMediaBinding(record)
	if err != nil {
		return err
	}
	inputs, request, err := openVerifiedMediaStackInputsWithPredecessor(ctx, plan, binding, config.media, true)
	if err != nil {
		return err
	}
	defer inputs.close()
	if err := verifyMediaStackUpgradeRootTopology(plan, config, root); err != nil {
		return err
	}
	observation, err := config.media.runner.verify(ctx, request)
	if err != nil || observation != mediaStackExact {
		return ErrConflict
	}
	return qualifyMediaStackIdentity(ctx, root, mediaStackPredecessorIdentity, config.mediaProbe)
}

// verifyMediaStackUpgradeQuarantinedPredecessor is intentionally execution
// free.  Before the marker was persisted the canonical predecessor passed the
// signed v1 builder's fixed-root verifier and full codec qualification.  The
// subsequent same-parent no-replace rename preserves the bound inode/mount;
// this rechecks that immutable identity and receipt bytes without asking the
// fixed-root script or RPATH-bound v1 helpers to run from a sibling path.
func verifyMediaStackUpgradeQuarantinedPredecessor(plan InitialPlan, marker mediaStackUpgradeMarker, config mediaStackUpgradeConfig) error {
	return verifyMediaStackUpgradePredecessorEvidenceAtRoot(plan, marker, config, mediaStackUpgradeSiblingPath(plan, marker.PredecessorQuarantine))
}

func verifyMediaStackUpgradePredecessorEvidenceAtRoot(plan InitialPlan, marker mediaStackUpgradeMarker, config mediaStackUpgradeConfig, root string) error {
	evidence, err := readMediaStackUpgradePredecessorEvidence(plan, config, root)
	if err != nil {
		return err
	}
	if evidence != marker.PredecessorEvidence {
		return ErrConflict
	}
	return nil
}

// verifyMediaStackUpgradeRestoredFailureTopology proves the only retained
// rollback state that can restart predecessor services: canonical is the
// marker-bound old tree, its predecessor sibling is absent, and failed-new
// presence exactly matches the durable failure phase. It deliberately never
// opens or executes the retained failed candidate.
func verifyMediaStackUpgradeRestoredFailureTopology(plan InitialPlan, marker mediaStackUpgradeMarker, config mediaStackUpgradeConfig) error {
	if marker.Phase != mediaStackUpgradeOldRestored && marker.Phase != mediaStackUpgradeFailedNewRetained {
		return ErrConflict
	}
	if err := verifyMediaStackUpgradePredecessorEvidenceAtRoot(plan, marker, config, plan.Authority.Installation.MediaStackRoot); err != nil {
		return err
	}
	parent, _, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return err
	}
	absentErr := verifyMediaStackUpgradeEntryAbsent(parent, marker.PredecessorQuarantine)
	closeErr := unix.Close(parent)
	if absentErr != nil {
		return absentErr
	}
	if closeErr != nil {
		return ErrUnavailable
	}
	retainedNew, err := mediaStackUpgradeFailedNewExists(plan, marker, config)
	if err != nil {
		return err
	}
	if (marker.Phase == mediaStackUpgradeFailedNewRetained) != retainedNew {
		return ErrConflict
	}
	return nil
}

func verifyMediaStackUpgradeCandidate(ctx context.Context, plan InitialPlan, manifest setup.ReleaseManifest, digest string, config mediaStackUpgradeConfig, root string) error {
	if root != plan.Authority.Installation.MediaStackRoot {
		return ErrConflict
	}
	binding := mediaStackReleaseBinding{revision: manifest.Revision, digest: digest, schemaMin: manifest.SchemaMin, schemaMax: manifest.SchemaMax}
	inputs, request, err := openVerifiedMediaStackInputs(ctx, plan, binding, config.media)
	if err != nil {
		return err
	}
	defer inputs.close()
	if err := verifyMediaStackUpgradeRootTopology(plan, config, root); err != nil {
		return err
	}
	observation, err := config.media.runner.verify(ctx, request)
	if err != nil || observation != mediaStackExact {
		return ErrConflict
	}
	return config.media.qualify(ctx, plan)
}

func buildAndVerifyMediaStackUpgradeCandidate(ctx context.Context, plan InitialPlan, manifest setup.ReleaseManifest, digest string, config mediaStackUpgradeConfig) error {
	binding := mediaStackReleaseBinding{revision: manifest.Revision, digest: digest, schemaMin: manifest.SchemaMin, schemaMax: manifest.SchemaMax}
	inputs, request, err := openVerifiedMediaStackInputs(ctx, plan, binding, config.media)
	if err != nil {
		return err
	}
	defer inputs.close()
	if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
		return err
	}
	buildContext, cancel := context.WithTimeout(ctx, config.media.timeout)
	defer cancel()
	result, err := config.media.runner.run(buildContext, request)
	if err != nil || buildContext.Err() != nil || (result != mediaStackBuildCreated && result != mediaStackBuildUnchanged) {
		return ErrUnavailable
	}
	return verifyMediaStackUpgradeCandidate(ctx, plan, manifest, digest, config, plan.Authority.Installation.MediaStackRoot)
}

func openMediaStackUpgradeParent(plan InitialPlan, config mediaStackUpgradeConfig) (int, string, error) {
	root := plan.Authority.Installation.MediaStackRoot
	parent, name, err := openParent(root, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: publishDirectoryMode})
	if err != nil {
		return -1, "", normalizeError(err)
	}
	return parent, name, nil
}

func verifyMediaStackUpgradeRootTopology(plan InitialPlan, config mediaStackUpgradeConfig, root string) error {
	if filepath.Dir(root) != filepath.Dir(plan.Authority.Installation.MediaStackRoot) || filepath.Base(root) == "." || filepath.Base(root) == ".." {
		return ErrConflict
	}
	parent, _, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	name := filepath.Base(root)
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	identity, identityErr := publishIdentityForFD(fd)
	parentIdentity, parentErr := publishIdentityForFD(parent)
	var stat unix.Stat_t
	if identityErr != nil || parentErr != nil || unix.Fstat(fd, &stat) != nil || identity.kind != unix.S_IFDIR || identity.mode != publishDirectoryMode ||
		int(stat.Uid) != config.publisher.root.uid || int(stat.Gid) != config.publisher.root.gid || !identity.mountKnown || !parentIdentity.mountKnown || identity.mountID != parentIdentity.mountID {
		return ErrConflict
	}
	return nil
}

// readMediaStackUpgradePredecessorEvidence is the relocation-safe companion
// to the signed predecessor verifier.  It opens every node descriptor-
// relatively and never executes a file from root: the real v1 builder and its
// helper intentionally reject a sibling root.  The receipt itself was already
// proven by that fixed-root verifier before this evidence becomes durable.
func readMediaStackUpgradePredecessorEvidence(plan InitialPlan, config mediaStackUpgradeConfig, root string) (mediaStackUpgradePredecessorEvidence, error) {
	if err := verifyMediaStackUpgradeRootTopology(plan, config, root); err != nil {
		return mediaStackUpgradePredecessorEvidence{}, err
	}
	parent, _, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return mediaStackUpgradePredecessorEvidence{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	rootFD, err := unix.Openat(parent, filepath.Base(root), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return mediaStackUpgradePredecessorEvidence{}, ErrUnsafe
	}
	defer unix.Close(rootFD) //nolint:errcheck
	rootIdentity, err := publishIdentityForFD(rootFD)
	if err != nil || rootIdentity.kind != unix.S_IFDIR || !rootIdentity.mountKnown {
		return mediaStackUpgradePredecessorEvidence{}, ErrConflict
	}
	if err := verifyMediaStackUpgradeRootEntries(rootFD); err != nil {
		return mediaStackUpgradePredecessorEvidence{}, err
	}
	receiptFD, err := unix.Openat(rootFD, mediaStackUpgradeReceiptName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return mediaStackUpgradePredecessorEvidence{}, ErrUnsafe
	}
	defer unix.Close(receiptFD) //nolint:errcheck
	before, err := publishIdentityForFD(receiptFD)
	var stat unix.Stat_t
	if err != nil || unix.Fstat(receiptFD, &stat) != nil || before.kind != unix.S_IFREG || !before.mountKnown || before.mountID != rootIdentity.mountID ||
		int(stat.Uid) != config.publisher.root.uid || int(stat.Gid) != config.publisher.root.gid || before.mode != publishStateMode || before.size <= 0 || before.size > mediaStackUpgradeReceiptMaxBytes {
		return mediaStackUpgradePredecessorEvidence{}, ErrConflict
	}
	receipt, err := readExactFD(receiptFD, int(before.size))
	after, afterErr := publishIdentityForFD(receiptFD)
	if err != nil || afterErr != nil || !samePublishIdentity(before, after) {
		return mediaStackUpgradePredecessorEvidence{}, ErrConflict
	}
	parsedReceipt, err := parseMediaStackUpgradePredecessorReceipt(receipt)
	if err != nil {
		return mediaStackUpgradePredecessorEvidence{}, err
	}
	inventory, err := mediaStackUpgradePrefixInventory(rootFD, rootIdentity.mountID, config.publisher.root)
	if err != nil || inventory != parsedReceipt.OutputInventorySHA256 {
		return mediaStackUpgradePredecessorEvidence{}, ErrConflict
	}
	sum := sha256.Sum256(receipt)
	return mediaStackUpgradePredecessorEvidence{RootInode: rootIdentity.inode, RootMountID: rootIdentity.mountID, ReceiptSHA256: hex.EncodeToString(sum[:])}, nil
}

func parseMediaStackUpgradePredecessorReceipt(encoded []byte) (mediaStackUpgradeReceipt, error) {
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var receipt mediaStackUpgradeReceipt
	if decoder.Decode(&receipt) != nil || decoder.Decode(&struct{}{}) != io.EOF || receipt.Version != 1 || receipt.Architecture != "amd64" ||
		receipt.Identity != mediaStackPredecessorIdentity || !validMediaStackUpgradeDigest(receipt.OutputInventorySHA256) || receipt.VIPS.Version == "" ||
		receipt.LibJXL.Version == "" || receipt.LibRaw.Version == "" || !validMediaStackUpgradeDigest(receipt.VIPS.SHA256) ||
		!validMediaStackUpgradeDigest(receipt.LibJXL.SHA256) || !validMediaStackUpgradeDigest(receipt.LibRaw.SHA256) || receipt.Build.Jobs != mediaStackBuildJobs ||
		receipt.Build.Modules != "disabled" || receipt.Build.Raw != "libraw_r" || receipt.Build.RPath != "final-prefix" {
		return mediaStackUpgradeReceipt{}, ErrConflict
	}
	return receipt, nil
}

type mediaStackUpgradeInventoryEntry struct {
	path   string
	digest string
}

func mediaStackUpgradePrefixInventory(rootFD int, mountID uint64, expected owner) (string, error) {
	prefixFD, err := unix.Openat(rootFD, "prefix", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", ErrUnsafe
	}
	defer unix.Close(prefixFD) //nolint:errcheck
	entries := make([]mediaStackUpgradeInventoryEntry, 0, 128)
	if err := collectMediaStackUpgradeInventory(prefixFD, "", mountID, expected, &entries); err != nil {
		return "", err
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].path < entries[right].path })
	hash := sha256.New()
	for _, entry := range entries {
		if _, err := io.WriteString(hash, entry.digest+"\x00"+entry.path+"\x00"); err != nil {
			return "", ErrUnavailable
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func collectMediaStackUpgradeInventory(directoryFD int, relative string, mountID uint64, expected owner, collected *[]mediaStackUpgradeInventoryEntry) error {
	identity, err := publishIdentityForFD(directoryFD)
	var stat unix.Stat_t
	if err != nil || unix.Fstat(directoryFD, &stat) != nil || identity.kind != unix.S_IFDIR || !identity.mountKnown || identity.mountID != mountID ||
		identity.mode != publishDirectoryMode || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		return ErrConflict
	}
	readFD, err := unix.Dup(directoryFD)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(readFD), "carlina-media-stack-upgrade-prefix")
	if directory == nil {
		_ = unix.Close(readFD)
		return ErrUnavailable
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return ErrUnavailable
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
			return ErrConflict
		}
		childFD, err := unix.Openat(directoryFD, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return ErrUnsafe
		}
		childIdentity, identityErr := publishIdentityForFD(childFD)
		var childStat unix.Stat_t
		statErr := unix.Fstat(childFD, &childStat)
		if closeErr := unix.Close(childFD); identityErr != nil || statErr != nil || closeErr != nil || !childIdentity.mountKnown || childIdentity.mountID != mountID ||
			int(childStat.Uid) != expected.uid || int(childStat.Gid) != expected.gid {
			return ErrConflict
		}
		path := name
		if relative != "" {
			path = relative + "/" + name
		}
		switch childIdentity.kind {
		case unix.S_IFDIR:
			if childIdentity.mode != publishDirectoryMode {
				return ErrConflict
			}
			childDirectoryFD, err := unix.Openat(directoryFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return ErrUnsafe
			}
			err = collectMediaStackUpgradeInventory(childDirectoryFD, path, mountID, expected, collected)
			closeErr := unix.Close(childDirectoryFD)
			if err != nil || closeErr != nil {
				if err != nil {
					return err
				}
				return ErrUnavailable
			}
		case unix.S_IFREG:
			if childIdentity.mode != 0o644 && childIdentity.mode != 0o755 {
				return ErrConflict
			}
			digest, err := hashMediaStackUpgradeInventoryFile(directoryFD, name, childIdentity)
			if err != nil {
				return err
			}
			*collected = append(*collected, mediaStackUpgradeInventoryEntry{path: path, digest: digest})
		default:
			return ErrConflict
		}
	}
	return nil
}

func hashMediaStackUpgradeInventoryFile(parentFD int, name string, expected publishIdentity) (string, error) {
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	before, err := publishIdentityForFD(fd)
	if err != nil || !samePublishIdentity(before, expected) {
		return "", ErrConflict
	}
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return "", ErrUnavailable
	}
	file := os.NewFile(uintptr(duplicate), "carlina-media-stack-upgrade-inventory-file")
	if file == nil {
		_ = unix.Close(duplicate)
		return "", ErrUnavailable
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	after, afterErr := publishIdentityForFD(fd)
	if copyErr != nil || closeErr != nil || afterErr != nil || !samePublishIdentity(before, after) {
		return "", ErrConflict
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func verifyMediaStackUpgradeRootEntries(rootFD int) error {
	readFD, err := unix.Dup(rootFD)
	if err != nil {
		return ErrUnavailable
	}
	directory := os.NewFile(uintptr(readFD), "carlina-media-stack-upgrade-root")
	if directory == nil {
		_ = unix.Close(readFD)
		return ErrUnavailable
	}
	entries, readErr := directory.ReadDir(3)
	more, moreErr := directory.ReadDir(1)
	closeErr := directory.Close()
	if (readErr != nil && readErr != io.EOF) || (moreErr != nil && moreErr != io.EOF) || closeErr != nil || len(entries) != 2 || len(more) != 0 {
		return ErrConflict
	}
	seenPrefix, seenReceipt := false, false
	for _, entry := range entries {
		switch entry.Name() {
		case "prefix":
			seenPrefix = true
		case mediaStackUpgradeReceiptName:
			seenReceipt = true
		default:
			return ErrConflict
		}
	}
	if !seenPrefix || !seenReceipt {
		return ErrConflict
	}
	return nil
}

func verifyMediaStackUpgradeRootAbsent(plan InitialPlan, config mediaStackUpgradeConfig) error {
	parent, name, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	return verifyMediaStackUpgradeEntryAbsent(parent, name)
}

func verifyMediaStackUpgradeEntryAbsent(parent int, name string) error {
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

func mediaStackUpgradeFailedNewExists(plan InitialPlan, marker mediaStackUpgradeMarker, config mediaStackUpgradeConfig) (bool, error) {
	failed := mediaStackUpgradeSiblingPath(plan, marker.FailedNewQuarantine)
	if err := verifyMediaStackUpgradeRootTopology(plan, config, failed); err == nil {
		return true, nil
	}
	parent, _, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := verifyMediaStackUpgradeEntryAbsent(parent, marker.FailedNewQuarantine); err != nil {
		return false, err
	}
	return false, nil
}

func renameMediaStackUpgradeRoot(plan InitialPlan, config mediaStackUpgradeConfig, from, to string) error {
	if !validMediaStackUpgradeBasename(from) || !validMediaStackUpgradeBasename(to) || from == to {
		return ErrConflict
	}
	parent, _, err := openMediaStackUpgradeParent(plan, config)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := mediaStackUpgradeEntryIsDirectory(parent, from, config.publisher.root); err != nil {
		return err
	}
	if exists, err := mediaStackUpgradeEntryExists(parent, to); err != nil || exists {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	if err := config.publisher.renameNoReplace(parent, from, parent, to); err != nil {
		return ErrUnavailable
	}
	if err := config.publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func mediaStackUpgradeEntryExists(parent int, name string) (bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil {
		return false, ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR {
		return false, ErrConflict
	}
	return true, nil
}

func mediaStackUpgradeEntryIsDirectory(parent int, name string, expected owner) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	identity, identityErr := publishIdentityForFD(fd)
	parentIdentity, parentErr := publishIdentityForFD(parent)
	var stat unix.Stat_t
	if identityErr != nil || parentErr != nil || unix.Fstat(fd, &stat) != nil || identity.kind != unix.S_IFDIR || identity.mode != publishDirectoryMode ||
		int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid || !identity.mountKnown || !parentIdentity.mountKnown || identity.mountID != parentIdentity.mountID {
		return ErrConflict
	}
	return nil
}

func renderMediaStackUpgradeRuntimeFiles(plan InitialPlan, predecessor bool) (RuntimeFiles, error) {
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil || !predecessor {
		return rendered, err
	}
	from := []byte("/prefix/" + runtimecontract.MediaStackIdentity + "/")
	to := []byte("/prefix/" + mediaStackPredecessorIdentity + "/")
	replaced := 0
	for index := range rendered.Units {
		count := bytes.Count(rendered.Units[index].Contents, from)
		replaced += count
		rendered.Units[index].Contents = bytes.ReplaceAll(rendered.Units[index].Contents, from, to)
	}
	if replaced == 0 {
		return RuntimeFiles{}, ErrConflict
	}
	return rendered, nil
}

func verifyMediaStackUpgradeRuntime(plan InitialPlan, config mediaStackUpgradeConfig, predecessor bool) error {
	rendered, err := renderMediaStackUpgradeRuntimeFiles(plan, predecessor)
	if err != nil {
		return err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts {
		parent, err := openRuntimeParent(artifact, config.runtime)
		if err != nil {
			return err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, config.runtime.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil || closeErr != nil || status != RuntimeStatusUnchanged {
			return ErrConflict
		}
	}
	return nil
}

func convergeMediaStackUpgradeRuntime(ctx context.Context, plan InitialPlan, config mediaStackUpgradeConfig, predecessor bool) error {
	rendered, err := renderMediaStackUpgradeRuntimeFiles(plan, predecessor)
	if err != nil {
		return err
	}
	_, err = convergeRenderedRuntimeFilesLocked(ctx, plan, rendered, config.runtime)
	return err
}

func qualifyMediaStackIdentity(ctx context.Context, rootDirectory, identity string, config releaseMediaConfig) error {
	if identity != mediaStackPredecessorIdentity || ctx == nil || ctx.Err() != nil || config.probe == nil || config.headerProbe == nil || config.timeout <= 0 {
		return ErrUnavailable
	}
	root := filepath.Join(rootDirectory, "prefix", identity, "bin")
	probeContext, cancel := context.WithTimeout(ctx, config.timeout)
	defer cancel()
	if !config.headerProbe(probeContext, filepath.Join(root, "carlina-vipsheader")) || probeContext.Err() != nil {
		return ErrUnavailable
	}
	report := config.probe(probeContext, media.DoctorOptions{
		VIPSCommand: filepath.Join(root, "carlina-vips"), LibRawCapabilitiesCommand: filepath.Join(root, "carlina-libraw-capabilities"),
		Timeout: config.timeout, Suite: media.DoctorSuiteQuick,
	})
	if probeContext.Err() != nil || !report.Healthy() {
		return ErrUnavailable
	}
	return nil
}

// rollbackMediaStackUpgrade restores only an exactly verified predecessor. A
// newly published replacement is retained under its deterministic failed-new
// sibling; if that cannot be proven without overwriting evidence, recovery
// stops closed instead of guessing.
func rollbackMediaStackUpgrade(
	ctx context.Context,
	plan InitialPlan,
	current *setup.ReleaseRecord,
	marker mediaStackUpgradeMarker,
	manifest setup.ReleaseManifest,
	config mediaStackUpgradeConfig,
	newMayExist bool,
) error {
	if err := restoreMediaStackUpgradeRoots(ctx, plan, current, marker, manifest, config, newMayExist); err != nil {
		return err
	}
	if err := startInitialBaseline(ctx, plan.Authority.Installation, config.lifecycle); err != nil {
		return ErrUnavailable
	}
	return ErrUnavailable
}

// restoreMediaStackUpgradeRoots is the reversible half of rollback. It leaves
// services stopped so a post-link activation failure can first restore the
// signed release link/state before the predecessor binaries are restarted.
func restoreMediaStackUpgradeRoots(
	ctx context.Context,
	plan InitialPlan,
	current *setup.ReleaseRecord,
	marker mediaStackUpgradeMarker,
	manifest setup.ReleaseManifest,
	config mediaStackUpgradeConfig,
	newMayExist bool,
) error {
	canonical := plan.Authority.Installation.MediaStackRoot
	retainedNew, err := mediaStackUpgradeFailedNewExists(plan, marker, config)
	if err != nil {
		return err
	}
	if newMayExist {
		if err := verifyMediaStackUpgradeCandidate(ctx, plan, manifest, marker.Candidate.Digest, config, canonical); err == nil {
			if retainedNew {
				return ErrConflict
			}
			if err := renameMediaStackUpgradeRoot(plan, config, filepath.Base(canonical), marker.FailedNewQuarantine); err != nil {
				return ErrUnavailable
			}
			retainedNew = true
		} else if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
			return ErrConflict
		}
	}
	if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
		return err
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
		return err
	}
	if err := renameMediaStackUpgradeRoot(plan, config, marker.PredecessorQuarantine, filepath.Base(canonical)); err != nil {
		return err
	}
	if err := verifyMediaStackUpgradePredecessor(ctx, plan, current, config, canonical); err != nil {
		return err
	}
	if err := convergeMediaStackUpgradeRuntime(ctx, plan, config, true); err != nil {
		return err
	}
	phase := mediaStackUpgradeOldRestored
	if retainedNew {
		phase = mediaStackUpgradeFailedNewRetained
	}
	next, _ := mediaStackUpgradeNext(marker, phase)
	if err := persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher); err != nil {
		return err
	}
	return nil
}

// rollbackActivatedMediaStackUpgrade handles only a failed activation whose
// candidate is still prepared/switched/ready. Once acceptance has durably
// cleared the candidate, this helper deliberately leaves the healthy new root
// in place for the marker finalizer instead of attempting an unsafe rollback.
func rollbackActivatedMediaStackUpgrade(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	manifest setup.ReleaseManifest,
	digest string,
	activation releaseActivationConfig,
	upgrade mediaStackUpgradeConfig,
	initializer ReleaseDatabaseInitializer,
) error {
	stateBytes, stateVersion, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, upgrade.publisher)
	if err != nil || state.Current == nil {
		return ErrUnavailable
	}
	marker, exists, err := loadMediaStackUpgradeMarker(plan, upgrade.publisher)
	if err != nil || !exists || !mediaStackUpgradeMarkerMatches(marker, operationID, manifest, digest) {
		return ErrUnavailable
	}
	if state.Candidate == nil {
		// Acceptance may have succeeded while its acknowledgement failed. The
		// next identical update safely executes only finalization.
		return ErrUnavailable
	}
	if state.Candidate.OperationID != operationID || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhasePrepared && state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseForward && state.Candidate.Phase != setup.CandidatePhaseReady) {
		return ErrUnavailable
	}
	if state.Candidate.Phase == setup.CandidatePhaseForward {
		return ErrUnavailable
	}
	policy, policyOK := releaseDatabaseSchemaPolicy(state)
	if !policyOK {
		return ErrUnavailable
	}
	var probe ReleaseDatabaseProbe
	if (state.Candidate.Phase == setup.CandidatePhaseSwitched || state.Candidate.Phase == setup.CandidatePhaseReady) && policy.ForwardAware {
		var ok bool
		probe, ok = initializer.(ReleaseDatabaseProbe)
		if !ok || probe == nil {
			return ErrUnavailable
		}
		observed, probeErr := probeSwitchedReleaseDatabaseLocked(ctx, plan, state, probe, releaseDatabaseConfig{publisher: upgrade.publisher, allowExactMediaStackPredecessor: true})
		if probeErr != nil {
			return ErrUnavailable
		}
		if observed.SchemaVersion > state.Current.SchemaMax {
			if state.Candidate.Phase == setup.CandidatePhaseReady {
				return ErrUnavailable
			}
			_, encoded, successorErr := forwardTransitionSuccessor(state)
			if successorErr != nil {
				return ErrUnavailable
			}
			if _, persistErr := persistTransitionState(ctx, plan.Authority.Installation.ReleaseStateFile, stateBytes, stateVersion, encoded, activation.transition); persistErr != nil {
				return ErrUnavailable
			}
			return ErrUnavailable
		}
		if !policy.AcceptsPredecessorSafeStart(int64(observed.SchemaVersion)) {
			return ErrUnavailable
		}
	}
	if err := restoreMediaStackUpgradeRoots(ctx, plan, state.Current, marker, manifest, upgrade, true); err != nil {
		return ErrUnavailable
	}
	if state.Candidate.Phase == setup.CandidatePhasePrepared {
		if err := startInitialBaseline(ctx, plan.Authority.Installation, upgrade.lifecycle); err != nil {
			return ErrUnavailable
		}
		return ErrUnavailable
	}
	transition := activation.transition
	transition.publisher = upgrade.publisher
	transition.allowExactMediaStackPredecessor = true
	recovery := releaseRecoveryConfig{
		transition: transition,
		lifecycle:  upgrade.lifecycle,
		probe:      probe,
		qualify: func(ctx context.Context, plan InitialPlan) error {
			return qualifyMediaStackIdentity(ctx, plan.Authority.Installation.MediaStackRoot, mediaStackPredecessorIdentity, upgrade.mediaProbe)
		},
		readiness: activation.readiness,
	}
	if _, err := recoverSwitchedReleaseRuntimeLocked(ctx, plan, recovery); err != nil {
		return ErrUnavailable
	}
	return ErrUnavailable
}

// recoverFailedMediaStackUpgradeActivation resumes the other half of an
// activation rollback.  The root/runtime rollback can be durable before the
// old release link and candidate state are recovered; this helper retains the
// single setup lock while it proves the exact failure marker and invokes the
// existing locked release recovery primitive.
func recoverFailedMediaStackUpgradeActivation(
	ctx context.Context,
	plan InitialPlan,
	activation releaseActivationConfig,
	upgrade mediaStackUpgradeConfig,
	probe ReleaseDatabaseProbe,
) (ReleaseTransitionResult, bool, error) {
	if ctx == nil || ctx.Err() != nil || upgrade.publisher.acquireLock == nil {
		return ReleaseTransitionResult{}, false, ErrUnavailable
	}
	lock, err := upgrade.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return ReleaseTransitionResult{}, false, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return recoverFailedMediaStackUpgradeActivationLocked(ctx, plan, activation, upgrade, probe)
}

func recoverFailedMediaStackUpgradeActivationLocked(
	ctx context.Context,
	plan InitialPlan,
	activation releaseActivationConfig,
	upgrade mediaStackUpgradeConfig,
	probe ReleaseDatabaseProbe,
) (ReleaseTransitionResult, bool, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return ReleaseTransitionResult{}, false, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, upgrade.publisher); err != nil {
		return ReleaseTransitionResult{}, false, err
	}
	if err := validateInstalledPublishAuthority(plan, upgrade.publisher); err != nil {
		return ReleaseTransitionResult{}, false, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, upgrade.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, false, err
	}
	marker, exists, err := loadMediaStackUpgradeMarker(plan, upgrade.publisher)
	if err != nil {
		return ReleaseTransitionResult{}, false, err
	}
	if !exists || (marker.Phase != mediaStackUpgradeOldRestored && marker.Phase != mediaStackUpgradeFailedNewRetained) ||
		state.Current == nil || state.Candidate == nil || state.Candidate.Purpose != "" ||
		(state.Candidate.Phase != setup.CandidatePhaseSwitched && state.Candidate.Phase != setup.CandidatePhaseReady) ||
		marker.OperationID != state.Candidate.OperationID || marker.Candidate.Revision != state.Candidate.Revision ||
		marker.Candidate.Digest != state.Candidate.ManifestSHA256 {
		return ReleaseTransitionResult{}, false, nil
	}
	if upgrade.lifecycle == nil || upgrade.media.runner == nil || upgrade.media.qualify == nil || upgrade.mediaProbe.probe == nil ||
		upgrade.mediaProbe.headerProbe == nil || activation.readiness == nil {
		return ReleaseTransitionResult{}, true, ErrUnavailable
	}
	if err := verifyMediaStackUpgradeRestoredFailureTopology(plan, marker, upgrade); err != nil {
		return ReleaseTransitionResult{}, true, err
	}
	if err := verifyMediaStackUpgradePredecessor(ctx, plan, state.Current, upgrade, plan.Authority.Installation.MediaStackRoot); err != nil {
		return ReleaseTransitionResult{}, true, err
	}
	if err := verifyMediaStackUpgradeRuntime(plan, upgrade, true); err != nil {
		return ReleaseTransitionResult{}, true, err
	}
	policy, policyOK := releaseDatabaseSchemaPolicy(state)
	if !policyOK {
		return ReleaseTransitionResult{}, true, ErrUnavailable
	}
	if policy.ForwardAware {
		if probe == nil {
			return ReleaseTransitionResult{}, true, ErrUnavailable
		}
		observed, probeErr := probeSwitchedReleaseDatabaseLocked(ctx, plan, state, probe, releaseDatabaseConfig{publisher: upgrade.publisher, allowExactMediaStackPredecessor: true})
		if probeErr != nil || observed.SchemaVersion > state.Current.SchemaMax || !policy.AcceptsPredecessorSafeStart(int64(observed.SchemaVersion)) {
			return ReleaseTransitionResult{}, true, ErrUnavailable
		}
	}
	transition := activation.transition
	transition.publisher = upgrade.publisher
	transition.allowExactMediaStackPredecessor = true
	if err := validateTransitionInvocation(ctx, plan, transition); err != nil {
		return ReleaseTransitionResult{}, true, err
	}
	recovery := releaseRecoveryConfig{
		transition: transition,
		lifecycle:  upgrade.lifecycle,
		probe:      probe,
		qualify: func(ctx context.Context, plan InitialPlan) error {
			return qualifyMediaStackIdentity(ctx, plan.Authority.Installation.MediaStackRoot, mediaStackPredecessorIdentity, upgrade.mediaProbe)
		},
		readiness: activation.readiness,
	}
	result, err := recoverSwitchedReleaseRuntimeLocked(ctx, plan, recovery)
	return result, true, err
}

// finalizeMediaStackUpgradeLocked closes the recovery evidence only after the
// normal signed-release activation has accepted this exact candidate. The old
// tree remains at its deterministic sibling forever in this slice; no cleanup
// path is hidden behind finalization.
func finalizeMediaStackUpgradeLocked(
	ctx context.Context,
	plan InitialPlan,
	operationID string,
	manifest setup.ReleaseManifest,
	digest string,
	config mediaStackUpgradeConfig,
) error {
	if err := validateMediaStackUpgradeInvocation(ctx, plan, operationID, manifest, digest, config); err != nil {
		return err
	}
	marker, exists, err := loadMediaStackUpgradeMarker(plan, config.publisher)
	if err != nil || !exists || !mediaStackUpgradeMarkerMatches(marker, operationID, manifest, digest) {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	if marker.Phase == mediaStackUpgradeRetainedOld {
		return nil
	}
	if marker.Phase != mediaStackUpgradeRuntimeConverged {
		return ErrConflict
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil || state.Candidate != nil || state.Current == nil || !publishRecordMatches(state.Current, manifest, digest) || state.Previous == nil {
		return ErrConflict
	}
	if err := verifyMediaStackUpgradeCandidate(ctx, plan, manifest, digest, config, plan.Authority.Installation.MediaStackRoot); err != nil {
		return err
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(plan, marker, config); err != nil {
		return err
	}
	if err := verifyMediaStackUpgradeRuntime(plan, config, false); err != nil {
		return err
	}
	next, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeRetainedOld)
	return persistMediaStackUpgradeMarker(ctx, plan, &marker, next, config.publisher)
}

// loadExactMediaStackUpgradeCandidateManifest reloads only the exact sealed
// candidate named by protected state. It accepts neither a caller path nor a
// marker-provided manifest and is used solely to finalize target-free forward
// recovery after the candidate has been accepted.
func loadExactMediaStackUpgradeCandidateManifest(
	ctx context.Context,
	plan InitialPlan,
	candidate *setup.CandidateRelease,
	publisher releasePublisherConfig,
) (setup.ReleaseManifest, string, error) {
	if candidate == nil || verifyTransitionRelease(ctx, plan, transitionCandidateBinding(candidate), releaseTransitionConfig{publisher: publisher, allowExactMediaStackPredecessor: true}) != nil {
		return setup.ReleaseManifest{}, "", ErrUnavailable
	}
	source, err := openPublishSourceRoot(filepath.Join(plan.Authority.Installation.ReleaseRoot, candidate.Revision))
	if err != nil {
		return setup.ReleaseManifest{}, "", ErrUnavailable
	}
	defer unix.Close(source.fd) //nolint:errcheck
	_, _, manifest, err := readPublishEnvelope(ctx, source)
	if err != nil {
		return setup.ReleaseManifest{}, "", ErrUnavailable
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != candidate.Revision || digest != candidate.ManifestSHA256 || manifest.SchemaMin != candidate.SchemaMin || manifest.SchemaMax != candidate.SchemaMax {
		return setup.ReleaseManifest{}, "", ErrUnavailable
	}
	return manifest, digest, nil
}
