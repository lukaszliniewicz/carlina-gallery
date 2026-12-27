//go:build integration && linux

package setupcheck

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestSetupInfrastructureHostAgainstUbuntu exercises the real, fixed
// read-only command adapters without requiring an installed Carlina setup
// document or changing host state. The environment gate keeps ordinary and CI
// integration runs independent of the runner's distribution and systemd.
func TestSetupInfrastructureHostAgainstUbuntu(t *testing.T) {
	if os.Getenv("CARLINA_SETUP_HOST_TEST") != "1" {
		t.Skip("set CARLINA_SETUP_HOST_TEST=1 on the disposable Ubuntu setup host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	inspector := NewInfrastructureInspector()
	packageStatus := inspector.inspectPackages(ctx)
	if packageStatus != StatusPass {
		diagnoseLivePackageObservation(t, ctx, inspector)
		t.Errorf("packages status = %s, want pass", packageStatus)
	}
	if status := inspector.inspectICCProfile(); status != StatusPass {
		t.Errorf("ICC profile status = %s, want pass", status)
	}
	for name, status := range map[string]Status{
		"postgres_cluster":    inspector.inspectPostgresCluster(ctx),
		"postgres_unit_state": inspector.inspectPostgresUnit(ctx),
	} {
		if status != StatusPass {
			t.Errorf("%s status = %s, want pass", name, status)
		}
	}
}

func diagnoseLivePackageObservation(t *testing.T, ctx context.Context, inspector InfrastructureInspector) {
	t.Helper()
	globalOutput, err := inspector.runner.run(ctx, infrastructureRequest{kind: infrastructureAPTGlobalPolicy})
	if err != nil {
		t.Error("package diagnostic: global policy command unavailable")
		return
	}
	globalSources, parsed := parseGlobalAPTPackagePolicy(globalOutput)
	if !parsed {
		t.Error("package diagnostic: global policy shape blocked")
		return
	}
	for _, packageSpec := range infrastructurePackages {
		dpkgOutput, err := inspector.runner.run(ctx, infrastructureRequest{kind: infrastructureDPKGQuery, packageID: packageSpec.name})
		if err != nil {
			t.Errorf("package diagnostic: %s installed observation unavailable", packageSpec.name)
			continue
		}
		version, installed, parsed := parseDPKGInstalledVersion(dpkgOutput)
		if !parsed || !installed {
			t.Errorf("package diagnostic: %s installed shape blocked", packageSpec.name)
			continue
		}
		policyOutput, err := inspector.runner.run(ctx, infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: packageSpec.name})
		if err != nil {
			t.Errorf("package diagnostic: %s policy unavailable", packageSpec.name)
			continue
		}
		sources, offered, parsed := parseInstalledAPTSources(policyOutput, packageSpec.name, version)
		if !parsed {
			t.Errorf("package diagnostic: %s policy shape blocked", packageSpec.name)
			continue
		}
		if !offered || len(sources) == 0 {
			t.Errorf("package diagnostic: %s installed version not offered", packageSpec.name)
			continue
		}
		for _, source := range sources {
			release, found := globalSources[source.key]
			if !found || !compatibleUbuntuNobleSource(source, release, packageSpec.component) {
				t.Errorf("package diagnostic: %s source outside supported profile", packageSpec.name)
				break
			}
		}
	}
}
