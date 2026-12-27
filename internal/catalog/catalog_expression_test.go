package catalog

import (
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

const (
	expressionTagA = "00000000-0000-4000-8000-000000000101"
	expressionTagB = "00000000-0000-4000-8000-000000000102"
	expressionTagC = "00000000-0000-4000-8000-000000000103"
	expressionTagD = "00000000-0000-4000-8000-000000000104"
)

func TestNormalizeCatalogExpressionCanonicalizesClausesAndLowersV6Leaves(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 23, 12, 0, 0, 123456000, time.FixedZone("CEST", 2*60*60))
	before := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	input := CatalogExpression{
		Version: CatalogExpressionVersion,
		Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
			{
				FilenameTerms: []string{"lake", "cafe\u0301"},
				CaptureAfter:  &after,
				TagIDs:        []string{strings.ToUpper(expressionTagB), expressionTagA, expressionTagA},
				TagBranchIDs:  []string{expressionTagB, expressionTagC, expressionTagC},
			},
			{
				FilenameTerms: []string{"family photos"},
				CaptureBefore: &before,
			},
		}},
	}
	normalized, err := NormalizeCatalogExpression(input)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Version != CatalogExpressionVersion || len(normalized.Root.AnyOf) != 2 {
		t.Fatalf("normalized expression = %+v", normalized)
	}
	first, second := normalized.Root.AnyOf[0], normalized.Root.AnyOf[1]
	if first.FilenameTerms[0] != "lake" || first.FilenameTerms[1] != "café" {
		// Clause order is canonical JSON order, not caller order. Find the
		// tag-bearing clause before checking its v6 normalization.
		first, second = second, first
	}
	if got, want := strings.Join(first.FilenameTerms, ","), "lake,café"; got != want {
		t.Fatalf("filename terms = %q, want %q", got, want)
	}
	if first.CaptureAfter == nil || first.CaptureAfter.Format(time.RFC3339Nano) != "2026-08-23T10:00:00.123456Z" {
		t.Fatalf("capture after = %v", first.CaptureAfter)
	}
	if got, want := strings.Join(first.TagIDs, ","), expressionTagA+","+expressionTagB; got != want {
		t.Fatalf("exact tags = %q, want %q", got, want)
	}
	if got, want := strings.Join(first.TagBranchIDs, ","), expressionTagC; got != want {
		t.Fatalf("branch tags = %q, want %q", got, want)
	}
	if second.CaptureBefore == nil || !second.CaptureBefore.Equal(before) {
		t.Fatalf("capture before = %v", second.CaptureBefore)
	}

	idempotent, err := NormalizeCatalogExpression(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(normalized, idempotent) {
		t.Fatalf("normalization was not idempotent:\nfirst=%+v\nsecond=%+v", normalized, idempotent)
	}
	filters, err := catalogpredicate.LowerExpression(normalized)
	if err != nil || len(filters) != 2 {
		t.Fatalf("lowered filters = %+v, %v", filters, err)
	}
	for _, filter := range filters {
		if filter.AlbumID != "" || filter.Favorite || filter.LibraryFavorite || filter.RatingMin != 0 || filter.LibraryRatingMin != 0 {
			t.Fatalf("expression lowered unsafe v6 fields: %+v", filter)
		}
	}
	if normalized.FeatureMask()&HasTags == 0 {
		t.Fatalf("feature mask lacks tags: %b", normalized.FeatureMask())
	}
}

func TestCatalogExpressionSQLIsBoundedParameterizedAndKeepsORGrouped(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	expression, err := NormalizeCatalogExpression(CatalogExpression{
		Version: CatalogExpressionVersion,
		Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
			{FilenameTerms: []string{"family photos"}, CaptureAfter: &after, TagIDs: []string{expressionTagA}},
			{FilenameTerms: []string{"seaside"}, TagBranchIDs: []string{expressionTagB}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sql, arguments := catalogExpressionPredicateSQL(&expression, 24, "revision.source_filename", "capture_effective.captured_at", "asset.asset_id", "revision.revision_id", "asset.library_id")
	if len(arguments) != 5 || !strings.Contains(sql, "AND ((") || !strings.Contains(sql, "\n\t\tOR (") ||
		!strings.Contains(sql, "$24::text") || !strings.Contains(sql, "$28::uuid") {
		t.Fatalf("compiled expression sql=%s arguments=%#v", sql, arguments)
	}
	for _, forbidden := range []string{"family photos", "seaside", expressionTagA, expressionTagB} {
		if strings.Contains(sql, forbidden) {
			t.Fatalf("expression value escaped parameter binding: %q in %s", forbidden, sql)
		}
	}
	if !strings.Contains(sql, "expression_clause_tag_matches AS MATERIALIZED") ||
		!strings.Contains(sql, "expression_tag_match.revision_id = revision.revision_id") ||
		!strings.Contains(sql, "expression_tag_current_taxonomy") {
		t.Fatalf("expression tags lost current revision/library fencing: %s", sql)
	}
	for _, forbidden := range []string{"WITH RECURSIVE expression_branch_nodes", "taxonomy.library_id = asset.library_id", "taxonomy.library_id = candidate.library_id"} {
		if strings.Contains(sql, forbidden) {
			t.Fatalf("expression tag compiler retained correlated taxonomy work %q: %s", forbidden, sql)
		}
	}
}

func TestCatalogExpressionReorderedClausesHaveOneCanonicalEncodingAndDigest(t *testing.T) {
	t.Parallel()
	left := CatalogExpression{
		Version: CatalogExpressionVersion,
		Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
			{FilenameTerms: []string{"zebra"}},
			{FilenameTerms: []string{"alpha"}, TagIDs: []string{expressionTagA}},
		}},
	}
	right := left
	right.Root.AnyOf = []CatalogExpressionClause{left.Root.AnyOf[1], left.Root.AnyOf[0]}
	leftEncoded, err := catalogpredicate.EncodeExpression(left)
	if err != nil {
		t.Fatal(err)
	}
	rightEncoded, err := catalogpredicate.EncodeExpression(right)
	if err != nil {
		t.Fatal(err)
	}
	if leftEncoded != rightEncoded || left.Digest() == "" || left.Digest() != right.Digest() {
		t.Fatalf("reordered expressions differ: %q / %q, %q / %q", leftEncoded, rightEncoded, left.Digest(), right.Digest())
	}
	decoded, err := DecodeCatalogExpression(leftEncoded)
	if err != nil || decoded.Digest() != left.Digest() {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}
}

func TestNormalizeCatalogExpressionRejectsEmptyDuplicateAndOverCapShapes(t *testing.T) {
	t.Parallel()
	base := func(term string) CatalogExpressionClause {
		return CatalogExpressionClause{FilenameTerms: []string{term}}
	}
	for _, test := range []struct {
		name  string
		value CatalogExpression
	}{
		{"wrong version", CatalogExpression{Version: 2, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{base("one"), base("two")}}}},
		{"one clause", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{base("one")}}}},
		{"five clauses", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{base("one"), base("two"), base("three"), base("four"), base("five")}}}},
		{"empty clause", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{}, base("two")}}}},
		{"duplicate leaves one", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{base("one"), base("one")}}}},
		{"five terms", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"one", "two", "tre", "four", "five"}}, base("other")}}}},
		{"nine tags", CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{TagIDs: []string{expressionTagA, expressionTagB, expressionTagC, expressionTagD, expressionUUID(105), expressionUUID(106), expressionUUID(107), expressionUUID(108), expressionUUID(109)}}, base("other")}}}},
		{"more than 32 leaves", expressionWithManyLeaves()},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NormalizeCatalogExpression(test.value); err == nil {
				t.Fatalf("NormalizeCatalogExpression(%s) succeeded", test.name)
			}
		})
	}

	// Duplicates are removed before the total-leaf cap is evaluated, but at
	// least two unique OR branches must remain.
	withDuplicate := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{base("one"), base("one"), base("two")}}}
	normalized, err := NormalizeCatalogExpression(withDuplicate)
	if err != nil || len(normalized.Root.AnyOf) != 2 {
		t.Fatalf("duplicate reduction = %+v, %v", normalized, err)
	}
}

func expressionWithManyLeaves() CatalogExpression {
	clauses := make([]CatalogExpressionClause, 4)
	for index := range clauses {
		clauses[index] = CatalogExpressionClause{
			FilenameTerms: []string{"one", "two", "tre", "four"},
			TagIDs:        []string{expressionUUID(200 + index*2), expressionUUID(201 + index*2), expressionUUID(202 + index*2), expressionUUID(203 + index*2), expressionUUID(204 + index*2)},
		}
	}
	return CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: clauses}}
}

func expressionUUID(number int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", number)
}

func TestCatalogExpressionKeepsFilenameTermsLiteralWhenLowered(t *testing.T) {
	t.Parallel()
	clause := CatalogExpressionClause{FilenameTerms: []string{"100%_done", "family photos"}}
	filter, err := catalogpredicate.LowerExpressionClause(clause)
	if err != nil {
		t.Fatal(err)
	}
	patterns := catalogFilenameLikePatterns(filter)
	if patterns[0] != `%100\%\_done%` || patterns[1] != "%family photos%" {
		t.Fatalf("literal LIKE patterns = %#v", patterns)
	}
}

func TestCatalogExpressionStrictCanonicalBase64JSONBoundary(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"zebra"}},
		{FilenameTerms: []string{"alpha"}, CaptureAfter: expressionTimePointer(time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("east", 2*60*60)))},
	}}}
	encoded, err := catalogpredicate.EncodeExpression(expression)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeCatalogExpression(encoded)
	if err != nil || decoded.Digest() != expression.Digest() {
		t.Fatalf("canonical round trip = %+v, %v", decoded, err)
	}

	// Object member order and insignificant whitespace are accepted as input,
	// but they normalize to the one deterministic encoded form.
	reordered := ` { "root" : { "any_of" : [ { "capture_after" : "2026-01-02T01:04:05Z", "filename_terms" : ["alpha"] }, {"filename_terms":["zebra"]}]}, "version": 1 } `
	reorderedEncoded := base64.RawURLEncoding.EncodeToString([]byte(reordered))
	if got, err := DecodeCatalogExpression(reorderedEncoded); err != nil || got.Digest() != expression.Digest() {
		t.Fatalf("reordered JSON = %+v, %v", got, err)
	}

	invalidJSON := []string{
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"],"unknown":true},{"filename_terms":["two"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]},"extra":false}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]}} trailing`,
		`{"version":1,"root":null}`,
		`{"version":1,"root":{"any_of":[null,{"filename_terms":["two"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":null},{"filename_terms":["two"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]},"version":1}`,
		`{"version":2,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]},}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]},{"filename_terms":["two"]}]},"root":{"any_of":[]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"]}],"any_of":[{"filename_terms":["two"]},{"filename_terms":["three"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"],"filename_terms":["two"]},{"filename_terms":["three"]}]}}`,
	}
	for _, raw := range invalidJSON {
		value := base64.RawURLEncoding.EncodeToString([]byte(raw))
		if _, err := DecodeCatalogExpression(value); err == nil {
			t.Errorf("invalid JSON succeeded: %s", raw)
		}
	}
	for _, value := range []string{encoded + "=", encoded + "\n", "not base64!", "////", ""} {
		if _, err := DecodeCatalogExpression(value); err == nil {
			t.Errorf("invalid base64 succeeded: %q", value)
		}
	}
	if _, err := DecodeCatalogExpression(base64.RawURLEncoding.EncodeToString([]byte(`{"version":1,"root":{"any_of":[]}}`))); err == nil {
		t.Fatal("under-minimum clause JSON succeeded")
	}
}

func TestCatalogExpressionCanonicalJSONEscapesCrossLanguageSensitiveBytesAndRejectsFinalOversize(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"a<&"}}, {FilenameTerms: []string{"a>&"}},
	}}}
	canonical, err := catalogpredicate.CanonicalExpressionJSON(expression)
	if err != nil {
		t.Fatal(err)
	}
	for _, escaped := range []string{`\u003c`, `\u003e`, `\u0026`} {
		if !strings.Contains(string(canonical), escaped) {
			t.Fatalf("canonical JSON missing browser-compatible %s: %s", escaped, canonical)
		}
	}
	for _, separator := range []string{"\u2028", "\u2029"} {
		raw := `{"version":1,"root":{"any_of":[{"filename_terms":["one` + separator + `"]},{"filename_terms":["two"]}]}}`
		if _, err := DecodeCatalogExpression(base64.RawURLEncoding.EncodeToString([]byte(raw))); err == nil {
			t.Fatalf("control/whitespace separator %q unexpectedly reached a catalog term", separator)
		}
	}
	termsForSuffix := func(suffix string, width int) []string {
		return []string{
			strings.Repeat("<", width),
			strings.Repeat("<", width),
			strings.Repeat("<", width),
			strings.Repeat("<", width-1) + suffix,
		}
	}
	// The clauses must remain distinct after canonicalization. Four maximum
	// literal clauses are valid independently, but Go's HTML-safe JSON
	// escaping expands every '<' to six bytes and takes the final wire form
	// above the 4096-byte admission limit.
	oversized := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: termsForSuffix("a", 63)}, {FilenameTerms: termsForSuffix("b", 63)},
		{FilenameTerms: termsForSuffix("c", 63)}, {FilenameTerms: termsForSuffix("d", 63)},
	}}}
	if _, err := NormalizeCatalogExpression(oversized); !errors.Is(err, ErrInvalidCatalogExpression) || !strings.Contains(err.Error(), "JSON size") {
		t.Fatalf("final canonical JSON over 4096 bytes error = %v, want JSON size rejection", err)
	}
	justUnder := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: termsForSuffix("a", 35)}, {FilenameTerms: termsForSuffix("b", 35)},
		{FilenameTerms: termsForSuffix("c", 35)}, {FilenameTerms: termsForSuffix("d", 35)},
	}}}
	justUnderCanonical, err := catalogpredicate.CanonicalExpressionJSON(justUnder)
	if err != nil {
		t.Fatalf("just-under final canonical JSON was rejected: %v", err)
	}
	if len(justUnderCanonical) >= maximumCatalogExpressionJSONBytes {
		t.Fatalf("just-under canonical JSON length = %d, want < %d", len(justUnderCanonical), maximumCatalogExpressionJSONBytes)
	}
}

func TestCatalogExpressionMatchesBrowserRFC3339NanoGolden(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 23, 12, 0, 5, 123456789, time.UTC)
	before := time.Date(2026, 8, 23, 12, 0, 6, 120000000, time.UTC)
	expression := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{CaptureAfter: &after},
		{CaptureBefore: &before},
	}}}
	const wantJSON = `{"version":1,"root":{"any_of":[{"capture_after":"2026-08-23T12:00:05.123456789Z"},{"capture_before":"2026-08-23T12:00:06.12Z"}]}}`
	const wantEncoded = "eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siY2FwdHVyZV9hZnRlciI6IjIwMjYtMDgtMjNUMTI6MDA6MDUuMTIzNDU2Nzg5WiJ9LHsiY2FwdHVyZV9iZWZvcmUiOiIyMDI2LTA4LTIzVDEyOjAwOjA2LjEyWiJ9XX19"

	canonical, err := catalogpredicate.CanonicalExpressionJSON(expression)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != wantJSON {
		t.Fatalf("canonical JSON = %s, want %s", canonical, wantJSON)
	}
	encoded, err := catalogpredicate.EncodeExpression(expression)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != wantEncoded {
		t.Fatalf("encoded expression = %q, want browser golden %q", encoded, wantEncoded)
	}
	decoded, err := DecodeCatalogExpression(wantEncoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Root.AnyOf[0].CaptureAfter == nil || decoded.Root.AnyOf[0].CaptureAfter.Format(time.RFC3339Nano) != "2026-08-23T12:00:05.123456789Z" ||
		decoded.Root.AnyOf[1].CaptureBefore == nil || decoded.Root.AnyOf[1].CaptureBefore.Format(time.RFC3339Nano) != "2026-08-23T12:00:06.12Z" {
		t.Fatalf("decoded expression lost browser timestamp precision: %+v", decoded)
	}
}

func TestDecodeCatalogExpressionRequiresBrowserUTCInstantGrammar(t *testing.T) {
	t.Parallel()
	decode := func(instant string) error {
		raw := `{"version":1,"root":{"any_of":[{"capture_after":"` + instant + `"},{"filename_terms":["two"]}]}}`
		_, err := DecodeCatalogExpression(base64.RawURLEncoding.EncodeToString([]byte(raw)))
		return err
	}
	for _, instant := range []string{
		"2026-08-23T12:00:05Z",
		"2026-08-23T12:00:05.1Z",
		"2026-08-23T12:00:05.123456789Z",
	} {
		if err := decode(instant); err != nil {
			t.Errorf("accepted UTC instant %q: %v", instant, err)
		}
	}
	for _, instant := range []string{
		"2026-08-23T12:00:05+00:00", "2026-08-23T12:00:05-01:00",
		"2026-08-23t12:00:05Z", "2026-08-23T12:00:05z",
		"2026-08-23T12:00:05.Z", "2026-08-23T12:00:05.1234567890Z",
	} {
		if err := decode(instant); err == nil {
			t.Errorf("non-browser UTC instant %q succeeded", instant)
		}
	}
}

func TestDecodeCatalogExpressionRejectsUnpairedEscapedUTF16Surrogates(t *testing.T) {
	t.Parallel()
	decode := func(term string) (CatalogExpression, error) {
		raw := `{"version":1,"root":{"any_of":[{"filename_terms":["` + term + `"]},{"filename_terms":["two"]}]}}`
		return DecodeCatalogExpression(base64.RawURLEncoding.EncodeToString([]byte(raw)))
	}
	for _, term := range []string{`\uD800`, `\uDC00`, `\uD800x\uDC00`, `\uD800\uE000`, `\uDC00\uD800`} {
		if _, err := decode(term); err == nil {
			t.Errorf("unpaired UTF-16 escape %q succeeded", term)
		}
	}
	decoded, err := decode(`\uD83D\uDE00ok`)
	if err != nil {
		t.Fatalf("valid surrogate pair: %v", err)
	}
	if !catalogExpressionHasTerm(decoded, "😀ok") {
		t.Fatalf("valid surrogate pair was not preserved: %+v", decoded)
	}
	literalReplacement, err := decode("�ok")
	if err != nil {
		t.Fatalf("literal replacement character: %v", err)
	}
	if !catalogExpressionHasTerm(literalReplacement, "�ok") {
		t.Fatalf("literal replacement character was not preserved: %+v", literalReplacement)
	}
}

func catalogExpressionHasTerm(expression CatalogExpression, want string) bool {
	for _, clause := range expression.Root.AnyOf {
		for _, term := range clause.FilenameTerms {
			if term == want {
				return true
			}
		}
	}
	return false
}

func TestCatalogExpressionMatchesBrowserUTF8ClauseOrderGolden(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"😀aa"}},
		{FilenameTerms: []string{"\uE000aa"}},
	}}}
	const wantJSON = `{"version":1,"root":{"any_of":[{"filename_terms":["aa"]},{"filename_terms":["😀aa"]}]}}`
	const wantEncoded = "eyJ2ZXJzaW9uIjoxLCJyb290Ijp7ImFueV9vZiI6W3siZmlsZW5hbWVfdGVybXMiOlsi7oCAYWEiXX0seyJmaWxlbmFtZV90ZXJtcyI6WyLwn5iAYWEiXX1dfX0"

	canonical, err := catalogpredicate.CanonicalExpressionJSON(expression)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != wantJSON {
		t.Fatalf("canonical JSON = %s, want UTF-8 byte order %s", canonical, wantJSON)
	}
	encoded, err := catalogpredicate.EncodeExpression(expression)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != wantEncoded {
		t.Fatalf("encoded expression = %q, want browser golden %q", encoded, wantEncoded)
	}
}

func TestCatalogExpressionRejectsInvalidDatesAndUUIDs(t *testing.T) {
	t.Parallel()
	for _, clause := range []CatalogExpressionClause{
		{FilenameTerms: []string{"one"}, CaptureAfter: expressionTimePointer(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), CaptureBefore: expressionTimePointer(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))},
		{FilenameTerms: []string{"one"}, TagIDs: []string{"not-a-uuid"}},
		{FilenameTerms: []string{"one"}, TagBranchIDs: []string{"00000000-0000-4000-8000-00000000010"}},
		{FilenameTerms: []string{"one\nterm"}},
	} {
		value := CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{clause, {FilenameTerms: []string{"other"}}}}}
		if _, err := NormalizeCatalogExpression(value); err == nil {
			t.Errorf("invalid clause succeeded: %+v", clause)
		}
	}
	for _, raw := range []string{
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"],"capture_after":"not-a-date"},{"filename_terms":["two"]}]}}`,
		`{"version":1,"root":{"any_of":[{"filename_terms":["one"],"tag_ids":["not-a-uuid"]},{"filename_terms":["two"]}]}}`,
	} {
		if _, err := DecodeCatalogExpression(base64.RawURLEncoding.EncodeToString([]byte(raw))); err == nil {
			t.Errorf("invalid JSON value succeeded: %s", raw)
		}
	}
}

func FuzzDecodeCatalogExpressionNeverPanics(f *testing.F) {
	encoded, err := catalogpredicate.EncodeExpression(CatalogExpression{Version: 1, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"one"}}, {FilenameTerms: []string{"two"}},
	}}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(encoded)
	f.Add("!")
	f.Add(base64.RawURLEncoding.EncodeToString([]byte(`{"version":1,"root":null}`)))
	f.Fuzz(func(t *testing.T, value string) {
		_, _ = DecodeCatalogExpression(value)
	})
}

func expressionTimePointer(value time.Time) *time.Time { return &value }

// catalogExpressionPredicateSQL is retained for focused compiler tests.
func catalogExpressionPredicateSQL(expression *CatalogExpression, firstArgument int, filename, capture, asset, revision, library string) (string, []any) {
	compiled := catalogExpressionCompiledSQL(expression, firstArgument, filename, capture, asset, revision, library)
	return compiled.CTEs + compiled.Predicate, compiled.Arguments
}
