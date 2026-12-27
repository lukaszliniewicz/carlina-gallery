//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type initialApplyTestDatabaseInitializer struct{}

func (initialApplyTestDatabaseInitializer) InitializeReleaseDatabase(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
	return ReleaseDatabaseResult{}, ErrUnavailable
}

type initialApplyTestProofIssuer struct{}

func (initialApplyTestProofIssuer) IssueBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
	return BootstrapProofIssueResult{}, ErrUnavailable
}

func (initialApplyTestProofIssuer) VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error) {
	return BootstrapProofVerificationResult{}, ErrUnavailable
}

func TestApplyInitialRejectsMissingChildBridgesBeforeHostInspection(t *testing.T) {
	result, err := ApplyInitial(context.Background(), initialApplyTestPlan(t), "/private/release", nil, nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing child bridges error = %v, want ErrUnavailable", err)
	}
	assertClosedInitialApplyResult(t, result)
}

func TestApplyInitialRejectsOverlappingSourceBeforeHostInspection(t *testing.T) {
	result, err := ApplyInitial(
		context.Background(),
		initialApplyTestPlan(t),
		"/opt/carlina-gallery/releases/candidate",
		initialApplyTestDatabaseInitializer{},
		initialApplyTestProofIssuer{},
	)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("overlapping source error = %v, want ErrInvalidInput", err)
	}
	assertClosedInitialApplyResult(t, result)
}

func TestInitialApplyProductionCompositionIsFullyFixed(t *testing.T) {
	config := initialApplyLockedPrimitives(
		NewInitialHostPreflight(),
		productionApplyConfig(),
		productionConvergeConfig(),
		productionKeyMaterialConfig(),
		productionPostgresConfig(),
		productionRuntimeFilesConfig(),
		productionReleasePublisherConfig(),
		productionMediaStackConfig(),
		productionReleaseActivationConfig(),
		productionBootstrapProofConfig(),
		initialApplyTestDatabaseInitializer{},
		initialApplyTestProofIssuer{},
	)
	if config.preflight == nil || config.prepareSource == nil || config.acquireLock == nil || config.selectOperation == nil || config.persistAuthority == nil ||
		config.convergeIdentity == nil || config.convergeKey == nil || config.convergePostgres == nil || config.convergeRuntime == nil ||
		config.publishRelease == nil || config.convergeMedia == nil || config.activate == nil || config.provisionProof == nil {
		t.Fatal("production coordinator configuration has a missing fixed primitive")
	}
}
