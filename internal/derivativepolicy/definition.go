// Package derivativepolicy describes the older derivatives, which search and AI
// analyses still read. People see the pictures of the package previews.
package derivativepolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// Version is the version of a new policy. V2Version is found in older libraries.
	Version   = 3
	V2Version = 2

	// RenderContract names the way in which the worker renders. Results of another
	// one are not reused.
	RenderContract = "libvips-v1"

	encodingRevision = "avif-balanced-effort4-v1"
)

var ErrInvalidPlan = errors.New("derivative policy selection is not supported")

type OutputFormat string

const (
	FormatJPEG OutputFormat = "jpeg"
	FormatAVIF OutputFormat = "avif"
	FormatJXL  OutputFormat = "jxl"
)

type (
	SelectionMode     string
	QualityTier       string
	JPEGCompatibility string
)

const SelectionRecommended SelectionMode = "recommended"

// Selection says which policy to build. There is only the recommended one.
type Selection struct {
	Mode SelectionMode
}

// Policy is the part of a definition that the database stores in columns.
type Policy struct {
	PreferredBrowsingFormat OutputFormat
	CatalogueFormat         OutputFormat
	JPEGCompatibility       JPEGCompatibility
	OnDemandFallbacks       []OutputFormat
	Quality                 QualityTier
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

var definitionFormats = []FormatSpec{
	{Key: FormatJXL, MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: 7, HasEffort: true, SortOrder: 10},
	{Key: FormatAVIF, MediaType: "image/avif", Extension: "avif", Quality: 55, Effort: 4, HasEffort: true, SortOrder: 20},
	{Key: FormatJPEG, MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true, SortOrder: 30},
}

// Build returns the definition of a policy. Its digest identifies the policy in
// existing databases, so the JSON must not change.
func Build(selection Selection) (Definition, error) {
	if selection.Mode != SelectionRecommended {
		return Definition{}, ErrInvalidPlan
	}
	policy := Policy{
		PreferredBrowsingFormat: FormatAVIF, CatalogueFormat: FormatJPEG, JPEGCompatibility: "catalogue",
		OnDemandFallbacks: []OutputFormat{FormatJPEG}, Quality: "balanced",
	}
	recipes := append([]RecipeSpec(nil), definitionRecipes...)
	formats := append([]FormatSpec(nil), definitionFormats...)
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
	return Definition{
		Mode: selection.Mode, Policy: policy, Key: "v3-" + digestText, Name: "Recommended adaptive",
		Digest: digestText, CanonicalJSON: canonical, Recipes: recipes, Formats: formats, Variants: variants,
	}, nil
}

func variantsFor(recipes []RecipeSpec, formats []FormatSpec) []VariantSpec {
	variants := make([]VariantSpec, 0, len(recipes)*len(formats))
	for _, recipe := range recipes {
		for _, format := range formats {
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
