package catalogpredicate

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const testTag = "00000000-0000-4000-8000-000000000101"

func TestScalarCanonicalizationAndCategoryMask(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 26, 12, 0, 0, 0, time.FixedZone("test", 2*60*60))
	filter, err := NormalizeFilter(Filter{FilenameTerms: []string{"cafe\u0301"}, CaptureAfter: &after, Favorite: true, ExactTagNodeIDs: []string{strings.ToUpper(testTag)}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := filter.FilenameTerms[0], "café"; got != want {
		t.Fatalf("term = %q, want %q", got, want)
	}
	if got, want := filter.FeatureMask(), HasFilename|HasCaptureBounds|HasTags|HasPrivatePreferences; got != want {
		t.Fatalf("mask = %b, want %b", got, want)
	}
	if got := FilenameLikePatterns(filter)[0]; got != "%café%" {
		t.Fatalf("LIKE pattern = %q", got)
	}
	if got := DigestParts(filter)[0]; got != FilterVersion {
		t.Fatalf("digest version = %q", got)
	}
}

func TestSelectorIsStrictCanonicalAndDescriptorIsValueFree(t *testing.T) {
	t.Parallel()
	expression := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: []ExpressionClause{{FilenameTerms: []string{"zebra"}}, {TagIDs: []string{testTag}}}}}
	selector := Selector{Version: SelectorVersion, Expression: &expression, Sort: "capture_newest"}
	normalized, err := NormalizeSelector(selector)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := CanonicalSelectorJSON(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(canonical), `"version":7`) || !strings.Contains(string(canonical), `"expression"`) {
		t.Fatalf("canonical selector = %s", canonical)
	}
	descriptor := normalized.Descriptor()
	if descriptor.Form != "expression" || !descriptor.HasSort || descriptor.Features != HasFilename|HasTags {
		t.Fatalf("descriptor = %+v", descriptor)
	}
	if text := fmt.Sprint(descriptor); strings.Contains(text, "zebra") || strings.Contains(text, testTag) {
		t.Fatalf("descriptor exposed values: %s", text)
	}
	if _, err := NormalizeSelector(Selector{Version: SelectorVersion, Scalar: &Filter{}, Expression: &expression}); !errors.Is(err, ErrInvalidSelector) {
		t.Fatalf("ambiguous selector error = %v", err)
	}
}

func TestCompileExpressionUsesCallerReferencesAndArguments(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	expression := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: []ExpressionClause{{FilenameTerms: []string{"family"}, CaptureAfter: &after}, {TagIDs: []string{testTag}}}}}
	compiled, err := CompileExpression(&expression, 9, SQLReferences{Filename: "candidate.filename", Capture: "candidate.captured_at", Asset: "candidate.asset_id", Revision: "candidate.revision_id", Library: "candidate.library_id", UserArgument: 3, LibraryArgument: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.Arguments) != 3 || !strings.Contains(compiled.Predicate, "$9::text") || !strings.Contains(compiled.CTEs, "membership.user_id = $3::uuid") || !strings.Contains(compiled.CTEs, "cardinality($4::text[])") {
		t.Fatalf("compiled = %+v", compiled)
	}
	if strings.Contains(compiled.Predicate+compiled.CTEs, "family") || strings.Contains(compiled.Predicate+compiled.CTEs, testTag) {
		t.Fatalf("predicate values escaped binding")
	}
}

func TestCompileExpressionRejectsMalformedReferences(t *testing.T) {
	t.Parallel()
	expression := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: []ExpressionClause{{FilenameTerms: []string{"family"}}, {TagIDs: []string{testTag}}}}}
	for _, test := range []struct {
		name       string
		first      int
		references SQLReferences
	}{
		{name: "first argument", first: 0, references: SQLReferences{Filename: "filename", Asset: "asset", Revision: "revision", Library: "library", UserArgument: 1, LibraryArgument: 2}},
		{name: "filename", first: 1, references: SQLReferences{Asset: "asset", Revision: "revision", Library: "library", UserArgument: 1, LibraryArgument: 2}},
		{name: "tag authority", first: 1, references: SQLReferences{Filename: "filename"}},
		{name: "equal authority", first: 9, references: SQLReferences{Filename: "filename", Asset: "asset", Revision: "revision", Library: "library", UserArgument: 3, LibraryArgument: 3}},
		{name: "value overlaps authority", first: 3, references: SQLReferences{Filename: "filename", Asset: "asset", Revision: "revision", Library: "library", UserArgument: 3, LibraryArgument: 4}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := CompileExpression(&expression, test.first, test.references); err == nil {
				t.Fatal("CompileExpression succeeded")
			}
		})
	}
}

func TestDecodeSelectorJSONIsStrictAndCanonical(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"version":7,"scalar":{"filename_terms":["cafe\u0301"],"capture_after":"2026-08-26T10:00:00Z"},"sort":"capture_newest"}`)
	selector, err := DecodeSelectorJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if selector.Scalar == nil || selector.Scalar.FilenameTerms[0] != "café" || selector.Scalar.CaptureAfter.Format(time.RFC3339Nano) != "2026-08-26T10:00:00Z" {
		t.Fatalf("decoded selector = %+v", selector)
	}
	canonical, err := selector.CanonicalJSON()
	if err != nil || strings.Contains(string(canonical), "cafe\\u0301") {
		t.Fatalf("canonical selector = %s, %v", canonical, err)
	}
	for _, invalid := range []string{
		`{"version":7,"scalar":{},"scalar":{}}`,
		`{"version":7,"scalar":{},"unknown":1}`,
		`{"version":7,"scalar":null}`,
		`{"version":7,"scalar":{}} trailing`,
		`{"version":7,"scalar":{},"sort":"anything_else"}`,
		`{"version":7,"scalar":{},"sort":"capture_newest","expression":{"version":1,"root":{"any_of":[{"filename_terms":["alpha"]},{"filename_terms":["beta"]}]}}}`,
	} {
		if _, err := DecodeSelectorJSON([]byte(invalid)); !errors.Is(err, ErrInvalidSelector) {
			t.Errorf("DecodeSelectorJSON(%s) = %v", invalid, err)
		}
	}
	for _, sort := range []string{"capture_newest", "capture_oldest", "import_newest", "import_oldest", "filename_ascending"} {
		if _, err := NormalizeSelector(Selector{Version: SelectorVersion, Scalar: &Filter{}, Sort: sort}); err != nil {
			t.Errorf("accepted sort %q: %v", sort, err)
		}
	}
}

func TestCompileFilterCoversEveryScalarLane(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC)
	filter := Filter{
		FilenameTerms: []string{"family"}, CaptureAfter: &after,
		AlbumID: "00000000-0000-4000-8000-000000000201", Favorite: true, RatingMin: 4,
		LibraryFavorite: true, LibraryRatingMin: 3, ExactTagNodeIDs: []string{testTag},
	}
	compiled, err := CompileFilter(filter, FilterSQLReferences{
		Filename: "candidate.filename", Capture: "candidate.captured_at", Asset: "candidate.asset_id", Revision: "candidate.revision_id", Library: "candidate.library_id",
		UserArgument: 1, LibraryArgument: 2, FilenameArguments: [MaxTerms]int{3, 4, 5, 6}, CaptureAfterArgument: 7, AlbumArgument: 8, ExactTagArgument: 9, BranchTagArgument: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"predicate": compiled.Predicate, "album CTE": compiled.AlbumCTE, "tag CTE": compiled.TagCTE, "private CTE": compiled.PreferenceCTE, "library CTE": compiled.LibraryPreferenceCTE, "album join": compiled.AlbumJoin, "tag join": compiled.TagJoin, "private join": compiled.PreferenceJoin, "library join": compiled.LibraryPreferenceJoin} {
		if value == "" {
			t.Errorf("missing %s", name)
		}
	}
	if len(compiled.Arguments) != 5 || len(compiled.DynamicArguments) != 3 || !strings.Contains(compiled.Predicate, "$3::text") || !strings.Contains(compiled.Predicate, "$7::timestamptz") {
		t.Fatalf("compiled scalar = %+v", compiled)
	}
	if _, err := CompileFilter(Filter{Favorite: true}, FilterSQLReferences{}); err == nil {
		t.Fatal("missing authority references succeeded")
	}
}

func TestCompileFilterRejectsDuplicateActivePredicatePositions(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC)
	filter := Filter{FilenameTerms: []string{"family"}, CaptureAfter: &after, AlbumID: "00000000-0000-4000-8000-000000000201", ExactTagNodeIDs: []string{testTag}}
	references := FilterSQLReferences{
		Filename: "candidate.filename", Capture: "candidate.captured_at", Asset: "candidate.asset_id", Revision: "candidate.revision_id", Library: "candidate.library_id",
		UserArgument: 1, LibraryArgument: 2, FilenameArguments: [MaxTerms]int{3}, CaptureAfterArgument: 4, AlbumArgument: 5, ExactTagArgument: 6, BranchTagArgument: 7,
	}
	if _, err := CompileFilter(filter, references); err != nil {
		t.Fatalf("unique active positions failed: %v", err)
	}
	for _, duplicate := range []FilterSQLReferences{
		func() FilterSQLReferences { value := references; value.CaptureAfterArgument = 3; return value }(),
		func() FilterSQLReferences { value := references; value.ExactTagArgument = 5; return value }(),
		func() FilterSQLReferences { value := references; value.BranchTagArgument = 6; return value }(),
	} {
		if _, err := CompileFilter(filter, duplicate); err == nil {
			t.Fatal("duplicate active position succeeded")
		}
	}
	for _, authorityCollision := range []FilterSQLReferences{
		func() FilterSQLReferences { value := references; value.UserArgument = 2; return value }(),
		func() FilterSQLReferences { value := references; value.FilenameArguments[0] = 1; return value }(),
		func() FilterSQLReferences { value := references; value.AlbumArgument = 2; return value }(),
	} {
		if _, err := CompileFilter(filter, authorityCollision); err == nil {
			t.Fatal("authority collision succeeded")
		}
	}
}

func TestExpressionArgumentsDoNotRequireDummyAuthorityPositions(t *testing.T) {
	t.Parallel()
	expression := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: []ExpressionClause{{FilenameTerms: []string{"family"}}, {TagIDs: []string{testTag}}}}}
	arguments, err := ExpressionArguments(&expression)
	if err != nil || len(arguments) != 2 || arguments[0] != "%family%" || arguments[1] != testTag {
		t.Fatalf("ExpressionArguments = %#v, %v", arguments, err)
	}
}

func TestTextScalarLiteralNormalizationAndVersionDomains(t *testing.T) {
	t.Parallel()
	terms, err := ParseTextQuery(`"été   en ville" 100%_done 日本語`)
	if err != nil || strings.Join(terms, "|") != "été en ville|100%_done|日本語" {
		t.Fatalf("parse text = %#v, %v", terms, err)
	}
	filter, err := NormalizeFilter(Filter{TextTerms: []string{"cafe\u0301", terms[1], terms[2]}})
	if err != nil || !filter.HasTextPredicates() || !filter.HasAnyPredicates() || filter.HasTagPredicates() || filter.TextTerms[0] != "café" {
		t.Fatalf("normalize text = %+v, %v", filter, err)
	}
	if got := strings.Join(TextLikePatterns(filter), "|"); got != `%café%|%100\%\_done%|%日本語%` {
		t.Fatalf("text literal patterns = %q", got)
	}
	for _, value := range []string{"", "ab", "one two tre four five", `"unfinished`, "one\ntwo", "one/three", strings.Repeat("é", 65)} {
		if _, err := ParseTextQuery(value); err == nil {
			t.Errorf("accepted malformed text %q", value)
		}
	}
	if _, err := NormalizeFilter(Filter{TextTerms: []string{strings.Repeat("é", 64), strings.Repeat("é", 64)}}); err == nil {
		t.Fatal("accepted text above 256 canonical query bytes")
	}
	legacy, _ := CanonicalFilterJSON(Filter{FilenameTerms: []string{"café"}})
	if string(legacy) != `{"version":"catalog-filter-v6","filename_terms":["café"]}` || DigestParts(Filter{})[0] != FilterVersion {
		t.Fatalf("legacy canonical representation changed: %s", legacy)
	}
	current, _ := CanonicalFilterJSON(filter)
	if !strings.Contains(string(current), TextFilterVersion) || DigestParts(filter)[0] != TextFilterVersion {
		t.Fatalf("text did not enter its own version domain: %s", current)
	}
}

func TestSelectorTextV8AndClosedV7(t *testing.T) {
	t.Parallel()
	selector, err := NormalizeSelector(Selector{Scalar: &Filter{TextTerms: []string{"日本語"}}})
	if err != nil || selector.Version != TextSelectorVersion || selector.Descriptor().Features != HasText {
		t.Fatalf("default text selector = %+v, %v", selector, err)
	}
	canonical, err := selector.CanonicalJSON()
	if err != nil || string(canonical) != `{"version":8,"scalar":{"text_terms":["日本語"]}}` {
		t.Fatalf("text canonical selector = %s, %v", canonical, err)
	}
	decoded, err := DecodeSelectorJSON(canonical)
	if err != nil || decoded.Digest() != selector.Digest() || decoded.Scalar.TextTerms[0] != "日本語" {
		t.Fatalf("text selector roundtrip = %+v, %v", decoded, err)
	}
	for _, raw := range []string{
		`{"version":7,"scalar":{"text_terms":["needle"]}}`,
		`{"version":7,"scalar":{"text_terms":[]}}`,
		`{"version":8,"scalar":{"text_terms":null}}`,
		`{"version":8,"scalar":{"text_terms":["needle"],"text_terms":["other"]}}`,
		`{"version":8,"scalar":{"text_terms":["needle"],"unknown":true}}`,
		`{"version":0,"scalar":{}}`,
		`{"scalar":{}}`,
	} {
		if _, err := DecodeSelectorJSON([]byte(raw)); err == nil {
			t.Errorf("accepted invalid selector %s", raw)
		}
	}
	if _, err := NormalizeSelector(Selector{Version: SelectorVersion, Scalar: &Filter{TextTerms: []string{"needle"}}}); err == nil {
		t.Fatal("explicit v7 scalar admitted text")
	}
	legacy, err := NormalizeSelector(Selector{Scalar: &Filter{FilenameTerms: []string{"needle"}}})
	if err != nil || legacy.Version != SelectorVersion {
		t.Fatalf("default legacy selector = %+v, %v", legacy, err)
	}
	if selector.Digest() == legacy.Digest() {
		t.Fatal("text and filename selector digests collide")
	}
	expression := Expression{Version: ExpressionVersion, Root: ExpressionRoot{AnyOf: []ExpressionClause{{FilenameTerms: []string{"first"}}, {FilenameTerms: []string{"second"}}}}}
	if _, err := NormalizeSelector(Selector{Version: TextSelectorVersion, Expression: &expression}); err == nil {
		t.Fatal("v8 reinterpreted expression v1")
	}
}

func TestCompileTextFilterBindsSetCandidatesAndRejectsMissingLane(t *testing.T) {
	t.Parallel()
	filter := Filter{TextTerms: []string{"100%_done", "日本語"}, AlbumID: testTag, ExactTagNodeIDs: []string{testTag}}
	references := FilterSQLReferences{UserArgument: 1, LibraryArgument: 2, AlbumArgument: 3, ExactTagArgument: 4, BranchTagArgument: 5, TextArgument: 6, Asset: "candidate.asset_id", Revision: "candidate.revision_id", Library: "candidate.library_id"}
	compiled, err := CompileFilter(filter, references)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"unnest($6::text[]) WITH ORDINALITY", "lower(normalize(revision.source_filename, NFC)) LIKE term.pattern", "lower(projection.search_text) LIKE term.pattern", "analysis_projection_current(projection)", "asset.current_revision_id = projection.revision_id", "gallery_effective_analysis_tags(", "scope.library_ids, NULL::uuid, term.pattern", "count(DISTINCT ordinal) = cardinality($6::text[])", "membership.user_id = $1::uuid", "cardinality($2::text[])"} {
		if !strings.Contains(compiled.TextCTE, required) {
			t.Errorf("text CTE omitted %q", required)
		}
	}
	if strings.Contains(compiled.TextCTE+compiled.TextJoin, "100%_done") || strings.Contains(compiled.TextCTE, "日本語") || !strings.Contains(compiled.TextJoin, "text_match.revision_id = candidate.revision_id") {
		t.Fatal("text values leaked into SQL or current revision join omitted")
	}
	if len(compiled.DynamicArguments) != 4 || len(compiled.Arguments) != 4 || compiled.Arguments[3].Position != 6 {
		t.Fatalf("dynamic/bound layout = %#v / %#v", compiled.DynamicArguments, compiled.Arguments)
	}
	patterns, ok := compiled.DynamicArguments[3].([]string)
	if !ok || strings.Join(patterns, "|") != `%100\%\_done%|%日本語%` {
		t.Fatalf("bound text patterns = %#v", compiled.DynamicArguments[3])
	}
	for _, change := range []func(*FilterSQLReferences){
		func(r *FilterSQLReferences) { r.TextArgument = 0 },
		func(r *FilterSQLReferences) { r.TextArgument = r.UserArgument },
		func(r *FilterSQLReferences) { r.TextArgument = r.AlbumArgument },
		func(r *FilterSQLReferences) { r.Revision = "" },
		func(r *FilterSQLReferences) { r.UserArgument = 0 },
	} {
		invalid := references
		change(&invalid)
		if _, err := CompileFilter(filter, invalid); err == nil {
			t.Errorf("accepted unsupported text lane %+v", invalid)
		}
	}
}

func TestTextAuthorityWitnessBindsEveryCurrentGeneration(t *testing.T) {
	t.Parallel()
	base := TextAuthorityWitness{LibraryID: testTag, AnalysisGeneration: 2, TaxonomyGeneration: 3, TagGeneration: 4}
	before := strings.Join(base.DigestParts(), "\x00")
	for _, mutate := range []func(*TextAuthorityWitness){
		func(w *TextAuthorityWitness) { w.LibraryID = "00000000-0000-4000-8000-000000000102" },
		func(w *TextAuthorityWitness) { w.AnalysisGeneration++ },
		func(w *TextAuthorityWitness) { w.TaxonomyGeneration++ },
		func(w *TextAuthorityWitness) { w.TagGeneration++ },
	} {
		changed := base
		mutate(&changed)
		if strings.Join(changed.DigestParts(), "\x00") == before {
			t.Fatal("text authority witness ignored current generation")
		}
	}
}
