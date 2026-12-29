-- What AI services have seen in photos, with one row for each detail and for each
-- entry of the queue that has asked for it. One of the rows is shown. The others
-- were shown before, and come back when an entry is taken back with its results.
-- What people have corrected is in analysis_review_revisions and always wins.
CREATE TABLE carlina.photo_descriptions (
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    detail text NOT NULL CHECK (detail IN ('tags', 'caption', 'text', 'landmarks')),
    -- Results from before the queue have no entry.
    entry_id uuid,
    shown boolean NOT NULL,
    -- Landmarks have a line each. An empty text means that there is nothing of this
    -- kind in the photo.
    text text NOT NULL DEFAULT '',
    tag_ids uuid[] NOT NULL DEFAULT '{}',
    -- proposed are tags that the library does not have.
    proposed text[] NOT NULL DEFAULT '{}',
    model text NOT NULL,
    made_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (asset_id, detail, entry_id),
    FOREIGN KEY (asset_id, revision_id) REFERENCES carlina.asset_revisions (asset_id, revision_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX photo_descriptions_shown ON carlina.photo_descriptions (asset_id, detail) WHERE shown;

-- Search looks for words that belong together also across the end of a line.
CREATE FUNCTION carlina.searchable(text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE
    RETURN lower(regexp_replace($1, '\s+', ' ', 'g'));
CREATE INDEX photo_descriptions_text ON carlina.photo_descriptions USING gin (carlina.searchable(text) gin_trgm_ops) WHERE shown;

INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, text, tag_ids, proposed, model, made_at)
SELECT head.asset_id, head.revision_id, CASE head.component WHEN 'ocr' THEN 'text' ELSE head.component END, TRUE,
    CASE WHEN head.component = 'landmarks'
        THEN COALESCE((SELECT string_agg(seen ->> 'name', E'\n' ORDER BY place)
            FROM jsonb_array_elements(NULLIF(answer.data -> 'candidates', 'null')) WITH ORDINALITY AS each (seen, place)), '')
        ELSE COALESCE(answer.data ->> 'text', '') END,
    ARRAY(SELECT (tag ->> 'node_id')::uuid FROM jsonb_array_elements(NULLIF(answer.data -> 'assertions', 'null')) AS tag),
    ARRAY(SELECT tag ->> 'label' FROM jsonb_array_elements(NULLIF(answer.data -> 'proposals', 'null')) AS tag),
    run.definition ->> 'model', submission.created_at
FROM carlina.analysis_asset_component_heads AS head
JOIN carlina.assets AS asset ON asset.asset_id = head.asset_id AND asset.current_revision_id = head.revision_id
JOIN carlina.analysis_component_results AS result ON result.item_id = head.item_id AND result.component = head.component
JOIN carlina.analysis_submissions AS submission ON submission.submission_id = result.submission_id
JOIN carlina.analysis_runs AS run ON run.run_id = result.run_id
CROSS JOIN LATERAL (SELECT result.result -> 'data' AS data) AS answer
WHERE result.result ->> 'status' = 'ok';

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
    JOIN carlina.photo_descriptions AS seen
      ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id AND seen.detail = 'tags' AND seen.shown
    JOIN carlina.active_tags AS tag ON tag.library_id = asset.library_id AND tag.node_id = ANY(seen.tag_ids)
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
