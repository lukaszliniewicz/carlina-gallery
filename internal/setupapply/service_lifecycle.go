package setupapply

import (
	"context"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// InitialBaselineServiceLifecycleStatus is the closed outcome of one fixed
// initial-profile systemd action. It deliberately carries no unit name,
// command output, path, or operating-system error.
type InitialBaselineServiceLifecycleStatus string

const (
	InitialBaselineServiceLifecycleStatusCompleted InitialBaselineServiceLifecycleStatus = "completed"
)

// InitialBaselineServiceLifecycleResult is the redacted result of one fixed
// initial-profile systemd action.
type InitialBaselineServiceLifecycleResult struct {
	Status InitialBaselineServiceLifecycleStatus
}

// InitialBaselineServiceLifecycle is the deliberately narrow systemd adapter
// for generation-zero composition. It accepts no caller-selected service,
// action, or filesystem path. Stop, reload, enable, and start remain separate
// so the later coordinator can hold the setup lock across Stop -> candidate
// database initialization -> Reload/Enable/Start.
//
// It manages API plus all three workers. The source worker safely idles before
// a binding exists, so update/recovery can quiesce one complete fixed baseline
// instead of depending on a separate privileged post-pairing action.
type InitialBaselineServiceLifecycle interface {
	StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
	DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
	EnableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
	StartInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
}

// NewInitialBaselineServiceLifecycleController returns the Linux/WSL fixed
// initial-profile adapter. It requires effective root when invoked; non-Linux
// implementations fail closed. Callers are responsible for serializing a
// complete lifecycle composition with the existing setup lock.
func NewInitialBaselineServiceLifecycleController() InitialBaselineServiceLifecycle {
	return newInitialBaselineServiceLifecycleController()
}
