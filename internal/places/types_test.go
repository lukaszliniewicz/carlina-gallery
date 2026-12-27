package places

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

func TestNormalizeScope(t *testing.T) {
	t.Parallel()
	original := Scope{
		CacheKey: " scope-revision ",
		Libraries: []LibraryAccess{
			{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionCoarse},
			{LibraryID: "0dff8b99-590b-420d-97e1-17b44721567f", Precision: PrecisionExact},
		},
	}
	scope, err := normalizeScope(original)
	if err != nil {
		t.Fatal(err)
	}
	if scope.CacheKey != "scope-revision" || scope.CoarseGeohashLength != 5 ||
		scope.Libraries[0].LibraryID != "0dff8b99-590b-420d-97e1-17b44721567f" {
		t.Fatalf("normalized scope = %+v", scope)
	}
	if original.Libraries[0].LibraryID != "c94ea7d0-c175-4e05-a363-38643471b84c" {
		t.Fatalf("normalization mutated resolver-owned scope: %+v", original)
	}
}

func TestViewportQueryBindsCanonicalSelectorWithoutLeakingIt(t *testing.T) {
	t.Parallel()
	scope := Scope{
		CacheKey: "selector-scope",
		UserID:   "0dff8b99-590b-420d-97e1-17b44721567f",
		Selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{
			FilenameTerms: []string{"walk"}, Favorite: true,
		}},
		Libraries: []LibraryAccess{{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionExact}},
	}
	statement, arguments, err := buildViewportQuery(scope, ViewportQuery{Bounds: Bounds{West: 19, South: 49, East: 20, North: 50}, Zoom: 8})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statement, "current_preference_matches") || !strings.Contains(statement, "lower(normalize(revision.source_filename, NFC))") {
		t.Fatalf("selector was not lowered into map SQL: %s", statement)
	}
	if len(arguments) != 12 || arguments[11] != "%walk%" {
		t.Fatalf("selector arguments = %#v", arguments)
	}
	if strings.Contains(statement, "walk") {
		t.Fatalf("selector value was interpolated into map SQL: %s", statement)
	}
}

func TestViewportQueryUsesSharedEffectiveCaptureSelector(t *testing.T) {
	t.Parallel()
	captureAfter := time.Date(2024, time.March, 2, 0, 0, 0, 0, time.UTC)
	scope := Scope{
		CacheKey: "selector-scope",
		UserID:   "0dff8b99-590b-420d-97e1-17b44721567f",
		Selector: catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{
			CaptureAfter: &captureAfter,
		}},
		Libraries: []LibraryAccess{{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionExact}},
	}
	statement, arguments, err := buildViewportQuery(scope, ViewportQuery{Bounds: Bounds{West: 19, South: 49, East: 20, North: 50}, Zoom: 8})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statement, capturedate.EffectiveSelectorSQL) {
		t.Fatal("map query does not inject the shared effective-capture selector")
	}
	if !strings.Contains(statement, "capture_effective.captured_at >= $10::timestamptz") {
		t.Fatalf("capture selector does not filter effective capture: %s", statement)
	}
	if len(arguments) != 10 || arguments[9] != captureAfter {
		t.Fatalf("capture selector arguments = %#v", arguments)
	}
}

func TestNormalizeScopeRejectsUnsafeInput(t *testing.T) {
	t.Parallel()
	valid := LibraryAccess{LibraryID: "0dff8b99-590b-420d-97e1-17b44721567f", Precision: PrecisionExact}
	tests := []Scope{
		{CacheKey: "", Libraries: []LibraryAccess{valid}},
		{CacheKey: "scope", Libraries: nil},
		{CacheKey: "scope", Libraries: []LibraryAccess{{LibraryID: "not-a-uuid", Precision: PrecisionExact}}},
		{CacheKey: "scope", Libraries: []LibraryAccess{{LibraryID: valid.LibraryID, Precision: "blurred"}}},
		{CacheKey: "scope", Libraries: []LibraryAccess{valid, valid}},
		{CacheKey: "scope", Libraries: []LibraryAccess{valid}, CoarseGeohashLength: 3},
	}
	for index, scope := range tests {
		if _, err := normalizeScope(scope); err == nil {
			t.Errorf("case %d accepted unsafe scope", index)
		}
	}
}

func TestNormalizeViewportQuery(t *testing.T) {
	t.Parallel()
	query, err := normalizeQuery(ViewportQuery{
		Bounds: Bounds{West: 170, South: -20, East: -170, North: 20},
		Zoom:   5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if query.Limit != defaultFeatureLimit {
		t.Fatalf("limit = %d", query.Limit)
	}

	invalid := []ViewportQuery{
		{Bounds: Bounds{West: -180, South: -10, East: -180, North: 10}, Zoom: 1},
		{Bounds: Bounds{West: -181, South: -10, East: 10, North: 10}, Zoom: 1},
		{Bounds: Bounds{West: -10, South: -86, East: 10, North: 10}, Zoom: 1},
		{Bounds: Bounds{West: -10, South: 10, East: 10, North: 10}, Zoom: 1},
		{Bounds: Bounds{West: -10, South: -10, East: 10, North: 10}, Zoom: 23},
		{Bounds: Bounds{West: -10, South: -10, East: 10, North: 10}, Zoom: 1, Limit: maximumFeatureLimit + 1},
	}
	for index, candidate := range invalid {
		if _, err := normalizeQuery(candidate); err == nil {
			t.Errorf("case %d accepted invalid query", index)
		}
	}
}

func TestClusterFeatureIDIsStableAndOpaque(t *testing.T) {
	t.Parallel()
	first := clusterFeatureID("private-scope-digest", 7, 12, 34, 5, 8)
	second := clusterFeatureID("private-scope-digest", 7, 12, 34, 5, 8)
	changed := clusterFeatureID("private-scope-digest", 7, 12, 34, 6, 8)
	if first != second || first == changed {
		t.Fatalf("ids first=%q second=%q changed=%q", first, second, changed)
	}
	if strings.Contains(first, "private") || len(first) != len("cluster:")+32 {
		t.Fatalf("cluster identity exposes inputs: %q", first)
	}
}

func TestViewportAndFilmstripTextSelectorBindings(t *testing.T) {
	t.Parallel()
	for _, filter := range []catalogpredicate.Filter{
		{TextTerms: []string{"100%_done", "日本語"}},
		{TextTerms: []string{"100%_done"}, FilenameTerms: []string{"filename"}, AlbumID: "00000000-0000-4000-8000-000000000401", ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000101"}, Favorite: true},
	} {
		scope := Scope{
			CacheKey: "text-selector-scope", UserID: "0dff8b99-590b-420d-97e1-17b44721567f",
			Selector:  catalogpredicate.Selector{Version: catalogpredicate.TextSelectorVersion, Scalar: &filter},
			Libraries: []LibraryAccess{{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionExact}},
		}
		normalized, err := normalizeScope(scope)
		if err != nil || normalized.Selector.Version != catalogpredicate.TextSelectorVersion {
			t.Fatalf("text scope = %+v, %v", normalized, err)
		}
		statement, arguments, err := buildViewportQuery(normalized, ViewportQuery{Bounds: Bounds{West: 19, South: 49, East: 20, North: 50}, Zoom: 8})
		if err != nil || !strings.Contains(statement, "current_text_matches AS MATERIALIZED") || !strings.Contains(statement, "JOIN current_text_matches AS text_match") {
			t.Fatalf("viewport omitted text selector: %v", err)
		}
		patterns, ok := arguments[len(arguments)-1].([]string)
		if !ok || patterns[0] != `%100\%\_done%` || !strings.Contains(statement, fmt.Sprintf("unnest($%d::text[])", len(arguments))) {
			t.Fatalf("text suffix layout = %#v", arguments)
		}
		if strings.Contains(statement, "100%_done") || strings.Contains(statement, "日本語") {
			t.Fatal("viewport SQL interpolated private text")
		}
		// Filmstrip uses this same compiler rather than a separate filter grammar.
		ctes, joins, _, selectorArguments, err := compileViewportSelector(normalized)
		if err != nil || !strings.Contains(ctes, "current_text_matches") || !strings.Contains(joins, "text_match") || len(selectorArguments) != len(arguments)-9 {
			t.Fatalf("shared filmstrip selector = %v / %d arguments", err, len(selectorArguments))
		}
		scope.UserID = ""
		if _, err := normalizeScope(scope); err == nil {
			t.Fatal("text selector admitted without current actor")
		}
	}
}

func TestNormalizeScopeDefaultsTextVersionWithoutDroppingPredicate(t *testing.T) {
	t.Parallel()
	scope, err := normalizeScope(Scope{
		CacheKey: "text-default", UserID: "0dff8b99-590b-420d-97e1-17b44721567f",
		Selector:  catalogpredicate.Selector{Scalar: &catalogpredicate.Filter{TextTerms: []string{"needle"}}},
		Libraries: []LibraryAccess{{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionExact}},
	})
	if err != nil || scope.Selector.Version != catalogpredicate.TextSelectorVersion || !scope.Selector.Scalar.HasTextPredicates() {
		t.Fatalf("default scope lost text: %+v, %v", scope, err)
	}
}

func TestAnalysisTagSelector9CompilesForViewportAndFilmstrip(t *testing.T) {
	t.Parallel()
	filter := catalogpredicate.Filter{AnalysisTagNodeIDs: []string{"00000000-0000-4000-8000-000000000101"}, AnalysisTagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000102"}, TextTerms: []string{"100%_done"}, ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000101"}}
	scope := Scope{CacheKey: "analysis-tag-selector", UserID: "0dff8b99-590b-420d-97e1-17b44721567f", Selector: catalogpredicate.Selector{Version: 9, Scalar: &filter}, Libraries: []LibraryAccess{{LibraryID: "c94ea7d0-c175-4e05-a363-38643471b84c", Precision: PrecisionExact}}}
	normalized, err := normalizeScope(scope)
	if err != nil || normalized.Selector.Version != 9 {
		t.Fatalf("AI scope=%+v %v", normalized, err)
	}
	statement, args, err := buildViewportQuery(normalized, ViewportQuery{Bounds: Bounds{West: 19, South: 49, East: 20, North: 50}, Zoom: 8})
	if err != nil || !strings.Contains(statement, "current_analysis_tag_matches AS MATERIALIZED") || !strings.Contains(statement, fmt.Sprintf("unnest($%d::text[])", len(args)-1)) {
		t.Fatalf("viewport AI=%v", err)
	}
	ctes, joins, _, selectorArgs, err := compileViewportSelector(normalized)
	if err != nil || !strings.Contains(ctes, "tag.source='model'") || !strings.Contains(joins, "analysis_tag_match") || len(selectorArgs) != len(args)-9 {
		t.Fatalf("shared AI=%v", err)
	}
	scope.UserID = ""
	if _, err := normalizeScope(scope); err == nil {
		t.Fatal("AI scope admitted without actor")
	}
}
