package setupapply

import (
	"context"
)

// HostResult is the closed, redacted result of converging the one service
// identity and six data directories required by the sealed initial plan. It
// deliberately contains neither paths nor account identifiers beyond the
// fixed package contract.
type HostResult struct {
	Group            Status
	User             Status
	DataRoot         Status
	ManagedOriginals Status
	Derivatives      Status
	Staging          Status
	Quarantine       Status
	Backups          Status
}

// ConvergeIdentityAndData establishes the fixed nc-gallery service identity
// and the sealed plan's data-root layout. Setup composition must call it only
// after immutable authority genesis and a read-only setupcheck preflight; a
// later composition also runs setupcheck again to qualify mounts, filesystems,
// and protected-path topology. This function intentionally does not make any
// of those claims itself.
func ConvergeIdentityAndData(ctx context.Context, plan InitialPlan) (HostResult, error) {
	return convergeIdentityAndData(ctx, plan)
}
