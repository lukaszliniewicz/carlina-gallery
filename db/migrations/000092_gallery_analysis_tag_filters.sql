-- Node preselection shares the canonical current effective-tag relation.
CREATE FUNCTION carlina.gallery_effective_analysis_tags(p_user_id uuid,p_library_ids uuid[],p_asset_id uuid,p_pattern text,p_node_ids uuid[])
RETURNS TABLE(asset_id uuid,revision_id uuid,library_id uuid,node_id uuid,label text,facet text,ancestors uuid[],source text,deprecated boolean)
LANGUAGE sql STABLE AS $$
 WITH RECURSIVE libraries AS MATERIALIZED (
  SELECT m.library_id FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.state='active'
  WHERE u.user_id=p_user_id AND u.state='active' AND (cardinality(p_library_ids)=0 OR m.library_id=ANY(p_library_ids))
 ), tree AS (
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,s.node_key AS facet,ARRAY[]::uuid[] AS ancestors,n.deprecated
  FROM libraries l JOIN carlina.taxonomy_states t ON t.library_id=l.library_id
  JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=t.active_taxonomy_version_id AND n.library_id=t.library_id
  JOIN carlina.taxonomy_stable_nodes s ON s.node_id=n.node_id AND s.library_id=n.library_id WHERE n.parent_node_id IS NULL
  UNION ALL
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,parent.facet,parent.ancestors||parent.node_id,n.deprecated
  FROM tree parent JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=parent.taxonomy_version_id AND n.library_id=parent.library_id AND n.parent_node_id=parent.node_id
 ), matching_nodes AS MATERIALIZED (
  SELECT * FROM tree WHERE (p_node_ids IS NULL OR tree.node_id=ANY(p_node_ids)) AND (p_pattern IS NULL OR lower(tree.label) LIKE p_pattern ESCAPE E'\\')
 ), matching_ids AS MATERIALIZED (
  SELECT library_id,array_agg(node_id) ids FROM matching_nodes GROUP BY library_id
 ), current_user_tags AS MATERIALIZED (
  SELECT a.asset_id,a.current_revision_id AS revision_id,a.library_id,m.node_id
  FROM matching_nodes n JOIN carlina.user_tag_revision_members m ON m.node_id=n.node_id AND m.library_id=n.library_id
  JOIN carlina.user_tag_states s ON s.asset_id=m.asset_id AND s.revision_id=m.revision_id AND s.library_id=m.library_id AND s.active_user_tag_revision_id=m.user_tag_revision_id
  JOIN carlina.assets a ON a.asset_id=s.asset_id AND a.library_id=s.library_id AND a.current_revision_id=s.revision_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  WHERE p_asset_id IS NULL OR a.asset_id=p_asset_id
 ), current_model AS MATERIALIZED (
  SELECT p.asset_id,p.revision_id,p.library_id,p.model_tag_node_ids,
   ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(review.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb))::uuid) blocked
  FROM matching_ids n JOIN carlina.asset_analysis_projections p ON p.library_id=n.library_id AND p.model_tag_node_ids && n.ids
  JOIN carlina.assets a ON a.asset_id=p.asset_id AND a.library_id=p.library_id AND a.current_revision_id=p.revision_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  LEFT JOIN carlina.analysis_review_states rs ON rs.asset_id=p.asset_id AND rs.revision_id=p.revision_id AND rs.library_id=p.library_id
  LEFT JOIN carlina.analysis_review_revisions review ON review.review_revision_id=rs.head_id
  WHERE (p_asset_id IS NULL OR p.asset_id=p_asset_id) AND carlina.analysis_projection_current(p)
 ), assertions AS (
  SELECT u.asset_id,u.revision_id,u.library_id,u.node_id,'user'::text AS source FROM current_user_tags u
  UNION ALL
  SELECT p.asset_id,p.revision_id,p.library_id,n.node_id,'model'::text
  FROM current_model p JOIN matching_nodes n ON n.library_id=p.library_id AND n.node_id=ANY(p.model_tag_node_ids)
  WHERE NOT (n.node_id=ANY(p.blocked) OR n.ancestors && p.blocked)
   AND (n.facet<>'media' OR NOT EXISTS(
    SELECT 1 FROM carlina.user_tag_states s JOIN carlina.user_tag_revision_members m ON m.user_tag_revision_id=s.active_user_tag_revision_id AND m.asset_id=s.asset_id AND m.revision_id=s.revision_id AND m.library_id=s.library_id
    JOIN tree human_node ON human_node.node_id=m.node_id AND human_node.library_id=m.library_id AND human_node.facet='media'
    WHERE s.asset_id=p.asset_id AND s.revision_id=p.revision_id AND s.library_id=p.library_id))
 )
 SELECT DISTINCT ON (a.asset_id,a.revision_id,a.node_id) a.asset_id,a.revision_id,a.library_id,n.node_id,n.label,n.facet,n.ancestors,a.source,n.deprecated
 FROM assertions a JOIN matching_nodes n ON n.node_id=a.node_id AND n.library_id=a.library_id
 ORDER BY a.asset_id,a.revision_id,a.node_id,a.source DESC
$$;

CREATE OR REPLACE FUNCTION carlina.gallery_effective_analysis_tags(p_user_id uuid,p_library_ids uuid[],p_asset_id uuid DEFAULT NULL,p_pattern text DEFAULT NULL)
RETURNS TABLE(asset_id uuid,revision_id uuid,library_id uuid,node_id uuid,label text,facet text,ancestors uuid[],source text,deprecated boolean)
LANGUAGE sql STABLE AS $$
 SELECT * FROM carlina.gallery_effective_analysis_tags(p_user_id,p_library_ids,p_asset_id,p_pattern,NULL::uuid[])
$$;
