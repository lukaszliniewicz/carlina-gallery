-- catalog-filter-v2 consumes only the current accepted user-tag heads.  This
-- small library epoch is the cursor/digest fence for that projection: a tag
-- head change commits with one monotonic library advance, while taxonomy-only
-- history remains outside this authority.

ALTER TABLE carlina.taxonomy_stable_nodes
    ADD CONSTRAINT taxonomy_stable_nodes_node_id_unique UNIQUE (node_id);

CREATE TABLE carlina.catalog_tag_projection_library_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_tag_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    CONSTRAINT catalog_tag_projection_library_states_generation_nonnegative CHECK (generation >= 0)
);

-- The reverse member relation and the current-head frontier deliberately keep
-- catalog filtering away from immutable history scans.
CREATE INDEX user_tag_revision_members_node_revision
    ON carlina.user_tag_revision_members (node_id, user_tag_revision_id);
CREATE INDEX user_tag_states_active_revision_asset_revision_library
    ON carlina.user_tag_states (active_user_tag_revision_id, asset_id, revision_id, library_id)
    WHERE active_user_tag_revision_id IS NOT NULL;

CREATE FUNCTION carlina.validate_catalog_tag_projection_library_state()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 0 THEN
            RAISE EXCEPTION 'catalog tag projection state must initialize at generation zero' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id
       OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'catalog tag projection state must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER catalog_tag_projection_library_states_valid
AFTER INSERT OR UPDATE ON carlina.catalog_tag_projection_library_states
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION carlina.validate_catalog_tag_projection_library_state();

-- The marker is assigned by PostgreSQL, not the caller. It lets a deferred
-- user-tag head check prove that a real +1 epoch transition occurred in this
-- same transaction, while a bulk transaction may cover several head changes
-- with one final library epoch advance.
CREATE FUNCTION carlina.stamp_catalog_tag_projection_library_state_xid()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.last_tag_projection_xid := pg_current_xact_id();
    RETURN NEW;
END;
$$;
CREATE TRIGGER catalog_tag_projection_library_states_stamp_xid
BEFORE UPDATE ON carlina.catalog_tag_projection_library_states
FOR EACH ROW EXECUTE FUNCTION carlina.stamp_catalog_tag_projection_library_state_xid();

CREATE FUNCTION carlina.validate_user_tag_projection_epoch_link()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.active_user_tag_revision_id IS NOT DISTINCT FROM OLD.active_user_tag_revision_id THEN
        RETURN NULL;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM carlina.catalog_tag_projection_library_states AS epoch
        WHERE epoch.library_id = NEW.library_id
          AND epoch.last_tag_projection_xid = pg_current_xact_id()
    ) THEN
        RAISE EXCEPTION 'published user tag head requires a same-transaction catalog tag projection epoch advance'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER user_tag_states_catalog_tag_projection_epoch_link
AFTER UPDATE OF active_user_tag_revision_id ON carlina.user_tag_states
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION carlina.validate_user_tag_projection_epoch_link();

CREATE FUNCTION carlina.reject_catalog_tag_projection_library_state_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- As with the schema-34 tag state, the only deletion is the real parent
    -- library FK cascade. There is intentionally no session-variable bypass.
    IF pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'catalog tag projection state cannot be deleted or reinitialized' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER catalog_tag_projection_library_states_delete_guard
BEFORE DELETE ON carlina.catalog_tag_projection_library_states
FOR EACH ROW EXECUTE FUNCTION carlina.reject_catalog_tag_projection_library_state_delete();

CREATE FUNCTION carlina.seed_catalog_tag_projection_after_library_insert()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO carlina.catalog_tag_projection_library_states (library_id)
    VALUES (NEW.library_id);
    RETURN NEW;
END;
$$;
CREATE TRIGGER libraries_catalog_tag_projection_seed
AFTER INSERT ON carlina.libraries
FOR EACH ROW EXECUTE FUNCTION carlina.seed_catalog_tag_projection_after_library_insert();

INSERT INTO carlina.catalog_tag_projection_library_states (library_id)
SELECT library_id FROM carlina.libraries
ON CONFLICT (library_id) DO NOTHING;

COMMENT ON TABLE carlina.catalog_tag_projection_library_states IS
    'Monotonic library epoch for current accepted user-tag catalog membership; taxonomy-only changes do not advance it.';
