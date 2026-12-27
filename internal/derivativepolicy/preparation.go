package derivativepolicy

// PreparationPlanVersion versions the opt-in import-preparation target plan.
// It is intentionally separate from the persisted and rendered image policy.
const PreparationPlanVersion = 1

// PreparationStrategy selects the initial format used by an opt-in preparation plan.
type PreparationStrategy string

const (
	// PreparationFollowPolicy resolves quick versus chosen format from the current policy.
	PreparationFollowPolicy PreparationStrategy = "policy"
	// PreparationQuickPreviews starts with JPEG before preparing the chosen format.
	PreparationQuickPreviews PreparationStrategy = "quick_previews_first"
	// PreparationChosenFormat uses the policy's preferred format from the start.
	PreparationChosenFormat PreparationStrategy = "chosen_format"
)

// PreparationPlan contains the initial import targets and the final targets
// that remain useful after background preparation completes.
type PreparationPlan struct {
	Version  int
	Strategy PreparationStrategy
	Initial  []Decision
	Final    []Decision
}

var preparationRecipeOrder = []string{"catalogue", "dense", "micro"}

type preparationTarget struct {
	recipe string
	format OutputFormat
}

// Prepare creates an opt-in preparation plan without changing the policy or
// the ordinary automatic derivative plan.
func Prepare(source SourceFacts, policy Policy, strategy PreparationStrategy) (PreparationPlan, error) {
	if err := ValidatePolicy(policy); err != nil {
		return PreparationPlan{}, err
	}
	if err := validateSource(source); err != nil {
		return PreparationPlan{}, err
	}
	resolved, err := resolvePreparationStrategy(policy, strategy)
	if err != nil {
		return PreparationPlan{}, err
	}

	initialFormat := preparationInitialFormat(policy, resolved)
	finalFormats := []OutputFormat{policy.PreferredBrowsingFormat}
	if policy.JPEGCompatibility == JPEGCatalogue {
		finalFormats = appendUniqueFormats(finalFormats, FormatJPEG)
	}
	initialTargets := preparationTargets(initialFormat)
	finalTargets := preparationTargets(finalFormats...)
	finalSet := make(map[string]struct{}, len(finalTargets))
	for _, target := range finalTargets {
		finalSet[preparationTargetKey(target)] = struct{}{}
	}

	initial, err := planPreparationPhase(source, policy, initialTargets, ServiceImmediateCatalogue, func(target preparationTarget) Retention {
		if _, retained := finalSet[preparationTargetKey(target)]; retained ||
			(policy.JPEGCompatibility == JPEGCatalogue && target.format == FormatJPEG) {
			return RetentionPolicyRequired
		}
		return RetentionReclaimable
	})
	if err != nil {
		return PreparationPlan{}, err
	}
	final, err := planPreparationPhase(source, policy, finalTargets, ServiceRichBackground, func(preparationTarget) Retention {
		return RetentionPolicyRequired
	})
	if err != nil {
		return PreparationPlan{}, err
	}

	return PreparationPlan{
		Version: PreparationPlanVersion, Strategy: resolved, Initial: initial, Final: final,
	}, nil
}

// SinglePreviewPreparationPlanVersion identifies the finite single-preview presets.
// It does not change the ordinary policy or the version-one preparation plan.
const SinglePreviewPreparationPlanVersion = 2

// PrepareSinglePreview retains the policy's exact final small targets and starts
// with only its catalogue recipe in the explicitly selected initial format.
func PrepareSinglePreview(source SourceFacts, policy Policy, strategy PreparationStrategy) (PreparationPlan, error) {
	if strategy != PreparationQuickPreviews && strategy != PreparationChosenFormat {
		return PreparationPlan{}, invalid("single preview preparation requires an explicit strategy")
	}
	plan, err := Prepare(source, policy, strategy)
	if err != nil {
		return PreparationPlan{}, err
	}
	plan.Version = SinglePreviewPreparationPlanVersion
	for _, decision := range plan.Initial {
		if decision.RecipeKey == "catalogue" {
			plan.Initial = []Decision{decision}
			return plan, nil
		}
	}
	return PreparationPlan{}, invalid("preparation plan omitted catalogue")
}

// PreparationFormatOrder returns the opt-in preparation formats before the
// existing policy negotiation fallbacks. Browsing order remains the policy's
// preferred format followed by its canonical fallbacks.
func PreparationFormatOrder(policy Policy, strategy PreparationStrategy) (catalogue []OutputFormat, browsing []OutputFormat, err error) {
	if err = ValidatePolicy(policy); err != nil {
		return nil, nil, err
	}
	resolved, err := resolvePreparationStrategy(policy, strategy)
	if err != nil {
		return nil, nil, err
	}
	negotiation, err := DeriveBrowserDerivativeNegotiation(policy)
	if err != nil {
		return nil, nil, err
	}

	catalogue = []OutputFormat{policy.PreferredBrowsingFormat, preparationInitialFormat(policy, resolved)}
	catalogue = append(catalogue, negotiation.CatalogueFormats...)
	catalogue = uniqueFormats(catalogue)
	browsing = append([]OutputFormat(nil), negotiation.BrowsingFormats...)
	return catalogue, browsing, nil
}

func resolvePreparationStrategy(policy Policy, strategy PreparationStrategy) (PreparationStrategy, error) {
	switch strategy {
	case PreparationFollowPolicy:
		if policy.CatalogueFormat != policy.PreferredBrowsingFormat {
			return PreparationQuickPreviews, nil
		}
		return PreparationChosenFormat, nil
	case PreparationQuickPreviews, PreparationChosenFormat:
		return strategy, nil
	default:
		return "", invalid("preparation strategy is unsupported")
	}
}

func preparationInitialFormat(policy Policy, strategy PreparationStrategy) OutputFormat {
	if strategy == PreparationQuickPreviews {
		return FormatJPEG
	}
	return policy.PreferredBrowsingFormat
}

func preparationTargets(formats ...OutputFormat) []preparationTarget {
	targets := make([]preparationTarget, 0, len(formats)*len(preparationRecipeOrder))
	seen := make(map[string]struct{}, len(formats)*len(preparationRecipeOrder))
	for _, format := range formats {
		for _, recipe := range preparationRecipeOrder {
			target := preparationTarget{recipe: recipe, format: format}
			key := preparationTargetKey(target)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			targets = append(targets, target)
		}
	}
	return targets
}

func planPreparationPhase(source SourceFacts, policy Policy, targets []preparationTarget, service ServiceLevel, retention func(preparationTarget) Retention) ([]Decision, error) {
	requests := make([]Request, 0, len(targets))
	for _, target := range targets {
		consumer := ConsumerCompatibility
		if target.format == policy.PreferredBrowsingFormat {
			consumer = ConsumerPreferredUI
		}
		requests = append(requests, Request{RecipeKey: target.recipe, Format: target.format, Consumer: consumer})
	}
	plan, err := Exact(source, policy, requests)
	if err != nil {
		return nil, err
	}
	byTarget := make(map[string]Decision, len(plan.Decisions))
	for _, decision := range plan.Decisions {
		byTarget[preparationTargetKey(preparationTarget{recipe: decision.RecipeKey, format: decision.Format})] = decision
	}

	decisions := make([]Decision, 0, len(targets))
	for _, target := range targets {
		decision, ok := byTarget[preparationTargetKey(target)]
		if !ok {
			return nil, invalid("exact preparation plan omitted a requested target")
		}
		decision.Service = service
		decision.Retention = retention(target)
		decisions = append(decisions, decision)
	}
	return decisions, nil
}

func appendUniqueFormats(formats []OutputFormat, format OutputFormat) []OutputFormat {
	for _, existing := range formats {
		if existing == format {
			return formats
		}
	}
	return append(formats, format)
}

func uniqueFormats(formats []OutputFormat) []OutputFormat {
	result := make([]OutputFormat, 0, len(formats))
	seen := make(map[OutputFormat]struct{}, len(formats))
	for _, format := range formats {
		if _, exists := seen[format]; exists {
			continue
		}
		seen[format] = struct{}{}
		result = append(result, format)
	}
	return result
}

func preparationTargetKey(target preparationTarget) string {
	return target.recipe + "\x00" + string(target.format)
}
