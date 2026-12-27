package setupapply

import "context"

// KeyMaterialResult is the closed, redacted result of converging the two
// initial credential-key files. It deliberately has no paths, key IDs, or
// material-derived values.
type KeyMaterialResult struct {
	ActiveKey        Status
	PreviousManifest Status
}

// ConvergeKeyMaterial establishes the active credential key and empty
// previous-key manifest from a sealed initial plan. Setup composition calls it
// only after immutable authority and the exact nc-gallery account have been
// established. It neither creates accounts nor configures any runtime
// environment, database, release, or credential authority.
func ConvergeKeyMaterial(ctx context.Context, plan InitialPlan) (KeyMaterialResult, error) {
	return convergeKeyMaterial(ctx, plan)
}
