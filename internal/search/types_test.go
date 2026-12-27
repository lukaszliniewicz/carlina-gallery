package search

import (
	"encoding/json"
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

// A model that is not the search service of the gallery counts as external, also
// when somebody forgets to say so.
func TestOtherProvidersAreExternal(t *testing.T) {
	for _, kind := range []ProviderKind{ProviderVertex, ProviderLlamaCPP, ProviderOpenAIMultimodal} {
		definition, err := normalizeProviderDefinition(ProviderDefinition{Key: "synthetic", Kind: kind, DisplayName: "Synthetic", ConfigDigest: strings.Repeat("a", 64)})
		if err != nil || !definition.RequiresDisclosure {
			t.Errorf("%s = %+v, %v", kind, definition, err)
		}
	}
}
