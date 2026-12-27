//go:build !linux

package main

import (
	"context"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type unsupportedSetupCredentialAuthorityProbeRunner struct{}

func newSetupCredentialAuthorityProbeRunner() setupCredentialAuthorityProbeRunner {
	return unsupportedSetupCredentialAuthorityProbeRunner{}
}

func (unsupportedSetupCredentialAuthorityProbeRunner) probe(context.Context, setup.InstallationDocument) setupcheck.Status {
	return setupcheck.StatusBlocked
}

func runSetupCredentialAuthorityProbePlatform(_ []string, _ io.Writer, _ io.Writer) error {
	return errSetupCredentialAuthorityProbeUnavailable
}
