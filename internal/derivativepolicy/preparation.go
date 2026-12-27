package derivativepolicy

// PreparationPlan contains the initial targets of a photo and the final
// targets that remain useful once the initial ones exist.
type PreparationPlan struct {
	Initial []Decision
	Final   []Decision
}

var preparationRecipeOrder = []string{"catalogue", "dense", "micro"}

type preparationTarget struct {
	recipe string
	format OutputFormat
}

// Prepare plans the initial and the final small previews of one photo.
func Prepare(source SourceFacts, policy Policy) (PreparationPlan, error) {
	if err := ValidatePolicy(policy); err != nil {
		return PreparationPlan{}, err
	}
	if err := validateSource(source); err != nil {
		return PreparationPlan{}, err
	}
	finalFormats := []OutputFormat{policy.PreferredBrowsingFormat}
	if policy.JPEGCompatibility == JPEGCatalogue {
		finalFormats = appendUniqueFormats(finalFormats, FormatJPEG)
	}
	initialTargets := preparationTargets(policy.CatalogueFormat)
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

	return PreparationPlan{Initial: initial, Final: final}, nil
}

// PreparationFormatOrder returns the preparation formats before the policy's
// negotiation fallbacks. The browsing order remains that of the policy.
func PreparationFormatOrder(policy Policy) (catalogue []OutputFormat, browsing []OutputFormat, err error) {
	if err = ValidatePolicy(policy); err != nil {
		return nil, nil, err
	}
	negotiation, err := DeriveBrowserDerivativeNegotiation(policy)
	if err != nil {
		return nil, nil, err
	}

	catalogue = append([]OutputFormat{policy.PreferredBrowsingFormat}, negotiation.CatalogueFormats...)
	return uniqueFormats(catalogue), negotiation.BrowsingFormats, nil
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
