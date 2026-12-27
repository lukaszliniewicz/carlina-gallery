// Package catalogpredicate owns the dependency-free, canonical catalogue
// predicate grammar. It deliberately knows nothing about callers, identity,
// database handles, or Places: those layers supply authority and SQL references.
package catalogpredicate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Filter is the canonical scalar catalogue predicate. Existing leaves retain
// their v6 cursor-digest representation; text adds v8 and model tags add v9.
// Selector versions and expression versions have separate historical domains.
type Filter struct {
	TextTerms                []string   `json:"text_terms,omitempty"`
	FilenameTerms            []string   `json:"filename_terms,omitempty"`
	CaptureAfter             *time.Time `json:"capture_after,omitempty"`
	CaptureBefore            *time.Time `json:"capture_before,omitempty"`
	AlbumID                  string     `json:"album_id,omitempty"`
	Favorite                 bool       `json:"favorite,omitempty"`
	RatingMin                int        `json:"rating_min,omitempty"`
	LibraryFavorite          bool       `json:"library_favorite,omitempty"`
	LibraryRatingMin         int        `json:"library_rating_min,omitempty"`
	ExactTagNodeIDs          []string   `json:"tag_ids,omitempty"`
	TagBranchNodeIDs         []string   `json:"tag_branch_ids,omitempty"`
	AnalysisTagNodeIDs       []string   `json:"analysis_tag_ids,omitempty"`
	AnalysisTagBranchNodeIDs []string   `json:"analysis_tag_branch_ids,omitempty"`
}

const (
	FilterVersion            = "catalog-filter-v6"
	TextFilterVersion        = "catalog-filter-v8"
	AnalysisTagFilterVersion = "catalog-filter-v9"
	MaxTerms                 = 4
	maxTermRunes             = 64
	maxQueryBytes            = 256
	MaxTagPredicates         = 8
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// FeatureMask reveals only predicate categories. It is safe to persist or
// expose where a caller needs dynamic authority routing, unlike the predicate
// values themselves.
type FeatureMask uint16

const (
	HasFilename FeatureMask = 1 << iota
	HasCaptureBounds
	HasTags
	HasAlbum
	HasPrivatePreferences
	HasLibraryPreferences
	HasText
	HasAnalysisTags
)

func (filter Filter) FeatureMask() FeatureMask {
	var mask FeatureMask
	if len(filter.AnalysisTagNodeIDs) != 0 || len(filter.AnalysisTagBranchNodeIDs) != 0 {
		mask |= HasAnalysisTags
	}
	if len(filter.TextTerms) != 0 {
		mask |= HasText
	}
	if len(filter.FilenameTerms) != 0 {
		mask |= HasFilename
	}
	if filter.CaptureAfter != nil || filter.CaptureBefore != nil {
		mask |= HasCaptureBounds
	}
	if len(filter.ExactTagNodeIDs) != 0 || len(filter.TagBranchNodeIDs) != 0 {
		mask |= HasTags
	}
	if filter.AlbumID != "" {
		mask |= HasAlbum
	}
	if filter.Favorite || filter.RatingMin != 0 {
		mask |= HasPrivatePreferences
	}
	if filter.LibraryFavorite || filter.LibraryRatingMin != 0 {
		mask |= HasLibraryPreferences
	}
	return mask
}

func (filter Filter) HasAnalysisTagPredicates() bool {
	return filter.FeatureMask()&HasAnalysisTags != 0
}
func (filter Filter) HasAnalysisPredicates() bool {
	return filter.HasTextPredicates() || filter.HasAnalysisTagPredicates()
}
func (filter Filter) HasTextPredicates() bool { return filter.FeatureMask()&HasText != 0 }
func (filter Filter) HasAnyPredicates() bool  { return filter.FeatureMask() != 0 }
func (filter Filter) HasTagPredicates() bool  { return filter.FeatureMask()&HasTags != 0 }
func (filter Filter) HasAlbumPredicate() bool { return filter.FeatureMask()&HasAlbum != 0 }
func (filter Filter) HasPrivatePreferencePredicates() bool {
	return filter.FeatureMask()&HasPrivatePreferences != 0
}
func (filter Filter) HasLibraryPreferencePredicates() bool {
	return filter.FeatureMask()&HasLibraryPreferences != 0
}
func (filter Filter) HasPreferencePredicates() bool {
	return filter.FeatureMask()&(HasPrivatePreferences|HasLibraryPreferences) != 0
}

// ParseFilenameQuery accepts bounded literal terms and ASCII-double-quoted
// phrases. It has no escaping, Boolean, path, glob, or ranking syntax.
func ParseFilenameQuery(value string) ([]string, error) {
	if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("catalog filename query format")
	}
	value = norm.NFC.String(value)
	terms := make([]string, 0, MaxTerms)
	for index := 0; index < len(value); {
		for index < len(value) {
			character, size := utf8.DecodeRuneInString(value[index:])
			if !unicode.IsSpace(character) {
				break
			}
			index += size
		}
		if index == len(value) {
			break
		}
		if len(terms) == MaxTerms {
			return nil, fmt.Errorf("catalog filename query terms")
		}
		if value[index] == '"' {
			index++
			start := index
			for index < len(value) && value[index] != '"' {
				_, size := utf8.DecodeRuneInString(value[index:])
				index += size
			}
			if index == len(value) {
				return nil, fmt.Errorf("catalog filename query format")
			}
			raw := value[start:index]
			if raw == "" || unicode.IsSpace(firstRune(raw)) || unicode.IsSpace(lastRune(raw)) {
				return nil, fmt.Errorf("catalog filename query format")
			}
			phrase := strings.Join(strings.Fields(raw), " ")
			if err := validateFilenamePhrase(phrase); err != nil {
				return nil, err
			}
			terms = append(terms, phrase)
			index++
			if index < len(value) {
				character, _ := utf8.DecodeRuneInString(value[index:])
				if !unicode.IsSpace(character) {
					return nil, fmt.Errorf("catalog filename query format")
				}
			}
			continue
		}
		start := index
		for index < len(value) {
			character, size := utf8.DecodeRuneInString(value[index:])
			if unicode.IsSpace(character) {
				break
			}
			if character == '"' {
				return nil, fmt.Errorf("catalog filename query format")
			}
			index += size
		}
		if err := validateFilenameTerm(value[start:index]); err != nil {
			return nil, err
		}
		terms = append(terms, value[start:index])
	}
	if len(terms) == 0 {
		return nil, fmt.Errorf("catalog filename query terms")
	}
	if len(strings.Join(terms, " ")) > maxQueryBytes {
		return nil, fmt.Errorf("catalog filename query length")
	}
	return terms, nil
}

// NormalizeFilter returns a canonical scalar predicate suitable for digesting
// and SQL binding. Programmatic phrase terms must already be canonical.
func NormalizeFilter(filter Filter) (Filter, error) {
	var err error
	filter.FilenameTerms, err = normalizeLiteralTerms(filter.FilenameTerms)
	if err != nil {
		return Filter{}, err
	}
	filter.TextTerms, err = normalizeLiteralTerms(filter.TextTerms)
	if err != nil {
		return Filter{}, fmt.Errorf("catalog text query: %w", err)
	}
	if filter.CaptureAfter != nil {
		value := filter.CaptureAfter.UTC()
		filter.CaptureAfter = &value
	}
	if filter.CaptureBefore != nil {
		value := filter.CaptureBefore.UTC()
		filter.CaptureBefore = &value
	}
	if filter.CaptureAfter != nil && filter.CaptureBefore != nil && !filter.CaptureAfter.Before(*filter.CaptureBefore) {
		return Filter{}, fmt.Errorf("catalog capture range")
	}
	albumID := strings.TrimSpace(filter.AlbumID)
	if albumID != filter.AlbumID {
		return Filter{}, fmt.Errorf("catalog album identity")
	}
	filter.AlbumID = strings.ToLower(albumID)
	if filter.AlbumID != "" && !uuidPattern.MatchString(filter.AlbumID) {
		return Filter{}, fmt.Errorf("catalog album identity")
	}
	if filter.RatingMin < 0 || filter.RatingMin > 5 {
		return Filter{}, fmt.Errorf("catalog rating predicate")
	}
	if filter.LibraryRatingMin < 0 || filter.LibraryRatingMin > 5 {
		return Filter{}, fmt.Errorf("catalog library rating predicate")
	}
	exact, branch, err := normalizeTagPredicates(filter.ExactTagNodeIDs, filter.TagBranchNodeIDs)
	if err != nil {
		return Filter{}, err
	}
	filter.ExactTagNodeIDs, filter.TagBranchNodeIDs = exact, branch
	analysisExact, analysisBranch, err := normalizeTagPredicates(filter.AnalysisTagNodeIDs, filter.AnalysisTagBranchNodeIDs)
	if err != nil {
		return Filter{}, err
	}
	if len(exact)+len(branch)+len(analysisExact)+len(analysisBranch) > MaxTagPredicates {
		return Filter{}, fmt.Errorf("catalog tag predicate cap")
	}
	filter.AnalysisTagNodeIDs, filter.AnalysisTagBranchNodeIDs = analysisExact, analysisBranch
	return filter, nil
}

// ParseTextQuery uses the same bounded literal and phrase grammar as filenames.
func ParseTextQuery(value string) ([]string, error) {
	terms, err := ParseFilenameQuery(value)
	if err != nil {
		return nil, fmt.Errorf("catalog text query: %w", err)
	}
	return terms, nil
}

func normalizeLiteralTerms(terms []string) ([]string, error) {
	if len(terms) > MaxTerms {
		return nil, fmt.Errorf("catalog filename query terms")
	}
	if len(terms) > 0 {
		canonical := make([]string, len(terms))
		total := 0
		for index, term := range terms {
			if !utf8.ValidString(term) || strings.IndexFunc(term, unicode.IsControl) >= 0 {
				return nil, fmt.Errorf("catalog filename query format")
			}
			fields := strings.Fields(term)
			if len(fields) == 0 || strings.Join(fields, " ") != term {
				return nil, fmt.Errorf("catalog filename query format")
			}
			term = norm.NFC.String(term)
			if err := validateFilenamePhrase(term); err != nil {
				return nil, err
			}
			canonical[index] = term
			total += len(term)
			if index > 0 {
				total++
			}
		}
		if total > maxQueryBytes {
			return nil, fmt.Errorf("catalog filename query length")
		}
		terms = canonical
	}
	return terms, nil
}

func normalizeTagPredicates(exactIDs, branchIDs []string) ([]string, []string, error) {
	normalize := func(values []string) ([]string, error) {
		result := make([]string, 0, len(values))
		for _, value := range values {
			value = strings.ToLower(strings.TrimSpace(value))
			if !uuidPattern.MatchString(value) {
				return nil, fmt.Errorf("catalog tag node identity")
			}
			result = append(result, value)
		}
		sort.Strings(result)
		return dedupeTagIDs(result), nil
	}
	exact, err := normalize(exactIDs)
	if err != nil {
		return nil, nil, err
	}
	branch, err := normalize(branchIDs)
	if err != nil {
		return nil, nil, err
	}
	if len(exact) > 0 && len(branch) > 0 {
		filtered := branch[:0]
		for _, branchID := range branch {
			index := sort.SearchStrings(exact, branchID)
			if index == len(exact) || exact[index] != branchID {
				filtered = append(filtered, branchID)
			}
		}
		branch = filtered
	}
	if len(exact)+len(branch) > MaxTagPredicates {
		return nil, nil, fmt.Errorf("catalog tag predicate cap")
	}
	return exact, branch, nil
}

// NormalizeTagPredicates is exposed for legacy query builders which bind tag
// arrays separately from the neutral scalar document.
func NormalizeTagPredicates(exactIDs, branchIDs []string) ([]string, []string, error) {
	return normalizeTagPredicates(exactIDs, branchIDs)
}

func dedupeTagIDs(values []string) []string {
	if len(values) < 2 {
		return values
	}
	write := 1
	for read := 1; read < len(values); read++ {
		if values[read] == values[write-1] {
			continue
		}
		values[write] = values[read]
		write++
	}
	return values[:write]
}
func validateFilenameTerm(term string) error {
	if strings.IndexFunc(term, unicode.IsSpace) >= 0 {
		return fmt.Errorf("catalog filename query term")
	}
	return validateFilenamePhrase(term)
}
func validateFilenamePhrase(term string) error {
	runes := utf8.RuneCountInString(term)
	if term == "" || runes < 3 || runes > maxTermRunes || strings.ContainsAny(term, `/\\"'“”‘’*?[]{}`) || strings.IndexFunc(term, unicode.IsControl) >= 0 || strings.TrimSpace(term) != term || strings.Join(strings.Fields(term), " ") != term {
		return fmt.Errorf("catalog filename query term")
	}
	return nil
}
func firstRune(value string) rune { character, _ := utf8.DecodeRuneInString(value); return character }
func lastRune(value string) rune {
	character, _ := utf8.DecodeLastRuneInString(value)
	return character
}

// FilenameLikePatterns supplies the fixed four literal LIKE patterns.
func FilenameLikePatterns(filter Filter) [MaxTerms]string {
	patterns := [MaxTerms]string{"%", "%", "%", "%"}
	for index, term := range filter.FilenameTerms {
		patterns[index] = literalLikePattern(term)
	}
	return patterns
}

func literalLikePattern(term string) string {
	term = strings.ReplaceAll(term, "\\", "\\\\")
	term = strings.ReplaceAll(term, "%", "\\%")
	term = strings.ReplaceAll(term, "_", "\\_")
	return "%" + term + "%"
}

// TextLikePatterns is a bounded array; its values are bound, never SQL syntax.
func TextLikePatterns(filter Filter) []string {
	patterns := make([]string, len(filter.TextTerms))
	for index, term := range filter.TextTerms {
		patterns[index] = literalLikePattern(term)
	}
	return patterns
}

// DigestParts preserves the established no-text scalar cursor representation.
// Text adds its own versioned prefix without reinterpreting existing leaves.
func DigestParts(filter Filter) []string {
	parts := []string{FilterVersion, strings.Join(filter.FilenameTerms, "\x1f")}
	if filter.CaptureAfter != nil {
		parts = append(parts, filter.CaptureAfter.UTC().Format(time.RFC3339Nano))
	} else {
		parts = append(parts, "")
	}
	if filter.CaptureBefore != nil {
		parts = append(parts, filter.CaptureBefore.UTC().Format(time.RFC3339Nano))
	} else {
		parts = append(parts, "")
	}
	parts = append(parts, filter.AlbumID, strings.Join(filter.ExactTagNodeIDs, "\x1f"), strings.Join(filter.TagBranchNodeIDs, "\x1f"))
	if filter.Favorite {
		parts = append(parts, "1")
	} else {
		parts = append(parts, "0")
	}
	parts = append(parts, fmt.Sprintf("%d", filter.RatingMin))
	if filter.LibraryFavorite {
		parts = append(parts, "1")
	} else {
		parts = append(parts, "0")
	}
	parts = append(parts, fmt.Sprintf("%d", filter.LibraryRatingMin))
	if filter.HasTextPredicates() {
		parts = append([]string{TextFilterVersion, strings.Join(filter.TextTerms, "\x1f")}, parts...)
	}
	if filter.HasAnalysisTagPredicates() {
		parts = append([]string{AnalysisTagFilterVersion, strings.Join(filter.AnalysisTagNodeIDs, "\x1f"), strings.Join(filter.AnalysisTagBranchNodeIDs, "\x1f")}, parts...)
	}
	return parts
}

// CanonicalFilterJSON makes the normalized scalar portable for future strict
// cross-runtime vectors. Legacy cursor digests deliberately continue to use
// DigestParts.
func CanonicalFilterJSON(filter Filter) ([]byte, error) {
	normalized, err := NormalizeFilter(filter)
	if err != nil {
		return nil, err
	}
	version := FilterVersion
	if normalized.HasTextPredicates() {
		version = TextFilterVersion
	}
	if normalized.HasAnalysisTagPredicates() {
		version = AnalysisTagFilterVersion
	}
	return json.Marshal(filterWire{Version: version, Filter: normalized})
}
func FilterDigest(filter Filter) (string, error) {
	canonical, err := CanonicalFilterJSON(filter)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}

type filterWire struct {
	Version string `json:"version"`
	Filter
}
