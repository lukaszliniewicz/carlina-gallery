package providers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// These digests are in the database of every gallery that has used one of the
// models. Another value would make all photos be processed again.
func TestTheIdentityOfTheKnownModelsNeverChanges(t *testing.T) {
	t.Parallel()
	vertex, _ := Builtin(search.ProviderVertex)
	for want, config := range map[string]ProviderConfig{
		"58a9827c75a4fcf2108059476d84ec743d8b642a96d27679f57f16f9409555e9": Own(),
		"a58796f4aeb8e82a2c85940e924488d752a1c3dce91ec48139a1a11e6406d1aa": vertex,
	} {
		// PostgreSQL sorts the keys of a saved record anew.
		var preprocessing map[string]any
		if err := json.Unmarshal(config.Spaces[0].Preprocessing, &preprocessing); err != nil {
			t.Fatal(err)
		}
		reordered := config.Spaces[0]
		reordered.Preprocessing, _ = json.MarshalIndent(preprocessing, "", "  ")
		for _, space := range []SpaceConfig{config.Spaces[0], reordered} {
			if digest, err := DefinitionDigest(config.Kind, space); err != nil || digest != want {
				t.Errorf("%s: digest %s, %v, want %s", config.Kind, digest, err, want)
			}
		}
	}
}

func TestOnlyTheDestinationAndTheKeyFenceAProvider(t *testing.T) {
	t.Parallel()
	config := testProvider("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	_, base := testRegistryAndSpace(t, config, "")
	for name, test := range map[string]struct {
		change func(*ProviderConfig)
		fences bool
	}{
		"name":             {func(config *ProviderConfig) { config.DisplayName = "Another name" }, false},
		"time limit":       {func(config *ProviderConfig) { config.RequestTimeout = "2m" }, false},
		"largest image":    {func(config *ProviderConfig) { config.MaxImageBytes = 1 << 20 }, false},
		"same address":     {func(config *ProviderConfig) { config.Endpoint = " HTTP://127.0.0.1:18096/ " }, false},
		"another address":  {func(config *ProviderConfig) { config.Endpoint = "http://127.0.0.1:18097" }, true},
		"another provider": {func(config *ProviderConfig) { config.Key = "another" }, true},
	} {
		changed := config
		test.change(&changed)
		_, space := testRegistryAndSpace(t, changed, "")
		if (space.ProviderConfigDigest != base.ProviderConfigDigest) != test.fences {
			t.Errorf("%s: fences = %t, want %t", name, !test.fences, test.fences)
		}
		if space.DefinitionDigest != base.DefinitionDigest {
			t.Errorf("%s changes the identity of the vectors", name)
		}
	}
}

func TestNormalizeFillsInDefaultsAndRefusesWhatCannotWork(t *testing.T) {
	t.Parallel()
	normalized, err := testProvider("http://models:8096", search.ProviderOpenAIMultimodal).Normalize()
	if err != nil || normalized.RequestTimeout != "60s" || normalized.MaxImageBytes != 16<<20 {
		t.Fatalf("defaults = %+v, %v", normalized, err)
	}
	for name, test := range map[string]struct {
		change func(*ProviderConfig)
		want   string
	}{
		"path":            {func(config *ProviderConfig) { config.Endpoint = "https://models.example.com/v1" }, "without credentials, path"},
		"password":        {func(config *ProviderConfig) { config.Endpoint = "https://user:secret@models.example.com" }, "without credentials, path"},
		"no host":         {func(config *ProviderConfig) { config.Endpoint = "https://:443" }, "without credentials, path"},
		"another scheme":  {func(config *ProviderConfig) { config.Endpoint = "ftp://models.example.com" }, "without credentials, path"},
		"location":        {func(config *ProviderConfig) { config.Location = "global" }, "must not have a location"},
		"an hour":         {func(config *ProviderConfig) { config.RequestTimeout = "1h" }, "request_timeout"},
		"no space":        {func(config *ProviderConfig) { config.Spaces = nil }, "between 1 and 32 spaces"},
		"duplicate space": {func(config *ProviderConfig) { config.Spaces = append(config.Spaces, config.Spaces[0]) }, "duplicated"},
	} {
		config := testProvider("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
		test.change(&config)
		if _, err := config.Normalize(); err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v, want containing %q", name, err, test.want)
		}
	}
	config := testProvider("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	registry, _ := testRegistryAndSpace(t, config, "")
	if err := registry.Add(config, nil); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("the same provider twice: %v", err)
	}
}

func TestModelsBehindAChangeableNameNeedAnAttestation(t *testing.T) {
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
			name: "incomplete pair", kind: search.ProviderOpenAIMultimodal,
			mutate: func(space *SpaceConfig) { space.AttestationSHA256, space.AttestationImageSHA256 = "", "" },
			want:   "supplied together",
		},
		{
			name: "uppercase digest", kind: search.ProviderOpenAIMultimodal,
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
			config := testProvider("http://127.0.0.1:18096", test.kind)
			test.mutate(&config.Spaces[0])
			if _, err := config.Normalize(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Normalize() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestOpenAIMultimodalPinsContractAndImageOnlyDocuments(t *testing.T) {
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
			config := testProvider("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
			test.mutate(&config.Spaces[0])
			if _, err := config.Normalize(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Normalize() error = %v, want containing %q", err, test.want)
			}
		})
	}

	config := testProvider("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	config.Spaces[0].QueryInstruction = "  find similar items  "
	normalized, err := config.Normalize()
	if err != nil {
		t.Fatalf("normalize a valid provider: %v", err)
	}
	if got := normalized.Spaces[0].QueryInstruction; got != "find similar items" {
		t.Fatalf("normalized query prefix = %q, want trimmed prefix", got)
	}
}

func TestImageAttestationChangesDefinitionDigest(t *testing.T) {
	t.Parallel()
	config := testProvider("http://127.0.0.1:18096", search.ProviderLlamaCPP)
	first, err := DefinitionDigest(config.Kind, config.Spaces[0])
	if err != nil {
		t.Fatal(err)
	}
	config.Spaces[0].AttestationImageSHA256 = strings.Repeat("b", 64)
	second, err := DefinitionDigest(config.Kind, config.Spaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("image attestation did not change the definition digest")
	}
}

func testProvider(endpoint string, kind search.ProviderKind) ProviderConfig {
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
	if kind == search.ProviderVertex {
		endpoint, space.ModelID = "", "gemini-embedding-2"
	}
	if kind == search.ProviderLlamaCPP || kind == search.ProviderVertex ||
		kind == search.ProviderOpenAIMultimodal {
		space.AttestationText = "carlina test attestation"
		space.AttestationSHA256 = strings.Repeat("0", 64)
		space.AttestationImageSHA256 = strings.Repeat("0", 64)
	}
	return ProviderConfig{
		Key: "test-provider", Kind: kind, DisplayName: "Test provider", Endpoint: endpoint,
		Spaces: []SpaceConfig{space},
	}
}
