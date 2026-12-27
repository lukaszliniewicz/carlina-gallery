package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

func TestCatalogFilterV6NormalizesLiteralTermsAndRanges(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 8, 2, 10, 0, 0, 0, time.FixedZone("east", 2*60*60))
	before := time.Date(2026, 8, 3, 10, 0, 0, 0, time.UTC)
	terms, err := ParseCatalogFilenameQuery("  Carlin\u0061\u0301  100%_done ")
	if err != nil {
		t.Fatal(err)
	}
	filter, err := NormalizeCatalogFilter(CatalogFilter{FilenameTerms: terms, CaptureAfter: &after, CaptureBefore: &before})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(filter.FilenameTerms, ","), "Carliná,100%_done"; got != want ||
		filter.CaptureAfter.Format(time.RFC3339) != "2026-08-02T08:00:00Z" {
		t.Fatalf("normalized filter = %+v", filter)
	}
	patterns := catalogFilenameLikePatterns(filter)
	if patterns[0] != "%Carliná%" || patterns[1] != "%100\\%\\_done%" || patterns[2] != "%" {
		t.Fatalf("literal patterns = %#v", patterns)
	}
}

func TestCatalogFilterV6NormalizesOpaqueAlbumIdentityAndBindsDigest(t *testing.T) {
	t.Parallel()
	const albumID = "00000000-0000-4000-8000-000000000401"
	filter, err := NormalizeCatalogFilter(CatalogFilter{AlbumID: strings.ToUpper(albumID)})
	if err != nil {
		t.Fatal(err)
	}
	if filter.AlbumID != albumID || !catalogFilterHasAlbumPredicate(filter) {
		t.Fatalf("normalized album filter = %+v", filter)
	}
	for _, invalid := range []string{"not-a-uuid", "00000000-0000-4000-8000-00000000040", "00000000-0000-4000-8000-000000000401\n"} {
		if _, err := NormalizeCatalogFilter(CatalogFilter{AlbumID: invalid}); err == nil {
			t.Errorf("AlbumID %q succeeded", invalid)
		}
	}
	without, err := NormalizeCatalogFilter(CatalogFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(catalogFilterDigestParts(filter), "\x00") == strings.Join(catalogFilterDigestParts(without), "\x00") {
		t.Fatal("album predicate did not change canonical digest parts")
	}
	if got := catalogFilterDigestParts(filter)[0]; got != "catalog-filter-v6" {
		t.Fatalf("catalog filter version = %q", got)
	}
}

func TestCatalogFilterV6RejectsUnsafeOrAmbiguousInput(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"", "ab", "one two three four five", "abc\nxyz", "Trip/photo.jpg", `Trip\photo.jpg`, `quoted"term`, "glob*term", "range[abc]", string([]byte{'a', 0xff, 'b'}), strings.Repeat("a", 65)} {
		if _, err := ParseCatalogFilenameQuery(value); err == nil {
			t.Errorf("ParseCatalogFilenameQuery(%q) succeeded", value)
		}
	}
	if filter, err := NormalizeCatalogFilter(CatalogFilter{FilenameTerms: []string{"alpha beta"}}); err != nil || len(filter.FilenameTerms) != 1 || filter.FilenameTerms[0] != "alpha beta" {
		t.Fatalf("programmatic multiword term = %+v, %v", filter, err)
	}
	if terms, err := ParseCatalogFilenameQuery(strings.Repeat(" ", 300) + "emoji" + strings.Repeat(" ", 300)); err != nil || len(terms) != 1 {
		t.Fatalf("canonical whitespace query = %#v, %v", terms, err)
	}
	if _, err := NormalizeCatalogFilter(CatalogFilter{FilenameTerms: []string{strings.Repeat("😀", 64)}}); err != nil {
		t.Fatalf("64-code-point UTF-8 term failed: %v", err)
	}
	start := time.Now().UTC()
	if _, err := NormalizeCatalogFilter(CatalogFilter{CaptureAfter: &start, CaptureBefore: &start}); err == nil {
		t.Fatal("empty capture range succeeded")
	}
}

func TestCatalogFilterV6ParsesLiteralPhrasesAndCanonicalizesWhitespace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  []string
	}{
		{input: `alpha "family photos"`, want: []string{"alpha", "family photos"}},
		{input: `"family   photos" beta`, want: []string{"family photos", "beta"}},
		{input: "  Caf\u0065\u0301 \"été en ville\"  ", want: []string{"Café", "été en ville"}},
	}
	for _, test := range tests {
		got, err := ParseCatalogFilenameQuery(test.input)
		if err != nil {
			t.Errorf("ParseCatalogFilenameQuery(%q) error = %v", test.input, err)
			continue
		}
		if strings.Join(got, "\x00") != strings.Join(test.want, "\x00") {
			t.Errorf("ParseCatalogFilenameQuery(%q) = %#v, want %#v", test.input, got, test.want)
		}
	}
}

func TestCatalogFilterV6RejectsMalformedPhrasesAndNoncanonicalProgrammaticTerms(t *testing.T) {
	t.Parallel()
	for _, value := range []string{
		`"family photos`, `""`, `"  family photos"`, `"family photos  "`, `alpha"beta`, `"alpha"beta`,
		`alpha "" beta`, `"family""photos"`, `"family/photos"`, `"family\photos"`,
	} {
		if _, err := ParseCatalogFilenameQuery(value); err == nil {
			t.Errorf("ParseCatalogFilenameQuery(%q) succeeded", value)
		}
	}
	for _, term := range []string{" alpha", "alpha ", "alpha  beta", "alpha\u00a0beta", "alpha\t beta", `alpha"beta`, `alpha/beta`, `alpha\\beta`} {
		if _, err := NormalizeCatalogFilter(CatalogFilter{FilenameTerms: []string{term}}); err == nil {
			t.Errorf("NormalizeCatalogFilter(%q) succeeded", term)
		}
	}
	if _, err := ParseCatalogFilenameQuery(`"alpha beta" gamma delta epsilon zeta`); err == nil {
		t.Fatal("five phrase/token terms succeeded")
	}
	if _, err := ParseCatalogFilenameQuery(`"alpha beta" "gamma delta" "epsilon zeta" "eta theta" "iota kappa"`); err == nil {
		t.Fatal("five phrase terms succeeded")
	}
}

func TestCatalogFilterV6CanonicalQueryByteBoundAndLIKEEscaping(t *testing.T) {
	t.Parallel()
	if _, err := ParseCatalogFilenameQuery(strings.Repeat("é", 128)); err == nil {
		t.Fatal("overlong UTF-8 canonical query succeeded")
	}
	filter, err := NormalizeCatalogFilter(CatalogFilter{FilenameTerms: []string{"100%_done", "family photos"}})
	if err != nil {
		t.Fatal(err)
	}
	patterns := catalogFilenameLikePatterns(filter)
	if patterns[0] != `%100\%\_done%` || patterns[1] != "%family photos%" {
		t.Fatalf("literal patterns = %#v", patterns)
	}
}

func TestCatalogFilterV2CanonicalizesConjunctiveTagPredicates(t *testing.T) {
	t.Parallel()
	const (
		nodeA = "00000000-0000-4000-8000-000000000201"
		nodeB = "00000000-0000-4000-8000-000000000202"
		nodeC = "00000000-0000-4000-8000-000000000203"
	)
	filter, err := NormalizeCatalogFilter(CatalogFilter{
		ExactTagNodeIDs:  []string{strings.ToUpper(nodeB), nodeA, nodeA},
		TagBranchNodeIDs: []string{nodeC, nodeA, nodeB, nodeC},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(filter.ExactTagNodeIDs, ","), nodeA+","+nodeB; got != want {
		t.Fatalf("exact IDs = %q, want %q", got, want)
	}
	if got, want := strings.Join(filter.TagBranchNodeIDs, ","), nodeC; got != want {
		t.Fatalf("branch IDs = %q, want %q", got, want)
	}
	if !catalogFilterHasTagPredicates(filter) || len(catalogTagPredicateArguments(filter)) != 2 {
		t.Fatalf("tag predicate plumbing = %+v", filter)
	}
	if catalogFilterDigestParts(filter)[0] != "catalog-filter-v6" {
		t.Fatalf("digest version = %#v", catalogFilterDigestParts(filter))
	}
	for _, invalid := range []CatalogFilter{
		{ExactTagNodeIDs: []string{"not-a-uuid"}},
		{TagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000209"}, ExactTagNodeIDs: []string{
			nodeA, nodeB, nodeC, "00000000-0000-4000-8000-000000000204", "00000000-0000-4000-8000-000000000205",
			"00000000-0000-4000-8000-000000000206", "00000000-0000-4000-8000-000000000207", "00000000-0000-4000-8000-000000000208",
		}},
	} {
		if _, err := NormalizeCatalogFilter(invalid); err == nil {
			t.Errorf("NormalizeCatalogFilter(%+v) succeeded", invalid)
		}
	}
}

func TestCatalogScalarHelpersMatchNeutralCompilerFragments(t *testing.T) {
	t.Parallel()
	filter, err := NormalizeCatalogFilter(CatalogFilter{
		AlbumID: "00000000-0000-4000-8000-000000000401", Favorite: true, RatingMin: 4,
		LibraryFavorite: true, LibraryRatingMin: 3, ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"},
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := catalogpredicate.CompileFilter(filter, catalogpredicate.FilterSQLReferences{
		Asset: "asset.asset_id", Revision: "revision.revision_id", Library: "asset.library_id",
		UserArgument: 1, LibraryArgument: 2, AlbumArgument: 22, ExactTagArgument: 23, BranchTagArgument: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := catalogPreferenceMatchCTE(filter, 1, 2) + catalogPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id"); got != compiled.PreferenceCTE+compiled.PreferenceJoin {
		t.Fatal("private preference helper drifted from neutral compiler")
	}
	if got := catalogLibraryPreferenceMatchCTE(filter, 1, 2) + catalogLibraryPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id"); got != compiled.LibraryPreferenceCTE+compiled.LibraryPreferenceJoin {
		t.Fatal("library preference helper drifted from neutral compiler")
	}
	if got := catalogTagMatchCTE(filter, 1, 2, 23, 24) + catalogTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id"); got != compiled.TagCTE+compiled.TagJoin {
		t.Fatal("tag helper drifted from neutral compiler")
	}
	if got := catalogAlbumMatchCTE(filter, 1, 2, 22) + catalogAlbumMatchJoin(filter, "asset.asset_id", "asset.library_id"); got != compiled.AlbumCTE+compiled.AlbumJoin {
		t.Fatal("album helper drifted from neutral compiler")
	}
}

func TestCatalogScalarHelperCompileFailureFailsClosed(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{ExactTagNodeIDs: []string{"not-a-uuid"}}
	if got := catalogTagMatchJoin(filter, "asset.asset_id", "revision.revision_id", "asset.library_id"); !strings.Contains(got, "WHERE false") {
		t.Fatalf("invalid tag helper joined openly: %q", got)
	}
	if got := catalogTagMatchCTE(filter, 1, 2, 22, 23); got != "" {
		t.Fatalf("invalid tag helper emitted malformed CTE: %q", got)
	}
}

func TestCatalogTagMatchCTEUsesOnlyCurrentHeadsAndCurrentTaxonomy(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"}, TagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000202"}}
	sql := catalogTagMatchCTE(filter, 1, 2, 22, 23)
	for _, fragment := range []string{
		"WITH ORDINALITY", "tag_filter_branch_nodes", "active_taxonomy_version_id", "active_user_tag_revision_id",
		"user_tag_revision_members", "HAVING count(DISTINCT ordinal)", "taxonomy_version_nodes",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("tag CTE missing %q", fragment)
		}
	}
	if strings.Contains(sql, "user_tag_revisions AS") || strings.Contains(sql, "user_tag_revisions\n") {
		t.Fatal("tag CTE may not scan immutable history")
	}
	if catalogTagMatchCTE(CatalogFilter{}, 1, 2, 3, 4) != "" || catalogTagMatchJoin(CatalogFilter{}, "asset.asset_id", "revision.revision_id", "asset.library_id") != "" {
		t.Fatal("no-tag query acquired tag projection")
	}
}

func TestCatalogPreferenceFilterV5CanonicalizesSeparateClosedPredicates(t *testing.T) {
	t.Parallel()

	filter, err := NormalizeCatalogFilter(CatalogFilter{Favorite: true, RatingMin: 4, LibraryFavorite: true, LibraryRatingMin: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !filter.Favorite || filter.RatingMin != 4 || !filter.LibraryFavorite || filter.LibraryRatingMin != 3 ||
		!catalogFilterHasPrivatePreferencePredicates(filter) || !catalogFilterHasLibraryPreferencePredicates(filter) || !catalogFilterHasPreferencePredicates(filter) {
		t.Fatalf("normalized preference filter = %+v", filter)
	}
	for _, rating := range []int{-1, 6} {
		if _, err := NormalizeCatalogFilter(CatalogFilter{RatingMin: rating}); err == nil {
			t.Errorf("rating_min=%d succeeded", rating)
		}
		if _, err := NormalizeCatalogFilter(CatalogFilter{LibraryRatingMin: rating}); err == nil {
			t.Errorf("library_rating_min=%d succeeded", rating)
		}
	}
	if _, err := NormalizeCatalogFilter(CatalogFilter{RatingMin: 0}); err != nil {
		t.Fatalf("absent rating predicate rejected: %v", err)
	}
	if got := catalogFilterDigestParts(filter); len(got) < 4 || got[len(got)-4] != "1" || got[len(got)-3] != "4" || got[len(got)-2] != "1" || got[len(got)-1] != "3" {
		t.Fatal("preference digest fields missing")
	}
	without, err := NormalizeCatalogFilter(CatalogFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(catalogFilterDigestParts(filter), "\x00") == strings.Join(catalogFilterDigestParts(without), "\x00") {
		t.Fatal("preference predicates did not change canonical digest parts")
	}
}

func TestCatalogLibraryPreferenceMatchUsesOnlyCurrentLibraryState(t *testing.T) {
	t.Parallel()

	filter := CatalogFilter{LibraryFavorite: true, LibraryRatingMin: 3}
	sql := catalogLibraryPreferenceMatchCTE(filter, 1, 2) + catalogLibraryPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id")
	for _, fragment := range []string{
		"current_library_preference_matches AS",
		"carlina.library_asset_preference_states",
		"membership.user_id = $1::uuid",
		"state.favorite",
		"state.rating >= 3",
		"library_preference_match.asset_id = asset.asset_id",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("library preference SQL missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"library_asset_preference_revisions", "carlina.asset_preference_states", "scope_user_id"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("library preference browsing SQL read forbidden relation/field %q", forbidden)
		}
	}
	if catalogLibraryPreferenceMatchCTE(CatalogFilter{}, 1, 2) != "" || catalogLibraryPreferenceMatchJoin(CatalogFilter{}, "asset.asset_id", "asset.library_id") != "" {
		t.Fatal("absent library preference predicates acquired a current-state join")
	}
}

func TestCatalogPreferenceMatchUsesOnlyCurrentUserState(t *testing.T) {
	t.Parallel()

	filter := CatalogFilter{Favorite: true, RatingMin: 3}
	sql := catalogPreferenceMatchCTE(filter, 1, 2) + catalogPreferenceMatchJoin(filter, "asset.asset_id", "asset.library_id")
	for _, fragment := range []string{
		"current_preference_matches AS",
		"carlina.asset_preference_states",
		"state.scope_kind = 'user'",
		"state.scope_user_id = $1::uuid",
		"state.favorite",
		"state.rating >= 3",
		"preference_match.asset_id = asset.asset_id",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("preference SQL missing %q", fragment)
		}
	}
	if strings.Contains(sql, "asset_preference_revisions") {
		t.Fatal("preference browsing SQL scanned immutable history")
	}
	if catalogPreferenceMatchCTE(CatalogFilter{}, 1, 2) != "" || catalogPreferenceMatchJoin(CatalogFilter{}, "asset.asset_id", "asset.library_id") != "" {
		t.Fatal("absent preference predicates acquired a current-state join")
	}
}

func TestCatalogAlbumMatchUsesOnlyAuthorizedCurrentMembership(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{AlbumID: "00000000-0000-4000-8000-000000000401"}
	sql := catalogAlbumMatchCTE(filter, 1, 2, 22) + catalogAlbumMatchJoin(filter, "asset.asset_id", "asset.library_id")
	for _, fragment := range []string{
		"current_album_matches AS",
		"carlina.album_states AS album",
		"carlina.album_member_states AS member",
		"membership.user_id = $1::uuid",
		"membership.state = 'active'",
		"cardinality($2::text[]) = 0",
		"album_match.asset_id = asset.asset_id",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("album SQL missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"album_revisions", "album_member_revisions", "album_member_order_states", "album_member_order_revisions", "rank"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("album SQL reads forbidden historical/order projection %q", forbidden)
		}
	}
	if strings.Contains(sql, "NOT album.archived") {
		t.Fatal("archived readable album was excluded from the catalog predicate")
	}
	if catalogAlbumMatchCTE(CatalogFilter{}, 1, 2, 22) != "" || catalogAlbumMatchJoin(CatalogFilter{}, "asset.asset_id", "asset.library_id") != "" {
		t.Fatal("absent album predicate acquired current album projection")
	}
}

func TestCatalogPredicateArgumentsKeepDynamicPlaceholderLayout(t *testing.T) {
	t.Parallel()
	album := CatalogFilter{AlbumID: "00000000-0000-4000-8000-000000000401"}
	tags := CatalogFilter{ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"}, TagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000202"}}
	if got := len(catalogPredicateArguments(album)); got != 1 {
		t.Fatalf("album predicate arguments = %d, want 1", got)
	}
	if got := len(catalogPredicateArguments(tags)); got != 2 {
		t.Fatalf("tag predicate arguments = %d, want 2", got)
	}
	if got := len(catalogPredicateArguments(CatalogFilter{AlbumID: album.AlbumID, ExactTagNodeIDs: tags.ExactTagNodeIDs, TagBranchNodeIDs: tags.TagBranchNodeIDs})); got != 3 {
		t.Fatalf("album+tag predicate arguments = %d, want 3", got)
	}
	if got := len(catalogPredicateArguments(CatalogFilter{LibraryFavorite: true, LibraryRatingMin: 5})); got != 0 {
		t.Fatalf("library preference arguments = %d, want 0", got)
	}
}

func TestCatalogTextPredicateSurvivesEveryScalarQueryLayout(t *testing.T) {
	t.Parallel()
	for _, filter := range []CatalogFilter{
		{TextTerms: []string{"100%_done", "日本語"}},
		{TextTerms: []string{"100%_done"}, AlbumID: "00000000-0000-4000-8000-000000000401"},
		{TextTerms: []string{"100%_done"}, ExactTagNodeIDs: []string{expressionTagA}},
		{TextTerms: []string{"100%_done"}, AlbumID: "00000000-0000-4000-8000-000000000401", ExactTagNodeIDs: []string{expressionTagA}, Favorite: true, LibraryFavorite: true},
	} {
		arguments := catalogPredicateArguments(filter)
		patterns, ok := arguments[len(arguments)-1].([]string)
		if !ok || patterns[0] != `%100\%\_done%` {
			t.Fatalf("text not last in dynamic suffix: %#v", arguments)
		}
		for _, query := range []struct {
			name  string
			sql   string
			first int
		}{
			{"timeline date", timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter), 22},
			{"timeline filename", timelineQuerySQLWithFilter(timelineSortFilenameAscending, false, filter), 22},
			{"timeline filename full", timelineQuerySQLWithFilter(timelineSortFilenameAscending, true, filter), 22},
			{"folder roots", folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true), 14},
			{"folder source", folderFoldersVisibleSourceAssetsSQL(4, 8, 9, filter, 10, 11, false), 10},
			{"folder entries", folderFoldersVisibleSourceAssetsSQL(9, 13, 14, filter, 15, 16, false), 15},
			{"folder general", folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15), 14},
		} {
			if !strings.Contains(query.sql, "current_text_matches AS MATERIALIZED") || !strings.Contains(query.sql, "JOIN current_text_matches AS text_match") || !strings.Contains(query.sql, fmt.Sprintf("unnest($%d::text[]) WITH ORDINALITY", query.first+len(arguments)-1)) {
				t.Errorf("%s dropped text or misbound pattern array", query.name)
			}
			if strings.Contains(query.sql, "100%_done") || strings.Contains(query.sql, "日本語") {
				t.Errorf("%s interpolated text values", query.name)
			}
		}
	}
}

func TestCatalogTextChangesOnlyItsOwnQueryIdentity(t *testing.T) {
	t.Parallel()
	text := CatalogFilter{TextTerms: []string{"needle"}}
	if strings.Join(catalogFilterDigestParts(text), "\x00") == strings.Join(catalogFilterDigestParts(CatalogFilter{FilenameTerms: []string{"needle"}}), "\x00") {
		t.Fatal("text and filename predicate domains collide")
	}
	base, err := NormalizeTimelineOptions(TimelineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := NormalizeTimelineOptions(TimelineOptions{Filter: text})
	if err != nil || timelineQueryDigest(base) == timelineQueryDigest(filtered) {
		t.Fatalf("timeline text identity missing: %v", err)
	}
	if folderQueryDigestWithFilter(nil, "", "/", "sources", text) == folderQueryDigestWithFilter(nil, "", "/", "sources", CatalogFilter{}) {
		t.Fatal("folder text identity missing")
	}
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"first"}}, {FilenameTerms: []string{"second"}}}}}
	if _, err := NormalizeTimelineOptions(TimelineOptions{Filter: text, Expression: &expression}); err == nil {
		t.Fatal("timeline admitted text plus expression")
	}
	if _, err := normalizeFolderOptions(FolderOptions{Filter: text, Expression: &expression}); err == nil {
		t.Fatal("folders admitted text plus expression")
	}
}

func TestAnalysisTagFiltersBindEveryCatalogScalarLayout(t *testing.T) {
	t.Parallel()
	for _, filter := range []CatalogFilter{
		{AnalysisTagNodeIDs: []string{expressionTagA}},
		{AnalysisTagBranchNodeIDs: []string{expressionTagA}, TextTerms: []string{"100%_done"}, ExactTagNodeIDs: []string{expressionTagB}, AlbumID: expressionTagA, Favorite: true, LibraryFavorite: true},
	} {
		arguments := catalogPredicateArguments(filter)
		for _, tc := range []struct {
			sql   string
			first int
		}{
			{timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter), 22},
			{timelineQuerySQLWithFilter(timelineSortFilenameAscending, false, filter), 22},
			{timelineQuerySQLWithFilter(timelineSortFilenameAscending, true, filter), 22},
			{folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true), 14},
			{folderFoldersVisibleSourceAssetsSQL(4, 8, 9, filter, 10, 11, false), 10},
			{folderFoldersVisibleSourceAssetsSQL(9, 13, 14, filter, 15, 16, false), 15},
			{folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15), 14},
		} {
			if !strings.Contains(tc.sql, "JOIN current_analysis_tag_matches") || !strings.Contains(tc.sql, fmt.Sprintf("unnest($%d::text[])", tc.first+len(arguments)-2)) || !strings.Contains(tc.sql, fmt.Sprintf("unnest($%d::text[])", tc.first+len(arguments)-1)) {
				t.Fatal("analysis leaf omitted or misbound")
			}
		}
	}
}
