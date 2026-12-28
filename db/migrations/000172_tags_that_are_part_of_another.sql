-- A tag can say what it is for, and it can become a part of another one. Then it is
-- below that one, out of sight, and goes by its name. Photos and the results of models
-- keep the tag that they have, so this can be taken back.
ALTER TABLE carlina.taxonomy_version_nodes
    ADD COLUMN description text NOT NULL DEFAULT '' CHECK (description = btrim(description) AND length(description) <= 200),
    ADD COLUMN merged boolean NOT NULL DEFAULT FALSE CHECK (NOT merged OR (deprecated AND parent_node_id IS NOT NULL));

ALTER TABLE carlina.taxonomy_versions
    DROP CONSTRAINT taxonomy_versions_operation_value,
    ADD CONSTRAINT taxonomy_versions_operation_value CHECK (
        operation IN ('seed', 'create', 'rename', 'describe', 'move', 'merge', 'deprecate', 'reactivate', 'restore', 'undo'));

-- counts_as is the tag itself, or the one that it is a part of. Then own_name has the
-- name that it had before.
CREATE OR REPLACE VIEW carlina.active_tags AS
WITH RECURSIVE tag AS (
    SELECT node.library_id, node.taxonomy_version_id, node.node_id, node.label, stable.node_key AS facet, ARRAY[]::uuid[] AS ancestors, node.deprecated,
        node.description, node.node_id AS counts_as, NULL::text AS own_name
    FROM carlina.taxonomy_states AS state
    JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id = state.active_taxonomy_version_id AND node.library_id = state.library_id
    JOIN carlina.taxonomy_stable_nodes AS stable ON stable.node_id = node.node_id AND stable.library_id = node.library_id
    WHERE node.parent_node_id IS NULL
    UNION ALL
    SELECT node.library_id, node.taxonomy_version_id, node.node_id, CASE WHEN node.merged THEN parent.label ELSE node.label END, parent.facet,
        parent.ancestors || parent.node_id, node.deprecated, node.description,
        CASE WHEN node.merged THEN parent.counts_as ELSE node.node_id END, CASE WHEN node.merged THEN node.label END
    FROM tag AS parent
    JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id = parent.taxonomy_version_id AND node.parent_node_id = parent.node_id
)
SELECT library_id, node_id, label, facet, ancestors, deprecated, description, counts_as, own_name FROM tag;
