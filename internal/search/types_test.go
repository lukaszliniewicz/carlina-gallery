package search

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestNormalizeVectorProducesIndependentUnitVector(t *testing.T) {
	t.Parallel()
	input := []float32{3, 4}
	result, err := normalizeVector(input, 2)
	if err != nil {
		t.Fatal(err)
	}
	if result[0] != 0.6 || result[1] != 0.8 {
		t.Fatalf("normalized vector = %v", result)
	}
	result[0] = 0
	if input[0] != 3 {
		t.Fatal("normalizeVector mutated caller input")
	}
	if literal := vectorLiteral([]float32{0.6, -0.8}); literal != "[0.6,-0.8]" {
		t.Fatalf("vector literal = %q", literal)
	}
}

func TestNormalizeVectorRejectsUnsafeValues(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		values    []float32
		dimension int
	}{
		{name: "dimension", values: []float32{1}, dimension: 2},
		{name: "zero", values: []float32{0, 0}, dimension: 2},
		{name: "nan", values: []float32{float32(math.NaN()), 1}, dimension: 2},
		{name: "infinity", values: []float32{float32(math.Inf(1)), 1}, dimension: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := normalizeVector(test.values, test.dimension); err == nil {
				t.Fatal("normalizeVector() error = nil")
			}
		})
	}
}

func TestDefinitionNormalization(t *testing.T) {
	t.Parallel()
	provider, err := normalizeProviderDefinition(ProviderDefinition{
		Key: " local-clip ", Kind: ProviderOpenCLIP, DisplayName: " Local CLIP ",
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"vision":true}`),
	})
	if err != nil || provider.Key != "local-clip" || provider.DisplayName != "Local CLIP" ||
		string(provider.Capabilities) != `{"vision":true}` {
		t.Fatalf("provider = %+v, err=%v", provider, err)
	}
	space, err := normalizeSpaceDefinition(SpaceDefinition{
		ProviderKey: "local-clip", Key: "vit-b-32", Version: 1,
		DisplayName: "ViT B/32", ModelID: "ViT-B-32", ModelRevision: "weights-sha256",
		Dimension: 512, NativeDimension: 512, AdapterContract: "openclip-http-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: strings.Repeat("c", 64),
	})
	if err != nil || space.Dimension != 512 {
		t.Fatalf("space = %+v, err=%v", space, err)
	}
}

func TestDefinitionSetDigestValidatesAndNormalizesDefinitions(t *testing.T) {
	t.Parallel()
	provider := ProviderDefinition{
		Key: "provider-a", Kind: ProviderOpenCLIP, DisplayName: "Provider A",
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	space := SpaceDefinition{
		ProviderKey: "provider-a", Key: "space-a", Version: 1, DisplayName: "Space A",
		ModelID: "model-a", ModelRevision: "revision-a", Dimension: 128, NativeDimension: 128,
		AdapterContract: "test-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: strings.Repeat("c", 64),
	}
	want, err := DefinitionSetDigest([]ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil {
		t.Fatal(err)
	}
	normalizedProvider := provider
	normalizedProvider.Key = " provider-a "
	normalizedProvider.DisplayName = " Provider A "
	normalizedProvider.ConfigDigest = strings.ToUpper(normalizedProvider.ConfigDigest)
	normalizedProvider.Capabilities = json.RawMessage(`{"text":true,"image":true}`)
	normalizedSpace := space
	normalizedSpace.ProviderKey = " provider-a "
	normalizedSpace.Key = " space-a "
	normalizedSpace.DefinitionDigest = strings.ToUpper(normalizedSpace.DefinitionDigest)
	normalizedSpace.PreprocessingDigest = strings.ToUpper(normalizedSpace.PreprocessingDigest)
	got, err := DefinitionSetDigest([]ProviderDefinition{normalizedProvider}, []SpaceDefinition{normalizedSpace})
	if err != nil || got != want {
		t.Fatalf("DefinitionSetDigest() = %q, %v; want %q", got, err, want)
	}
	duplicate := append([]ProviderDefinition{provider}, provider)
	if _, err := DefinitionSetDigest(duplicate, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate providers error = %v, want ErrInvalidInput", err)
	}
	if _, err := DefinitionSetDigest(nil, []SpaceDefinition{space}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown provider error = %v, want ErrInvalidInput", err)
	}
	secondProvider := provider
	secondProvider.Key = "provider-b"
	secondSpace := space
	secondSpace.ProviderKey = secondProvider.Key
	secondSpace.Key = "space-b"
	if _, err := DefinitionSetDigest([]ProviderDefinition{provider, secondProvider},
		[]SpaceDefinition{space, secondSpace}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate definition digest error = %v, want ErrInvalidInput", err)
	}
}

func TestCanonicalDefinitionSetDigestIsOrderInsensitiveAndComplete(t *testing.T) {
	t.Parallel()
	providers := []ProviderDefinition{
		{Key: "provider-b", Kind: ProviderLlamaCPP, DisplayName: "Provider B",
			ConfigDigest: strings.Repeat("b", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`)},
		{Key: "provider-a", Kind: ProviderOpenCLIP, DisplayName: "Provider A",
			ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`)},
	}
	spaces := []SpaceDefinition{
		{ProviderKey: "provider-b", Key: "space-b", Version: 2, DisplayName: "Space B",
			ModelID: "model-b", ModelRevision: "revision-b", Dimension: 256, NativeDimension: 512,
			AdapterContract: "contract-v1", PreprocessingDigest: strings.Repeat("d", 64),
			InputRecipeKey: "catalogue", InputFormatKey: "jpeg", QueryInstruction: "query",
			DocumentInstruction: "document", DefinitionDigest: strings.Repeat("f", 64)},
		{ProviderKey: "provider-a", Key: "space-a", Version: 1, DisplayName: "Space A",
			ModelID: "model-a", ModelRevision: "revision-a", Dimension: 128, NativeDimension: 128,
			AdapterContract: "contract-v1", PreprocessingDigest: strings.Repeat("c", 64),
			InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: strings.Repeat("e", 64)},
	}

	want, err := canonicalDefinitionSetDigest(providers, spaces)
	if err != nil {
		t.Fatal(err)
	}
	reordered, err := canonicalDefinitionSetDigest(
		[]ProviderDefinition{providers[1], providers[0]},
		[]SpaceDefinition{spaces[1], spaces[0]},
	)
	if err != nil || reordered != want {
		t.Fatalf("reordered digest = %q, %v; want %q", reordered, err, want)
	}

	providerDisplay := append([]ProviderDefinition(nil), providers...)
	providerDisplay[0].DisplayName = "Changed provider"
	providerCapabilities := append([]ProviderDefinition(nil), providers...)
	providerCapabilities[0].Capabilities = json.RawMessage(`{"image":false,"text":true}`)
	spaceDisplay := append([]SpaceDefinition(nil), spaces...)
	spaceDisplay[0].DisplayName = "Changed space"
	for name, candidate := range map[string]struct {
		providers []ProviderDefinition
		spaces    []SpaceDefinition
	}{
		"provider display":      {providerDisplay, spaces},
		"provider capabilities": {providerCapabilities, spaces},
		"space display":         {providers, spaceDisplay},
	} {
		t.Run(name, func(t *testing.T) {
			digest, digestErr := canonicalDefinitionSetDigest(candidate.providers, candidate.spaces)
			if digestErr != nil {
				t.Fatal(digestErr)
			}
			if digest == want {
				t.Fatalf("%s change did not affect definition-set digest", name)
			}
		})
	}
}

func TestSearchOptionsDeduplicateLibraries(t *testing.T) {
	t.Parallel()
	id := "00000000-0000-4000-8000-000000000001"
	options, err := normalizeSearchOptions(SearchOptions{LibraryIDs: []string{id, id}})
	if err != nil || len(options.LibraryIDs) != 1 || options.Limit != DefaultSearchLimit {
		t.Fatalf("options = %+v, err=%v", options, err)
	}
}

func TestProviderConfigDigestIsWirePrivate(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	spaceDocument, err := json.Marshal(Space{ID: "space", ProviderConfigDigest: digest})
	if err != nil {
		t.Fatal(err)
	}
	runDocument, err := json.Marshal(Run{ID: "run", Space: Space{ProviderConfigDigest: digest}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(spaceDocument), digest) || strings.Contains(string(runDocument), digest) ||
		strings.Contains(string(spaceDocument), "provider_config_digest") ||
		strings.Contains(string(runDocument), "provider_config_digest") {
		t.Fatalf("provider config digest escaped JSON: space=%s run=%s", spaceDocument, runDocument)
	}
}

func TestNormalizeResultScopeQueryUsesNFCAndRejectsControls(t *testing.T) {
	t.Parallel()
	query, err := normalizeResultScopeQuery("  cafe\u0301  ")
	if err != nil || query != "café" {
		t.Fatalf("normalizeResultScopeQuery() = %q, %v", query, err)
	}
	for _, value := range []string{"", "safe\nquery", "safe\x00query"} {
		if _, err := normalizeResultScopeQuery(value); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("normalizeResultScopeQuery(%q) error = %v, want ErrInvalidInput", value, err)
		}
	}
	if _, err := normalizeResultScopeQuery(strings.Repeat("a", 256)); err != nil {
		t.Fatalf("256-rune query error = %v", err)
	}
	if _, err := normalizeResultScopeQuery(strings.Repeat("😀", 256)); err != nil {
		t.Fatalf("1024-byte query error = %v", err)
	}
	for name, value := range map[string]string{
		"runes": strings.Repeat("a", 257),
		"bytes": strings.Repeat("😀", 257), // 257 runes, 1028 UTF-8 bytes.
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := normalizeResultScopeQuery(value); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("oversized query error = %v, want ErrInvalidInput", err)
			}
		})
	}
}
