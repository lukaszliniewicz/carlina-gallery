package stylespec

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dop251/goja"
)

const expectedArtifactSHA256 = "4996114d856100bcf5c42a0808e06974583f7bc51a52c33bc2425fc8577d5ab6"

//go:embed LICENSE.txt
var upstreamLicense []byte

//go:embed manifest.json
var sourceManifest []byte

type artifactManifest struct {
	Artifact         string `json:"artifact"`
	ArtifactSHA256   string `json:"artifact_sha256"`
	ArtifactSize     int    `json:"artifact_size"`
	Entry            string `json:"entry"`
	EsbuildVersion   string `json:"esbuild_version"`
	License          string `json:"license"`
	LicenseSHA256    string `json:"license_sha256"`
	MapLibreGLJS     string `json:"maplibre_gl_js_version"`
	Package          string `json:"package"`
	PackageIntegrity string `json:"package_integrity"`
	PackageVersion   string `json:"package_version"`
}

func TestArtifactSHA256(t *testing.T) {
	sum := sha256.Sum256([]byte(artifact))
	if actual := hex.EncodeToString(sum[:]); actual != expectedArtifactSHA256 {
		t.Fatalf("style validator SHA-256 = %s, want %s; rebuild with ./scripts/build-maplibre-style-validator.sh", actual, expectedArtifactSHA256)
	}
}

func TestArtifactManifest(t *testing.T) {
	var manifest artifactManifest
	if err := json.Unmarshal(sourceManifest, &manifest); err != nil {
		t.Fatal(err)
	}
	artifactSum := sha256.Sum256([]byte(artifact))
	licenseSum := sha256.Sum256(upstreamLicense)
	if manifest.Artifact != "style_validator.js" || manifest.ArtifactSHA256 != hex.EncodeToString(artifactSum[:]) ||
		manifest.ArtifactSize != len(artifact) || manifest.Entry != "web/scripts/maplibre-style-validator-entry.mjs" ||
		manifest.EsbuildVersion != "0.25.11" || manifest.License != "LICENSE.txt" ||
		manifest.LicenseSHA256 != hex.EncodeToString(licenseSum[:]) || manifest.MapLibreGLJS != "6.4.1" ||
		manifest.Package != "@maplibre/maplibre-gl-style-spec" || manifest.PackageVersion != "26.2.1" ||
		manifest.PackageIntegrity != "sha512-QFKCXkOeSzOr8jF75jm6kySOg+dUvOehPhRi68gcOYPHb7U5JloUq0dJW0Y5/fZV8ygfT0Vp2RWodvq+fyxFWA==" {
		t.Fatalf("unexpected style-validator manifest: %#v", manifest)
	}
}

func TestValidatorMatchesPinnedFixtures(t *testing.T) {
	validator, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		valid bool
	}{
		{name: "valid", valid: true},
		{name: "unknown-layout"},
		{name: "malformed-filter"},
		{name: "invalid-paint-expression"},
		{name: "missing-source"},
		{name: "missing-source-layer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", test.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			valid, err := validator.Validate(context.Background(), string(raw))
			if err != nil || valid != test.valid {
				t.Fatalf("Validate(%s) = %t, %v; want %t, nil", test.name, valid, err, test.valid)
			}
		})
	}
}

func TestValidatorInterruptsProgramWithoutLeakingSlot(t *testing.T) {
	program, err := goja.Compile("loop.js", `globalThis.carlinaValidateMapLibreStyle = function() { while (true) {} };`, false)
	if err != nil {
		t.Fatal(err)
	}
	validator := newForProgram(program, make(chan struct{}, 1), 20*time.Millisecond)
	started := time.Now()
	valid, err := validator.Validate(context.Background(), `{}`)
	if valid || err != errUnavailable {
		t.Fatalf("interrupted validator = %t, %v", valid, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("interrupt took %s", elapsed)
	}
	if len(validator.slots) != 0 {
		t.Fatalf("execution slot leaked: %d", len(validator.slots))
	}
}

func TestValidatorHonorsCancellationWhileSemaphoreIsFull(t *testing.T) {
	program, err := goja.Compile("true.js", `globalThis.carlinaValidateMapLibreStyle = function() { return true; };`, false)
	if err != nil {
		t.Fatal(err)
	}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	validator := newForProgram(program, slots, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	valid, err := validator.Validate(ctx, `{}`)
	if valid || err != context.Canceled {
		t.Fatalf("cancelled semaphore wait = %t, %v", valid, err)
	}
	if len(slots) != 1 {
		t.Fatalf("occupied test slot changed: %d", len(slots))
	}
}
