-- What people say about a photo in place of a model or the file, with one row for
-- each photo. It belongs to the photo and not to a version of its file.
-- internal/photochanges writes it.
CREATE TABLE carlina.photo_corrections (
    asset_id uuid PRIMARY KEY REFERENCES carlina.assets (asset_id) ON DELETE CASCADE,
    -- Without a value, the model or the file is right. An empty text means that there
    -- is nothing of this kind in the photo. Landmarks have a line each.
    caption text,
    text text,
    landmarks text,
    -- Tags that a model or the file gives the photo, and that somebody has removed.
    hidden_tags uuid[] NOT NULL DEFAULT '{}',
    changed_at timestamptz NOT NULL DEFAULT now(),
    changed_by uuid NOT NULL REFERENCES carlina.users (user_id),
    -- For the search.
    words text NOT NULL GENERATED ALWAYS AS (carlina.searchable(
        COALESCE(caption, '') || E'\n' || COALESCE(text, '') || E'\n' || COALESCE(landmarks, ''))) STORED
);

-- Somebody who has hidden some landmarks has now given the list without them.
INSERT INTO carlina.photo_corrections (asset_id, caption, text, landmarks, hidden_tags, changed_at, changed_by)
SELECT state.asset_id, normalize(entry.snapshot ->> 'caption_override', NFC), normalize(entry.snapshot ->> 'text_override', NFC),
    CASE jsonb_typeof(entry.snapshot -> 'landmark_override') WHEN 'array' THEN (
        SELECT COALESCE(string_agg(name, E'\n' ORDER BY place), '')
        FROM jsonb_array_elements_text(entry.snapshot -> 'landmark_override') WITH ORDINALITY AS given (name, place)
    ) ELSE (
        SELECT COALESCE(string_agg(name, E'\n' ORDER BY place) FILTER (WHERE NOT hidden), '')
        FROM carlina.photo_descriptions AS seen
        CROSS JOIN LATERAL string_to_table(seen.text, E'\n') WITH ORDINALITY AS each (name, place)
        CROSS JOIN LATERAL (SELECT COALESCE(lower(entry.snapshot ->> 'blocked_landmark_names')::jsonb ? lower(name), FALSE) AS hidden) AS said
        WHERE seen.asset_id = state.asset_id AND seen.detail = 'landmarks' AND seen.shown HAVING bool_or(hidden)
    ) END,
    ARRAY(SELECT id::uuid FROM jsonb_array_elements_text(NULLIF(entry.snapshot -> 'blocked_node_ids', 'null')) AS id),
    entry.created_at, entry.user_id
FROM carlina.analysis_review_states AS state
JOIN carlina.analysis_review_revisions AS entry ON entry.review_revision_id = state.head_id;

-- The details, as models call them, in which people have the last word.
CREATE VIEW carlina.corrected_details AS
SELECT asset_id, said.detail
FROM carlina.photo_corrections
CROSS JOIN LATERAL (VALUES ('caption', caption), ('text', text), ('landmarks', landmarks)) AS said (detail, value)
WHERE said.value IS NOT NULL;

CREATE OR REPLACE VIEW carlina.known_details AS
SELECT asset_id, revision_id, detail, made_at FROM carlina.photo_descriptions WHERE shown
UNION ALL
SELECT asset_id, asset.current_revision_id, corrected.detail, 'infinity'
FROM carlina.corrected_details AS corrected JOIN carlina.assets AS asset USING (asset_id);

CREATE OR REPLACE VIEW carlina.photo_tags_now AS
SELECT DISTINCT ON (asset_id, tag_id) asset_id, tag_id, origin
FROM (
    SELECT state.asset_id, member.node_id AS tag_id, 'person' AS origin, 1 AS rank
    FROM carlina.user_tag_states AS state
    JOIN carlina.user_tag_revision_members AS member ON member.user_tag_revision_id = state.active_user_tag_revision_id
    UNION ALL
    SELECT asset.asset_id, tag.node_id, 'ai', 2
    FROM carlina.assets AS asset
    JOIN carlina.photo_descriptions AS seen
      ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id AND seen.detail = 'tags' AND seen.shown
    JOIN carlina.active_tags AS tag ON tag.library_id = asset.library_id AND tag.node_id = ANY(seen.tag_ids)
    WHERE NOT EXISTS (
        SELECT FROM carlina.photo_corrections AS correction
        WHERE correction.asset_id = asset.asset_id AND correction.hidden_tags && (tag.ancestors || tag.node_id)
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
        SELECT FROM carlina.photo_corrections AS correction
        WHERE correction.asset_id = asset.asset_id AND given.keyword_id = ANY(correction.hidden_tags)
    )
) AS source
ORDER BY asset_id, tag_id, rank;

-- The old chain of versions, and the summaries that were made from it.
DROP TABLE carlina.analysis_review_states, carlina.analysis_review_revisions;
DROP FUNCTION carlina.guard_analysis_review();
DROP FUNCTION carlina.gallery_effective_analysis_tags(uuid, uuid[], uuid, text, uuid[]);
DROP FUNCTION carlina.analysis_projection_current(carlina.asset_analysis_projections);
DROP TABLE carlina.asset_analysis_projections, carlina.library_analysis_projection_epochs;
DROP FUNCTION carlina.guard_asset_analysis_projection(), carlina.guard_analysis_projection_epoch(), carlina.bump_analysis_projection_epoch();
