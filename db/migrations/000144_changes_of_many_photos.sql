-- What people do to one photo or to thousands of them.

-- Every change of a favourite of the library and every move to the trash looks for
-- its own line here.
CREATE INDEX audit_events_subject ON carlina.audit_events (subject_id, event_type);

-- Somebody can know only the day, and need not know the time zone.
ALTER TABLE carlina.capture_date_correction_revisions
    ADD COLUMN day_only boolean NOT NULL DEFAULT FALSE,
    DROP CONSTRAINT capture_date_correction_revisions_shape,
    ADD CONSTRAINT capture_date_correction_revisions_shape CHECK (
        (operation = 'clear') = (captured_local IS NULL)
        AND (operation = 'restore') = (restores_revision_id IS NOT NULL)
        AND (offset_minutes IS NULL) = (resolved_at IS NULL)
        AND (operation <> 'clear' OR offset_minutes IS NULL AND NOT day_only));
ALTER TABLE carlina.listed_photos
    DROP CONSTRAINT listed_photos_taken_from_check,
    ADD CONSTRAINT listed_photos_taken_from_check
        CHECK (taken_from IN ('correction', 'corrected day', 'camera', 'name', 'day in name', 'file', 'import'));

-- A photo can have every tag of its library: also one that has others below it, and
-- one that is not offered any more, so that a change can be taken back. The tags of
-- an entry exist before the entry does, so one look at the end is enough.
DROP TRIGGER user_tag_revision_members_complete ON carlina.user_tag_revision_members;
CREATE OR REPLACE FUNCTION carlina.validate_user_tag_revision_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    restored carlina.user_tag_revisions%ROWTYPE;
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.taxonomy_versions
        WHERE taxonomy_version_id = NEW.taxonomy_version_id AND library_id = NEW.library_id AND generation = NEW.taxonomy_generation
    ) THEN
        RAISE EXCEPTION 'user tag taxonomy generation must match its referenced taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF NEW.operation = 'set' AND NOT EXISTS (
        SELECT FROM carlina.taxonomy_states
        WHERE library_id = NEW.library_id AND generation = NEW.taxonomy_generation AND active_taxonomy_version_id = NEW.taxonomy_version_id
    ) THEN
        RAISE EXCEPTION 'user tag set must reference the current active taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF (NEW.operation = 'restore') <> (NEW.restores_revision_id IS NOT NULL) THEN
        RAISE EXCEPTION 'user tag restore pointer must match its operation' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 AND NEW.supersedes_revision_id IS NOT NULL THEN
        RAISE EXCEPTION 'first user tag revision cannot supersede history' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation > 1 AND NOT EXISTS (
        SELECT FROM carlina.user_tag_revisions
        WHERE user_tag_revision_id = NEW.supersedes_revision_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'user tag predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    IF NEW.operation = 'restore' THEN
        SELECT * INTO restored FROM carlina.user_tag_revisions
        WHERE user_tag_revision_id = NEW.restores_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
        IF restored.generation IS NULL OR restored.generation >= NEW.generation
            OR restored.taxonomy_version_id <> NEW.taxonomy_version_id OR restored.taxonomy_generation <> NEW.taxonomy_generation THEN
            RAISE EXCEPTION 'user tag restore must target an older entry of the same photo with its exact taxonomy version' USING ERRCODE = '23514';
        END IF;
        IF ARRAY(SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = NEW.user_tag_revision_id ORDER BY node_id)
            <> ARRAY(SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = NEW.restores_revision_id ORDER BY node_id) THEN
            RAISE EXCEPTION 'user tag restore must clone its target member set exactly' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF EXISTS (
        SELECT FROM carlina.user_tag_revision_members AS member
        WHERE member.user_tag_revision_id = NEW.user_tag_revision_id AND NOT EXISTS (
            SELECT FROM carlina.taxonomy_version_nodes AS node
            WHERE node.taxonomy_version_id = NEW.taxonomy_version_id AND node.node_id = member.node_id)
    ) THEN
        RAISE EXCEPTION 'user tags must be tags of the library' USING ERRCODE = '23514';
    END IF;
    -- Only one of the five groups is of this kind, and its tags are too.
    IF (
        SELECT count(*) FROM carlina.user_tag_revision_members AS member
        JOIN carlina.taxonomy_version_nodes AS node
          ON node.taxonomy_version_id = NEW.taxonomy_version_id AND node.node_id = member.node_id AND node.cardinality = 'single'
        WHERE member.user_tag_revision_id = NEW.user_tag_revision_id
    ) > 1 THEN
        RAISE EXCEPTION 'single-cardinality taxonomy facet accepts one leaf' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
