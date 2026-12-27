package derivativepolicy

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestPrepareRecommendedCreatesQuickInitialAndCompatibleFinalTargets(t *testing.T) {
	policy := Recommended()
	originalPolicy := policy
	originalPolicy.OnDemandFallbacks = append([]OutputFormat(nil), policy.OnDemandFallbacks...)
	plan, err := Prepare(testSource(imageformat.FormatJPEG, 4000, 3000), policy)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(policy, originalPolicy) {
		t.Fatalf("preparation mutated policy: got %+v, want %+v", policy, originalPolicy)
	}
	assertPreparationTargets(t, plan.Initial, []OutputFormat{FormatJPEG})
	assertPreparationTargets(t, plan.Final, []OutputFormat{FormatAVIF, FormatJPEG})
	for _, decision := range plan.Initial {
		if decision.Action != ActionGenerate || decision.Service != ServiceImmediateCatalogue ||
			decision.Retention != RetentionPolicyRequired || decision.Consumer != ConsumerCompatibility {
			t.Errorf("initial decision = %+v", decision)
		}
	}
	for index, decision := range plan.Final {
		wantConsumer := ConsumerPreferredUI
		if decision.Format == FormatJPEG {
			wantConsumer = ConsumerCompatibility
		}
		if decision.Action != ActionGenerate || decision.Service != ServiceRichBackground ||
			decision.Retention != RetentionPolicyRequired || decision.Consumer != wantConsumer {
			t.Errorf("final decision = %+v", decision)
		}
		if decision.Format == FormatJPEG && plan.Initial[index%len(preparationRecipeOrder)].RenderKey != decision.RenderKey {
			t.Errorf("common JPEG target %s has different initial and final render keys", decision.RecipeKey)
		}
	}
	if again, err := Prepare(testSource(imageformat.FormatJPEG, 4000, 3000), policy); err != nil || !reflect.DeepEqual(plan, again) {
		t.Fatalf("repeated plan = %+v, %v; first plan = %+v", again, err, plan)
	}
}

func TestPrepareAdvancedJXLStartsWithTheChosenFormat(t *testing.T) {
	policy := preparationTestPolicy(FormatJXL, JPEGOnDemand)

	chosen, err := Prepare(testSource(imageformat.FormatJPEG, 3200, 2400), policy)
	if err != nil {
		t.Fatal(err)
	}
	assertPreparationTargets(t, chosen.Initial, []OutputFormat{FormatJXL})
	assertPreparationTargets(t, chosen.Final, []OutputFormat{FormatJXL})
	for _, decision := range chosen.Initial {
		if decision.Retention != RetentionPolicyRequired {
			t.Errorf("initial chosen-format target is not retained: %+v", decision)
		}
	}
}

func TestPrepareExplicitCatalogueJPEGCompatibilityRetainsQuickTargets(t *testing.T) {
	policy := preparationTestPolicy(FormatJXL, JPEGCatalogue)
	policy.CatalogueFormat = FormatJPEG
	plan, err := Prepare(testSource(imageformat.FormatJPEG, 3200, 2400), policy)
	if err != nil {
		t.Fatal(err)
	}
	assertPreparationTargets(t, plan.Initial, []OutputFormat{FormatJPEG})
	assertPreparationTargets(t, plan.Final, []OutputFormat{FormatJXL, FormatJPEG})
	for _, decision := range plan.Initial {
		if decision.Retention != RetentionPolicyRequired {
			t.Errorf("catalogue-compatible initial JPEG target is not retained: %+v", decision)
		}
	}
}

func TestPreparePreferredJPEGReusesRenderKeysAndDeduplicatesCompatibility(t *testing.T) {
	policy := preparationTestPolicy(FormatJPEG, JPEGCatalogue)
	plan, err := Prepare(testSource(imageformat.FormatJPEG, 2500, 1800), policy)
	if err != nil {
		t.Fatal(err)
	}
	assertPreparationTargets(t, plan.Initial, []OutputFormat{FormatJPEG})
	assertPreparationTargets(t, plan.Final, []OutputFormat{FormatJPEG})
	for index, initial := range plan.Initial {
		if plan.Final[index].RecipeKey != initial.RecipeKey || plan.Final[index].RenderKey != initial.RenderKey {
			t.Errorf("preferred JPEG target differs between phases: initial=%+v final=%+v", initial, plan.Final[index])
		}
	}
}

func TestPreparationFormatOrderStartsWithPreferredThenQuickFormat(t *testing.T) {
	catalogue, browsing, err := PreparationFormatOrder(Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if want := []OutputFormat{FormatAVIF, FormatJPEG}; !reflect.DeepEqual(catalogue, want) {
		t.Errorf("catalogue order = %v, want %v", catalogue, want)
	}
	if want := []OutputFormat{FormatAVIF, FormatJPEG}; !reflect.DeepEqual(browsing, want) {
		t.Errorf("browsing order = %v, want policy order %v", browsing, want)
	}

	policy := preparationTestPolicy(FormatJXL, JPEGOnDemand)
	catalogue, browsing, err = PreparationFormatOrder(policy)
	if err != nil {
		t.Fatal(err)
	}
	want := []OutputFormat{FormatJXL, FormatAVIF, FormatJPEG}
	if !reflect.DeepEqual(catalogue, want) || !reflect.DeepEqual(browsing, want) {
		t.Errorf("advanced format order = catalogue %v browsing %v, want %v", catalogue, browsing, want)
	}
}

func TestPrepareGeometryAndRenderKeysUseExistingExactPlanner(t *testing.T) {
	policy := Recommended()
	for _, test := range []struct {
		name   string
		width  int
		height int
	}{
		{name: "portrait", width: 2048, height: 3072},
		{name: "landscape", width: 4000, height: 3000},
		{name: "small source", width: 80, height: 60},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := testSource(imageformat.FormatJPEG, test.width, test.height)
			plan, err := Prepare(source, policy)
			if err != nil {
				t.Fatal(err)
			}
			for _, phase := range [][]Decision{plan.Initial, plan.Final} {
				for _, decision := range phase {
					exact, err := Exact(source, policy, []Request{{
						RecipeKey: decision.RecipeKey, Format: decision.Format, Consumer: decision.Consumer,
					}})
					if err != nil {
						t.Fatalf("Exact(%s, %s): %v", decision.RecipeKey, decision.Format, err)
					}
					want := exact.Decisions[0]
					if decision.RenderKey != want.RenderKey || decision.OutputWidth != want.OutputWidth || decision.OutputHeight != want.OutputHeight {
						t.Errorf("preparation geometry/key = %s %dx%d, want exact planner %s %dx%d", decision.RenderKey, decision.OutputWidth, decision.OutputHeight, want.RenderKey, want.OutputWidth, want.OutputHeight)
					}
					if test.name == "small source" && (decision.OutputWidth > test.width || decision.OutputHeight > test.height) {
						t.Errorf("small source was upscaled: %+v", decision)
					}
				}
			}
		})
	}
}

func TestPreparationRejectsInvalidPolicyAndSource(t *testing.T) {
	source := testSource(imageformat.FormatJPEG, 1000, 800)
	invalidPolicy := Recommended()
	invalidPolicy.Version = V2Version
	if _, err := Prepare(source, invalidPolicy); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("non-v3 preparation policy error = %v", err)
	}
	if _, _, err := PreparationFormatOrder(invalidPolicy); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("non-v3 format-order policy error = %v", err)
	}
	if _, err := Prepare(SourceFacts{}, Recommended()); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("invalid source error = %v", err)
	}
}

func TestPreparationFormatOrderRejectsNoncanonicalFallbackNegotiation(t *testing.T) {
	policy := preparationTestPolicy(FormatJXL, JPEGOnDemand)
	policy.OnDemandFallbacks = []OutputFormat{FormatJPEG, FormatAVIF}
	if _, _, err := PreparationFormatOrder(policy); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("noncanonical fallback error = %v", err)
	}
}

func assertPreparationTargets(t *testing.T, decisions []Decision, formats []OutputFormat) {
	t.Helper()
	var want []preparationTarget
	for _, format := range formats {
		for _, recipe := range []string{"catalogue", "dense", "micro"} {
			want = append(want, preparationTarget{recipe: recipe, format: format})
		}
	}
	if len(decisions) != len(want) {
		t.Fatalf("got %d decisions, want %d: %+v", len(decisions), len(want), decisions)
	}
	seen := make(map[string]struct{}, len(decisions))
	for index, target := range want {
		decision := decisions[index]
		if decision.RecipeKey != target.recipe || decision.Format != target.format {
			t.Errorf("target %d = %s:%s, want %s:%s", index, decision.RecipeKey, decision.Format, target.recipe, target.format)
		}
		key := preparationTargetKey(target)
		if _, exists := seen[key]; exists {
			t.Errorf("duplicate expected target %s:%s", target.recipe, target.format)
		}
		seen[key] = struct{}{}
	}
}

func preparationTestPolicy(preferred OutputFormat, compatibility JPEGCompatibility) Policy {
	fallbacks := []OutputFormat(nil)
	switch preferred {
	case FormatJXL:
		fallbacks = []OutputFormat{FormatAVIF, FormatJPEG}
	case FormatAVIF:
		fallbacks = []OutputFormat{FormatJXL, FormatJPEG}
	}
	return Policy{
		Version: Version, PreferredBrowsingFormat: preferred, CatalogueFormat: preferred,
		JPEGCompatibility: compatibility, OnDemandFallbacks: fallbacks, Quality: QualityBalanced,
	}
}
