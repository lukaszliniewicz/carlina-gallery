-- Schema 37: private, user-owned, append-only logical-asset preferences.
--
-- A preference follows the logical asset across a later ready revision, while
-- every command records the exact revision observed at publication.  The
-- mutable state row is only a CAS-protected projection of complete immutable
-- snapshots.  Scope is persisted although v1 deliberately admits only user.

CREATE TABLE carlina.asset_preference_revisions (
    asset_preference_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scope_kind text NOT NULL DEFAULT 'user',
    scope_user_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    favorite boolean NOT NULL,
    rating smallint,
    supersedes_revision_id uuid,
    restores_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_preference_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id) ON DELETE CASCADE,
    CONSTRAINT asset_preference_revisions_scope_user_fk FOREIGN KEY (scope_user_id) REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    CONSTRAINT asset_preference_revisions_observed_revision_fk FOREIGN KEY (observed_revision_id, asset_id) REFERENCES carlina.asset_revisions (revision_id, asset_id),
    CONSTRAINT asset_preference_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT asset_preference_revisions_scope_value CHECK (scope_kind = 'user'),
    CONSTRAINT asset_preference_revisions_operation_value CHECK (operation IN ('set','clear','restore')),
    CONSTRAINT asset_preference_revisions_rating_range CHECK (rating IS NULL OR rating BETWEEN 1 AND 5),
    CONSTRAINT asset_preference_revisions_snapshot_shape CHECK (
        (operation = 'set' AND (favorite OR rating IS NOT NULL) AND restores_revision_id IS NULL)
        OR (operation = 'clear' AND NOT favorite AND rating IS NULL AND restores_revision_id IS NULL)
        OR (operation = 'restore' AND restores_revision_id IS NOT NULL)
    ),
    CONSTRAINT asset_preference_revisions_request_format CHECK (request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT asset_preference_revisions_idempotency_format CHECK (idempotency_key = btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT asset_preference_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT asset_preference_revisions_provenance CHECK (created_by_user_id = scope_user_id),
    CONSTRAINT asset_preference_revisions_session_actor_fk FOREIGN KEY (created_by_session_id, created_by_user_id) REFERENCES carlina.sessions (session_id, user_id),
    CONSTRAINT asset_preference_revisions_identity_unique UNIQUE (asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id),
    CONSTRAINT asset_preference_revisions_generation_unique UNIQUE (asset_id, scope_kind, scope_user_id, generation),
    CONSTRAINT asset_preference_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, library_id, scope_kind, scope_user_id) REFERENCES carlina.asset_preference_revisions (asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT asset_preference_revisions_restores_fk FOREIGN KEY (restores_revision_id, asset_id, library_id, scope_kind, scope_user_id) REFERENCES carlina.asset_preference_revisions (asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE UNIQUE INDEX asset_preference_revisions_replay ON carlina.asset_preference_revisions (asset_id, scope_kind, scope_user_id, idempotency_key);
CREATE INDEX asset_preference_revisions_history ON carlina.asset_preference_revisions (asset_id, scope_kind, scope_user_id, generation DESC, asset_preference_revision_id DESC);

CREATE TABLE carlina.asset_preference_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scope_kind text NOT NULL DEFAULT 'user',
    scope_user_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 0,
    head_asset_preference_revision_id uuid,
    favorite boolean,
    rating smallint,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (asset_id, scope_kind, scope_user_id),
    CONSTRAINT asset_preference_states_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id) ON DELETE CASCADE,
    CONSTRAINT asset_preference_states_scope_user_fk FOREIGN KEY (scope_user_id) REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    CONSTRAINT asset_preference_states_scope_value CHECK (scope_kind = 'user'),
    CONSTRAINT asset_preference_states_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT asset_preference_states_rating_range CHECK (rating IS NULL OR rating BETWEEN 1 AND 5),
    CONSTRAINT asset_preference_states_head_fk FOREIGN KEY (head_asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) REFERENCES carlina.asset_preference_revisions (asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT asset_preference_states_shape CHECK ((generation = 0 AND head_asset_preference_revision_id IS NULL AND favorite IS NULL AND rating IS NULL) OR (generation > 0 AND head_asset_preference_revision_id IS NOT NULL AND favorite IS NOT NULL))
);
-- The catalog joins the compact current state, never append-only history.
CREATE INDEX asset_preference_states_favorite_current ON carlina.asset_preference_states (scope_user_id, library_id, asset_id) WHERE favorite;
CREATE INDEX asset_preference_states_rating_current ON carlina.asset_preference_states (scope_user_id, library_id, rating, asset_id) WHERE rating IS NOT NULL;

CREATE TABLE carlina.catalog_preference_projection_user_states (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_preference_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    PRIMARY KEY (library_id, user_id),
    CONSTRAINT catalog_preference_projection_user_states_generation_nonnegative CHECK (generation >= 0)
);

CREATE FUNCTION carlina.reject_asset_preference_immutable_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND (NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id)
            OR NOT EXISTS (SELECT 1 FROM carlina.users WHERE user_id = OLD.scope_user_id)) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'asset preference history is immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER asset_preference_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.asset_preference_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_asset_preference_immutable_mutation();
CREATE TRIGGER asset_preference_states_delete_guard BEFORE DELETE ON carlina.asset_preference_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_asset_preference_immutable_mutation();

CREATE FUNCTION carlina.validate_asset_preference_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.asset_preference_revisions%ROWTYPE;
DECLARE publication_asset_id uuid;
BEGIN
    -- Historical preference heads deliberately survive a later replacement,
    -- but every newly published command must have observed the exact current
    -- ready, deliverable revision at its own commit frontier. This closes the
    -- direct-SQL path that could otherwise name an older revision of the same
    -- logical asset while advancing a valid-looking state and cursor epoch.
    SELECT asset.asset_id INTO publication_asset_id
        FROM carlina.assets asset
        JOIN carlina.asset_revisions revision
          ON revision.asset_id = asset.asset_id
         AND revision.library_id = asset.library_id
         AND revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs blob
          ON blob.blob_id = revision.blob_id AND blob.library_id = revision.library_id
        WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id
          AND asset.state = 'active'
          AND asset.current_revision_id = NEW.observed_revision_id
          AND revision.state = 'ready'
          AND blob.state = 'available' AND blob.purpose IN ('original','cache')
        FOR SHARE OF asset, revision, blob;
    IF publication_asset_id IS NULL THEN
        RAISE EXCEPTION 'asset preference publication must observe the exact current ready deliverable revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first asset preference revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT * INTO prior FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.supersedes_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF prior.asset_preference_revision_id IS NULL OR prior.generation <> NEW.generation - 1 THEN
            RAISE EXCEPTION 'asset preference predecessor must be adjacent' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.operation = 'restore' THEN
        SELECT * INTO restored FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.restores_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF restored.asset_preference_revision_id IS NULL OR restored.generation >= NEW.generation
           OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN
            RAISE EXCEPTION 'asset preference restore must exactly clone older owned history' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.asset_preference_states state
         WHERE state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id
           AND state.scope_kind=NEW.scope_kind AND state.scope_user_id=NEW.scope_user_id
           AND state.generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'asset preference revision must be published through its state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER asset_preference_revisions_complete AFTER INSERT ON carlina.asset_preference_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_preference_revision_snapshot();

CREATE FUNCTION carlina.validate_asset_preference_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE head carlina.asset_preference_revisions%ROWTYPE;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 0 OR NEW.head_asset_preference_revision_id IS NOT NULL OR NEW.favorite IS NOT NULL OR NEW.rating IS NOT NULL THEN
            RAISE EXCEPTION 'asset preference state must initialize empty at generation zero' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id
       OR NEW.scope_kind IS DISTINCT FROM OLD.scope_kind OR NEW.scope_user_id IS DISTINCT FROM OLD.scope_user_id
       OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'asset preference state must advance by one generation' USING ERRCODE = '23514';
    END IF;
    SELECT * INTO head FROM carlina.asset_preference_revisions
     WHERE asset_preference_revision_id=NEW.head_asset_preference_revision_id AND asset_id=NEW.asset_id
       AND library_id=NEW.library_id AND scope_kind=NEW.scope_kind AND scope_user_id=NEW.scope_user_id;
    IF head.asset_preference_revision_id IS NULL OR head.generation <> NEW.generation
       OR head.supersedes_revision_id IS DISTINCT FROM OLD.head_asset_preference_revision_id
       OR head.favorite IS DISTINCT FROM NEW.favorite OR head.rating IS DISTINCT FROM NEW.rating THEN
        RAISE EXCEPTION 'asset preference state must equal its adjacent immutable head' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER asset_preference_states_valid AFTER INSERT OR UPDATE ON carlina.asset_preference_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_preference_state();

-- The xid stamp is evidence only when it accompanies one exact monotonic
-- generation transition. Without this guard a direct timestamp-only UPDATE
-- could stamp the current transaction and falsely satisfy the deferred head
-- publication link below while leaving cursor authority unchanged.
CREATE FUNCTION carlina.validate_catalog_preference_projection_user_state()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 0 OR NEW.last_preference_projection_xid <> '0'::xid8 THEN
            RAISE EXCEPTION 'catalog preference projection state must initialize at generation zero' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id
       OR NEW.user_id IS DISTINCT FROM OLD.user_id
       OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'catalog preference projection state must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER catalog_preference_projection_user_states_valid
AFTER INSERT OR UPDATE ON carlina.catalog_preference_projection_user_states
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION carlina.validate_catalog_preference_projection_user_state();

CREATE FUNCTION carlina.stamp_catalog_preference_projection_user_state_xid()
RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.last_preference_projection_xid := pg_current_xact_id(); RETURN NEW; END; $$;
CREATE TRIGGER catalog_preference_projection_user_states_stamp_xid BEFORE UPDATE ON carlina.catalog_preference_projection_user_states FOR EACH ROW EXECUTE FUNCTION carlina.stamp_catalog_preference_projection_user_state_xid();

CREATE FUNCTION carlina.validate_asset_preference_projection_epoch_link()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.head_asset_preference_revision_id IS NOT DISTINCT FROM OLD.head_asset_preference_revision_id THEN RETURN NULL; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.catalog_preference_projection_user_states epoch
                    WHERE epoch.library_id=NEW.library_id AND epoch.user_id=NEW.scope_user_id
                      AND epoch.last_preference_projection_xid=pg_current_xact_id()) THEN
        RAISE EXCEPTION 'published asset preference head requires same-transaction user projection epoch advance' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER asset_preference_states_projection_epoch_link AFTER UPDATE OF head_asset_preference_revision_id ON carlina.asset_preference_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_preference_projection_epoch_link();

CREATE FUNCTION carlina.reject_catalog_preference_projection_user_state_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF pg_trigger_depth() > 1
       AND (NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id)
            OR NOT EXISTS (SELECT 1 FROM carlina.users WHERE user_id=OLD.user_id)) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'catalog preference projection state cannot be deleted or reinitialized' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER catalog_preference_projection_user_states_delete_guard BEFORE DELETE ON carlina.catalog_preference_projection_user_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_catalog_preference_projection_user_state_delete();

COMMENT ON TABLE carlina.asset_preference_revisions IS 'Append-only private user preference snapshots on logical assets; observed revision is provenance only and is never browser history output.';
COMMENT ON TABLE carlina.catalog_preference_projection_user_states IS 'Monotonic per-user per-library epoch for current preference catalog predicates.';
