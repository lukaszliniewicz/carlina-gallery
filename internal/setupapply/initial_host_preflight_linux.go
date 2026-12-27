//go:build linux

package setupapply

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type initialHostInspection interface {
	InspectInitialHost(context.Context, setup.InstallationDocument) setupcheck.InitialHostPreflightStatus
}

type linuxInitialHostPreflight struct{ inspector initialHostInspection }

// NewInitialHostPreflight constructs the fixed read-only Linux/WSL host
// qualification adapter. It is not wired into the public command yet: the
// coordinator still lacks its other production child bridges.
func NewInitialHostPreflight() InitialHostPreflight {
	return linuxInitialHostPreflight{inspector: setupcheck.NewInitialHostInspector()}
}

func (preflight linuxInitialHostPreflight) PreflightInitialHost(ctx context.Context, plan InitialPlan) error {
	if preflight.inspector == nil {
		return ErrUnavailable
	}
	switch preflight.inspector.InspectInitialHost(ctx, plan.Authority.Installation) {
	case setupcheck.InitialHostPreflightPass:
		return nil
	case setupcheck.InitialHostPreflightUnsupported:
		return ErrUnsupported
	case setupcheck.InitialHostPreflightUnsafe:
		return ErrUnsafe
	case setupcheck.InitialHostPreflightConflict:
		return ErrConflict
	default:
		return ErrUnavailable
	}
}
