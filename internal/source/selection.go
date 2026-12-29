package source

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	maximumSelectionPathBytes = 4096
	maximumSelectionRules     = 128
	maximumSelectionPattern   = 1024
	maximumSelectionName      = 200
)

// SelectionAction is the decision an ordered selection rule or policy default
// makes for one root-relative path.
type SelectionAction string

const (
	SelectionInclude SelectionAction = "include"
	SelectionExclude SelectionAction = "exclude"
)

// SelectionCaseMode pins matching semantics independently of the underlying
// DAV server or local filesystem.
type SelectionCaseMode string

const (
	SelectionCaseSensitive SelectionCaseMode = "sensitive"
	SelectionCaseFolded    SelectionCaseMode = "folded"
)

// SelectionMatcher identifies the bounded matching language accepted by a
// selection rule.
type SelectionMatcher string

const (
	SelectionMatchExact  SelectionMatcher = "exact"
	SelectionMatchPrefix SelectionMatcher = "prefix"
	SelectionMatchGlob   SelectionMatcher = "glob"
	SelectionMatchRegex  SelectionMatcher = "regex"
)

// SelectionRule is one ordered source-selection decision. CompileSelection
// canonicalizes Action, Matcher, and Pattern before the rule can be evaluated
// or persisted as a semantic digest.
type SelectionRule struct {
	Action  SelectionAction  `json:"action"`
	Matcher SelectionMatcher `json:"matcher"`
	Pattern string           `json:"pattern"`
}

// SelectionDefinition is an immutable policy input. Name is for display only:
// it is intentionally excluded from the semantic digest, as are future UI IDs.
type SelectionDefinition struct {
	Name          string            `json:"name"`
	DefaultAction SelectionAction   `json:"default_action"`
	CaseMode      SelectionCaseMode `json:"case_mode"`
	Rules         []SelectionRule   `json:"rules"`
}

// SelectionWinningRule explains the final matching rule without exposing an
// evaluator's internal compiled regular expression.
type SelectionWinningRule struct {
	Ordinal int              `json:"ordinal"`
	Action  SelectionAction  `json:"action"`
	Matcher SelectionMatcher `json:"matcher"`
	Pattern string           `json:"pattern"`
}

// SelectionDecision is one deterministic evaluation result. WinningRule is
// nil when the policy default decided the path.
type SelectionDecision struct {
	Path        string                `json:"path"`
	Action      SelectionAction       `json:"action"`
	Included    bool                  `json:"included"`
	WinningRule *SelectionWinningRule `json:"winning_rule,omitempty"`
}

type canonicalSelectionDefinition struct {
	CaseMode      SelectionCaseMode              `json:"case_mode"`
	DefaultAction SelectionAction                `json:"default_action"`
	Rules         []canonicalSelectionDigestRule `json:"rules"`
}

type canonicalSelectionDigestRule struct {
	Ordinal int              `json:"ordinal"`
	Action  SelectionAction  `json:"action"`
	Matcher SelectionMatcher `json:"matcher"`
	Pattern string           `json:"pattern"`
}

type compiledSelectionRule struct {
	SelectionWinningRule
	regex *regexp.Regexp
}

// CompiledSelection is immutable and safe for concurrent use. Its fields are
// deliberately private so compiled regular expressions cannot escape through
// JSON or be mutated by callers.
type CompiledSelection struct {
	definition SelectionDefinition
	digest     string
	canonical  []byte
	rules      []compiledSelectionRule
}

// NormalizeSelectionPath checks a root-relative path and drops the slash at its
// end. Names stay as they are, because "/ Photos" and "/Photos " are distinct
// folders and no input decoration.
func NormalizeSelectionPath(value string) (string, error) {
	if !utf8.ValidString(value) || len(value) > maximumSelectionPathBytes || !strings.HasPrefix(value, "/") ||
		strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: selection path must be root-relative valid UTF-8 of at most %d bytes", ErrInvalidInput, maximumSelectionPathBytes)
	}
	if value == "/" {
		return value, nil
	}
	value = strings.TrimSuffix(value, "/")
	for _, segment := range strings.Split(value[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: selection path contains an invalid segment", ErrInvalidInput)
		}
	}
	return value, nil
}

// RootRelativeSelectionPath gives the place of a file below the chosen folder.
// The folder itself becomes "/". It never accepts lexical prefix matches such as
// /Photos-old under /Photos.
func RootRelativeSelectionPath(root, absolute string) (string, error) {
	for _, value := range []string{root, absolute} {
		if canonical, err := nextcloud.NormalizeDAVPath(value); err != nil || canonical != value {
			return "", fmt.Errorf("%w: source path is not a canonical DAV path", ErrInvalidInput)
		}
	}
	if root == "/" {
		return absolute, nil
	}
	if absolute == root {
		return "/", nil
	}
	relative := strings.TrimPrefix(absolute, root)
	if relative == absolute || relative[0] != '/' {
		return "", fmt.Errorf("%w: source path is outside its configured root", ErrInvalidInput)
	}
	return relative, nil
}

// CompileSelection validates and canonicalizes a source-selection definition.
// The digest is a lowercase SHA-256 of one compact, semantics-only JSON
// document whose field order is stable for storage and migration comparisons.
func CompileSelection(definition SelectionDefinition) (*CompiledSelection, error) {
	if !utf8.ValidString(definition.Name) || len(definition.Name) > maximumSelectionName {
		return nil, fmt.Errorf("%w: selection name must contain at most %d valid UTF-8 bytes", ErrInvalidInput, maximumSelectionName)
	}
	if len(definition.Rules) > maximumSelectionRules {
		return nil, fmt.Errorf("%w: selection definition exceeds %d rules", ErrInvalidInput, maximumSelectionRules)
	}
	defaultAction, err := normalizeSelectionAction(definition.DefaultAction)
	if err != nil {
		return nil, err
	}
	caseMode, err := normalizeSelectionCaseMode(definition.CaseMode)
	if err != nil {
		return nil, err
	}
	canonicalRules := make([]SelectionRule, 0, len(definition.Rules))
	compiledRules := make([]compiledSelectionRule, 0, len(definition.Rules))
	digestRules := make([]canonicalSelectionDigestRule, 0, len(definition.Rules))
	for ordinal, input := range definition.Rules {
		rule, compiled, err := compileSelectionRule(input, ordinal, caseMode)
		if err != nil {
			return nil, err
		}
		canonicalRules = append(canonicalRules, rule)
		compiledRules = append(compiledRules, compiled)
		digestRules = append(digestRules, canonicalSelectionDigestRule{
			Ordinal: ordinal, Action: rule.Action, Matcher: rule.Matcher, Pattern: rule.Pattern,
		})
	}
	semantic := canonicalSelectionDefinition{
		CaseMode: caseMode, DefaultAction: defaultAction, Rules: digestRules,
	}
	canonical, err := json.Marshal(semantic)
	if err != nil {
		return nil, fmt.Errorf("encode canonical source selection: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return &CompiledSelection{
		definition: SelectionDefinition{
			Name: definition.Name, DefaultAction: defaultAction, CaseMode: caseMode, Rules: canonicalRules,
		},
		digest: hex.EncodeToString(digest[:]), canonical: canonical, rules: compiledRules,
	}, nil
}

// Digest returns the lowercase SHA-256 digest for the selection semantics.
func (selection *CompiledSelection) Digest() string {
	if selection == nil {
		return ""
	}
	return selection.digest
}

// CanonicalJSON returns a copy of the exact compact document used for Digest.
// It contains no display name, rule IDs, or compiled implementation details.
func (selection *CompiledSelection) CanonicalJSON() []byte {
	if selection == nil {
		return nil
	}
	return append([]byte(nil), selection.canonical...)
}

// Definition returns a defensive copy of the canonical source-selection input.
func (selection *CompiledSelection) Definition() SelectionDefinition {
	if selection == nil {
		return SelectionDefinition{}
	}
	definition := selection.definition
	definition.Rules = append([]SelectionRule(nil), definition.Rules...)
	return definition
}

// Decide applies the default and every matching rule in order. The last match
// wins; candidate paths are canonicalized before matching and malformed paths
// are rejected rather than interpreted heuristically.
func (selection *CompiledSelection) Decide(candidate string) (SelectionDecision, error) {
	if selection == nil {
		return SelectionDecision{}, fmt.Errorf("%w: selection evaluator is nil", ErrInvalidInput)
	}
	canonical, err := NormalizeSelectionPath(candidate)
	if err != nil {
		return SelectionDecision{}, err
	}
	comparison := selection.comparable(canonical)
	decision := SelectionDecision{
		Path: canonical, Action: selection.definition.DefaultAction,
		Included: selection.definition.DefaultAction == SelectionInclude,
	}
	for _, rule := range selection.rules {
		if !rule.matches(comparison) {
			continue
		}
		decision.Action = rule.Action
		decision.Included = rule.Action == SelectionInclude
		winning := rule.SelectionWinningRule
		decision.WinningRule = &winning
	}
	return decision, nil
}

// comparable makes a rule apply to a name however its accents are written.
func (selection *CompiledSelection) comparable(path string) string {
	path = norm.NFC.String(path)
	if selection.definition.CaseMode == SelectionCaseFolded {
		path = FoldSelection(path)
	}
	return path
}

// leavesOut is true for a folder in which nothing can be chosen, whatever its name is.
func (selection *CompiledSelection) leavesOut(folder string) bool {
	folder = selection.comparable(folder)
	out := selection.definition.DefaultAction == SelectionExclude
	for _, rule := range selection.rules {
		whole := rule.Matcher == SelectionMatchPrefix && rule.matches(folder)
		switch {
		case rule.Action == SelectionExclude:
			out = out || whole
		case whole, rule.Matcher != SelectionMatchPrefix, strings.HasPrefix(rule.Pattern, strings.TrimSuffix(folder, "/")+"/"):
			out = false
		}
	}
	return out
}

func (rule compiledSelectionRule) matches(path string) bool {
	switch rule.Matcher {
	case SelectionMatchExact:
		return path == rule.Pattern
	case SelectionMatchPrefix:
		return rule.Pattern == "/" || path == rule.Pattern || strings.HasPrefix(path, rule.Pattern+"/")
	case SelectionMatchGlob, SelectionMatchRegex:
		match := rule.regex.FindStringIndex(path)
		return match != nil && match[0] == 0 && match[1] == len(path)
	default:
		return false
	}
}

func compileSelectionRule(input SelectionRule, ordinal int, caseMode SelectionCaseMode) (
	SelectionRule, compiledSelectionRule, error,
) {
	action, err := normalizeSelectionAction(input.Action)
	if err != nil {
		return SelectionRule{}, compiledSelectionRule{}, err
	}
	matcher, err := normalizeSelectionMatcher(input.Matcher)
	if err != nil {
		return SelectionRule{}, compiledSelectionRule{}, err
	}
	if !utf8.ValidString(input.Pattern) || input.Pattern == "" || len(input.Pattern) > maximumSelectionPattern {
		return SelectionRule{}, compiledSelectionRule{}, fmt.Errorf("%w: selection rule pattern must contain 1 to %d valid UTF-8 bytes", ErrInvalidInput, maximumSelectionPattern)
	}
	pattern := input.Pattern
	switch matcher {
	case SelectionMatchExact, SelectionMatchPrefix:
		pattern, err = NormalizeSelectionPath(norm.NFC.String(pattern))
	case SelectionMatchGlob:
		pattern, err = normalizeSelectionGlob(pattern)
	case SelectionMatchRegex:
		// Regex is not a path grammar: preserve its RE2 operators. Full-path
		// behavior is enforced at match time. It can name a control character with
		// a backslash, so one that is in it has got there by mistake.
		if containsSelectionControl(pattern) {
			err = fmt.Errorf("%w: selection regex contains a control character", ErrInvalidInput)
		}
	}
	if err != nil {
		return SelectionRule{}, compiledSelectionRule{}, err
	}
	if caseMode == SelectionCaseFolded {
		folded := FoldSelection(pattern)
		if matcher == SelectionMatchRegex && folded != pattern {
			// Folding raw regex text could rewrite an RE2 operator (for example,
			// \\P), so only a fold-stable expression is safe to compile.
			return SelectionRule{}, compiledSelectionRule{}, fmt.Errorf("%w: case-folded regex patterns must be stable under Unicode case folding", ErrInvalidInput)
		}
		pattern = folded
	}
	if len(pattern) > maximumSelectionPattern {
		return SelectionRule{}, compiledSelectionRule{}, fmt.Errorf("%w: canonical selection rule pattern exceeds %d bytes", ErrInvalidInput, maximumSelectionPattern)
	}
	rule := SelectionRule{Action: action, Matcher: matcher, Pattern: pattern}
	compiled := compiledSelectionRule{SelectionWinningRule: SelectionWinningRule{
		Ordinal: ordinal, Action: action, Matcher: matcher, Pattern: pattern,
	}}
	switch matcher {
	case SelectionMatchGlob:
		compiled.regex, err = compileSelectionGlob(pattern)
	case SelectionMatchRegex:
		if compiled.regex, err = regexp.Compile("(?s)" + pattern); err == nil { // a name can contain a line break
			compiled.regex.Longest() // or "tif|tiff" would never reach the end of ".tiff"
		}
	}
	if err != nil {
		return SelectionRule{}, compiledSelectionRule{}, fmt.Errorf("%w: selection %s pattern is invalid: %v", ErrInvalidInput, matcher, err)
	}
	return rule, compiled, nil
}

func normalizeSelectionAction(value SelectionAction) (SelectionAction, error) {
	value = SelectionAction(strings.ToLower(strings.TrimSpace(string(value))))
	if value != SelectionInclude && value != SelectionExclude {
		return "", fmt.Errorf("%w: selection action must be include or exclude", ErrInvalidInput)
	}
	return value, nil
}

func normalizeSelectionCaseMode(value SelectionCaseMode) (SelectionCaseMode, error) {
	value = SelectionCaseMode(strings.ToLower(strings.TrimSpace(string(value))))
	if value != SelectionCaseSensitive && value != SelectionCaseFolded {
		return "", fmt.Errorf("%w: selection case mode must be sensitive or folded", ErrInvalidInput)
	}
	return value, nil
}

func normalizeSelectionMatcher(value SelectionMatcher) (SelectionMatcher, error) {
	value = SelectionMatcher(strings.ToLower(strings.TrimSpace(string(value))))
	switch value {
	case SelectionMatchExact, SelectionMatchPrefix, SelectionMatchGlob, SelectionMatchRegex:
		return value, nil
	default:
		return "", fmt.Errorf("%w: selection matcher is invalid", ErrInvalidInput)
	}
}

func normalizeSelectionGlob(value string) (string, error) {
	if !utf8.ValidString(value) || value == "" || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") {
		return "", fmt.Errorf("%w: glob pattern must be valid UTF-8 and root-relative", ErrInvalidInput)
	}
	if strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: glob pattern contains a forbidden character", ErrInvalidInput)
	}
	if value != "/" {
		value = strings.TrimSuffix(value, "/")
	}
	if value == "/" {
		return "/", nil
	}
	segments := strings.Split(strings.TrimPrefix(value, "/"), "/")
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsRune(segment, 0) {
			return "", fmt.Errorf("%w: glob pattern contains an invalid segment", ErrInvalidInput)
		}
		if strings.Contains(segment, "**") && segment != "**" {
			return "", fmt.Errorf("%w: ** must occupy one complete glob path component", ErrInvalidInput)
		}
		segments[index] = norm.NFC.String(segment)
	}
	canonical := "/" + strings.Join(segments, "/")
	if len(canonical) > maximumSelectionPattern {
		return "", fmt.Errorf("%w: canonical glob pattern exceeds %d bytes", ErrInvalidInput, maximumSelectionPattern)
	}
	return canonical, nil
}

func compileSelectionGlob(pattern string) (*regexp.Regexp, error) {
	if pattern == "/" {
		return regexp.Compile(`^/$`)
	}
	segments := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	var expression strings.Builder
	expression.WriteByte('^')
	for _, segment := range segments {
		if segment == "**" {
			expression.WriteString(`(?:/(?s:.*))?`)
			continue
		}
		expression.WriteByte('/')
		for _, character := range segment {
			switch character {
			case '*':
				expression.WriteString(`[^/]*`)
			case '?':
				expression.WriteString(`[^/]`)
			default:
				expression.WriteString(regexp.QuoteMeta(string(character)))
			}
		}
	}
	expression.WriteByte('$')
	return regexp.Compile(expression.String())
}

func containsSelectionControl(value string) bool {
	for _, character := range value {
		if unicode.IsControl(character) {
			return true
		}
	}
	return false
}

// FoldSelection makes one text of all that differ only in capital and small letters.
func FoldSelection(value string) string {
	// Do not share a Caser/Transformer between callers. Each evaluation gets an
	// independent locale-free Unicode default-fold transformer.
	return cases.Fold().String(value)
}
