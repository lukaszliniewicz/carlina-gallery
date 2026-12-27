-- The tags that a photo has now, one row for each. Lists and filters read this
-- table alone. internal/phototags writes it.
CREATE TABLE carlina.photo_tags (
    asset_id uuid NOT NULL REFERENCES carlina.assets (asset_id) ON DELETE CASCADE,
    tag_id uuid NOT NULL,
    origin text NOT NULL CHECK (origin IN ('person', 'file', 'ai')),
    PRIMARY KEY (asset_id, tag_id)
);
CREATE INDEX photo_tags_tag ON carlina.photo_tags (tag_id, asset_id);

-- Every tag of the present taxonomies with the tags above it.
CREATE VIEW carlina.active_tags AS
WITH RECURSIVE tag AS (
    SELECT node.library_id, node.taxonomy_version_id, node.node_id, node.label, stable.node_key AS facet, ARRAY[]::uuid[] AS ancestors, node.deprecated
    FROM carlina.taxonomy_states AS state
    JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id = state.active_taxonomy_version_id AND node.library_id = state.library_id
    JOIN carlina.taxonomy_stable_nodes AS stable ON stable.node_id = node.node_id AND stable.library_id = node.library_id
    WHERE node.parent_node_id IS NULL
    UNION ALL
    SELECT node.library_id, node.taxonomy_version_id, node.node_id, node.label, parent.facet, parent.ancestors || parent.node_id, node.deprecated
    FROM tag AS parent
    JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id = parent.taxonomy_version_id AND node.parent_node_id = parent.node_id
)
SELECT library_id, node_id, label, facet, ancestors, deprecated FROM tag;

-- What the table has to say, worked out from its sources. A tag of a person
-- counts before the same tag of an AI service, and a tag that a person has removed
-- from the photo does not count, nor what is below it. A person who says what
-- kind of picture it is has the last word on that.
CREATE VIEW carlina.photo_tags_now AS
WITH removed AS NOT MATERIALIZED (
    SELECT review.asset_id, entry.snapshot -> 'blocked_node_ids' AS tags
    FROM carlina.analysis_review_states AS review
    JOIN carlina.analysis_review_revisions AS entry ON entry.review_revision_id = review.head_id
)
SELECT DISTINCT ON (asset_id, tag_id) asset_id, tag_id, origin
FROM (
    SELECT state.asset_id, member.node_id AS tag_id, 'person' AS origin, 1 AS rank
    FROM carlina.user_tag_states AS state
    JOIN carlina.user_tag_revision_members AS member ON member.user_tag_revision_id = state.active_user_tag_revision_id
    UNION ALL
    SELECT asset.asset_id, tag.node_id, 'ai', 2
    FROM carlina.assets AS asset
    JOIN carlina.asset_analysis_projections AS seen ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id
    JOIN carlina.active_tags AS tag ON tag.library_id = asset.library_id AND tag.node_id = ANY(seen.model_tag_node_ids)
    WHERE NOT EXISTS (
        SELECT FROM removed
        WHERE removed.asset_id = asset.asset_id AND removed.tags ?| (tag.ancestors || tag.node_id)::text[]
    ) AND NOT (tag.facet = 'media' AND EXISTS (
        SELECT FROM carlina.user_tag_states AS state
        JOIN carlina.user_tag_revision_members AS member ON member.user_tag_revision_id = state.active_user_tag_revision_id
        JOIN carlina.active_tags AS chosen ON chosen.library_id = state.library_id AND chosen.node_id = member.node_id
        WHERE state.asset_id = asset.asset_id AND chosen.facet = 'media'
    ))
) AS source
ORDER BY asset_id, tag_id, rank;
INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now;

DROP FUNCTION carlina.gallery_effective_analysis_tags(uuid, uuid[], uuid, text), carlina.gallery_effective_analysis_tags(uuid, uuid[], uuid, text, uuid[]);
CREATE FUNCTION carlina.gallery_effective_analysis_tags(
    p_user_id uuid, p_library_ids uuid[], p_asset_id uuid DEFAULT NULL, p_pattern text DEFAULT NULL, p_node_ids uuid[] DEFAULT NULL
) RETURNS TABLE (asset_id uuid, revision_id uuid, library_id uuid, node_id uuid, label text, facet text, ancestors uuid[], source text, deprecated boolean) LANGUAGE sql STABLE AS $$
    WITH RECURSIVE libraries AS MATERIALIZED (
        SELECT member.library_id
        FROM carlina.users AS person
        JOIN carlina.library_memberships AS member ON member.user_id = person.user_id AND member.state = 'active'
        WHERE person.user_id = p_user_id AND person.state = 'active'
          AND (cardinality(p_library_ids) = 0 OR member.library_id = ANY(p_library_ids))
    ), given AS MATERIALIZED (
        SELECT node.*
        FROM carlina.active_tags AS node JOIN libraries USING (library_id)
        WHERE (p_node_ids IS NULL OR node.node_id = ANY(p_node_ids))
          AND (p_pattern IS NULL OR lower(node.label) LIKE p_pattern ESCAPE E'\\')
    )
    SELECT asset.asset_id, asset.current_revision_id, asset.library_id, given.node_id, given.label, given.facet, given.ancestors,
        CASE tag.origin WHEN 'person' THEN 'user' WHEN 'ai' THEN 'model' ELSE tag.origin END, given.deprecated
    FROM given
    JOIN carlina.photo_tags AS tag ON tag.tag_id = given.node_id
    JOIN carlina.assets AS asset ON asset.asset_id = tag.asset_id AND asset.library_id = given.library_id AND asset.state = 'active'
    JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
    WHERE p_asset_id IS NULL OR tag.asset_id = p_asset_id
$$;
