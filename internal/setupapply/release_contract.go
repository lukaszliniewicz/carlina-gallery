package setupapply

import (
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// mediaStackPredecessorIdentity is deliberately not a second supported
// runtime contract. It names the one previously shipped stack which the
// authenticated deep-zoom release can replace through the tightly-scoped
// setup-update migration. Every normal release admission continues to require
// runtimecontract.MediaStackIdentity.
const mediaStackPredecessorIdentity = "vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-v1"

// ValidateReleaseRuntimePayloadManifest validates the distributable signed
// release surface. Runtime environment/unit bytes are intentionally not
// release payload: the exact signed runtime contract makes each host render
// them from its own sealed installation authority.
func ValidateReleaseRuntimePayloadManifest(plan InitialPlan, manifest setup.ReleaseManifest) error {
	if err := validateRuntimePlan(plan); err != nil {
		return err
	}
	// Candidate reservation must not accept sealed authority that this same
	// release can never render locally (for example, a systemd-unsafe path).
	// RenderRuntimeFiles is pure and revalidates the complete InitialPlan.
	if _, err := RenderRuntimeFiles(plan); err != nil {
		return ErrInvalidInput
	}
	if _, err := setup.MarshalReleaseManifest(manifest); err != nil {
		return ErrInvalidInput
	}
	if manifest.MediaStackIdentity != runtimecontract.MediaStackIdentity {
		return ErrInvalidInput
	}
	return nil
}

// validateExactMediaStackPredecessorPayload is intentionally private and may
// be called only by the candidate-aware media-stack migration. It validates
// all normal sealed-plan and signed-payload properties, but accepts exactly
// the one historical identity that migration can prove and retain. It must
// never be used for source admission, release publication, repair, restore,
// or ordinary transition verification.
func validateExactMediaStackPredecessorPayload(plan InitialPlan, manifest setup.ReleaseManifest) error {
	if err := validateRuntimePlan(plan); err != nil {
		return err
	}
	if _, err := RenderRuntimeFiles(plan); err != nil {
		return ErrInvalidInput
	}
	if _, err := setup.MarshalReleaseManifest(manifest); err != nil {
		return ErrInvalidInput
	}
	if manifest.MediaStackIdentity != mediaStackPredecessorIdentity {
		return ErrInvalidInput
	}
	return nil
}
