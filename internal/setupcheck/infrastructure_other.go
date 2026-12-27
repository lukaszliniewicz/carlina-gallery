//go:build !linux

package setupcheck

import (
	"context"
	"errors"
)

// NewInfrastructureInspector remains constructible on non-Linux platforms so
// callers receive the normal redacted blocked result rather than a build gap.
func NewInfrastructureInspector() InfrastructureInspector {
	return InfrastructureInspector{runner: unsupportedInfrastructureRunner{}, unitFiles: unsupportedUnitFileObserver{}}
}

type unsupportedInfrastructureRunner struct{}

func (unsupportedInfrastructureRunner) run(context.Context, infrastructureRequest) ([]byte, error) {
	return nil, errors.New("unsupported host")
}

type unsupportedUnitFileObserver struct{}

func (unsupportedUnitFileObserver) inspectUnitFile(string) (bool, error) {
	return false, errors.New("unsupported host")
}

func (unsupportedUnitFileObserver) inspectRuntimeContent(string, []byte, uint32) (bool, error) {
	return false, errors.New("unsupported host")
}

func (unsupportedUnitFileObserver) inspectSystemICCProfile() (bool, error) {
	return false, errors.New("unsupported host")
}
