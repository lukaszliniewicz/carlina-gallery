package derivativepolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// SelectionMode is the closed first-library policy choice. It is intentionally
// narrower than Policy: callers cannot choose per-recipe dimensions, encoders,
// or generation matrices.
type SelectionMode string

const (
	SelectionRecommended SelectionMode = "recommended"
	SelectionAdvanced    SelectionMode = "advanced"
)

const encodingRevisionAVIFBalancedEffort4 = "avif-balanced-effort4-v1"

// Selection is the typed input accepted from first-library onboarding after
// the HTTP boundary has rejected unknown and duplicate JSON fields.
type Selection struct {
	Mode              SelectionMode
	PreferredFormat   OutputFormat
	JPEGCompatibility JPEGCompatibility
	FallbackFormats   []OutputFormat
	Quality           QualityTier
}

// MarshalJSON is the canonical browser/onboarding wire shape for a closed
// selection. Recommended intentionally remains the minimal one-field choice;
// advanced selections carry every constrained choice, including an explicit
// empty fallback list.
func (selection Selection) MarshalJSON() ([]byte, error) {
	if selection.Mode == SelectionRecommended {
		return json.Marshal(struct {
			Mode SelectionMode `json:"mode"`
		}{Mode: selection.Mode})
	}
	return json.Marshal(struct {
		Mode              SelectionMode     `json:"mode"`
		PreferredFormat   OutputFormat      `json:"preferred_format"`
		JPEGCompatibility JPEGCompatibility `json:"jpeg_compatibility"`
		FallbackFormats   []OutputFormat    `json:"fallback_formats"`
		Quality           QualityTier       `json:"quality"`
	}{
		Mode: selection.Mode, PreferredFormat: selection.PreferredFormat,
		JPEGCompatibility: selection.JPEGCompatibility, FallbackFormats: selection.FallbackFormats,
		Quality: selection.Quality,
	})
}

// RecipeSpec is one closed persistent ordinary-derivative output geometry.
type RecipeSpec struct {
	Key          string
	Width        int
	Height       int
	Fit          string
	AllowUpscale bool
	SortOrder    int
}

// FormatSpec is one closed persistent ordinary-derivative encoder configuration.
type FormatSpec struct {
	Key         OutputFormat
	MediaType   string
	Extension   string
	Quality     int
	Effort      int
	HasEffort   bool
	Lossless    bool
	Progressive bool
	SortOrder   int
}

// VariantSpec binds one recipe/format pair to the supported renderer. The
// complete set deliberately remains representable even when automatic
// scheduling chooses only a useful subset.
type VariantSpec struct {
	RecipeKey      string
	Format         OutputFormat
	GenerationMode string
	Priority       int
	RenderContract string
}

// Definition is the canonical immutable root persisted alongside the existing
// derivative policy tables. CanonicalJSON is exact UTF-8 JSON, not a map
// reserialization; Digest and Key are derived solely from it.
type Definition struct {
	Mode          SelectionMode
	Policy        Policy
	Key           string
	Name          string
	Digest        string
	CanonicalJSON []byte
	Recipes       []RecipeSpec
	Formats       []FormatSpec
	Variants      []VariantSpec
}

var definitionRecipes = []RecipeSpec{
	{Key: "micro", Width: 96, Height: 96, Fit: "cover", AllowUpscale: false, SortOrder: 10},
	{Key: "dense", Width: 320, Height: 320, Fit: "cover", AllowUpscale: false, SortOrder: 20},
	{Key: "tile", Width: 768, Height: 768, Fit: "cover", AllowUpscale: false, SortOrder: 30},
	{Key: "catalogue", Width: 768, Height: 768, Fit: "contain", AllowUpscale: false, SortOrder: 40},
	{Key: "lightbox", Width: 1440, Height: 1440, Fit: "contain", AllowUpscale: false, SortOrder: 50},
	{Key: "screen", Width: 2560, Height: 2560, Fit: "contain", AllowUpscale: false, SortOrder: 60},
}

var fallbackOrder = []OutputFormat{FormatJXL, FormatAVIF, FormatJPEG}

// Build derives one fully closed v3 definition. The Recommended selection is
// exact; Advanced accepts only the documented fields and canonical fallback
// order. It always calls ValidatePolicy before returning a persistence shape.
func Build(selection Selection) (Definition, error) {
	policy, err := policyForSelection(selection)
	if err != nil {
		return Definition{}, err
	}
	encodingRevision := ""
	if policy.Quality == QualityBalanced {
		encodingRevision = encodingRevisionAVIFBalancedEffort4
	}
	return buildV3Definition(selection, policy, encodingRevision)
}

func buildV3Definition(selection Selection, policy Policy, encodingRevision string) (Definition, error) {
	if err := ValidatePolicy(policy); err != nil {
		return Definition{}, err
	}
	if encodingRevision != "" && encodingRevision != encodingRevisionAVIFBalancedEffort4 {
		return Definition{}, invalid("derivative encoding revision is unsupported")
	}
	if encodingRevision != "" && policy.Quality != QualityBalanced {
		return Definition{}, invalid("derivative encoding revision does not match quality")
	}
	recipes := append([]RecipeSpec(nil), definitionRecipes...)
	formats := formatsForQuality(policy.Quality)
	if encodingRevision == encodingRevisionAVIFBalancedEffort4 {
		formats = append([]FormatSpec(nil), formats...)
		for index := range formats {
			if formats[index].Key == FormatAVIF {
				formats[index].Effort = 4
			}
		}
	}
	variants := variantsFor(recipes, formats)
	canonical, err := json.Marshal(canonicalDefinition{
		Version:           Version,
		RenderContract:    RenderContract,
		Mode:              selection.Mode,
		PreferredFormat:   policy.PreferredBrowsingFormat,
		CatalogueFormat:   policy.CatalogueFormat,
		JPEGCompatibility: policy.JPEGCompatibility,
		FallbackFormats:   outputFormatStrings(policy.OnDemandFallbacks),
		Quality:           policy.Quality,
		Recipes:           canonicalRecipes(recipes),
		Formats:           canonicalFormats(formats),
		Variants:          canonicalVariants(variants),
		EncodingRevision:  encodingRevision,
	})
	if err != nil {
		return Definition{}, fmt.Errorf("marshal derivative policy definition: %w", err)
	}
	digest := sha256.Sum256(canonical)
	digestText := hex.EncodeToString(digest[:])
	name := "Advanced image preparation"
	if selection.Mode == SelectionRecommended {
		name = "Recommended adaptive"
	}
	return Definition{
		Mode: selection.Mode, Policy: policy, Key: "v3-" + digestText, Name: name,
		Digest: digestText, CanonicalJSON: canonical, Recipes: recipes, Formats: formats, Variants: variants,
	}, nil
}

func policyForSelection(selection Selection) (Policy, error) {
	switch selection.Mode {
	case SelectionRecommended:
		if selection.PreferredFormat != "" || selection.JPEGCompatibility != "" ||
			len(selection.FallbackFormats) != 0 || selection.Quality != "" {
			return Policy{}, invalid("recommended selection must not contain advanced choices")
		}
		return Recommended(), nil
	case SelectionAdvanced:
		if !canonicalFallbacks(selection.FallbackFormats) {
			return Policy{}, invalid("advanced fallback formats are not in canonical order")
		}
		return Policy{
			Version: Version, PreferredBrowsingFormat: selection.PreferredFormat,
			CatalogueFormat: selection.PreferredFormat, JPEGCompatibility: selection.JPEGCompatibility,
			OnDemandFallbacks: append([]OutputFormat(nil), selection.FallbackFormats...), Quality: selection.Quality,
		}, nil
	default:
		return Policy{}, invalid("selection mode is unsupported")
	}
}

func canonicalFallbacks(formats []OutputFormat) bool {
	if len(formats) > 2 {
		return false
	}
	next := 0
	for _, format := range formats {
		for next < len(fallbackOrder) && fallbackOrder[next] != format {
			next++
		}
		if next == len(fallbackOrder) {
			return false
		}
		next++
	}
	return true
}

// formatsForQuality is frozen for historical V2 and unmarked V3 definitions.
// New encodings belong to an explicit canonical revision in buildV3Definition.
func formatsForQuality(quality QualityTier) []FormatSpec {
	if quality == QualityMaximum {
		return []FormatSpec{
			{Key: FormatJXL, MediaType: "image/jxl", Extension: "jxl", Quality: 95, Effort: 9, HasEffort: true, SortOrder: 10},
			{Key: FormatAVIF, MediaType: "image/avif", Extension: "avif", Quality: 70, Effort: 8, HasEffort: true, SortOrder: 20},
			{Key: FormatJPEG, MediaType: "image/jpeg", Extension: "jpg", Quality: 95, Progressive: true, SortOrder: 30},
		}
	}
	return []FormatSpec{
		{Key: FormatJXL, MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: 7, HasEffort: true, SortOrder: 10},
		{Key: FormatAVIF, MediaType: "image/avif", Extension: "avif", Quality: 55, Effort: 6, HasEffort: true, SortOrder: 20},
		{Key: FormatJPEG, MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true, SortOrder: 30},
	}
}

func variantsFor(recipes []RecipeSpec, formats []FormatSpec) []VariantSpec {
	variants := make([]VariantSpec, 0, len(recipes)*len(formats))
	for _, recipe := range recipes {
		for _, format := range formats {
			// Stored variants remain requestable, while import scheduling is owned
			// all rows representable but on demand until its photo-level planner
			// integration owns automatic scheduling.
			variants = append(variants, VariantSpec{
				RecipeKey: recipe.Key, Format: format.Key, GenerationMode: "on_demand",
				Priority: variantPriority(recipe.Key), RenderContract: RenderContract,
			})
		}
	}
	return variants
}

func variantPriority(recipe string) int {
	switch recipe {
	case "micro":
		return 30
	case "dense":
		return 25
	case "catalogue":
		return 20
	case "tile":
		return 5
	default:
		return 0
	}
}

type canonicalDefinition struct {
	Version           int                `json:"version"`
	RenderContract    string             `json:"render_contract"`
	Mode              SelectionMode      `json:"mode"`
	PreferredFormat   OutputFormat       `json:"preferred_format"`
	CatalogueFormat   OutputFormat       `json:"catalogue_format"`
	JPEGCompatibility JPEGCompatibility  `json:"jpeg_compatibility"`
	FallbackFormats   []string           `json:"fallback_formats"`
	Quality           QualityTier        `json:"quality"`
	Recipes           []canonicalRecipe  `json:"recipes"`
	Formats           []canonicalFormat  `json:"formats"`
	Variants          []canonicalVariant `json:"variants"`
	EncodingRevision  string             `json:"encoding_revision,omitempty"`
}

type canonicalRecipe struct {
	Key          string `json:"key"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Fit          string `json:"fit"`
	AllowUpscale bool   `json:"allow_upscale"`
	SortOrder    int    `json:"sort_order"`
}

type canonicalFormat struct {
	Key         OutputFormat `json:"key"`
	MediaType   string       `json:"media_type"`
	Extension   string       `json:"extension"`
	Quality     int          `json:"quality"`
	Effort      *int         `json:"effort"`
	Lossless    bool         `json:"lossless"`
	Progressive bool         `json:"progressive"`
	SortOrder   int          `json:"sort_order"`
}

type canonicalVariant struct {
	RecipeKey      string       `json:"recipe_key"`
	Format         OutputFormat `json:"format"`
	GenerationMode string       `json:"generation_mode"`
	Priority       int          `json:"priority"`
	RenderContract string       `json:"render_contract"`
}

func canonicalRecipes(specs []RecipeSpec) []canonicalRecipe {
	result := make([]canonicalRecipe, 0, len(specs))
	for _, spec := range specs {
		result = append(result, canonicalRecipe(spec))
	}
	return result
}

func canonicalFormats(specs []FormatSpec) []canonicalFormat {
	result := make([]canonicalFormat, 0, len(specs))
	for _, spec := range specs {
		var effort *int
		if spec.HasEffort {
			effort = new(int)
			*effort = spec.Effort
		}
		result = append(result, canonicalFormat{spec.Key, spec.MediaType, spec.Extension, spec.Quality, effort, spec.Lossless, spec.Progressive, spec.SortOrder})
	}
	return result
}

func canonicalVariants(specs []VariantSpec) []canonicalVariant {
	result := make([]canonicalVariant, 0, len(specs))
	for _, spec := range specs {
		result = append(result, canonicalVariant(spec))
	}
	return result
}

func outputFormatStrings(formats []OutputFormat) []string {
	result := make([]string, 0, len(formats))
	for _, format := range formats {
		result = append(result, string(format))
	}
	return result
}

// FallbackKey is the canonical, constrained database representation of a
// fallback format list. It is exported for persistence code only; browser
// input remains typed and must pass Build first.
func (definition Definition) FallbackKey() string {
	return strings.Join(outputFormatStrings(definition.Policy.OnDemandFallbacks), ",")
}
