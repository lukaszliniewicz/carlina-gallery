package catalogpredicate

import "fmt"

// analysisTagCTE finds the photos with the given tags of AI services.
func analysisTagCTE(userArgument, libraryArgument, exactArgument, branchArgument int) string {
	return fmt.Sprintf(`
analysis_tag_filter_scope AS MATERIALIZED (
	SELECT membership.library_id
	FROM carlina.library_memberships AS membership
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id=membership.user_id AND gallery_user.state='active'
	WHERE membership.user_id=$%[1]d::uuid AND membership.state='active'
	  AND (cardinality($%[2]d::text[])=0 OR membership.library_id::text=ANY($%[2]d::text[]))
),
analysis_tag_filter_predicates AS MATERIALIZED (
	SELECT node_id::uuid, 'exact'::text AS match_kind, ordinal
	FROM unnest($%[3]d::text[]) WITH ORDINALITY AS exact_node(node_id,ordinal)
	UNION ALL
	SELECT node_id::uuid, 'branch'::text, ordinal+cardinality($%[3]d::text[])
	FROM unnest($%[4]d::text[]) WITH ORDINALITY AS branch_node(node_id,ordinal)
),
analysis_tag_filter_tags AS MATERIALIZED (
	SELECT predicate.ordinal, predicate.node_id AS tag_id
	FROM analysis_tag_filter_predicates AS predicate
	UNION
	SELECT predicate.ordinal, below.node_id
	FROM analysis_tag_filter_predicates AS predicate
	JOIN carlina.active_tags AS below ON predicate.match_kind='branch' AND predicate.node_id=ANY(below.ancestors)
),
analysis_tag_predicate_matches AS (
	SELECT tag.asset_id,asset.current_revision_id AS revision_id,asset.library_id,wanted.ordinal
	FROM analysis_tag_filter_tags AS wanted
	JOIN carlina.photo_tags AS tag ON tag.tag_id=wanted.tag_id AND tag.origin='ai'
	JOIN carlina.assets AS asset ON asset.asset_id=tag.asset_id
	JOIN analysis_tag_filter_scope AS scope ON scope.library_id=asset.library_id
),
current_analysis_tag_matches AS MATERIALIZED (
	SELECT asset_id,revision_id,library_id FROM analysis_tag_predicate_matches
	GROUP BY asset_id,revision_id,library_id
	HAVING count(DISTINCT ordinal)=cardinality($%[3]d::text[])+cardinality($%[4]d::text[])
)`, userArgument, libraryArgument, exactArgument, branchArgument)
}

func analysisTagJoin(asset, revision, library string) string {
	return fmt.Sprintf(`
	JOIN current_analysis_tag_matches AS analysis_tag_match
	  ON analysis_tag_match.asset_id=%s
	 AND analysis_tag_match.revision_id=%s
	 AND analysis_tag_match.library_id=%s`, asset, revision, library)
}
