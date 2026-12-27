package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"

// CatalogFilter remains the compatibility alias used by existing Timeline,
// Folder, and Smart Album call sites.
type CatalogFilter = catalogpredicate.Filter

const (
	catalogFilterVersion    = catalogpredicate.FilterVersion
	maxCatalogTerms         = catalogpredicate.MaxTerms
	maxCatalogTagPredicates = catalogpredicate.MaxTagPredicates
)

func ParseCatalogFilenameQuery(value string) ([]string, error) {
	return catalogpredicate.ParseFilenameQuery(value)
}
func ParseCatalogTextQuery(value string) ([]string, error) {
	return catalogpredicate.ParseTextQuery(value)
}
func NormalizeCatalogFilter(filter CatalogFilter) (CatalogFilter, error) {
	return catalogpredicate.NormalizeFilter(filter)
}
func catalogFilenameLikePatterns(filter CatalogFilter) [maxCatalogTerms]string {
	return catalogpredicate.FilenameLikePatterns(filter)
}
func catalogFilterDigestParts(filter CatalogFilter) []string {
	return catalogpredicate.DigestParts(filter)
}
func catalogFilterHasTagPredicates(filter CatalogFilter) bool  { return filter.HasTagPredicates() }
func catalogFilterHasAlbumPredicate(filter CatalogFilter) bool { return filter.HasAlbumPredicate() }
func catalogFilterHasPrivatePreferencePredicates(filter CatalogFilter) bool {
	return filter.HasPrivatePreferencePredicates()
}
func catalogFilterHasLibraryPreferencePredicates(filter CatalogFilter) bool {
	return filter.HasLibraryPreferencePredicates()
}
func catalogFilterHasPreferencePredicates(filter CatalogFilter) bool {
	return filter.HasPreferencePredicates()
}
func catalogFilterHasAnyPredicates(filter CatalogFilter) bool { return filter.HasAnyPredicates() }

func catalogPreferenceMatchCTE(filter CatalogFilter, userArgument, libraryArgument int) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{Favorite: filter.Favorite, RatingMin: filter.RatingMin}, scalarReferences(userArgument, libraryArgument, 0, 0, 0, "asset", "revision", "library"))
	if err != nil {
		return ""
	}
	return compiled.PreferenceCTE
}
func catalogPreferenceMatchJoin(filter CatalogFilter, assetReference, libraryReference string) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{Favorite: filter.Favorite, RatingMin: filter.RatingMin}, scalarReferences(1, 2, 0, 0, 0, assetReference, "revision", libraryReference))
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_private_filter")
	}
	return compiled.PreferenceJoin
}
func catalogLibraryPreferenceMatchCTE(filter CatalogFilter, userArgument, libraryArgument int) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{LibraryFavorite: filter.LibraryFavorite, LibraryRatingMin: filter.LibraryRatingMin}, scalarReferences(userArgument, libraryArgument, 0, 0, 0, "asset", "revision", "library"))
	if err != nil {
		return ""
	}
	return compiled.LibraryPreferenceCTE
}
func catalogLibraryPreferenceMatchJoin(filter CatalogFilter, assetReference, libraryReference string) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{LibraryFavorite: filter.LibraryFavorite, LibraryRatingMin: filter.LibraryRatingMin}, scalarReferences(1, 2, 0, 0, 0, assetReference, "revision", libraryReference))
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_library_filter")
	}
	return compiled.LibraryPreferenceJoin
}
func catalogTagMatchCTE(filter CatalogFilter, userArgument, libraryArgument, exactArgument, branchArgument int) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{ExactTagNodeIDs: filter.ExactTagNodeIDs, TagBranchNodeIDs: filter.TagBranchNodeIDs}, scalarReferences(userArgument, libraryArgument, 0, exactArgument, branchArgument, "asset", "revision", "library"))
	if err != nil {
		return ""
	}
	return compiled.TagCTE
}
func catalogTagMatchJoin(filter CatalogFilter, assetReference, revisionReference, libraryReference string) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{ExactTagNodeIDs: filter.ExactTagNodeIDs, TagBranchNodeIDs: filter.TagBranchNodeIDs}, scalarReferences(1, 2, 0, 3, 4, assetReference, revisionReference, libraryReference))
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_tag_filter")
	}
	return compiled.TagJoin
}
func catalogTagPredicateArguments(filter CatalogFilter) []any {
	if !filter.HasTagPredicates() {
		return nil
	}
	return []any{filter.ExactTagNodeIDs, filter.TagBranchNodeIDs}
}
func catalogPredicateArguments(filter CatalogFilter) []any {
	return catalogpredicate.DynamicArguments(filter)
}
func catalogAlbumMatchCTE(filter CatalogFilter, userArgument, libraryArgument, albumArgument int) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{AlbumID: filter.AlbumID}, scalarReferences(userArgument, libraryArgument, albumArgument, 0, 0, "asset", "revision", "library"))
	if err != nil {
		return ""
	}
	return compiled.AlbumCTE
}
func catalogAlbumMatchJoin(filter CatalogFilter, assetReference, libraryReference string) string {
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{AlbumID: filter.AlbumID}, scalarReferences(1, 2, 3, 0, 0, assetReference, "revision", libraryReference))
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_album_filter")
	}
	return compiled.AlbumJoin
}

func scalarReferences(userArgument, libraryArgument, albumArgument, exactArgument, branchArgument int, asset, revision, library string) catalogpredicate.FilterSQLReferences {
	return catalogpredicate.FilterSQLReferences{UserArgument: userArgument, LibraryArgument: libraryArgument, AlbumArgument: albumArgument, ExactTagArgument: exactArgument, BranchTagArgument: branchArgument, Asset: asset, Revision: revision, Library: library}
}

func catalogImpossibleFilterJoin(alias string) string {
	return "\n\tJOIN (SELECT 1 WHERE false) AS " + alias + " ON true"
}

func catalogTextMatchCTE(filter CatalogFilter, userArgument, libraryArgument, textArgument int) string {
	references := scalarReferences(userArgument, libraryArgument, 0, 0, 0, "asset", "revision", "library")
	references.TextArgument = textArgument
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{TextTerms: filter.TextTerms}, references)
	if err != nil {
		return ""
	}
	return compiled.TextCTE
}
func catalogTextMatchJoin(filter CatalogFilter, asset, revision, library string) string {
	references := scalarReferences(1, 2, 0, 0, 0, asset, revision, library)
	references.TextArgument = 3
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{TextTerms: filter.TextTerms}, references)
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_text_filter")
	}
	return compiled.TextJoin
}

// The dynamic suffix preserves the historical album/tag positions.
func catalogTextArgument(filter CatalogFilter, first int) int {
	if filter.HasAlbumPredicate() {
		first++
	}
	if filter.HasTagPredicates() {
		first += 2
	}
	return first
}

func catalogAnalysisTagMatchCTE(filter CatalogFilter, userArgument, libraryArgument, firstArgument int) string {
	references := scalarReferences(userArgument, libraryArgument, 0, 0, 0, "asset", "revision", "library")
	references.AnalysisExactTagArgument, references.AnalysisBranchTagArgument = firstArgument, firstArgument+1
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{AnalysisTagNodeIDs: filter.AnalysisTagNodeIDs, AnalysisTagBranchNodeIDs: filter.AnalysisTagBranchNodeIDs}, references)
	if err != nil {
		return ""
	}
	return compiled.AnalysisTagCTE
}
func catalogAnalysisTagMatchJoin(filter CatalogFilter, asset, revision, library string) string {
	references := scalarReferences(1, 2, 0, 0, 0, asset, revision, library)
	references.AnalysisExactTagArgument, references.AnalysisBranchTagArgument = 3, 4
	compiled, err := catalogpredicate.CompileFilter(CatalogFilter{AnalysisTagNodeIDs: filter.AnalysisTagNodeIDs, AnalysisTagBranchNodeIDs: filter.AnalysisTagBranchNodeIDs}, references)
	if err != nil {
		return catalogImpossibleFilterJoin("catalog_invalid_analysis_tag_filter")
	}
	return compiled.AnalysisTagJoin
}
func catalogAnalysisTagArgument(filter CatalogFilter, first int) int {
	first = catalogTextArgument(filter, first)
	if filter.HasTextPredicates() {
		first++
	}
	return first
}
