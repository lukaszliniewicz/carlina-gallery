//go:build !linux

package setupapply

import (
	"context"
	"crypto/ed25519"
)

func admitInitialReleasePlatform(context.Context, InitialPlan, string, string, map[string]ed25519.PublicKey) (InitialReleaseAdmissionResult, error) {
	return InitialReleaseAdmissionResult{}, ErrUnsupported
}

func buildInitialPlanFromAdmittedReleasePlatform(context.Context, InitialOptions, string, map[string]ed25519.PublicKey) (InitialPlan, InitialReleaseAdmissionResult, error) {
	return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrUnsupported
}
