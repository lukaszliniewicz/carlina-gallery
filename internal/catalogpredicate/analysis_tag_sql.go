package catalogpredicate

import "fmt"

// analysisTagCTE expands requested current branches before selecting model
// candidates through the same effective relation as ordinary asset details.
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
analysis_tag_current_taxonomy AS MATERIALIZED (
	SELECT state.library_id,state.active_taxonomy_version_id
	FROM carlina.taxonomy_states AS state
	JOIN analysis_tag_filter_scope AS scope ON scope.library_id=state.library_id
),
analysis_tag_branch_nodes AS (
	SELECT taxonomy.library_id,predicate.ordinal,node.node_id
	FROM analysis_tag_current_taxonomy AS taxonomy
	JOIN analysis_tag_filter_predicates AS predicate ON predicate.match_kind='branch'
	JOIN carlina.taxonomy_version_nodes AS node
	  ON node.taxonomy_version_id=taxonomy.active_taxonomy_version_id
	 AND node.library_id=taxonomy.library_id AND node.node_id=predicate.node_id
	UNION ALL
	SELECT branch.library_id,branch.ordinal,child.node_id
	FROM analysis_tag_branch_nodes AS branch
	JOIN analysis_tag_current_taxonomy AS taxonomy ON taxonomy.library_id=branch.library_id
	JOIN carlina.taxonomy_version_nodes AS child
	  ON child.taxonomy_version_id=taxonomy.active_taxonomy_version_id
	 AND child.library_id=branch.library_id AND child.parent_node_id=branch.node_id
),
analysis_tag_filter_nodes AS MATERIALIZED (
	SELECT taxonomy.library_id,predicate.ordinal,node.node_id
	FROM analysis_tag_current_taxonomy AS taxonomy
	JOIN analysis_tag_filter_predicates AS predicate ON predicate.match_kind='exact'
	JOIN carlina.taxonomy_version_nodes AS node
	  ON node.taxonomy_version_id=taxonomy.active_taxonomy_version_id
	 AND node.library_id=taxonomy.library_id AND node.node_id=predicate.node_id
	UNION
	SELECT library_id,ordinal,node_id FROM analysis_tag_branch_nodes
),
analysis_tag_node_sets AS MATERIALIZED (
	SELECT library_id,array_agg(DISTINCT node_id) AS node_ids
	FROM analysis_tag_filter_nodes GROUP BY library_id
),
analysis_tag_predicate_matches AS (
	SELECT tag.asset_id,tag.revision_id,tag.library_id,node.ordinal
	FROM analysis_tag_node_sets AS scope
	CROSS JOIN LATERAL carlina.gallery_effective_analysis_tags(
		$%[1]d::uuid,ARRAY[scope.library_id],NULL::uuid,NULL::text,scope.node_ids) AS tag
	JOIN analysis_tag_filter_nodes AS node ON node.library_id=tag.library_id AND node.node_id=tag.node_id
	WHERE tag.source='model'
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
