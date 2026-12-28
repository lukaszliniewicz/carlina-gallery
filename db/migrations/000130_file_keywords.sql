-- Keywords and stars that somebody gave a photo in another program. Both belong
-- to a version of the file. They are never copied to the tags and ratings of
-- people, so a new version of the file changes only what the file says.

-- One keyword of a library. Every part of a path is a keyword too, so that
-- "Places" finds what has "Places, Berlin". The ID is made from the library and
-- the path in lower case.
CREATE TABLE carlina.file_keywords (
    keyword_id uuid PRIMARY KEY,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    path text[] NOT NULL CHECK (cardinality(path) BETWEEN 1 AND 8),
    ancestors uuid[] NOT NULL CHECK (cardinality(ancestors) = cardinality(path) - 1),
    UNIQUE (library_id, keyword_id)
);
CREATE INDEX file_keywords_ancestors ON carlina.file_keywords USING gin (ancestors);
CREATE TABLE carlina.revision_keywords (
    revision_id uuid NOT NULL,
    keyword_id uuid NOT NULL,
    library_id uuid NOT NULL,
    PRIMARY KEY (revision_id, keyword_id),
    FOREIGN KEY (revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id),
    FOREIGN KEY (library_id, keyword_id) REFERENCES carlina.file_keywords (library_id, keyword_id)
);
CREATE INDEX revision_keywords_keyword ON carlina.revision_keywords (keyword_id, revision_id);

-- Keywords are tags too. Those of the present version of the file count, without
-- the ones that a person has removed from the photo.
CREATE OR REPLACE VIEW carlina.photo_tags_now AS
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
    UNION ALL
    SELECT asset.asset_id, given.keyword_id, 'file', 3
    FROM carlina.assets AS asset
    JOIN carlina.revision_keywords AS given ON given.revision_id = asset.current_revision_id
    WHERE NOT EXISTS (
        SELECT FROM removed WHERE removed.asset_id = asset.asset_id AND removed.tags ? given.keyword_id::text
    )
) AS source
ORDER BY asset_id, tag_id, rank;

-- The stars in the file count until a person rates the photo for the library, or
-- takes its rating away. No stars are no rating.
CREATE VIEW carlina.photo_file_ratings AS
SELECT asset.asset_id, asset.library_id, details.rating
FROM carlina.photo_details AS details
JOIN carlina.assets AS asset ON asset.current_revision_id = details.revision_id
WHERE details.rating <> 0 AND NOT EXISTS (
    SELECT FROM carlina.library_asset_preference_revisions AS person
    WHERE person.asset_id = asset.asset_id AND (person.rating IS NOT NULL OR person.operation = 'clear')
);
CREATE INDEX photo_details_rating ON carlina.photo_details (library_id, rating) WHERE rating > 0;

-- A person removes a keyword of the file as they remove a tag of an AI service.
CREATE OR REPLACE FUNCTION carlina.guard_analysis_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=NEW.library_id
 WHERE s.session_id=NEW.session_id AND u.user_id=NEW.user_id AND u.state='active' AND s.auth_revision=u.auth_revision AND s.revoked_at IS NULL
 AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND m.state='active' AND m.role IN ('owner','manager','contributor'))
 OR NOT carlina.analysis_current_asset_visible(NEW.asset_id,NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.assets WHERE asset_id=NEW.asset_id AND current_revision_id=NEW.revision_id AND library_id=NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.analysis_review_states WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id AND generation=NEW.generation-1)
 OR NEW.snapshot->>'asset_id' IS DISTINCT FROM NEW.asset_id::text OR NEW.snapshot->>'revision_id' IS DISTINCT FROM NEW.revision_id::text
 OR (NEW.snapshot->>'expected_generation')::bigint IS DISTINCT FROM NEW.generation-1
 OR NEW.snapshot->>'request_key' IS DISTINCT FROM NEW.request_key
 OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(NEW.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb)) id WHERE NOT EXISTS(SELECT 1 FROM carlina.taxonomy_stable_nodes n WHERE n.library_id=NEW.library_id AND n.node_id=id::uuid)
  AND NOT EXISTS(SELECT 1 FROM carlina.file_keywords k WHERE k.library_id=NEW.library_id AND k.keyword_id=id::uuid))
 THEN RAISE EXCEPTION 'analysis human review requires current contributor and CAS authority' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;

DROP FUNCTION carlina.gallery_effective_analysis_tags(uuid, uuid[], uuid, text, uuid[]);
CREATE FUNCTION carlina.gallery_effective_analysis_tags(
    p_user_id uuid, p_library_ids uuid[], p_asset_id uuid DEFAULT NULL, p_pattern text DEFAULT NULL, p_node_ids uuid[] DEFAULT NULL
) RETURNS TABLE (asset_id uuid, revision_id uuid, library_id uuid, node_id uuid, label text, facet text, ancestors uuid[], source text, deprecated boolean, path text[]) LANGUAGE sql STABLE AS $$
    WITH RECURSIVE libraries AS MATERIALIZED (
        SELECT member.library_id
        FROM carlina.users AS person
        JOIN carlina.library_memberships AS member ON member.user_id = person.user_id AND member.state = 'active'
        WHERE person.user_id = p_user_id AND person.state = 'active'
          AND (cardinality(p_library_ids) = 0 OR member.library_id = ANY(p_library_ids))
    ), given AS MATERIALIZED (
        SELECT node.*, NULL::text[] AS path
        FROM carlina.active_tags AS node JOIN libraries USING (library_id)
        WHERE (p_node_ids IS NULL OR node.node_id = ANY(p_node_ids))
          AND (p_pattern IS NULL OR lower(node.label) LIKE p_pattern ESCAPE E'\\')
        UNION ALL
        SELECT keyword.library_id, keyword.keyword_id, keyword.path[cardinality(keyword.path)], 'keywords', keyword.ancestors, false, keyword.path
        FROM carlina.file_keywords AS keyword JOIN libraries USING (library_id)
        WHERE (p_node_ids IS NULL OR keyword.keyword_id = ANY(p_node_ids))
          AND (p_pattern IS NULL OR lower(array_to_string(keyword.path, ' ')) LIKE p_pattern ESCAPE E'\\')
    )
    SELECT asset.asset_id, asset.current_revision_id, asset.library_id, given.node_id, given.label, given.facet, given.ancestors,
        CASE tag.origin WHEN 'person' THEN 'user' WHEN 'ai' THEN 'model' ELSE tag.origin END, given.deprecated, given.path
    FROM given
    JOIN carlina.photo_tags AS tag ON tag.tag_id = given.node_id
    JOIN carlina.assets AS asset ON asset.asset_id = tag.asset_id AND asset.library_id = given.library_id AND asset.state = 'active'
    JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
    WHERE p_asset_id IS NULL OR tag.asset_id = p_asset_id
$$;
