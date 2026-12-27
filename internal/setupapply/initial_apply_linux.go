//go:build linux

package setupapply

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// selectInitialApplyOperationLocked derives the coordinator operation only
// while the caller holds the common setup lock. It uses the protected release
// state helper rather than loose path reads: an exact durable candidate is
// resumed, an exact accepted current is recognized as complete, and any other
// state/source pairing conflicts. A fresh UUIDv4 is drawn from crypto/rand
// only in the no-record state.
func selectInitialApplyOperationLocked(ctx context.Context, plan InitialPlan, bundle preparedPublishBundle, publisher releasePublisherConfig) (string, initialApplyReleaseProgress, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return "", 0, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return "", 0, err
	}
	if err := validateInitialApplyResumeState(state, bundle.manifest, bundle.digest); err != nil {
		return "", 0, err
	}
	if state.Candidate != nil {
		if initialApplyCandidateMatches(state.Candidate, bundle.manifest, bundle.digest) {
			switch state.Candidate.Phase {
			case setup.CandidatePhasePrepared:
				return state.Candidate.OperationID, initialApplyReleaseNeedsPublish, nil
			case setup.CandidatePhaseSwitched, setup.CandidatePhaseReady:
				return state.Candidate.OperationID, initialApplyReleaseNeedsActivation, nil
			default:
				return "", 0, ErrConflict
			}
		}
		return "", 0, ErrConflict
	}
	if state.Current != nil {
		if publishRecordMatches(state.Current, bundle.manifest, bundle.digest) {
			return state.Current.OperationID, initialApplyReleaseAccepted, nil
		}
		return "", 0, ErrConflict
	}
	operationID, err := newInitialApplyOperationID(rand.Reader)
	if err != nil {
		return "", 0, ErrUnavailable
	}
	return operationID, initialApplyReleaseNeedsPublish, nil
}

func initialApplyCandidateMatches(candidate *setup.CandidateRelease, manifest setup.ReleaseManifest, digest string) bool {
	return candidate != nil && candidate.Purpose == "" && candidate.Revision == manifest.Revision && candidate.ManifestSHA256 == digest &&
		candidate.SchemaMin == manifest.SchemaMin && candidate.SchemaMax == manifest.SchemaMax
}

// convergeInitialApplyAuthorityLocked is the coordinator-only authority
// converger. Standalone Apply remains a strict generation-zero writer: once
// release state advances, this helper first proves the two immutable records
// and then reads the live protected state rather than replaying the plan's
// generation-zero bytes. The caller already owns the one common setup lock.
func convergeInitialApplyAuthorityLocked(
	ctx context.Context,
	plan InitialPlan,
	bundle preparedPublishBundle,
	authority applyConfig,
	publisher releasePublisherConfig,
) (Result, error) {
	targets, err := validateApplyInvocation(ctx, plan.Authority, authority)
	if err != nil {
		return Result{}, err
	}
	if err := validatePublishInvocation(ctx, plan, publisher); err != nil {
		return Result{}, err
	}
	if authority.installationPath != publisher.installation || authority.lockPath != publisher.lockPath || authority.anchor != publisher.anchor || authority.owner != publisher.root ||
		bundle.source.fd < 0 || bundle.digest == "" || !validPublishManifestBounds(bundle.manifest) {
		return Result{}, ErrInvalidInput
	}

	installationExists, err := inspectTarget(targets[0], authority)
	if err != nil {
		return Result{}, err
	}
	if installationExists {
		if err := rejectIncompleteDefaultUninstallLocked(plan, publisher); err != nil {
			return Result{}, err
		}
	}
	localRootsExist, err := inspectTarget(targets[2], authority)
	if err != nil {
		return Result{}, err
	}
	_, releaseStateErr := inspectTarget(targets[1], authority)
	if releaseStateErr == nil {
		// An absent or exact generation-zero state is the only point where the
		// strict standalone genesis writer may be reused. It retains its
		// all-target preflight and partial-initial-write recovery semantics.
		return applyWithConfigLocked(ctx, plan.Authority, authority)
	}
	if !errors.Is(releaseStateErr, ErrConflict) {
		return Result{}, releaseStateErr
	}
	if !installationExists || !localRootsExist {
		return Result{}, ErrConflict
	}
	if err := validateInstalledPublishAuthority(plan, publisher); err != nil {
		return Result{}, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, publisher)
	if err != nil {
		return Result{}, err
	}
	if err := validateInitialApplyResumeState(state, bundle.manifest, bundle.digest); err != nil {
		return Result{}, err
	}
	return Result{Installation: StatusUnchanged, ReleaseState: StatusUnchanged, LocalRoots: StatusUnchanged}, nil
}

// validateInitialApplyResumeState accepts only the small set of durable states
// that one initial plan and its already-admitted source can continue. The
// parser has already verified the sealed digest, operation identifiers, and
// timestamps; this adds the exact manifest identity binding needed before the
// coordinator can move on to host mutation.
func validateInitialApplyResumeState(state setup.ReleaseState, manifest setup.ReleaseManifest, digest string) error {
	if state.Generation == 0 {
		if state.Current == nil && state.Previous == nil && state.Candidate == nil {
			return nil
		}
		return ErrConflict
	}
	if state.Candidate != nil {
		// The first-install candidate evolves from a generation-zero state, so
		// it cannot inherit a current/previous release. Accepting an exact
		// candidate beside some other current release would turn this narrow
		// resume path into an update/rollback adoption mechanism.
		if state.Current != nil || state.Previous != nil || !initialApplyCandidateMatches(state.Candidate, manifest, digest) {
			return ErrConflict
		}
		switch state.Candidate.Phase {
		case setup.CandidatePhasePrepared, setup.CandidatePhaseSwitched, setup.CandidatePhaseReady:
			return nil
		default:
			return ErrConflict
		}
	}
	if state.Current != nil && state.Previous == nil && publishRecordMatches(state.Current, manifest, digest) {
		return nil
	}
	return ErrConflict
}

func newInitialApplyOperationID(reader io.Reader) (string, error) {
	var bytes [16]byte
	if _, err := io.ReadFull(reader, bytes[:]); err != nil {
		return "", err
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(bytes[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}

// initialApplyLockedPrimitives adapts the already-reviewed fixed Linux
// configurations into ApplyInitial's internal coordinator. It remains private
// so callers cannot supply filesystem, trust, command, lifecycle, or
// operation-ID policy.
func initialApplyLockedPrimitives(
	preflight InitialHostPreflight,
	authority applyConfig,
	identity convergeConfig,
	key keyMaterialConfig,
	postgres postgresConfig,
	runtime runtimeFilesConfig,
	publisher releasePublisherConfig,
	media mediaStackConfig,
	activation releaseActivationConfig,
	bootstrap bootstrapProofConfig,
	initializer ReleaseDatabaseInitializer,
	issuer BootstrapProofIssuer,
) initialApplyConfig {
	media.publisher = publisher
	activation.publisher = publisher
	activation.transition.publisher = publisher
	activation.database.publisher = publisher
	bootstrap.publisher = publisher
	return initialApplyConfig{
		preflight: preflight,
		prepareSource: func(ctx context.Context, plan InitialPlan, sourceDirectory string) (initialApplySource, error) {
			bundle, err := preparePublishSignedRelease(ctx, plan, sourceDirectory, publisher)
			if err != nil {
				return initialApplySource{}, err
			}
			return initialApplySource{opaque: bundle, close: bundle.close}, nil
		},
		acquireLock: func(ctx context.Context) (initialApplyLock, error) {
			return publisher.acquireLock(ctx)
		},
		selectOperation: func(ctx context.Context, plan InitialPlan, source initialApplySource) (string, initialApplyReleaseProgress, error) {
			bundle, ok := source.opaque.(preparedPublishBundle)
			if !ok {
				return "", 0, ErrUnavailable
			}
			return selectInitialApplyOperationLocked(ctx, plan, bundle, publisher)
		},
		persistAuthority: func(ctx context.Context, plan InitialPlan, source initialApplySource) error {
			bundle, ok := source.opaque.(preparedPublishBundle)
			if !ok {
				return ErrUnavailable
			}
			_, err := convergeInitialApplyAuthorityLocked(ctx, plan, bundle, authority, publisher)
			return err
		},
		convergeIdentity: func(ctx context.Context, plan InitialPlan) error {
			_, err := convergeIdentityAndDataWithConfig(ctx, plan, identity)
			return err
		},
		convergeKey: func(ctx context.Context, plan InitialPlan) error {
			_, err := convergeKeyMaterialWithConfig(ctx, plan, key)
			return err
		},
		convergePostgres: func(ctx context.Context, plan InitialPlan) error {
			_, err := convergePostgreSQLWithConfig(ctx, plan, postgres)
			return err
		},
		convergeRuntime: func(ctx context.Context, plan InitialPlan) error {
			_, err := convergeRuntimeFilesLocked(ctx, plan, runtime)
			return err
		},
		publishRelease: func(ctx context.Context, plan InitialPlan, operationID string, source initialApplySource) error {
			bundle, ok := source.opaque.(preparedPublishBundle)
			if !ok {
				return ErrUnavailable
			}
			_, err := publishSignedReleaseLocked(ctx, plan, operationID, publisher, bundle)
			return err
		},
		convergeLocalAI: installManagedCPU,
		verifyLocalAI:   cpuinstall.Verify,
		convergeMedia: func(ctx context.Context, plan InitialPlan, operationID string) error {
			_, err := convergeReleaseMediaStackLocked(ctx, plan, operationID, mediaStackTargetPrepared, media)
			return err
		},
		activate: func(ctx context.Context, plan InitialPlan, operationID string) error {
			transition, database, err := validateReleaseActivationInvocation(ctx, plan, operationID, initializer, activation)
			if err != nil {
				return err
			}
			_, err = activateInitialCandidateLocked(ctx, plan, operationID, initializer, activation, transition, database)
			return err
		},
		provisionProof: func(ctx context.Context, plan InitialPlan, operationID string) (BootstrapProofResult, error) {
			if err := validateBootstrapProofInvocation(ctx, plan, operationID, issuer, bootstrap); err != nil {
				return BootstrapProofResult{}, err
			}
			return provisionBootstrapProofLocked(ctx, plan, operationID, issuer, bootstrap)
		},
	}
}
