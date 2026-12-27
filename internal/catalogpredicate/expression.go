package catalogpredicate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Expression is the current bounded OR-of-AND predicate contract. It admits
// only scalar lanes that are safe to combine across clauses.
type Expression struct {
	Version int            `json:"version"`
	Root    ExpressionRoot `json:"root"`
}
type ExpressionRoot struct {
	AnyOf []ExpressionClause `json:"any_of"`
}
type ExpressionClause struct {
	FilenameTerms []string   `json:"filename_terms,omitempty"`
	CaptureAfter  *time.Time `json:"capture_after,omitempty"`
	CaptureBefore *time.Time `json:"capture_before,omitempty"`
	TagIDs        []string   `json:"tag_ids,omitempty"`
	TagBranchIDs  []string   `json:"tag_branch_ids,omitempty"`
}

const (
	ExpressionVersion      = 1
	maxExpressionClauses   = 4
	minExpressionClauses   = 2
	maxExpressionLeaves    = 32
	maxExpressionJSONBytes = 4096
)

const MaxExpressionJSONBytes = maxExpressionJSONBytes

var ErrInvalidExpression = errors.New("catalog expression is invalid")

// ExpressionFeatureMask intentionally has the same category bit values as
// FeatureMask for shared lanes, while keeping the expression API precise.
type ExpressionFeatureMask = FeatureMask

const (
	ExpressionHasFilename      = HasFilename
	ExpressionHasCaptureBounds = HasCaptureBounds
	ExpressionHasTags          = HasTags
)

func (expression Expression) FeatureMask() FeatureMask {
	var mask FeatureMask
	for _, clause := range expression.Root.AnyOf {
		if len(clause.FilenameTerms) > 0 {
			mask |= HasFilename
		}
		if clause.CaptureAfter != nil || clause.CaptureBefore != nil {
			mask |= HasCaptureBounds
		}
		if len(clause.TagIDs) != 0 || len(clause.TagBranchIDs) != 0 {
			mask |= HasTags
		}
	}
	return mask
}
func ExpressionFeatures(expression Expression) FeatureMask { return expression.FeatureMask() }

func NormalizeExpression(expression Expression) (Expression, error) {
	if expression.Version != ExpressionVersion {
		return Expression{}, invalidExpression("version")
	}
	if len(expression.Root.AnyOf) < minExpressionClauses || len(expression.Root.AnyOf) > maxExpressionClauses {
		return Expression{}, invalidExpression("clause count")
	}
	clauses := make([]canonicalClause, 0, len(expression.Root.AnyOf))
	for _, input := range expression.Root.AnyOf {
		normalized, _, err := normalizeExpressionClause(input)
		if err != nil {
			return Expression{}, err
		}
		if expressionClauseLeaves(normalized) == 0 {
			return Expression{}, invalidExpression("empty clause")
		}
		canonical, err := marshalExpressionClause(normalized)
		if err != nil {
			return Expression{}, err
		}
		clauses = append(clauses, canonicalClause{clause: normalized, canonical: canonical})
	}
	sort.Slice(clauses, func(left, right int) bool {
		return bytes.Compare(clauses[left].canonical, clauses[right].canonical) < 0
	})
	unique := clauses[:0]
	for _, candidate := range clauses {
		if len(unique) > 0 && bytes.Equal(unique[len(unique)-1].canonical, candidate.canonical) {
			continue
		}
		unique = append(unique, candidate)
	}
	if len(unique) < minExpressionClauses {
		return Expression{}, invalidExpression("duplicate clauses")
	}
	totalLeaves := 0
	resultClauses := make([]ExpressionClause, len(unique))
	for index, candidate := range unique {
		totalLeaves += expressionClauseLeaves(candidate.clause)
		resultClauses[index] = candidate.clause
	}
	if totalLeaves > maxExpressionLeaves {
		return Expression{}, invalidExpression("predicate leaf cap")
	}
	result := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: resultClauses}}
	if _, err := marshalExpression(result); err != nil {
		return Expression{}, err
	}
	return result, nil
}

type canonicalClause struct {
	clause    ExpressionClause
	canonical []byte
}

func normalizeExpressionClause(input ExpressionClause) (ExpressionClause, Filter, error) {
	if len(input.FilenameTerms) > MaxTerms {
		return ExpressionClause{}, Filter{}, invalidExpression("filename term cap")
	}
	filter, err := NormalizeFilter(Filter{FilenameTerms: input.FilenameTerms, CaptureAfter: input.CaptureAfter, CaptureBefore: input.CaptureBefore, ExactTagNodeIDs: input.TagIDs, TagBranchNodeIDs: input.TagBranchIDs})
	if err != nil {
		return ExpressionClause{}, Filter{}, fmt.Errorf("%w: clause: %v", ErrInvalidExpression, err)
	}
	return ExpressionClause{FilenameTerms: append([]string(nil), filter.FilenameTerms...), CaptureAfter: cloneTime(filter.CaptureAfter), CaptureBefore: cloneTime(filter.CaptureBefore), TagIDs: append([]string(nil), filter.ExactTagNodeIDs...), TagBranchIDs: append([]string(nil), filter.TagBranchNodeIDs...)}, filter, nil
}
func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
}
func expressionClauseLeaves(clause ExpressionClause) int {
	count := len(clause.FilenameTerms) + len(clause.TagIDs) + len(clause.TagBranchIDs)
	if clause.CaptureAfter != nil {
		count++
	}
	if clause.CaptureBefore != nil {
		count++
	}
	return count
}
func ExpressionClauseLeafCount(clause ExpressionClause) int { return expressionClauseLeaves(clause) }
func invalidExpression(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidExpression, reason)
}

func LowerExpressionClause(clause ExpressionClause) (Filter, error) {
	_, filter, err := normalizeExpressionClause(clause)
	return filter, err
}
func LowerExpression(expression Expression) ([]Filter, error) {
	normalized, err := NormalizeExpression(expression)
	if err != nil {
		return nil, err
	}
	filters := make([]Filter, len(normalized.Root.AnyOf))
	for index, clause := range normalized.Root.AnyOf {
		filters[index], err = LowerExpressionClause(clause)
		if err != nil {
			return nil, err
		}
	}
	return filters, nil
}
func CanonicalExpressionJSON(expression Expression) ([]byte, error) {
	normalized, err := NormalizeExpression(expression)
	if err != nil {
		return nil, err
	}
	return marshalExpression(normalized)
}
func EncodeExpression(expression Expression) (string, error) {
	canonical, err := CanonicalExpressionJSON(expression)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(canonical), nil
}
func ExpressionDigest(expression Expression) (string, error) {
	canonical, err := CanonicalExpressionJSON(expression)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}
func (expression Expression) Digest() string {
	digest, err := ExpressionDigest(expression)
	if err != nil {
		return ""
	}
	return digest
}
func (expression Expression) CanonicalJSON() ([]byte, error) {
	return CanonicalExpressionJSON(expression)
}
func (expression Expression) CanonicalBase64() (string, error) { return EncodeExpression(expression) }

func DecodeExpression(encoded string) (Expression, error) {
	if encoded == "" || len(encoded) > maximumExpressionEncodedBytes() {
		return Expression{}, invalidExpression("base64 size")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 || len(decoded) > maxExpressionJSONBytes || base64.RawURLEncoding.EncodeToString(decoded) != encoded {
		return Expression{}, invalidExpression("base64 encoding")
	}
	expression, err := decodeExpressionJSON(decoded)
	if err != nil {
		return Expression{}, err
	}
	return NormalizeExpression(expression)
}
func maximumExpressionEncodedBytes() int { return ((maxExpressionJSONBytes + 2) / 3) * 4 }

type expressionWire struct {
	Version int                `json:"version"`
	Root    expressionRootWire `json:"root"`
}
type expressionRootWire struct {
	AnyOf []expressionClauseWire `json:"any_of"`
}
type expressionClauseWire struct {
	FilenameTerms []string   `json:"filename_terms,omitempty"`
	CaptureAfter  *time.Time `json:"capture_after,omitempty"`
	CaptureBefore *time.Time `json:"capture_before,omitempty"`
	TagIDs        []string   `json:"tag_ids,omitempty"`
	TagBranchIDs  []string   `json:"tag_branch_ids,omitempty"`
}

func marshalExpression(expression Expression) ([]byte, error) {
	wire := expressionWire{Version: expression.Version, Root: expressionRootWire{AnyOf: make([]expressionClauseWire, len(expression.Root.AnyOf))}}
	for index, clause := range expression.Root.AnyOf {
		wire.Root.AnyOf[index] = expressionClauseWire(clause)
	}
	encoded, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("%w: encode JSON: %v", ErrInvalidExpression, err)
	}
	if len(encoded) > maxExpressionJSONBytes {
		return nil, invalidExpression("JSON size")
	}
	return encoded, nil
}
func marshalExpressionClause(clause ExpressionClause) ([]byte, error) {
	encoded, err := json.Marshal(expressionClauseWire(clause))
	if err != nil {
		return nil, fmt.Errorf("%w: encode clause: %v", ErrInvalidExpression, err)
	}
	return encoded, nil
}

func decodeExpressionJSON(raw []byte) (Expression, error) {
	if len(raw) == 0 || len(raw) > maxExpressionJSONBytes || !utf8.Valid(raw) {
		return Expression{}, invalidExpression("JSON size")
	}
	document, err := decodeObject(raw, map[string]struct{}{"version": {}, "root": {}})
	if err != nil {
		return Expression{}, err
	}
	version, err := decodeInt(document["version"])
	if err != nil {
		return Expression{}, invalidExpression("version")
	}
	rootObject, err := decodeObject(document["root"], map[string]struct{}{"any_of": {}})
	if err != nil {
		return Expression{}, invalidExpression("root")
	}
	clausesRaw, err := decodeArray(rootObject["any_of"])
	if err != nil {
		return Expression{}, invalidExpression("clauses")
	}
	clauses := make([]ExpressionClause, len(clausesRaw))
	for index, clauseRaw := range clausesRaw {
		clause, clauseErr := decodeExpressionClause(clauseRaw)
		if clauseErr != nil {
			return Expression{}, fmt.Errorf("%w: clause %d: %v", ErrInvalidExpression, index, clauseErr)
		}
		clauses[index] = clause
	}
	return Expression{Version: version, Root: ExpressionRoot{AnyOf: clauses}}, nil
}
func decodeExpressionClause(raw []byte) (ExpressionClause, error) {
	object, err := decodeObject(raw, map[string]struct{}{"filename_terms": {}, "capture_after": {}, "capture_before": {}, "tag_ids": {}, "tag_branch_ids": {}})
	if err != nil {
		return ExpressionClause{}, err
	}
	var clause ExpressionClause
	if value, present := object["filename_terms"]; present {
		clause.FilenameTerms, err = decodeStrings(value)
		if err != nil {
			return ExpressionClause{}, fmt.Errorf("filename terms: %v", err)
		}
	}
	if value, present := object["capture_after"]; present {
		clause.CaptureAfter, err = decodeTime(value)
		if err != nil {
			return ExpressionClause{}, fmt.Errorf("capture after: %v", err)
		}
	}
	if value, present := object["capture_before"]; present {
		clause.CaptureBefore, err = decodeTime(value)
		if err != nil {
			return ExpressionClause{}, fmt.Errorf("capture before: %v", err)
		}
	}
	if value, present := object["tag_ids"]; present {
		clause.TagIDs, err = decodeStrings(value)
		if err != nil {
			return ExpressionClause{}, fmt.Errorf("tag IDs: %v", err)
		}
	}
	if value, present := object["tag_branch_ids"]; present {
		clause.TagBranchIDs, err = decodeStrings(value)
		if err != nil {
			return ExpressionClause{}, fmt.Errorf("tag branch IDs: %v", err)
		}
	}
	return clause, nil
}
func decodeObject(raw []byte, allowed map[string]struct{}) (map[string]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, invalidExpression("JSON null")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, invalidExpression("JSON object")
	}
	delimiter, ok := token.(json.Delim)
	if !ok || delimiter != '{' {
		return nil, invalidExpression("JSON object")
	}
	values := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, keyErr := decoder.Token()
		if keyErr != nil {
			return nil, invalidExpression("JSON object")
		}
		key, keyOK := keyToken.(string)
		if !keyOK {
			return nil, invalidExpression("JSON object key")
		}
		if _, permitted := allowed[key]; !permitted {
			return nil, invalidExpression("unknown JSON field")
		}
		if _, duplicate := values[key]; duplicate {
			return nil, invalidExpression("duplicate JSON field")
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil {
			return nil, invalidExpression("JSON value")
		}
		if isJSONNull(value) {
			return nil, invalidExpression("JSON null")
		}
		values[key] = append(json.RawMessage(nil), value...)
	}
	closing, closeErr := decoder.Token()
	if closeErr != nil {
		return nil, invalidExpression("JSON object")
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return nil, invalidExpression("JSON object")
	}
	if _, trailingErr := decoder.Token(); !errors.Is(trailingErr, io.EOF) {
		return nil, invalidExpression("trailing JSON")
	}
	return values, nil
}
func decodeArray(raw []byte) ([]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, invalidExpression("JSON null")
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, invalidExpression("JSON array")
	}
	for _, value := range values {
		if isJSONNull(value) {
			return nil, invalidExpression("JSON null")
		}
	}
	return values, nil
}
func decodeStrings(raw []byte) ([]string, error) {
	values, err := decodeArray(raw)
	if err != nil {
		return nil, err
	}
	result := make([]string, len(values))
	for index, value := range values {
		if err := validateJSONStringSurrogates(value); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(value, &result[index]); err != nil {
			return nil, invalidExpression("string array")
		}
		result[index] = norm.NFC.String(result[index])
	}
	return result, nil
}
func decodeTime(raw []byte) (*time.Time, error) {
	if isJSONNull(raw) {
		return nil, invalidExpression("JSON null")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value == "" || !isUTCInstant(value) {
		return nil, invalidExpression("date")
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, invalidExpression("date")
	}
	parsed = parsed.UTC()
	return &parsed, nil
}
func isUTCInstant(value string) bool {
	if len(value) < len("2006-01-02T15:04:05Z") || len(value) > len("2006-01-02T15:04:05.123456789Z") || value[len(value)-1] != 'Z' {
		return false
	}
	for _, index := range []int{4, 7} {
		if value[index] != '-' {
			return false
		}
	}
	if value[10] != 'T' || value[13] != ':' || value[16] != ':' {
		return false
	}
	fractionStart := 19
	if len(value) == 20 {
		return asciiInstantDigits(value, 0, 19)
	}
	if value[fractionStart] != '.' || len(value)-fractionStart-2 < 1 || len(value)-fractionStart-2 > 9 {
		return false
	}
	return asciiInstantDigits(value, 0, fractionStart) && asciiInstantDigits(value, fractionStart+1, len(value)-1)
}
func asciiInstantDigits(value string, start, end int) bool {
	for index := start; index < end; index++ {
		switch index {
		case 4, 7, 10, 13, 16:
			continue
		}
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}
func validateJSONStringSurrogates(raw []byte) error {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return invalidExpression("string array")
	}
	for index := 1; index < len(raw)-1; index++ {
		if raw[index] != '\\' {
			continue
		}
		if index+1 >= len(raw)-1 {
			return invalidExpression("string array")
		}
		if raw[index+1] != 'u' {
			index++
			continue
		}
		if index+5 >= len(raw) {
			return invalidExpression("string array")
		}
		unit, ok := utf16Escape(raw[index+2 : index+6])
		if !ok {
			return invalidExpression("string array")
		}
		if unit >= 0xD800 && unit <= 0xDBFF {
			if index+11 >= len(raw) || raw[index+6] != '\\' || raw[index+7] != 'u' {
				return invalidExpression("string array")
			}
			low, lowOK := utf16Escape(raw[index+8 : index+12])
			if !lowOK || low < 0xDC00 || low > 0xDFFF {
				return invalidExpression("string array")
			}
			index += 11
			continue
		}
		if unit >= 0xDC00 && unit <= 0xDFFF {
			return invalidExpression("string array")
		}
		index += 5
	}
	return nil
}
func utf16Escape(raw []byte) (rune, bool) {
	if len(raw) != 4 {
		return 0, false
	}
	var value rune
	for _, digit := range raw {
		value <<= 4
		switch {
		case digit >= '0' && digit <= '9':
			value += rune(digit - '0')
		case digit >= 'a' && digit <= 'f':
			value += rune(digit-'a') + 10
		case digit >= 'A' && digit <= 'F':
			value += rune(digit-'A') + 10
		default:
			return 0, false
		}
	}
	return value, true
}
func decodeInt(raw []byte) (int, error) {
	if isJSONNull(raw) {
		return 0, invalidExpression("JSON null")
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, invalidExpression("integer")
	}
	return value, nil
}
func isJSONNull(raw []byte) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }
