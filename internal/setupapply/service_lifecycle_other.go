//go:build !linux

package setupapply

import (
	"context"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type unsupportedInitialBaselineServiceLifecycle struct{}

func newInitialBaselineServiceLifecycleController() InitialBaselineServiceLifecycle {
	return unsupportedInitialBaselineServiceLifecycle{}
}

func (unsupportedInitialBaselineServiceLifecycle) StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return InitialBaselineServiceLifecycleResult{}, ErrUnsupported
}

func (unsupportedInitialBaselineServiceLifecycle) DisableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return InitialBaselineServiceLifecycleResult{}, ErrUnsupported
}

func (unsupportedInitialBaselineServiceLifecycle) DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return InitialBaselineServiceLifecycleResult{}, ErrUnsupported
}

func (unsupportedInitialBaselineServiceLifecycle) EnableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return InitialBaselineServiceLifecycleResult{}, ErrUnsupported
}

func (unsupportedInitialBaselineServiceLifecycle) StartInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return InitialBaselineServiceLifecycleResult{}, ErrUnsupported
}
