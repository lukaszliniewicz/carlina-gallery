package setupapply

import (
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// InitialReleaseAdmissionStatus is the closed result of inspecting one
// unpacked release before initial setup has created any authority or lock.
// It deliberately carries no bundle path, revision, digest, key ID, or host
// observation: admission is only a gate for a later coordinator.
type InitialReleaseAdmissionStatus string

const (
	InitialReleaseAdmissionStatusAdmitted InitialReleaseAdmissionStatus = "admitted"

	// initialAdmissionPlaceholderReleaseTrustKeyID is used only to run the
	// pure InitialOptions sealing validation before a candidate manifest is
	// opened. It is never returned, persisted, or used for verification: the
	// authenticated manifest key is the only key that may enter the final plan.
	initialAdmissionPlaceholderReleaseTrustKeyID = "initial-admission-placeholder"
)

// InitialReleaseAdmissionResult reports only that the supplied local release
// passed every read-only admission check. It does not publish a release,
// reserve state, acquire the setup lock, or mutate the host.
type InitialReleaseAdmissionResult struct {
	Status InitialReleaseAdmissionStatus
}

var (
	// ErrReleaseTrustUnavailable means the closed production release trust map
	// has no usable authority. This is intentionally distinct from an invalid
	// bundle: callers must not reinterpret an unavailable configured trust map as a
	// development-mode acceptance.
	ErrReleaseTrustUnavailable = errors.New("release trust is unavailable")

	// ErrInitialApplyUnavailable is the stable result for the public command
	// while the mutation coordinator has not been composed. In particular it
	// must not be treated as a partially applied installation.
	ErrInitialApplyUnavailable = errors.New("initial setup apply is unavailable")
)

// AdmitInitialRelease performs the read-only first-install release gate with
// the closed committed trust map. It has one disposable development public key
// rather than a production signing/HSM ceremony; it still rejects any bundle
// whose manifest key is not in that fixed map.
func AdmitInitialRelease(ctx context.Context, plan InitialPlan, releaseDirectory string) (InitialReleaseAdmissionResult, error) {
	return admitInitialReleaseWithTrust(ctx, plan, releaseDirectory, releasetrust.OfficialPublicKeys())
}

// BuildInitialPlanFromAdmittedRelease verifies one local signed release using
// the closed production trust map, then derives the plan's pinned release key
// ID exclusively from that verified manifest. Callers must leave
// InitialOptions.ReleaseTrustKeyID empty: first-install operators cannot
// choose or override release trust. The returned plan is still only in-memory;
// this function acquires no lock and performs no mutation.
func BuildInitialPlanFromAdmittedRelease(
	ctx context.Context,
	options InitialOptions,
	releaseDirectory string,
) (InitialPlan, InitialReleaseAdmissionResult, error) {
	return buildInitialPlanFromAdmittedReleaseWithTrust(ctx, options, releaseDirectory, releasetrust.OfficialPublicKeys())
}

// InitialReleaseTrustAvailable reports whether the closed production verifier
// set contains at least one official key. It exposes no key IDs or key
// material, and does not let a caller select release trust.
func InitialReleaseTrustAvailable() bool {
	return len(releasetrust.OfficialPublicKeys()) != 0
}

// admitInitialReleaseWithTrust is the narrow package-internal test seam for
// ephemeral verification keys. It is intentionally not exported: public setup
// callers never provide a key, key ID, certificate, URL, or trust override.
// Key selection remains the sealed installation document's ReleaseTrustKeyID;
// the supplied map merely represents the closed verifier set used in a test.
func admitInitialReleaseWithTrust(
	ctx context.Context,
	plan InitialPlan,
	releaseDirectory string,
	trustKeys map[string]ed25519.PublicKey,
) (InitialReleaseAdmissionResult, error) {
	if len(trustKeys) == 0 {
		return InitialReleaseAdmissionResult{}, ErrReleaseTrustUnavailable
	}
	if ctx == nil || ctx.Err() != nil {
		return InitialReleaseAdmissionResult{}, ErrUnavailable
	}
	if err := ValidateInitialReleaseDirectory(plan, releaseDirectory); err != nil {
		return InitialReleaseAdmissionResult{}, err
	}
	return admitInitialReleasePlatform(ctx, plan, releaseDirectory, plan.Authority.Installation.ReleaseTrustKeyID, cloneReleaseTrust(trustKeys))
}

// buildInitialPlanFromAdmittedReleaseWithTrust is the package-internal
// ephemeral-trust seam for tests. It intentionally takes InitialOptions rather
// than a prebuilt plan so the manifest's verified key ID, rather than an
// operator value, becomes the sealed authority selection.
func buildInitialPlanFromAdmittedReleaseWithTrust(
	ctx context.Context,
	options InitialOptions,
	releaseDirectory string,
	trustKeys map[string]ed25519.PublicKey,
) (InitialPlan, InitialReleaseAdmissionResult, error) {
	return buildInitialPlanFromAdmittedReleaseWithTrustAndAdmission(ctx, options, releaseDirectory, trustKeys, buildInitialPlanFromAdmittedReleasePlatform)
}

// initialReleaseAdmissionBuilder is the final, platform-specific read-only
// step after generic options and target preflight. It exists solely as an
// internal test seam: it does not expose trust or source-opening control to a
// public caller.
type initialReleaseAdmissionBuilder func(context.Context, InitialOptions, string, map[string]ed25519.PublicKey) (InitialPlan, InitialReleaseAdmissionResult, error)

func buildInitialPlanFromAdmittedReleaseWithTrustAndAdmission(
	ctx context.Context,
	options InitialOptions,
	releaseDirectory string,
	trustKeys map[string]ed25519.PublicKey,
	admit initialReleaseAdmissionBuilder,
) (InitialPlan, InitialReleaseAdmissionResult, error) {
	// Keep the closed production trust result ahead of all caller-controlled
	// validation. In particular, an empty configured map must never turn a
	// malformed request into an apparent development-mode trust decision.
	if len(trustKeys) == 0 {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrReleaseTrustUnavailable
	}
	if ctx == nil || ctx.Err() != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrUnavailable
	}
	if err := ValidateInitialAdmissionOptions(options, releaseDirectory); err != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, err
	}
	if admit == nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrUnavailable
	}
	return admit(ctx, options, releaseDirectory, cloneReleaseTrust(trustKeys))
}

// ValidateInitialAdmissionOptions performs the pure, non-secret initial-plan
// and source-target separation checks without reading the candidate directory
// or selecting release trust. The public command uses it only after observing
// that official trust is configured; BuildInitialPlanFromAdmittedRelease
// repeats it as its final defense before platform admission. The placeholder
// key is discarded immediately; the platform builder rebuilds the exact plan
// only after authenticating the manifest key ID.
func ValidateInitialAdmissionOptions(options InitialOptions, releaseDirectory string) error {
	if options.ReleaseTrustKeyID != "" {
		return ErrInvalidInput
	}
	options.ReleaseTrustKeyID = initialAdmissionPlaceholderReleaseTrustKeyID
	plan, err := BuildInitialPlan(options)
	if err != nil {
		return ErrInvalidInput
	}
	return ValidateInitialReleaseDirectory(plan, releaseDirectory)
}

// ValidateInitialReleaseDirectory checks the non-secret explicit candidate
// directory without opening it. A candidate cannot overlap any target which
// initial setup may later create or manage. Admission and the command parser
// both repeat this through their respective plan-preflight boundaries.
func ValidateInitialReleaseDirectory(plan InitialPlan, releaseDirectory string) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if !validInitialAdmissionReleaseDirectory(releaseDirectory, plan.Authority.Installation) {
		return ErrInvalidInput
	}
	return nil
}
func validInitialAdmissionReleaseDirectory(releaseDirectory string, document setup.InstallationDocument) bool {
	if !validInitialAdmissionReleaseDirectoryText(releaseDirectory) {
		return false
	}
	// A source bundle is deliberately separate from all current and future
	// setup-owned locations. The later publisher repeats its narrower release
	// layout check before it takes a lock or creates anything.
	protected := []string{
		document.ReleaseRoot,
		document.ReleaseStateFile,
		document.CurrentReleaseLink,
		document.DataRoot,
		document.ManagedOriginalsRoot,
		document.DerivativesRoot,
		document.StagingRoot,
		document.QuarantineRoot,
		document.BackupRoot,
		document.LocalRootManifestFile,
		document.ActiveKeyFile,
		document.PreviousKeyManifestFile,
		document.EnvironmentFile,
		document.UnitDirectory,
		document.MediaStackRoot,
		document.RecoveryDirectory,
		initialConfigurationDir,
		installationAuthorityPath,
		filepath.Dir(setupLockPath),
		setupLockPath,
	}
	for _, protectedPath := range protected {
		if protectedPath == "" || lexicalPublishOverlap(releaseDirectory, protectedPath) {
			return false
		}
	}
	return true
}

func validInitialAdmissionReleaseDirectoryText(releaseDirectory string) bool {
	return filepath.IsAbs(releaseDirectory) && filepath.Clean(releaseDirectory) == releaseDirectory && releaseDirectory != "/"
}

// lexicalPublishOverlap is deliberately lexical: this gate runs before any
// source path is opened. Linux descriptor traversal later proves the actual
// object graph without following links.
func lexicalPublishOverlap(first, second string) bool {
	return first == second || strings.HasPrefix(first, second+"/") || strings.HasPrefix(second, first+"/")
}

func cloneReleaseTrust(keys map[string]ed25519.PublicKey) map[string]ed25519.PublicKey {
	copy := make(map[string]ed25519.PublicKey, len(keys))
	for id, key := range keys {
		copy[id] = append(ed25519.PublicKey(nil), key...)
	}
	return copy
}
