package catalogpredicate

import (
	"fmt"
	"strings"
)

// FilterSQLReferences are trusted SQL identifiers and explicit placeholder
// positions supplied by the server query builder. No predicate value becomes
// SQL syntax. A non-zero position is required for every active filter lane.
type FilterSQLReferences struct {
	Filename, Capture, Asset, Revision, Library         string
	UserArgument, LibraryArgument                       int
	FilenameArguments                                   [MaxTerms]int
	CaptureAfterArgument, CaptureBeforeArgument         int
	AlbumArgument, ExactTagArgument, BranchTagArgument  int
	TextArgument                                        int
	AnalysisExactTagArgument, AnalysisBranchTagArgument int
}

// CompiledFilterSQL contains every fragment needed by an active scalar lane.
// CTEs and joins remain individually composable to preserve callers' existing
// WITH layout; Predicate covers filename and capture leaves; DynamicArguments
// is album, human exact/branch arrays, text patterns, then model exact/branch arrays.
type CompiledFilterSQL struct {
	PreferenceCTE, LibraryPreferenceCTE, TagCTE, AlbumCTE, TextCTE      string
	PreferenceJoin, LibraryPreferenceJoin, TagJoin, AlbumJoin, TextJoin string
	Predicate                                                           string
	Arguments                                                           []BoundArgument
	DynamicArguments                                                    []any
	AnalysisTagCTE, AnalysisTagJoin                                     string
}

// BoundArgument records the exact server-owned placeholder position for each
// active scalar value. It lets a new caller bind every predicate lane without
// reconstructing value order from SQL text.
type BoundArgument struct {
	Position int
	Value    any
}

func CompileFilter(filter Filter, references FilterSQLReferences) (CompiledFilterSQL, error) {
	normalized, err := NormalizeFilter(filter)
	if err != nil {
		return CompiledFilterSQL{}, err
	}
	compiled := CompiledFilterSQL{}
	if err := validateFilterSQLReferences(normalized, references); err != nil {
		return CompiledFilterSQL{}, err
	}
	if normalized.HasPrivatePreferencePredicates() {
		compiled.PreferenceCTE = preferenceCTE(normalized, references.UserArgument, references.LibraryArgument)
		compiled.PreferenceJoin = preferenceJoin(references.Asset, references.Library)
	}
	if normalized.HasLibraryPreferencePredicates() {
		compiled.LibraryPreferenceCTE = libraryPreferenceCTE(normalized, references.UserArgument, references.LibraryArgument)
		compiled.LibraryPreferenceJoin = libraryPreferenceJoin(references.Asset, references.Library)
	}
	if normalized.HasTagPredicates() {
		compiled.TagCTE = tagCTE(references.UserArgument, references.LibraryArgument, references.ExactTagArgument, references.BranchTagArgument)
		compiled.TagJoin = tagJoin(references.Asset, references.Library)
	}
	if normalized.HasAlbumPredicate() {
		compiled.AlbumCTE = albumCTE(references.UserArgument, references.LibraryArgument, references.AlbumArgument)
		compiled.AlbumJoin = albumJoin(references.Asset, references.Library)
	}
	if normalized.HasTextPredicates() {
		compiled.TextCTE = textCTE(references.UserArgument, references.LibraryArgument, references.TextArgument)
		compiled.TextJoin = textJoin(references.Asset, references.Revision, references.Library)
	}
	if normalized.HasAnalysisTagPredicates() {
		compiled.AnalysisTagCTE = analysisTagCTE(references.UserArgument, references.LibraryArgument, references.AnalysisExactTagArgument, references.AnalysisBranchTagArgument)
		compiled.AnalysisTagJoin = analysisTagJoin(references.Asset, references.Revision, references.Library)
	}
	compiled.Predicate = scalarPredicate(normalized, references)
	compiled.Arguments = boundArguments(normalized, references)
	compiled.DynamicArguments = dynamicArguments(normalized)
	return compiled, nil
}

func boundArguments(filter Filter, references FilterSQLReferences) []BoundArgument {
	arguments := make([]BoundArgument, 0, len(filter.FilenameTerms)+5)
	patterns := FilenameLikePatterns(filter)
	for index := range filter.FilenameTerms {
		arguments = append(arguments, BoundArgument{Position: references.FilenameArguments[index], Value: patterns[index]})
	}
	if filter.CaptureAfter != nil {
		arguments = append(arguments, BoundArgument{Position: references.CaptureAfterArgument, Value: nullableTime(filter.CaptureAfter)})
	}
	if filter.CaptureBefore != nil {
		arguments = append(arguments, BoundArgument{Position: references.CaptureBeforeArgument, Value: nullableTime(filter.CaptureBefore)})
	}
	if filter.HasAlbumPredicate() {
		arguments = append(arguments, BoundArgument{Position: references.AlbumArgument, Value: filter.AlbumID})
	}
	if filter.HasTagPredicates() {
		arguments = append(arguments, BoundArgument{Position: references.ExactTagArgument, Value: filter.ExactTagNodeIDs}, BoundArgument{Position: references.BranchTagArgument, Value: filter.TagBranchNodeIDs})
	}
	if filter.HasTextPredicates() {
		arguments = append(arguments, BoundArgument{Position: references.TextArgument, Value: TextLikePatterns(filter)})
	}
	if filter.HasAnalysisTagPredicates() {
		arguments = append(arguments, BoundArgument{Position: references.AnalysisExactTagArgument, Value: filter.AnalysisTagNodeIDs}, BoundArgument{Position: references.AnalysisBranchTagArgument, Value: filter.AnalysisTagBranchNodeIDs})
	}
	return arguments
}

func validateFilterSQLReferences(filter Filter, references FilterSQLReferences) error {
	require := func(condition bool, name string) error {
		if !condition {
			return fmt.Errorf("catalog filter SQL %s", name)
		}
		return nil
	}
	if len(filter.FilenameTerms) > 0 {
		if err := require(references.Filename != "", "filename reference"); err != nil {
			return err
		}
		for index := range filter.FilenameTerms {
			if err := require(references.FilenameArguments[index] > 0, "filename argument"); err != nil {
				return err
			}
		}
	}
	if filter.CaptureAfter != nil {
		if err := require(references.Capture != "" && references.CaptureAfterArgument > 0, "capture-after reference"); err != nil {
			return err
		}
	}
	if filter.CaptureBefore != nil {
		if err := require(references.Capture != "" && references.CaptureBeforeArgument > 0, "capture-before reference"); err != nil {
			return err
		}
	}
	authorityActive := filter.HasPrivatePreferencePredicates() || filter.HasLibraryPreferencePredicates() || filter.HasTagPredicates() || filter.HasAlbumPredicate() || filter.HasAnalysisPredicates()
	if authorityActive {
		if err := require(references.Asset != "" && references.Library != "" && references.UserArgument > 0 && references.LibraryArgument > 0 && references.UserArgument != references.LibraryArgument, "authority references"); err != nil {
			return err
		}
	}
	if filter.HasTagPredicates() {
		if err := require(references.Revision != "" && references.ExactTagArgument > 0 && references.BranchTagArgument > 0, "tag references"); err != nil {
			return err
		}
	}
	if filter.HasAlbumPredicate() {
		if err := require(references.AlbumArgument > 0, "album argument"); err != nil {
			return err
		}
	}
	if filter.HasTextPredicates() {
		if err := require(references.Revision != "" && references.TextArgument > 0, "text references"); err != nil {
			return err
		}
	}
	if filter.HasAnalysisTagPredicates() {
		if err := require(references.Revision != "" && references.AnalysisExactTagArgument > 0 && references.AnalysisBranchTagArgument > 0, "analysis tag references"); err != nil {
			return err
		}
	}
	return validateBoundArgumentPositions(filter, references, authorityActive)
}

func validateBoundArgumentPositions(filter Filter, references FilterSQLReferences, authorityActive bool) error {
	positions := make(map[int]struct{}, len(filter.FilenameTerms)+5)
	if authorityActive {
		positions[references.UserArgument] = struct{}{}
		positions[references.LibraryArgument] = struct{}{}
	}
	check := func(position int) error {
		if _, duplicated := positions[position]; duplicated {
			return fmt.Errorf("catalog filter SQL duplicate predicate argument")
		}
		positions[position] = struct{}{}
		return nil
	}
	for index := range filter.FilenameTerms {
		if err := check(references.FilenameArguments[index]); err != nil {
			return err
		}
	}
	if filter.CaptureAfter != nil {
		if err := check(references.CaptureAfterArgument); err != nil {
			return err
		}
	}
	if filter.CaptureBefore != nil {
		if err := check(references.CaptureBeforeArgument); err != nil {
			return err
		}
	}
	if filter.HasAlbumPredicate() {
		if err := check(references.AlbumArgument); err != nil {
			return err
		}
	}
	if filter.HasTagPredicates() {
		if err := check(references.ExactTagArgument); err != nil {
			return err
		}
		if err := check(references.BranchTagArgument); err != nil {
			return err
		}
	}
	if filter.HasTextPredicates() {
		if err := check(references.TextArgument); err != nil {
			return err
		}
	}
	if filter.HasAnalysisTagPredicates() {
		if err := check(references.AnalysisExactTagArgument); err != nil {
			return err
		}
		return check(references.AnalysisBranchTagArgument)
	}
	return nil
}

func scalarPredicate(filter Filter, references FilterSQLReferences) string {
	conditions := make([]string, 0, len(filter.FilenameTerms)+2)
	for index := range filter.FilenameTerms {
		conditions = append(conditions, fmt.Sprintf("lower(normalize(%s, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\\'", references.Filename, references.FilenameArguments[index]))
	}
	if filter.CaptureAfter != nil {
		conditions = append(conditions, fmt.Sprintf("%s >= $%d::timestamptz", references.Capture, references.CaptureAfterArgument))
	}
	if filter.CaptureBefore != nil {
		conditions = append(conditions, fmt.Sprintf("%s < $%d::timestamptz", references.Capture, references.CaptureBeforeArgument))
	}
	if len(conditions) == 0 {
		return ""
	}
	return "\n\t  AND " + strings.Join(conditions, "\n\t  AND ")
}

func dynamicArguments(filter Filter) []any {
	arguments := make([]any, 0, 3)
	if filter.HasAlbumPredicate() {
		arguments = append(arguments, filter.AlbumID)
	}
	if filter.HasTagPredicates() {
		arguments = append(arguments, filter.ExactTagNodeIDs, filter.TagBranchNodeIDs)
	}
	if filter.HasTextPredicates() {
		arguments = append(arguments, TextLikePatterns(filter))
	}
	if filter.HasAnalysisTagPredicates() {
		arguments = append(arguments, filter.AnalysisTagNodeIDs, filter.AnalysisTagBranchNodeIDs)
	}
	return arguments
}

// DynamicArguments is the fixed legacy-compatible dynamic suffix: album,
// then human tag arrays, text patterns, and model tag arrays. Callers with different
// placeholder layouts should use CompileFilter's explicit positions instead.
func DynamicArguments(filter Filter) []any { return dynamicArguments(filter) }

func preferenceCTE(filter Filter, userArgument, libraryArgument int) string {
	conditions := []string{"state.scope_kind = 'user'", fmt.Sprintf("state.scope_user_id = $%d::uuid", userArgument), fmt.Sprintf("(cardinality($%d::text[]) = 0 OR state.library_id::text = ANY($%d::text[]))", libraryArgument, libraryArgument)}
	if filter.Favorite {
		conditions = append(conditions, "state.favorite")
	}
	if filter.RatingMin > 0 {
		conditions = append(conditions, fmt.Sprintf("state.rating >= %d", filter.RatingMin))
	}
	return `
current_preference_matches AS (
	SELECT state.asset_id, state.library_id
	FROM carlina.asset_preference_states AS state
	WHERE ` + strings.Join(conditions, "\n      AND ") + `
)`
}
func preferenceJoin(asset, library string) string {
	return `
	JOIN current_preference_matches AS preference_match
	  ON preference_match.asset_id = ` + asset + `
	 AND preference_match.library_id = ` + library
}

func libraryPreferenceCTE(filter Filter, userArgument, libraryArgument int) string {
	conditions := []string{fmt.Sprintf("membership.user_id = $%d::uuid", userArgument), "membership.state = 'active'", "gallery_user.state = 'active'", fmt.Sprintf("(cardinality($%d::text[]) = 0 OR state.library_id::text = ANY($%d::text[]))", libraryArgument, libraryArgument)}
	if filter.LibraryFavorite {
		conditions = append(conditions, "state.favorite")
	}
	if filter.LibraryRatingMin > 0 {
		conditions = append(conditions, fmt.Sprintf("state.rating >= %d", filter.LibraryRatingMin))
	}
	return `
current_library_preference_matches AS (
	SELECT state.asset_id, state.library_id
	FROM carlina.library_asset_preference_states AS state
	JOIN carlina.library_memberships AS membership ON membership.library_id = state.library_id
	JOIN carlina.users AS gallery_user ON gallery_user.user_id = membership.user_id
	WHERE ` + strings.Join(conditions, "\n      AND ") + `
)`
}
func libraryPreferenceJoin(asset, library string) string {
	return `
	JOIN current_library_preference_matches AS library_preference_match
	  ON library_preference_match.asset_id = ` + asset + `
	 AND library_preference_match.library_id = ` + library
}

func tagCTE(userArgument, libraryArgument, exactArgument, branchArgument int) string {
	return fmt.Sprintf(`
tag_filter_scope AS (
	SELECT membership.library_id
	FROM carlina.library_memberships AS membership
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE membership.user_id = $%d::uuid AND membership.state = 'active'
	  AND (cardinality($%d::text[]) = 0 OR membership.library_id::text = ANY($%d::text[]))
),
tag_filter_predicates AS (
	SELECT node_id::uuid, 'exact'::text AS match_kind, ordinal::bigint
	FROM unnest($%d::text[]) WITH ORDINALITY AS exact_node(node_id, ordinal)
	UNION ALL
	SELECT node_id::uuid, 'branch'::text AS match_kind,
		ordinal + cardinality($%d::text[])::bigint
	FROM unnest($%d::text[]) WITH ORDINALITY AS branch_node(node_id, ordinal)
),
tag_filter_current_taxonomy AS (
	SELECT state.library_id, state.active_taxonomy_version_id
	FROM carlina.taxonomy_states AS state
	JOIN tag_filter_scope AS scope ON scope.library_id = state.library_id
),
tag_filter_branch_nodes AS (
	SELECT taxonomy.library_id, predicate.ordinal, node.node_id
	FROM tag_filter_current_taxonomy AS taxonomy
	JOIN tag_filter_predicates AS predicate ON predicate.match_kind = 'branch'
	JOIN carlina.taxonomy_version_nodes AS node
	  ON node.taxonomy_version_id = taxonomy.active_taxonomy_version_id
	 AND node.node_id = predicate.node_id
	UNION ALL
	SELECT branch.library_id, branch.ordinal, child.node_id
	FROM tag_filter_branch_nodes AS branch
	JOIN tag_filter_current_taxonomy AS taxonomy ON taxonomy.library_id = branch.library_id
	JOIN carlina.taxonomy_version_nodes AS child
	  ON child.taxonomy_version_id = taxonomy.active_taxonomy_version_id
	 AND child.parent_node_id = branch.node_id
),
tag_predicate_matches AS (
	-- Start exact lookup at the reverse immutable-member index. The matching
	-- state join then proves that member belongs to the active current head.
	SELECT tag_state.asset_id, tag_state.library_id, predicate.ordinal
	FROM tag_filter_predicates AS predicate
	JOIN carlina.user_tag_revision_members AS member
	  ON predicate.match_kind = 'exact' AND member.node_id = predicate.node_id
	JOIN carlina.user_tag_states AS tag_state
	  ON tag_state.active_user_tag_revision_id = member.user_tag_revision_id
	 AND tag_state.asset_id = member.asset_id
	 AND tag_state.library_id = member.library_id
	JOIN tag_filter_scope AS scope ON scope.library_id = tag_state.library_id
	UNION ALL
	-- Branch lookup follows the same index from each bounded current descendant.
	SELECT tag_state.asset_id, tag_state.library_id, branch.ordinal
	FROM tag_filter_branch_nodes AS branch
	JOIN carlina.user_tag_revision_members AS member ON member.node_id = branch.node_id
	JOIN carlina.user_tag_states AS tag_state
	  ON tag_state.active_user_tag_revision_id = member.user_tag_revision_id
	 AND tag_state.asset_id = member.asset_id
	 AND tag_state.library_id = member.library_id
	JOIN tag_filter_scope AS scope ON scope.library_id = tag_state.library_id
),
current_tag_matches AS MATERIALIZED (
	SELECT asset_id, library_id
	FROM tag_predicate_matches
	GROUP BY asset_id, library_id
	HAVING count(DISTINCT ordinal) = (SELECT count(*) FROM tag_filter_predicates)
)`, userArgument, libraryArgument, libraryArgument, exactArgument, exactArgument, branchArgument)
}
func tagJoin(asset, library string) string {
	return fmt.Sprintf(`
	JOIN current_tag_matches AS tag_match
	  ON tag_match.asset_id = %s
	 AND tag_match.library_id = %s`, asset, library)
}

func albumCTE(userArgument, libraryArgument, albumArgument int) string {
	return fmt.Sprintf(`
current_album_matches AS (
	SELECT member.asset_id, member.library_id
	FROM carlina.album_states AS album
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = album.library_id
	 AND membership.user_id = $%d::uuid
	 AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	JOIN carlina.album_member_states AS member
	  ON member.album_id = album.album_id
	 AND member.library_id = album.library_id
	 AND member.included
	WHERE album.album_id = $%d::uuid
	  AND (cardinality($%d::text[]) = 0 OR album.library_id::text = ANY($%d::text[]))
)`, userArgument, albumArgument, libraryArgument, libraryArgument)
}
func albumJoin(asset, library string) string {
	return `
	JOIN current_album_matches AS album_match
	  ON album_match.asset_id = ` + asset + `
	 AND album_match.library_id = ` + library
}

// textCTE admits a set per bounded term, then requires every term ordinal.
// Only current, selected library candidates enter the matching relation; the
// enclosing catalogue still applies its complete current source authority.
func textCTE(userArgument, libraryArgument, textArgument int) string {
	return fmt.Sprintf(`
text_filter_scope AS MATERIALIZED (
	SELECT membership.library_id
	FROM carlina.library_memberships AS membership
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE membership.user_id = $%[1]d::uuid AND membership.state = 'active'
	  AND (cardinality($%[2]d::text[]) = 0 OR membership.library_id::text = ANY($%[2]d::text[]))
),
text_filter_libraries AS MATERIALIZED (
	SELECT array_agg(library_id) AS library_ids FROM text_filter_scope HAVING count(*) > 0
),
text_filter_patterns AS MATERIALIZED (
	SELECT lower(normalize(pattern, NFC)) AS pattern, ordinal
	FROM unnest($%[3]d::text[]) WITH ORDINALITY AS term(pattern, ordinal)
),
text_predicate_matches AS (
	SELECT asset.asset_id, revision.revision_id, asset.library_id, term.ordinal
	FROM text_filter_patterns AS term
	JOIN carlina.asset_revisions AS revision
	  ON lower(normalize(revision.source_filename, NFC)) LIKE term.pattern ESCAPE '\'
	JOIN carlina.assets AS asset
	  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
	 AND asset.current_revision_id = revision.revision_id AND asset.state = 'active'
	JOIN text_filter_scope AS scope ON scope.library_id = asset.library_id
	WHERE revision.state = 'ready'
	UNION ALL
	SELECT projection.asset_id, projection.revision_id, projection.library_id, term.ordinal
	FROM text_filter_patterns AS term
	JOIN carlina.asset_analysis_projections AS projection
	  ON lower(projection.search_text) LIKE term.pattern ESCAPE '\'
	JOIN text_filter_scope AS scope ON scope.library_id = projection.library_id
	JOIN carlina.assets AS asset
	  ON asset.asset_id = projection.asset_id AND asset.library_id = projection.library_id
	 AND asset.current_revision_id = projection.revision_id AND asset.state = 'active'
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = projection.revision_id AND revision.asset_id = projection.asset_id
	 AND revision.library_id = projection.library_id AND revision.state = 'ready'
	WHERE carlina.analysis_projection_current(projection)
	UNION ALL
	SELECT asset.asset_id, asset.current_revision_id, asset.library_id, term.ordinal
	FROM text_filter_patterns AS term
	JOIN carlina.analysis_review_states AS review
	  ON review.search_text <> '' AND lower(review.search_text) LIKE term.pattern ESCAPE '\'
	JOIN text_filter_scope AS scope ON scope.library_id = review.library_id
	JOIN carlina.assets AS asset
	  ON asset.asset_id = review.asset_id AND asset.library_id = review.library_id AND asset.state = 'active'
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
	UNION ALL
	SELECT tag.asset_id, tag.revision_id, tag.library_id, term.ordinal
	FROM text_filter_libraries AS scope
	CROSS JOIN text_filter_patterns AS term
	CROSS JOIN LATERAL carlina.gallery_effective_analysis_tags(
		$%[1]d::uuid, scope.library_ids, NULL::uuid, term.pattern) AS tag
),
current_text_matches AS MATERIALIZED (
	SELECT asset_id, revision_id, library_id FROM text_predicate_matches
	GROUP BY asset_id, revision_id, library_id
	HAVING count(DISTINCT ordinal) = cardinality($%[3]d::text[])
)`, userArgument, libraryArgument, textArgument)
}
func textJoin(asset, revision, library string) string {
	return fmt.Sprintf(`
	JOIN current_text_matches AS text_match
	  ON text_match.asset_id = %s
	 AND text_match.revision_id = %s
	 AND text_match.library_id = %s`, asset, revision, library)
}
