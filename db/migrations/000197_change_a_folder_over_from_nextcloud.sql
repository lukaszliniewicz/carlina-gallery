-- A folder of Nextcloud can become a folder on this server without importing its
-- photos again. The old grant is marked as changed over, so its path can be added
-- to Nextcloud again later as a new source. Source paths are rewritten with one
-- helper, and the first scan after the change compares full seconds.
ALTER TABLE carlina.source_grants
    ADD COLUMN changed_over_at timestamptz;

ALTER TABLE carlina.source_grants
    DROP CONSTRAINT source_grants_connector_account_id_library_id_root_path_key;

CREATE UNIQUE INDEX source_grants_root_path_current
    ON carlina.source_grants (connector_account_id, library_id, root_path)
    WHERE changed_over_at IS NULL;

ALTER TABLE carlina.source_bindings
    ADD COLUMN compare_in_whole_seconds boolean NOT NULL DEFAULT false;

-- Where a path below old_root lies below new_root, with "/" as the root of a
-- folder itself.
CREATE FUNCTION carlina.changed_over_path(old_root text, new_root text, place text)
RETURNS text
LANGUAGE sql
IMMUTABLE
STRICT
AS $$
    SELECT CASE
        WHEN place = '' THEN ''
        WHEN place = '/' THEN new_root
        WHEN old_root = '/' THEN
            CASE WHEN new_root = '/' THEN place ELSE new_root || place END
        WHEN place = old_root THEN new_root
        ELSE
            CASE WHEN new_root = '/'
                THEN substr(place, length(old_root) + 1)
                ELSE new_root || substr(place, length(old_root) + 1)
            END
    END
$$;

-- A file path below the chosen folder that a local source can keep.
CREATE FUNCTION carlina.local_object_path_usable(place text)
RETURNS boolean
LANGUAGE sql
IMMUTABLE
STRICT
AS $$
    SELECT place ~ '^/([^/]+/)*[^/]+$'
        AND octet_length(place) <= 2048
        AND position(chr(92) in place) = 0
        AND place !~ '[[:cntrl:]]'
        AND NOT ('.carlina-trash' = ANY(string_to_array(trim(both '/' from place), '/')))
$$;

-- A source binding keeps its identity and provenance for good, except for the one
-- controlled change from a Nextcloud folder to a folder on this server.
CREATE OR REPLACE FUNCTION carlina.reject_source_binding_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    converted boolean;
BEGIN
    IF ROW(NEW.created_by, NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind,
        NEW.library_id, NEW.nextcloud_source_grant_id)
        IS NOT DISTINCT FROM
        ROW(OLD.created_by, OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind,
        OLD.library_id, OLD.nextcloud_source_grant_id) THEN
        RETURN NEW;
    END IF;
    converted := OLD.kind = 'nextcloud_dav' AND NEW.kind = 'local_readonly'
        AND OLD.nextcloud_source_grant_id IS NOT NULL
        AND NEW.nextcloud_source_grant_id IS NULL
        AND NEW.local_root_path IS NOT NULL
        AND NEW.created_by IS NOT DISTINCT FROM OLD.created_by
        AND NEW.provenance IS NOT DISTINCT FROM OLD.provenance
        AND NEW.library_id IS NOT DISTINCT FROM OLD.library_id
        AND EXISTS (
            SELECT 1 FROM carlina.source_grants AS source_grant
            WHERE source_grant.source_grant_id = OLD.nextcloud_source_grant_id
              AND source_grant.changed_over_at IS NOT NULL
        );
    IF converted THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'source binding identity and provenance are immutable' USING ERRCODE = '55000';
END;
$$;

-- The default decision of a folder on this server uses the descendants of the
-- chosen folder, not the whole configured root.
CREATE OR REPLACE FUNCTION carlina.seed_default_source_selection_decision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_id uuid;
    active_policy_id uuid;
    root_path text;
    relative_path text;
BEGIN
    SELECT binding.source_binding_id, policy.policy_id,
        COALESCE(binding.local_root_path, binding.root_reference)
    INTO binding_id, active_policy_id, root_path
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.source_binding_id = NEW.source_binding_id
      AND policy.default_action = 'include'
      AND NOT EXISTS (
          SELECT 1 FROM carlina.source_selection_rules AS rule
          WHERE rule.policy_id = policy.policy_id
      );
    IF binding_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF root_path = '/' THEN
        relative_path := NEW.path;
    ELSIF NEW.path = root_path THEN
        relative_path := '/';
    ELSIF left(NEW.path, length(root_path) + 1) = root_path || '/' THEN
        relative_path := substr(NEW.path, length(root_path) + 1);
    ELSE
        RAISE EXCEPTION 'source object path is outside its source binding root' USING ERRCODE = '23514';
    END IF;
    INSERT INTO carlina.source_selection_decisions (
        source_object_id, policy_id, source_binding_id, normalized_path,
        action, winning_rule_ordinal, evaluated_at
    ) VALUES (NEW.source_object_id, active_policy_id, binding_id, relative_path,
        'include', NULL, clock_timestamp())
    ON CONFLICT (source_object_id, policy_id) DO UPDATE
    SET source_binding_id = EXCLUDED.source_binding_id,
        normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
        winning_rule_ordinal = EXCLUDED.winning_rule_ordinal,
        evaluated_at = EXCLUDED.evaluated_at;
    RETURN NEW;
END;
$$;

-- A trash that Nextcloud has already emptied keeps its shape on this server:
-- the photo stays in the trash and can be deleted for good. Its source object
-- remembers the path in the trash, which no file is at.
CREATE OR REPLACE FUNCTION carlina.preserve_pending_nextcloud_mutation_object()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.mutation_state <> 'active' AND NEW.mutation_generation = OLD.mutation_generation
        AND NEW.mutation_state = OLD.mutation_state AND NEW.mutation_id IS NOT DISTINCT FROM OLD.mutation_id
        AND NOT (
            OLD.mutation_state = 'trashed' AND OLD.trash_emptied_at IS NOT NULL
            AND EXISTS (
                SELECT 1 FROM carlina.source_bindings AS source
                WHERE source.source_binding_id = NEW.source_binding_id AND source.kind = 'local_readonly'
            )
        ) THEN
        NEW.external_id := OLD.external_id; NEW.identity_kind := OLD.identity_kind;
        NEW.path := OLD.path; NEW.name := OLD.name;
        NEW.media_type := OLD.media_type; NEW.content_length := OLD.content_length;
        NEW.modified_at := OLD.modified_at; NEW.permissions := OLD.permissions;
        NEW.state := OLD.state; NEW.missing_at := OLD.missing_at;
        IF OLD.trash_path IS NULL THEN
            NEW.etag := OLD.etag;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- A file whose photo is deleted for good after it came over from the trash of
-- Nextcloud still names its old Nextcloud trash intent.
CREATE OR REPLACE FUNCTION carlina.validate_local_file_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.mutation_generation <> OLD.mutation_generation + 1 OR NOT EXISTS (
        SELECT FROM carlina.source_assets AS shown
        JOIN carlina.assets AS photo ON photo.asset_id = shown.asset_id
        JOIN carlina.source_mutation_intents AS move ON move.asset_id = shown.asset_id
        WHERE shown.source_object_id = NEW.source_object_id AND move.mutation_id = NEW.mutation_id
          AND (move.target_kind = 'local_folder' OR (
              move.target_kind = 'nextcloud_dav' AND NEW.state = 'missing' AND NEW.trash_path IS NULL
              AND EXISTS (
                  SELECT 1 FROM carlina.source_bindings AS source
                  WHERE source.source_binding_id = NEW.source_binding_id AND source.kind = 'local_readonly'
              )
          ))
          AND CASE OLD.mutation_state || ' ' || NEW.mutation_state
              WHEN 'active trash_pending' THEN move.operation = 'trash'
              WHEN 'trash_pending trashed' THEN move.operation = 'trash'
              WHEN 'trash_pending active' THEN move.operation = 'trash'
              WHEN 'trashed restore_pending' THEN move.operation = 'restore'
              WHEN 'restore_pending active' THEN move.operation = 'restore'
              WHEN 'restore_pending trashed' THEN move.operation = 'restore'
              WHEN 'trashed trashed' THEN photo.state = 'purged'
              ELSE false END
    ) THEN
        RAISE EXCEPTION 'a file on this server moves only together with its photo' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- The DAV source identity foreign key is deferred only in the transaction that
-- changes a source over, because the object and the asset lose their provenance
-- one after the other.
ALTER TABLE carlina.source_assets
    DROP CONSTRAINT source_assets_dav_source_identity_fk,
    ADD CONSTRAINT source_assets_dav_source_identity_fk
        FOREIGN KEY (source_object_id, source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_objects (
            source_object_id, source_grant_id, connector_account_id, library_id
        ) ON DELETE CASCADE DEFERRABLE;
