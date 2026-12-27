package derivativepolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// ErrStoredUnavailable is returned when a persisted v2 root or sidecar does
// not describe exactly one canonical policy. Callers must fail closed rather
// than infer a policy from a partial row.
var ErrStoredUnavailable = errors.New("stored derivative policy is unavailable")

// StoredV2Input is the complete scalar projection needed to validate the
// immutable policy root and its v2 sidecar. The database adapter owns NULL
// detection; this type is used only once all sidecar fields are present.
type StoredV2Input struct {
	RootVersion          int
	RootPolicyID         string
	RootDefinitionDigest string
	SidecarPolicyID      string
	SelectionMode        string
	PreferredFormat      string
	CatalogueFormat      string
	JPEGCompatibility    string
	PrewarmBrowsing      bool
	PrewarmFullScreen    bool
	FallbackFormats      string
	Quality              string
	CanonicalDefinition  string
	SidecarDigest        string
}

// ValidateStoredV2 reconstructs the canonical closed definition from the
// persisted selection fields and compares every immutable witness. This
// catches missing, cross-wired, non-canonical, or digest-mismatched sidecars
// without duplicating a second policy interpretation in a repository.
func ValidateStoredV2(input StoredV2Input) (Definition, error) {
	if input.RootVersion != V2Version || input.RootPolicyID == "" || input.RootPolicyID != input.SidecarPolicyID ||
		input.RootDefinitionDigest == "" || input.RootDefinitionDigest != input.SidecarDigest || input.CanonicalDefinition == "" {
		return Definition{}, ErrStoredUnavailable
	}
	fallbacks, ok := parseStoredFallbacks(input.FallbackFormats)
	if !ok {
		return Definition{}, ErrStoredUnavailable
	}
	selection := historicalV2Selection{Mode: SelectionMode(input.SelectionMode)}
	if selection.Mode == SelectionAdvanced {
		selection.PreferredFormat = OutputFormat(input.PreferredFormat)
		selection.JPEGCompatibility = JPEGCompatibility(input.JPEGCompatibility)
		selection.PrewarmBrowsing = input.PrewarmBrowsing
		selection.PrewarmFullScreen = input.PrewarmFullScreen
		selection.FallbackFormats = fallbacks
		selection.Quality = QualityTier(input.Quality)
	}
	definition, err := buildHistoricalV2(selection)
	if err != nil {
		return Definition{}, ErrStoredUnavailable
	}
	policy := definition.Policy
	if input.SelectionMode != string(definition.Mode) ||
		input.PreferredFormat != string(policy.PreferredBrowsingFormat) ||
		input.CatalogueFormat != string(policy.CatalogueFormat) ||
		input.JPEGCompatibility != string(policy.JPEGCompatibility) ||
		input.PrewarmBrowsing != policy.PrewarmBrowsing ||
		input.PrewarmFullScreen != policy.PrewarmFullScreen ||
		input.FallbackFormats != definition.FallbackKey() ||
		input.Quality != string(policy.Quality) ||
		input.SidecarDigest != definition.Digest ||
		string(definition.CanonicalJSON) != input.CanonicalDefinition {
		return Definition{}, ErrStoredUnavailable
	}
	return definition, nil
}

// StoredV3Input is the complete scalar projection needed to validate the
// current immutable v3 root and sidecar. Performance controls are deliberately
// absent because they are runtime settings, not derivative identity.
type StoredV3Input struct {
	RootVersion          int
	RootPolicyID         string
	RootDefinitionDigest string
	SidecarPolicyID      string
	SelectionMode        string
	PreferredFormat      string
	CatalogueFormat      string
	JPEGCompatibility    string
	FallbackFormats      string
	Quality              string
	CanonicalDefinition  string
	SidecarDigest        string
}

// ValidateStoredV3 reconstructs and verifies every immutable current-policy
// witness. A partial, cross-wired, or non-canonical sidecar fails closed.
func ValidateStoredV3(input StoredV3Input) (Definition, error) {
	if input.RootVersion != Version || input.RootPolicyID == "" || input.RootPolicyID != input.SidecarPolicyID ||
		input.RootDefinitionDigest == "" || input.RootDefinitionDigest != input.SidecarDigest || input.CanonicalDefinition == "" {
		return Definition{}, ErrStoredUnavailable
	}
	fallbacks, ok := parseStoredFallbacks(input.FallbackFormats)
	if !ok {
		return Definition{}, ErrStoredUnavailable
	}
	selection := Selection{Mode: SelectionMode(input.SelectionMode)}
	if selection.Mode == SelectionAdvanced {
		selection.PreferredFormat = OutputFormat(input.PreferredFormat)
		selection.JPEGCompatibility = JPEGCompatibility(input.JPEGCompatibility)
		selection.FallbackFormats = fallbacks
		selection.Quality = QualityTier(input.Quality)
	}
	var encoding struct {
		Revision string `json:"encoding_revision"`
	}
	if err := json.Unmarshal([]byte(input.CanonicalDefinition), &encoding); err != nil {
		return Definition{}, ErrStoredUnavailable
	}
	policy, err := policyForSelection(selection)
	if err != nil {
		return Definition{}, ErrStoredUnavailable
	}
	definition, err := buildV3Definition(selection, policy, encoding.Revision)
	if err != nil {
		return Definition{}, ErrStoredUnavailable
	}
	policy = definition.Policy
	if input.SelectionMode != string(definition.Mode) ||
		input.PreferredFormat != string(policy.PreferredBrowsingFormat) ||
		input.CatalogueFormat != string(policy.CatalogueFormat) ||
		input.JPEGCompatibility != string(policy.JPEGCompatibility) ||
		input.FallbackFormats != definition.FallbackKey() ||
		input.Quality != string(policy.Quality) ||
		input.SidecarDigest != definition.Digest ||
		string(definition.CanonicalJSON) != input.CanonicalDefinition {
		return Definition{}, ErrStoredUnavailable
	}
	return definition, nil
}

type historicalV2Selection struct {
	Mode              SelectionMode
	PreferredFormat   OutputFormat
	JPEGCompatibility JPEGCompatibility
	PrewarmBrowsing   bool
	PrewarmFullScreen bool
	FallbackFormats   []OutputFormat
	Quality           QualityTier
}

var definitionRecipesV2 = []RecipeSpec{
	{Key: "micro", Width: 96, Height: 96, Fit: "cover", AllowUpscale: false, SortOrder: 10},
	{Key: "dense", Width: 320, Height: 320, Fit: "cover", AllowUpscale: false, SortOrder: 20},
	{Key: "catalogue", Width: 768, Height: 768, Fit: "contain", AllowUpscale: false, SortOrder: 30},
	{Key: "tile", Width: 768, Height: 768, Fit: "cover", AllowUpscale: false, SortOrder: 40},
	{Key: "screen", Width: 1440, Height: 1440, Fit: "contain", AllowUpscale: false, SortOrder: 50},
	{Key: "lightbox", Width: 2560, Height: 2560, Fit: "contain", AllowUpscale: false, SortOrder: 60},
	{Key: "zoom", Width: 4096, Height: 4096, Fit: "contain", AllowUpscale: false, SortOrder: 70},
}

type canonicalDefinitionV2 struct {
	Version           int                `json:"version"`
	RenderContract    string             `json:"render_contract"`
	Mode              SelectionMode      `json:"mode"`
	PreferredFormat   OutputFormat       `json:"preferred_format"`
	CatalogueFormat   OutputFormat       `json:"catalogue_format"`
	JPEGCompatibility JPEGCompatibility  `json:"jpeg_compatibility"`
	PrewarmBrowsing   bool               `json:"prewarm_browsing"`
	PrewarmFullScreen bool               `json:"prewarm_full_screen"`
	FallbackFormats   []string           `json:"fallback_formats"`
	Quality           QualityTier        `json:"quality"`
	Recipes           []canonicalRecipe  `json:"recipes"`
	Formats           []canonicalFormat  `json:"formats"`
	Variants          []canonicalVariant `json:"variants"`
}

func buildHistoricalV2(selection historicalV2Selection) (Definition, error) {
	var policy Policy
	switch selection.Mode {
	case SelectionRecommended:
		if selection.PreferredFormat != "" || selection.JPEGCompatibility != "" || selection.PrewarmBrowsing ||
			selection.PrewarmFullScreen || len(selection.FallbackFormats) != 0 || selection.Quality != "" {
			return Definition{}, invalid("recommended selection must not contain advanced choices")
		}
		policy = Policy{
			Version: V2Version, PreferredBrowsingFormat: FormatAVIF, CatalogueFormat: FormatJPEG,
			JPEGCompatibility: JPEGCatalogue, PrewarmBrowsing: true,
			OnDemandFallbacks: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
		}
	case SelectionAdvanced:
		if !canonicalFallbacks(selection.FallbackFormats) {
			return Definition{}, invalid("advanced fallback formats are not in canonical order")
		}
		policy = Policy{
			Version: V2Version, PreferredBrowsingFormat: selection.PreferredFormat,
			CatalogueFormat: selection.PreferredFormat, JPEGCompatibility: selection.JPEGCompatibility,
			PrewarmBrowsing: selection.PrewarmBrowsing, PrewarmFullScreen: selection.PrewarmFullScreen,
			OnDemandFallbacks: append([]OutputFormat(nil), selection.FallbackFormats...), Quality: selection.Quality,
		}
	default:
		return Definition{}, invalid("selection mode is unsupported")
	}
	if err := validatePolicyV2(policy); err != nil {
		return Definition{}, err
	}
	recipes := append([]RecipeSpec(nil), definitionRecipesV2...)
	formats := formatsForQuality(policy.Quality)
	variants := variantsFor(recipes, formats)
	canonical, err := json.Marshal(canonicalDefinitionV2{
		Version: V2Version, RenderContract: RenderContract, Mode: selection.Mode,
		PreferredFormat: policy.PreferredBrowsingFormat, CatalogueFormat: policy.CatalogueFormat,
		JPEGCompatibility: policy.JPEGCompatibility, PrewarmBrowsing: policy.PrewarmBrowsing,
		PrewarmFullScreen: policy.PrewarmFullScreen, FallbackFormats: outputFormatStrings(policy.OnDemandFallbacks),
		Quality: policy.Quality, Recipes: canonicalRecipes(recipes), Formats: canonicalFormats(formats),
		Variants: canonicalVariants(variants),
	})
	if err != nil {
		return Definition{}, err
	}
	digest := sha256.Sum256(canonical)
	digestText := hex.EncodeToString(digest[:])
	name := "Advanced image preparation"
	if selection.Mode == SelectionRecommended {
		name = "Recommended adaptive"
	}
	return Definition{
		Mode: selection.Mode, Policy: policy, Key: "v2-" + digestText, Name: name,
		Digest: digestText, CanonicalJSON: canonical, Recipes: recipes, Formats: formats, Variants: variants,
	}, nil
}

func parseStoredFallbacks(value string) ([]OutputFormat, bool) {
	if value == "" {
		return []OutputFormat{}, true
	}
	parts := strings.Split(value, ",")
	if len(parts) > 2 {
		return nil, false
	}
	result := make([]OutputFormat, 0, len(parts))
	for _, part := range parts {
		format := OutputFormat(part)
		if format != FormatJXL && format != FormatAVIF && format != FormatJPEG {
			return nil, false
		}
		result = append(result, format)
	}
	return result, true
}
