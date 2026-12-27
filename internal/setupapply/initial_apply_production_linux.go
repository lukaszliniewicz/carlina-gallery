//go:build linux

package setupapply

import (
	"context"
	"os"
)

// applyInitialProduction binds the existing fixed Linux primitives to the one
// public coordinator entry point. The child interfaces are the only external
// process bridges; every filesystem, trust, lock, lifecycle, readiness, media,
// and operation choice remains the sealed production contract.
func applyInitialProduction(
	ctx context.Context,
	plan InitialPlan,
	sourceDirectory string,
	initializer ReleaseDatabaseInitializer,
	issuer BootstrapProofIssuer,
) (InitialApplyResult, error) {
	if initializer == nil || issuer == nil {
		return newInitialApplyResult(), ErrUnavailable
	}
	// The public entry repeats the admission directory separation guard before
	// any host/source observation. The CLI already performs it before admission,
	// but internal callers must not turn this entry into a path-overlap bypass.
	if err := ValidateInitialReleaseDirectory(plan, sourceDirectory); err != nil {
		return newInitialApplyResult(), err
	}
	if os.Geteuid() != 0 {
		return newInitialApplyResult(), ErrUnavailable
	}
	config := initialApplyLockedPrimitives(
		NewInitialHostPreflight(),
		productionApplyConfig(),
		productionConvergeConfig(),
		productionKeyMaterialConfig(),
		productionPostgresConfig(),
		productionRuntimeFilesConfig(),
		productionReleasePublisherConfig(),
		productionMediaStackConfig(),
		productionReleaseActivationConfig(),
		productionBootstrapProofConfig(),
		initializer,
		issuer,
	)
	return initialApplyWithConfig(ctx, plan, sourceDirectory, config)
}
