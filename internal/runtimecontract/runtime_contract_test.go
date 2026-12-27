package runtimecontract_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestContractIDIsSoleAcceptedReleaseRuntimeContract(t *testing.T) {
	if runtimecontract.ContractID != setup.ReleaseRuntimeContractV5 ||
		runtimecontract.ContractID == setup.ReleaseRuntimeContractV4 ||
		runtimecontract.ContractID == setup.ReleaseRuntimeContractV3 ||
		runtimecontract.ContractID == setup.ReleaseRuntimeContractV2 ||
		runtimecontract.ContractID == setup.ReleaseRuntimeContractV1 {
		t.Fatalf("runtime contract ID = %q", runtimecontract.ContractID)
	}
}

func TestRenderSealedAuthorityIsDeterministicAndSourceEnabled(t *testing.T) {
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin:            "https://gallery.example.test",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		ReleaseTrustKeyID:       "release-key-1",
		ActiveKeyID:             "credential-key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := runtimecontract.Render(plan.Authority.Installation)
	if err != nil {
		t.Fatal(err)
	}
	second, err := runtimecontract.Render(plan.Authority.Installation)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Environment, second.Environment) || len(first.Units) != len(second.Units) {
		t.Fatal("rendering was not deterministic")
	}
	names := runtimecontract.UnitNames()
	if len(names) != len(first.Units) || names[1] != runtimecontract.SourceWorkerUnitName ||
		!strings.Contains(string(first.Units[1].Contents), "[Install]\nWantedBy=multi-user.target\n") {
		t.Fatalf("unexpected fixed unit projection: %#v", names)
	}
	names[0] = "mutated"
	if runtimecontract.UnitNames()[0] != runtimecontract.APIUnitName {
		t.Fatal("UnitNames returned mutable shared storage")
	}

	unsealed := plan.Authority.Installation
	unsealed.Digest = ""
	if _, err := runtimecontract.Render(unsealed); !errors.Is(err, runtimecontract.ErrInvalidDocument) {
		t.Fatalf("Render(unsealed) error = %v", err)
	}
}

func TestInitialBaselineLifecyclePolicyIsFixedAndDefensive(t *testing.T) {
	policy := runtimecontract.InitialBaselineLifecyclePolicy()
	units := policy.RequiredUnitNames
	want := []string{
		runtimecontract.APIUnitName,
		runtimecontract.SourceWorkerUnitName,
		runtimecontract.MediaWorkerUnitName,
		runtimecontract.CredentialWorkerUnitName,
	}
	if !equalStrings(units, want) {
		t.Fatalf("initial lifecycle policy = %#v", policy)
	}
	units[0] = "mutated"
	if got := runtimecontract.InitialBaselineLifecyclePolicy().RequiredUnitNames; !equalStrings(got, want) {
		t.Fatalf("InitialBaselineLifecycleUnits returned mutable shared storage: %#v", got)
	}
}

func TestMediaWorkerUnitLeavesMediaLimitsToGuardedRuntimeAuthority(t *testing.T) {
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		ReleaseTrustKeyID: "release-key-1", ActiveKeyID: "credential-key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := runtimecontract.Render(plan.Authority.Installation)
	if err != nil {
		t.Fatal(err)
	}
	contents := string(rendered.Units[2].Contents)
	if !strings.Contains(contents, "galleryd worker media --watch --max-jobs=64") {
		t.Fatalf("media unit does not retain outer drain bound: %s", contents)
	}
	if !strings.Contains(contents, "--libraw-capabilities-command ") || !strings.Contains(contents, "/carlina-libraw-capabilities") {
		t.Fatalf("media unit does not pin the release-qualified LibRaw helper: %s", contents)
	}
	if !strings.Contains(contents, "--libraw-capabilities-command "+plan.Authority.Installation.MediaStackRoot+"/prefix/"+runtimecontract.MediaStackIdentity+"/bin/carlina-libraw-capabilities") {
		t.Fatalf("media unit does not pin LibRaw capability wrapper: %s", contents)
	}
	for _, retired := range []string{"--concurrency=", "--max-pixels=", "--max-dimension=", "--decode-memory-mib="} {
		if strings.Contains(contents, retired) {
			t.Fatalf("media unit retains runtime-owned flag %q: %s", retired, contents)
		}
	}
}

func TestRenderOpenVectorMapAuthorityUsesExactEnvironmentFacts(t *testing.T) {
	bounds := [4]float64{14, 48, 25, 55}
	minimum, maximum := 3.0, 18.0
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-key-1", ActiveKeyID: "credential-key-1",
		MapProfile: "open-vector", MapOpenVector: &config.OpenVectorMapConfig{
			StylePath: "/maps/open/style.json", Attribution: "Open data contributors", AttributionURL: "https://example.test/credits",
			Center: [2]float64{19.5, 50.1}, InitialZoom: 6.5, Bounds: &bounds, MinZoom: &minimum, MaxZoom: &maximum,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := runtimecontract.Render(plan.Authority.Installation)
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(rendered.Environment)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			t.Fatalf("invalid environment line %q", line)
		}
		values[key] = value
	}
	want := map[string]string{
		config.MapProfileEnv: "open-vector", config.MapStylePathEnv: "/maps/open/style.json",
		config.MapAttributionEnv: "Open data contributors", config.MapAttributionURLEnv: "https://example.test/credits",
		config.MapCenterEnv: "19.5,50.1", config.MapInitialZoomEnv: "6.5", config.MapBoundsEnv: "14,48,25,55",
		config.MapMinZoomEnv: "3", config.MapMaxZoomEnv: "18",
	}
	for key, expected := range want {
		if values[key] != expected {
			t.Fatalf("%s = %q, want %q", key, values[key], expected)
		}
	}
	if _, err := config.LoadWithLookup(func(key string) (string, bool) { value, ok := values[key]; return value, ok }); err != nil {
		t.Fatalf("rendered map environment rejected by runtime config: %v", err)
	}
}

func TestQualifiedMediaStackCommandsAreExactAndAuthorityBound(t *testing.T) {
	const qualifiedDeepZoomIdentity = "vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1"
	if runtimecontract.MediaStackIdentity != qualifiedDeepZoomIdentity {
		t.Fatalf("media stack identity = %q, want %q", runtimecontract.MediaStackIdentity, qualifiedDeepZoomIdentity)
	}
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin:            "https://gallery.example.test",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		ReleaseTrustKeyID:       "release-key-1",
		ActiveKeyID:             "credential-key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	commands, err := runtimecontract.QualifiedMediaStackCommands(plan.Authority.Installation)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/opt/carlina-media-stack/prefix/" + runtimecontract.MediaStackIdentity + "/bin/"
	if commands.VIPS != prefix+"carlina-vips" || commands.VIPSHeader != prefix+"carlina-vipsheader" || commands.LibRawCapabilities != prefix+"carlina-libraw-capabilities" {
		t.Fatalf("media commands = %#v", commands)
	}
	unsealed := plan.Authority.Installation
	unsealed.Digest = ""
	if _, err := runtimecontract.QualifiedMediaStackCommands(unsealed); !errors.Is(err, runtimecontract.ErrInvalidDocument) {
		t.Fatalf("unsealed media commands error = %v", err)
	}
	custom := plan.Authority.Installation
	custom.MediaStackRoot = "/srv/carlina-media"
	custom, err = setup.SealInstallationDocument(custom)
	if err != nil {
		t.Fatal(err)
	}
	commands, err = runtimecontract.QualifiedMediaStackCommands(custom)
	if err != nil || commands.VIPS != "/srv/carlina-media/prefix/"+runtimecontract.MediaStackIdentity+"/bin/carlina-vips" {
		t.Fatalf("custom media commands = %#v, %v", commands, err)
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
