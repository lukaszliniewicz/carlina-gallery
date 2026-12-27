package catalog

import (
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestBackgroundServiceClassGroupsDoNotMixFirstPaintAndRichWork(t *testing.T) {
	variants := []derivativeVariant{
		{ID: "dense", RecipeKey: "dense", ServiceLevel: string(derivativepolicy.ServiceImmediateCatalogue)},
		{ID: "catalogue", RecipeKey: "catalogue", ServiceLevel: string(derivativepolicy.ServiceImmediateCatalogue)},
		{ID: "micro", RecipeKey: "micro", ServiceLevel: string(derivativepolicy.ServiceImmediateCatalogue)},
		{ID: "lightbox", RecipeKey: "lightbox", ServiceLevel: string(derivativepolicy.ServiceRichBackground)},
	}
	groups, err := backgroundServiceClassGroups(variants)
	if err != nil || len(groups) != 2 {
		t.Fatalf("groups = %+v, err=%v", groups, err)
	}
	if len(groups[0]) != 3 || groups[0][0].ID != "dense" || groups[0][1].ID != "catalogue" || groups[0][2].ID != "micro" {
		t.Fatalf("first-paint group = %+v", groups[0])
	}
	if len(groups[1]) != 1 || groups[1][0].ID != "lightbox" {
		t.Fatalf("rich group = %+v", groups[1])
	}
	if len(variants) != 4 || variants[3].ID != "lightbox" {
		t.Fatalf("input variants mutated = %+v", variants)
	}
	invalid := append([]derivativeVariant(nil), variants...)
	invalid[0].ServiceLevel = "browsing"
	if _, err = backgroundServiceClassGroups(invalid); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("mixed unsupported service class error=%v", err)
	}
}

func TestBackgroundVariantOrderPublishesDenseFallbackFirst(t *testing.T) {
	order := backgroundVariantOrder()
	if len(order) < 3 || order[0] != automaticV2VariantKey("dense", "jxl") {
		t.Fatalf("background variant order starts %+v", order[:min(3, len(order))])
	}
}

func TestCanonicalReviewPregenerationTargetsSortsAndRejectsDuplicates(t *testing.T) {
	targets := []ReviewPregenerationTarget{
		{AssetID: "00000000-0000-4000-8000-000000000002", RevisionID: "00000000-0000-4000-8000-000000000002", Recipe: "lightbox", Format: "jpeg"},
		{AssetID: "00000000-0000-4000-8000-000000000001", RevisionID: "00000000-0000-4000-8000-000000000001", Recipe: "lightbox", Format: "avif"},
	}
	canonical, err := canonicalReviewPregenerationTargets(targets)
	if err != nil || canonical[0].AssetID != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("canonical targets = %+v, err=%v", canonical, err)
	}
	if _, err = canonicalReviewPregenerationTargets(append(targets, targets[0])); err != ErrReviewPregenerationInvalidInput {
		t.Fatalf("duplicate target error = %v", err)
	}
}

func TestNormalizeBackgroundProfileUsesScheduleBudgetAndEmptyAllLists(t *testing.T) {
	profile, err := normalizeBackgroundProfile(BackgroundPregenerationProfile{
		Mode: "all", RecentDays: 30, RecentLimit: 120, LightboxRecentLimit: 60,
		MaxOutstanding: 64, MaxSchedulePerPass: 8,
	})
	if err != nil || len(profile.Recipes) != 0 || len(profile.Formats) != 0 {
		t.Fatalf("all profile = %+v, err=%v", profile, err)
	}
	profile.Mode = "selected"
	profile.Recipes = []string{"dense"}
	profile.Formats = []string{"avif"}
	if _, err = normalizeBackgroundProfile(profile); err != nil {
		t.Fatalf("selected profile error = %v", err)
	}
	profile.MaxSchedulePerPass = 0
	if _, err = normalizeBackgroundProfile(profile); err != ErrBackgroundPregenerationInvalidInput {
		t.Fatalf("invalid schedule budget error = %v", err)
	}
}

func TestBackgroundAllowedV3VariantsUsesActiveRecipeFormats(t *testing.T) {
	allowed, err := backgroundAllowedV3Variants(
		derivativepolicy.Recommended(),
		[]string{"micro", "lightbox"}, []string{"avif", "jpeg"}, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		automaticV2VariantKey("micro", "jpeg"),
		automaticV2VariantKey("lightbox", "avif"),
		automaticV2VariantKey("lightbox", "jpeg"),
	} {
		if _, ok := allowed[key]; !ok {
			t.Fatalf("active background variant %q was omitted: %+v", key, allowed)
		}
	}
	if _, ok := allowed[automaticV2VariantKey("micro", "avif")]; ok {
		t.Fatalf("catalogue recipe admitted browsing-only AVIF: %+v", allowed)
	}
	if _, ok := allowed[automaticV2VariantKey("lightbox", "jxl")]; ok {
		t.Fatalf("Recommended policy admitted unselected JXL: %+v", allowed)
	}
}

func TestNormalizeBackgroundPolicyProfileRequiresEmptySelections(t *testing.T) {
	profile := BackgroundPregenerationProfile{Mode: " POLICY ", RecentDays: 30, RecentLimit: 1000,
		LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2}
	normalized, err := normalizeBackgroundProfile(profile)
	if err != nil || normalized.Mode != "policy" || len(normalized.Recipes) != 0 || len(normalized.Formats) != 0 {
		t.Fatalf("policy normalization = %+v, %v", normalized, err)
	}
	for _, invalid := range []BackgroundPregenerationProfile{
		{Mode: "policy", Recipes: []string{"catalogue"}, RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2},
		{Mode: "policy", Formats: []string{"jpeg"}, RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2},
		{Mode: "unknown", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2},
	} {
		if _, err := normalizeBackgroundProfile(invalid); !errors.Is(err, ErrBackgroundPregenerationInvalidInput) {
			t.Fatalf("invalid policy profile admitted: %+v, %v", invalid, err)
		}
	}
}

func TestBackgroundPolicyV3VariantsUsesPrimaryCodecsOnly(t *testing.T) {
	for _, test := range []struct {
		name     string
		policy   derivativepolicy.Policy
		lightbox bool
		want     []string
	}{
		{"recommended", derivativepolicy.Recommended(), true, []string{"catalogue:jpeg", "dense:jpeg", "micro:jpeg", "lightbox:avif"}},
		{"recommended-small-only", derivativepolicy.Recommended(), false, []string{"catalogue:jpeg", "dense:jpeg", "micro:jpeg"}},
		{"advanced-jxl-with-jpeg-fallback", derivativepolicy.Policy{Version: derivativepolicy.Version, PreferredBrowsingFormat: derivativepolicy.FormatJXL, CatalogueFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGOnDemand, OnDemandFallbacks: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced}, true, []string{"catalogue:jxl", "dense:jxl", "micro:jxl", "lightbox:jxl"}},
		{"advanced-avif-with-jpeg-fallback", derivativepolicy.Policy{Version: derivativepolicy.Version, PreferredBrowsingFormat: derivativepolicy.FormatAVIF, CatalogueFormat: derivativepolicy.FormatAVIF, JPEGCompatibility: derivativepolicy.JPEGOnDemand, OnDemandFallbacks: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced}, true, []string{"catalogue:avif", "dense:avif", "micro:avif", "lightbox:avif"}},
		{"explicit-small-jpeg", derivativepolicy.Policy{Version: derivativepolicy.Version, PreferredBrowsingFormat: derivativepolicy.FormatJXL, CatalogueFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGCatalogue, OnDemandFallbacks: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced}, true, []string{"catalogue:jxl", "catalogue:jpeg", "dense:jxl", "dense:jpeg", "micro:jxl", "micro:jpeg", "lightbox:jxl"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			allowed, err := backgroundPolicyV3Variants(test.policy, test.lightbox)
			if err != nil {
				t.Fatal(err)
			}
			if len(allowed) != len(test.want) {
				t.Fatalf("targets = %+v, want %v", allowed, test.want)
			}
			for _, name := range test.want {
				parts := strings.SplitN(name, ":", 2)
				value, ok := allowed[automaticV2VariantKey(parts[0], parts[1])]
				if !ok {
					t.Fatalf("missing primary target %q: %+v", name, allowed)
				}
				service := string(derivativepolicy.ServiceImmediateCatalogue)
				if parts[0] == "lightbox" {
					service = string(derivativepolicy.ServiceRichBackground)
				}
				if value.ServiceLevel != service {
					t.Fatalf("target %q service = %q", name, value.ServiceLevel)
				}
			}
		})
	}
	if _, err := backgroundPolicyV3Variants(derivativepolicy.Policy{Version: 2}, true); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("historical policy admitted: %v", err)
	}
}

func TestNormalizeBackgroundRefinementRequiresEmptySelections(t *testing.T) {
	profile := BackgroundPregenerationProfile{Mode: " POLICY_REFINEMENT ", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2}
	got, err := normalizeBackgroundProfile(profile)
	if err != nil || got.Mode != "policy_refinement" {
		t.Fatalf("refinement profile=%+v, %v", got, err)
	}
	for _, recipes := range []bool{true, false} {
		bad := got
		if recipes {
			bad.Recipes = []string{"micro"}
		} else {
			bad.Formats = []string{"jpeg"}
		}
		if _, err := normalizeBackgroundProfile(bad); !errors.Is(err, ErrBackgroundPregenerationInvalidInput) {
			t.Fatalf("nonempty refinement selection admitted: %v", err)
		}
	}
}

func TestBackgroundPreparationVariantsPreservePhaseAndPriorities(t *testing.T) {
	policy := derivativepolicy.Recommended()
	plan, err := derivativepolicy.Prepare(automaticV2TestSource(imageformat.FormatJPEG, 6000, 4000, 6000, 4000, 1), policy, derivativepolicy.PreparationFollowPolicy)
	if err != nil {
		t.Fatal(err)
	}
	stored := make(map[string]derivativeVariant)
	for _, decision := range append(append([]derivativepolicy.Decision(nil), plan.Initial...), plan.Final...) {
		stored[automaticV2VariantKey(decision.RecipeKey, string(decision.Format))] = derivativeVariant{RecipeKey: decision.RecipeKey, FormatKey: string(decision.Format), GeneratorContract: derivativepolicy.RenderContract}
	}
	for _, phase := range [][]derivativepolicy.Decision{plan.Initial, plan.Final} {
		got, err := backgroundPreparationVariants(phase, stored)
		if err != nil || len(got) != len(phase) {
			t.Fatalf("phase variants=%+v, %v", got, err)
		}
		for i, variant := range got {
			want := int16(100)
			if phase[i].Service == derivativepolicy.ServiceImmediateCatalogue {
				want, err = automaticV2JobPriority(phase[i].RecipeKey)
				if err != nil {
					t.Fatal(err)
				}
			}
			if variant.Priority != want || variant.ServiceLevel != string(phase[i].Service) || int(variant.Ordinal) != i {
				t.Fatalf("phase scheduling=%+v", variant)
			}
		}
	}
	delete(stored, automaticV2VariantKey("micro", "jpeg"))
	if _, err := backgroundPreparationVariants(plan.Initial, stored); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("missing validated variant admitted: %v", err)
	}
}
