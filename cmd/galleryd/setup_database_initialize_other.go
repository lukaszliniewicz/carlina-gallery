//go:build !linux

package main

import (
	"context"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type unsupportedSetupDatabaseInitializeRunner struct{}

func newSetupDatabaseInitializeRunner() setupDatabaseInitializeRunner {
	return unsupportedSetupDatabaseInitializeRunner{}
}

func (unsupportedSetupDatabaseInitializeRunner) InitializeReleaseDatabase(
	context.Context,
	setup.InstallationDocument,
	*os.File,
	setupapply.ReleaseDatabaseSchemaPolicy,
) (setupapply.ReleaseDatabaseResult, error) {
	return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
}

func (unsupportedSetupDatabaseInitializeRunner) ProbeReleaseDatabase(
	context.Context,
	setup.InstallationDocument,
	*os.File,
	setupapply.ReleaseDatabaseSchemaPolicy,
) (setupapply.ReleaseDatabaseResult, error) {
	return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
}

func loadSetupDatabaseInitializeAuthority() (setup.InstallationDocument, bool) {
	return setup.InstallationDocument{}, false
}

func loadSetupDatabaseInitializeCandidate() bool { return false }
