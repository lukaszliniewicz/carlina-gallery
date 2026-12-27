package catalog

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const automaticV2FixtureRevisionID = "12345678-1234-4000-8000-000000000001"

func TestAutomaticV2RecommendedSchedulesOnlyRequiredFirstPaintAndBrowsing(t *testing.T) {
	t.Parallel()

	policy, err := parseAutomaticV2Policy(
		"recommended", "avif", "jpeg", "catalogue", true, false, "jpeg", "balanced",
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := derivativepolicy.Automatic(automaticV2TestSource(imageformat.FormatJPEG, 6000, 4000, 6000, 4000, 1), policy)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := automaticV2ScheduledVariants(plan, automaticV2TestVariants(plan))
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]int16{
		"catalogue:jpeg": 700,
		"dense:jpeg":     600,
		"micro:jpeg":     500,
		"screen:avif":    400,
	}
	if got := automaticV2VariantPriorities(variants); !sameAutomaticV2Priorities(got, want) {
		t.Fatalf("scheduled v2 variants = %#v, want %#v", got, want)
	}
}

func TestAutomaticV2AdvancedJXLDoesNotScheduleAVIF(t *testing.T) {
	t.Parallel()

	policy, err := parseAutomaticV2Policy(
		"advanced", "jxl", "jxl", "on_demand", true, false, "jpeg", "maximum",
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := derivativepolicy.Automatic(automaticV2TestSource(imageformat.FormatTIFF, 6000, 4000, 6000, 4000, 1), policy)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := automaticV2ScheduledVariants(plan, automaticV2TestVariants(plan))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int16{
		"catalogue:jxl": 700,
		"dense:jxl":     600,
		"micro:jxl":     500,
		"screen:jxl":    400,
	}
	if got := automaticV2VariantPriorities(variants); !sameAutomaticV2Priorities(got, want) {
		t.Fatalf("scheduled advanced JXL variants = %#v, want %#v", got, want)
	}
}

func TestAutomaticV2RejectsMalformedPolicyAndVariantShape(t *testing.T) {
	t.Parallel()

	if _, err := parseAutomaticV2Policy(
		"recommended", "jxl", "jpeg", "catalogue", true, false, "jpeg", "balanced",
	); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("malformed recommended policy error = %v, want configuration conflict", err)
	}
	if _, err := parseAutomaticV2Policy(
		"advanced", "jxl", "jxl", "on_demand", true, false, "jpeg,avif", "balanced",
	); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("non-canonical fallback policy error = %v, want configuration conflict", err)
	}

	policy := derivativepolicy.Recommended()
	plan, err := derivativepolicy.Automatic(automaticV2TestSource(imageformat.FormatJPEG, 6000, 4000, 6000, 4000, 1), policy)
	if err != nil {
		t.Fatal(err)
	}
	variants := automaticV2TestVariants(plan)
	if _, err := automaticV2ScheduledVariants(plan, variants[:len(variants)-1]); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("missing v2 variant error = %v, want configuration conflict", err)
	}
	duplicated := append(append([]derivativeVariant(nil), variants...), variants[0])
	if _, err := automaticV2ScheduledVariants(plan, duplicated); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("duplicate v2 variant error = %v, want configuration conflict", err)
	}
	wrongShape := append([]derivativeVariant(nil), variants...)
	wrongShape[0].RecipeKey = "not_a_recipe"
	if _, err := automaticV2ScheduledVariants(plan, wrongShape); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("cross-shaped v2 variant error = %v, want configuration conflict", err)
	}
	wrongContract := append([]derivativeVariant(nil), variants...)
	wrongContract[0].GeneratorContract = "future-renderer-v99"
	if _, err := automaticV2ScheduledVariants(plan, wrongContract); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("wrong-contract v2 variant error = %v, want configuration conflict", err)
	}
}

func TestAutomaticV2SidecarVersionGate(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name           string
		policyVersion  int
		sidecarPresent bool
		wantConflict   bool
	}{
		{name: "v1 without sidecar remains legacy", policyVersion: 1, sidecarPresent: false},
		{name: "v2 without sidecar is rejected", policyVersion: 2, sidecarPresent: false, wantConflict: true},
		{name: "future version without sidecar is rejected", policyVersion: 3, sidecarPresent: false, wantConflict: true},
		{name: "v1 root cannot be paired with v2 sidecar", policyVersion: 1, sidecarPresent: true, wantConflict: true},
		{name: "v2 root with sidecar is accepted", policyVersion: 2, sidecarPresent: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := validateAutomaticV2SidecarVersion(test.policyVersion, test.sidecarPresent)
			if test.wantConflict {
				if !errors.Is(err, ErrConfigurationConflict) {
					t.Fatalf("validateAutomaticV2SidecarVersion(%d, %t) error = %v, want configuration conflict", test.policyVersion, test.sidecarPresent, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateAutomaticV2SidecarVersion(%d, %t) error = %v, want nil", test.policyVersion, test.sidecarPresent, err)
			}
		})
	}
}

func TestAutomaticV2SkipsEquivalentSmallSourceRenders(t *testing.T) {
	t.Parallel()

	policy, err := parseAutomaticV2Policy(
		"advanced", "jxl", "jxl", "on_demand", true, false, "jpeg", "balanced",
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := derivativepolicy.Automatic(automaticV2TestSource(imageformat.FormatJPEG, 96, 96, 96, 96, 1), policy)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := automaticV2ScheduledVariants(plan, automaticV2TestVariants(plan))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int16{
		"catalogue:jxl": 700,
		"dense:jxl":     600,
		"micro:jxl":     500,
	}
	if got := automaticV2VariantPriorities(variants); !sameAutomaticV2Priorities(got, want) {
		t.Fatalf("small-source scheduled variants = %#v, want %#v", got, want)
	}
	for _, decision := range plan.Decisions {
		if decision.RecipeKey == "screen" && decision.Format == derivativepolicy.FormatJXL {
			if decision.Action != derivativepolicy.ActionSkip || decision.EquivalentTo != "catalogue:jxl" {
				t.Fatalf("small screen decision = %+v, want skipped catalogue equivalent", decision)
			}
			return
		}
	}
	t.Fatal("small screen JXL decision was not planned")
}

func TestAutomaticV2SourceFactsPreserveInspectionDimensionsAndRawClass(t *testing.T) {
	t.Parallel()

	target := InspectionTarget{
		RevisionID:   automaticV2FixtureRevisionID,
		Bytes:        123_456,
		SourceFormat: imageformat.FormatNEF,
		SourceWidth:  6000,
		SourceHeight: 4000,
		Width:        4000,
		Height:       6000,
		Orientation:  6,
	}
	facts, err := automaticDerivativeSourceFacts(target)
	if err != nil {
		t.Fatal(err)
	}
	if facts.RevisionID != target.RevisionID || facts.Format != imageformat.FormatNEF || facts.Bytes != target.Bytes ||
		facts.SourceWidth != target.SourceWidth || facts.SourceHeight != target.SourceHeight ||
		facts.Width != target.Width || facts.Height != target.Height || facts.Orientation != target.Orientation ||
		facts.Class != derivativepolicy.ClassCameraRAW || facts.Alpha != derivativepolicy.FactUnknown ||
		facts.HDR != derivativepolicy.FactUnknown || facts.BitDepth != 0 || facts.ColorFamily != derivativepolicy.ColorUnknown ||
		facts.Transfer != derivativepolicy.TransferUnknown || facts.InputProfileSHA256 != "" {
		t.Fatalf("automatic source facts = %+v, want exact inspection facts and unknown fidelity", facts)
	}

	target.SourceFormat = imageformat.FormatTIFF
	facts, err = automaticDerivativeSourceFacts(target)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Class != derivativepolicy.ClassUnknown {
		t.Fatalf("generic TIFF class = %q, want %q", facts.Class, derivativepolicy.ClassUnknown)
	}
}

func automaticV2TestSource(format imageformat.Format, sourceWidth, sourceHeight, width, height, orientation int) derivativepolicy.SourceFacts {
	class := derivativepolicy.ClassUnknown
	if descriptor, ok := imageformat.Describe(format); ok && descriptor.Raw {
		class = derivativepolicy.ClassCameraRAW
	}
	return derivativepolicy.SourceFacts{
		RevisionID:   automaticV2FixtureRevisionID,
		Format:       format,
		Bytes:        123_456,
		SourceWidth:  sourceWidth,
		SourceHeight: sourceHeight,
		Width:        width,
		Height:       height,
		Orientation:  orientation,
		Alpha:        derivativepolicy.FactUnknown,
		HDR:          derivativepolicy.FactUnknown,
		Class:        class,
		ColorFamily:  derivativepolicy.ColorUnknown,
		Transfer:     derivativepolicy.TransferUnknown,
	}
}

func automaticV2TestVariants(plan derivativepolicy.Plan) []derivativeVariant {
	variants := make([]derivativeVariant, 0, len(plan.Decisions))
	for index, decision := range plan.Decisions {
		variants = append(variants, derivativeVariant{
			ID:                fmt.Sprintf("12345678-1234-4000-8000-%012x", index+1),
			RecipeKey:         decision.RecipeKey,
			FormatKey:         string(decision.Format),
			GeneratorContract: derivativepolicy.RenderContract,
		})
	}
	return variants
}

func automaticV2VariantPriorities(variants []derivativeVariant) map[string]int16 {
	priorities := make(map[string]int16, len(variants))
	for _, variant := range variants {
		priorities[variant.RecipeKey+":"+variant.FormatKey] = variant.Priority
	}
	return priorities
}

func sameAutomaticV2Priorities(left, right map[string]int16) bool {
	if len(left) != len(right) {
		return false
	}
	for key, priority := range left {
		if right[key] != priority {
			return false
		}
	}
	return true
}
