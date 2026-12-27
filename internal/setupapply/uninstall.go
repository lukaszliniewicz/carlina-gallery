package setupapply

import "context"

// UninstallStatus is deliberately a closed, path-free result for the one
// supported default uninstall. It never discloses a filesystem inventory or a
// systemd command result.
type UninstallStatus string

const (
	UninstallStatusCompleted UninstallStatus = "completed"
	UninstallStatusUnchanged UninstallStatus = "unchanged"
)

// UninstallResult reports only whether this invocation completed a default
// uninstall or found its completed marker. Configuration, credentials,
// database, service identity, and all gallery data are intentionally retained.
type UninstallResult struct {
	Status UninstallStatus
}

// UninstallDefault removes only the fixed release, runtime-unit, and media
// artifacts of the installed default profile. It accepts no paths, release
// selectors, service names, or deletion classes. Linux requires effective
// root; other platforms fail closed.
func UninstallDefault(ctx context.Context) (UninstallResult, error) {
	return uninstallDefault(ctx)
}
