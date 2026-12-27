package derivativepolicy

import (
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestRecommendedAutomaticPlanKeepsOnlyCatalogueOutputsEager(t *testing.T) {
	t.Parallel()

	plan, err := Automatic(testSource(imageformat.FormatJPEG, 6000, 4000), Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Version != Version || len(plan.Decisions) != 18 {
		t.Fatalf("plan = %+v", plan)
	}
	wantGenerate := map[string]Reason{
		"catalogue:jpeg": ReasonRequiredCatalogue,
		"dense:jpeg":     ReasonRequiredCatalogue,
		"micro:jpeg":     ReasonRequiredCatalogue,
	}
	for _, decision := range plan.Decisions {
		key := decision.RecipeKey + ":" + string(decision.Format)
		wantReason, wanted := wantGenerate[key]
		if wanted {
			if decision.Action != ActionGenerate || decision.Reason != wantReason ||
				decision.Retention != RetentionPolicyRequired || len(decision.RenderKey) != 64 {
				t.Fatalf("decision %s = %+v", key, decision)
			}
			delete(wantGenerate, key)
			continue
		}
		if decision.Action == ActionGenerate {
			t.Fatalf("unexpected automatic generation: %+v", decision)
		}
	}
	if len(wantGenerate) != 0 {
		t.Fatalf("missing generated decisions: %+v", wantGenerate)
	}
	if plan.Decisions[0].RecipeKey != "catalogue" || plan.Decisions[0].Format != FormatJPEG {
		t.Fatalf("first publication = %+v", plan.Decisions[0])
	}
	for _, decision := range plan.Decisions {
		if decision.RecipeKey == "zoom" {
			t.Fatalf("v3 automatic plan must not contain zoom: %+v", decision)
		}
	}
}

func TestAdvancedJXLPlanDefersJPEGUntilExactDependency(t *testing.T) {
	t.Parallel()

	policy := Policy{
		Version: Version, PreferredBrowsingFormat: FormatJXL,
		CatalogueFormat:   FormatJXL,
		JPEGCompatibility: JPEGOnDemand,
		OnDemandFallbacks: []OutputFormat{FormatJPEG}, Quality: QualityMaximum,
	}
	plan, err := Automatic(testSource(imageformat.FormatNEF, 8256, 5504), policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range plan.Decisions {
		if decision.Action == ActionGenerate && decision.Format != FormatJXL {
			t.Fatalf("advanced plan generated non-JXL work: %+v", decision)
		}
		if decision.Format == FormatAVIF && decision.Action != ActionDefer {
			t.Fatalf("advanced plan scheduled AVIF: %+v", decision)
		}
	}
	exact, err := Exact(testSource(imageformat.FormatNEF, 8256, 5504), policy, []Request{
		{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerAI},
		{RecipeKey: "lightbox", Format: FormatJPEG, Consumer: ConsumerOCR},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range exact.Decisions {
		if decision.Action != ActionGenerate || decision.Reason != ReasonExactConsumer ||
			decision.Service != ServiceFeatureDependency || decision.Retention != RetentionPolicyRequired {
			t.Fatalf("exact dependency = %+v", decision)
		}
	}
}

func TestBrowserDerivativeNegotiationIsClosedAndRecipeAware(t *testing.T) {
	t.Parallel()

	legacy := LegacyBrowserDerivativeNegotiation()
	if legacy.PolicyVersion != 1 ||
		strings.Join(outputFormatStrings(legacy.CatalogueFormats), ",") != "jxl,avif,jpeg" ||
		strings.Join(outputFormatStrings(legacy.BrowsingFormats), ",") != "jxl,avif,jpeg" {
		t.Fatalf("legacy negotiation = %+v", legacy)
	}

	policy := Policy{
		Version: Version, PreferredBrowsingFormat: FormatJXL, CatalogueFormat: FormatJXL,
		JPEGCompatibility: JPEGOnDemand, OnDemandFallbacks: []OutputFormat{FormatAVIF, FormatJPEG},
		Quality: QualityBalanced,
	}
	negotiation, err := DeriveBrowserDerivativeNegotiation(policy)
	if err != nil {
		t.Fatal(err)
	}
	if negotiation.PolicyVersion != Version ||
		strings.Join(outputFormatStrings(negotiation.CatalogueFormats), ",") != "jxl,avif,jpeg" ||
		strings.Join(outputFormatStrings(negotiation.BrowsingFormats), ",") != "jxl,avif,jpeg" {
		t.Fatalf("negotiation = %+v", negotiation)
	}
	for _, request := range []struct {
		recipe string
		format OutputFormat
		allow  bool
	}{
		{recipe: "micro", format: FormatAVIF, allow: true},
		{recipe: "tile", format: FormatJPEG, allow: true},
		{recipe: "screen", format: FormatJXL, allow: true},
		{recipe: "lightbox", format: FormatAVIF, allow: true},
		{recipe: "zoom", format: FormatJPEG, allow: false},
		{recipe: "unknown", format: FormatJPEG, allow: false},
	} {
		if got := negotiation.AllowsRecipeFormat(request.recipe, request.format); got != request.allow {
			t.Errorf("AllowsRecipeFormat(%q, %q) = %t, want %t", request.recipe, request.format, got, request.allow)
		}
	}
	malformed := policy
	malformed.OnDemandFallbacks = []OutputFormat{FormatJPEG, FormatAVIF}
	if _, err := DeriveBrowserDerivativeNegotiation(malformed); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("noncanonical browser fallback error = %v", err)
	}
}

func TestSmallSourceDoesNotUpscaleDeferredContainRenditions(t *testing.T) {
	t.Parallel()

	policy := Policy{
		Version: Version, PreferredBrowsingFormat: FormatJXL,
		CatalogueFormat:   FormatJXL,
		JPEGCompatibility: JPEGOnDemand,
		OnDemandFallbacks: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
	}
	plan, err := Automatic(testSource(imageformat.FormatJXL, 640, 480), policy)
	if err != nil {
		t.Fatal(err)
	}
	var catalogue, screen, lightbox Decision
	for _, decision := range plan.Decisions {
		switch decision.RecipeKey + ":" + string(decision.Format) {
		case "catalogue:jxl":
			catalogue = decision
		case "screen:jxl":
			screen = decision
		case "lightbox:jxl":
			lightbox = decision
		}
	}
	if catalogue.Action != ActionGenerate || catalogue.OutputWidth != 640 || catalogue.OutputHeight != 480 {
		t.Fatalf("catalogue = %+v", catalogue)
	}
	for _, decision := range []Decision{screen, lightbox} {
		if decision.Action != ActionDefer || decision.Reason != ReasonPolicyOnDemand {
			t.Fatalf("non-catalogue decision = %+v; catalogue=%+v", decision, catalogue)
		}
		if decision.OutputWidth > 640 || decision.OutputHeight > 480 {
			t.Fatalf("small source was upscaled: %+v", decision)
		}
	}
}

func TestUnknownFidelityFactsNeverCauseQualityDependentSkip(t *testing.T) {
	t.Parallel()

	source := testSource(imageformat.FormatPNG, 3000, 2000)
	source.Alpha = FactUnknown
	source.HDR = FactUnknown
	source.BitDepth = 0
	plan, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range plan.Decisions {
		if decision.Action == ActionSkip && decision.Reason != ReasonEquivalentRender {
			t.Fatalf("unknown facts caused skip: %+v", decision)
		}
	}
}

func TestPolicyAndRequestValidationIsClosed(t *testing.T) {
	t.Parallel()

	validSource := testSource(imageformat.FormatJPEG, 1000, 800)
	for name, policy := range map[string]Policy{
		"legacy version":        {Version: 1, PreferredBrowsingFormat: FormatAVIF, CatalogueFormat: FormatJPEG, JPEGCompatibility: JPEGCatalogue, Quality: QualityBalanced},
		"unknown format":        {Version: Version, PreferredBrowsingFormat: "webp", CatalogueFormat: FormatJPEG, JPEGCompatibility: JPEGCatalogue, Quality: QualityBalanced},
		"fullscreen only":       {Version: Version, PreferredBrowsingFormat: FormatAVIF, CatalogueFormat: FormatJPEG, JPEGCompatibility: JPEGCatalogue, PrewarmFullScreen: true, Quality: QualityBalanced},
		"missing JPEG fallback": {Version: Version, PreferredBrowsingFormat: FormatJXL, CatalogueFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand, PrewarmBrowsing: true, Quality: QualityBalanced},
		"duplicate preferred":   {Version: Version, PreferredBrowsingFormat: FormatAVIF, CatalogueFormat: FormatJPEG, JPEGCompatibility: JPEGCatalogue, OnDemandFallbacks: []OutputFormat{FormatAVIF}, Quality: QualityBalanced},
	} {
		policy := policy
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Automatic(validSource, policy); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("Automatic() error = %v", err)
			}
		})
	}
	if _, err := Exact(validSource, Recommended(), []Request{{RecipeKey: "huge", Format: FormatJPEG, Consumer: ConsumerAI}}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("invalid recipe error = %v", err)
	}
	if _, err := Exact(validSource, Recommended(), []Request{{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerAutomatic}}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("automatic exact request error = %v", err)
	}
	if _, err := Exact(validSource, Recommended(), []Request{{RecipeKey: "screen", Format: FormatJXL, Consumer: ConsumerCompatibility}}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("unconfigured client fallback error = %v", err)
	}
	if _, err := Exact(validSource, Recommended(), []Request{{RecipeKey: "screen", Format: FormatAVIF, Consumer: ConsumerDeepZoom}}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("non-zoom deep-zoom request error = %v", err)
	}
	exact, err := Exact(validSource, Recommended(), []Request{
		{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerAI},
		{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerOCR},
	})
	if err != nil || len(exact.Decisions) != 2 || exact.Decisions[0].RenderKey != exact.Decisions[1].RenderKey {
		t.Fatalf("shared exact target = %+v, %v", exact, err)
	}
	if _, err := Exact(validSource, Recommended(), []Request{
		{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerAI},
		{RecipeKey: "screen", Format: FormatJPEG, Consumer: ConsumerAI},
	}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("duplicate consumer error = %v", err)
	}
}

func TestAdvancedJXLCatalogueCompatibilityAddsRatherThanReplaces(t *testing.T) {
	t.Parallel()

	policy := Policy{
		Version: Version, PreferredBrowsingFormat: FormatJXL, CatalogueFormat: FormatJXL,
		JPEGCompatibility: JPEGCatalogue, OnDemandFallbacks: []OutputFormat{FormatJPEG},
		Quality: QualityBalanced,
	}
	plan, err := Automatic(testSource(imageformat.FormatJPEG, 4000, 3000), policy)
	if err != nil {
		t.Fatal(err)
	}
	generated := make(map[string]bool)
	for _, decision := range plan.Decisions {
		if decision.Action == ActionGenerate {
			generated[decision.RecipeKey+":"+string(decision.Format)] = true
		}
	}
	for _, recipe := range []string{"micro", "dense", "catalogue"} {
		if !generated[recipe+":jxl"] || !generated[recipe+":jpeg"] {
			t.Fatalf("generated = %+v, missing preferred or compatibility %s", generated, recipe)
		}
	}
}

func TestRenderKeysAreDeterministicAndSourceBound(t *testing.T) {
	t.Parallel()

	source := testSource(imageformat.FormatJPEG, 4000, 3000)
	first, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	second, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if first.Decisions[0].RenderKey != second.Decisions[0].RenderKey {
		t.Fatalf("render keys differ: %s != %s", first.Decisions[0].RenderKey, second.Decisions[0].RenderKey)
	}
	source.RevisionID = "22222222-2222-4222-8222-222222222222"
	changed, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if first.Decisions[0].RenderKey == changed.Decisions[0].RenderKey {
		t.Fatal("render key did not bind the source revision")
	}
	source = testSource(imageformat.FormatJPEG, 4000, 3000)
	source.SourceWidth, source.SourceHeight = 3000, 4000
	source.Orientation = 6
	oriented, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if first.Decisions[0].RenderKey == oriented.Decisions[0].RenderKey {
		t.Fatal("render key did not bind source orientation")
	}
	source.InputProfileSHA256 = strings.Repeat("a", 64)
	profiled, err := Automatic(source, Recommended())
	if err != nil {
		t.Fatal(err)
	}
	if oriented.Decisions[0].RenderKey == profiled.Decisions[0].RenderKey {
		t.Fatal("render key did not bind input color profile")
	}
	for _, revisionID := range []string{" 11111111-1111-4111-8111-111111111111", "11111111-1111-4111-8111-11111111111A"} {
		source := testSource(imageformat.FormatJPEG, 4000, 3000)
		source.RevisionID = revisionID
		if _, err := Automatic(source, Recommended()); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("non-canonical revision %q error = %v", revisionID, err)
		}
	}
}

func testSource(format imageformat.Format, width, height int) SourceFacts {
	class := ClassPhotograph
	if descriptor, _ := imageformat.Describe(format); descriptor.Raw {
		class = ClassCameraRAW
	}
	return SourceFacts{
		RevisionID: "11111111-1111-4111-8111-111111111111", Format: format, Bytes: 8 << 20,
		SourceWidth: width, SourceHeight: height, Width: width, Height: height, Orientation: 1,
		Alpha: FactNo, HDR: FactNo, BitDepth: 8, Class: class,
		ColorFamily: ColorSRGB, Transfer: TransferSDR,
	}
}
