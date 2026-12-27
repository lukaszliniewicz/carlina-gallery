//go:build !linux

package main

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type unsupportedSetupDatabaseProbeRunner struct{}

func newSetupDatabaseProbeRunner() setupDatabaseProbeRunner {
	return unsupportedSetupDatabaseProbeRunner{}
}

func (unsupportedSetupDatabaseProbeRunner) probe(context.Context) setupcheck.DatabaseObservation {
	return blockedSetupDatabaseObservation()
}

func runningAsSetupDatabaseServiceIdentity() bool { return false }
