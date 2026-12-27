package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestNormalizeManifestProducesStableDefinitions(t *testing.T) {
	t.Parallel()
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderLlamaCPP)

	first, err := normalizeManifest(manifest)
	if err != nil {
		t.Fatalf("normalizeManifest() error = %v", err)
	}
	second, err := normalizeManifest(manifest)
	if err != nil {
		t.Fatalf("second normalizeManifest() error = %v", err)
	}
	generation, providers, spaces := first.Definitions()
	generationAgain, providersAgain, spacesAgain := second.Definitions()
	if len(providers) != 1 || len(spaces) != 1 {
		t.Fatalf("definitions = %d providers, %d spaces", len(providers), len(spaces))
	}
	if providers[0].ConfigDigest != providersAgain[0].ConfigDigest ||
		spaces[0].DefinitionDigest != spacesAgain[0].DefinitionDigest ||
		generation != 1 || generationAgain != generation ||
		len(providers[0].ConfigDigest) != 64 || len(spaces[0].DefinitionDigest) != 64 ||
		len(spaces[0].PreprocessingDigest) != 64 {
		t.Fatalf("definition digests are not stable: %+v %+v", providers[0], spaces[0])
	}
	if first.Providers[0].RequestTimeout != "60s" || first.Providers[0].MaxImageBytes != 16<<20 {
		t.Fatalf("provider defaults = %+v", first.Providers[0])
	}
	publicDefinitions, err := json.Marshal(struct {
		Providers any `json:"providers"`
		Spaces    any `json:"spaces"`
	}{providers, spaces})
	if err != nil {
		t.Fatalf("marshal public definitions: %v", err)
	}
	if strings.Contains(string(publicDefinitions), "carlina test attestation") {
		t.Fatalf("public definitions exposed the private attestation text")
	}
}

func TestOptionalModelTransportsRequireLiteralLoopback(t *testing.T) {
	t.Parallel()
	for _, kind := range []search.ProviderKind{search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal} {
		for _, endpoint := range []string{"https://remote.example", "https://192.168.1.2", "http://localhost:18098"} {
			if _, err := normalizeManifest(testManifest(endpoint, kind)); err == nil {
				t.Fatalf("%s endpoint %s accepted without remote disclosure authority", kind, endpoint)
			}
		}
	}
}

func TestDeploymentManifestExampleUsesVerifiedProfiles(t *testing.T) {
	t.Parallel()

	document, err := os.ReadFile(filepath.Join("..", "..", "deploy", "systemd",
		"embedding-providers.json.example"))
	if err != nil {
		t.Fatalf("read deployment manifest example: %v", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		t.Fatalf("decode deployment manifest example: %v", err)
	}
	privateDirectory := t.TempDir()
	for index := range manifest.Providers {
		provider := &manifest.Providers[index]
		if provider.APIKeyFile != "" && !filepath.IsAbs(provider.APIKeyFile) {
			provider.APIKeyFile = filepath.Join(privateDirectory, provider.Key+".key")
		}
		if provider.CredentialFile != "" && !filepath.IsAbs(provider.CredentialFile) {
			provider.CredentialFile = filepath.Join(privateDirectory, provider.Key+".json")
		}
	}
	manifest, err = normalizeManifest(manifest)
	if err != nil {
		t.Fatalf("normalize deployment manifest example: %v", err)
	}
	if manifest.Generation != 1 || len(manifest.Providers) != 2 {
		t.Fatalf("example generation/providers = %d/%d, want 1/2",
			manifest.Generation, len(manifest.Providers))
	}
	providersByKind := make(map[search.ProviderKind]ProviderConfig, len(manifest.Providers))
	for _, provider := range manifest.Providers {
		providersByKind[provider.Kind] = provider
	}
	if _, ok := providersByKind[search.ProviderOpenCLIP]; !ok {
		t.Fatal("example has no OpenCLIP provider")
	}
	if _, ok := providersByKind[search.ProviderLlamaCPP]; ok {
		t.Fatal("example must not contain the retired llama.cpp provider")
	}
	vertex, ok := providersByKind[search.ProviderVertex]
	if !ok || len(vertex.Spaces) != 1 {
		t.Fatalf("example Vertex provider/spaces = present %t/count %d, want true/1",
			ok, len(vertex.Spaces))
	}
	space := vertex.Spaces[0]
	if space.ModelRevision != "sha256:a9a344f657797f237751b317b5a913b00791ef56ad23aa86052b4add11430025" ||
		space.AttestationSHA256 != "259724844486b87e8711ab272450455ab9fd2bc71e2d50e530f846c47755388d" ||
		space.AttestationImageSHA256 != "fa220fa754a3aca281bdd10182891b0234ad71c9b5652314787506b63028fc43" {
		t.Fatalf("example Vertex revision/canaries do not match verified generation 7")
	}
}

func TestNormalizeManifestRequiresPositiveGeneration(t *testing.T) {
	t.Parallel()
	for _, generation := range []int64{0, -1} {
		manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
		manifest.Generation = generation
		if _, err := normalizeManifest(manifest); err == nil ||
			!strings.Contains(err.Error(), "generation must be positive") {
			t.Fatalf("normalizeManifest(generation=%d) error = %v, want positive generation error",
				generation, err)
		}
	}
}

func TestLoadManifestRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "providers.json")
	document := `{"version":1,"generation":1,"providers":[],"secret":"inline"}`
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("LoadManifest() error = %v, want unknown field", err)
	}
}

func TestNormalizeManifestRejectsUnsafeTransportsAndMutableSpaceReuse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest Manifest
		want     string
	}{
		{name: "remote plaintext", manifest: testManifest("http://192.0.2.10:8080", search.ProviderOpenCLIP), want: "loopback"},
		{name: "endpoint path", manifest: testManifest("https://models.example.test/v1", search.ProviderOpenCLIP), want: "without credentials, path"},
		{name: "duplicate provider", manifest: func() Manifest {
			value := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
			value.Providers = append(value.Providers, value.Providers[0])
			return value
		}(), want: "duplicated"},
		{name: "inline-like secret path", manifest: func() Manifest {
			value := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
			value.Providers[0].APIKeyFile = "relative-secret"
			return value
		}(), want: "absolute paths"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := normalizeManifest(test.manifest); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("normalizeManifest() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestNormalizeManifestRequiresCompleteMutableProviderAttestation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		kind   search.ProviderKind
		mutate func(*SpaceConfig)
		want   string
	}{
		{
			name: "llama missing", kind: search.ProviderLlamaCPP,
			mutate: func(space *SpaceConfig) {
				space.AttestationText, space.AttestationSHA256, space.AttestationImageSHA256 = "", "", ""
			},
			want: "requires an attestation",
		},
		{
			name: "vertex missing", kind: search.ProviderVertex,
			mutate: func(space *SpaceConfig) {
				space.AttestationText, space.AttestationSHA256, space.AttestationImageSHA256 = "", "", ""
			},
			want: "requires an attestation",
		},
		{
			name: "openai multimodal missing", kind: search.ProviderOpenAIMultimodal,
			mutate: func(space *SpaceConfig) {
				space.AttestationText, space.AttestationSHA256, space.AttestationImageSHA256 = "", "", ""
			},
			want: "requires an attestation",
		},
		{
			name: "missing image canary", kind: search.ProviderLlamaCPP,
			mutate: func(space *SpaceConfig) { space.AttestationImageSHA256 = "" },
			want:   "must be supplied together",
		},
		{
			name: "incomplete pair", kind: search.ProviderOpenCLIP,
			mutate: func(space *SpaceConfig) { space.AttestationText = "canary" },
			want:   "supplied together",
		},
		{
			name: "uppercase digest", kind: search.ProviderOpenCLIP,
			mutate: func(space *SpaceConfig) {
				space.AttestationText = "canary"
				space.AttestationSHA256 = strings.ToUpper(strings.Repeat("a", 64))
				space.AttestationImageSHA256 = strings.Repeat("a", 64)
			},
			want: "lowercase SHA-256",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			manifest := testManifest("http://127.0.0.1:18096", test.kind)
			if test.kind == search.ProviderVertex {
				manifest.Providers[0].Endpoint = ""
				manifest.Providers[0].CredentialFile = filepath.Join(t.TempDir(), "vertex.json")
				manifest.Providers[0].Spaces[0].ModelID = "gemini-embedding-2"
			}
			test.mutate(&manifest.Providers[0].Spaces[0])
			if _, err := normalizeManifest(manifest); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("normalizeManifest() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestOpenAIMultimodalManifestPinsContractAndImageOnlyDocuments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*SpaceConfig)
		want   string
	}{
		{
			name: "wrong contract",
			mutate: func(space *SpaceConfig) {
				space.AdapterContract = "openai-embeddings-v1"
			},
			want: "must use adapter contract carlina-openai-multimodal-v1",
		},
		{
			name: "document instruction",
			mutate: func(space *SpaceConfig) {
				space.DocumentInstruction = "Represent this image"
			},
			want: "document_instruction must be empty",
		},
		{
			name: "query prefix over existing bound",
			mutate: func(space *SpaceConfig) {
				space.QueryInstruction = strings.Repeat("x", 2001)
			},
			want: "invalid immutable fields",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
			test.mutate(&manifest.Providers[0].Spaces[0])
			if _, err := normalizeManifest(manifest); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("normalizeManifest() error = %v, want containing %q", err, test.want)
			}
		})
	}

	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	manifest.Providers[0].Spaces[0].QueryInstruction = "  find similar items  "
	normalized, err := normalizeManifest(manifest)
	if err != nil {
		t.Fatalf("normalize valid multimodal manifest: %v", err)
	}
	if got := normalized.Providers[0].Spaces[0].QueryInstruction; got != "find similar items" {
		t.Fatalf("normalized query prefix = %q, want trimmed prefix", got)
	}
}

func TestImageAttestationChangesPrivateDefinitionDigest(t *testing.T) {
	t.Parallel()
	first, err := normalizeManifest(testManifest("http://127.0.0.1:18096", search.ProviderLlamaCPP))
	if err != nil {
		t.Fatalf("normalize first manifest: %v", err)
	}
	secondManifest := testManifest("http://127.0.0.1:18096", search.ProviderLlamaCPP)
	secondManifest.Providers[0].Spaces[0].AttestationImageSHA256 = strings.Repeat("b", 64)
	second, err := normalizeManifest(secondManifest)
	if err != nil {
		t.Fatalf("normalize second manifest: %v", err)
	}
	if first.Providers[0].Spaces[0].definitionDigest == second.Providers[0].Spaces[0].definitionDigest {
		t.Fatal("image attestation did not change the private definition digest")
	}
}

func testManifest(endpoint string, kind search.ProviderKind) Manifest {
	preprocessing, _ := json.Marshal(map[string]any{"resize": 224, "normalization": "model-default"})
	space := SpaceConfig{
		Key: "test-space", Version: 1, DisplayName: "Test space",
		ModelID: "test-model", ModelRevision: "sha256:test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-contract-v1",
		Preprocessing: preprocessing,
	}
	if kind == search.ProviderOpenAIMultimodal {
		space.AdapterContract = "carlina-openai-multimodal-v1"
	}
	if kind == search.ProviderLlamaCPP || kind == search.ProviderVertex ||
		kind == search.ProviderOpenAIMultimodal {
		space.AttestationText = "carlina test attestation"
		space.AttestationSHA256 = strings.Repeat("0", 64)
		space.AttestationImageSHA256 = strings.Repeat("0", 64)
	}
	return Manifest{Version: 1, Generation: 1, Providers: []ProviderConfig{{
		Key: "test-provider", Kind: kind, DisplayName: "Test provider", Endpoint: endpoint,
		Spaces: []SpaceConfig{space},
	}}}
}

func loadStandaloneExample(t *testing.T, filename string) Manifest {
	t.Helper()
	manifest, err := LoadManifest(filepath.Join("..", "..", "deploy", "systemd", filename))
	if err != nil {
		t.Fatalf("strict load/normalize %s: %v", filename, err)
	}
	if manifest.Version != 1 || manifest.Generation != 1 || len(manifest.Providers) != 1 || len(manifest.Providers[0].Spaces) != 1 {
		t.Fatalf("%s must define one version-1 provider and space at generation 1", filename)
	}
	return manifest
}

func TestCPUOnlyExamplePreservesQualifiedReference(t *testing.T) {
	t.Parallel()
	cpu := loadStandaloneExample(t, "embedding-providers.cpu.json.example")
	combined, err := LoadManifest(filepath.Join("..", "..", "deploy", "systemd", "embedding-providers.json.example"))
	if err != nil {
		t.Fatal(err)
	}
	if cpu.Providers[0].Kind != search.ProviderOpenCLIP || !reflect.DeepEqual(cpu.Providers[0], combined.Providers[0]) {
		t.Fatal("CPU-only example must preserve the existing qualified OpenCLIP provider exactly")
	}
}

func TestOptionalQwenVulkanExamplePinsDistinctDiagnostic(t *testing.T) {
	t.Parallel()
	manifest := loadStandaloneExample(t, "embedding-providers.qwen-vulkan.json.example")
	provider := manifest.Providers[0]
	space := provider.Spaces[0]
	if provider.Kind != search.ProviderLlamaCPP || provider.Key != "qwen3-vl-embedding-2b-q4-vulkan-experimental" ||
		provider.DisplayName != "Qwen3-VL Embedding 2B Q4 Vulkan (experimental)" ||
		provider.Endpoint != "http://127.0.0.1:18097" || provider.APIKeyFile != "/etc/carlina-gallery/qwen-api.key" ||
		provider.RequestTimeout != "60s" || provider.MaxImageBytes != 4194304 {
		t.Fatal("optional Qwen provider identity or request bounds changed")
	}
	if space.Key != "qwen3-vl-embedding-2b-q4-vulkan-2048" || space.Version != 1 ||
		space.DisplayName != "Qwen3-VL Embedding 2B Q4 Vulkan 2048 (experimental)" ||
		space.ModelID != "Qwen3-VL-Embedding-2B-Q4_K_M-20261028" ||
		space.ModelRevision != "sha256:a2a2e487e8155d22c39d08f69d2f1b475a3b9e79528f050d5103e5a3d576c891" ||
		space.Dimension != 2048 || space.NativeDimension != 2048 || space.AdapterContract != "carlina-llamacpp-v1" ||
		space.InputRecipeKey != "catalogue" || space.InputFormatKey != "jpeg" ||
		space.DocumentInstruction != "Represent the user's input." || space.QueryInstruction != "Retrieve images relevant to the user's query." ||
		space.AttestationText != "Carlina Gallery provider attestation v1" ||
		space.AttestationSHA256 != "e3fcb366748d68aec581648b3f90a557fcc009249faa215961aabc8c4d27dff3" ||
		space.AttestationImageSHA256 != "ff9e9037ff325ce15be9f594dd0656ce0ac8795ab75810d3f9d57e2ebfbfc0fa" {
		t.Fatal("optional Qwen immutable space or 2048-dimensional canaries changed")
	}
	var actual map[string]any
	if err := json.Unmarshal(space.Preprocessing, &actual); err != nil {
		t.Fatal(err)
	}
	const expectedJSON = `{"experiment_stage":"limited diagnostic; no official-reference parity or representative-quality qualification","llama_cpp_source":"620d2225cc436ab0b001e3200e590e3b286ef9ab","llama_cpp_server_sha256":"ba2bd302f3e9c198db487ea66aa3b1368a1c8dfea5a197fb84306f157d886c53","model_sha256":"feec6d40b22cacd3860863fb2e2fa2c3d20e4842dd6a65f290a3d501ab44ed1e","mmproj_sha256":"d35b24beca8f743ed2ebd56fb357881b90457d2509fea5521cd71a28378f790a","conversion_repository":"gorse-io/Qwen3-VL-Embedding-2B-GGUF","conversion_revision":"81b173d4c13782d1be3747b0ea6fe9fe7136ffdc","image_min_tokens":64,"image_max_tokens":1024,"context_size":2048,"batch_size":1024,"ubatch_size":1024,"parallel":1,"threads":2,"threads_batch":2,"threads_http":2,"pooling":"last","embd_normalize":2,"cache_prompt":false,"device":"Vulkan0","mmproj_device":"Vulkan0","gpu_layers":99,"fit":"off","normalization":"Registry float32 L2; signed-int32 little-endian 1e-5 fingerprint","input":"full-frame catalogue JPEG, longest edge at most 768; no client resize or re-encode"}`
	var expected map[string]any
	if err := json.Unmarshal([]byte(expectedJSON), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatal("Qwen diagnostic source, artifacts, or runtime-bound metadata changed")
	}
	cpu := loadStandaloneExample(t, "embedding-providers.cpu.json.example")
	if provider.Key == cpu.Providers[0].Key || space.Key == cpu.Providers[0].Spaces[0].Key {
		t.Fatal("optional Qwen must have separate provider/space identities from CPU")
	}
}
