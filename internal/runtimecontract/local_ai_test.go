package runtimecontract_test

import (
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"strings"
	"testing"
)

func TestManagedCPUProjectionIsSealedAndOptional(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{LocalAI: enabled, PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test-key", ActiveKeyID: "credential-test-key"})
		if err != nil {
			t.Fatal(err)
		}
		rendered, err := runtimecontract.Render(plan.Authority.Installation)
		if err != nil {
			t.Fatal(err)
		}
		names, err := runtimecontract.UnitNamesFor(plan.Authority.Installation)
		if err != nil {
			t.Fatal(err)
		}
		expected := 4
		if enabled {
			expected = 6
		}
		if len(rendered.Units) != expected || len(names) != expected {
			t.Fatal("wrong optional unit selection")
		}
		env := string(rendered.Environment)
		if strings.Contains(env, "CARLINA_MANAGED_CPU_KEY_FILE=") != enabled {
			t.Fatal("key projection differed from sealed choice")
		}
		interval := "15m"
		if enabled {
			interval = "1m"
		}
		if !strings.Contains(env, "CARLINA_EMBEDDING_PROBE_INTERVAL="+interval) {
			t.Fatal("wrong probe interval")
		}
		if enabled {
			model := string(rendered.Units[4].Contents)
			worker := string(rendered.Units[5].Contents)
			for _, want := range []string{"DynamicUser=yes", "User=carlina-openclip", "LoadCredential=openclip-api.key:" + setup.ManagedCPUKeyFile, "InaccessiblePaths=/etc/carlina-gallery", "ReadOnlyPaths=" + setup.ManagedCPURoot, "--threads=4", "--max-batch=4", "--max-concurrent-requests=2", "--host=127.0.0.1", "--port=18096", "--expected-sha256=d0a51069d2fa6c95b371b3bffd2a2c765c1815004798ee99f075290dbca73041", "--expected-model-config-sha256=89d451d832e11347ce68702b6711e838732d4f4e34621bcbf7f18ab5b0c08a56", "MemoryHigh=3800M", "MemoryMax=4G", "MemorySwapMax=0", "PYTHONDONTWRITEBYTECODE=1"} {
				if !strings.Contains(model, want) {
					t.Fatalf("model contract lacks %q", want)
				}
			}
			if !strings.Contains(worker, "worker embedding --watch") || strings.Contains(string(rendered.Units[0].Contents), "Requires=carlina-openclip") {
				t.Fatal("optional lifecycle dependency contract changed")
			}
		}
		invalid := plan.Authority.Installation
		invalid.LocalAI = !enabled
		if _, err := runtimecontract.UnitNamesFor(invalid); err == nil {
			t.Fatal("malformed authority selected units")
		}
	}
}
