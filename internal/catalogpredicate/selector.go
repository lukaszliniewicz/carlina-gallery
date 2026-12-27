package catalogpredicate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Selector is the private Places-facing combined document. Exactly one of
// Scalar or Expression is present; presentation Sort is optional and never
// changes the underlying predicate feature categories.
type Selector struct {
	Version    int         `json:"version"`
	Scalar     *Filter     `json:"scalar,omitempty"`
	Expression *Expression `json:"expression,omitempty"`
	Sort       string      `json:"sort,omitempty"`
}

const (
	SelectorVersion            = 7
	TextSelectorVersion        = 8
	AnalysisTagSelectorVersion = 9
)

var ErrInvalidSelector = fmt.Errorf("catalog selector is invalid")

var selectorSorts = map[string]struct{}{
	"capture_newest": {}, "capture_oldest": {}, "import_newest": {}, "import_oldest": {}, "filename_ascending": {},
}

// SelectorDescriptor is safe category-only metadata: no term, date, rating,
// tag, album, raw predicate JSON, or digest value is retained here.
type SelectorDescriptor struct {
	Version  int
	Form     string
	Features FeatureMask
	HasSort  bool
}

func NormalizeSelector(selector Selector) (Selector, error) {
	if selector.Version == 0 {
		selector.Version = SelectorVersion
		if selector.Scalar != nil {
			selector.Version = scalarSelectorVersion(*selector.Scalar)
		}
	}
	if selector.Version != SelectorVersion && selector.Version != TextSelectorVersion && selector.Version != AnalysisTagSelectorVersion {
		return Selector{}, invalidSelector("version")
	}
	if (selector.Scalar == nil) == (selector.Expression == nil) {
		return Selector{}, invalidSelector("predicate form")
	}
	if err := validateSort(selector.Sort); err != nil {
		return Selector{}, err
	}
	if selector.Scalar != nil {
		normalized, err := NormalizeFilter(*selector.Scalar)
		if err != nil {
			return Selector{}, fmt.Errorf("%w: scalar: %v", ErrInvalidSelector, err)
		}
		if selector.Version < AnalysisTagSelectorVersion && normalized.HasAnalysisTagPredicates() {
			return Selector{}, invalidSelector("analysis tags require version 9")
		}
		if selector.Version == SelectorVersion && normalized.HasTextPredicates() {
			return Selector{}, invalidSelector("text requires version 8")
		}
		selector.Version = scalarSelectorVersion(normalized)
		selector.Scalar = &normalized
		selector.Expression = nil
		return selector, nil
	}
	if selector.Version != SelectorVersion {
		return Selector{}, invalidSelector("expression version")
	}
	normalized, err := NormalizeExpression(*selector.Expression)
	if err != nil {
		return Selector{}, fmt.Errorf("%w: expression: %v", ErrInvalidSelector, err)
	}
	selector.Expression = &normalized
	selector.Scalar = nil
	return selector, nil
}

func validateSort(value string) error {
	if value == "" {
		return nil
	}
	if value != strings.TrimSpace(value) || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return invalidSelector("sort")
	}
	if _, accepted := selectorSorts[value]; !accepted {
		return invalidSelector("sort")
	}
	return nil
}

func (selector Selector) Descriptor() SelectorDescriptor {
	descriptor := SelectorDescriptor{Version: selector.Version, HasSort: selector.Sort != ""}
	if selector.Scalar != nil {
		descriptor.Form = "scalar"
		descriptor.Features = selector.Scalar.FeatureMask()
	}
	if selector.Expression != nil {
		descriptor.Form = "expression"
		descriptor.Features = selector.Expression.FeatureMask()
	}
	return descriptor
}

func CanonicalSelectorJSON(selector Selector) ([]byte, error) {
	normalized, err := NormalizeSelector(selector)
	if err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}
func SelectorDigest(selector Selector) (string, error) {
	canonical, err := CanonicalSelectorJSON(selector)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}
func (selector Selector) Digest() string {
	digest, err := SelectorDigest(selector)
	if err != nil {
		return ""
	}
	return digest
}
func (selector Selector) CanonicalJSON() ([]byte, error) { return CanonicalSelectorJSON(selector) }
func invalidSelector(reason string) error                { return fmt.Errorf("%w: %s", ErrInvalidSelector, reason) }

// DecodeSelectorJSON accepts only the strict selector wire grammar. Unknown,
// duplicate, null, and trailing fields are rejected before normalization;
// callers receive the normalized value whose CanonicalJSON re-encodes it.
func DecodeSelectorJSON(raw []byte) (Selector, error) {
	if len(raw) == 0 || len(raw) > maxExpressionJSONBytes || !utf8.Valid(raw) {
		return Selector{}, invalidSelector("JSON size")
	}
	document, err := decodeObject(raw, map[string]struct{}{"version": {}, "scalar": {}, "expression": {}, "sort": {}})
	if err != nil {
		return Selector{}, invalidSelector("JSON object")
	}
	version, err := decodeInt(document["version"])
	if err != nil || (version != SelectorVersion && version != TextSelectorVersion && version != AnalysisTagSelectorVersion) {
		return Selector{}, invalidSelector("version")
	}
	selector := Selector{Version: version}
	if value, present := document["sort"]; present {
		selector.Sort, err = decodeSelectorString(value)
		if err != nil {
			return Selector{}, invalidSelector("sort")
		}
	}
	if value, present := document["scalar"]; present {
		filter, decodeErr := decodeFilterJSON(value, version)
		if decodeErr != nil {
			return Selector{}, fmt.Errorf("%w: scalar: %v", ErrInvalidSelector, decodeErr)
		}
		selector.Scalar = &filter
	}
	if value, present := document["expression"]; present {
		expression, decodeErr := decodeExpressionJSON(value)
		if decodeErr != nil {
			return Selector{}, fmt.Errorf("%w: expression: %v", ErrInvalidSelector, decodeErr)
		}
		selector.Expression = &expression
	}
	return NormalizeSelector(selector)
}

func decodeFilterJSON(raw []byte, version int) (Filter, error) {
	fields := map[string]struct{}{"filename_terms": {}, "capture_after": {}, "capture_before": {}, "album_id": {}, "favorite": {}, "rating_min": {}, "library_favorite": {}, "library_rating_min": {}, "tag_ids": {}, "tag_branch_ids": {}}
	if version >= TextSelectorVersion {
		fields["text_terms"] = struct{}{}
	}
	if version == AnalysisTagSelectorVersion {
		fields["analysis_tag_ids"] = struct{}{}
		fields["analysis_tag_branch_ids"] = struct{}{}
	}
	object, err := decodeObject(raw, fields)
	if err != nil {
		return Filter{}, err
	}
	var filter Filter
	if value, present := object["analysis_tag_ids"]; present {
		filter.AnalysisTagNodeIDs, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["analysis_tag_branch_ids"]; present {
		filter.AnalysisTagBranchNodeIDs, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["text_terms"]; present {
		filter.TextTerms, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["filename_terms"]; present {
		filter.FilenameTerms, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["capture_after"]; present {
		filter.CaptureAfter, err = decodeTime(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["capture_before"]; present {
		filter.CaptureBefore, err = decodeTime(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["album_id"]; present {
		filter.AlbumID, err = decodeSelectorString(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["favorite"]; present {
		if err := json.Unmarshal(value, &filter.Favorite); err != nil {
			return Filter{}, invalidExpression("boolean")
		}
	}
	if value, present := object["rating_min"]; present {
		filter.RatingMin, err = decodeInt(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["library_favorite"]; present {
		if err := json.Unmarshal(value, &filter.LibraryFavorite); err != nil {
			return Filter{}, invalidExpression("boolean")
		}
	}
	if value, present := object["library_rating_min"]; present {
		filter.LibraryRatingMin, err = decodeInt(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["tag_ids"]; present {
		filter.ExactTagNodeIDs, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	if value, present := object["tag_branch_ids"]; present {
		filter.TagBranchNodeIDs, err = decodeStrings(value)
		if err != nil {
			return Filter{}, err
		}
	}
	return filter, nil
}

func decodeSelectorString(raw []byte) (string, error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", invalidSelector("string")
	}
	if err := validateJSONStringSurrogates(raw); err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", invalidSelector("string")
	}
	return value, nil
}

func scalarSelectorVersion(filter Filter) int {
	if filter.HasAnalysisTagPredicates() {
		return AnalysisTagSelectorVersion
	}
	if filter.HasTextPredicates() {
		return TextSelectorVersion
	}
	return SelectorVersion
}
