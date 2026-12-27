package derivativepolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const (
	// Version is the coordinated browser and persisted ordinary-derivative
	// policy contract. V2 remains a historical sidecar only.
	Version   = 3
	V2Version = 2

	// RenderContract pins the renderer currently implemented by the media
	// worker. Policy versions change scheduling, not pixel semantics. A future
	// renderer must first gain worker support and then advance this value so an
	// old content-addressed result cannot be adopted by assertion.
	RenderContract = "libvips-v1"
)

var ErrInvalidPlan = errors.New("derivative policy plan is invalid")

var (
	revisionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type OutputFormat string

const (
	FormatJPEG OutputFormat = "jpeg"
	FormatAVIF OutputFormat = "avif"
	FormatJXL  OutputFormat = "jxl"
)

type QualityTier string

const (
	QualityBalanced QualityTier = "balanced"
	QualityMaximum  QualityTier = "maximum"
)

type JPEGCompatibility string

const (
	JPEGCatalogue JPEGCompatibility = "catalogue"
	JPEGOnDemand  JPEGCompatibility = "on_demand"
)

// Policy is the complete constrained policy input. It intentionally does
// not accept dimensions, encoder options, command fragments, or an arbitrary
// format-by-recipe matrix.
type Policy struct {
	Version                 int
	PreferredBrowsingFormat OutputFormat
	// CatalogueFormat is derived by the trusted policy builder rather than
	// exposed as a free-form browser matrix. Recommended uses fast JPEG for
	// first paint; Advanced uses the selected preferred browsing format.
	CatalogueFormat   OutputFormat
	JPEGCompatibility JPEGCompatibility
	// PrewarmBrowsing and PrewarmFullScreen are retained solely so immutable
	// historical v2 definitions can be reconstructed exactly. Build never sets
	// them for v3, and ValidatePolicy rejects either flag for current policies.
	PrewarmBrowsing   bool
	PrewarmFullScreen bool
	OnDemandFallbacks []OutputFormat
	Quality           QualityTier
}

// BrowserDerivativeNegotiation is the closed, non-sensitive projection a
// browser needs to request exactly the policy variants it can render. It does
// not expose encoder settings, generation modes, storage, or policy identity.
type BrowserDerivativeNegotiation struct {
	PolicyVersion    int
	CatalogueFormats []OutputFormat
	BrowsingFormats  []OutputFormat
}

// LegacyBrowserDerivativeNegotiation preserves the released v1 browser
// contract. V1 policy rows do not have a v2 sidecar and must never be
// reinterpreted through the v2 policy parser.
func LegacyBrowserDerivativeNegotiation() BrowserDerivativeNegotiation {
	return BrowserDerivativeNegotiation{
		PolicyVersion:    1,
		CatalogueFormats: []OutputFormat{FormatJXL, FormatAVIF, FormatJPEG},
		BrowsingFormats:  []OutputFormat{FormatJXL, FormatAVIF, FormatJPEG},
	}
}

// DeriveBrowserDerivativeNegotiation derives the two browser recipe classes
// from a complete supported policy. Stored fallback order is part of the policy
// contract, so malformed or non-canonical input is rejected instead of being
// silently reordered.
func DeriveBrowserDerivativeNegotiation(policy Policy) (BrowserDerivativeNegotiation, error) {
	if err := validatePolicyForVersion(policy); err != nil {
		return BrowserDerivativeNegotiation{}, err
	}
	if !canonicalFallbacks(policy.OnDemandFallbacks) {
		return BrowserDerivativeNegotiation{}, invalid("browser fallback formats are not in canonical order")
	}
	return BrowserDerivativeNegotiation{
		PolicyVersion:    policy.Version,
		CatalogueFormats: uniqueBrowserFormats(policy.CatalogueFormat, policy.OnDemandFallbacks),
		BrowsingFormats:  uniqueBrowserFormats(policy.PreferredBrowsingFormat, policy.OnDemandFallbacks),
	}, nil
}

// AllowsRecipeFormat reports whether a browser may request one format for one
// named recipe under this negotiation. Tile recipes belong to the
// catalogue class even though automatic policy scheduling keeps them lazy.
func (negotiation BrowserDerivativeNegotiation) AllowsRecipeFormat(recipe string, format OutputFormat) bool {
	var allowed []OutputFormat
	switch recipe {
	case "micro", "dense", "catalogue", "tile":
		allowed = negotiation.CatalogueFormats
	case "screen", "lightbox":
		allowed = negotiation.BrowsingFormats
	case "zoom":
		if negotiation.PolicyVersion != V2Version {
			return false
		}
		allowed = negotiation.BrowsingFormats
	default:
		return false
	}
	return containsFormat(allowed, format)
}

func uniqueBrowserFormats(primary OutputFormat, fallbacks []OutputFormat) []OutputFormat {
	formats := make([]OutputFormat, 0, 1+len(fallbacks))
	seen := make(map[OutputFormat]struct{}, 1+len(fallbacks))
	for _, format := range append([]OutputFormat{primary}, fallbacks...) {
		if _, exists := seen[format]; exists {
			continue
		}
		seen[format] = struct{}{}
		formats = append(formats, format)
	}
	return formats
}

// Recommended returns the one safe default presented by initial onboarding.
func Recommended() Policy {
	return Policy{
		Version:                 Version,
		PreferredBrowsingFormat: FormatAVIF,
		CatalogueFormat:         FormatJPEG,
		JPEGCompatibility:       JPEGCatalogue,
		PrewarmBrowsing:         false,
		PrewarmFullScreen:       false,
		OnDemandFallbacks:       []OutputFormat{FormatJPEG},
		Quality:                 QualityBalanced,
	}
}

type Fact string

const (
	FactUnknown Fact = "unknown"
	FactNo      Fact = "no"
	FactYes     Fact = "yes"
)

type SourceClass string

const (
	ClassUnknown    SourceClass = "unknown"
	ClassPhotograph SourceClass = "photograph"
	ClassCameraRAW  SourceClass = "camera_raw"
	ClassScan       SourceClass = "scan"
	ClassGraphic    SourceClass = "graphic"
)

// SourceFacts contains only immutable inspection output. Unknown fidelity
// facts remain explicit so they can never be mistaken for a negative fact.
type SourceFacts struct {
	RevisionID         string
	Format             imageformat.Format
	Bytes              int64
	SourceWidth        int
	SourceHeight       int
	Width              int
	Height             int
	Orientation        int
	Alpha              Fact
	HDR                Fact
	BitDepth           int
	Class              SourceClass
	ColorFamily        ColorFamily
	Transfer           Transfer
	InputProfileSHA256 string
}

type ColorFamily string

const (
	ColorUnknown   ColorFamily = "unknown"
	ColorSRGB      ColorFamily = "srgb"
	ColorDisplayP3 ColorFamily = "display_p3"
	ColorAdobeRGB  ColorFamily = "adobe_rgb"
	ColorOther     ColorFamily = "other"
)

type Transfer string

const (
	TransferUnknown Transfer = "unknown"
	TransferSDR     Transfer = "sdr"
	TransferPQ      Transfer = "pq"
	TransferHLG     Transfer = "hlg"
	TransferLinear  Transfer = "linear"
)

type Action string

const (
	ActionGenerate Action = "generate"
	ActionDefer    Action = "defer"
	ActionSkip     Action = "skip"
)

type Reason string

const (
	ReasonRequiredCatalogue Reason = "required_catalogue"
	ReasonConfiguredPrewarm Reason = "configured_prewarm"
	ReasonExactConsumer     Reason = "exact_consumer"
	ReasonPolicyOnDemand    Reason = "policy_on_demand"
	ReasonUnselectedFormat  Reason = "unselected_format"
	ReasonInteractiveOnly   Reason = "interactive_only"
	ReasonEquivalentRender  Reason = "equivalent_render"
)

type ServiceLevel string

const (
	ServiceImmediateCatalogue ServiceLevel = "immediate_catalogue"
	ServiceBrowsing           ServiceLevel = "browsing"
	ServiceRichBackground     ServiceLevel = "rich_background"
	ServiceFeatureDependency  ServiceLevel = "feature_dependency"
	ServiceInteractiveDetail  ServiceLevel = "interactive_detail"
)

type Retention string

const (
	RetentionPolicyRequired Retention = "policy_required"
	RetentionReclaimable    Retention = "reclaimable"
)

type Consumer string

const (
	ConsumerAutomatic     Consumer = "automatic"
	ConsumerCompatibility Consumer = "compatibility_ui"
	ConsumerPreferredUI   Consumer = "preferred_ui"
	ConsumerAI            Consumer = "ai"
	ConsumerOCR           Consumer = "ocr"
	ConsumerExport        Consumer = "export"
	ConsumerDeepZoom      Consumer = "deep_zoom"
)

type Recipe struct {
	Key    string
	Width  int
	Height int
	Fit    string
}

var recipesV3 = []Recipe{
	{Key: "micro", Width: 96, Height: 96, Fit: "cover"},
	{Key: "dense", Width: 320, Height: 320, Fit: "cover"},
	{Key: "tile", Width: 768, Height: 768, Fit: "cover"},
	{Key: "catalogue", Width: 768, Height: 768, Fit: "contain"},
	{Key: "lightbox", Width: 1440, Height: 1440, Fit: "contain"},
	{Key: "screen", Width: 2560, Height: 2560, Fit: "contain"},
}

var recipesV2 = []Recipe{
	{Key: "micro", Width: 96, Height: 96, Fit: "cover"},
	{Key: "dense", Width: 320, Height: 320, Fit: "cover"},
	{Key: "catalogue", Width: 768, Height: 768, Fit: "contain"},
	{Key: "tile", Width: 768, Height: 768, Fit: "cover"},
	{Key: "screen", Width: 1440, Height: 1440, Fit: "contain"},
	{Key: "lightbox", Width: 2560, Height: 2560, Fit: "contain"},
	{Key: "zoom", Width: 4096, Height: 4096, Fit: "contain"},
}

type Request struct {
	RecipeKey string
	Format    OutputFormat
	Consumer  Consumer
}

type Decision struct {
	RecipeKey        string
	Format           OutputFormat
	Consumer         Consumer
	Action           Action
	Reason           Reason
	Service          ServiceLevel
	Retention        Retention
	PublicationOrder int
	RenderKey        string
	EquivalentTo     string
	OutputWidth      int
	OutputHeight     int
}

type Plan struct {
	Version   int
	Decisions []Decision
}

// Automatic evaluates every supported named recipe and output format. The
// complete result makes deferred work observable without scheduling it.
func Automatic(source SourceFacts, policy Policy) (Plan, error) {
	recipes, err := recipesForVersion(policy.Version)
	if err != nil {
		return Plan{}, err
	}
	requests := make([]Request, 0, len(recipes)*3)
	for _, recipe := range recipes {
		for _, format := range []OutputFormat{FormatJPEG, FormatAVIF, FormatJXL} {
			requests = append(requests, Request{RecipeKey: recipe.Key, Format: format, Consumer: ConsumerAutomatic})
		}
	}
	return plan(source, policy, requests)
}

// Exact plans explicit client, AI/OCR, export, or deep-zoom requirements. An
// exact dependency is never suppressed by automatic value rules.
func Exact(source SourceFacts, policy Policy, requests []Request) (Plan, error) {
	if len(requests) == 0 {
		return Plan{}, invalid("at least one exact request is required")
	}
	for _, request := range requests {
		if request.Consumer == ConsumerAutomatic {
			return Plan{}, invalid("exact requests must name an exact consumer")
		}
	}
	return plan(source, policy, requests)
}

func plan(source SourceFacts, policy Policy, requests []Request) (Plan, error) {
	if err := validateSource(source); err != nil {
		return Plan{}, err
	}
	if err := validatePolicyForVersion(policy); err != nil {
		return Plan{}, err
	}
	seen := make(map[string]struct{}, len(requests))
	decisions := make([]Decision, 0, len(requests))
	for _, request := range requests {
		recipe, ok := recipeByKey(policy.Version, request.RecipeKey)
		if !ok || !validOutputFormat(request.Format) || !validConsumer(request.Consumer) {
			return Plan{}, invalid("request contains an unsupported recipe, format, or consumer")
		}
		if err := validateConsumerRequest(policy, recipe, request); err != nil {
			return Plan{}, err
		}
		identity := recipe.Key + "\x00" + string(request.Format) + "\x00" + string(request.Consumer)
		if _, exists := seen[identity]; exists {
			return Plan{}, invalid("duplicate derivative consumer request")
		}
		seen[identity] = struct{}{}
		decision := decide(source, policy, recipe, request)
		decisions = append(decisions, decision)
	}
	sort.Slice(decisions, func(i, j int) bool {
		if decisions[i].PublicationOrder != decisions[j].PublicationOrder {
			return decisions[i].PublicationOrder < decisions[j].PublicationOrder
		}
		if actionOrder(decisions[i].Action) != actionOrder(decisions[j].Action) {
			return actionOrder(decisions[i].Action) < actionOrder(decisions[j].Action)
		}
		if decisions[i].RecipeKey != decisions[j].RecipeKey {
			return decisions[i].RecipeKey < decisions[j].RecipeKey
		}
		if decisions[i].Format != decisions[j].Format {
			return decisions[i].Format < decisions[j].Format
		}
		return decisions[i].Consumer < decisions[j].Consumer
	})
	if len(decisions) > 1 {
		canonical := make(map[string]string)
		for index := range decisions {
			decision := &decisions[index]
			if decision.Action != ActionGenerate || decision.Consumer != ConsumerAutomatic {
				continue
			}
			if existing, ok := canonical[decision.RenderKey]; ok {
				decision.Action = ActionSkip
				decision.Reason = ReasonEquivalentRender
				decision.EquivalentTo = existing
				continue
			}
			canonical[decision.RenderKey] = decision.RecipeKey + ":" + string(decision.Format)
		}
	}
	return Plan{Version: policy.Version, Decisions: decisions}, nil
}

func decide(source SourceFacts, policy Policy, recipe Recipe, request Request) Decision {
	width, height := effectiveDimensions(source, recipe)
	decision := Decision{
		RecipeKey:        recipe.Key,
		Format:           request.Format,
		Consumer:         request.Consumer,
		Action:           ActionDefer,
		Reason:           ReasonPolicyOnDemand,
		Service:          serviceFor(recipe.Key),
		Retention:        RetentionReclaimable,
		PublicationOrder: publicationOrder(recipe.Key),
		OutputWidth:      width,
		OutputHeight:     height,
	}
	decision.RenderKey = renderKey(source, policy, recipe, request.Format, width, height)
	if request.Consumer != ConsumerAutomatic {
		decision.Action = ActionGenerate
		decision.Reason = ReasonExactConsumer
		if request.Consumer == ConsumerAI || request.Consumer == ConsumerOCR {
			decision.Service = ServiceFeatureDependency
			decision.Retention = RetentionPolicyRequired
		} else {
			decision.Service = ServiceInteractiveDetail
		}
		return decision
	}
	switch recipe.Key {
	case "catalogue", "dense", "micro":
		if request.Format == policy.CatalogueFormat ||
			(policy.JPEGCompatibility == JPEGCatalogue && request.Format == FormatJPEG) {
			decision.Action = ActionGenerate
			decision.Reason = ReasonRequiredCatalogue
			decision.Service = ServiceImmediateCatalogue
			decision.Retention = RetentionPolicyRequired
		} else {
			decision.Reason = ReasonUnselectedFormat
		}
	case "screen":
		if request.Format != policy.PreferredBrowsingFormat {
			decision.Reason = ReasonUnselectedFormat
		} else if policy.PrewarmBrowsing {
			decision.Action = ActionGenerate
			decision.Reason = ReasonConfiguredPrewarm
			decision.Retention = RetentionPolicyRequired
		}
	case "lightbox":
		if request.Format != policy.PreferredBrowsingFormat {
			decision.Reason = ReasonUnselectedFormat
		} else if policy.PrewarmFullScreen {
			decision.Action = ActionGenerate
			decision.Reason = ReasonConfiguredPrewarm
			decision.Retention = RetentionPolicyRequired
		}
	case "tile", "zoom":
		decision.Reason = ReasonInteractiveOnly
	}
	return decision
}

func ValidatePolicy(policy Policy) error {
	if policy.Version != Version || !validOutputFormat(policy.PreferredBrowsingFormat) ||
		!validOutputFormat(policy.CatalogueFormat) ||
		(policy.JPEGCompatibility != JPEGCatalogue && policy.JPEGCompatibility != JPEGOnDemand) ||
		(policy.Quality != QualityBalanced && policy.Quality != QualityMaximum) {
		return invalid("policy contains an unsupported version or choice")
	}
	if policy.PrewarmBrowsing || policy.PrewarmFullScreen {
		return invalid("performance controls are not derivative policy identity")
	}
	return validatePolicyChoices(policy, false)
}

func validatePolicyV2(policy Policy) error {
	if policy.Version != V2Version || !validOutputFormat(policy.PreferredBrowsingFormat) ||
		!validOutputFormat(policy.CatalogueFormat) ||
		(policy.JPEGCompatibility != JPEGCatalogue && policy.JPEGCompatibility != JPEGOnDemand) ||
		(policy.Quality != QualityBalanced && policy.Quality != QualityMaximum) {
		return invalid("policy contains an unsupported version or choice")
	}
	return validatePolicyChoices(policy, true)
}

func validatePolicyForVersion(policy Policy) error {
	switch policy.Version {
	case Version:
		return ValidatePolicy(policy)
	case V2Version:
		return validatePolicyV2(policy)
	default:
		return invalid("policy contains an unsupported version")
	}
}

func validatePolicyChoices(policy Policy, allowPrewarm bool) error {
	if policy.CatalogueFormat != FormatJPEG && policy.CatalogueFormat != policy.PreferredBrowsingFormat {
		return invalid("catalogue format must be JPEG or the preferred browsing format")
	}
	if allowPrewarm && policy.PrewarmFullScreen && !policy.PrewarmBrowsing {
		return invalid("full-screen prewarming requires browsing prewarming")
	}
	if len(policy.OnDemandFallbacks) > 2 {
		return invalid("at most two on-demand fallback formats are allowed")
	}
	seen := make(map[OutputFormat]struct{}, len(policy.OnDemandFallbacks))
	for _, format := range policy.OnDemandFallbacks {
		if !validOutputFormat(format) {
			return invalid("policy contains an unsupported fallback format")
		}
		if format == policy.PreferredBrowsingFormat {
			return invalid("preferred format must not be repeated as a fallback")
		}
		if _, ok := seen[format]; ok {
			return invalid("fallback formats must be unique")
		}
		seen[format] = struct{}{}
	}
	if policy.PreferredBrowsingFormat != FormatJPEG {
		if _, ok := seen[FormatJPEG]; !ok {
			return invalid("a non-JPEG browsing format requires a JPEG fallback")
		}
	}
	return nil
}

func validateSource(source SourceFacts) error {
	if source.RevisionID != strings.ToLower(strings.TrimSpace(source.RevisionID)) ||
		!revisionIDPattern.MatchString(source.RevisionID) || source.Bytes < 1 ||
		source.SourceWidth < 1 || source.SourceHeight < 1 || source.Width < 1 || source.Height < 1 ||
		source.SourceWidth > 1_000_000 || source.SourceHeight > 1_000_000 ||
		source.Width > 1_000_000 || source.Height > 1_000_000 ||
		int64(source.SourceWidth) > 2_000_000_000/int64(source.SourceHeight) ||
		int64(source.Width) > 2_000_000_000/int64(source.Height) {
		return invalid("source identity, size, or dimensions are invalid")
	}
	if source.Orientation < 1 || source.Orientation > 8 {
		return invalid("source orientation is invalid")
	}
	if source.Orientation >= 5 {
		if source.Width != source.SourceHeight || source.Height != source.SourceWidth {
			return invalid("corrected source dimensions do not match orientation")
		}
	} else if source.Width != source.SourceWidth || source.Height != source.SourceHeight {
		return invalid("corrected source dimensions do not match orientation")
	}
	if _, ok := imageformat.Describe(source.Format); !ok {
		return invalid("source format is unsupported")
	}
	if !validFact(source.Alpha) || !validFact(source.HDR) || source.BitDepth < 0 || source.BitDepth > 64 ||
		!validSourceClass(source.Class) || !validColorFamily(source.ColorFamily) || !validTransfer(source.Transfer) ||
		(source.InputProfileSHA256 != "" && !digestPattern.MatchString(source.InputProfileSHA256)) {
		return invalid("source fidelity facts are invalid")
	}
	return nil
}

func validOutputFormat(format OutputFormat) bool {
	return format == FormatJPEG || format == FormatAVIF || format == FormatJXL
}

func validConsumer(consumer Consumer) bool {
	switch consumer {
	case ConsumerAutomatic, ConsumerCompatibility, ConsumerPreferredUI, ConsumerAI, ConsumerOCR, ConsumerExport,
		ConsumerDeepZoom:
		return true
	default:
		return false
	}
}

func validateConsumerRequest(policy Policy, recipe Recipe, request Request) error {
	switch request.Consumer {
	case ConsumerPreferredUI:
		if request.Format != policy.PreferredBrowsingFormat {
			return invalid("preferred UI requests must use the preferred browsing format")
		}
	case ConsumerCompatibility:
		if request.Format != policy.PreferredBrowsingFormat && !containsFormat(policy.OnDemandFallbacks, request.Format) {
			return invalid("compatibility UI requests must use the preferred format or an allowed fallback")
		}
	case ConsumerDeepZoom:
		if policy.Version != V2Version || recipe.Key != "zoom" {
			return invalid("deep-zoom requests must use the zoom recipe")
		}
	}
	return nil
}

func containsFormat(formats []OutputFormat, wanted OutputFormat) bool {
	for _, format := range formats {
		if format == wanted {
			return true
		}
	}
	return false
}

func validFact(fact Fact) bool { return fact == FactUnknown || fact == FactNo || fact == FactYes }

func validSourceClass(class SourceClass) bool {
	switch class {
	case ClassUnknown, ClassPhotograph, ClassCameraRAW, ClassScan, ClassGraphic:
		return true
	default:
		return false
	}
}

func validColorFamily(family ColorFamily) bool {
	switch family {
	case ColorUnknown, ColorSRGB, ColorDisplayP3, ColorAdobeRGB, ColorOther:
		return true
	default:
		return false
	}
}

func validTransfer(transfer Transfer) bool {
	switch transfer {
	case TransferUnknown, TransferSDR, TransferPQ, TransferHLG, TransferLinear:
		return true
	default:
		return false
	}
}

func recipesForVersion(version int) ([]Recipe, error) {
	switch version {
	case Version:
		return recipesV3, nil
	case V2Version:
		return recipesV2, nil
	default:
		return nil, invalid("policy contains an unsupported version")
	}
}

func recipeByKey(version int, key string) (Recipe, bool) {
	recipes, err := recipesForVersion(version)
	if err != nil {
		return Recipe{}, false
	}
	for _, recipe := range recipes {
		if recipe.Key == key {
			return recipe, true
		}
	}
	return Recipe{}, false
}

func serviceFor(recipe string) ServiceLevel {
	switch recipe {
	case "micro", "dense", "catalogue":
		return ServiceImmediateCatalogue
	case "screen":
		return ServiceBrowsing
	case "lightbox":
		return ServiceRichBackground
	default:
		return ServiceInteractiveDetail
	}
}

func publicationOrder(recipe string) int {
	switch recipe {
	case "catalogue":
		return 0
	case "dense":
		return 10
	case "micro":
		return 20
	case "screen":
		return 100
	case "lightbox":
		return 200
	case "tile":
		return 300
	default:
		return 400
	}
}

func actionOrder(action Action) int {
	if action == ActionGenerate {
		return 0
	}
	if action == ActionDefer {
		return 1
	}
	return 2
}

func effectiveDimensions(source SourceFacts, recipe Recipe) (int, int) {
	if recipe.Fit != "contain" {
		scale := math.Max(float64(recipe.Width)/float64(source.Width), float64(recipe.Height)/float64(source.Height))
		if scale <= 1 {
			return recipe.Width, recipe.Height
		}
		width := min(source.Width, recipe.Width)
		height := min(source.Height, recipe.Height)
		targetAspect := float64(recipe.Width) / float64(recipe.Height)
		if float64(width)/float64(height) > targetAspect {
			width = max(1, int(math.Round(float64(height)*targetAspect)))
		} else {
			height = max(1, int(math.Round(float64(width)/targetAspect)))
		}
		return width, height
	}
	scale := math.Min(float64(recipe.Width)/float64(source.Width), float64(recipe.Height)/float64(source.Height))
	if scale > 1 {
		scale = 1
	}
	width := max(1, int(math.Round(float64(source.Width)*scale)))
	height := max(1, int(math.Round(float64(source.Height)*scale)))
	return width, height
}

func renderKey(source SourceFacts, policy Policy, recipe Recipe, format OutputFormat, width, height int) string {
	fitIdentity := recipe.Fit
	if recipe.Fit == "cover" {
		// Cover recipes retain their named crop identity until the executor has
		// an exact focal/crop equivalence proof.
		fitIdentity += ":" + recipe.Key
	}
	descriptor, _ := imageformat.Describe(source.Format)
	canonical := fmt.Sprintf(
		"derivative-render/v%d|contract=%s|revision=%s|source_format=%s|source_class=%s|source_width=%d|source_height=%d|corrected_width=%d|corrected_height=%d|orientation=%d|format=%s|quality=%s|fit=%s|width=%d|height=%d|alpha=%s|hdr=%s|bitdepth=%d|color_family=%s|transfer=%s|input_profile_sha256=%s|output_profile=srgb-v1|matte=ffffff|tonemap=bounded-v1",
		policy.Version, RenderContract, source.RevisionID, descriptor.MIME, source.Class, source.SourceWidth, source.SourceHeight,
		source.Width, source.Height, source.Orientation, format, policy.Quality, fitIdentity, width, height,
		source.Alpha, source.HDR, source.BitDepth, source.ColorFamily, source.Transfer, source.InputProfileSHA256,
	)
	digest := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(digest[:])
}

func invalid(message string) error { return fmt.Errorf("%w: %s", ErrInvalidPlan, message) }
