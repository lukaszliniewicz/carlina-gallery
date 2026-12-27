//go:build !linux

package setupstate

import "github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"

// The protected descriptor-relative reader is a Linux contract. Other hosts
// must not substitute a weaker implementation.
func loadInstalled(target setupcheck.ReleaseTarget) Result {
	return Result{Input: setupcheck.Input{ReleaseTarget: target}, Code: LoadInstallationUnavailable}
}
