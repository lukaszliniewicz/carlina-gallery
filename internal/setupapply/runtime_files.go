package setupapply

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

// Compatibility aliases keep the setupapply pure rendering API stable while
// the cycle-free runtimecontract package owns the actual runtime wire format.
const (
	runtimeEnvironmentName      = runtimecontract.EnvironmentFileName
	runtimeAPIUnitName          = runtimecontract.APIUnitName
	runtimeSourceWorkerUnitName = runtimecontract.SourceWorkerUnitName
	runtimeMediaWorkerUnitName  = runtimecontract.MediaWorkerUnitName
	runtimeCredentialUnitName   = runtimecontract.CredentialWorkerUnitName
)

var runtimeUnitNames = runtimecontract.UnitNames()

// RuntimeStatus is the closed result of one deterministic runtime artifact.
// It deliberately carries no path, content, or host error details.
type RuntimeStatus string

const (
	RuntimeStatusCreated   RuntimeStatus = "created"
	RuntimeStatusUpdated   RuntimeStatus = "updated"
	RuntimeStatusUnchanged RuntimeStatus = "unchanged"
)

// RuntimeUnit and RuntimeFiles remain aliases for callers of setupapply.
type RuntimeUnit = runtimecontract.Unit
type RuntimeFiles = runtimecontract.Files

// RuntimeFilesResult exposes only fixed artifact outcomes. It contains no
// filesystem path, rendered bytes, systemd output, or operating-system error.
type RuntimeFilesResult struct {
	Environment         RuntimeStatus
	APIUnit             RuntimeStatus
	SourceWorkerUnit    RuntimeStatus
	MediaWorkerUnit     RuntimeStatus
	CredentialUnit      RuntimeStatus
	ModelUnit           RuntimeStatus
	EmbeddingWorkerUnit RuntimeStatus
}

// RenderRuntimeFiles preserves the setupapply compatibility surface while
// requiring a complete sealed InitialPlan before delegating the deterministic
// document-only projection to runtimecontract.
func RenderRuntimeFiles(plan InitialPlan) (RuntimeFiles, error) {
	if err := validateRuntimePlan(plan); err != nil {
		return RuntimeFiles{}, err
	}
	rendered, err := runtimecontract.Render(plan.Authority.Installation)
	if err != nil {
		return RuntimeFiles{}, ErrInvalidInput
	}
	return rendered, nil
}

func validateRuntimePlan(plan InitialPlan) error {
	if _, err := canonicalTargets(plan.Authority, installationAuthorityPath); err != nil {
		return ErrInvalidInput
	}
	return nil
}

// ConvergeRuntimeFiles durably writes the deterministic environment and four
// unit files. It uses the existing setup lock, but intentionally does not run
// systemd-analyze, daemon-reload, enable, or start because the release/current
// executable is not part of this installation stage.
func ConvergeRuntimeFiles(ctx context.Context, plan InitialPlan) (RuntimeFilesResult, error) {
	return convergeRuntimeFiles(ctx, plan)
}

// runtimeOrigins remains a private compatibility wrapper for focused legacy
// setupapply tests. The pure contract package owns the actual origin policy.
func runtimeOrigins(listenOrigin, publicOrigin string) (string, string, bool, error) {
	return runtimecontract.RuntimeOrigins(listenOrigin, publicOrigin)
}
