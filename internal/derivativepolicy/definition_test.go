package derivativepolicy

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildRecommendedDefinitionGolden(t *testing.T) {
	t.Parallel()

	definition, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	if definition.Mode != SelectionRecommended || definition.Policy.Version != Version ||
		definition.Policy.PreferredBrowsingFormat != FormatAVIF || definition.Policy.CatalogueFormat != FormatJPEG ||
		definition.Policy.JPEGCompatibility != JPEGCatalogue || definition.Policy.PrewarmBrowsing ||
		definition.Policy.PrewarmFullScreen || definition.Policy.Quality != QualityBalanced ||
		len(definition.Policy.OnDemandFallbacks) != 1 || definition.Policy.OnDemandFallbacks[0] != FormatJPEG ||
		definition.Key != "v3-"+definition.Digest || definition.Name != "Recommended adaptive" ||
		len(definition.Digest) != 64 || len(definition.Recipes) != 6 || len(definition.Formats) != 3 || len(definition.Variants) != 18 {
		t.Fatalf("recommended definition = %+v", definition)
	}
	if got := string(definition.CanonicalJSON); !strings.HasPrefix(got, `{"version":3,"render_contract":"libvips-v1","mode":"recommended","preferred_format":"avif","catalogue_format":"jpeg","jpeg_compatibility":"catalogue","fallback_formats":["jpeg"],"quality":"balanced","recipes":[`) {
		t.Fatalf("canonical definition prefix = %q", got)
	}
	wantRecipes := []RecipeSpec{
		{Key: "micro", Width: 96, Height: 96, Fit: "cover", SortOrder: 10},
		{Key: "dense", Width: 320, Height: 320, Fit: "cover", SortOrder: 20},
		{Key: "tile", Width: 768, Height: 768, Fit: "cover", SortOrder: 30},
		{Key: "catalogue", Width: 768, Height: 768, Fit: "contain", SortOrder: 40},
		{Key: "lightbox", Width: 1440, Height: 1440, Fit: "contain", SortOrder: 50},
		{Key: "screen", Width: 2560, Height: 2560, Fit: "contain", SortOrder: 60},
	}
	for index, want := range wantRecipes {
		got := definition.Recipes[index]
		if got != want {
			t.Fatalf("recipe[%d] = %+v, want %+v", index, got, want)
		}
	}
	for _, variant := range definition.Variants {
		if variant.GenerationMode != "on_demand" || variant.RenderContract != RenderContract {
			t.Fatalf("v3 persistence must keep every variant on demand: %+v", variant)
		}
		if variant.RecipeKey == "zoom" {
			t.Fatalf("ordinary v3 policy must not define a zoom variant: %+v", variant)
		}
	}
	for _, recipe := range definition.Recipes {
		count := 0
		for _, variant := range definition.Variants {
			if variant.RecipeKey == recipe.Key {
				count++
			}
		}
		if count != len(definition.Formats) {
			t.Fatalf("recipe %q has %d variants, want %d", recipe.Key, count, len(definition.Formats))
		}
	}
}

func TestBuildIsDeterministicAndCanonicalizesNothing(t *testing.T) {
	t.Parallel()

	selection := Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		FallbackFormats: []OutputFormat{FormatAVIF, FormatJPEG}, Quality: QualityMaximum,
	}
	first, err := Build(selection)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Build(selection)
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest != second.Digest || string(first.CanonicalJSON) != string(second.CanonicalJSON) ||
		first.Policy.CatalogueFormat != FormatJXL || first.FallbackKey() != "avif,jpeg" {
		t.Fatalf("definition is not deterministic: first=%+v second=%+v", first, second)
	}
	selection.FallbackFormats = []OutputFormat{FormatJPEG, FormatAVIF}
	if _, err := Build(selection); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("noncanonical fallback order error = %v", err)
	}
}

func TestBuildRejectsInvalidSelections(t *testing.T) {
	t.Parallel()

	tests := []Selection{
		{},
		{Mode: SelectionRecommended, Quality: QualityBalanced},
		{Mode: SelectionAdvanced, PreferredFormat: FormatAVIF, JPEGCompatibility: JPEGCatalogue, Quality: QualityBalanced},
		{Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
			FallbackFormats: []OutputFormat{FormatAVIF}, Quality: QualityBalanced},
		{Mode: SelectionAdvanced, PreferredFormat: FormatJPEG, JPEGCompatibility: JPEGOnDemand,
			FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced},
	}
	for _, selection := range tests {
		if _, err := Build(selection); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("Build(%+v) error = %v, want invalid plan", selection, err)
		}
	}
}
