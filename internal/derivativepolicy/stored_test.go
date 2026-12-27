package derivativepolicy

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSelectionJSONUsesCanonicalV3OnboardingShape(t *testing.T) {
	recommended, err := json.Marshal(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	if string(recommended) != `{"mode":"recommended"}` {
		t.Fatalf("recommended JSON = %s", recommended)
	}
	advanced := Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
	}
	encoded, err := json.Marshal(advanced)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"mode":"advanced","preferred_format":"jxl","jpeg_compatibility":"on_demand","fallback_formats":["jpeg"],"quality":"balanced"}` {
		t.Fatalf("advanced JSON = %s", encoded)
	}
}

func TestValidateStoredV3RequiresEveryCanonicalWitness(t *testing.T) {
	selection := Selection{Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced}
	definition, err := Build(selection)
	if err != nil {
		t.Fatal(err)
	}
	input := StoredV3Input{
		RootVersion: Version, RootPolicyID: "policy-1", RootDefinitionDigest: definition.Digest,
		SidecarPolicyID: "policy-1", SelectionMode: string(selection.Mode), PreferredFormat: string(selection.PreferredFormat),
		CatalogueFormat: string(definition.Policy.CatalogueFormat), JPEGCompatibility: string(selection.JPEGCompatibility),
		FallbackFormats: definition.FallbackKey(), Quality: string(selection.Quality),
		CanonicalDefinition: string(definition.CanonicalJSON), SidecarDigest: definition.Digest,
	}
	if got, err := ValidateStoredV3(input); err != nil || got.Digest != definition.Digest || got.Key != "v3-"+definition.Digest {
		t.Fatalf("valid stored definition = %s, %v", got.Digest, err)
	}
	for name, mutate := range map[string]func(*StoredV3Input){
		"root version":    func(value *StoredV3Input) { value.RootVersion = V2Version },
		"cross wired id":  func(value *StoredV3Input) { value.SidecarPolicyID = "policy-2" },
		"wrong mode":      func(value *StoredV3Input) { value.SelectionMode = string(SelectionRecommended) },
		"wrong fallback":  func(value *StoredV3Input) { value.FallbackFormats = "jpeg,avif" },
		"canonical bytes": func(value *StoredV3Input) { value.CanonicalDefinition += " " },
		"digest":          func(value *StoredV3Input) { value.SidecarDigest = "0" + value.SidecarDigest[1:] },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := input
			mutate(&candidate)
			if _, err := ValidateStoredV3(candidate); !errors.Is(err, ErrStoredUnavailable) {
				t.Fatalf("ValidateStoredV3() error = %v, want unavailable", err)
			}
		})
	}
}

func TestValidateStoredV2UsesExactHistoricalWitnesses(t *testing.T) {
	selection := historicalV2Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		PrewarmBrowsing: true, FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
	}
	definition, err := buildHistoricalV2(selection)
	if err != nil {
		t.Fatal(err)
	}
	if definition.Policy.Version != V2Version || definition.Key != "v2-"+definition.Digest || len(definition.Recipes) != 7 || len(definition.Variants) != 21 {
		t.Fatalf("historical definition = %+v", definition)
	}
	input := StoredV2Input{
		RootVersion: V2Version, RootPolicyID: "policy-v2", RootDefinitionDigest: definition.Digest,
		SidecarPolicyID: "policy-v2", SelectionMode: string(selection.Mode), PreferredFormat: string(selection.PreferredFormat),
		CatalogueFormat: string(definition.Policy.CatalogueFormat), JPEGCompatibility: string(selection.JPEGCompatibility),
		PrewarmBrowsing: selection.PrewarmBrowsing, PrewarmFullScreen: selection.PrewarmFullScreen,
		FallbackFormats: definition.FallbackKey(), Quality: string(selection.Quality),
		CanonicalDefinition: string(definition.CanonicalJSON), SidecarDigest: definition.Digest,
	}
	if got, err := ValidateStoredV2(input); err != nil || got.Digest != definition.Digest || got.Key != definition.Key {
		t.Fatalf("valid historical definition = %s, %v", got.Digest, err)
	}
	for name, mutate := range map[string]func(*StoredV2Input){
		"root version":    func(value *StoredV2Input) { value.RootVersion = Version },
		"cross wired id":  func(value *StoredV2Input) { value.SidecarPolicyID = "policy-2" },
		"prewarm witness": func(value *StoredV2Input) { value.PrewarmBrowsing = false },
		"wrong fallback":  func(value *StoredV2Input) { value.FallbackFormats = "jpeg,avif" },
		"canonical bytes": func(value *StoredV2Input) { value.CanonicalDefinition += " " },
		"digest":          func(value *StoredV2Input) { value.SidecarDigest = "0" + value.SidecarDigest[1:] },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := input
			mutate(&candidate)
			if _, err := ValidateStoredV2(candidate); !errors.Is(err, ErrStoredUnavailable) {
				t.Fatalf("ValidateStoredV2() error = %v, want unavailable", err)
			}
		})
	}
}
