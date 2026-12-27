//go:build !linux

package main

import (
	"context"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type unsupportedSetupMediaRuntimeProbeRunner struct{}

func newSetupMediaRuntimeProbeRunner() setupMediaRuntimeProbeRunner {
	return unsupportedSetupMediaRuntimeProbeRunner{}
}

func (unsupportedSetupMediaRuntimeProbeRunner) probe(context.Context, setup.InstallationDocument) setupcheck.MediaRuntimeAuthorityState {
	return setupcheck.MediaRuntimeAuthorityBlocked
}

func runSetupMediaRuntimeProbePlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return errSetupMediaRuntimeProbeUnavailable
}
