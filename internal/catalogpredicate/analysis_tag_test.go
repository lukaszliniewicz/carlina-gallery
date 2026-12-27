package catalogpredicate

import (
	"fmt"
	"strings"
	"testing"
)

func TestAnalysisTagNormalizationKeepsHumanLaneDistinctAndCapsTogether(t *testing.T) {
	t.Parallel()
	other := "00000000-0000-4000-8000-000000000102"
	filter, err := NormalizeFilter(Filter{ExactTagNodeIDs: []string{testTag}, AnalysisTagNodeIDs: []string{strings.ToUpper(other), testTag, other}, AnalysisTagBranchNodeIDs: []string{testTag, other}})
	if err != nil || len(filter.ExactTagNodeIDs) != 1 || strings.Join(filter.AnalysisTagNodeIDs, ",") != testTag+","+other || len(filter.AnalysisTagBranchNodeIDs) != 0 || !filter.HasAnalysisPredicates() || !filter.HasAnalysisTagPredicates() {
		t.Fatalf("canonical independent lanes = %+v, %v", filter, err)
	}
	if HasText != 64 || HasAnalysisTags != 128 {
		t.Fatal("historical feature mask changed")
	}
	for _, count := range []int{7, 8} {
		values := make([]string, count)
		for i := range values {
			values[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		}
		_, err := NormalizeFilter(Filter{ExactTagNodeIDs: []string{testTag}, AnalysisTagNodeIDs: values})
		if (err != nil) != (count == 8) {
			t.Fatalf("cross-lane cap at %d: %v", count+1, err)
		}
	}
	if _, err := NormalizeFilter(Filter{AnalysisTagNodeIDs: []string{"invalid"}}); err == nil {
		t.Fatal("accepted malformed analysis node")
	}
}

func TestAnalysisTagSelector9StrictnessAndLegacyDomains(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"analysis_tag_ids", "analysis_tag_branch_ids"} {
		for _, version := range []int{7, 8} {
			if _, err := DecodeSelectorJSON([]byte(fmt.Sprintf(`{"version":%d,"scalar":{"%s":["%s"]}}`, version, field, testTag))); err == nil {
				t.Fatalf("v%d accepted %s", version, field)
			}
		}
	}
	for _, raw := range []string{
		`{"version":9,"scalar":{"analysis_tag_ids":null}}`,
		`{"version":9,"scalar":{"analysis_tag_ids":["invalid"]}}`,
		`{"version":9,"scalar":{"analysis_tag_ids":[],"analysis_tag_ids":[]}}`,
	} {
		if _, err := DecodeSelectorJSON([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, tc := range []struct {
		filter  Filter
		version int
		domain  string
	}{
		{Filter{}, 7, FilterVersion}, {Filter{TextTerms: []string{"needle"}}, 8, TextFilterVersion},
		{Filter{AnalysisTagNodeIDs: []string{testTag}}, 9, AnalysisTagFilterVersion},
		{Filter{AnalysisTagBranchNodeIDs: []string{testTag}, TextTerms: []string{"日本語"}}, 9, AnalysisTagFilterVersion},
	} {
		s, err := NormalizeSelector(Selector{Scalar: &tc.filter})
		if err != nil || s.Version != tc.version || DigestParts(tc.filter)[0] != tc.domain {
			t.Fatalf("version/domain=%+v %v", s, err)
		}
		raw, err := s.CanonicalJSON()
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeSelectorJSON(raw)
		if err != nil || decoded.Digest() != s.Digest() {
			t.Fatalf("roundtrip=%s %v", raw, err)
		}
		if tc.version != 9 {
			downgraded, err := NormalizeSelector(Selector{Version: 9, Scalar: &tc.filter})
			if err != nil || downgraded.Version != tc.version {
				t.Fatalf("downgrade=%+v %v", downgraded, err)
			}
		}
	}
	ai := strings.Join(DigestParts(Filter{AnalysisTagNodeIDs: []string{testTag}}), "\x00")
	human := strings.Join(DigestParts(Filter{ExactTagNodeIDs: []string{testTag}}), "\x00")
	branch := strings.Join(DigestParts(Filter{AnalysisTagBranchNodeIDs: []string{testTag}}), "\x00")
	if ai == human || ai == branch {
		t.Fatal("lane or exact/branch identity collided")
	}
}

func TestAnalysisTagSQLBindsAfterExistingDynamicSuffix(t *testing.T) {
	t.Parallel()
	filter := Filter{FilenameTerms: []string{"literal"}, TextTerms: []string{"100%_done", "日本語"}, AlbumID: testTag, ExactTagNodeIDs: []string{testTag}, Favorite: true, LibraryFavorite: true, AnalysisTagNodeIDs: []string{testTag}, AnalysisTagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000102"}}
	refs := FilterSQLReferences{UserArgument: 1, LibraryArgument: 2, Filename: "r.filename", FilenameArguments: [MaxTerms]int{3}, Asset: "a.id", Revision: "r.id", Library: "a.library", AlbumArgument: 4, ExactTagArgument: 5, BranchTagArgument: 6, TextArgument: 7, AnalysisExactTagArgument: 8, AnalysisBranchTagArgument: 9}
	compiled, err := CompileFilter(filter, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.DynamicArguments) != 6 || len(compiled.Arguments) != 7 || compiled.Arguments[5].Position != 8 || compiled.Arguments[6].Position != 9 {
		t.Fatalf("binding=%+v", compiled)
	}
	patterns, ok := compiled.DynamicArguments[3].([]string)
	if !ok || patterns[0] != `%100\%\_done%` {
		t.Fatalf("text suffix changed: %#v", compiled.DynamicArguments)
	}
	for _, fragment := range []string{"unnest($8::text[])", "unnest($9::text[])", "taxonomy.active_taxonomy_version_id", "ARRAY[scope.library_id],NULL::uuid,NULL::text,scope.node_ids", "tag.source='model'", "count(DISTINCT ordinal)=cardinality($8::text[])+cardinality($9::text[])"} {
		if !strings.Contains(compiled.AnalysisTagCTE, fragment) {
			t.Errorf("missing %s", fragment)
		}
	}
	if strings.Contains(compiled.AnalysisTagCTE, testTag) || !strings.Contains(compiled.AnalysisTagJoin, "analysis_tag_match.revision_id=r.id") {
		t.Fatal("interpolated IDs or lost revision fence")
	}
	for _, mutate := range []func(*FilterSQLReferences){func(r *FilterSQLReferences) { r.AnalysisExactTagArgument = 0 }, func(r *FilterSQLReferences) { r.AnalysisBranchTagArgument = r.TextArgument }, func(r *FilterSQLReferences) { r.Revision = "" }, func(r *FilterSQLReferences) { r.UserArgument = 0 }} {
		bad := refs
		mutate(&bad)
		if _, err := CompileFilter(filter, bad); err == nil {
			t.Fatal("accepted unsupported analysis lane")
		}
	}
}
