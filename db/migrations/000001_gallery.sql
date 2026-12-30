-- The database of the first release.
--
-- PostgreSQL has written this down from what the steps before the release had made of an
-- empty database. The comments are from those steps, which are in the history of this folder.
-- After the release this file stays as it is. A change of the database is a new file beside it.

-- What the tables below use before they are all there.
SET LOCAL check_function_bodies = FALSE;

-- Without its place, it would go into the schema that is called like the user of the database.
CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

CREATE FUNCTION carlina.advance_source_attachment_generation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE advanced bigint;
BEGIN
  IF TG_OP='UPDATE' AND NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id THEN
    RETURN NEW;
  END IF;
  UPDATE carlina.assets
  SET source_attachment_generation=source_attachment_generation+1,
      updated_at=clock_timestamp()
  WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id
    AND state='active'
    AND lifecycle_generation=0
    AND lifecycle_mutation_id IS NULL
  RETURNING source_attachment_generation INTO advanced;
  IF advanced IS NULL THEN
    RAISE EXCEPTION 'source asset attachment requires pristine active asset lifecycle authority' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

-- The workers look for jobs every two seconds, and an opened photo needs up to three looks: at its
-- preview, at its original and at the preview again. So the database tells them of a job that
-- somebody waits for. 850 is PriorityNext of package previews.
CREATE FUNCTION carlina.announce_urgent_job() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('carlina_jobs', NEW.queue);
    RETURN NULL;
END
$$;

-- Switching an account off keeps the person from signing in and nothing else, so the photos of
-- their folders stay visible.
CREATE FUNCTION carlina.asset_source_permitted(photo uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (
        SELECT FROM carlina.source_assets AS source_asset
        JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
        JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
        JOIN carlina.source_selection_decisions AS decision
          ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
        JOIN carlina.library_memberships AS membership
          ON membership.library_id = source.library_id AND membership.user_id = source.created_by
        WHERE source_asset.asset_id = photo
          AND file.state = 'active' AND file.mutation_state = 'active'
          AND source.state <> 'revoked' AND decision.action = 'include'
          AND membership.state = 'active'
          AND (source.kind = 'nextcloud_dav' OR membership.role IN ('owner', 'manager', 'contributor'))
    ) OR EXISTS (
        SELECT FROM carlina.assets AS asset
        JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
        WHERE asset.asset_id = photo AND original.purpose = 'original'
          AND NOT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo)
    )
$$;

CREATE FUNCTION carlina.canonical_nextcloud_root_reference(value text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
    SELECT CASE
        WHEN rtrim(value, '/') = '' THEN '/'
        ELSE rtrim(value, '/')
    END
$$;

-- Where a path below old_root lies below new_root, with "/" as the root of a folder itself.
CREATE FUNCTION carlina.changed_over_path(old_root text, new_root text, place text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT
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

-- A photo in a folder that the gallery may change can also be deleted for good, with the same
-- questions and limits as a photo that the gallery keeps itself. There is no plan with blobs, only
-- the one file in the trash. What the checks have in common for a confirmation and for the purge
-- itself is in one function. It locks everything that it has looked at.
CREATE FUNCTION carlina.check_purge_of_file(of_photo uuid, of_library uuid, of_revision uuid, of_state text, of_generation bigint, of_rule bigint, of_hold bigint, by_person uuid, by_session uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM FROM carlina.source_assets AS shown
    JOIN carlina.source_bindings AS source ON source.source_binding_id = shown.source_binding_id
    JOIN carlina.source_objects AS file ON file.source_object_id = shown.source_object_id
    JOIN carlina.assets AS photo ON photo.asset_id = shown.asset_id
    JOIN carlina.asset_revisions AS shown_revision ON shown_revision.revision_id = photo.current_revision_id
    JOIN carlina.retention_library_policy_states AS rule ON rule.library_id = photo.library_id
    JOIN carlina.asset_retention_hold_states AS keep ON keep.asset_id = photo.asset_id
    JOIN carlina.sessions AS signed_in ON signed_in.session_id = by_session AND signed_in.user_id = by_person
    JOIN carlina.users AS owner ON owner.user_id = by_person
    JOIN carlina.library_memberships AS member ON member.library_id = photo.library_id AND member.user_id = by_person
    WHERE shown.asset_id = of_photo AND photo.library_id = of_library AND photo.current_revision_id = of_revision AND shown_revision.state = 'ready'
      AND photo.state = of_state AND photo.lifecycle_generation = of_generation AND photo.trashed_at <= clock_timestamp() - interval '30 days'
      AND source.state = 'active' AND source.may_change AND source.kind = 'local_readonly' AND file.state = 'active' AND file.mutation_state = 'trashed' AND file.trash_path IS NOT NULL
      AND rule.generation = of_rule AND rule.eligibility_enabled AND keep.generation = of_hold AND NOT keep.held
      AND signed_in.revoked_at IS NULL AND signed_in.auth_revision = owner.auth_revision
      AND signed_in.idle_expires_at > clock_timestamp() AND signed_in.absolute_expires_at > clock_timestamp()
      AND owner.state = 'active' AND member.state = 'active' AND member.role = 'owner'
    FOR SHARE OF shown, source, file, photo, shown_revision, rule, keep, signed_in, owner, member;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'only the owner of a gallery can delete a file for good, after thirty days in the trash' USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION carlina.enforce_connector_credential_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT (
        (OLD.state = 'active' AND NEW.state IN ('active', 'superseded', 'revoked'))
        OR (OLD.state = 'superseded' AND NEW.state IN ('superseded', 'revoked'))
        OR (OLD.state = 'revoked' AND NEW.state = 'revoked')
    ) THEN
        RAISE EXCEPTION 'connector credential state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.enforce_nextcloud_credential_cleanup_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state = 'deleted' AND NEW.state <> 'deleted' THEN
        RAISE EXCEPTION 'Nextcloud credential-cleanup state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.enforce_nextcloud_login_flow_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' AND NEW.state <> OLD.state THEN
        RAISE EXCEPTION 'Nextcloud login-flow state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.enforce_source_asset_provider_shape() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    binding_kind text;
    binding_library_id uuid;
    binding_grant_id uuid;
    object_binding_id uuid;
    object_library_id uuid;
    object_grant_id uuid;
    object_connector_id uuid;
BEGIN
    SELECT binding.kind, binding.library_id, binding.nextcloud_source_grant_id,
        object.source_binding_id, object.library_id, object.source_grant_id,
        object.connector_account_id
    INTO binding_kind, binding_library_id, binding_grant_id, object_binding_id,
        object_library_id, object_grant_id, object_connector_id
    FROM carlina.source_objects AS object
    JOIN carlina.source_bindings AS binding ON binding.source_binding_id = object.source_binding_id
    WHERE object.source_object_id = NEW.source_object_id;
    IF binding_kind IS NULL OR binding_library_id <> NEW.library_id
        OR object_binding_id <> NEW.source_binding_id OR object_library_id <> NEW.library_id THEN
        RAISE EXCEPTION 'source asset does not match its object binding' USING ERRCODE = '23503';
    END IF;
    IF binding_kind = 'nextcloud_dav' THEN
        IF NEW.source_grant_id IS NULL OR NEW.connector_account_id IS NULL
            OR NEW.source_grant_id <> binding_grant_id
            OR NEW.source_grant_id <> object_grant_id
            OR NEW.connector_account_id <> object_connector_id THEN
            RAISE EXCEPTION 'DAV source asset provenance does not match its binding' USING ERRCODE = '23514';
        END IF;
    ELSIF binding_kind = 'local_readonly' THEN
        IF NEW.source_grant_id IS NOT NULL OR NEW.connector_account_id IS NOT NULL
            OR object_grant_id IS NOT NULL OR object_connector_id IS NOT NULL THEN
            RAISE EXCEPTION 'local source asset must not carry DAV provenance' USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'source asset binding kind is invalid' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.enforce_source_object_provider_shape() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.source_bindings AS source
        WHERE source.source_binding_id = NEW.source_binding_id AND source.library_id = NEW.library_id
          AND CASE source.kind
              WHEN 'nextcloud_dav' THEN NEW.source_grant_id = source.nextcloud_source_grant_id
                  AND NEW.connector_account_id IS NOT NULL AND NEW.identity_kind IN ('fileid', 'path')
              ELSE NEW.source_grant_id IS NULL AND NEW.connector_account_id IS NULL AND NEW.identity_kind = 'local_statx'
          END
    ) THEN
        RAISE EXCEPTION 'a file must belong to its source' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Blob tombstones fence all new publication. They are themselves sensitive state, so only the exact
-- command publication, verified worker completion, or pre-effect rollback transitions below may
-- change them. In particular a bare UPDATE blobs SET state='purge_pending' is rejected (55000).
CREATE FUNCTION carlina.guard_managed_purge_blob_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.state IS NOT DISTINCT FROM OLD.state THEN RETURN NEW; END IF;
  IF OLD.state NOT IN ('purge_pending','purged') AND NEW.state NOT IN ('purge_pending','purged') THEN RETURN NEW; END IF;
  IF OLD.state='available' AND NEW.state='purge_pending' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.xmin::text::xid8=pg_current_xact_id() AND i.xmin::text::xid8=pg_current_xact_id()
      AND i.state='pending'
  ) THEN RETURN NEW; END IF;
  IF OLD.state='purge_pending' AND NEW.state='purged' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.delete_started_at IS NOT NULL AND p.verified_at IS NOT NULL
      AND i.state IN ('pending','reconcile_required')
  ) THEN RETURN NEW; END IF;
  IF OLD.state='purge_pending' AND NEW.state='available' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.delete_started_at IS NULL AND i.state='rolled_back'
  ) THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'managed purge blob tombstone is immutable' USING ERRCODE='55000';
END; $$;

CREATE FUNCTION carlina.guard_source_attachment_generation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.source_attachment_generation IS DISTINCT FROM OLD.source_attachment_generation THEN
    IF NEW.source_attachment_generation<>OLD.source_attachment_generation+1 OR pg_trigger_depth()<>2 THEN
      RAISE EXCEPTION 'source attachment generation may advance only through source asset insertion' USING ERRCODE='23514';
    END IF;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.guard_source_processing_head() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF pg_trigger_depth() > 1 THEN RETURN OLD; END IF;
        RAISE EXCEPTION 'processing selection heads must be reset by advancing generation' USING ERRCODE = '55000';
    ELSIF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 1 THEN
            RAISE EXCEPTION 'processing selection initial generation must be one' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.source_binding_id IS DISTINCT FROM OLD.source_binding_id
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'processing selection generation must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Resumption may advance progress but cannot reinterpret the requested intent.
CREATE FUNCTION carlina.guard_source_selection_activation_intent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF ROW(NEW.work_id,NEW.source_binding_id,NEW.policy_id,NEW.previous_policy_id,
           NEW.expected_selection_generation,NEW.expected_authority_revision,
           NEW.actor_user_id,NEW.actor_session_id,NEW.request_id,NEW.created_at)
       IS DISTINCT FROM
       ROW(OLD.work_id,OLD.source_binding_id,OLD.policy_id,OLD.previous_policy_id,
           OLD.expected_selection_generation,OLD.expected_authority_revision,
           OLD.actor_user_id,OLD.actor_session_id,OLD.request_id,OLD.created_at) THEN
        RAISE EXCEPTION 'source selection activation intent is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;

-- Whether the gallery moves what is at a path, or has done so since a moment. Several libraries can
-- have the same folder.
CREATE FUNCTION carlina.is_moving(source uuid, place text, since timestamp with time zone DEFAULT 'infinity'::timestamp with time zone) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (
        SELECT FROM carlina.file_moves AS move
        CROSS JOIN unnest(move.from_paths || move.via_paths || move.to_paths) AS moved (path)
        WHERE move.source_binding_id IN (SELECT carlina.same_files(source)) AND (move.done_at IS NULL OR move.done_at >= since) AND moved.path <> ''
          AND (place = moved.path OR move.kind <> 'files' AND starts_with(place, moved.path || '/')))
$$;

-- A file path below the chosen folder that a local source can keep.
CREATE FUNCTION carlina.local_object_path_usable(place text) RETURNS boolean
    LANGUAGE sql IMMUTABLE STRICT
    AS $_$
    SELECT place ~ '^/([^/]+/)*[^/]+$'
        AND octet_length(place) <= 2048
        AND position(chr(92) in place) = 0
        AND place !~ '[[:cntrl:]]'
        AND NOT ('.carlina-trash' = ANY(string_to_array(trim(both '/' from place), '/')))
$_$;

-- A program that sends a file has changed something, too. The entry has the ID of the upload. It is
-- written as soon as the file has arrived, and knows the photo, which can go to the trash, as soon
-- as there is one. For a file in Nextcloud that is later, and somebody else's work.
CREATE FUNCTION carlina.log_upload_of_a_program() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO carlina.change_log (change_id, session_id, user_id, about, change, photos, sample)
    SELECT NEW.upload_id, session_id, NEW.actor_user_id, 'file', jsonb_build_object('what', 'created', 'name', NEW.filename), 0, '{}'
    FROM carlina.programs WHERE session_id = NEW.actor_session_id
    ON CONFLICT (change_id) DO NOTHING;
    WITH entry AS (
        UPDATE carlina.change_log SET photos = 1, sample = ARRAY[NEW.asset_id]
        WHERE change_id = NEW.upload_id AND photos = 0 AND NEW.asset_id IS NOT NULL
        RETURNING change_id
    )
    INSERT INTO carlina.change_log_undo (change_id, photos, change) SELECT change_id, ARRAY[NEW.asset_id], '{"trash": true}' FROM entry;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.photo_has_file(photo_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo_id);
$$;

-- A trash that Nextcloud has already emptied keeps its shape on this server: the photo stays in the
-- trash and can be deleted for good. Its source object remembers the path in the trash, which no
-- file is at.
CREATE FUNCTION carlina.preserve_pending_nextcloud_mutation_object() RETURNS trigger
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

CREATE FUNCTION carlina.provision_nextcloud_source_selection_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    default_policy_id uuid := gen_random_uuid();
    owner_user_id uuid;
BEGIN
    SELECT connector.user_id INTO owner_user_id
    FROM carlina.connector_accounts AS connector
    WHERE connector.connector_account_id = NEW.connector_account_id;
    IF owner_user_id IS NULL THEN
        RAISE EXCEPTION 'source grant has no connector owner' USING ERRCODE = '23503';
    END IF;
    INSERT INTO carlina.source_bindings (
        source_binding_id, library_id, kind, nextcloud_source_grant_id,
        root_reference, state, active_policy_id, selection_generation,
        activated_at, created_at, updated_at, created_by, provenance,
        authority_revision
    ) VALUES (
        NEW.source_grant_id, NEW.library_id, 'nextcloud_dav', NEW.source_grant_id,
        carlina.canonical_nextcloud_root_reference(NEW.root_path), NEW.state,
        default_policy_id, 1, NEW.created_at, NEW.created_at, NEW.updated_at,
        owner_user_id, 'nextcloud-dav-grant', NEW.grant_revision
    ) ON CONFLICT (nextcloud_source_grant_id) DO NOTHING;
    IF FOUND THEN
        INSERT INTO carlina.source_selection_policies (
            policy_id, source_binding_id, version, name, default_action, case_mode,
            definition_digest, created_by, created_at
        ) VALUES (
            default_policy_id, NEW.source_grant_id, 1, 'All folders', 'include', 'sensitive',
            'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff', owner_user_id, NEW.created_at
        );
        INSERT INTO carlina.source_selection_activations (
            source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id, created_at
        ) VALUES (NEW.source_grant_id, NULL, default_policy_id, 1, owner_user_id, 'source-grant-initial', NEW.created_at);
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.reject_asset_location_authority_revision_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN RAISE EXCEPTION 'location authority revisions are immutable' USING ERRCODE='55000'; END; $$;

CREATE FUNCTION carlina.reject_asset_preference_immutable_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND (NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id)
            OR NOT EXISTS (SELECT 1 FROM carlina.users WHERE user_id = OLD.scope_user_id)) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'asset preference history is immutable' USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.reject_asset_revision_location_fact_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN RAISE EXCEPTION 'asset revision location facts are immutable' USING ERRCODE = '55000'; END;
$$;

CREATE FUNCTION carlina.reject_capture_date_correction_revision_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'capture date correction revisions are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.reject_embedding_provider_kind_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.kind <> OLD.kind AND EXISTS (
        SELECT 1 FROM carlina.embedding_spaces WHERE provider_id = OLD.provider_id
    ) THEN
        RAISE EXCEPTION 'embedding provider kind is immutable once spaces exist'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.reject_embedding_space_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'embedding spaces are immutable; create a new space version'
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.provider_id, NEW.space_key, NEW.version, NEW.display_name,
        NEW.model_id, NEW.model_revision, NEW.dimension, NEW.native_dimension,
        NEW.normalization, NEW.distance, NEW.adapter_contract,
        NEW.preprocessing_digest, NEW.input_recipe_key, NEW.input_format_key,
        NEW.query_instruction, NEW.document_instruction, NEW.definition_digest,
        NEW.created_at)
       IS DISTINCT FROM
       (OLD.provider_id, OLD.space_key, OLD.version, OLD.display_name,
        OLD.model_id, OLD.model_revision, OLD.dimension, OLD.native_dimension,
        OLD.normalization, OLD.distance, OLD.adapter_contract,
        OLD.preprocessing_digest, OLD.input_recipe_key, OLD.input_format_key,
        OLD.query_instruction, OLD.document_instruction, OLD.definition_digest,
        OLD.created_at) THEN
        RAISE EXCEPTION 'embedding spaces are immutable; create a new space version'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.reject_managed_purge_confirmation_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.confirmation_id=OLD.confirmation_id AND NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id AND NEW.revision_id=OLD.revision_id
     AND NEW.lifecycle_generation=OLD.lifecycle_generation AND NEW.policy_generation=OLD.policy_generation AND NEW.hold_generation=OLD.hold_generation
     AND NEW.user_id=OLD.user_id AND NEW.session_id=OLD.session_id AND NEW.token_digest=OLD.token_digest AND NEW.expires_at=OLD.expires_at
     AND NEW.created_at=OLD.created_at AND NEW.created_xid=OLD.created_xid AND OLD.consumed_at IS NULL AND NEW.consumed_at IS NOT NULL
     AND NEW.consumed_at>=OLD.created_at AND NEW.consumed_at<=OLD.expires_at THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'managed purge confirmation is immutable' USING ERRCODE='55000';
END; $$;

CREATE FUNCTION carlina.reject_managed_purge_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'managed purge authority is immutable' USING ERRCODE='55000'; END IF;
  IF TG_TABLE_NAME='managed_purge_intents' THEN
    IF NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id AND NEW.observed_revision_id=OLD.observed_revision_id AND NEW.execution_generation=OLD.execution_generation
       AND NEW.policy_generation=OLD.policy_generation AND NEW.hold_generation=OLD.hold_generation AND NEW.created_by_user_id=OLD.created_by_user_id AND NEW.created_by_session_id=OLD.created_by_session_id
	   AND NEW.request_id=OLD.request_id AND NEW.idempotency_key=OLD.idempotency_key AND NEW.command_sha256=OLD.command_sha256 AND NEW.confirmation_digest=OLD.confirmation_digest
       AND ((OLD.state='pending' AND NEW.state IN ('completed','reconcile_required','rolled_back')) OR (OLD.state='reconcile_required' AND NEW.state='completed')) THEN RETURN NEW; END IF;
  ELSIF TG_TABLE_NAME='managed_purge_plan_items' THEN
    IF NEW.purge_id=OLD.purge_id AND NEW.ordinal=OLD.ordinal AND NEW.blob_id=OLD.blob_id AND NEW.library_id=OLD.library_id AND NEW.backend_key=OLD.backend_key
       AND NEW.store_id=OLD.store_id AND NEW.object_key=OLD.object_key AND NEW.sha256=OLD.sha256 AND NEW.byte_length=OLD.byte_length
       AND (NEW.delete_started_at IS NOT DISTINCT FROM OLD.delete_started_at OR (OLD.delete_started_at IS NULL AND NEW.delete_started_at IS NOT NULL AND NEW.delete_started_job_id IS NOT NULL AND NEW.delete_started_attempt IS NOT NULL AND NEW.delete_started_lease_token IS NOT NULL))
       AND (NEW.delete_started_job_id IS NOT DISTINCT FROM OLD.delete_started_job_id OR OLD.delete_started_job_id IS NULL)
       AND (NEW.delete_started_attempt IS NOT DISTINCT FROM OLD.delete_started_attempt OR OLD.delete_started_attempt IS NULL)
       AND (NEW.delete_started_lease_token IS NOT DISTINCT FROM OLD.delete_started_lease_token OR OLD.delete_started_lease_token IS NULL)
       AND (NEW.verified_at IS NOT DISTINCT FROM OLD.verified_at OR (OLD.verified_at IS NULL AND NEW.verified_at IS NOT NULL)) THEN RETURN NEW; END IF;
  END IF;
  RAISE EXCEPTION 'managed purge authority is immutable' USING ERRCODE='55000';
END; $$;

-- A credential hold is a private cleanup obligation, not mutable state. The only permitted mutation
-- is the terminal NULL->timestamp release; parent intent cascade remains the single cleanup delete
-- path.
CREATE FUNCTION carlina.reject_nextcloud_mutation_credential_hold_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    IF pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'nextcloud mutation credential hold is immutable except parent cascade' USING ERRCODE='55000';
  END IF;
  IF OLD.mutation_id=NEW.mutation_id AND OLD.credential_id=NEW.credential_id AND OLD.released_at IS NULL AND NEW.released_at IS NOT NULL AND NEW.created_at=OLD.created_at THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'nextcloud mutation credential hold may only be terminally released' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_nextcloud_mutation_private_history() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.source_mutation_intents i ON i.asset_id=a.asset_id AND i.library_id=a.library_id WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'nextcloud mutation target and evidence history are immutable' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_nextcloud_mutation_remote_state_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- Parent-intent FK cascade is the only cleanup path. A direct delete could
  -- otherwise erase request_started truth and forge a second not_sent start.
  IF pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'nextcloud mutation remote state is immutable except parent cascade' USING ERRCODE='55000';
END;
$$;

-- Construction inserts snapshot members before their immutable parent under a deferred FK. Once the
-- parent exists, later membership INSERTs are history rewrites and must fail even though INSERT is
-- otherwise not an UPDATE/DELETE.
CREATE FUNCTION carlina.reject_published_taxonomy_member_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.taxonomy_versions WHERE taxonomy_version_id = NEW.taxonomy_version_id) THEN
        RAISE EXCEPTION 'published taxonomy snapshot membership is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.reject_published_user_tag_member_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.user_tag_revisions WHERE user_tag_revision_id = NEW.user_tag_revision_id) THEN
        RAISE EXCEPTION 'published user tag snapshot membership is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

-- A terminal/pending purge tombstone is never a publication source. This fences future immutable
-- revision and managed-ingest references before any store deletion begins.
CREATE FUNCTION carlina.reject_purged_blob_reference() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF EXISTS(SELECT 1 FROM carlina.blobs b WHERE b.blob_id=NEW.blob_id AND b.library_id=NEW.library_id AND b.state IN ('purge_pending','purged') FOR SHARE) THEN
    RAISE EXCEPTION 'purge tombstone cannot receive a new reference' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_cache() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.cache_blob_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_eviction() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.blob_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_eviction_head() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.active_blob_id,NEW.library_id); PERFORM carlina.reject_purged_blob_reference_value(NEW.next_blob_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_source() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.source_blob_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_tile() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.blob_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.reject_purged_blob_reference_value(ref_blob uuid, ref_library uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF ref_blob IS NOT NULL AND EXISTS(SELECT 1 FROM carlina.blobs b WHERE b.blob_id=ref_blob AND b.library_id=ref_library AND b.state IN ('purge_pending','purged') FOR SHARE) THEN
    RAISE EXCEPTION 'purge tombstone cannot receive a new reference' USING ERRCODE='23514';
  END IF;
END; $$;

CREATE FUNCTION carlina.reject_retention_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND (
    ((to_jsonb(OLD)->>'library_id') IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=(to_jsonb(OLD)->>'library_id')::uuid)) OR
    ((to_jsonb(OLD)->>'asset_id') IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.assets WHERE asset_id=(to_jsonb(OLD)->>'asset_id')::uuid AND library_id=(to_jsonb(OLD)->>'library_id')::uuid))
  ) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'retention history and state may not be rewritten directly' USING ERRCODE='55000';
END; $$;

CREATE FUNCTION carlina.reject_retention_truncate() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN RAISE EXCEPTION 'retention authority tables may not be truncated' USING ERRCODE='55000'; END; $$;

-- A folder of this server that was removed from a library comes back with its photos when somebody
-- adds it again. It is theirs from then on: whoever had it before may have left the library, and
-- then nobody would see it, and no scan would read it.
CREATE FUNCTION carlina.reject_source_binding_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    converted boolean;
    added_again boolean;
BEGIN
    IF ROW(NEW.created_by, NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind,
        NEW.library_id, NEW.nextcloud_source_grant_id)
        IS NOT DISTINCT FROM
        ROW(OLD.created_by, OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind,
        OLD.library_id, OLD.nextcloud_source_grant_id) THEN
        RETURN NEW;
    END IF;
    added_again := OLD.state = 'revoked' AND NEW.state = 'active' AND OLD.kind = 'local_readonly'
        AND ROW(NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind,
            NEW.library_id, NEW.nextcloud_source_grant_id)
            IS NOT DISTINCT FROM
            ROW(OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind,
            OLD.library_id, OLD.nextcloud_source_grant_id);
    IF added_again THEN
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

CREATE FUNCTION carlina.reject_source_mutation_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- A coherent existing asset/library cascade may remove its dependent proof,
  -- but no command can delete or rewrite its own history while the asset exists.
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=OLD.asset_id AND a.library_id=OLD.library_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'source mutation intent and lifecycle history are immutable' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_source_selection_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'source selection definitions and activation audit rows are immutable; create a new policy version'
        USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.reject_taxonomy_immutable_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Library deletion is the sole lifecycle cleanup path in this schema.
    -- It is distinguishable from ordinary SQL by the absent root row and the
    -- nested FK-action trigger; no application-controlled bypass exists.
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'taxonomy history is immutable' USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.reject_trash_library_projection_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- The root library cascade is the only legal deletion.  This mirrors the
  -- existing per-library cursor-authority tables.
  IF pg_trigger_depth()>1
     AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION 'trash library projection cannot be deleted or reinitialized' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_user_tag_immutable_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'user tag history is immutable' USING ERRCODE = '55000';
END;
$$;

-- An account of Nextcloud that one person has disconnected can belong to somebody else by now. It
-- has another row then, but the files are the same. So a move that has no answer yet also counts
-- for that person, and their scans find out what has become of it.
CREATE FUNCTION carlina.same_files(source uuid) RETURNS SETOF uuid
    LANGUAGE sql STABLE
    AS $$
    SELECT other.source_binding_id
    FROM carlina.source_bindings AS mine
    JOIN carlina.source_bindings AS other ON other.kind = mine.kind
    LEFT JOIN carlina.source_grants AS my_grant ON my_grant.source_grant_id = mine.nextcloud_source_grant_id
    LEFT JOIN carlina.connector_accounts AS my_account ON my_account.connector_account_id = my_grant.connector_account_id
    LEFT JOIN carlina.source_grants AS its_grant ON its_grant.source_grant_id = other.nextcloud_source_grant_id
    LEFT JOIN carlina.connector_accounts AS its_account ON its_account.connector_account_id = its_grant.connector_account_id
    WHERE mine.source_binding_id = source AND CASE mine.kind
        WHEN 'nextcloud_dav' THEN (its_account.provider, its_account.server_url, its_account.external_subject)
            = (my_account.provider, my_account.server_url, my_account.external_subject)
        ELSE other.root_reference = mine.root_reference END
$$;

-- Search looks for words that belong together also across the end of a line.
CREATE FUNCTION carlina.searchable(text) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    RETURN lower(regexp_replace($1, '\s+'::text, ' '::text, 'g'::text));

-- The default decision of a folder on this server uses the descendants of the chosen folder, not
-- the whole configured root.
CREATE FUNCTION carlina.seed_default_source_selection_decision() RETURNS trigger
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

CREATE FUNCTION carlina.seed_library_taxonomy(seed_library_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE
    first_version uuid := gen_random_uuid();
BEGIN
    IF EXISTS (SELECT FROM carlina.taxonomy_states WHERE library_id = seed_library_id) THEN RETURN; END IF;

    -- A photo has one tag at most of a group that is 'single'. The part of the key
    -- before the last point is the key of the tag above.
    WITH first_tag (key, cardinality, english, polish) AS (VALUES
        ('media', 'single', 'Kind of picture', 'Rodzaj obrazu'),
        ('media.photograph', NULL, 'Photo', 'Zdjęcie'),
        ('media.photograph.scan', NULL, 'Scanned print or film', 'Skan odbitki lub kliszy'),
        ('media.screenshot', NULL, 'Screenshot', 'Zrzut ekranu'),
        ('media.document', NULL, 'Document', 'Dokument'),
        ('media.document.receipt', NULL, 'Receipt', 'Paragon'),
        ('media.artwork', NULL, 'Artwork', 'Dzieło sztuki'),
        ('media.artwork.painting', NULL, 'Painting', 'Obraz'),
        ('media.artwork.drawing', NULL, 'Drawing', 'Rysunek'),
        ('media.generated', NULL, 'Generated by a computer', 'Wygenerowane przez komputer'),
        ('subject', 'multiple', 'What it shows', 'Co widać'),
        ('subject.people', NULL, 'People', 'Ludzie'),
        ('subject.people.one', NULL, 'One person', 'Jedna osoba'),
        ('subject.people.group', NULL, 'Group', 'Grupa'),
        ('subject.animal', NULL, 'Animals', 'Zwierzęta'),
        ('subject.plant', NULL, 'Plants', 'Rośliny'),
        ('subject.food', NULL, 'Food', 'Jedzenie'),
        ('subject.vehicle', NULL, 'Vehicles', 'Pojazdy'),
        ('subject.building', NULL, 'Buildings', 'Budynki'),
        ('subject.object', NULL, 'Things', 'Przedmioty'),
        ('scene', 'multiple', 'Place and time', 'Miejsce i czas'),
        ('scene.indoors', NULL, 'Indoors', 'We wnętrzu'),
        ('scene.outdoors', NULL, 'Outdoors', 'Na zewnątrz'),
        ('scene.city', NULL, 'City', 'Miasto'),
        ('scene.landscape', NULL, 'Landscape', 'Krajobraz'),
        ('scene.water', NULL, 'Water', 'Woda'),
        ('scene.sky', NULL, 'Sky', 'Niebo'),
        ('scene.season', NULL, 'Season', 'Pora roku'),
        ('scene.season.spring', NULL, 'Spring', 'Wiosna'),
        ('scene.season.summer', NULL, 'Summer', 'Lato'),
        ('scene.season.autumn', NULL, 'Autumn', 'Jesień'),
        ('scene.season.winter', NULL, 'Winter', 'Zima'),
        ('scene.sunset', NULL, 'Sunrise or sunset', 'Wschód lub zachód słońca'),
        ('scene.night', NULL, 'Night', 'Noc'),
        ('activity', 'multiple', 'What is going on', 'Co się dzieje'),
        ('activity.travel', NULL, 'Travel', 'Podróż'),
        ('activity.family', NULL, 'Family', 'Rodzina'),
        ('activity.celebration', NULL, 'Celebration', 'Uroczystość'),
        ('activity.meal', NULL, 'Meal', 'Posiłek'),
        ('activity.sport', NULL, 'Sport', 'Sport'),
        ('activity.performance', NULL, 'Performance', 'Występ'),
        ('activity.work', NULL, 'Work', 'Praca'),
        ('view', 'multiple', 'Kind of shot', 'Rodzaj ujęcia'),
        ('view.portrait', NULL, 'Portrait', 'Portret'),
        ('view.close-up', NULL, 'Close-up', 'Zbliżenie'),
        ('view.from-above', NULL, 'From above', 'Z góry'),
        ('view.panorama', NULL, 'Panorama', 'Panorama'),
        ('view.monochrome', NULL, 'Black and white', 'Czarno-białe')
    ), node AS (
        INSERT INTO carlina.taxonomy_stable_nodes (library_id, node_key, root_cardinality)
        SELECT seed_library_id, key, cardinality FROM first_tag
        RETURNING node_id, node_key
    )
    INSERT INTO carlina.taxonomy_version_nodes (taxonomy_version_id, library_id, node_id, parent_node_id, label, slug, cardinality)
    SELECT first_version, seed_library_id, node.node_id, above.node_id,
        CASE library.language WHEN 'pl' THEN first_tag.polish ELSE first_tag.english END,
        regexp_replace(first_tag.key, '^.*\.', ''), root.cardinality
    FROM first_tag
    JOIN carlina.libraries AS library ON library.library_id = seed_library_id
    JOIN node ON node.node_key = first_tag.key
    LEFT JOIN node AS above ON above.node_key = regexp_replace(first_tag.key, '\.[^.]*$', '') AND above.node_key <> first_tag.key
    JOIN first_tag AS root ON root.key = split_part(first_tag.key, '.', 1);

    INSERT INTO carlina.taxonomy_versions (taxonomy_version_id, library_id, generation, operation, command_sha256)
    VALUES (first_version, seed_library_id, 1, 'seed', encode(sha256(convert_to('first tags', 'UTF8')), 'hex'));
    INSERT INTO carlina.taxonomy_states (library_id, generation, active_taxonomy_version_id) VALUES (seed_library_id, 1, first_version);
END;
$_$;

CREATE FUNCTION carlina.seed_retention_hold_after_asset_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN INSERT INTO carlina.asset_retention_hold_states(asset_id,library_id) VALUES(NEW.asset_id,NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.seed_retention_policy_after_library_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN INSERT INTO carlina.retention_library_policy_states(library_id) VALUES(NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.seed_taxonomy_after_library_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$ BEGIN PERFORM carlina.seed_library_taxonomy(NEW.library_id); RETURN NEW; END; $$;

CREATE FUNCTION carlina.seed_trash_library_projection_after_library_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  INSERT INTO carlina.trash_library_projection_states(library_id) VALUES(NEW.library_id);
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.stamp_trash_library_projection_xid() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  NEW.last_projection_xid:=pg_current_xact_id();
  NEW.updated_at:=clock_timestamp();
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.sync_upload_intent_from_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state = 'ready' THEN
        UPDATE carlina.upload_intents
        SET state = 'ready', failure_code = NULL,
            completed_at = COALESCE(NEW.inspected_at, clock_timestamp()),
            updated_at = clock_timestamp()
        WHERE revision_id = NEW.revision_id AND state = 'inspecting';
    ELSIF NEW.state = 'failed' THEN
        UPDATE carlina.upload_intents
        SET state = 'failed', failure_code = 'inspection_failed',
            completed_at = COALESCE(NEW.inspected_at, clock_timestamp()),
            updated_at = clock_timestamp()
        WHERE revision_id = NEW.revision_id AND state = 'inspecting';
    END IF;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION carlina.sync_upload_intent_from_revision() IS 'Projects terminal media inspection state into the matching browser upload intent in the same transaction.';

CREATE FUNCTION carlina.sync_upload_intent_from_source_materialization() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state = 'cached' THEN
        UPDATE carlina.upload_intents
        SET state = 'inspecting', asset_id = NEW.asset_id,
            revision_id = NEW.revision_id, job_id = NEW.inspection_job_id,
            failure_code = NULL, completed_at = NULL,
            updated_at = clock_timestamp()
        WHERE materialization_id = NEW.materialization_id
          AND state IN ('publishing', 'reconciling', 'inspecting');
    ELSIF NEW.state = 'failed' THEN
        UPDATE carlina.upload_intents
        SET state = 'failed', asset_id = NULL, revision_id = NULL, job_id = NULL,
            failure_code = 'source_materialization_failed',
            completed_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE materialization_id = NEW.materialization_id
          AND state IN ('publishing', 'reconciling', 'inspecting');
    END IF;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION carlina.sync_upload_intent_from_source_materialization() IS 'Projects a linked source materialization outcome into a Nextcloud browser upload intent; source linking handles already-cached replays directly.';

CREATE FUNCTION carlina.synchronize_nextcloud_source_selection_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    binding_id uuid;
BEGIN
    IF OLD.root_path IS DISTINCT FROM NEW.root_path
        OR OLD.library_id IS DISTINCT FROM NEW.library_id THEN
        RAISE EXCEPTION 'source grant % root path and library are immutable after binding activation',
            NEW.source_grant_id
            USING ERRCODE = '55000';
    END IF;

    UPDATE carlina.source_bindings AS binding
    SET state = NEW.state,
        updated_at = clock_timestamp()
    WHERE binding.nextcloud_source_grant_id = NEW.source_grant_id
      AND binding.kind = 'nextcloud_dav'
    RETURNING binding.source_binding_id INTO binding_id;

    IF binding_id IS NULL OR binding_id <> NEW.source_grant_id THEN
        RAISE EXCEPTION 'source grant % does not have its canonical source binding', NEW.source_grant_id
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_asset_location_authority_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_authority_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first location authority cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.asset_location_authority_revisions
        WHERE authority_revision_id = NEW.supersedes_authority_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'location authority predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_asset_location_authority_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE head_generation bigint;
BEGIN
  IF NEW.head_authority_revision_id IS NOT NULL THEN SELECT generation INTO head_generation FROM carlina.asset_location_authority_revisions WHERE authority_revision_id=NEW.head_authority_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF head_generation IS NULL OR head_generation<>NEW.generation THEN RAISE EXCEPTION 'location authority state head generation mismatch' USING ERRCODE='23514'; END IF; END IF;
  RETURN NEW;
END; $$;

-- Whoever restores many photos can give them stars and hearts at once, so a photo whose restore is
-- waiting takes them too.
CREATE FUNCTION carlina.validate_asset_preference_revision_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- A mark is for the version of the photo that can be seen now. A photo on its
    -- way back from the trash can be seen like any other.
    PERFORM FROM carlina.assets AS asset
    JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
    JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
    WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id
      AND asset.state IN ('active', 'restore_pending') AND asset.current_revision_id = NEW.observed_revision_id
      AND revision.state = 'ready' AND original.state = 'available' AND original.purpose IN ('original', 'cache', 'source')
    FOR SHARE OF asset, revision, original;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset preference publication must observe the exact current ready deliverable revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first asset preference revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.asset_preference_revisions
        WHERE asset_preference_revision_id = NEW.supersedes_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id
          AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'asset preference predecessor must be adjacent' USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT FROM carlina.asset_preference_states
        WHERE asset_id = NEW.asset_id AND library_id = NEW.library_id
          AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id AND generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'asset preference revision must be published through its state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_asset_preference_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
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

CREATE FUNCTION carlina.validate_asset_retention_hold_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE h carlina.asset_retention_hold_revisions%ROWTYPE;
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.head_hold_revision_id IS NOT NULL OR NEW.held THEN RAISE EXCEPTION 'retention hold state must initialize inactive' USING ERRCODE='23514'; END IF;
    RETURN NEW;
  END IF;
  IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN RAISE EXCEPTION 'retention hold state must advance one generation' USING ERRCODE='23514'; END IF;
  SELECT * INTO h FROM carlina.asset_retention_hold_revisions WHERE hold_revision_id=NEW.head_hold_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
  IF h.hold_revision_id IS NULL OR h.generation<>NEW.generation OR h.supersedes_hold_revision_id IS DISTINCT FROM OLD.head_hold_revision_id OR NEW.held<>(h.operation='apply') THEN RAISE EXCEPTION 'retention hold state must equal adjacent immutable head' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.validate_asset_trash_projection_epoch_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- Other triggers check the step itself and its event. This one sees to it
  -- that readers get the new state of the photo and that of the trash together.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.trash_library_projection_states p
    WHERE p.library_id=NEW.library_id
      AND p.last_projection_xid=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'asset lifecycle transition requires same-transaction trash projection epoch advance' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

-- `trashed_at` is a presentation/keyset value, not a retention deadline. It must nevertheless be
-- immutable outside an exact lifecycle head transition: otherwise a direct timestamp update could
-- silently reorder a valid cursor.
CREATE FUNCTION carlina.validate_asset_trashed_at_lifecycle_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.trashed_at IS DISTINCT FROM NEW.trashed_at
     AND (NEW.lifecycle_generation<>OLD.lifecycle_generation+1
          OR NEW.state IS NOT DISTINCT FROM OLD.state) THEN
    RAISE EXCEPTION 'asset trashed_at may change only with an exact lifecycle transition' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_capture_date_correction_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first capture date correction cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.capture_date_correction_revisions
        WHERE correction_revision_id = NEW.supersedes_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'capture date correction predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_capture_date_correction_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    head carlina.capture_date_correction_revisions%ROWTYPE;
BEGIN
    IF NEW.head_correction_revision_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT * INTO head FROM carlina.capture_date_correction_revisions
    WHERE correction_revision_id = NEW.head_correction_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
    IF head.generation IS DISTINCT FROM NEW.generation THEN
        RAISE EXCEPTION 'capture date correction state head generation mismatch' USING ERRCODE = '23514';
    END IF;
    IF NEW.active_correction_revision_id IS DISTINCT FROM (CASE WHEN head.captured_local IS NOT NULL THEN head.correction_revision_id END) THEN
        RAISE EXCEPTION 'the active capture date correction must be the head, unless that has no date' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_confirmation_for_file() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM carlina.check_purge_of_file(NEW.asset_id, NEW.library_id, NEW.revision_id, 'trashed', NEW.lifecycle_generation,
        NEW.policy_generation, NEW.hold_generation, NEW.user_id, NEW.session_id);
    RETURN NULL;
END;
$$;

-- A scan also finds photos on this server that somebody has taken out of the trash by hand. Between
-- such a move and now, somebody can have tried to delete the photo for good, so that the numbers of
-- the photo and of its file are not those of the move.
CREATE FUNCTION carlina.validate_found_nextcloud_photo() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    move_id uuid := COALESCE(to_jsonb(NEW)->>'lifecycle_mutation_id', to_jsonb(NEW)->>'mutation_id');
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.source_mutation_intents AS move
        LEFT JOIN carlina.nextcloud_mutation_targets AS target ON target.mutation_id = move.mutation_id
        JOIN carlina.source_assets AS shown ON shown.asset_id = move.asset_id
        JOIN carlina.assets AS photo
          ON photo.asset_id = move.asset_id AND photo.lifecycle_mutation_id = move.mutation_id
        JOIN carlina.source_objects AS file
          ON file.source_object_id = COALESCE(target.source_object_id, shown.source_object_id) AND file.mutation_id = move.mutation_id
        JOIN carlina.asset_lifecycle_events AS event
          ON event.mutation_id = move.mutation_id AND event.generation = photo.lifecycle_generation
        WHERE move.mutation_id = move_id
          AND CASE move.target_kind WHEN 'nextcloud_dav' THEN target.mutation_id IS NOT NULL
                AND photo.lifecycle_generation = move.execution_generation + 2 AND file.mutation_generation = photo.lifecycle_generation
              ELSE move.target_kind = 'local_folder' END
          AND photo.state = 'active' AND file.mutation_state = 'active'
          AND event.transition = 'found' AND event.from_state = 'trashed' AND event.to_state = 'active'
    ) THEN
        RAISE EXCEPTION 'a photo leaves the trash by a restore, or when a scan finds its file' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

-- A file whose photo is deleted for good after it came over from the trash of Nextcloud still names
-- its old Nextcloud trash intent.
CREATE FUNCTION carlina.validate_local_file_transition() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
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

-- A purge that did not happen leaves the photo in the trash, and the photo remembers which purge
-- that was. These checks are about the steps of a purge only, so somebody can still take the photo
-- out of the trash, or delete it for good after all.
CREATE FUNCTION carlina.validate_managed_purge_asset_transition() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record; transition_name text;
BEGIN
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id
     OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.lifecycle_purge_id IS NULL THEN
    RAISE EXCEPTION 'managed purge lifecycle provenance is immutable and generation fenced' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.managed_purge_intents WHERE purge_id=NEW.lifecycle_purge_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'managed purge lifecycle lacks exact intent provenance' USING ERRCODE='23514';
  END IF;
  IF OLD.state='trashed' AND NEW.state='purge_pending'
     AND (OLD.lifecycle_purge_id IS NULL OR EXISTS(SELECT 1 FROM carlina.managed_purge_intents earlier WHERE earlier.purge_id=OLD.lifecycle_purge_id AND earlier.state='rolled_back'))
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested';
  ELSIF OLD.state='purge_pending' AND NEW.state='purged' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NOT NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='completed'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.verified_at IS NULL OR b.state<>'purged')) THEN
    transition_name:='completed';
  ELSIF OLD.state='purge_pending' AND NEW.state='trashed' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='rolled_back'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.delete_started_at IS NOT NULL OR b.state<>'available')) THEN
    transition_name:='rolled_back';
  ELSE
    RAISE EXCEPTION 'managed purge lifecycle transition is not permitted' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=i.purge_id AND e.asset_id=NEW.asset_id AND e.library_id=NEW.library_id AND e.transition=transition_name AND e.generation=NEW.lifecycle_generation AND e.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.'||transition_name AND a.subject_type='managed_purge' AND a.subject_id=i.purge_id::text AND a.outcome='success' AND a.request_id=i.request_id AND (a.details->>'generation')=NEW.lifecycle_generation::text AND a.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.trash_library_projection_states p WHERE p.library_id=NEW.library_id AND p.last_projection_xid=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge lifecycle requires same-transaction event audit and Trash epoch' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_managed_purge_confirmation_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- Predicate checks alone do not serialize a repeatable-read direct-DML
  -- command with a concurrent revoke or hold. Lock the complete authority
  -- witness before evaluating the deferred publication predicate.
  PERFORM 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.session_id AND s.user_id=NEW.user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.revision_id
      AND a.state='trashed' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.lifecycle_generation=NEW.lifecycle_generation AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
    FOR UPDATE OF a FOR SHARE OF r,b,p,h,s,u,m;
  IF NOT FOUND THEN RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE;
  IF FOUND THEN RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.session_id AND s.user_id=NEW.user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.revision_id
      AND a.state='trashed' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.lifecycle_generation=NEW.lifecycle_generation AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
      AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id)
  ) THEN
    RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

-- Events are proof-bearing state-machine facts, not a caller-writable way to satisfy an asset/epoch
-- validator. Each event must be reverse-linked to the matching intent transition and durable worker
-- witness in this transaction.
CREATE FUNCTION carlina.validate_managed_purge_event_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record;
BEGIN
  SELECT * INTO i FROM carlina.managed_purge_intents WHERE purge_id=NEW.purge_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id THEN
    RAISE EXCEPTION 'managed purge event lacks exact intent' USING ERRCODE='23514';
  END IF;
  IF NEW.transition='requested' THEN
    -- The intent publication validator owns the same-xact confirmation, job,
    -- audit, plan and epoch proof.  This reverse-link prevents a standalone
    -- requested event from naming an unrelated intent/asset while avoiding a
    -- fragile dependence on later in-transaction row-version bookkeeping.
    IF NEW.generation<>i.execution_generation OR i.state<>'pending'
       OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=i.asset_id AND a.lifecycle_purge_id=i.purge_id AND a.state='purge_pending' AND a.lifecycle_generation=i.execution_generation) THEN
      RAISE EXCEPTION 'managed purge requested event lacks publication proof' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.transition='delete_started' THEN
    IF NEW.generation<>i.execution_generation OR NEW.failure_code IS NOT NULL OR NOT EXISTS(
      SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.jobs j ON j.job_id=p.delete_started_job_id
      WHERE p.purge_id=i.purge_id AND p.delete_started_at IS NOT NULL AND j.queue='source' AND j.kind='source.purge'
        AND j.idempotency_key='source.purge.'||i.purge_id::text AND p.xmin::text::xid8=pg_current_xact_id() AND j.xmin::text::xid8=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'managed purge delete marker event lacks exact lease proof' USING ERRCODE='23514'; END IF;
  ELSIF NEW.transition IN ('completed','rolled_back','reconcile_required') THEN
    IF i.state<>NEW.transition OR i.completed_at IS NULL OR NEW.generation<>(CASE WHEN NEW.transition='reconcile_required' THEN i.execution_generation ELSE i.execution_generation+1 END) THEN
      RAISE EXCEPTION 'managed purge terminal event lacks exact terminal intent' USING ERRCODE='23514';
    END IF;
  ELSE
    RAISE EXCEPTION 'managed purge event transition is not permitted' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_managed_purge_intent_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  PERFORM 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.created_by_session_id AND s.user_id=NEW.created_by_user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id
      AND a.state='purge_pending' AND a.lifecycle_generation=NEW.execution_generation AND a.lifecycle_purge_id=NEW.purge_id
      AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='purge_pending' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.trashed_at<=clock_timestamp()-interval '30 days' AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
      AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner'
    FOR UPDATE OF a FOR SHARE OF r,b,p,h,s,u,m;
  IF NOT FOUND THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE;
  IF FOUND THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.created_by_session_id AND s.user_id=NEW.created_by_user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id
      AND a.state='purge_pending' AND a.lifecycle_generation=NEW.execution_generation AND a.lifecycle_purge_id=NEW.purge_id
      AND a.source_attachment_generation=0 AND r.state='ready' AND p.generation=NEW.policy_generation AND p.eligibility_enabled
      AND h.generation=NEW.hold_generation AND NOT h.held AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
      AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id)
  ) THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  -- A digest alone is not a confirmation proof.  The exact bound confirmation
  -- must have been live and atomically consumed by this publication; keeping
  -- the update XID prevents direct DML from attaching an old consumed row.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.managed_purge_confirmations c
    WHERE c.token_digest=NEW.confirmation_digest AND c.asset_id=NEW.asset_id AND c.library_id=NEW.library_id
      AND c.revision_id=NEW.observed_revision_id AND c.lifecycle_generation=NEW.execution_generation-1
      AND c.policy_generation=NEW.policy_generation AND c.hold_generation=NEW.hold_generation
      AND c.user_id=NEW.created_by_user_id AND c.session_id=NEW.created_by_session_id
      AND c.created_at<c.expires_at AND c.consumed_at BETWEEN c.created_at AND c.expires_at
      AND c.created_xid<>pg_current_xact_id() AND c.xmin::text::xid8=pg_current_xact_id()
  ) THEN RAISE EXCEPTION 'managed purge intent requires an exact same-transaction consumed confirmation' USING ERRCODE='23514'; END IF;
  -- The private plan must be exactly the complete immutable original history,
  -- not merely a nonempty collection of pending blobs.  This is repeated in
  -- the deferred publication proof so direct SQL cannot publish a partial plan.
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id)
     OR EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (b.state<>'purge_pending' OR b.purpose<>'original'))
     OR EXISTS(
       WITH ids AS (
         SELECT DISTINCT r.blob_id FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
           WHERE r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND b.purpose='original'
         UNION
         SELECT DISTINCT i.blob_id FROM carlina.managed_ingests i JOIN carlina.blobs b ON b.blob_id=i.blob_id AND b.library_id=i.library_id
           WHERE i.asset_id=NEW.asset_id AND i.library_id=NEW.library_id AND b.purpose='original'
       ) SELECT 1 FROM ids WHERE NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND p.blob_id=ids.blob_id)
     )
     OR EXISTS(
       SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND NOT EXISTS(
         SELECT 1 FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND r.blob_id=p.blob_id AND b.purpose='original'
         UNION ALL
         SELECT 1 FROM carlina.managed_ingests i JOIN carlina.blobs b ON b.blob_id=i.blob_id AND b.library_id=i.library_id WHERE i.asset_id=NEW.asset_id AND i.library_id=NEW.library_id AND i.blob_id=p.blob_id AND b.purpose='original'
       )
     ) THEN
    RAISE EXCEPTION 'managed purge intent requires complete pending tombstone plan' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||NEW.purge_id::text AND j.payload=jsonb_build_object('purge_id',NEW.purge_id::text) AND j.state='queued' AND j.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction source purge job' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=NEW.purge_id AND e.transition='requested' AND e.generation=NEW.execution_generation AND e.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction requested event' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=NEW.created_by_user_id AND a.actor_session_id=NEW.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.requested' AND a.subject_type='managed_purge' AND a.subject_id=NEW.purge_id::text AND a.outcome='success' AND a.request_id=NEW.request_id AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_managed_purge_intent_terminal() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE expected_generation bigint; expected_event text;
BEGIN
  IF NEW.state=OLD.state THEN RETURN NULL; END IF;
  IF NOT ((OLD.state='pending' AND NEW.state IN ('completed','rolled_back','reconcile_required')) OR (OLD.state='reconcile_required' AND NEW.state='completed'))
     OR NEW.completed_at IS NULL THEN
    RAISE EXCEPTION 'managed purge terminal intent transition is not permitted' USING ERRCODE='23514';
  END IF;
  expected_event:=NEW.state;
  expected_generation:=CASE WHEN NEW.state='reconcile_required' THEN NEW.execution_generation ELSE NEW.execution_generation+1 END;
  IF NEW.state='completed' AND (EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (p.verified_at IS NULL OR b.state<>'purged'))
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='purged' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=expected_generation AND a.purged_at IS NOT NULL)) THEN
    RAISE EXCEPTION 'managed purge completion lacks complete tombstone plan' USING ERRCODE='23514';
  END IF;
  IF NEW.state='rolled_back' AND (EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (p.delete_started_at IS NOT NULL OR b.state<>'available'))
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='trashed' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=expected_generation AND a.purged_at IS NULL)) THEN
    RAISE EXCEPTION 'managed purge rollback lacks untouched available plan' USING ERRCODE='23514';
  END IF;
  IF NEW.state='reconcile_required' AND (NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND p.delete_started_at IS NOT NULL)
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='purge_pending' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=NEW.execution_generation)) THEN
    RAISE EXCEPTION 'managed purge reconciliation lacks causal marker' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=NEW.purge_id AND e.transition=expected_event AND e.generation=expected_generation AND e.failure_code IS NOT DISTINCT FROM NEW.failure_code AND e.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=NEW.created_by_user_id AND a.actor_session_id=NEW.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.'||expected_event AND a.subject_type='managed_purge' AND a.subject_id=NEW.purge_id::text AND a.request_id=NEW.request_id AND a.xmin::text::xid8=pg_current_xact_id())
     OR (NEW.state IN ('completed','rolled_back') AND NOT EXISTS(SELECT 1 FROM carlina.trash_library_projection_states p WHERE p.library_id=NEW.library_id AND p.last_projection_xid=pg_current_xact_id()))
     OR NOT EXISTS(SELECT 1 FROM carlina.jobs j JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=j.attempt_count WHERE j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||NEW.purge_id::text AND j.state IN ('succeeded','dead','cancelled') AND j.xmin::text::xid8=pg_current_xact_id() AND ja.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge terminal intent requires exact event audit epoch and terminal job' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_managed_purge_plan_marker() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.delete_started_at IS NULL AND NEW.delete_started_at IS NOT NULL THEN
    IF NOT EXISTS(
      SELECT 1 FROM carlina.managed_purge_intents i
      JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
      JOIN carlina.jobs j ON j.job_id=NEW.delete_started_job_id
      JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=NEW.delete_started_attempt AND ja.lease_token=NEW.delete_started_lease_token
      WHERE i.purge_id=NEW.purge_id AND a.lifecycle_purge_id=i.purge_id AND a.state='purge_pending' AND a.lifecycle_generation=i.execution_generation
        AND j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||i.purge_id::text
        AND j.state='running' AND j.lease_token=NEW.delete_started_lease_token AND j.attempt_count=NEW.delete_started_attempt
        AND j.lease_expires_at>clock_timestamp() AND j.cancel_requested_at IS NULL AND ja.status='running'
        AND j.xmin::text::xid8=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'managed purge marker requires exact live heartbeated lease' USING ERRCODE='23514'; END IF;
  END IF;
  IF OLD.verified_at IS NULL AND NEW.verified_at IS NOT NULL AND NOT (
    EXISTS(
      SELECT 1 FROM carlina.jobs j JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=NEW.delete_started_attempt AND ja.lease_token=NEW.delete_started_lease_token
      WHERE j.job_id=NEW.delete_started_job_id AND j.queue='source' AND j.kind='source.purge' AND j.lease_token=NEW.delete_started_lease_token AND j.xmin::text::xid8=pg_current_xact_id()
    ) OR EXISTS(
      SELECT 1 FROM carlina.managed_purge_intents i JOIN carlina.jobs j ON j.idempotency_key='source.purge.'||i.purge_id::text
      WHERE i.purge_id=NEW.purge_id AND j.queue='source' AND j.kind='source.purge' AND j.xmin::text::xid8=pg_current_xact_id()
    )
  ) THEN RAISE EXCEPTION 'managed purge verification requires exact current or recovery lease proof' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_credential_hold() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t JOIN carlina.connector_credentials c ON c.credential_id=NEW.credential_id AND c.connector_account_id=t.connector_account_id AND c.secret_kind='app_password' WHERE t.mutation_id=NEW.mutation_id AND t.credential_id=NEW.credential_id) THEN
    RAISE EXCEPTION 'nextcloud credential hold must name its immutable target credential' USING ERRCODE='23514';
  END IF;
  IF NEW.released_at IS NULL THEN RETURN NULL; END IF;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_intents i
    JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
    JOIN carlina.jobs j ON j.queue='source' AND j.kind='source.mutation' AND j.idempotency_key='source.mutation.'||i.mutation_id::text
    JOIN carlina.nextcloud_mutation_remote_states rs ON rs.mutation_id=i.mutation_id
    WHERE i.mutation_id=NEW.mutation_id AND i.target_kind='nextcloud_dav'
      AND a.lifecycle_mutation_id=i.mutation_id AND a.lifecycle_generation=i.execution_generation+1
      AND a.state=CASE i.operation WHEN 'trash' THEN CASE WHEN rs.state='verified' THEN 'trashed' ELSE 'active' END ELSE CASE WHEN rs.state='verified' THEN 'active' ELSE 'trashed' END END
      AND rs.state IN ('verified','not_applied','not_sent','given_up') AND j.state IN ('succeeded','dead','cancelled')
  ) THEN RAISE EXCEPTION 'nextcloud credential hold release requires exact terminal lifecycle and job' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

-- The private target of the request and its first state have to be there in the same transaction.
CREATE FUNCTION carlina.validate_nextcloud_mutation_intent_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.target_kind='nextcloud_dav' AND (
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t WHERE t.mutation_id=NEW.mutation_id) OR
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states s WHERE s.mutation_id=NEW.mutation_id AND s.state='not_sent' AND s.generation=0) OR
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=h.mutation_id AND t.credential_id=h.credential_id WHERE h.mutation_id=NEW.mutation_id AND h.released_at IS NULL)
  ) THEN RAISE EXCEPTION 'nextcloud source mutation requires same-transaction private target and remote state' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_object_transition() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record; expected_state text; remote_state text;
BEGIN
  IF NEW.mutation_generation<>OLD.mutation_generation+1 THEN RAISE EXCEPTION 'source object mutation must advance exact generation' USING ERRCODE='23514'; END IF;
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.target_kind<>'nextcloud_dav' THEN RAISE EXCEPTION 'source object mutation lacks nextcloud intent' USING ERRCODE='23514'; END IF;
  SELECT state INTO remote_state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=i.mutation_id FOR SHARE;
  expected_state:=CASE
    WHEN NEW.mutation_generation=i.execution_generation THEN CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
    WHEN remote_state='verified' THEN CASE i.operation WHEN 'trash' THEN 'trashed' ELSE 'active' END
    WHEN remote_state IN ('not_sent','not_applied','given_up') THEN CASE i.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END
    ELSE NULL END;
  IF NEW.mutation_state<>expected_state OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t WHERE t.mutation_id=i.mutation_id AND t.source_object_id=NEW.source_object_id AND t.source_binding_id=NEW.source_binding_id) THEN RAISE EXCEPTION 'source object mutation transition is unlinked' USING ERRCODE='23514'; END IF;
  IF NEW.mutation_generation=i.execution_generation+1 AND remote_state NOT IN ('verified','not_sent','not_applied','given_up') THEN RAISE EXCEPTION 'source object terminal mutation requires verified remote truth or definite no-effect rollback' USING ERRCODE='23514'; END IF;
  IF NEW.mutation_generation=i.execution_generation+1 AND i.operation='restore' AND remote_state='verified' AND NEW.state<>'missing' THEN RAISE EXCEPTION 'restored source object must await fresh root and selection requalification' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_evidence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record; target record;
BEGIN
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.target_kind<>'nextcloud_dav' OR NOT ((i.operation='trash' AND NEW.evidence_kind IN ('trashbin_verified','source_present_verified')) OR (i.operation='restore' AND NEW.evidence_kind IN ('restore_verified','trash_present_verified'))) THEN RAISE EXCEPTION 'nextcloud remote evidence has invalid immutable provenance' USING ERRCODE='23514'; END IF;
  SELECT * INTO target FROM carlina.nextcloud_mutation_targets WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR NEW.remote_file_id<>target.file_id THEN RAISE EXCEPTION 'nextcloud remote evidence must retain the pinned file identity' USING ERRCODE='23514'; END IF;
  -- Only a successful restore is allowed to observe a fresh location/ETag/
  -- modified witness. Every trash or definite-no-effect proof must describe
  -- the exact immutable source target it claims was observed.
  IF NEW.evidence_kind<>'restore_verified' AND (
    NEW.observed_path<>target.source_path OR NEW.observed_name<>target.source_name OR
    NEW.observed_etag<>target.source_etag OR NEW.observed_byte_length<>target.source_byte_length OR
    NEW.observed_media_type<>target.source_media_type OR
    NEW.observed_modified_at IS DISTINCT FROM target.source_modified_at OR
    NEW.observed_permissions<>target.source_permissions
  ) THEN RAISE EXCEPTION 'nextcloud pre-effect evidence must retain pinned source facts' USING ERRCODE='23514'; END IF;
  IF NEW.evidence_kind<>'restore_verified' AND position('D' in upper(NEW.observed_permissions))=0 THEN RAISE EXCEPTION 'nextcloud no-effect and trash evidence requires delete permission' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states rs WHERE rs.mutation_id=NEW.mutation_id AND ((rs.state='verified' AND NEW.evidence_kind IN ('trashbin_verified','restore_verified')) OR (rs.state='not_applied' AND NEW.evidence_kind IN ('source_present_verified','trash_present_verified'))) AND rs.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'nextcloud remote evidence requires same-transaction terminal remote truth' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

-- A terminal remote state without its immutable same-transaction evidence is an orphaned assertion
-- of external truth. Keep the reverse edge in addition to the evidence trigger below, so direct
-- state DML cannot wedge a pending asset in verified/not_applied.
CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE expected_kind text;
BEGIN
  IF NEW.state NOT IN ('verified','not_applied') THEN RETURN NULL; END IF;
  SELECT CASE WHEN i.operation='trash' THEN CASE WHEN NEW.state='verified' THEN 'trashbin_verified' ELSE 'source_present_verified' END ELSE CASE WHEN NEW.state='verified' THEN 'restore_verified' ELSE 'trash_present_verified' END END INTO expected_kind FROM carlina.source_mutation_intents i WHERE i.mutation_id=NEW.mutation_id;
  IF expected_kind IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=NEW.mutation_id AND e.evidence_kind=expected_kind AND e.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'nextcloud terminal remote state requires matching same-transaction evidence' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

-- nextcloud_mutation_remote_shape already says which times belong to which state.
CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'not_sent' OR NEW.generation <> 0 THEN
            RAISE EXCEPTION 'nextcloud mutation remote state must initialize not_sent' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.mutation_id <> OLD.mutation_id OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'nextcloud remote state requires one CAS generation step' USING ERRCODE = '23514';
    END IF;
    IF OLD.state = 'not_sent' AND NEW.state = 'request_started' AND EXISTS (
        SELECT FROM carlina.jobs AS job
        JOIN carlina.job_attempts AS attempt
          ON attempt.job_id = job.job_id AND attempt.attempt_number = NEW.request_started_attempt
         AND attempt.lease_token = NEW.request_started_lease_token AND attempt.status = 'running'
        WHERE job.job_id = NEW.request_started_job_id AND job.queue = 'source' AND job.kind = 'source.mutation'
          AND job.idempotency_key = 'source.mutation.' || NEW.mutation_id::text
          AND job.state = 'running' AND job.lease_token = NEW.request_started_lease_token
    ) THEN
        RETURN NEW;
    END IF;
    -- Nextcloud refused the request. Only the attempt that sent it can know that.
    IF OLD.state = 'request_started' AND NEW.state = 'not_sent' AND EXISTS (
        SELECT FROM carlina.jobs AS job
        WHERE job.job_id = OLD.request_started_job_id AND job.state = 'running'
          AND job.lease_token = OLD.request_started_lease_token
    ) THEN
        RETURN NEW;
    END IF;
    IF OLD.state IN ('request_started', 'reconcile_required')
       AND NEW.request_started_at = OLD.request_started_at
       AND NEW.request_started_job_id = OLD.request_started_job_id
       AND NEW.request_started_attempt = OLD.request_started_attempt
       AND NEW.request_started_lease_token = OLD.request_started_lease_token
       AND (
           NEW.state IN ('reconcile_required', 'verified')
           -- A younger request may still take effect.
           OR (NEW.state IN ('not_applied', 'given_up')
               AND NEW.request_started_at <= clock_timestamp() - interval '10 minutes')
           -- Without the account nobody can ask any more.
           OR (NEW.state = 'given_up' AND EXISTS (
               SELECT FROM carlina.nextcloud_mutation_targets AS target
               JOIN carlina.connector_accounts AS account
                 ON account.connector_account_id = target.connector_account_id
               WHERE target.mutation_id = NEW.mutation_id AND account.state = 'revoked'
           ))
       ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'nextcloud remote state transition is invalid or rewinds remote truth' USING ERRCODE = '23514';
END;
$$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_request_started() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.state<>'request_started' THEN RETURN NULL; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=i.mutation_id JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id JOIN carlina.source_assets sa ON sa.asset_id=i.asset_id AND sa.library_id=i.library_id AND sa.source_object_id=t.source_object_id AND sa.source_binding_id=t.source_binding_id AND sa.source_grant_id=t.source_grant_id AND sa.connector_account_id=t.connector_account_id JOIN carlina.source_objects so ON so.source_object_id=t.source_object_id AND so.source_binding_id=t.source_binding_id AND so.library_id=t.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=t.source_binding_id AND sb.library_id=t.library_id JOIN carlina.source_grants sg ON sg.source_grant_id=t.source_grant_id AND sg.connector_account_id=t.connector_account_id AND sg.library_id=t.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=t.selection_policy_id AND sp.source_binding_id=t.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=t.source_object_id AND sd.source_binding_id=t.source_binding_id AND sd.policy_id=t.selection_policy_id JOIN carlina.connector_credentials c ON c.credential_id=t.credential_id AND c.connector_account_id=t.connector_account_id AND c.secret_kind='app_password' JOIN carlina.nextcloud_mutation_credential_holds h ON h.mutation_id=t.mutation_id AND h.credential_id=t.credential_id AND h.released_at IS NULL WHERE i.mutation_id=NEW.mutation_id AND i.target_kind='nextcloud_dav' AND a.lifecycle_mutation_id=i.mutation_id AND a.lifecycle_generation=i.execution_generation AND a.current_revision_id=i.observed_revision_id AND a.source_attachment_generation=t.source_attachment_generation AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END AND so.mutation_id=i.mutation_id AND so.mutation_generation=i.execution_generation AND so.mutation_state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END AND so.identity_kind='fileid' AND so.external_id='fileid:'||t.file_id AND so.path=t.source_path AND so.name=t.source_name AND so.etag=t.source_etag AND so.content_length=t.source_byte_length AND so.media_type=t.source_media_type AND so.modified_at IS NOT DISTINCT FROM t.source_modified_at AND so.permissions=t.source_permissions AND sb.state='active' AND sb.authority_revision=t.binding_authority_revision AND sb.active_policy_id=t.selection_policy_id AND sb.selection_generation=t.selection_generation AND sp.definition_digest=t.selection_digest AND sd.action='include' AND sg.state='active' AND sg.grant_revision=t.grant_revision AND c.state IN ('active','superseded')) THEN RAISE EXCEPTION 'nextcloud request_started requires exact pending source and authority heads' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_target() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record;
BEGIN
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.target_kind<>'nextcloud_dav' OR i.library_id<>NEW.library_id THEN
    RAISE EXCEPTION 'nextcloud target must name its exact nextcloud source-mutation intent' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.connector_credentials c WHERE c.credential_id=NEW.credential_id AND c.connector_account_id=NEW.connector_account_id AND c.secret_kind='app_password' AND c.state='active') THEN
    RAISE EXCEPTION 'nextcloud target must pin an exact active credential at command publication' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h WHERE h.mutation_id=NEW.mutation_id AND h.credential_id=NEW.credential_id AND h.released_at IS NULL) THEN
    RAISE EXCEPTION 'nextcloud target must publish its exact unreleased credential hold' USING ERRCODE='23514';
  END IF;
  IF (i.operation='trash' AND NEW.restore_from_mutation_id IS NOT NULL) OR (i.operation='restore' AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents prior JOIN carlina.nextcloud_mutation_remote_states ps ON ps.mutation_id=prior.mutation_id AND ps.state='verified' JOIN carlina.nextcloud_mutation_remote_evidence pe ON pe.mutation_id=prior.mutation_id AND pe.evidence_kind='trashbin_verified' WHERE prior.mutation_id=NEW.restore_from_mutation_id AND prior.asset_id=i.asset_id AND prior.operation='trash' AND prior.target_kind='nextcloud_dav')) THEN RAISE EXCEPTION 'nextcloud restore target must reference verified prior trash evidence' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.assets a ON a.asset_id=sa.asset_id AND a.library_id=sa.library_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.source_binding_id=sa.source_binding_id AND sd.policy_id=NEW.selection_policy_id WHERE sa.asset_id=i.asset_id AND sa.library_id=i.library_id AND sa.source_object_id=NEW.source_object_id AND sa.source_binding_id=NEW.source_binding_id AND sa.source_grant_id=NEW.source_grant_id AND sa.connector_account_id=NEW.connector_account_id AND ca.user_id=i.created_by_user_id AND sd.action='include' AND so.mutation_generation=i.execution_generation AND a.lifecycle_generation=i.execution_generation) THEN
    RAISE EXCEPTION 'nextcloud target must name exact source attachment' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_nextcloud_mutation_target_head() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NOT EXISTS(
    SELECT 1 FROM carlina.source_bindings sb
    JOIN carlina.source_grants sg ON sg.source_grant_id=NEW.source_grant_id AND sg.connector_account_id=NEW.connector_account_id AND sg.library_id=NEW.library_id
    JOIN carlina.source_selection_policies sp ON sp.policy_id=NEW.selection_policy_id AND sp.source_binding_id=NEW.source_binding_id
    JOIN carlina.source_selection_decisions sd ON sd.source_object_id=NEW.source_object_id AND sd.source_binding_id=NEW.source_binding_id AND sd.policy_id=NEW.selection_policy_id
    WHERE sb.source_binding_id=NEW.source_binding_id AND sb.library_id=NEW.library_id
      AND sb.active_policy_id=NEW.selection_policy_id AND sb.selection_generation=NEW.selection_generation AND sp.definition_digest=NEW.selection_digest
      AND sb.authority_revision=NEW.binding_authority_revision AND sg.grant_revision=NEW.grant_revision AND sd.action='include'
  ) THEN RAISE EXCEPTION 'nextcloud mutation target must pin exact current selection and successor authority head' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

-- The event, the audit log and the state of the photo are checked with the photo.
CREATE FUNCTION carlina.validate_purge_of_file() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM carlina.check_purge_of_file(NEW.asset_id, NEW.library_id, NEW.observed_revision_id, 'purge_pending', NEW.execution_generation,
        NEW.policy_generation, NEW.hold_generation, NEW.created_by_user_id, NEW.created_by_session_id);
    IF NOT EXISTS (
        SELECT FROM carlina.managed_purge_confirmations AS answer
        WHERE answer.token_digest = NEW.confirmation_digest AND answer.asset_id = NEW.asset_id AND answer.revision_id = NEW.observed_revision_id
          AND answer.lifecycle_generation = NEW.execution_generation - 1
          AND answer.policy_generation = NEW.policy_generation AND answer.hold_generation = NEW.hold_generation
          AND answer.user_id = NEW.created_by_user_id AND answer.session_id = NEW.created_by_session_id
          AND answer.consumed_at BETWEEN answer.created_at AND answer.expires_at
          AND answer.created_xid <> pg_current_xact_id() AND answer.xmin::text::xid8 = pg_current_xact_id()
    ) OR EXISTS (SELECT FROM carlina.managed_purge_plan_items WHERE purge_id = NEW.purge_id)
      OR NOT EXISTS (SELECT FROM carlina.assets WHERE asset_id = NEW.asset_id AND lifecycle_purge_id = NEW.purge_id)
      OR NOT EXISTS (
        SELECT FROM carlina.jobs
        WHERE queue = 'source' AND kind = 'source.purge' AND idempotency_key = 'source.purge.' || NEW.purge_id::text
          AND payload = jsonb_build_object('purge_id', NEW.purge_id::text) AND state = 'queued' AND xmin::text::xid8 = pg_current_xact_id()
    ) THEN
        RAISE EXCEPTION 'a file is deleted for good only with a confirmation that was just used, by its own job' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_retention_hold_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE s carlina.asset_retention_hold_states%ROWTYPE;
BEGIN
  SELECT * INTO s FROM carlina.asset_retention_hold_states WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id;
  IF s.asset_id IS NULL OR s.generation<>NEW.generation OR s.head_hold_revision_id<>NEW.hold_revision_id THEN RAISE EXCEPTION 'retention hold revision requires exact state head publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_retention_library_policy_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE h carlina.retention_library_policy_revisions%ROWTYPE;
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.head_policy_revision_id IS NOT NULL OR NOT NEW.eligibility_enabled OR NEW.retention_days<>30 THEN RAISE EXCEPTION 'retention policy state must initialize at fixed default' USING ERRCODE='23514'; END IF;
    RETURN NEW;
  END IF;
  IF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 OR NEW.retention_days<>30 THEN RAISE EXCEPTION 'retention policy state must advance one generation' USING ERRCODE='23514'; END IF;
  SELECT * INTO h FROM carlina.retention_library_policy_revisions WHERE policy_revision_id=NEW.head_policy_revision_id AND library_id=NEW.library_id;
  IF h.policy_revision_id IS NULL OR h.generation<>NEW.generation OR h.supersedes_policy_revision_id IS DISTINCT FROM OLD.head_policy_revision_id OR h.eligibility_enabled IS DISTINCT FROM NEW.eligibility_enabled THEN RAISE EXCEPTION 'retention policy state must equal adjacent immutable head' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.validate_retention_policy_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE s carlina.retention_library_policy_states%ROWTYPE;
BEGIN
  SELECT * INTO s FROM carlina.retention_library_policy_states WHERE library_id=NEW.library_id;
  IF s.library_id IS NULL OR s.generation<>NEW.generation OR s.head_policy_revision_id<>NEW.policy_revision_id THEN RAISE EXCEPTION 'retention policy revision requires exact state head publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

-- A photo is in the trash after it was moved there, and also after a restore that failed.
CREATE FUNCTION carlina.validate_retention_projection_event() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE actor_user uuid; actor_session uuid; operation_name text; subject text; event_type_name text; g bigint; observed_revision uuid; target_live boolean;
BEGIN
  IF NEW.event_kind='policy' THEN
    SELECT created_by_user_id,created_by_session_id,'set',policy_revision_id::text,generation INTO actor_user,actor_session,operation_name,subject,g FROM carlina.retention_library_policy_revisions WHERE policy_revision_id=NEW.policy_revision_id AND library_id=NEW.library_id;
    event_type_name:='retention.policy.set';
  ELSE
    SELECT created_by_user_id,created_by_session_id,operation,hold_revision_id::text,generation,observed_revision_id INTO actor_user,actor_session,operation_name,subject,g,observed_revision FROM carlina.asset_retention_hold_revisions WHERE hold_revision_id=NEW.hold_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    event_type_name:='retention.hold.'||operation_name;
    -- A hold is a Trash-surface command, not general asset metadata. Reprove
    -- the exact current lifecycle/source authority here so direct DML cannot
    -- publish a syntactically coherent head for active, stale or revoked data.
    SELECT TRUE INTO target_live FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
      WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=observed_revision AND a.state IN ('trash_pending','trashed','restore_pending') AND r.state='ready' AND b.state='available' AND a.source_attachment_generation=0 AND b.purpose='original' AND NOT EXISTS(SELECT 1 FROM carlina.source_assets managed_source WHERE managed_source.asset_id=a.asset_id AND managed_source.library_id=a.library_id)
      FOR SHARE OF a,r,b;
    IF target_live IS DISTINCT FROM TRUE THEN
      SELECT TRUE INTO target_live FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
        JOIN carlina.source_assets sa ON sa.asset_id=a.asset_id AND sa.library_id=a.library_id
        JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
        JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
        JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
        JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
        JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
        JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=sa.library_id AND owner_membership.user_id=ca.user_id
        JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active'
        JOIN carlina.source_selection_policies policy ON policy.policy_id=sb.active_policy_id AND policy.source_binding_id=sb.source_binding_id
        JOIN carlina.source_selection_decisions decision ON decision.source_object_id=so.source_object_id AND decision.policy_id=policy.policy_id AND decision.source_binding_id=sb.source_binding_id
        JOIN carlina.source_mutation_intents intent ON intent.mutation_id=a.lifecycle_mutation_id AND intent.target_kind='nextcloud_dav'
        WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=observed_revision AND a.state IN ('trash_pending','trashed','restore_pending') AND r.state='ready' AND b.state='available'
          AND so.mutation_id=intent.mutation_id AND so.mutation_generation=a.lifecycle_generation
          AND ((a.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND intent.execution_generation+1=a.lifecycle_generation))
          AND sb.state='active' AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND decision.action='include'
        FOR SHARE OF a,r,b,sa,so,sb,sg,ca,owner_user,owner_membership,credential,policy,decision,intent;
    END IF;
    IF target_live IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'retention hold publication requires exact current Trash source authority' USING ERRCODE='23514'; END IF;
  END IF;
  IF actor_user IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=s.user_id WHERE s.session_id=actor_session AND s.user_id=actor_user AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner' FOR SHARE OF s,u,m) THEN RAISE EXCEPTION 'retention publication requires live owner session authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=actor_user AND a.actor_session_id=actor_session AND a.library_id=NEW.library_id AND a.event_type=event_type_name AND a.subject_type='retention' AND a.subject_id=subject AND a.outcome='success' AND (a.details->>'generation')=g::text AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'retention publication requires matching same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_source_materialization_mutation_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state = 'cached' AND EXISTS (
        SELECT FROM carlina.source_objects AS file
        WHERE file.source_object_id = NEW.source_object_id AND file.mutation_state <> 'active'
    ) THEN
        RAISE EXCEPTION 'source materialization may not publish while object mutation is pending or trashed' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_source_mutation_asset_initial_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.state<>'active' OR NEW.lifecycle_generation<>0 OR NEW.lifecycle_mutation_id IS NOT NULL OR NEW.trashed_at IS NOT NULL THEN
    RAISE EXCEPTION 'assets must initialize active without source-mutation lifecycle state' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_source_mutation_asset_transition() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record; transition_name text; expected_to text; expected_from text; managed_original boolean; source_ok boolean;
BEGIN
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition must advance exactly one fenced generation without replacing its revision' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.lifecycle_mutation_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition lacks exact mutation provenance' USING ERRCODE='23514';
  END IF;
  IF NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested'; expected_from:=CASE i.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END; expected_to:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END;
  ELSIF NEW.lifecycle_generation=i.execution_generation+1 THEN
    transition_name:=CASE WHEN NEW.state IN ('active','trashed') AND NEW.state<>CASE i.operation WHEN 'trash' THEN 'trashed' ELSE 'active' END THEN 'rolled_back' ELSE 'completed' END;
    expected_from:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END; expected_to:=NEW.state;
  ELSE RAISE EXCEPTION 'asset lifecycle generation does not belong to mutation intent' USING ERRCODE='23514'; END IF;
  IF OLD.state<>expected_from OR NEW.state<>expected_to OR NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.asset_id=NEW.asset_id AND e.generation=NEW.lifecycle_generation AND e.mutation_id=i.mutation_id AND e.transition=transition_name AND e.from_state=OLD.state AND e.to_state=NEW.state AND e.observed_revision_id=NEW.current_revision_id) THEN
    RAISE EXCEPTION 'asset lifecycle publication is unlinked or rewinds state' USING ERRCODE='23514';
  END IF;
  IF i.target_kind='managed_original' THEN
    SELECT TRUE INTO managed_original FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.revision_id=NEW.current_revision_id AND r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND r.state='ready' AND b.state='available' AND b.purpose='original' FOR SHARE OF r,b;
    IF managed_original IS DISTINCT FROM TRUE OR NEW.source_attachment_generation<>0 OR EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN RAISE EXCEPTION 'source mutation requires current managed original authority' USING ERRCODE='23514'; END IF;
  ELSIF i.target_kind='nextcloud_dav' THEN
    SELECT TRUE INTO source_ok
    FROM carlina.nextcloud_mutation_targets t
    JOIN carlina.source_assets sa ON sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND sa.source_object_id=t.source_object_id AND sa.source_binding_id=t.source_binding_id AND sa.source_grant_id=t.source_grant_id AND sa.connector_account_id=t.connector_account_id
    JOIN carlina.source_objects so ON so.source_object_id=t.source_object_id AND so.source_binding_id=t.source_binding_id AND so.library_id=t.library_id
    JOIN carlina.source_bindings sb ON sb.source_binding_id=t.source_binding_id AND sb.library_id=t.library_id AND sb.kind='nextcloud_dav'
    JOIN carlina.source_grants sg ON sg.source_grant_id=t.source_grant_id AND sg.connector_account_id=t.connector_account_id AND sg.library_id=t.library_id
    JOIN carlina.connector_accounts ca ON ca.connector_account_id=t.connector_account_id
    JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
    JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=t.library_id AND owner_membership.user_id=ca.user_id
    JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password'
    WHERE t.mutation_id=i.mutation_id AND t.library_id=NEW.library_id AND t.source_attachment_generation=NEW.source_attachment_generation
      AND so.identity_kind='fileid' AND (
        (i.operation='trash' OR transition_name<>'completed') AND so.external_id='fileid:'||t.file_id AND so.path=t.source_path AND so.name=t.source_name AND so.etag=t.source_etag AND so.content_length=t.source_byte_length AND so.media_type=t.source_media_type AND so.modified_at IS NOT DISTINCT FROM t.source_modified_at AND so.permissions=t.source_permissions
        OR
        (i.operation='restore' AND transition_name='completed' AND EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=i.mutation_id AND e.evidence_kind='restore_verified' AND (((sg.root_path='/' OR e.observed_path=sg.root_path OR left(e.observed_path,length(sg.root_path)+1)=sg.root_path||'/') AND so.external_id='fileid:'||e.remote_file_id AND so.path=e.observed_path AND so.name=e.observed_name AND so.etag=e.observed_etag AND so.content_length=e.observed_byte_length AND so.media_type=e.observed_media_type AND so.modified_at IS NOT DISTINCT FROM e.observed_modified_at AND so.permissions=e.observed_permissions) OR ((sg.root_path<>'/' AND e.observed_path<>sg.root_path AND left(e.observed_path,length(sg.root_path)+1)<>sg.root_path||'/') AND so.external_id='fileid:'||t.file_id AND so.path=t.source_path AND so.name=t.source_name AND so.etag=t.source_etag AND so.content_length=t.source_byte_length AND so.media_type=t.source_media_type AND so.modified_at IS NOT DISTINCT FROM t.source_modified_at AND so.permissions=t.source_permissions))))
      )
      AND so.mutation_id=i.mutation_id AND so.mutation_generation=NEW.lifecycle_generation AND so.mutation_state=CASE NEW.state WHEN 'trash_pending' THEN 'trash_pending' WHEN 'restore_pending' THEN 'restore_pending' WHEN 'trashed' THEN 'trashed' ELSE 'active' END
      AND (transition_name<>'requested' OR (sb.state='active' AND sb.authority_revision=t.binding_authority_revision AND sg.state='active' AND sg.grant_revision=t.grant_revision AND ca.state='active' AND coalesce(ca.capabilities #>> '{files,undelete}','false')='true' AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND credential.state='active' AND EXISTS(SELECT 1 FROM carlina.source_selection_decisions sd WHERE sd.source_object_id=t.source_object_id AND sd.source_binding_id=t.source_binding_id AND sd.policy_id=t.selection_policy_id AND sd.action='include')))
    FOR SHARE OF sa,so,sb,sg,ca,owner_user,owner_membership,credential;
    IF source_ok IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'nextcloud mutation requires exact live pinned source authority' USING ERRCODE='23514'; END IF;
    IF transition_name='completed' AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states rs WHERE rs.mutation_id=i.mutation_id AND rs.state='verified') THEN RAISE EXCEPTION 'nextcloud terminal lifecycle requires verified remote truth' USING ERRCODE='23514'; END IF;
    IF transition_name='completed' AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=i.mutation_id AND e.evidence_kind=CASE i.operation WHEN 'trash' THEN 'trashbin_verified' ELSE 'restore_verified' END) THEN RAISE EXCEPTION 'nextcloud terminal lifecycle requires exact remote evidence' USING ERRCODE='23514'; END IF;
    IF transition_name='rolled_back' AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states rs WHERE rs.mutation_id=i.mutation_id AND (rs.state IN ('not_sent','given_up') OR (rs.state='not_applied' AND EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=i.mutation_id AND e.evidence_kind=CASE i.operation WHEN 'trash' THEN 'source_present_verified' ELSE 'trash_present_verified' END)))) THEN RAISE EXCEPTION 'nextcloud rollback requires definite no-effect remote truth' USING ERRCODE='23514'; END IF;
  ELSIF i.target_kind='local_folder' THEN
    PERFORM FROM carlina.source_assets AS shown
      JOIN carlina.source_objects AS file ON file.source_object_id=shown.source_object_id
      JOIN carlina.source_bindings AS source ON source.source_binding_id=file.source_binding_id
      WHERE shown.asset_id=NEW.asset_id AND shown.library_id=NEW.library_id AND file.mutation_id=i.mutation_id AND file.mutation_state=NEW.state
        AND (transition_name<>'requested' OR (source.state='active' AND source.may_change))
      FOR SHARE OF shown,file,source;
    IF NOT FOUND THEN RAISE EXCEPTION 'a photo moves together with its file, and only in a folder that may change' USING ERRCODE='23514'; END IF;
  ELSE RAISE EXCEPTION 'unknown source mutation target' USING ERRCODE='23514'; END IF;
  IF transition_name='requested' AND NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE s.session_id=i.created_by_session_id AND s.user_id=i.created_by_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF s,u,m) THEN
    RAISE EXCEPTION 'source mutation request requires live session contributor authority' USING ERRCODE='23514';
  END IF;
  IF i.target_kind='managed_original' AND transition_name='completed' AND NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE u.user_id=i.created_by_user_id AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF u,m) THEN
    RAISE EXCEPTION 'source mutation terminal publication requires live durable contributor authority' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='source_mutation.'||i.operation AND a.subject_type='source_mutation' AND a.subject_id=i.mutation_id::text AND a.outcome='success' AND a.request_id=i.request_id AND a.details=jsonb_build_object('operation',i.operation,'transition',transition_name,'generation',NEW.lifecycle_generation) AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'source mutation publication requires matching same-transaction audit' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_source_mutation_event_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id AND a.lifecycle_generation=NEW.generation AND a.lifecycle_mutation_id=NEW.mutation_id AND a.state=NEW.to_state) THEN
    RAISE EXCEPTION 'source mutation lifecycle event requires exact asset publication' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

-- A photo on its way to the trash or back needs a job that brings it there. One that goes with its
-- folder has no job, and the move of the folder takes the place of that.
CREATE FUNCTION carlina.validate_source_mutation_intent_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NOT EXISTS (
    SELECT FROM carlina.asset_lifecycle_events AS event
    WHERE event.mutation_id = NEW.mutation_id AND event.transition = 'requested' AND event.generation = NEW.execution_generation
      AND event.operation = NEW.operation AND event.observed_revision_id = NEW.observed_revision_id
  ) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact requested lifecycle publication' USING ERRCODE = '23514';
  END IF;
  IF EXISTS (
    SELECT FROM carlina.source_assets AS shown
    JOIN carlina.source_objects AS file USING (source_object_id)
    JOIN carlina.file_moves AS move ON move.source_binding_id = file.source_binding_id AND move.done_at IS NULL
    WHERE shown.asset_id = NEW.asset_id AND file.mutation_id = NEW.mutation_id AND move.kind = NEW.operation
      AND starts_with(file.moving_to, move.to_paths[1] || '/') AND move.xmin::text::xid8 = pg_current_xact_id()
  ) THEN
    RETURN NULL;
  END IF;
  IF NOT EXISTS (
    SELECT FROM carlina.jobs AS job
    WHERE job.queue = 'source' AND job.kind = 'source.mutation' AND job.idempotency_key = 'source.mutation.' || NEW.mutation_id::text
      AND job.payload = jsonb_build_object('mutation_id', NEW.mutation_id::text, 'execution_generation', NEW.execution_generation)
      AND job.max_attempts = 5 AND job.state = 'queued' AND job.attempt_count = 0 AND job.failure_count = 0
      AND job.lease_owner IS NULL AND job.lease_token IS NULL AND job.lease_expires_at IS NULL
      AND job.cancel_requested_at IS NULL AND job.finished_at IS NULL
      AND job.xmin::text::xid8 = pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact same-transaction queued job' USING ERRCODE = '23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_source_mutation_lifecycle_event() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record;
BEGIN
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.operation<>NEW.operation OR i.observed_revision_id<>NEW.observed_revision_id THEN
    RAISE EXCEPTION 'lifecycle event must name its exact immutable source mutation intent' USING ERRCODE='23514';
  END IF;
  IF NEW.transition='requested' AND (
       NEW.generation<>i.execution_generation
       OR NEW.failure_code IS NOT NULL
       OR NOT CASE i.operation
         WHEN 'trash' THEN NEW.from_state='active' AND NEW.to_state='trash_pending'
         WHEN 'restore' THEN NEW.from_state='trashed' AND NEW.to_state='restore_pending'
         ELSE FALSE
       END
  ) THEN
    RAISE EXCEPTION 'source mutation request lifecycle transition is invalid' USING ERRCODE='23514';
  END IF;
  IF NEW.transition IN ('completed','rolled_back') AND (NEW.generation<>i.execution_generation+1 OR (NEW.transition='completed' AND ((i.operation='trash' AND NEW.from_state='trash_pending' AND NEW.to_state='trashed') OR (i.operation='restore' AND NEW.from_state='restore_pending' AND NEW.to_state='active')) IS NOT TRUE) OR (NEW.transition='rolled_back' AND ((i.operation='trash' AND NEW.from_state='trash_pending' AND NEW.to_state='active') OR (i.operation='restore' AND NEW.from_state='restore_pending' AND NEW.to_state='trashed')) IS NOT TRUE)) THEN
    RAISE EXCEPTION 'source mutation terminal lifecycle transition is invalid' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_source_mutation_terminal_job() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE i record;
BEGIN
  -- Unlinked/unknown jobs remain ordinary durable-job work.  A job that names
  -- an immutable source mutation, however, cannot reach a terminal state
  -- until that mutation's exact pending asset publication has a matching
  -- completed or rolled-back lifecycle proof in this same transaction.
  SELECT * INTO i
  FROM carlina.source_mutation_intents
  WHERE NEW.idempotency_key='source.mutation.'||mutation_id::text
  FOR SHARE;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;
  -- A stale job cannot be permitted to rewrite an asset now owned by another
  -- mutation.  It may close by itself.  Only an exact still-pending owner is
  -- required to publish its terminal lifecycle proof in the same transaction.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    WHERE a.asset_id=i.asset_id
      AND a.library_id=i.library_id
      AND a.current_revision_id=i.observed_revision_id
      AND a.lifecycle_generation=i.execution_generation
      AND a.lifecycle_mutation_id=i.mutation_id
      AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
  ) THEN
    RETURN NULL;
  END IF;
  IF NOT EXISTS(
    SELECT 1
    FROM carlina.assets a
    JOIN carlina.asset_lifecycle_events e
      ON e.asset_id=a.asset_id
     AND e.library_id=a.library_id
     AND e.mutation_id=i.mutation_id
     AND e.generation=i.execution_generation+1
     AND e.transition IN ('completed','rolled_back')
     AND e.to_state=a.state
     AND e.observed_revision_id=a.current_revision_id
    WHERE a.asset_id=i.asset_id
      AND a.library_id=i.library_id
      AND a.current_revision_id=i.observed_revision_id
      AND a.lifecycle_generation=i.execution_generation+1
      AND a.lifecycle_mutation_id=i.mutation_id
      AND a.state IN ('active','trashed')
  ) THEN
    RAISE EXCEPTION 'source mutation terminal job requires exact terminal lifecycle publication' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_taxonomy_stable_node_coverage() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE active_version uuid;
DECLARE snapshot_count integer;
DECLARE stable_count integer;
BEGIN
    SELECT active_taxonomy_version_id INTO active_version
    FROM carlina.taxonomy_states WHERE library_id = NEW.library_id;
    IF active_version IS NULL THEN
        RETURN NULL;
    END IF;
    SELECT count(*) INTO snapshot_count FROM carlina.taxonomy_version_nodes
    WHERE taxonomy_version_id = active_version AND library_id = NEW.library_id;
    SELECT count(*) INTO stable_count FROM carlina.taxonomy_stable_nodes
    WHERE library_id = NEW.library_id;
    IF snapshot_count <> stable_count THEN
        RAISE EXCEPTION 'new stable taxonomy node must be represented by the active complete snapshot' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_taxonomy_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE current_generation bigint;
DECLARE current_operation text;
DECLARE current_predecessor uuid;
BEGIN
    IF NEW.active_taxonomy_version_id IS NOT NULL THEN
        SELECT generation,operation,predecessor_version_id
          INTO current_generation,current_operation,current_predecessor
          FROM carlina.taxonomy_versions
         WHERE taxonomy_version_id = NEW.active_taxonomy_version_id AND library_id = NEW.library_id;
        IF current_generation IS NULL OR current_generation <> NEW.generation THEN
            RAISE EXCEPTION 'taxonomy state generation must match active complete snapshot' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 1 OR current_operation <> 'seed' OR current_predecessor IS NOT NULL THEN
            RAISE EXCEPTION 'taxonomy state must initialize at the seed snapshot' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.generation <> OLD.generation + 1
       OR current_predecessor IS DISTINCT FROM OLD.active_taxonomy_version_id THEN
        RAISE EXCEPTION 'taxonomy state must advance by one from its prior active snapshot' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_taxonomy_version_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    snapshot_version uuid := NEW.taxonomy_version_id;
    snapshot_library uuid := NEW.library_id;
    snapshot_generation bigint;
    snapshot_operation text;
    snapshot_predecessor uuid;
    snapshot_restore uuid;
    predecessor_generation bigint;
    restore_generation bigint;
    snapshot_count integer;
    stable_count integer;
    root_count integer;
BEGIN
    -- A complete snapshot is meaningful only with a truthful append-only
    -- history.  This runs deferred so snapshot members may be constructed
    -- before their immutable version parent is published.
    SELECT generation,operation,predecessor_version_id,restores_version_id
      INTO snapshot_generation,snapshot_operation,snapshot_predecessor,snapshot_restore
      FROM carlina.taxonomy_versions
     WHERE taxonomy_version_id = snapshot_version AND library_id = snapshot_library;
    IF snapshot_generation IS NULL THEN
        RETURN NULL;
    END IF;
    IF snapshot_operation = 'seed' THEN
        IF snapshot_generation <> 1 OR snapshot_predecessor IS NOT NULL OR snapshot_restore IS NOT NULL THEN
            RAISE EXCEPTION 'taxonomy seed must be generation one without history pointers' USING ERRCODE = '23514';
        END IF;
    ELSE
        IF snapshot_generation <= 1 OR snapshot_predecessor IS NULL THEN
            RAISE EXCEPTION 'non-seed taxonomy version requires an immediate predecessor' USING ERRCODE = '23514';
        END IF;
        SELECT generation INTO predecessor_generation
          FROM carlina.taxonomy_versions
         WHERE taxonomy_version_id = snapshot_predecessor AND library_id = snapshot_library;
        IF predecessor_generation IS NULL OR predecessor_generation <> snapshot_generation - 1 THEN
            RAISE EXCEPTION 'taxonomy predecessor generation must be adjacent' USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM carlina.taxonomy_version_nodes current_node
              JOIN carlina.taxonomy_version_nodes predecessor_node
                ON predecessor_node.taxonomy_version_id = snapshot_predecessor
               AND predecessor_node.node_id = current_node.node_id
             WHERE current_node.taxonomy_version_id = snapshot_version
               AND current_node.cardinality <> predecessor_node.cardinality
        ) THEN
            RAISE EXCEPTION 'stable taxonomy node cardinality is immutable across adjacent versions' USING ERRCODE = '23514';
        END IF;
        IF (snapshot_operation = 'restore' AND snapshot_restore IS NULL)
           OR (snapshot_operation <> 'restore' AND snapshot_restore IS NOT NULL) THEN
            RAISE EXCEPTION 'taxonomy restore pointer must match its operation' USING ERRCODE = '23514';
        END IF;
        IF snapshot_operation = 'restore' THEN
            SELECT generation INTO restore_generation
              FROM carlina.taxonomy_versions
             WHERE taxonomy_version_id = snapshot_restore AND library_id = snapshot_library;
            IF restore_generation IS NULL OR restore_generation >= snapshot_generation THEN
                RAISE EXCEPTION 'taxonomy restore target must be an older same-library version' USING ERRCODE = '23514';
            END IF;
            -- Every node that existed in the historical target is restored
            -- byte-for-byte at the safe browser-data layer. Stable IDs made
            -- later remain as tombstones copied from the immediate head.
            IF EXISTS (
                SELECT 1
                  FROM carlina.taxonomy_version_nodes target
                  LEFT JOIN carlina.taxonomy_version_nodes restored
                    ON restored.taxonomy_version_id = snapshot_version
                   AND restored.node_id = target.node_id
                 WHERE target.taxonomy_version_id = snapshot_restore
                   AND (restored.node_id IS NULL
                     OR restored.parent_node_id IS DISTINCT FROM target.parent_node_id
                     OR restored.label IS DISTINCT FROM target.label
                     OR restored.slug IS DISTINCT FROM target.slug
                     OR restored.cardinality IS DISTINCT FROM target.cardinality
                     OR restored.deprecated IS DISTINCT FROM target.deprecated)
            ) OR EXISTS (
                SELECT 1
                  FROM carlina.taxonomy_version_nodes restored
                  LEFT JOIN carlina.taxonomy_version_nodes target
                    ON target.taxonomy_version_id = snapshot_restore
                   AND target.node_id = restored.node_id
                  LEFT JOIN carlina.taxonomy_version_nodes predecessor
                    ON predecessor.taxonomy_version_id = snapshot_predecessor
                   AND predecessor.node_id = restored.node_id
                 WHERE restored.taxonomy_version_id = snapshot_version
                   AND target.node_id IS NULL
                   AND (predecessor.node_id IS NULL
                     OR restored.parent_node_id IS DISTINCT FROM predecessor.parent_node_id
                     OR restored.label IS DISTINCT FROM predecessor.label
                     OR restored.slug IS DISTINCT FROM predecessor.slug
                     OR restored.cardinality IS DISTINCT FROM predecessor.cardinality
                     OR restored.deprecated IS NOT TRUE)
            ) THEN
                RAISE EXCEPTION 'taxonomy restore must clone its target and retain later nodes as deprecated predecessor tombstones' USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    SELECT count(*) INTO snapshot_count FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id = snapshot_version AND library_id = snapshot_library;
    SELECT count(*) INTO stable_count FROM carlina.taxonomy_stable_nodes WHERE library_id = snapshot_library;
    IF snapshot_count <> stable_count OR snapshot_count < 5 OR snapshot_count > 512 THEN
        RAISE EXCEPTION 'taxonomy snapshot must represent each stable node exactly once and stay within node bounds' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.taxonomy_version_nodes n
        LEFT JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = n.taxonomy_version_id AND p.node_id = n.parent_node_id
        WHERE n.taxonomy_version_id = snapshot_version AND n.parent_node_id IS NOT NULL AND p.node_id IS NULL
    ) THEN
        RAISE EXCEPTION 'taxonomy snapshot parent must exist in its complete snapshot' USING ERRCODE = '23514';
    END IF;
    SELECT count(*) INTO root_count FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id = snapshot_version AND parent_node_id IS NULL;
    IF root_count <> 5 OR EXISTS (
        SELECT 1 FROM carlina.taxonomy_stable_nodes s
        LEFT JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id = snapshot_version AND n.node_id = s.node_id
        WHERE s.library_id = snapshot_library AND s.root_cardinality IS NOT NULL
          AND (n.parent_node_id IS NOT NULL OR n.cardinality <> s.root_cardinality OR n.deprecated)
    ) THEN
        RAISE EXCEPTION 'taxonomy root facets and cardinality are fixed' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        WITH RECURSIVE walk AS (
            SELECT n.node_id, n.parent_node_id, ARRAY[n.node_id] AS chain, 1 AS depth
            FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT p.node_id, p.parent_node_id, w.chain || p.node_id, w.depth + 1
            FROM walk w JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = snapshot_version AND p.node_id = w.parent_node_id
            WHERE w.parent_node_id IS NOT NULL AND NOT p.node_id = ANY(w.chain)
        )
        SELECT 1 FROM walk WHERE depth > 8
    ) OR EXISTS (
        WITH RECURSIVE walk AS (
            SELECT n.node_id, n.parent_node_id, ARRAY[n.node_id] AS chain
            FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT p.node_id, p.parent_node_id, w.chain || p.node_id
            FROM walk w JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = snapshot_version AND p.node_id = w.parent_node_id
            WHERE w.parent_node_id IS NOT NULL AND NOT p.node_id = ANY(w.chain)
        )
        SELECT 1 FROM walk WHERE parent_node_id = ANY(chain)
    ) THEN
        RAISE EXCEPTION 'taxonomy snapshot contains a cycle or exceeds maximum depth' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        WITH RECURSIVE ancestry AS (
            SELECT n.node_id, n.parent_node_id, n.cardinality, n.node_id AS descendant_id
            FROM carlina.taxonomy_version_nodes n
            WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT parent.node_id, parent.parent_node_id, parent.cardinality, ancestry.descendant_id
            FROM ancestry
            JOIN carlina.taxonomy_version_nodes parent
              ON parent.taxonomy_version_id = snapshot_version
             AND parent.node_id = ancestry.parent_node_id
            WHERE ancestry.parent_node_id IS NOT NULL
        )
        SELECT 1
        FROM ancestry descendant
        JOIN ancestry root ON root.descendant_id = descendant.descendant_id
                         AND root.parent_node_id IS NULL
        WHERE descendant.cardinality <> root.cardinality
    ) THEN
        RAISE EXCEPTION 'taxonomy descendant cardinality must match its root facet' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.taxonomy_version_nodes
        WHERE taxonomy_version_id = snapshot_version AND NOT deprecated
        GROUP BY parent_node_id, lower(normalize(slug, NFC)) HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'active taxonomy sibling slugs must be unique' USING ERRCODE = '23505';
    END IF;
    RETURN NULL;
END;
$$;

-- A published version is not historical authority until the same transaction advances the mutable
-- state head to it. This prevents an orphan successor from consuming the next generation and
-- wedging future CAS commands.
CREATE FUNCTION carlina.validate_taxonomy_version_state_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE state_generation bigint;
DECLARE state_version uuid;
BEGIN
    SELECT generation,active_taxonomy_version_id INTO state_generation,state_version
      FROM carlina.taxonomy_states WHERE library_id = NEW.library_id;
    IF state_generation IS NULL OR state_generation <> NEW.generation
       OR state_version IS DISTINCT FROM NEW.taxonomy_version_id THEN
        RAISE EXCEPTION 'published taxonomy version must be the committed taxonomy state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_trash_library_projection_event_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='UPDATE' AND NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id())
     AND NOT EXISTS(SELECT 1 FROM carlina.retention_projection_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id())
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'trash library projection requires same-transaction lifecycle, retention or purge event' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_trash_library_projection_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.last_projection_xid<>'0'::xid8 THEN
      RAISE EXCEPTION 'trash library projection must initialize empty' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id
     OR NEW.generation<>OLD.generation+1 THEN
    RAISE EXCEPTION 'trash library projection must advance one generation' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_user_tag_revision_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.taxonomy_states
        WHERE library_id = NEW.library_id AND generation = NEW.taxonomy_generation AND active_taxonomy_version_id = NEW.taxonomy_version_id
    ) THEN
        RAISE EXCEPTION 'user tags must reference the current active taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first user tag revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.user_tag_revisions
        WHERE user_tag_revision_id = NEW.supersedes_revision_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'user tag predecessor generation mismatch' USING ERRCODE = '23514';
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

CREATE FUNCTION carlina.validate_user_tag_revision_state_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE state_generation bigint;
DECLARE state_head uuid;
DECLARE state_active uuid;
BEGIN
    SELECT generation,head_user_tag_revision_id,active_user_tag_revision_id
      INTO state_generation,state_head,state_active
      FROM carlina.user_tag_states
     WHERE asset_id = NEW.asset_id AND library_id = NEW.library_id;
    IF state_generation IS NULL OR state_generation <> NEW.generation
       OR state_head IS DISTINCT FROM NEW.user_tag_revision_id
       OR state_active IS DISTINCT FROM NEW.user_tag_revision_id THEN
        RAISE EXCEPTION 'published user tag revision must be the committed user tag state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_user_tag_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE head_generation bigint;
DECLARE head_supersedes uuid;
BEGIN
    IF NEW.head_user_tag_revision_id IS NOT NULL THEN
        SELECT generation,supersedes_revision_id INTO head_generation,head_supersedes FROM carlina.user_tag_revisions WHERE user_tag_revision_id = NEW.head_user_tag_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
        IF head_generation IS NULL OR head_generation <> NEW.generation THEN RAISE EXCEPTION 'user tag state head generation mismatch' USING ERRCODE = '23514'; END IF;
    END IF;
    IF TG_OP = 'INSERT' AND (NEW.generation <> 0 OR NEW.head_user_tag_revision_id IS NOT NULL OR NEW.active_user_tag_revision_id IS NOT NULL) THEN
        RAISE EXCEPTION 'user tag state must initialize empty at generation zero' USING ERRCODE = '23514';
    ELSIF TG_OP = 'UPDATE' AND (NEW.generation <> OLD.generation + 1 OR head_supersedes IS DISTINCT FROM OLD.head_user_tag_revision_id) THEN
        RAISE EXCEPTION 'user tag state must advance by one from its prior head revision' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


SET default_tablespace = '';

SET default_table_access_method = heap;

CREATE TABLE carlina.taxonomy_stable_nodes (
    library_id uuid NOT NULL,
    node_id uuid DEFAULT gen_random_uuid() NOT NULL,
    node_key text NOT NULL,
    root_cardinality text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT taxonomy_stable_nodes_key_format CHECK ((node_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT taxonomy_stable_nodes_root_cardinality CHECK (((root_cardinality IS NULL)
        OR (root_cardinality = ANY (ARRAY['single'::text, 'multiple'::text])))),
    CONSTRAINT taxonomy_stable_nodes_library_id_node_key_key UNIQUE (library_id, node_key),
    CONSTRAINT taxonomy_stable_nodes_node_id_unique UNIQUE (node_id),
    CONSTRAINT taxonomy_stable_nodes_pkey PRIMARY KEY (library_id, node_id)
);

CREATE CONSTRAINT TRIGGER taxonomy_stable_nodes_active_coverage AFTER INSERT ON carlina.taxonomy_stable_nodes DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_taxonomy_stable_node_coverage();
CREATE TRIGGER taxonomy_stable_nodes_immutable BEFORE DELETE OR UPDATE ON carlina.taxonomy_stable_nodes
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();

CREATE TABLE carlina.taxonomy_states (
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    active_taxonomy_version_id uuid,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT taxonomy_states_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT taxonomy_states_shape CHECK ((((generation = 0) AND (active_taxonomy_version_id IS NULL))
        OR ((generation > 0) AND (active_taxonomy_version_id IS NOT NULL)))),
    CONSTRAINT taxonomy_states_pkey PRIMARY KEY (library_id)
);

CREATE TRIGGER taxonomy_states_delete_guard BEFORE DELETE ON carlina.taxonomy_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE CONSTRAINT TRIGGER taxonomy_states_valid AFTER INSERT
    OR UPDATE ON carlina.taxonomy_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_taxonomy_state();

CREATE TABLE carlina.taxonomy_version_nodes (
    taxonomy_version_id uuid NOT NULL,
    library_id uuid NOT NULL,
    node_id uuid NOT NULL,
    parent_node_id uuid,
    label text NOT NULL,
    slug text NOT NULL,
    cardinality text NOT NULL,
    deprecated boolean DEFAULT false NOT NULL,
    -- A tag can say what it is for, and it can become a part of another one. Then it is below that
    -- one, out of sight, and goes by its name. Photos and the results of models keep the tag that
    -- they have, so this can be taken back.
    description text DEFAULT ''::text NOT NULL,
    merged boolean DEFAULT false NOT NULL,
    CONSTRAINT taxonomy_version_nodes_cardinality_value CHECK ((cardinality = ANY (ARRAY['single'::text, 'multiple'::text]))),
    CONSTRAINT taxonomy_version_nodes_check CHECK (((NOT merged)
        OR (deprecated AND (parent_node_id IS NOT NULL)))),
    CONSTRAINT taxonomy_version_nodes_description_check CHECK (((description = btrim(description))
        AND (length(description) <= 200))),
    CONSTRAINT taxonomy_version_nodes_label_format CHECK (((label = btrim(label))
        AND (label = NORMALIZE(label, NFC))
        AND ((length(label) >= 1) AND (length(label) <= 160))
        AND (label !~ '[[:cntrl:]]'::text))),
    CONSTRAINT taxonomy_version_nodes_parent_not_self CHECK (((parent_node_id IS NULL)
        OR (parent_node_id <> node_id))),
    CONSTRAINT taxonomy_version_nodes_slug_format CHECK (((slug = lower(slug))
        AND (slug = NORMALIZE(slug, NFC))
        AND (slug ~ '^[a-z0-9]+(?:-[a-z0-9]+){0,15}$'::text)
        AND ((length(slug) >= 1) AND (length(slug) <= 80)))),
    CONSTRAINT taxonomy_version_nodes_pkey PRIMARY KEY (taxonomy_version_id, node_id)
);
CREATE INDEX taxonomy_version_nodes_version_parent ON carlina.taxonomy_version_nodes (taxonomy_version_id, parent_node_id, node_id);

CREATE TRIGGER taxonomy_version_nodes_immutable BEFORE DELETE OR UPDATE ON carlina.taxonomy_version_nodes
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE TRIGGER taxonomy_version_nodes_published_immutable BEFORE INSERT ON carlina.taxonomy_version_nodes
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_published_taxonomy_member_insert();

CREATE TABLE carlina.ai_provider_credentials (
    provider_key text NOT NULL,
    nonce bytea,
    ciphertext bytea,
    CONSTRAINT ai_provider_credentials_envelope_shape CHECK (((nonce IS NULL) = (ciphertext IS NULL))),
    CONSTRAINT ai_provider_credentials_provider_key_check CHECK ((provider_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT ai_provider_credentials_pkey PRIMARY KEY (provider_key)
);
COMMENT ON TABLE carlina.ai_provider_credentials IS 'The encrypted key of each AI provider that needs one; empty when the encryption key was lost and the key has to be entered again';

CREATE TABLE carlina.album_photos (
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    "position" integer NOT NULL,
    CONSTRAINT album_photos_pkey PRIMARY KEY (album_id, asset_id)
);
CREATE INDEX album_photos_asset ON carlina.album_photos (asset_id);
CREATE INDEX album_photos_position ON carlina.album_photos (album_id, "position", asset_id);

CREATE TABLE carlina.albums (
    album_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    created_by uuid NOT NULL,
    private boolean NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    photo_order text DEFAULT 'date'::text NOT NULL,
    cover_id uuid,
    created_at timestamptz DEFAULT now() NOT NULL,
    -- A smart album has no rows in album_photos. Its selection finds the photos, with the rights of
    -- each person who looks.
    selection jsonb,
    -- Whether somebody has put the photos of an album in order. Until then, an order by hand begins
    -- with the one by date.
    arranged boolean DEFAULT false NOT NULL,
    CONSTRAINT albums_description_check CHECK ((length(description) <= 2000)),
    CONSTRAINT albums_name_check CHECK (((name = btrim(name))
        AND ((length(name) >= 1) AND (length(name) <= 160)))),
    CONSTRAINT albums_photo_order_check CHECK ((photo_order = ANY (ARRAY['date'::text, 'hand'::text]))),
    CONSTRAINT albums_selection_check CHECK ((jsonb_typeof(selection) = 'object'::text)),
    CONSTRAINT albums_smart_arrange_themselves CHECK (((selection IS NULL)
        OR ((photo_order = 'date'::text) AND (cover_id IS NULL)))),
    CONSTRAINT albums_pkey PRIMARY KEY (album_id)
);
COMMENT ON COLUMN carlina.albums.private IS 'Whether only the person who created the album sees it';
COMMENT ON COLUMN carlina.albums.photo_order IS 'How its page shows the photos. The positions of the order by hand stay when it is "date"';
CREATE INDEX albums_library ON carlina.albums (library_id);

CREATE TABLE carlina.asset_lifecycle_events (
    lifecycle_event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    mutation_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    transition text NOT NULL,
    from_state text NOT NULL,
    to_state text NOT NULL,
    observed_revision_id uuid NOT NULL,
    failure_code text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_lifecycle_events_failure_code CHECK ((failure_code = ANY (ARRAY['source.authority_lost'::text, 'source.execution_failed'::text, 'source.cancelled'::text, 'source.refused'::text, 'source.busy'::text, 'source.no_trash'::text, 'source.outcome_unknown'::text, 'source.changed'::text, 'source.away'::text, 'source.read_only'::text, 'source.not_permitted'::text, 'source.disk_full'::text, 'source.drive_unsuitable'::text, 'source.locked'::text, 'source.no_room'::text, 'source.unreachable'::text, 'source.password_refused'::text]))),
    CONSTRAINT asset_lifecycle_events_failure_shape CHECK (((transition = 'rolled_back'::text) = (failure_code IS NOT NULL))),
    CONSTRAINT asset_lifecycle_events_generation_positive CHECK ((generation > 0)),
    CONSTRAINT asset_lifecycle_events_operation CHECK ((operation = ANY (ARRAY['trash'::text, 'restore'::text]))),
    CONSTRAINT asset_lifecycle_events_states CHECK (((from_state = ANY (ARRAY['active'::text, 'trash_pending'::text, 'trashed'::text, 'restore_pending'::text]))
        AND (to_state = ANY (ARRAY['active'::text, 'trash_pending'::text, 'trashed'::text, 'restore_pending'::text])))),
    CONSTRAINT asset_lifecycle_events_transition CHECK ((transition = ANY (ARRAY['requested'::text, 'completed'::text, 'rolled_back'::text, 'found'::text]))),
    CONSTRAINT asset_lifecycle_events_asset_id_generation_key UNIQUE (asset_id, generation),
    CONSTRAINT asset_lifecycle_events_mutation_id_transition_key UNIQUE (mutation_id, transition),
    CONSTRAINT asset_lifecycle_events_pkey PRIMARY KEY (lifecycle_event_id)
);
COMMENT ON TABLE carlina.asset_lifecycle_events IS 'Append-only, generation-fenced lifecycle proof for source-mutation publication and rollback.';
CREATE INDEX asset_lifecycle_events_asset_generation ON carlina.asset_lifecycle_events (asset_id, generation DESC);

CREATE TRIGGER asset_lifecycle_events_immutable BEFORE DELETE OR UPDATE ON carlina.asset_lifecycle_events
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_mutation_immutable();
CREATE CONSTRAINT TRIGGER asset_lifecycle_events_publication AFTER INSERT ON carlina.asset_lifecycle_events DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_source_mutation_event_publication();
CREATE CONSTRAINT TRIGGER asset_lifecycle_events_valid AFTER INSERT ON carlina.asset_lifecycle_events DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_source_mutation_lifecycle_event();

CREATE TABLE carlina.asset_location_authority_revisions (
    authority_revision_id uuid DEFAULT gen_random_uuid() CONSTRAINT asset_location_authority_revisio_authority_revision_id_not_null NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    coordinate_mode text NOT NULL,
    manual_point public.geometry(Point,4326),
    release_policy text NOT NULL,
    observed_revision_id uuid CONSTRAINT asset_location_authority_revision_observed_revision_id_not_null NOT NULL,
    supersedes_authority_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid CONSTRAINT asset_location_authority_revisio_created_by_session_id_not_null NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_location_authority_revisions_generation_positive CHECK ((generation > 0)),
    CONSTRAINT asset_location_authority_revisions_manual_shape CHECK ((((coordinate_mode = 'manual'::text)
        AND (manual_point IS NOT NULL))
        OR ((coordinate_mode = 'source'::text) AND (manual_point IS NULL)))),
    CONSTRAINT asset_location_authority_revisions_mode CHECK ((coordinate_mode = ANY (ARRAY['source'::text, 'manual'::text]))),
    CONSTRAINT asset_location_authority_revisions_point_shape CHECK (((manual_point IS NULL)
        OR ((NOT public.st_isempty(manual_point))
            AND public.st_isvalid(manual_point)
            AND (public.geometrytype(manual_point) = 'POINT'::text)
            AND (public.st_srid(manual_point) = 4326)
            AND ((public.st_x(manual_point) >= ('-180.0'::numeric)::double precision)
                AND (public.st_x(manual_point) <= (180.0)::double precision))
            AND ((public.st_y(manual_point) >= ('-90.0'::numeric)::double precision)
                AND (public.st_y(manual_point) <= (90.0)::double precision))))),
    CONSTRAINT asset_location_authority_revisions_release CHECK ((release_policy = ANY (ARRAY['exact'::text, 'coarse'::text, 'hidden'::text]))),
    CONSTRAINT asset_location_authority_revisions_request_format CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128)))),
    CONSTRAINT asset_location_authority_revisions_generation UNIQUE (asset_id, generation),
    CONSTRAINT asset_location_authority_revisions_identity UNIQUE (authority_revision_id, asset_id, library_id),
    CONSTRAINT asset_location_authority_revisions_pkey PRIMARY KEY (authority_revision_id)
);
COMMENT ON TABLE carlina.asset_location_authority_revisions IS 'Append-only owner/manager location/privacy authority; coordinates never enter audit details.';
CREATE INDEX asset_location_authority_revisions_history ON carlina.asset_location_authority_revisions (asset_id, generation DESC, authority_revision_id DESC);

CREATE TRIGGER asset_location_authority_revisions_immutable BEFORE DELETE
    OR UPDATE ON carlina.asset_location_authority_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_asset_location_authority_revision_mutation();
CREATE TRIGGER asset_location_authority_revisions_valid BEFORE INSERT ON carlina.asset_location_authority_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_location_authority_revision();

CREATE TABLE carlina.asset_location_authority_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_authority_revision_id uuid,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_location_authority_states_generation CHECK ((generation >= 0)),
    CONSTRAINT asset_location_authority_states_shape CHECK ((((generation = 0)
        AND (head_authority_revision_id IS NULL))
        OR ((generation > 0) AND (head_authority_revision_id IS NOT NULL)))),
    CONSTRAINT asset_location_authority_states_identity UNIQUE (asset_id, library_id),
    CONSTRAINT asset_location_authority_states_pkey PRIMARY KEY (asset_id)
);

CREATE CONSTRAINT TRIGGER asset_location_authority_states_valid AFTER INSERT
    OR UPDATE ON carlina.asset_location_authority_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_location_authority_state();

CREATE TABLE carlina.asset_locations (
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source text NOT NULL,
    source_revision text NOT NULL,
    point public.geometry(Point,4326) NOT NULL,
    altitude_m double precision,
    direction_deg double precision,
    accuracy_m double precision,
    release_policy text DEFAULT 'exact'::text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    -- Every position knows its place, so that lists can name it and find it.
    place_id integer,
    CONSTRAINT asset_locations_accuracy_bounds CHECK (((accuracy_m IS NULL)
        OR ((accuracy_m >= (0.0)::double precision) AND (accuracy_m <= (10000000.0)::double precision)))),
    CONSTRAINT asset_locations_altitude_bounds CHECK (((altitude_m IS NULL)
        OR ((altitude_m >= ('-20000.0'::numeric)::double precision)
            AND (altitude_m <= (100000.0)::double precision)))),
    CONSTRAINT asset_locations_direction_bounds CHECK (((direction_deg IS NULL)
        OR ((direction_deg >= (0.0)::double precision) AND (direction_deg < (360.0)::double precision)))),
    CONSTRAINT asset_locations_point_shape CHECK (((NOT public.st_isempty(point))
        AND public.st_isvalid(point)
        AND (public.geometrytype(point) = 'POINT'::text)
        AND (public.st_srid(point) = 4326)
        AND ((public.st_x(point) >= ('-180.0'::numeric)::double precision)
            AND (public.st_x(point) <= (180.0)::double precision))
        AND ((public.st_y(point) >= ('-90.0'::numeric)::double precision)
            AND (public.st_y(point) <= (90.0)::double precision)))),
    CONSTRAINT asset_locations_release_policy_value CHECK ((release_policy = ANY (ARRAY['exact'::text, 'coarse'::text, 'hidden'::text]))),
    CONSTRAINT asset_locations_source_revision_format CHECK ((source_revision ~ '^[a-z][a-z0-9._:-]{0,199}$'::text)),
    CONSTRAINT asset_locations_source_value CHECK ((source = ANY (ARRAY['exif'::text, 'manual'::text, 'connector'::text]))),
    CONSTRAINT asset_locations_pkey PRIMARY KEY (revision_id)
);
COMMENT ON TABLE carlina.asset_locations IS 'Authorization-sensitive normalized locations; raw EXIF GPS is never persisted';
COMMENT ON COLUMN carlina.asset_locations.release_policy IS 'Maximum location precision eligible for release after authorization checks';
COMMENT ON COLUMN carlina.asset_locations.place_id IS 'What internal/placenames finds for the position. A person may only see the region, so nothing is read from here without ShownPlaceSQL';
-- Whenever a photo gets another place, its positions are looked up by the photo. Without an index,
-- that reads all positions of the gallery for every photo.
CREATE INDEX asset_locations_asset ON carlina.asset_locations (asset_id);
CREATE INDEX asset_locations_library_updated ON carlina.asset_locations (library_id, updated_at DESC, revision_id);
CREATE INDEX asset_locations_place ON carlina.asset_locations (library_id, place_id)
    WHERE (place_id IS NOT NULL);
CREATE INDEX asset_locations_point_gist ON carlina.asset_locations USING gist (point);

CREATE TABLE carlina.asset_preference_revisions (
    asset_preference_revision_id uuid DEFAULT gen_random_uuid() CONSTRAINT asset_preference_revisions_asset_preference_revision_i_not_null NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scope_kind text DEFAULT 'user'::text NOT NULL,
    scope_user_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    generation bigint NOT NULL,
    favorite boolean NOT NULL,
    rating smallint,
    supersedes_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_preference_revisions_generation_positive CHECK ((generation > 0)),
    CONSTRAINT asset_preference_revisions_provenance CHECK ((created_by_user_id = scope_user_id)),
    CONSTRAINT asset_preference_revisions_rating_range CHECK (((rating IS NULL)
        OR ((rating >= 1) AND (rating <= 5)))),
    CONSTRAINT asset_preference_revisions_request_format CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128))
        AND (request_id !~ '[[:cntrl:]]'::text))),
    CONSTRAINT asset_preference_revisions_scope_value CHECK ((scope_kind = 'user'::text)),
    CONSTRAINT asset_preference_revisions_generation_unique UNIQUE (asset_id, scope_kind, scope_user_id, generation),
    CONSTRAINT asset_preference_revisions_identity_unique UNIQUE (asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id),
    CONSTRAINT asset_preference_revisions_pkey PRIMARY KEY (asset_preference_revision_id)
);
COMMENT ON TABLE carlina.asset_preference_revisions IS 'Append-only private user preference snapshots on logical assets; observed revision is provenance only and is never browser history output.';
CREATE INDEX asset_preference_revisions_history ON carlina.asset_preference_revisions (asset_id, scope_kind, scope_user_id, generation DESC, asset_preference_revision_id DESC);

CREATE CONSTRAINT TRIGGER asset_preference_revisions_complete AFTER INSERT ON carlina.asset_preference_revisions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_preference_revision_snapshot();
CREATE TRIGGER asset_preference_revisions_immutable BEFORE DELETE
    OR UPDATE ON carlina.asset_preference_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_asset_preference_immutable_mutation();

CREATE TABLE carlina.asset_preference_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scope_kind text DEFAULT 'user'::text NOT NULL,
    scope_user_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_asset_preference_revision_id uuid,
    favorite boolean,
    rating smallint,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_preference_states_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT asset_preference_states_rating_range CHECK (((rating IS NULL)
        OR ((rating >= 1) AND (rating <= 5)))),
    CONSTRAINT asset_preference_states_scope_value CHECK ((scope_kind = 'user'::text)),
    CONSTRAINT asset_preference_states_shape CHECK ((((generation = 0)
        AND (head_asset_preference_revision_id IS NULL)
        AND (favorite IS NULL)
        AND (rating IS NULL))
        OR ((generation > 0) AND (head_asset_preference_revision_id IS NOT NULL) AND (favorite IS NOT NULL)))),
    CONSTRAINT asset_preference_states_pkey PRIMARY KEY (asset_id, scope_kind, scope_user_id)
);
CREATE INDEX asset_preference_states_favorite_current ON carlina.asset_preference_states (scope_user_id, library_id, asset_id) WHERE favorite;
CREATE INDEX asset_preference_states_rating_current ON carlina.asset_preference_states (scope_user_id, library_id, rating, asset_id)
    WHERE (rating IS NOT NULL);

CREATE TRIGGER asset_preference_states_delete_guard BEFORE DELETE ON carlina.asset_preference_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_asset_preference_immutable_mutation();
CREATE CONSTRAINT TRIGGER asset_preference_states_valid AFTER INSERT
    OR UPDATE ON carlina.asset_preference_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_preference_state();

CREATE TABLE carlina.asset_retention_hold_revisions (
    hold_revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    closed_reason_category text,
    supersedes_hold_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_retention_hold_closed_reason CHECK ((((operation = 'apply'::text)
        AND (closed_reason_category IS NULL))
        OR ((operation = 'release'::text) AND (closed_reason_category = 'administrative'::text)))),
    CONSTRAINT asset_retention_hold_digest CHECK ((command_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT asset_retention_hold_generation CHECK ((generation > 0)),
    CONSTRAINT asset_retention_hold_key CHECK (((idempotency_key = btrim(idempotency_key))
        AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512))
        AND (idempotency_key !~ '[[:cntrl:]]'::text))),
    CONSTRAINT asset_retention_hold_operation CHECK ((operation = ANY (ARRAY['apply'::text, 'release'::text]))),
    CONSTRAINT asset_retention_hold_request CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128))
        AND (request_id !~ '[[:cntrl:]]'::text))),
    CONSTRAINT asset_retention_hold_generation_unique UNIQUE (asset_id, generation),
    CONSTRAINT asset_retention_hold_identity UNIQUE (hold_revision_id, asset_id, library_id),
    CONSTRAINT asset_retention_hold_replay UNIQUE (asset_id, created_by_user_id, idempotency_key),
    CONSTRAINT asset_retention_hold_revisions_pkey PRIMARY KEY (hold_revision_id)
);

CREATE TRIGGER asset_retention_hold_revisions_immutable BEFORE DELETE
    OR UPDATE ON carlina.asset_retention_hold_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER asset_retention_hold_revisions_truncate_guard BEFORE TRUNCATE ON carlina.asset_retention_hold_revisions
    FOR EACH STATEMENT
    EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE CONSTRAINT TRIGGER asset_retention_hold_revisions_valid AFTER INSERT ON carlina.asset_retention_hold_revisions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_retention_hold_revision();

CREATE TABLE carlina.asset_retention_hold_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_hold_revision_id uuid,
    held boolean DEFAULT false NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_retention_hold_state_generation CHECK ((generation >= 0)),
    CONSTRAINT asset_retention_hold_state_shape CHECK ((((generation = 0)
        AND (head_hold_revision_id IS NULL)
        AND (NOT held))
        OR ((generation > 0) AND (head_hold_revision_id IS NOT NULL)))),
    CONSTRAINT asset_retention_hold_states_pkey PRIMARY KEY (asset_id)
);
COMMENT ON TABLE carlina.asset_retention_hold_states IS 'Logical-asset retention hold head; it blocks eligibility but never performs a purge.';

CREATE TRIGGER asset_retention_hold_states_delete_guard BEFORE DELETE ON carlina.asset_retention_hold_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER asset_retention_hold_states_truncate_guard BEFORE TRUNCATE ON carlina.asset_retention_hold_states
    FOR EACH STATEMENT
    EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE CONSTRAINT TRIGGER asset_retention_hold_states_valid AFTER INSERT
    OR UPDATE ON carlina.asset_retention_hold_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_retention_hold_state();

CREATE TABLE carlina.asset_revision_location_facts (
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source_revision text NOT NULL,
    point public.geometry(Point,4326) NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT asset_revision_location_facts_point_shape CHECK (((NOT public.st_isempty(point))
        AND public.st_isvalid(point)
        AND (public.geometrytype(point) = 'POINT'::text)
        AND (public.st_srid(point) = 4326)
        AND ((public.st_x(point) >= ('-180.0'::numeric)::double precision)
            AND (public.st_x(point) <= (180.0)::double precision))
        AND ((public.st_y(point) >= ('-90.0'::numeric)::double precision)
            AND (public.st_y(point) <= (90.0)::double precision)))),
    CONSTRAINT asset_revision_location_facts_source_revision_format CHECK ((source_revision ~ '^[a-z][a-z0-9._:-]{0,199}$'::text)),
    CONSTRAINT asset_revision_location_facts_pkey PRIMARY KEY (revision_id)
);
COMMENT ON TABLE carlina.asset_revision_location_facts IS 'Immutable normalized EXIF point observations; raw EXIF and source identity never enter this table.';

CREATE TRIGGER asset_revision_location_facts_immutable BEFORE DELETE
    OR UPDATE ON carlina.asset_revision_location_facts
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_asset_revision_location_fact_mutation();

CREATE TABLE carlina.asset_revisions (
    revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    blob_id uuid NOT NULL,
    revision_number integer NOT NULL,
    source_filename text NOT NULL,
    media_type text NOT NULL,
    byte_length bigint NOT NULL,
    sha256 character(64) NOT NULL,
    state text DEFAULT 'pending_metadata'::text NOT NULL,
    width integer,
    height integer,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    source_width integer,
    source_height integer,
    orientation smallint,
    captured_local timestamp without time zone,
    captured_offset_minutes smallint,
    inspection_version text,
    inspection_error_code text,
    inspection_warnings text[] DEFAULT '{}'::text[] NOT NULL,
    inspected_at timestamptz,
    inspection_job_id uuid NOT NULL,
    -- The time of the file when the photo was read. It is never looked up again, so a later scan
    -- cannot change what a date was based on.
    source_modified_at timestamptz,
    name_date timestamp without time zone,
    name_date_is_day boolean DEFAULT false NOT NULL,
    CONSTRAINT asset_revisions_byte_length_nonnegative CHECK ((byte_length >= 0)),
    CONSTRAINT asset_revisions_capture_offset_shape CHECK (((captured_offset_minutes IS NULL)
        OR ((captured_local IS NOT NULL)
            AND ((captured_offset_minutes >= '-840'::integer) AND (captured_offset_minutes <= 840))))),
    CONSTRAINT asset_revisions_dimensions_shape CHECK ((((width IS NULL) AND (height IS NULL))
        OR ((width > 0) AND (height > 0)))),
    CONSTRAINT asset_revisions_filename_format CHECK (((length(source_filename) >= 1)
        AND (length(source_filename) <= 1024))),
    CONSTRAINT asset_revisions_inspection_error_format CHECK (((inspection_error_code IS NULL)
        OR (inspection_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT asset_revisions_inspection_state_shape CHECK (((state = 'pending_metadata'::text)
        OR ((inspection_version IS NOT NULL)
            AND (inspected_at IS NOT NULL)
            AND (((state = 'failed'::text) AND (inspection_error_code IS NOT NULL))
                OR ((state = 'ready'::text)
                    AND (inspection_error_code IS NULL)
                    AND (source_width IS NOT NULL)
                    AND (source_height IS NOT NULL)
                    AND (width IS NOT NULL)
                    AND (height IS NOT NULL)
                    AND (orientation IS NOT NULL)))))),
    CONSTRAINT asset_revisions_inspection_version_format CHECK (((inspection_version IS NULL)
        OR (inspection_version ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT asset_revisions_inspection_warnings_shape CHECK ((cardinality(inspection_warnings) <= 32)),
    CONSTRAINT asset_revisions_media_type_format CHECK ((media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text)),
    CONSTRAINT asset_revisions_number_positive CHECK ((revision_number > 0)),
    CONSTRAINT asset_revisions_orientation_value CHECK (((orientation IS NULL)
        OR ((orientation >= 1) AND (orientation <= 8)))),
    CONSTRAINT asset_revisions_sha256_format CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT asset_revisions_source_dimensions_shape CHECK ((((source_width IS NULL)
        AND (source_height IS NULL))
        OR ((source_width > 0) AND (source_height > 0)))),
    CONSTRAINT asset_revisions_state_value CHECK ((state = ANY (ARRAY['pending_metadata'::text, 'ready'::text, 'failed'::text]))),
    CONSTRAINT asset_revisions_asset_id_revision_id_key UNIQUE (asset_id, revision_id),
    CONSTRAINT asset_revisions_asset_id_revision_number_key UNIQUE (asset_id, revision_number),
    CONSTRAINT asset_revisions_inspection_job_unique UNIQUE (inspection_job_id),
    CONSTRAINT asset_revisions_pkey PRIMARY KEY (revision_id),
    CONSTRAINT asset_revisions_revision_id_library_id_key UNIQUE (revision_id, library_id)
);
COMMENT ON TABLE carlina.asset_revisions IS 'Exact immutable source byte sequences and metadata-processing state';
COMMENT ON COLUMN carlina.asset_revisions.captured_local IS 'Camera wall time retained even when EXIF has no trustworthy UTC offset';
COMMENT ON COLUMN carlina.asset_revisions.source_modified_at IS 'Nullable source-object modified instant snapshotted when a source revision is materialized; managed uploads remain NULL';
COMMENT ON COLUMN carlina.asset_revisions.name_date IS 'The date in the name of the file, if there is exactly one.';
CREATE INDEX asset_revisions_blob ON carlina.asset_revisions (blob_id);
CREATE INDEX asset_revisions_library_created ON carlina.asset_revisions (library_id, created_at DESC, revision_id);
CREATE INDEX asset_revisions_ready_filename_trgm ON carlina.asset_revisions USING gin (lower(NORMALIZE(source_filename, NFC)) public.gin_trgm_ops)
    WHERE (state = 'ready'::text);

CREATE TRIGGER asset_revision_sync_upload_intent AFTER UPDATE OF state ON carlina.asset_revisions
    FOR EACH ROW
    WHEN (((old.state IS DISTINCT FROM new.state)
        AND (new.state = ANY (ARRAY['ready'::text, 'failed'::text]))))
    EXECUTE FUNCTION carlina.sync_upload_intent_from_revision();
CREATE TRIGGER asset_revisions_purged_blob_guard BEFORE INSERT ON carlina.asset_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference();
CREATE TRIGGER asset_revisions_purged_blob_update_guard BEFORE UPDATE OF blob_id, library_id ON carlina.asset_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference();

CREATE TABLE carlina.assets (
    asset_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    current_revision_id uuid,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    trashed_at timestamptz,
    lifecycle_generation bigint DEFAULT 0 NOT NULL,
    lifecycle_mutation_id uuid,
    source_attachment_generation bigint DEFAULT 0 NOT NULL,
    purged_at timestamptz,
    lifecycle_purge_id uuid,
    CONSTRAINT assets_lifecycle_generation_nonnegative CHECK ((lifecycle_generation >= 0)),
    CONSTRAINT assets_source_attachment_generation_nonnegative CHECK ((source_attachment_generation >= 0)),
    CONSTRAINT assets_state_value CHECK ((state = ANY (ARRAY['active'::text, 'trash_pending'::text, 'trashed'::text, 'restore_pending'::text, 'purge_pending'::text, 'purged'::text]))),
    CONSTRAINT assets_trash_shape CHECK ((((state = 'active'::text)
        AND (trashed_at IS NULL)
        AND (purged_at IS NULL))
        OR ((state = ANY (ARRAY['trash_pending'::text, 'trashed'::text, 'restore_pending'::text, 'purge_pending'::text]))
            AND (trashed_at IS NOT NULL)
            AND (purged_at IS NULL))
        OR ((state = 'purged'::text) AND (trashed_at IS NOT NULL) AND (purged_at IS NOT NULL)))),
    CONSTRAINT assets_asset_id_library_id_key UNIQUE (asset_id, library_id),
    CONSTRAINT assets_pkey PRIMARY KEY (asset_id)
);
COMMENT ON TABLE carlina.assets IS 'Logical user-visible media with a reversible catalog lifecycle';
COMMENT ON COLUMN carlina.assets.source_attachment_generation IS 'Monotonic source-attachment witness. A nonzero value permanently disqualifies the asset from managed-original mutation authority.';
-- All photos in the order of their import, so that a list stops at the end of its page.
CREATE INDEX assets_import_timeline ON carlina.assets (created_at DESC, asset_id DESC)
    WHERE (state = 'active'::text);
CREATE INDEX assets_library_timeline ON carlina.assets (library_id, created_at DESC, asset_id)
    WHERE (state = 'active'::text);
CREATE INDEX assets_library_trash ON carlina.assets (library_id, trashed_at DESC, asset_id DESC)
    WHERE (state = ANY (ARRAY['trash_pending'::text, 'trashed'::text, 'restore_pending'::text]));
-- For what is on its way to the trash or back, and what went wrong there.
CREATE INDEX assets_moving ON carlina.assets (asset_id)
    WHERE (state = ANY (ARRAY['trash_pending'::text, 'restore_pending'::text]));

CREATE CONSTRAINT TRIGGER assets_found_again AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id ON carlina.assets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((old.state = 'trashed'::text) AND (new.state = 'active'::text)))
    EXECUTE FUNCTION carlina.validate_found_nextcloud_photo();
CREATE TRIGGER assets_guard_source_attachment_generation BEFORE UPDATE OF source_attachment_generation ON carlina.assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.guard_source_attachment_generation();
CREATE CONSTRAINT TRIGGER assets_managed_purge_transition AFTER UPDATE OF state, lifecycle_generation, lifecycle_purge_id, purged_at ON carlina.assets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((old.state = ANY (ARRAY['purge_pending'::text, 'purged'::text]))
        OR (new.state = ANY (ARRAY['purge_pending'::text, 'purged'::text]))
        OR (old.lifecycle_purge_id IS DISTINCT FROM new.lifecycle_purge_id)
        OR (old.purged_at IS DISTINCT FROM new.purged_at)))
    EXECUTE FUNCTION carlina.validate_managed_purge_asset_transition();
CREATE TRIGGER assets_retention_hold_seed AFTER INSERT ON carlina.assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.seed_retention_hold_after_asset_insert();
CREATE TRIGGER assets_source_mutation_initial_state BEFORE INSERT ON carlina.assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_source_mutation_asset_initial_state();
CREATE CONSTRAINT TRIGGER assets_source_mutation_transition AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id ON carlina.assets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((NOT ((old.state = ANY (ARRAY['purge_pending'::text, 'purged'::text]))
        OR (new.state = ANY (ARRAY['purge_pending'::text, 'purged'::text]))
        OR (old.lifecycle_purge_id IS DISTINCT FROM new.lifecycle_purge_id)
        OR (old.purged_at IS DISTINCT FROM new.purged_at)))
        AND (NOT ((old.state = 'trashed'::text) AND (new.state = 'active'::text)))))
    EXECUTE FUNCTION carlina.validate_source_mutation_asset_transition();
CREATE CONSTRAINT TRIGGER assets_trash_projection_epoch_link AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id, trashed_at ON carlina.assets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((old.state IS DISTINCT FROM new.state)
        OR (old.lifecycle_generation IS DISTINCT FROM new.lifecycle_generation)
        OR (old.lifecycle_mutation_id IS DISTINCT FROM new.lifecycle_mutation_id)))
    EXECUTE FUNCTION carlina.validate_asset_trash_projection_epoch_link();
CREATE TRIGGER assets_trashed_at_lifecycle_change BEFORE UPDATE OF trashed_at ON carlina.assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_asset_trashed_at_lifecycle_change();

CREATE TABLE carlina.audit_events (
    event_id bigint NOT NULL,
    actor_user_id uuid,
    actor_session_id uuid,
    library_id uuid,
    event_type text NOT NULL,
    subject_type text NOT NULL,
    subject_id text NOT NULL,
    outcome text DEFAULT 'success'::text NOT NULL,
    request_id text,
    details jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT audit_events_details_object CHECK (((jsonb_typeof(details) = 'object'::text)
        AND (octet_length((details)::text) <= 65536))),
    CONSTRAINT audit_events_event_type_format CHECK ((event_type ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT audit_events_outcome_value CHECK ((outcome = ANY (ARRAY['success'::text, 'denied'::text, 'failure'::text]))),
    CONSTRAINT audit_events_request_id_format CHECK (((request_id IS NULL)
        OR ((request_id = btrim(request_id))
            AND ((length(request_id) >= 1) AND (length(request_id) <= 128))))),
    CONSTRAINT audit_events_subject_id_format CHECK (((subject_id = btrim(subject_id))
        AND ((length(subject_id) >= 1) AND (length(subject_id) <= 512)))),
    CONSTRAINT audit_events_subject_type_format CHECK ((subject_type ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT audit_events_pkey PRIMARY KEY (event_id)
);
ALTER TABLE carlina.audit_events ALTER COLUMN event_id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME carlina.audit_events_event_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);
COMMENT ON TABLE carlina.audit_events IS 'Security-relevant identity, authorization, connector, and mutation facts';
CREATE INDEX audit_events_actor_created ON carlina.audit_events (actor_user_id, created_at DESC, event_id DESC);
CREATE INDEX audit_events_library_created ON carlina.audit_events (library_id, created_at DESC, event_id DESC)
    WHERE (library_id IS NOT NULL);
-- Every change of a favourite of the library and every move to the trash looks for its own line
-- here.
CREATE INDEX audit_events_subject ON carlina.audit_events (subject_id, event_type);

CREATE TABLE carlina.blobs (
    blob_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    store_id uuid NOT NULL,
    purpose text NOT NULL,
    object_key text NOT NULL,
    sha256 character(64) NOT NULL,
    byte_length bigint NOT NULL,
    media_type text NOT NULL,
    state text DEFAULT 'available'::text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    verified_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT blobs_byte_length_nonnegative CHECK ((byte_length >= 0)),
    CONSTRAINT blobs_media_type_format CHECK ((media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text)),
    CONSTRAINT blobs_object_key_format CHECK ((((length(object_key) >= 1) AND (length(object_key) <= 1024))
        AND (object_key = btrim(object_key))
        AND (object_key !~ '(^|/)[.]{1,2}(/|$)'::text)
        AND (object_key !~ '^/'::text)
        AND (POSITION(('\'::text) IN (object_key)) = 0))),
    CONSTRAINT blobs_purpose_value CHECK ((purpose = ANY (ARRAY['original'::text, 'cache'::text, 'source'::text]))),
    CONSTRAINT blobs_sha256_format CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT blobs_source_object_key_canonical CHECK (((purpose <> 'source'::text)
        OR (object_key = ((('sources/'::text || (library_id)::text) || '/'::text) || (sha256)::text)))),
    CONSTRAINT blobs_state_value CHECK ((state = ANY (ARRAY['available'::text, 'orphaned'::text, 'deleting'::text, 'purge_pending'::text, 'purged'::text]))),
    CONSTRAINT blobs_blob_id_library_id_key UNIQUE (blob_id, library_id),
    CONSTRAINT blobs_library_id_store_id_purpose_sha256_key UNIQUE (library_id, store_id, purpose, sha256),
    CONSTRAINT blobs_pkey PRIMARY KEY (blob_id),
    CONSTRAINT blobs_store_id_object_key_key UNIQUE (store_id, object_key)
);
COMMENT ON TABLE carlina.blobs IS 'Opaque immutable object locators and verified content facts';
CREATE INDEX blobs_library_created ON carlina.blobs (library_id, created_at DESC, blob_id);

CREATE TRIGGER blobs_managed_purge_state_guard BEFORE UPDATE OF state ON carlina.blobs
    FOR EACH ROW
    EXECUTE FUNCTION carlina.guard_managed_purge_blob_state();

CREATE TABLE carlina.capture_date_correction_revisions (
    correction_revision_id uuid DEFAULT gen_random_uuid() CONSTRAINT capture_date_correction_revisio_correction_revision_id_not_null NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    observed_revision_id uuid NOT NULL,
    captured_local timestamp without time zone,
    resolved_at timestamptz,
    offset_minutes smallint,
    supersedes_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid CONSTRAINT capture_date_correction_revision_created_by_session_id_not_null NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    -- Somebody can know only the day, and need not know the time zone.
    day_only boolean DEFAULT false NOT NULL,
    CONSTRAINT capture_date_correction_revisions_generation_positive CHECK ((generation > 0)),
    CONSTRAINT capture_date_correction_revisions_offset_bounds CHECK (((offset_minutes IS NULL)
        OR ((offset_minutes >= '-840'::integer) AND (offset_minutes <= 840)))),
    CONSTRAINT capture_date_correction_revisions_request_format CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128)))),
    CONSTRAINT capture_date_correction_revisions_shape CHECK ((((offset_minutes IS NULL) = (resolved_at IS NULL))
        AND ((captured_local IS NOT NULL) OR ((offset_minutes IS NULL) AND (NOT day_only))))),
    CONSTRAINT capture_date_correction_revisions_utc_derivation CHECK ((resolved_at = ((captured_local - make_interval(mins => (offset_minutes)::integer)) AT TIME ZONE 'UTC'::text))),
    CONSTRAINT capture_date_correction_revisions_generation_unique UNIQUE (asset_id, generation),
    CONSTRAINT capture_date_correction_revisions_pkey PRIMARY KEY (correction_revision_id),
    CONSTRAINT capture_date_correction_revisions_revision_identity_unique UNIQUE (correction_revision_id, asset_id, library_id)
);
COMMENT ON TABLE carlina.capture_date_correction_revisions IS 'Append-only per-asset user capture-date corrections; raw metadata and source paths never enter this table';
COMMENT ON COLUMN carlina.capture_date_correction_revisions.captured_local IS 'Explicit local civil timestamp entered by a reviewer; it has no implicit timezone';
COMMENT ON COLUMN carlina.capture_date_correction_revisions.resolved_at IS 'UTC instant derived by the server from captured_local and offset_minutes';
CREATE INDEX capture_date_correction_revisions_asset_history ON carlina.capture_date_correction_revisions (asset_id, generation DESC, correction_revision_id DESC);
CREATE INDEX capture_date_correction_revisions_library_created ON carlina.capture_date_correction_revisions (library_id, created_at DESC, correction_revision_id DESC);

CREATE TRIGGER capture_date_correction_revisions_immutable BEFORE DELETE
    OR UPDATE ON carlina.capture_date_correction_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_capture_date_correction_revision_mutation();
CREATE TRIGGER capture_date_correction_revisions_valid BEFORE INSERT ON carlina.capture_date_correction_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_capture_date_correction_revision();

CREATE TABLE carlina.capture_date_correction_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_correction_revision_id uuid,
    active_correction_revision_id uuid,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT capture_date_correction_states_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT capture_date_correction_states_shape CHECK ((((generation = 0)
        AND (head_correction_revision_id IS NULL)
        AND (active_correction_revision_id IS NULL))
        OR ((generation > 0) AND (head_correction_revision_id IS NOT NULL)))),
    CONSTRAINT capture_date_correction_states_identity_unique UNIQUE (asset_id, library_id),
    CONSTRAINT capture_date_correction_states_pkey PRIMARY KEY (asset_id)
);
CREATE INDEX capture_date_correction_states_library_active ON carlina.capture_date_correction_states (library_id, asset_id)
    WHERE (active_correction_revision_id IS NOT NULL);

CREATE CONSTRAINT TRIGGER capture_date_correction_states_valid AFTER INSERT
    OR UPDATE ON carlina.capture_date_correction_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_capture_date_correction_state();

-- Who hears of what the gallery has changed on the disk: Nextcloud, for a folder on this server
-- that it shows as well, and one address that an administrator has chosen. That address is in the
-- settings, and its row here has no folder.
CREATE TABLE carlina.change_listeners (
    listener_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid,
    connector_account_id uuid,
    -- What the folder is called in that account.
    nextcloud_path text,
    secret_nonce bytea,
    secret_ciphertext bytea,
    worked_at timestamptz,
    -- Why it did not work the last time, and how often that was so since it last worked.
    problem text,
    failures integer DEFAULT 0 NOT NULL,
    next_try_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT change_listeners_check CHECK ((num_nonnulls(connector_account_id, nextcloud_path) =
CASE
    WHEN (source_binding_id IS NULL) THEN 0
    ELSE 2
END)),
    CONSTRAINT change_listeners_check1 CHECK ((num_nonnulls(secret_nonce, secret_ciphertext) =
CASE
    WHEN (source_binding_id IS NULL) THEN 2
    ELSE 0
END)),
    CONSTRAINT change_listeners_pkey PRIMARY KEY (listener_id),
    CONSTRAINT change_listeners_source_binding_id_key UNIQUE (source_binding_id)
);
CREATE UNIQUE INDEX change_listeners_one_address ON carlina.change_listeners ((true))
    WHERE (source_binding_id IS NULL);

-- What programs change in the name of a person, what people do with files, and what takes it back.
-- An entry is written together with the change, and both tables forget after 90 days. The entry of
-- a change about people has the ID of its step in people_steps.
CREATE TABLE carlina.change_log (
    change_id uuid DEFAULT gen_random_uuid() NOT NULL,
    -- The key of the program.
    session_id uuid,
    user_id uuid NOT NULL,
    at timestamptz DEFAULT clock_timestamp() NOT NULL,
    about text NOT NULL,
    -- As the program has asked for it. For anything but photos, "what" and "name".
    change jsonb NOT NULL,
    photos integer NOT NULL,
    refused integer DEFAULT 0 NOT NULL,
    -- The first three of the photos.
    sample uuid[] NOT NULL,
    undone_at timestamptz,
    CONSTRAINT change_log_about_check CHECK ((about = ANY (ARRAY['photos'::text, 'album'::text, 'tag'::text, 'file'::text, 'folder'::text, 'setting'::text, 'description'::text, 'person'::text]))),
    CONSTRAINT change_log_pkey PRIMARY KEY (change_id)
);
COMMENT ON COLUMN carlina.change_log.session_id IS 'The key of the program, or NULL if a person has done it.';
CREATE INDEX change_log_of_a_person ON carlina.change_log (user_id, at DESC, change_id DESC);

-- The steps that take a change back. They go when somebody has done so.
CREATE TABLE carlina.change_log_undo (
    change_id uuid NOT NULL,
    step bigint NOT NULL,
    photos uuid[] NOT NULL,
    -- A short hash of what the program has made of each photo. A photo that is different by now has
    -- been changed by somebody else, and stays as it is.
    left_as bigint[],
    change jsonb NOT NULL,
    CONSTRAINT change_log_undo_pkey PRIMARY KEY (change_id, step)
);
ALTER TABLE carlina.change_log_undo ALTER COLUMN step ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME carlina.change_log_undo_step_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

CREATE TABLE carlina.connector_accounts (
    connector_account_id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    external_identity_id uuid,
    provider text NOT NULL,
    server_url text NOT NULL,
    external_subject text NOT NULL,
    login_name text NOT NULL,
    display_name text,
    capabilities jsonb DEFAULT '{}'::jsonb NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    verified_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT connector_accounts_capabilities_object CHECK (((jsonb_typeof(capabilities) = 'object'::text)
        AND (octet_length((capabilities)::text) <= 65536))),
    CONSTRAINT connector_accounts_display_name_format CHECK (((display_name IS NULL)
        OR ((display_name = btrim(display_name))
            AND ((length(display_name) >= 1) AND (length(display_name) <= 200))))),
    CONSTRAINT connector_accounts_login_name_format CHECK (((login_name = btrim(login_name))
        AND ((length(login_name) >= 1) AND (length(login_name) <= 512)))),
    CONSTRAINT connector_accounts_provider_format CHECK ((provider ~ '^[a-z][a-z0-9._-]{0,63}$'::text)),
    CONSTRAINT connector_accounts_revocation_shape CHECK ((((state <> 'revoked'::text)
        AND (revoked_at IS NULL))
        OR ((state = 'revoked'::text) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT connector_accounts_server_url_format CHECK (((server_url = btrim(server_url))
        AND ((length(server_url) >= 8) AND (length(server_url) <= 2048)))),
    CONSTRAINT connector_accounts_state_value CHECK ((state = ANY (ARRAY['active'::text, 'reauthorization_required'::text, 'revoked'::text]))),
    CONSTRAINT connector_accounts_subject_format CHECK (((external_subject = btrim(external_subject))
        AND ((length(external_subject) >= 1) AND (length(external_subject) <= 512)))),
    CONSTRAINT connector_accounts_connector_account_id_user_id_key UNIQUE (connector_account_id, user_id),
    CONSTRAINT connector_accounts_pkey PRIMARY KEY (connector_account_id),
    CONSTRAINT connector_accounts_provider_server_url_external_subject_use_key UNIQUE (provider, server_url, external_subject, user_id)
);
COMMENT ON TABLE carlina.connector_accounts IS 'Per-user external source principals such as a canonical Nextcloud user';
CREATE UNIQUE INDEX connector_accounts_one_user ON carlina.connector_accounts (provider, server_url, external_subject)
    WHERE (state <> 'revoked'::text);
CREATE INDEX connector_accounts_user_state ON carlina.connector_accounts (user_id, state, connector_account_id);

CREATE TABLE carlina.connector_credentials (
    credential_id uuid DEFAULT gen_random_uuid() NOT NULL,
    connector_account_id uuid NOT NULL,
    secret_kind text NOT NULL,
    nonce bytea,
    ciphertext bytea,
    state text DEFAULT 'active'::text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_used_at timestamptz,
    revoked_at timestamptz,
    -- An app password that could not be deleted from Nextcloud waits longer after each attempt, as
    -- the ones that never belonged to an account do already.
    deletion_attempts integer DEFAULT 0 NOT NULL,
    next_deletion_at timestamptz,
    CONSTRAINT connector_credentials_ciphertext_size CHECK (((octet_length(ciphertext) >= 17)
        AND (octet_length(ciphertext) <= 16384))),
    CONSTRAINT connector_credentials_deletion_attempts_check CHECK ((deletion_attempts >= 0)),
    CONSTRAINT connector_credentials_envelope_state_shape CHECK ((((state = ANY (ARRAY['active'::text, 'superseded'::text]))
        AND (nonce IS NOT NULL)
        AND (ciphertext IS NOT NULL))
        OR ((state = 'revoked'::text) AND (nonce IS NULL) AND (ciphertext IS NULL)))),
    CONSTRAINT connector_credentials_nonce_size CHECK (((octet_length(nonce) >= 12)
        AND (octet_length(nonce) <= 32))),
    CONSTRAINT connector_credentials_revocation_shape CHECK ((((state = 'active'::text)
        AND (revoked_at IS NULL))
        OR ((state <> 'active'::text) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT connector_credentials_secret_kind_value CHECK ((secret_kind = 'app_password'::text)),
    CONSTRAINT connector_credentials_state_value CHECK ((state = ANY (ARRAY['active'::text, 'superseded'::text, 'revoked'::text]))),
    CONSTRAINT connector_credentials_pkey PRIMARY KEY (credential_id)
);
COMMENT ON TABLE carlina.connector_credentials IS 'Envelope-encrypted revocable source credentials; plaintext never enters the database';
CREATE UNIQUE INDEX connector_credentials_one_active_kind ON carlina.connector_credentials (connector_account_id, secret_kind)
    WHERE (state = 'active'::text);

CREATE TRIGGER connector_credentials_enforce_state BEFORE UPDATE ON carlina.connector_credentials
    FOR EACH ROW
    EXECUTE FUNCTION carlina.enforce_connector_credential_state();

-- Which photos an AI service outside the house may have, for search by meaning and for
-- descriptions: the uploaded photos of a library (the row without a source), or those of one
-- source. It counts for the address and the key that the provider had at the time, and until
-- somebody changes the source or its folders, which makes one of the numbers grow. The folder rules
-- for search and for descriptions are counted apart, so that a change of one does not stop the
-- other. Until now this was about one model and about search only. Nobody has allowed descriptions
-- with it, so it is not carried over.
CREATE TABLE carlina.consents (
    library_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    source_binding_id uuid,
    provider_config_digest character(64) NOT NULL,
    authority_revision bigint DEFAULT 0 NOT NULL,
    selection_generation bigint DEFAULT 0 NOT NULL,
    search_generation bigint DEFAULT 0 NOT NULL,
    description_generation bigint DEFAULT 0 NOT NULL,
    given_by uuid NOT NULL,
    given_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT consents_library_id_provider_id_source_binding_id_key UNIQUE NULLS NOT DISTINCT (library_id, provider_id, source_binding_id)
);

-- What people say about a photo in place of a model or the file, with one row for each photo. It
-- belongs to the photo and not to a version of its file. internal/photochanges writes it.
CREATE TABLE carlina.photo_corrections (
    asset_id uuid NOT NULL,
    -- Without a value, the model or the file is right. An empty text means that there is nothing of
    -- this kind in the photo. Landmarks have a line each.
    caption text,
    text text,
    landmarks text,
    -- Tags that a model or the file gives the photo, and that somebody has removed.
    hidden_tags uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    changed_at timestamptz DEFAULT now() NOT NULL,
    changed_by uuid NOT NULL,
    -- For the search.
    words text GENERATED ALWAYS AS (carlina.searchable(((((COALESCE(caption, ''::text) || '
'::text) || COALESCE(text, ''::text)) || '
'::text) || COALESCE(landmarks, ''::text)))) STORED NOT NULL,
    CONSTRAINT photo_corrections_pkey PRIMARY KEY (asset_id)
);

CREATE TABLE carlina.deep_zoom_eviction_blobs (
    eviction_id uuid NOT NULL,
    blob_id uuid NOT NULL,
    library_id uuid NOT NULL,
    backend_key text NOT NULL,
    object_key text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    detach_after_tile_id uuid,
    external_deleted_at timestamptz,
    completed_at timestamptz,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT deep_zoom_eviction_blobs_backend_key_format CHECK ((backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT deep_zoom_eviction_blobs_deleted_shape CHECK ((((state = 'deleted'::text)
        AND (external_deleted_at IS NOT NULL))
        OR ((state = ANY (ARRAY['pending'::text, 'deleting'::text, 'shared'::text]))
            AND (external_deleted_at IS NULL))
        OR (state = 'completed'::text))),
    CONSTRAINT deep_zoom_eviction_blobs_object_key_format CHECK ((((length(object_key) >= 1)
        AND (length(object_key) <= 1024))
        AND (object_key = btrim(object_key))
        AND (object_key !~ '(^|/)[.]{1,2}(/|$)'::text)
        AND (object_key !~ '^/'::text)
        AND (POSITION(('\'::text) IN (object_key)) = 0))),
    CONSTRAINT deep_zoom_eviction_blobs_state_value CHECK ((state = ANY (ARRAY['pending'::text, 'deleting'::text, 'deleted'::text, 'shared'::text, 'completed'::text]))),
    CONSTRAINT deep_zoom_eviction_blobs_pkey PRIMARY KEY (eviction_id, blob_id)
);
COMMENT ON TABLE carlina.deep_zoom_eviction_blobs IS 'Bounded external-delete and tile-detachment ledger using retained blob object keys';
CREATE INDEX deep_zoom_eviction_blobs_pending ON carlina.deep_zoom_eviction_blobs (eviction_id, state, blob_id);

CREATE TRIGGER deep_zoom_eviction_blobs_purged_blob_guard BEFORE INSERT
    OR UPDATE OF blob_id, library_id ON carlina.deep_zoom_eviction_blobs
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference_eviction();

-- Deep-zoom tiles are reconstructible cache artifacts, but cache reclamation cannot be a best-
-- effort row delete: an object-store delete is outside the database transaction. The parent row
-- fences one request/job per pyramid; child rows retain the catalog-owned object key and a bounded
-- cursor while a worker crosses that external boundary.
CREATE TABLE carlina.deep_zoom_evictions (
    eviction_id uuid DEFAULT gen_random_uuid() NOT NULL,
    pyramid_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    job_id uuid NOT NULL,
    state text DEFAULT 'queued'::text NOT NULL,
    scan_after_tile_id uuid,
    scan_completed_at timestamptz,
    active_blob_id uuid,
    next_blob_id uuid,
    last_error_code text,
    last_error_at timestamptz,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamptz,
    CONSTRAINT deep_zoom_evictions_completion_shape CHECK ((((state = 'completed'::text)
        AND (completed_at IS NOT NULL))
        OR ((state <> 'completed'::text) AND (completed_at IS NULL)))),
    CONSTRAINT deep_zoom_evictions_error_code_format CHECK (((last_error_code IS NULL)
        OR (last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT deep_zoom_evictions_state_value CHECK ((state = ANY (ARRAY['queued'::text, 'deleting'::text, 'completed'::text, 'failed'::text]))),
    CONSTRAINT deep_zoom_evictions_job_id_key UNIQUE (job_id),
    CONSTRAINT deep_zoom_evictions_pkey PRIMARY KEY (eviction_id),
    CONSTRAINT deep_zoom_evictions_pyramid_id_key UNIQUE (pyramid_id)
);
COMMENT ON TABLE carlina.deep_zoom_evictions IS 'One fenced durable deep-zoom cache reclamation checkpoint per pyramid';
CREATE INDEX deep_zoom_evictions_asset_active ON carlina.deep_zoom_evictions (asset_id, state, created_at, eviction_id)
    WHERE (state = ANY (ARRAY['queued'::text, 'deleting'::text, 'failed'::text]));

CREATE TRIGGER deep_zoom_evictions_purged_blob_guard BEFORE INSERT
    OR UPDATE OF active_blob_id, next_blob_id, library_id ON carlina.deep_zoom_evictions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference_eviction_head();

-- Deep zoom is deliberately independent from ordinary derivatives. A pyramid represents one
-- inspected current revision under the fixed IIIF 3 JPEG rendering contract; its coordinate rows
-- are created before native work begins so recovery can render only unfinished tiles.
CREATE TABLE carlina.deep_zoom_pyramids (
    pyramid_id uuid DEFAULT gen_random_uuid() NOT NULL,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source_blob_id uuid NOT NULL,
    source_sha256 character(64) NOT NULL,
    representation_contract text NOT NULL,
    render_contract text NOT NULL,
    tile_size integer NOT NULL,
    tile_overlap integer NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    maximum_scale_factor integer NOT NULL,
    tile_count integer NOT NULL,
    generation integer NOT NULL,
    job_id uuid NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT deep_zoom_pyramids_dimensions_positive CHECK (((width > 0) AND (height > 0))),
    CONSTRAINT deep_zoom_pyramids_generation_positive CHECK ((generation > 0)),
    CONSTRAINT deep_zoom_pyramids_render_contract CHECK ((render_contract = 'libvips-v1'::text)),
    CONSTRAINT deep_zoom_pyramids_representation_contract CHECK ((representation_contract = 'iiif3-jpeg-v1'::text)),
    CONSTRAINT deep_zoom_pyramids_scale_factor_power_of_two CHECK (((maximum_scale_factor > 0)
        AND ((maximum_scale_factor & (maximum_scale_factor - 1)) = 0))),
    CONSTRAINT deep_zoom_pyramids_source_digest_format CHECK ((source_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT deep_zoom_pyramids_tile_count_bounds CHECK (((tile_count >= 1) AND (tile_count <= 4096))),
    CONSTRAINT deep_zoom_pyramids_tile_geometry CHECK (((tile_size = 512) AND (tile_overlap = 0))),
    CONSTRAINT deep_zoom_pyramids_job_id_key UNIQUE (job_id),
    CONSTRAINT deep_zoom_pyramids_pkey PRIMARY KEY (pyramid_id),
    CONSTRAINT deep_zoom_pyramids_pyramid_id_revision_id_asset_id_library__key UNIQUE (pyramid_id, revision_id, asset_id, library_id),
    CONSTRAINT deep_zoom_pyramids_revision_id_representation_contract_rend_key UNIQUE (revision_id, representation_contract, render_contract, generation)
);
COMMENT ON TABLE carlina.deep_zoom_pyramids IS 'One job-backed fixed IIIF Image API 3 Level 0 JPEG pyramid per ready revision generation';
CREATE INDEX deep_zoom_pyramids_asset_generation ON carlina.deep_zoom_pyramids (asset_id, revision_id, generation DESC, pyramid_id);
CREATE INDEX deep_zoom_pyramids_revision_created ON carlina.deep_zoom_pyramids (revision_id, created_at DESC, pyramid_id);
CREATE INDEX deep_zoom_pyramids_source_blob ON carlina.deep_zoom_pyramids (source_blob_id);

CREATE TRIGGER deep_zoom_pyramids_purged_blob_guard BEFORE INSERT
    OR UPDATE OF source_blob_id, library_id ON carlina.deep_zoom_pyramids
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference_source();

CREATE TABLE carlina.deep_zoom_tiles (
    tile_id uuid DEFAULT gen_random_uuid() NOT NULL,
    pyramid_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scale_factor integer NOT NULL,
    tile_x integer NOT NULL,
    tile_y integer NOT NULL,
    region_x integer NOT NULL,
    region_y integer NOT NULL,
    region_width integer NOT NULL,
    region_height integer NOT NULL,
    output_width integer NOT NULL,
    output_height integer NOT NULL,
    object_key text NOT NULL,
    blob_id uuid,
    published_at timestamptz,
    CONSTRAINT deep_zoom_tiles_coordinates_nonnegative CHECK (((tile_x >= 0)
        AND (tile_y >= 0)
        AND (region_x >= 0)
        AND (region_y >= 0))),
    CONSTRAINT deep_zoom_tiles_dimensions_positive CHECK (((region_width > 0)
        AND (region_height > 0)
        AND (output_width > 0)
        AND (output_height > 0))),
    CONSTRAINT deep_zoom_tiles_publication_shape CHECK ((((blob_id IS NULL) AND (published_at IS NULL))
        OR ((blob_id IS NOT NULL) AND (published_at IS NOT NULL)))),
    CONSTRAINT deep_zoom_tiles_scale_factor_power_of_two CHECK (((scale_factor > 0)
        AND ((scale_factor & (scale_factor - 1)) = 0))),
    CONSTRAINT deep_zoom_tiles_pkey PRIMARY KEY (tile_id),
    CONSTRAINT deep_zoom_tiles_pyramid_id_scale_factor_tile_x_tile_y_key UNIQUE (pyramid_id, scale_factor, tile_x, tile_y)
);
COMMENT ON TABLE carlina.deep_zoom_tiles IS 'Precreated exact Level 0 tile coordinates; a row is ready only when its immutable cache blob is attached';
CREATE INDEX deep_zoom_tiles_blob_pyramid ON carlina.deep_zoom_tiles (blob_id, pyramid_id, tile_id)
    WHERE (blob_id IS NOT NULL);
CREATE INDEX deep_zoom_tiles_pyramid_blob ON carlina.deep_zoom_tiles (pyramid_id, blob_id, tile_id)
    WHERE (blob_id IS NOT NULL);
CREATE INDEX deep_zoom_tiles_pyramid_tile ON carlina.deep_zoom_tiles (pyramid_id, tile_id);
CREATE INDEX deep_zoom_tiles_unpublished ON carlina.deep_zoom_tiles (pyramid_id, scale_factor, tile_y, tile_x)
    WHERE (blob_id IS NULL);

CREATE TRIGGER deep_zoom_tiles_purged_blob_guard BEFORE INSERT
    OR UPDATE OF blob_id, library_id ON carlina.deep_zoom_tiles
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference_tile();

-- Most jobs can use the generic lease reaper. A registered kind has a domain-owned pending
-- publication which must be rolled back atomically with its terminal job state, so the owning
-- worker reaps it through that domain transaction instead. This is deliberately generic rather than
-- a jobs -> source-mutation dependency.
CREATE TABLE carlina.domain_recovered_job_kinds (
    queue text NOT NULL,
    kind text NOT NULL,
    CONSTRAINT domain_recovered_job_kinds_kind CHECK ((kind ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT domain_recovered_job_kinds_queue CHECK ((queue ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT domain_recovered_job_kinds_pkey PRIMARY KEY (queue, kind)
);

CREATE TABLE carlina.embedding_provider_profiles (
    provider_id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_key text NOT NULL,
    kind text NOT NULL,
    display_name text NOT NULL,
    config_digest character(64) NOT NULL,
    capabilities jsonb DEFAULT '{}'::jsonb NOT NULL,
    state text DEFAULT 'unavailable'::text NOT NULL,
    last_seen_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_probe_at timestamptz,
    last_probe_status text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    requires_disclosure boolean DEFAULT true NOT NULL,
    CONSTRAINT embedding_provider_profiles_capabilities_object CHECK (((jsonb_typeof(capabilities) = 'object'::text)
        AND (octet_length((capabilities)::text) <= 65536))),
    CONSTRAINT embedding_provider_profiles_digest_format CHECK ((config_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT embedding_provider_profiles_key_format CHECK ((provider_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT embedding_provider_profiles_kind_value CHECK ((kind = ANY (ARRAY['vertex'::text, 'llama_cpp'::text, 'openai_multimodal'::text, 'openai_compatible'::text, 'own'::text]))),
    CONSTRAINT embedding_provider_profiles_name_format CHECK (((display_name = btrim(display_name))
        AND ((length(display_name) >= 1) AND (length(display_name) <= 200)))),
    CONSTRAINT embedding_provider_profiles_probe_shape CHECK (((last_probe_status IS NULL)
        OR (last_probe_status = ANY (ARRAY['ok'::text, 'error'::text])))),
    CONSTRAINT embedding_provider_profiles_state_value CHECK ((state = ANY (ARRAY['active'::text, 'disabled'::text, 'unavailable'::text]))),
    CONSTRAINT embedding_provider_profiles_pkey PRIMARY KEY (provider_id),
    CONSTRAINT embedding_provider_profiles_provider_key_key UNIQUE (provider_key)
);
COMMENT ON TABLE carlina.embedding_provider_profiles IS 'Non-secret runtime provider identities and safe capabilities; endpoints and credentials remain outside PostgreSQL';

CREATE TRIGGER embedding_provider_kind_immutable BEFORE UPDATE OF kind ON carlina.embedding_provider_profiles
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_embedding_provider_kind_mutation();

CREATE TABLE carlina.embedding_spaces (
    space_id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_id uuid NOT NULL,
    space_key text NOT NULL,
    version integer NOT NULL,
    display_name text NOT NULL,
    model_id text NOT NULL,
    model_revision text NOT NULL,
    dimension integer NOT NULL,
    native_dimension integer NOT NULL,
    normalization text DEFAULT 'l2'::text NOT NULL,
    distance text DEFAULT 'cosine'::text NOT NULL,
    adapter_contract text NOT NULL,
    preprocessing_digest character(64) NOT NULL,
    input_recipe_key text NOT NULL,
    input_format_key text NOT NULL,
    query_instruction text DEFAULT ''::text NOT NULL,
    document_instruction text DEFAULT ''::text NOT NULL,
    definition_digest character(64) NOT NULL,
    state text DEFAULT 'unavailable'::text NOT NULL,
    last_seen_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    problem text DEFAULT ''::text NOT NULL,
    unused_since timestamptz,
    -- How long a photo took lately, if the gallery has measured it. That tells people how long all
    -- of them will take.
    seconds_per_photo real,
    CONSTRAINT embedding_spaces_contract_format CHECK ((adapter_contract ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT embedding_spaces_definition_digest_format CHECK ((definition_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT embedding_spaces_dimension_bounds CHECK ((((dimension >= 128) AND (dimension <= 4096))
        AND ((native_dimension >= dimension) AND (native_dimension <= 8192)))),
    CONSTRAINT embedding_spaces_distance_value CHECK ((distance = 'cosine'::text)),
    CONSTRAINT embedding_spaces_input_keys_format CHECK (((input_recipe_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)
        AND (input_format_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT embedding_spaces_instruction_bounds CHECK (((length(query_instruction) <= 2000)
        AND (length(document_instruction) <= 2000))),
    CONSTRAINT embedding_spaces_key_format CHECK ((space_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT embedding_spaces_model_id_format CHECK (((model_id = btrim(model_id))
        AND ((length(model_id) >= 1) AND (length(model_id) <= 300)))),
    CONSTRAINT embedding_spaces_model_revision_format CHECK (((model_revision = btrim(model_revision))
        AND ((length(model_revision) >= 1) AND (length(model_revision) <= 300)))),
    CONSTRAINT embedding_spaces_name_format CHECK (((display_name = btrim(display_name))
        AND ((length(display_name) >= 1) AND (length(display_name) <= 200)))),
    CONSTRAINT embedding_spaces_normalization_value CHECK ((normalization = 'l2'::text)),
    CONSTRAINT embedding_spaces_preprocessing_digest_format CHECK ((preprocessing_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT embedding_spaces_problem_check CHECK ((problem ~ '^[a-z_]{0,64}$'::text)),
    CONSTRAINT embedding_spaces_seconds_per_photo_check CHECK ((seconds_per_photo > (0)::double precision)),
    CONSTRAINT embedding_spaces_state_value CHECK ((state = ANY (ARRAY['active'::text, 'unavailable'::text, 'retired'::text]))),
    CONSTRAINT embedding_spaces_version_positive CHECK ((version > 0)),
    CONSTRAINT embedding_spaces_definition_digest_key UNIQUE (definition_digest),
    CONSTRAINT embedding_spaces_pkey PRIMARY KEY (space_id),
    CONSTRAINT embedding_spaces_provider_id_space_key_version_key UNIQUE (provider_id, space_key, version),
    CONSTRAINT embedding_spaces_space_id_dimension_key UNIQUE (space_id, dimension)
);
COMMENT ON TABLE carlina.embedding_spaces IS 'Immutable image/text coordinate-space definitions including exact model, revision, preprocessing, and dimensions';
COMMENT ON COLUMN carlina.embedding_spaces.problem IS 'Why the last check failed; empty when the space works or has not been checked since the server started';

CREATE TRIGGER embedding_spaces_immutable BEFORE DELETE OR UPDATE ON carlina.embedding_spaces
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_embedding_space_mutation();

-- The faces that new ones are compared with: up to a hundred of each person. The vectors are copies
-- of those in face_vectors. Those of another model than the one in use do not count.
CREATE TABLE carlina.exemplars (
    face_id uuid NOT NULL,
    person_id uuid NOT NULL,
    library_id uuid NOT NULL,
    confirmed boolean NOT NULL,
    model text NOT NULL,
    embedding public.halfvec NOT NULL,
    CONSTRAINT exemplars_pkey PRIMARY KEY (face_id)
);
ALTER TABLE ONLY carlina.exemplars ALTER COLUMN embedding SET STORAGE MAIN;
CREATE INDEX exemplars_person ON carlina.exemplars (person_id);

CREATE TABLE carlina.external_identities (
    identity_id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    provider text NOT NULL,
    issuer text NOT NULL,
    subject text NOT NULL,
    display_name text,
    email text,
    claims jsonb DEFAULT '{}'::jsonb NOT NULL,
    state text DEFAULT 'linked'::text NOT NULL,
    linked_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_authenticated_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT external_identities_claims_object CHECK (((jsonb_typeof(claims) = 'object'::text)
        AND (octet_length((claims)::text) <= 16384))),
    CONSTRAINT external_identities_display_name_format CHECK (((display_name IS NULL)
        OR ((display_name = btrim(display_name))
            AND ((length(display_name) >= 1) AND (length(display_name) <= 200))))),
    CONSTRAINT external_identities_email_format CHECK (((email IS NULL)
        OR ((email = lower(btrim(email))) AND ((length(email) >= 3) AND (length(email) <= 320))))),
    CONSTRAINT external_identities_issuer_format CHECK (((issuer = btrim(issuer))
        AND ((length(issuer) >= 8) AND (length(issuer) <= 2048)))),
    CONSTRAINT external_identities_provider_format CHECK ((provider ~ '^[a-z][a-z0-9._-]{0,63}$'::text)),
    CONSTRAINT external_identities_revocation_shape CHECK ((((state = 'linked'::text)
        AND (revoked_at IS NULL))
        OR ((state = 'revoked'::text) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT external_identities_state_value CHECK ((state = ANY (ARRAY['linked'::text, 'revoked'::text]))),
    CONSTRAINT external_identities_subject_format CHECK (((subject = btrim(subject))
        AND ((length(subject) >= 1) AND (length(subject) <= 512)))),
    CONSTRAINT external_identities_identity_id_user_id_key UNIQUE (identity_id, user_id),
    CONSTRAINT external_identities_pkey PRIMARY KEY (identity_id),
    CONSTRAINT external_identities_provider_issuer_subject_user_id_key UNIQUE (provider, issuer, subject, user_id)
);
COMMENT ON TABLE carlina.external_identities IS 'Verified sign-in identities; browser identity is separate from source credentials';
CREATE UNIQUE INDEX external_identities_one_user ON carlina.external_identities (provider, issuer, subject)
    WHERE (state = 'linked'::text);
CREATE INDEX external_identities_user_state ON carlina.external_identities (user_id, state, identity_id);

-- The versions of photos that have been searched. One without a face has a row too.
CREATE TABLE carlina.face_searches (
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    -- internal/media.FaceDetector at that time. Under another one, the photo is searched again.
    detector text NOT NULL,
    searched_at timestamptz DEFAULT statement_timestamp() NOT NULL,
    CONSTRAINT face_searches_detector_check CHECK ((detector <> ''::text)),
    CONSTRAINT face_searches_pkey PRIMARY KEY (revision_id)
);
CREATE INDEX face_searches_asset ON carlina.face_searches (asset_id);

-- What a model makes of a face: a direction in space. Two faces of the same person point in nearly
-- the same one. The vectors of two models cannot be compared, so a face can have one of each. That
-- way another model can work through the library while the present one stays in use. There is no
-- file to a vector, so it can go together with its face.
CREATE TABLE carlina.face_vectors (
    face_id uuid NOT NULL,
    -- Such as internal/media.SFace. All vectors of a model are equally long.
    model text NOT NULL,
    -- Its length is 1.
    embedding public.halfvec NOT NULL,
    CONSTRAINT face_vectors_model_check CHECK ((model <> ''::text)),
    CONSTRAINT face_vectors_pkey PRIMARY KEY (face_id, model)
);
ALTER TABLE ONLY carlina.face_vectors ALTER COLUMN embedding SET STORAGE MAIN;

-- Positions and lengths are fractions of the width or height of the upright photo.
CREATE TABLE carlina.faces (
    face_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    -- Somebody can be in a photo without a face that anybody could frame, for example from behind.
    -- That is a mark without a place. It counts for the photos of the person, and never stands for
    -- how they look.
    x real,
    y real,
    width real,
    height real,
    -- x and y of the eye on the left of the picture, the other eye, the tip of the nose, and the
    -- corners of the mouth on the left and right of the picture. A point of a face that is cut off
    -- can lie outside the photo.
    landmarks real[],
    -- How sure the detector was, up to 1. Below 0.75, many finds are no faces.
    score real,
    -- The longer side of the face in the original.
    pixels integer,
    -- The cut-out is a JPEG in the store of the previews, at faces/<first two characters of
    -- face_id>/<face_id>.jpg. It shows this part of the photo.
    store_id uuid,
    cutout_x real,
    cutout_y real,
    cutout_width real,
    cutout_height real,
    byte_length bigint,
    sha256 text,
    -- A face that somebody has marked: its place, without what a detector found. The cut-out,
    -- points and vector may come later from a job. A mark belongs to the photo's revision directly,
    -- so it does not depend on a face search being there.
    by_hand boolean DEFAULT false NOT NULL,
    -- A mark on a photo whose size changed may show somebody else now. Its job makes only the cut-
    -- out and looks for no points.
    skip_points boolean DEFAULT false NOT NULL,
    CONSTRAINT faces_by_hand_score CHECK ((by_hand = (score IS NULL))),
    CONSTRAINT faces_byte_length_check CHECK ((byte_length > 0)),
    CONSTRAINT faces_cutout_complete CHECK ((((store_id IS NULL)
        AND (cutout_x IS NULL)
        AND (cutout_y IS NULL)
        AND (cutout_width IS NULL)
        AND (cutout_height IS NULL)
        AND (byte_length IS NULL)
        AND (sha256 IS NULL))
        OR ((store_id IS NOT NULL)
            AND (cutout_x IS NOT NULL)
            AND (cutout_y IS NOT NULL)
            AND (cutout_width IS NOT NULL)
            AND (cutout_height IS NOT NULL)
            AND (byte_length IS NOT NULL)
            AND (sha256 IS NOT NULL)))),
    CONSTRAINT faces_cutout_height_check CHECK (((cutout_height > (0)::double precision)
        AND (cutout_height <= (1)::double precision))),
    CONSTRAINT faces_cutout_width_check CHECK (((cutout_width > (0)::double precision)
        AND (cutout_width <= (1)::double precision))),
    CONSTRAINT faces_cutout_x_check CHECK (((cutout_x >= (0)::double precision)
        AND (cutout_x <= (1)::double precision))),
    CONSTRAINT faces_cutout_y_check CHECK (((cutout_y >= (0)::double precision)
        AND (cutout_y <= (1)::double precision))),
    CONSTRAINT faces_finds_complete CHECK ((by_hand
        OR ((landmarks IS NOT NULL)
            AND (pixels IS NOT NULL)
            AND (store_id IS NOT NULL)
            AND (sha256 IS NOT NULL)))),
    CONSTRAINT faces_height_check CHECK (((height > (0)::double precision)
        AND (height <= (1)::double precision))),
    CONSTRAINT faces_landmarks_check CHECK (((cardinality(landmarks) = 10)
        AND (array_position(landmarks, NULL::real) IS NULL))),
    CONSTRAINT faces_only_marks_skip_points CHECK ((by_hand OR (NOT skip_points))),
    CONSTRAINT faces_pixels_check CHECK ((pixels > 0)),
    CONSTRAINT faces_place_complete CHECK ((num_nulls(x, y, width, height) = ANY (ARRAY[0, 4]))),
    CONSTRAINT faces_points_need_cutout CHECK (((landmarks IS NULL) OR (store_id IS NOT NULL))),
    CONSTRAINT faces_points_pair CHECK (((landmarks IS NULL) = (pixels IS NULL))),
    CONSTRAINT faces_score_check CHECK (((score > (0)::double precision)
        AND (score <= (1)::double precision))),
    CONSTRAINT faces_sha256_check CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT faces_width_check CHECK (((width > (0)::double precision)
        AND (width <= (1)::double precision))),
    CONSTRAINT faces_without_a_place CHECK (((x IS NOT NULL)
        OR (by_hand AND (NOT skip_points) AND (store_id IS NULL) AND (landmarks IS NULL)))),
    CONSTRAINT faces_x_check CHECK (((x >= (0)::double precision) AND (x <= (1)::double precision))),
    CONSTRAINT faces_y_check CHECK (((y >= (0)::double precision) AND (y <= (1)::double precision))),
    CONSTRAINT faces_pkey PRIMARY KEY (face_id)
);
CREATE INDEX faces_by_hand_revision ON carlina.faces (revision_id) WHERE by_hand;
CREATE INDEX faces_revision ON carlina.faces (revision_id);

-- Faces that somebody has taken from a person. They never come back by themselves.
CREATE TABLE carlina.faces_taken_away (
    face_id uuid NOT NULL,
    person_id uuid NOT NULL,
    CONSTRAINT faces_taken_away_pkey PRIMARY KEY (face_id, person_id)
);
CREATE INDEX faces_taken_away_person ON carlina.faces_taken_away (person_id);

-- One keyword of a library. Every part of a path is a keyword too, so that "Places" finds what has
-- "Places, Berlin". The ID is made from the library and the path in lower case.
CREATE TABLE carlina.file_keywords (
    keyword_id uuid NOT NULL,
    library_id uuid NOT NULL,
    path text[] NOT NULL,
    ancestors uuid[] NOT NULL,
    CONSTRAINT file_keywords_check CHECK ((cardinality(ancestors) = (cardinality(path) - 1))),
    CONSTRAINT file_keywords_path_check CHECK (((cardinality(path) >= 1) AND (cardinality(path) <= 8))),
    CONSTRAINT file_keywords_library_id_keyword_id_key UNIQUE (library_id, keyword_id),
    CONSTRAINT file_keywords_pkey PRIMARY KEY (keyword_id)
);
CREATE INDEX file_keywords_ancestors ON carlina.file_keywords USING gin (ancestors);

-- The gallery can move and rename photos, and make, move, rename and delete folders, where somebody
-- lets it change a folder. What moves as a whole has one row here: a photo with the files that
-- belong to it, or a folder. It is written before the first file moves. So whoever begins after a
-- crash knows where to look, and a scan knows that a file which it does not find has not gone, and
-- that one which it finds is not new.
CREATE TABLE carlina.file_moves (
    move_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    -- A folder is one part with everything in it. "trash" and "restore" are folders too.
    kind text NOT NULL,
    from_paths text[] NOT NULL,
    to_paths text[] NOT NULL,
    -- A name in between, or an empty one. Some drives take "beach" and "Beach" for the same.
    via_paths text[] NOT NULL,
    -- What tells each part from anything else that could be in its place.
    marks text[] NOT NULL,
    user_id uuid NOT NULL,
    session_id uuid NOT NULL,
    request_id text NOT NULL,
    -- For the log, when everything has moved. An undo has none.
    entry jsonb,
    -- Until then, only whoever has written this moves the parts, and afterwards nobody but the next
    -- scan.
    until timestamptz NOT NULL,
    -- Rows stay for a day, because a scan can have listed a folder before the move.
    done_at timestamptz,
    CONSTRAINT file_moves_check CHECK (((cardinality(from_paths) > 0)
        AND (cardinality(from_paths) = cardinality(to_paths))
        AND (cardinality(from_paths) = cardinality(via_paths))
        AND (cardinality(from_paths) = cardinality(marks)))),
    CONSTRAINT file_moves_kind_check CHECK ((kind = ANY (ARRAY['files'::text, 'folder'::text, 'trash'::text, 'restore'::text]))),
    CONSTRAINT file_moves_pkey PRIMARY KEY (move_id)
);
CREATE INDEX file_moves_done ON carlina.file_moves (done_at);

CREATE TABLE carlina.installation (
    singleton boolean DEFAULT true NOT NULL,
    installation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    created_at timestamptz DEFAULT transaction_timestamp() NOT NULL,
    encryption_key_check bytea,
    -- The model that answers, and the one that replaces it as soon as it knows all photos. The
    -- vectors of a model that is neither are deleted after a week.
    search_space_id uuid,
    next_search_space_id uuid,
    places_version text,
    CONSTRAINT installation_search_models_differ CHECK (((next_search_space_id IS NULL)
        OR (next_search_space_id IS DISTINCT FROM search_space_id))),
    CONSTRAINT installation_singleton_check CHECK (singleton),
    CONSTRAINT installation_pkey PRIMARY KEY (singleton)
);
COMMENT ON TABLE carlina.installation IS 'Stable identity and creation time for this Carlina Gallery catalog';
COMMENT ON COLUMN carlina.installation.encryption_key_check IS 'Nonce and ciphertext of a fixed text, sealed with the encryption key; empty until the first start with a key';
COMMENT ON COLUMN carlina.installation.places_version IS 'SHA-256 of the list that is in carlina.places';

CREATE TABLE carlina.job_attempts (
    job_id uuid NOT NULL,
    attempt_number integer NOT NULL,
    worker_id text NOT NULL,
    lease_token uuid NOT NULL,
    status text DEFAULT 'running'::text NOT NULL,
    started_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_heartbeat_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    finished_at timestamptz,
    error_code text,
    error_message text,
    CONSTRAINT job_attempts_error_code_format CHECK (((error_code IS NULL)
        OR (error_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT job_attempts_error_message_size CHECK (((error_message IS NULL)
        OR (length(error_message) <= 2048))),
    CONSTRAINT job_attempts_number_positive CHECK ((attempt_number >= 1)),
    CONSTRAINT job_attempts_status_shape CHECK ((((status = 'running'::text) AND (finished_at IS NULL))
        OR ((status <> 'running'::text) AND (finished_at IS NOT NULL)))),
    CONSTRAINT job_attempts_status_value CHECK ((status = ANY (ARRAY['running'::text, 'waiting'::text, 'succeeded'::text, 'retryable'::text, 'failed'::text, 'cancelled'::text, 'lease_expired'::text]))),
    CONSTRAINT job_attempts_worker_format CHECK (((worker_id = btrim(worker_id))
        AND ((length(worker_id) >= 1) AND (length(worker_id) <= 200)))),
    CONSTRAINT job_attempts_lease_token_key UNIQUE (lease_token),
    CONSTRAINT job_attempts_pkey PRIMARY KEY (job_id, attempt_number)
);
COMMENT ON TABLE carlina.job_attempts IS 'Immutable attempt identities and terminal facts for durable jobs';
CREATE INDEX job_attempts_status_started ON carlina.job_attempts (status, started_at, job_id);

CREATE TABLE carlina.jobs (
    job_id uuid DEFAULT gen_random_uuid() NOT NULL,
    queue text NOT NULL,
    kind text NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    state text DEFAULT 'queued'::text NOT NULL,
    priority smallint DEFAULT 0 NOT NULL,
    idempotency_key text,
    max_attempts smallint DEFAULT 5 NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    available_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    lease_owner text,
    lease_token uuid,
    lease_expires_at timestamptz,
    cancel_requested_at timestamptz,
    progress jsonb DEFAULT '{}'::jsonb NOT NULL,
    result jsonb,
    last_error_code text,
    last_error_message text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    started_at timestamptz,
    finished_at timestamptz,
    failure_count smallint DEFAULT 0 NOT NULL,
    CONSTRAINT jobs_attempt_bounds CHECK ((((max_attempts >= 1) AND (max_attempts <= 100))
        AND (attempt_count >= 0)
        AND ((failure_count >= 0) AND (failure_count <= max_attempts)))),
    CONSTRAINT jobs_cancellation_shape CHECK (((cancel_requested_at IS NULL)
        OR (state = ANY (ARRAY['running'::text, 'cancelled'::text])))),
    CONSTRAINT jobs_error_code_format CHECK (((last_error_code IS NULL)
        OR (last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT jobs_error_message_size CHECK (((last_error_message IS NULL)
        OR (length(last_error_message) <= 2048))),
    CONSTRAINT jobs_idempotency_key_format CHECK (((idempotency_key IS NULL)
        OR ((idempotency_key = btrim(idempotency_key))
            AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512))))),
    CONSTRAINT jobs_kind_format CHECK ((kind ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT jobs_lease_shape CHECK ((((state = 'running'::text)
        AND (lease_owner IS NOT NULL)
        AND (lease_token IS NOT NULL)
        AND (lease_expires_at IS NOT NULL)
        AND (finished_at IS NULL))
        OR ((state = ANY (ARRAY['queued'::text, 'waiting'::text]))
            AND (lease_owner IS NULL)
            AND (lease_token IS NULL)
            AND (lease_expires_at IS NULL)
            AND (finished_at IS NULL))
        OR ((state = ANY (ARRAY['succeeded'::text, 'cancelled'::text, 'dead'::text]))
            AND (lease_owner IS NULL)
            AND (lease_token IS NULL)
            AND (lease_expires_at IS NULL)
            AND (finished_at IS NOT NULL)))),
    CONSTRAINT jobs_payload_object CHECK (((jsonb_typeof(payload) = 'object'::text)
        AND (octet_length((payload)::text) <= 1048576))),
    CONSTRAINT jobs_progress_object CHECK (((jsonb_typeof(progress) = 'object'::text)
        AND (octet_length((progress)::text) <= 65536))),
    CONSTRAINT jobs_queue_format CHECK ((queue ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT jobs_result_document CHECK (((result IS NULL) OR (octet_length((result)::text) <= 1048576))),
    CONSTRAINT jobs_state_value CHECK ((state = ANY (ARRAY['queued'::text, 'waiting'::text, 'running'::text, 'succeeded'::text, 'cancelled'::text, 'dead'::text]))),
    CONSTRAINT jobs_pkey PRIMARY KEY (job_id)
);
COMMENT ON TABLE carlina.jobs IS 'Durable PostgreSQL work queue with fenced leases, cancellation, and bounded retries';
CREATE INDEX jobs_claim_order ON carlina.jobs (queue, priority DESC, available_at, created_at, job_id)
    WHERE (state = 'queued'::text);
CREATE INDEX jobs_expired_leases ON carlina.jobs (lease_expires_at, job_id) WHERE (state = 'running'::text);
CREATE UNIQUE INDEX jobs_idempotency_key_unique ON carlina.jobs (idempotency_key)
    WHERE (idempotency_key IS NOT NULL);
CREATE INDEX jobs_state_updated ON carlina.jobs (state, updated_at DESC, job_id);

CREATE TRIGGER jobs_announce_urgent AFTER INSERT OR UPDATE OF state, priority, available_at ON carlina.jobs
    FOR EACH ROW
    WHEN (((new.state = 'queued'::text)
        AND (new.priority >= 850)
        AND (new.available_at <= clock_timestamp())))
    EXECUTE FUNCTION carlina.announce_urgent_job();
CREATE CONSTRAINT TRIGGER source_mutation_jobs_terminal AFTER UPDATE OF state ON carlina.jobs DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((old.state IS DISTINCT FROM new.state)
        AND (new.state = ANY (ARRAY['succeeded'::text, 'dead'::text, 'cancelled'::text]))))
    EXECUTE FUNCTION carlina.validate_source_mutation_terminal_job();

-- What AI services have seen in photos, with one row for each detail and for each entry of the
-- queue that has asked for it. One of the rows is shown. The others were shown before, and come
-- back when an entry is taken back with its results. What people have corrected is in
-- analysis_review_revisions and always wins.
CREATE TABLE carlina.photo_descriptions (
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    detail text NOT NULL,
    entry_id uuid,
    shown boolean NOT NULL,
    -- Landmarks have a line each. An empty text means that there is nothing of this kind in the
    -- photo.
    text text DEFAULT ''::text NOT NULL,
    tag_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    -- Tags that the library does not have.
    proposed text[] DEFAULT '{}'::text[] NOT NULL,
    model text NOT NULL,
    made_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT photo_descriptions_detail_check CHECK ((detail = ANY (ARRAY['tags'::text, 'caption'::text, 'text'::text, 'landmarks'::text]))),
    CONSTRAINT photo_descriptions_asset_id_detail_entry_id_key UNIQUE NULLS NOT DISTINCT (asset_id, detail, entry_id)
);
CREATE INDEX photo_descriptions_entry ON carlina.photo_descriptions (entry_id) WHERE (entry_id IS NOT NULL);
CREATE INDEX photo_descriptions_proposed ON carlina.photo_descriptions (asset_id)
    WHERE (shown AND (proposed <> '{}'::text[]));
CREATE UNIQUE INDEX photo_descriptions_shown ON carlina.photo_descriptions (asset_id, detail) WHERE shown;
CREATE INDEX photo_descriptions_text ON carlina.photo_descriptions USING gin (carlina.searchable(text) public.gin_trgm_ops) WHERE shown;

CREATE TABLE carlina.libraries (
    library_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_key text NOT NULL,
    name text NOT NULL,
    original_store_id uuid NOT NULL,
    preview_store_id uuid,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    -- Only the date of a file needs a time zone, because a file knows no clock.
    time_zone text DEFAULT 'UTC'::text NOT NULL,
    -- The language of the tags with which the library began.
    language text DEFAULT 'en'::text NOT NULL,
    CONSTRAINT libraries_key_format CHECK ((library_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT libraries_language_check CHECK ((language = ANY (ARRAY['en'::text, 'pl'::text]))),
    CONSTRAINT libraries_name_format CHECK (((name = btrim(name))
        AND ((length(name) >= 1) AND (length(name) <= 200)))),
    CONSTRAINT libraries_library_id_original_store_id_key UNIQUE (library_id, original_store_id),
    CONSTRAINT libraries_library_key_key UNIQUE (library_key),
    CONSTRAINT libraries_pkey PRIMARY KEY (library_id)
);
COMMENT ON TABLE carlina.libraries IS 'A library of photos, with the stores of its originals and of its previews';

CREATE TRIGGER libraries_retention_policy_seed AFTER INSERT ON carlina.libraries
    FOR EACH ROW
    EXECUTE FUNCTION carlina.seed_retention_policy_after_library_insert();
CREATE TRIGGER libraries_taxonomy_seed AFTER INSERT ON carlina.libraries
    FOR EACH ROW
    EXECUTE FUNCTION carlina.seed_taxonomy_after_library_insert();
CREATE TRIGGER libraries_trash_library_projection_seed AFTER INSERT ON carlina.libraries
    FOR EACH ROW
    EXECUTE FUNCTION carlina.seed_trash_library_projection_after_library_insert();

CREATE TABLE carlina.library_memberships (
    library_id uuid NOT NULL,
    user_id uuid NOT NULL,
    role text NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    location_precision text DEFAULT 'exact'::text NOT NULL,
    membership_revision bigint DEFAULT 1 NOT NULL,
    created_by uuid,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT library_memberships_precision_value CHECK ((location_precision = ANY (ARRAY['exact'::text, 'coarse'::text, 'hidden'::text]))),
    CONSTRAINT library_memberships_revision_positive CHECK ((membership_revision > 0)),
    CONSTRAINT library_memberships_revocation_shape CHECK ((((state = 'active'::text)
        AND (revoked_at IS NULL))
        OR ((state = 'revoked'::text) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT library_memberships_role_value CHECK ((role = ANY (ARRAY['owner'::text, 'manager'::text, 'contributor'::text, 'viewer'::text]))),
    CONSTRAINT library_memberships_state_value CHECK ((state = ANY (ARRAY['active'::text, 'revoked'::text]))),
    CONSTRAINT library_memberships_pkey PRIMARY KEY (library_id, user_id)
);
COMMENT ON TABLE carlina.library_memberships IS 'Role and location-release authorization for one user in one library';
CREATE INDEX library_memberships_user_state ON carlina.library_memberships (user_id, state, library_id);

-- Search goes on for a library only as long as the person who switched it on still manages it.
CREATE TABLE carlina.library_search (
    library_id uuid NOT NULL,
    enabled boolean NOT NULL,
    changed_by uuid NOT NULL,
    changed_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT library_search_pkey PRIMARY KEY (library_id)
);

-- One row for every photo that can be shown, with what decides its place in a list. A list then
-- reads only the rows of its page, and not the whole library. internal/photos says what belongs
-- into it and brings it up to date in the same transaction as every change.
CREATE TABLE carlina.listed_photos (
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    -- The source, or the library for photos that the gallery keeps itself.
    origin_id uuid NOT NULL,
    folder_id uuid,
    name text NOT NULL,
    added_at timestamptz NOT NULL,
    taken_at timestamp without time zone NOT NULL,
    taken_from text NOT NULL,
    taken_offset smallint,
    proportion real NOT NULL,
    trashed_at timestamptz,
    CONSTRAINT listed_photos_taken_from_check CHECK ((taken_from = ANY (ARRAY['correction'::text, 'corrected day'::text, 'camera'::text, 'name'::text, 'day in name'::text, 'file'::text, 'import'::text]))),
    CONSTRAINT listed_photos_pkey PRIMARY KEY (asset_id)
);
COMMENT ON COLUMN carlina.listed_photos.taken_at IS 'What a clock showed where the photo was taken. A photo without a date has the time of its import, 2,000 years earlier, so that it comes last.';
COMMENT ON COLUMN carlina.listed_photos.taken_offset IS 'Minutes of that clock ahead of UTC, if somebody knows them.';
COMMENT ON COLUMN carlina.listed_photos.proportion IS 'Width divided by height, from 0.5 to 2.5. Their sum says how tall a month is on a page before it is loaded.';
COMMENT ON COLUMN carlina.listed_photos.trashed_at IS 'When somebody moved the photo to the trash. It is null for all others, and as soon as somebody takes the photo out again.';
CREATE INDEX listed_photos_added ON carlina.listed_photos (added_at DESC, asset_id DESC)
    INCLUDE (origin_id, proportion)
    WHERE (trashed_at IS NULL);
CREATE INDEX listed_photos_folder ON carlina.listed_photos (folder_id, lower(NORMALIZE(name, NFC)), asset_id)
    WHERE (trashed_at IS NULL);
CREATE INDEX listed_photos_name ON carlina.listed_photos USING gin (lower(NORMALIZE(name, NFC)) public.gin_trgm_ops)
    WHERE (trashed_at IS NULL);
CREATE INDEX listed_photos_taken ON carlina.listed_photos (taken_at DESC, asset_id DESC)
    INCLUDE (origin_id, taken_from, proportion)
    WHERE (trashed_at IS NULL);
CREATE INDEX listed_photos_trashed ON carlina.listed_photos (trashed_at DESC, asset_id DESC)
    INCLUDE (origin_id, proportion)
    WHERE (trashed_at IS NOT NULL);

CREATE TABLE carlina.local_credentials (
    user_id uuid NOT NULL,
    password_hash text NOT NULL,
    failed_attempts smallint DEFAULT 0 NOT NULL,
    locked_until timestamptz,
    password_changed_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT local_credentials_attempt_bounds CHECK (((failed_attempts >= 0) AND (failed_attempts <= 100))),
    CONSTRAINT local_credentials_hash_format CHECK (((password_hash ~~ '$argon2id$%'::text)
        AND ((length(password_hash) >= 40) AND (length(password_hash) <= 512)))),
    CONSTRAINT local_credentials_pkey PRIMARY KEY (user_id)
);

CREATE TABLE carlina.managed_ingests (
    idempotency_key text NOT NULL,
    library_id uuid NOT NULL,
    blob_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    job_id uuid NOT NULL,
    source_filename text NOT NULL,
    media_type text NOT NULL,
    byte_length bigint NOT NULL,
    sha256 character(64) NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT managed_ingests_byte_length_nonnegative CHECK ((byte_length >= 0)),
    CONSTRAINT managed_ingests_filename_format CHECK (((source_filename = btrim(source_filename))
        AND ((length(source_filename) >= 1) AND (length(source_filename) <= 1024)))),
    CONSTRAINT managed_ingests_key_format CHECK (((idempotency_key = btrim(idempotency_key))
        AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512)))),
    CONSTRAINT managed_ingests_media_type_format CHECK ((media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text)),
    CONSTRAINT managed_ingests_sha256_format CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT managed_ingests_pkey PRIMARY KEY (library_id, idempotency_key)
);
COMMENT ON TABLE carlina.managed_ingests IS 'Externally supplied idempotency keys bound to committed managed-original effects';
-- Finished preview jobs are deleted after a day. PostgreSQL then looks for references in these
-- tables, which have a row for every photo.
CREATE INDEX managed_ingests_job ON carlina.managed_ingests (job_id);
CREATE INDEX managed_ingests_library_created ON carlina.managed_ingests (library_id, created_at DESC, idempotency_key);

CREATE TRIGGER managed_ingests_purged_blob_guard BEFORE INSERT ON carlina.managed_ingests
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference();
CREATE TRIGGER managed_ingests_purged_blob_update_guard BEFORE UPDATE OF blob_id, library_id ON carlina.managed_ingests
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference();

CREATE TABLE carlina.managed_purge_confirmations (
    confirmation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    lifecycle_generation bigint NOT NULL,
    policy_generation bigint NOT NULL,
    hold_generation bigint NOT NULL,
    user_id uuid NOT NULL,
    session_id uuid NOT NULL,
    token_digest character(64) NOT NULL,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    -- A confirmation must predate the command transaction. Its row xmin is deliberately changed by
    -- consumption, so retain the creation witness.
    created_xid xid8 DEFAULT pg_current_xact_id() NOT NULL,
    CONSTRAINT managed_purge_confirmations_digest CHECK ((token_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT managed_purge_confirmations_lifetime CHECK (((expires_at > created_at)
        AND (expires_at <= (created_at + '00:05:00'::interval)))),
    CONSTRAINT managed_purge_confirmations_pkey PRIMARY KEY (confirmation_id)
);
CREATE INDEX managed_purge_confirmations_expiry ON carlina.managed_purge_confirmations (expires_at)
    WHERE (consumed_at IS NULL);

CREATE CONSTRAINT TRIGGER managed_purge_confirmations_for_file AFTER INSERT ON carlina.managed_purge_confirmations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (carlina.photo_has_file(new.asset_id))
    EXECUTE FUNCTION carlina.validate_confirmation_for_file();
CREATE TRIGGER managed_purge_confirmations_immutable BEFORE UPDATE ON carlina.managed_purge_confirmations
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_managed_purge_confirmation_rewrite();
CREATE CONSTRAINT TRIGGER managed_purge_confirmations_publication AFTER INSERT ON carlina.managed_purge_confirmations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN ((NOT carlina.photo_has_file(new.asset_id)))
    EXECUTE FUNCTION carlina.validate_managed_purge_confirmation_publication();

CREATE TABLE carlina.managed_purge_events (
    purge_event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    purge_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    transition text NOT NULL,
    generation bigint NOT NULL,
    failure_code text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT managed_purge_events_failure CHECK (((failure_code IS NULL)
        OR (failure_code = ANY (ARRAY['authority_lost'::text, 'plan_blocked'::text, 'store_ambiguous'::text, 'store_unavailable'::text, 'lease_recovered'::text, 'file_changed'::text])))),
    CONSTRAINT managed_purge_events_transition CHECK ((transition = ANY (ARRAY['requested'::text, 'delete_started'::text, 'completed'::text, 'reconcile_required'::text, 'rolled_back'::text]))),
    CONSTRAINT managed_purge_events_pkey PRIMARY KEY (purge_event_id),
    CONSTRAINT managed_purge_events_purge_id_transition_generation_key UNIQUE (purge_id, transition, generation)
);

CREATE TRIGGER managed_purge_events_immutable BEFORE DELETE OR UPDATE ON carlina.managed_purge_events
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();
CREATE CONSTRAINT TRIGGER managed_purge_events_publication AFTER INSERT ON carlina.managed_purge_events DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_managed_purge_event_publication();

CREATE TABLE carlina.managed_purge_intents (
    purge_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    execution_generation bigint NOT NULL,
    policy_generation bigint NOT NULL,
    hold_generation bigint NOT NULL,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    -- A non-secret sentinel default lets the deferred publication fence classify forged direct-DML
    -- attempts as its deliberate 23514 authority failure; Repository publication always supplies
    -- the real confirmation digest.
    confirmation_digest character(64) DEFAULT repeat('0'::text, 64) NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    failure_code text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamptz,
    CONSTRAINT managed_purge_intents_confirmation_digest CHECK ((confirmation_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT managed_purge_intents_digest CHECK ((command_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT managed_purge_intents_failure CHECK (((failure_code IS NULL)
        OR (failure_code = ANY (ARRAY['authority_lost'::text, 'plan_blocked'::text, 'store_ambiguous'::text, 'store_unavailable'::text, 'lease_recovered'::text, 'file_changed'::text])))),
    CONSTRAINT managed_purge_intents_generation CHECK (((execution_generation > 0)
        AND (policy_generation >= 0)
        AND (hold_generation >= 0))),
    CONSTRAINT managed_purge_intents_idempotency CHECK (((idempotency_key = btrim(idempotency_key))
        AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512)))),
    CONSTRAINT managed_purge_intents_request CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128)))),
    CONSTRAINT managed_purge_intents_shape CHECK ((((state = 'pending'::text) AND (completed_at IS NULL))
        OR ((state <> 'pending'::text) AND (completed_at IS NOT NULL)))),
    CONSTRAINT managed_purge_intents_state CHECK ((state = ANY (ARRAY['pending'::text, 'completed'::text, 'reconcile_required'::text, 'rolled_back'::text]))),
    CONSTRAINT managed_purge_intents_asset_id_created_by_user_id_idempoten_key UNIQUE (asset_id, created_by_user_id, idempotency_key),
    CONSTRAINT managed_purge_intents_pkey PRIMARY KEY (purge_id),
    CONSTRAINT managed_purge_intents_purge_id_asset_id_library_id_key UNIQUE (purge_id, asset_id, library_id)
);
COMMENT ON TABLE carlina.managed_purge_intents IS 'Immutable owner-confirmed managed-original purge authority; it retains catalog/history tombstones.';
CREATE INDEX managed_purge_intents_pending ON carlina.managed_purge_intents (state, created_at)
    WHERE (state = ANY (ARRAY['pending'::text, 'reconcile_required'::text]));

CREATE CONSTRAINT TRIGGER managed_purge_intents_for_file AFTER INSERT ON carlina.managed_purge_intents DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (carlina.photo_has_file(new.asset_id))
    EXECUTE FUNCTION carlina.validate_purge_of_file();
CREATE TRIGGER managed_purge_intents_immutable BEFORE DELETE OR UPDATE ON carlina.managed_purge_intents
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();
CREATE CONSTRAINT TRIGGER managed_purge_intents_publication AFTER INSERT ON carlina.managed_purge_intents DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN ((NOT carlina.photo_has_file(new.asset_id)))
    EXECUTE FUNCTION carlina.validate_managed_purge_intent_publication();
CREATE CONSTRAINT TRIGGER managed_purge_intents_terminal AFTER UPDATE OF state, failure_code, completed_at ON carlina.managed_purge_intents DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_managed_purge_intent_terminal();

CREATE TABLE carlina.managed_purge_plan_items (
    purge_id uuid NOT NULL,
    ordinal integer NOT NULL,
    blob_id uuid NOT NULL,
    library_id uuid NOT NULL,
    backend_key text NOT NULL,
    store_id uuid NOT NULL,
    object_key text NOT NULL,
    sha256 character(64) NOT NULL,
    byte_length bigint NOT NULL,
    delete_started_at timestamptz,
    delete_started_job_id uuid,
    delete_started_attempt integer,
    delete_started_lease_token uuid,
    verified_at timestamptz,
    CONSTRAINT managed_purge_plan_items_backend CHECK ((backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT managed_purge_plan_items_bytes CHECK ((byte_length >= 0)),
    CONSTRAINT managed_purge_plan_items_key CHECK ((((length(object_key) >= 1)
        AND (length(object_key) <= 1024))
        AND (object_key = btrim(object_key)))),
    CONSTRAINT managed_purge_plan_items_marker_attempt CHECK (((delete_started_attempt IS NULL)
        OR (delete_started_attempt > 0))),
    CONSTRAINT managed_purge_plan_items_marker_shape CHECK ((((delete_started_at IS NULL)
        AND (delete_started_job_id IS NULL)
        AND (delete_started_attempt IS NULL)
        AND (delete_started_lease_token IS NULL)
        AND (verified_at IS NULL))
        OR ((delete_started_at IS NOT NULL)
            AND (delete_started_job_id IS NOT NULL)
            AND (delete_started_attempt IS NOT NULL)
            AND (delete_started_lease_token IS NOT NULL)))),
    CONSTRAINT managed_purge_plan_items_ordinal CHECK ((ordinal > 0)),
    CONSTRAINT managed_purge_plan_items_sha CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT managed_purge_plan_items_pkey PRIMARY KEY (purge_id, ordinal),
    CONSTRAINT managed_purge_plan_items_purge_id_blob_id_key UNIQUE (purge_id, blob_id)
);
COMMENT ON TABLE carlina.managed_purge_plan_items IS 'Private frozen physical original-blob plan. Object identity never leaves worker/core storage authority.';

CREATE TRIGGER managed_purge_plan_items_immutable BEFORE DELETE OR UPDATE ON carlina.managed_purge_plan_items
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();
CREATE CONSTRAINT TRIGGER managed_purge_plan_marker_valid AFTER UPDATE OF delete_started_at, verified_at ON carlina.managed_purge_plan_items DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_managed_purge_plan_marker();

CREATE TABLE carlina.nextcloud_credential_cleanups (
    cleanup_id uuid DEFAULT gen_random_uuid() NOT NULL,
    server_url text NOT NULL,
    login_name text NOT NULL,
    secret_hash character(64) NOT NULL,
    reason text NOT NULL,
    nonce bytea,
    ciphertext bytea,
    state text DEFAULT 'pending'::text NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    next_attempt_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_attempt_at timestamptz,
    completed_at timestamptz,
    last_error_code text,
    own_network boolean NOT NULL,
    CONSTRAINT nextcloud_credential_cleanups_attempt_bounds CHECK (((attempt_count >= 0)
        AND (attempt_count <= 1000000))),
    CONSTRAINT nextcloud_credential_cleanups_ciphertext_size CHECK (((ciphertext IS NULL)
        OR ((octet_length(ciphertext) >= 17) AND (octet_length(ciphertext) <= 16384)))),
    CONSTRAINT nextcloud_credential_cleanups_error_format CHECK (((last_error_code IS NULL)
        OR (last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT nextcloud_credential_cleanups_hash_format CHECK ((secret_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT nextcloud_credential_cleanups_login_format CHECK (((login_name = btrim(login_name))
        AND ((length(login_name) >= 1) AND (length(login_name) <= 512)))),
    CONSTRAINT nextcloud_credential_cleanups_nonce_size CHECK (((nonce IS NULL)
        OR ((octet_length(nonce) >= 12) AND (octet_length(nonce) <= 32)))),
    CONSTRAINT nextcloud_credential_cleanups_reason_format CHECK ((reason ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT nextcloud_credential_cleanups_server_format CHECK (((server_url = btrim(server_url))
        AND ((length(server_url) >= 8) AND (length(server_url) <= 2048)))),
    CONSTRAINT nextcloud_credential_cleanups_state_shape CHECK ((((state = 'pending'::text)
        AND (nonce IS NOT NULL)
        AND (ciphertext IS NOT NULL)
        AND (completed_at IS NULL))
        OR ((state = 'deleted'::text)
            AND (nonce IS NULL)
            AND (ciphertext IS NULL)
            AND (completed_at IS NOT NULL)))),
    CONSTRAINT nextcloud_credential_cleanups_state_value CHECK ((state = ANY (ARRAY['pending'::text, 'deleted'::text]))),
    CONSTRAINT nextcloud_credential_cleanups_pkey PRIMARY KEY (cleanup_id),
    CONSTRAINT nextcloud_credential_cleanups_secret_hash_key UNIQUE (secret_hash)
);
COMMENT ON TABLE carlina.nextcloud_credential_cleanups IS 'Encrypted retry queue for one-time Nextcloud app passwords that could not be persisted or immediately deleted';
CREATE INDEX nextcloud_credential_cleanups_pending_attempt ON carlina.nextcloud_credential_cleanups (next_attempt_at, cleanup_id)
    WHERE (state = 'pending'::text);

CREATE TRIGGER nextcloud_credential_cleanups_enforce_state BEFORE UPDATE ON carlina.nextcloud_credential_cleanups
    FOR EACH ROW
    EXECUTE FUNCTION carlina.enforce_nextcloud_credential_cleanup_state();

CREATE TABLE carlina.nextcloud_login_flows (
    flow_id uuid DEFAULT gen_random_uuid() NOT NULL,
    browser_secret_hash character(64) NOT NULL,
    expected_server_url text NOT NULL,
    login_url text NOT NULL,
    poll_url text NOT NULL,
    nonce bytea,
    poll_token_ciphertext bytea,
    initiated_by_session uuid,
    state text DEFAULT 'pending'::text NOT NULL,
    attempt_count smallint DEFAULT 0 NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    expires_at timestamptz NOT NULL,
    completed_at timestamptz,
    failure_code text,
    CONSTRAINT nextcloud_login_flows_attempt_bounds CHECK (((attempt_count >= 0) AND (attempt_count <= 500))),
    CONSTRAINT nextcloud_login_flows_ciphertext_size CHECK (((poll_token_ciphertext IS NULL)
        OR ((octet_length(poll_token_ciphertext) >= 17) AND (octet_length(poll_token_ciphertext) <= 16384)))),
    CONSTRAINT nextcloud_login_flows_envelope_state_shape CHECK ((((state = 'pending'::text)
        AND (nonce IS NOT NULL)
        AND (poll_token_ciphertext IS NOT NULL))
        OR ((state <> 'pending'::text) AND (nonce IS NULL) AND (poll_token_ciphertext IS NULL)))),
    CONSTRAINT nextcloud_login_flows_expected_server_format CHECK (((expected_server_url = btrim(expected_server_url))
        AND ((length(expected_server_url) >= 8) AND (length(expected_server_url) <= 2048)))),
    CONSTRAINT nextcloud_login_flows_expiry_shape CHECK ((expires_at > created_at)),
    CONSTRAINT nextcloud_login_flows_login_url_format CHECK (((login_url = btrim(login_url))
        AND ((length(login_url) >= 8) AND (length(login_url) <= 4096)))),
    CONSTRAINT nextcloud_login_flows_nonce_size CHECK (((octet_length(nonce) >= 12)
        AND (octet_length(nonce) <= 32))),
    CONSTRAINT nextcloud_login_flows_poll_url_format CHECK (((poll_url = btrim(poll_url))
        AND ((length(poll_url) >= 8) AND (length(poll_url) <= 4096)))),
    CONSTRAINT nextcloud_login_flows_secret_hash_format CHECK ((browser_secret_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT nextcloud_login_flows_state_value CHECK ((state = ANY (ARRAY['pending'::text, 'completed'::text, 'expired'::text, 'failed'::text, 'cancelled'::text]))),
    CONSTRAINT nextcloud_login_flows_terminal_shape CHECK ((((state = 'pending'::text)
        AND (completed_at IS NULL)
        AND (failure_code IS NULL)
        AND (poll_token_ciphertext IS NOT NULL))
        OR ((state = 'completed'::text)
            AND (completed_at IS NOT NULL)
            AND (failure_code IS NULL)
            AND (poll_token_ciphertext IS NULL))
        OR ((state = ANY (ARRAY['expired'::text, 'cancelled'::text]))
            AND (completed_at IS NOT NULL)
            AND (poll_token_ciphertext IS NULL))
        OR ((state = 'failed'::text)
            AND (completed_at IS NOT NULL)
            AND (failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text)
            AND (poll_token_ciphertext IS NULL)))),
    CONSTRAINT nextcloud_login_flows_pkey PRIMARY KEY (flow_id)
);
COMMENT ON TABLE carlina.nextcloud_login_flows IS 'Durable encrypted Nextcloud Login Flow v2 transactions with browser-bound polling';
CREATE INDEX nextcloud_login_flows_pending_expiry ON carlina.nextcloud_login_flows (expires_at, flow_id)
    WHERE (state = 'pending'::text);

CREATE TRIGGER nextcloud_login_flows_enforce_state BEFORE UPDATE ON carlina.nextcloud_login_flows
    FOR EACH ROW
    EXECUTE FUNCTION carlina.enforce_nextcloud_login_flow_state();

CREATE TABLE carlina.nextcloud_mutation_credential_holds (
    mutation_id uuid NOT NULL,
    credential_id uuid NOT NULL,
    released_at timestamptz,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT nextcloud_mutation_credential_holds_pkey PRIMARY KEY (mutation_id),
    CONSTRAINT nextcloud_mutation_credential_holds_unique UNIQUE (mutation_id, credential_id)
);
CREATE INDEX nextcloud_mutation_credential_holds_unreleased_credential ON carlina.nextcloud_mutation_credential_holds (credential_id)
    WHERE (released_at IS NULL);

CREATE TRIGGER nextcloud_mutation_credential_holds_immutable BEFORE DELETE
    OR UPDATE ON carlina.nextcloud_mutation_credential_holds
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_nextcloud_mutation_credential_hold_rewrite();
CREATE CONSTRAINT TRIGGER nextcloud_mutation_credential_holds_valid AFTER INSERT
    OR UPDATE OF released_at ON carlina.nextcloud_mutation_credential_holds DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_credential_hold();

CREATE TABLE carlina.nextcloud_mutation_remote_evidence (
    evidence_id uuid DEFAULT gen_random_uuid() NOT NULL,
    mutation_id uuid NOT NULL,
    evidence_kind text NOT NULL,
    remote_file_id text NOT NULL,
    private_href text NOT NULL,
    observed_path text NOT NULL,
    observed_name text NOT NULL,
    observed_etag text NOT NULL,
    observed_byte_length bigint CONSTRAINT nextcloud_mutation_remote_evidenc_observed_byte_length_not_null NOT NULL,
    observed_media_type text NOT NULL,
    observed_modified_at timestamptz,
    observed_permissions text CONSTRAINT nextcloud_mutation_remote_evidenc_observed_permissions_not_null NOT NULL,
    observed_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT nextcloud_mutation_remote_evidence_etag CHECK (((length(observed_etag) >= 1)
        AND (length(observed_etag) <= 1024))),
    CONSTRAINT nextcloud_mutation_remote_evidence_file_id CHECK (((remote_file_id = btrim(remote_file_id))
        AND ((length(remote_file_id) >= 1) AND (length(remote_file_id) <= 1024)))),
    CONSTRAINT nextcloud_mutation_remote_evidence_href CHECK ((((length(private_href) >= 1)
        AND (length(private_href) <= 8192))
        AND (private_href ~~ '/%'::text))),
    CONSTRAINT nextcloud_mutation_remote_evidence_kind CHECK ((evidence_kind = ANY (ARRAY['trashbin_verified'::text, 'restore_verified'::text, 'source_present_verified'::text, 'trash_present_verified'::text]))),
    CONSTRAINT nextcloud_mutation_remote_evidence_length CHECK ((observed_byte_length >= 0)),
    CONSTRAINT nextcloud_mutation_remote_evidence_media_type CHECK (((observed_media_type = lower(observed_media_type))
        AND (observed_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text))),
    CONSTRAINT nextcloud_mutation_remote_evidence_name CHECK (((length(observed_name) >= 1)
        AND (length(observed_name) <= 1024))),
    CONSTRAINT nextcloud_mutation_remote_evidence_path CHECK ((((length(observed_path) >= 1)
        AND (length(observed_path) <= 4096))
        AND (observed_path ~~ '/%'::text))),
    CONSTRAINT nextcloud_mutation_remote_evidence_permissions CHECK (((observed_permissions = btrim(observed_permissions))
        AND ((length(observed_permissions) >= 1) AND (length(observed_permissions) <= 256)))),
    CONSTRAINT nextcloud_mutation_remote_evidenc_mutation_id_evidence_kind_key UNIQUE (mutation_id, evidence_kind),
    CONSTRAINT nextcloud_mutation_remote_evidence_pkey PRIMARY KEY (evidence_id)
);
COMMENT ON TABLE carlina.nextcloud_mutation_remote_evidence IS 'Append-only private DAV Trashbin/restore proof; never a browser projection.';
CREATE INDEX nextcloud_mutation_remote_evidence_mutation ON carlina.nextcloud_mutation_remote_evidence (mutation_id, evidence_kind);

CREATE TRIGGER nextcloud_mutation_remote_evidence_immutable BEFORE DELETE
    OR UPDATE ON carlina.nextcloud_mutation_remote_evidence
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_nextcloud_mutation_private_history();
CREATE CONSTRAINT TRIGGER nextcloud_mutation_remote_evidence_valid AFTER INSERT ON carlina.nextcloud_mutation_remote_evidence DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_evidence();

CREATE TABLE carlina.nextcloud_mutation_remote_states (
    mutation_id uuid NOT NULL,
    state text DEFAULT 'not_sent'::text NOT NULL,
    request_started_at timestamptz,
    request_started_job_id uuid,
    request_started_attempt integer,
    request_started_lease_token uuid,
    verified_at timestamptz,
    not_applied_at timestamptz,
    reconcile_required_at timestamptz,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    CONSTRAINT nextcloud_mutation_remote_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT nextcloud_mutation_remote_shape CHECK ((((request_started_at IS NULL) = (state = 'not_sent'::text))
        AND ((request_started_job_id IS NULL) = (state = 'not_sent'::text))
        AND ((request_started_attempt IS NULL) = (state = 'not_sent'::text))
        AND ((request_started_lease_token IS NULL) = (state = 'not_sent'::text))
        AND ((verified_at IS NOT NULL) = (state = 'verified'::text))
        AND ((not_applied_at IS NOT NULL) = (state = 'not_applied'::text))
        AND ((reconcile_required_at IS NOT NULL) = (state = 'reconcile_required'::text)))),
    CONSTRAINT nextcloud_mutation_remote_state_value CHECK ((state = ANY (ARRAY['not_sent'::text, 'request_started'::text, 'verified'::text, 'not_applied'::text, 'reconcile_required'::text, 'given_up'::text]))),
    CONSTRAINT nextcloud_mutation_remote_states_pkey PRIMARY KEY (mutation_id)
);
COMMENT ON TABLE carlina.nextcloud_mutation_remote_states IS 'CAS-fenced remote request state; request_started is durable before any DAV side effect.';

CREATE CONSTRAINT TRIGGER nextcloud_mutation_remote_publication_valid AFTER INSERT
    OR UPDATE OF state ON carlina.nextcloud_mutation_remote_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_publication();
CREATE TRIGGER nextcloud_mutation_remote_state_transition BEFORE INSERT
    OR UPDATE ON carlina.nextcloud_mutation_remote_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_state();
CREATE TRIGGER nextcloud_mutation_remote_states_no_delete BEFORE DELETE ON carlina.nextcloud_mutation_remote_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_nextcloud_mutation_remote_state_delete();
CREATE CONSTRAINT TRIGGER nextcloud_mutation_request_started_valid AFTER INSERT
    OR UPDATE OF state ON carlina.nextcloud_mutation_remote_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_request_started();

CREATE TABLE carlina.nextcloud_mutation_targets (
    mutation_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    source_grant_id uuid NOT NULL,
    connector_account_id uuid NOT NULL,
    credential_id uuid NOT NULL,
    source_object_id uuid NOT NULL,
    restore_from_mutation_id uuid,
    source_attachment_generation bigint CONSTRAINT nextcloud_mutation_targets_source_attachment_generatio_not_null NOT NULL,
    binding_authority_revision bigint NOT NULL,
    grant_revision bigint NOT NULL,
    selection_policy_id uuid NOT NULL,
    selection_generation bigint NOT NULL,
    selection_digest character(64) NOT NULL,
    file_id text NOT NULL,
    source_path text NOT NULL,
    source_name text NOT NULL,
    source_etag text NOT NULL,
    source_byte_length bigint NOT NULL,
    source_media_type text NOT NULL,
    source_modified_at timestamptz,
    source_permissions text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT nextcloud_mutation_targets_attachment_generation_nonnegative CHECK ((source_attachment_generation > 0)),
    CONSTRAINT nextcloud_mutation_targets_binding_revision_positive CHECK (((binding_authority_revision > 0)
        AND (grant_revision > 0)
        AND (selection_generation > 0))),
    CONSTRAINT nextcloud_mutation_targets_digest CHECK ((selection_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT nextcloud_mutation_targets_etag CHECK (((length(source_etag) >= 1)
        AND (length(source_etag) <= 1024))),
    CONSTRAINT nextcloud_mutation_targets_file_id CHECK (((file_id = btrim(file_id))
        AND ((length(file_id) >= 1) AND (length(file_id) <= 1024)))),
    CONSTRAINT nextcloud_mutation_targets_length CHECK ((source_byte_length >= 0)),
    CONSTRAINT nextcloud_mutation_targets_media_type CHECK (((source_media_type = lower(source_media_type))
        AND (source_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text))),
    CONSTRAINT nextcloud_mutation_targets_name CHECK (((length(source_name) >= 1)
        AND (length(source_name) <= 1024))),
    CONSTRAINT nextcloud_mutation_targets_permissions CHECK (((source_permissions = btrim(source_permissions))
        AND ((length(source_permissions) >= 1) AND (length(source_permissions) <= 256))
        AND (POSITION(('D'::text) IN (upper(source_permissions))) > 0))),
    CONSTRAINT nextcloud_mutation_targets_private_path CHECK ((((length(source_path) >= 1)
        AND (length(source_path) <= 4096))
        AND (source_path ~~ '/%'::text))),
    CONSTRAINT nextcloud_mutation_targets_pkey PRIMARY KEY (mutation_id)
);
COMMENT ON TABLE carlina.nextcloud_mutation_targets IS 'Immutable private DAV target facts pinned by an audited source-mutation intent.';
CREATE INDEX nextcloud_mutation_targets_object ON carlina.nextcloud_mutation_targets (source_object_id, mutation_id);

CREATE CONSTRAINT TRIGGER nextcloud_mutation_targets_head AFTER INSERT ON carlina.nextcloud_mutation_targets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_target_head();
CREATE TRIGGER nextcloud_mutation_targets_immutable BEFORE DELETE
    OR UPDATE ON carlina.nextcloud_mutation_targets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_nextcloud_mutation_private_history();
CREATE CONSTRAINT TRIGGER nextcloud_mutation_targets_valid AFTER INSERT ON carlina.nextcloud_mutation_targets DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_target();

-- People in photos. Somebody without a name is a group of faces that the gallery takes for one
-- person, so there is one kind of thing, with a name or without.
CREATE TABLE carlina.people (
    person_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    -- Two people in a library can have the same name. To refuse the second one would tell somebody
    -- about a person whose photos they do not see.
    name text DEFAULT ''::text NOT NULL,
    hidden boolean DEFAULT false NOT NULL,
    -- The face that somebody has chosen to stand for the person.
    cover_id uuid,
    -- Since when the gallery is to look at their faces, if it is.
    waiting_since timestamptz,
    -- The last one of people_steps that has changed this row.
    step_id uuid,
    CONSTRAINT people_name_check CHECK ((char_length(name) <= 120)),
    CONSTRAINT people_pkey PRIMARY KEY (person_id)
);
CREATE INDEX people_cover ON carlina.people (cover_id) WHERE (cover_id IS NOT NULL);
CREATE INDEX people_waiting ON carlina.people (library_id, waiting_since, person_id)
    WHERE (waiting_since IS NOT NULL);

-- The IDs of people who were joined into somebody else, so that an album, a search or an address
-- with one of them goes on working. Each of them leads straight to the person who is there now,
-- also after several joins.
CREATE TABLE carlina.people_joined (
    gone_id uuid NOT NULL,
    person_id uuid NOT NULL,
    -- The gallery makes one group of two that are clearly the same person. That is no decision of
    -- somebody, so the group can become part of another one later.
    by_gallery boolean DEFAULT false NOT NULL,
    CONSTRAINT people_joined_pkey PRIMARY KEY (gone_id)
);
CREATE INDEX people_joined_person ON carlina.people_joined (person_id);

-- Two who may be the same person, which is a question for somebody, or who are not, because
-- somebody has said so.
CREATE TABLE carlina.people_pairs (
    pair_id uuid DEFAULT gen_random_uuid() NOT NULL,
    one uuid NOT NULL,
    other uuid NOT NULL,
    likeness real NOT NULL,
    different boolean DEFAULT false NOT NULL,
    -- An assistant can ask whether two people are the same one, and says why. Such a question can
    -- also be about two with names.
    reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT people_pairs_check CHECK ((one < other)),
    CONSTRAINT people_pairs_reason_check CHECK ((char_length(reason) <= 500)),
    CONSTRAINT people_pairs_one_other_key UNIQUE (one, other),
    CONSTRAINT people_pairs_pkey PRIMARY KEY (pair_id)
);
CREATE INDEX people_pairs_other ON carlina.people_pairs (other);

-- What somebody has done to people, and what was there before, so that they can take it back.
CREATE TABLE carlina.people_steps (
    step_id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    library_id uuid NOT NULL,
    at timestamptz DEFAULT clock_timestamp() NOT NULL,
    before jsonb DEFAULT '{}'::jsonb NOT NULL,
    CONSTRAINT people_steps_pkey PRIMARY KEY (step_id)
);
CREATE INDEX people_steps_at ON carlina.people_steps (at);

-- Whose each face is. A face that is certain and has a vector always belongs to somebody, even if
-- it is their only one. Uncertain finds are not here.
CREATE TABLE carlina.person_faces (
    face_id uuid NOT NULL,
    person_id uuid NOT NULL,
    -- The photo and its origin_id in listed_photos, or none while it is in the trash or not listed.
    -- With that, the faces that somebody may see can be counted without their photos.
    -- internal/photos keeps it up to date.
    asset_id uuid NOT NULL,
    origin_id uuid,
    -- Somebody has said that this is the person. Otherwise the gallery thinks so.
    confirmed boolean DEFAULT false NOT NULL,
    -- How much the face was like others of the person when it came to them.
    likeness real DEFAULT 0 NOT NULL,
    -- Another face of the person in the same photo counts for the photo already.
    again boolean DEFAULT false NOT NULL,
    step_id uuid,
    -- A mark without a place, see faces. It is here too for whoever compares or shows the faces of
    -- somebody.
    unseen boolean DEFAULT false NOT NULL,
    CONSTRAINT person_faces_pkey PRIMARY KEY (face_id)
);
CREATE INDEX person_faces_person ON carlina.person_faces (person_id, likeness);
CREATE INDEX person_faces_photo ON carlina.person_faces (asset_id);

-- What the camera and other programs wrote into a file, with one row for every version of a file
-- that was read. An empty field is not in the file, or its value made no sense.
CREATE TABLE carlina.photo_details (
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL,
    camera_make text,
    camera_model text,
    lens text,
    focal_length_mm double precision,
    focal_length_35mm integer,
    aperture double precision,
    exposure_seconds double precision,
    iso integer,
    flash_fired boolean,
    software text,
    title text,
    description text,
    creator text,
    copyright text,
    rating smallint,
    altitude_m double precision,
    direction double precision,
    -- A file can have coordinates in it that the gallery cannot use and other programs can.
    mentions_place boolean DEFAULT true NOT NULL,
    CONSTRAINT photo_details_direction_check CHECK (((direction >= (0)::double precision)
        AND (direction < (360)::double precision))),
    CONSTRAINT photo_details_rating_check CHECK (((rating >= '-1'::integer) AND (rating <= 5))),
    CONSTRAINT photo_details_pkey PRIMARY KEY (revision_id)
);
COMMENT ON COLUMN carlina.photo_details.rating IS 'Stars from 0 to 5, or -1 for a rejected photo.';
COMMENT ON COLUMN carlina.photo_details.altitude_m IS 'Belongs to the place in the file. Nobody sees it who may not see the exact place.';
COMMENT ON COLUMN carlina.photo_details.mentions_place IS 'The file has coordinates in it, so its original is only for people who may know the exact place. True as long as nobody has looked.';
-- The cameras of a library, without reading what else is known about its photos.
CREATE INDEX photo_details_camera ON carlina.photo_details (library_id, camera_model, COALESCE(camera_make, ''::text));
CREATE INDEX photo_details_rating ON carlina.photo_details (library_id, rating) WHERE (rating > 0);

-- The tags that a photo has now, one row for each. Lists and filters read this table alone.
-- internal/phototags writes it.
CREATE TABLE carlina.photo_tags (
    asset_id uuid NOT NULL,
    tag_id uuid NOT NULL,
    origin text NOT NULL,
    CONSTRAINT photo_tags_origin_check CHECK ((origin = ANY (ARRAY['person'::text, 'file'::text, 'ai'::text]))),
    CONSTRAINT photo_tags_pkey PRIMARY KEY (asset_id, tag_id)
);
CREATE INDEX photo_tags_tag ON carlina.photo_tags (tag_id) INCLUDE (asset_id);

CREATE TABLE carlina.revision_keywords (
    revision_id uuid NOT NULL,
    keyword_id uuid NOT NULL,
    library_id uuid NOT NULL,
    CONSTRAINT revision_keywords_pkey PRIMARY KEY (revision_id, keyword_id)
);
CREATE INDEX revision_keywords_keyword ON carlina.revision_keywords (keyword_id, revision_id);

CREATE TABLE carlina.user_tag_revision_members (
    user_tag_revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    node_id uuid NOT NULL,
    CONSTRAINT user_tag_revision_members_pkey PRIMARY KEY (user_tag_revision_id, node_id)
);
CREATE INDEX user_tag_revision_members_node_revision ON carlina.user_tag_revision_members (node_id, user_tag_revision_id);

CREATE TRIGGER user_tag_revision_members_immutable BEFORE DELETE
    OR UPDATE ON carlina.user_tag_revision_members
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();
CREATE TRIGGER user_tag_revision_members_published_immutable BEFORE INSERT ON carlina.user_tag_revision_members
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_published_user_tag_member_insert();

CREATE TABLE carlina.user_tag_states (
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_user_tag_revision_id uuid,
    active_user_tag_revision_id uuid,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT user_tag_states_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT user_tag_states_shape CHECK ((((generation = 0)
        AND (head_user_tag_revision_id IS NULL)
        AND (active_user_tag_revision_id IS NULL))
        OR ((generation > 0)
            AND (head_user_tag_revision_id IS NOT NULL)
            AND (active_user_tag_revision_id = head_user_tag_revision_id)))),
    CONSTRAINT user_tag_states_pkey PRIMARY KEY (asset_id)
);
CREATE INDEX user_tag_states_active_revision_asset_library ON carlina.user_tag_states (active_user_tag_revision_id, asset_id, library_id)
    WHERE (active_user_tag_revision_id IS NOT NULL);

CREATE TRIGGER user_tag_states_delete_guard BEFORE DELETE ON carlina.user_tag_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();
CREATE CONSTRAINT TRIGGER user_tag_states_valid AFTER INSERT
    OR UPDATE ON carlina.user_tag_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_user_tag_state();

-- Half precision finds the same photos in a third of the space. MAIN keeps the vector in the row,
-- which makes reading all of them several times faster.
CREATE TABLE carlina.photo_vectors (
    revision_id uuid NOT NULL,
    space_id uuid NOT NULL,
    embedding public.halfvec,
    -- Without a vector, the row says why. Either the model failed: retry_at is empty if another try
    -- is no use. Or the folder rules of the source leave the photo out: this is the hash of the
    -- rules and its path.
    failure text,
    attempts smallint DEFAULT 0 NOT NULL,
    retry_at timestamptz,
    excluded_by text,
    CONSTRAINT photo_vectors_check CHECK ((num_nonnulls(embedding, failure, excluded_by) = 1)),
    CONSTRAINT photo_vectors_check1 CHECK (((retry_at IS NULL) OR (failure IS NOT NULL))),
    CONSTRAINT photo_vectors_failure_check CHECK ((failure ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT photo_vectors_pkey PRIMARY KEY (revision_id, space_id)
);
ALTER TABLE ONLY carlina.photo_vectors ALTER COLUMN embedding SET STORAGE MAIN;

-- The names of places, so that a photo can say where it was taken without asking a service. The
-- program brings the list and fills this table when it starts.
CREATE TABLE carlina.places (
    place_id integer NOT NULL,
    name text NOT NULL,
    other_names jsonb NOT NULL,
    search text NOT NULL,
    country character(2) NOT NULL,
    region_id integer,
    population integer NOT NULL,
    "position" public.geography(Point,4326),
    CONSTRAINT places_pkey PRIMARY KEY (place_id)
);
COMMENT ON TABLE carlina.places IS 'Towns, villages and regions from GeoNames (CC BY 4.0). A place that a newer list no longer has loses its position and stays, because photos may refer to it';
COMMENT ON COLUMN carlina.places.place_id IS 'The number in GeoNames';
COMMENT ON COLUMN carlina.places.name IS 'As people there write it, in Latin letters';
COMMENT ON COLUMN carlina.places.other_names IS 'The names in other languages, where they differ: {"en": "Rome", "pl": "Rzym"}';
COMMENT ON COLUMN carlina.places.search IS 'All names in small letters without accents, one in each line';
COMMENT ON COLUMN carlina.places.region_id IS 'The province, state or the like. A region is its own region. Empty where regions are so small that one says as much as a town';
COMMENT ON COLUMN carlina.places."position" IS 'Only a place with a position is found from a photo, so a region has none';
CREATE INDEX places_position ON carlina.places USING gist ("position");

-- Files that no row of carlina.previews names: replaced ones, and new ones until their rows are
-- published.
CREATE TABLE carlina.preview_files_to_delete (
    store_id uuid NOT NULL,
    object_key text NOT NULL,
    delete_after timestamptz NOT NULL,
    CONSTRAINT preview_files_to_delete_pkey PRIMARY KEY (store_id, object_key)
);
CREATE INDEX preview_files_to_delete_due ON carlina.preview_files_to_delete (delete_after);

-- The pictures that the gallery shows instead of the originals: up to three sizes of a photo. The
-- file of a row lies in its store at previews/<first two characters of preview_id>/<preview_id>,
-- and ends in .jpg or .jxl. Nothing deletes these rows by cascade. The code that removes a photo
-- has to say what happens to the files, and fails if it forgets.
CREATE TABLE carlina.previews (
    preview_id uuid NOT NULL,
    library_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    store_id uuid NOT NULL,
    size text NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    byte_length bigint NOT NULL,
    sha256 text NOT NULL,
    -- The round of the setting "previews" in which the picture was made.
    made_with integer NOT NULL,
    created_at timestamptz DEFAULT statement_timestamp() NOT NULL,
    -- What a photo shows, in 64 bits: internal/media.Fingerprint of its small preview. Copies that
    -- were scaled or saved again differ in a few bits. Nothing reads it yet. Together with the
    -- SHA-256 of the originals it will find photos that are there twice.
    fingerprint bigint,
    -- JPEG or JPEG XL, in one of three qualities.
    format text NOT NULL,
    quality text NOT NULL,
    CONSTRAINT previews_byte_length_check CHECK ((byte_length > 0)),
    CONSTRAINT previews_fingerprint_of_small CHECK (((fingerprint IS NULL) OR (size = 'small'::text))),
    CONSTRAINT previews_format_check CHECK ((format = ANY (ARRAY['jpeg'::text, 'jxl'::text]))),
    CONSTRAINT previews_height_check CHECK ((height > 0)),
    CONSTRAINT previews_made_with_check CHECK ((made_with > 0)),
    CONSTRAINT previews_quality_check CHECK ((quality = ANY (ARRAY['libjpeg-85'::text, 'compact'::text, 'balanced'::text, 'fine'::text]))),
    CONSTRAINT previews_sha256_check CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT previews_size_check CHECK ((size = ANY (ARRAY['small'::text, 'medium'::text, 'large'::text]))),
    CONSTRAINT previews_width_check CHECK ((width > 0)),
    CONSTRAINT previews_pkey PRIMARY KEY (preview_id),
    CONSTRAINT previews_revision_id_size_key UNIQUE (revision_id, size)
);
CREATE INDEX previews_asset ON carlina.previews (asset_id);

CREATE TABLE carlina.programs (
    session_id uuid NOT NULL,
    name text NOT NULL,
    -- What the key is for. identity.Scopes has them all.
    scopes text[] NOT NULL,
    CONSTRAINT programs_name_check CHECK (((name = btrim(name))
        AND ((length(name) >= 1) AND (length(name) <= 100)))),
    CONSTRAINT programs_scopes_check CHECK ((cardinality(scopes) > 0)),
    CONSTRAINT programs_pkey PRIMARY KEY (session_id)
);

-- An entry says which photos, what a model is asked about them, and who does it.
CREATE TABLE carlina.queue_entries (
    entry_id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    name text NOT NULL,
    selection jsonb NOT NULL,
    details text[] NOT NULL,
    -- Without a provider, programs of the person do the work and name their model.
    provider text,
    model text,
    language text NOT NULL,
    instructions text NOT NULL,
    condition text NOT NULL,
    facts text[] NOT NULL,
    size text NOT NULL,
    -- As long as there is a trial, only photos with a position below zero are given out and
    -- finished. There are as many of them.
    trial integer,
    -- Photos that come into the selection later are added.
    live boolean NOT NULL,
    -- Results from before the entry do not count.
    again boolean NOT NULL,
    paused boolean DEFAULT false NOT NULL,
    -- The entries of a person are worked on in this order.
    turn integer NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    looked_at timestamptz DEFAULT now() NOT NULL,
    -- An entry whose results stay is kept for them.
    removed_at timestamptz,
    -- Why the gallery does not get on with an entry for which it asks a provider itself, since
    -- when, and until when it rests before the next attempt.
    problem text,
    problem_since timestamptz,
    rests_until timestamptz,
    CONSTRAINT queue_entries_check CHECK (((provider IS NULL) = (model IS NULL))),
    CONSTRAINT queue_entries_check1 CHECK ((((problem IS NULL) = (problem_since IS NULL))
        AND ((problem IS NULL) = (rests_until IS NULL)))),
    CONSTRAINT queue_entries_details_check CHECK (((cardinality(details) > 0)
        AND (details <@ ARRAY['tags'::text, 'caption'::text, 'text'::text, 'landmarks'::text]))),
    CONSTRAINT queue_entries_facts_check CHECK ((facts <@ ARRAY['date'::text, 'place'::text, 'folder'::text, 'tags'::text])),
    CONSTRAINT queue_entries_problem_check CHECK ((problem = ANY (ARRAY['no_answer'::text, 'refused'::text, 'not_allowed'::text, 'limit'::text]))),
    CONSTRAINT queue_entries_selection_check CHECK ((jsonb_typeof(selection) = 'object'::text)),
    CONSTRAINT queue_entries_size_check CHECK ((size = ANY (ARRAY['medium'::text, 'large'::text]))),
    CONSTRAINT queue_entries_trial_check CHECK ((trial > 0)),
    CONSTRAINT queue_entries_pkey PRIMARY KEY (entry_id)
);
CREATE INDEX queue_entries_person ON carlina.queue_entries (user_id, turn) WHERE (removed_at IS NULL);

CREATE TABLE carlina.queue_photos (
    entry_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    "position" bigint NOT NULL,
    state text DEFAULT 'waiting'::text NOT NULL,
    not_before timestamptz DEFAULT now() NOT NULL,
    -- The last claim stays, so that a result can come late or twice.
    claim_id uuid,
    number smallint,
    claimed_until timestamptz,
    session_id uuid,
    model text,
    revision_id uuid,
    failures smallint DEFAULT 0 NOT NULL,
    lapses smallint DEFAULT 0 NOT NULL,
    reason text,
    finished_at timestamptz,
    CONSTRAINT queue_photos_check CHECK (((finished_at IS NOT NULL) = (state = ANY (ARRAY['done'::text, 'skipped'::text, 'failed'::text])))),
    CONSTRAINT queue_photos_check1 CHECK (((state <> 'claimed'::text)
        OR ((claim_id IS NOT NULL)
            AND (number IS NOT NULL)
            AND (claimed_until IS NOT NULL)
            AND (revision_id IS NOT NULL)))),
    CONSTRAINT queue_photos_state_check CHECK ((state = ANY (ARRAY['waiting'::text, 'claimed'::text, 'done'::text, 'skipped'::text, 'failed'::text]))),
    CONSTRAINT queue_photos_pkey PRIMARY KEY (entry_id, asset_id)
);
CREATE INDEX queue_photos_claim ON carlina.queue_photos (claim_id) WHERE (claim_id IS NOT NULL);
CREATE INDEX queue_photos_claimed ON carlina.queue_photos (claimed_until) WHERE (state = 'claimed'::text);
CREATE INDEX queue_photos_finished ON carlina.queue_photos (entry_id, finished_at, asset_id)
    WHERE (finished_at IS NOT NULL);
CREATE INDEX queue_photos_photo ON carlina.queue_photos (asset_id);
-- For the numbers of an entry, which its page asks for all the time.
CREATE INDEX queue_photos_state ON carlina.queue_photos (entry_id, state);
CREATE INDEX queue_photos_waiting ON carlina.queue_photos (entry_id, "position")
    WHERE (state = 'waiting'::text);

CREATE TABLE carlina.retention_library_policy_revisions (
    policy_revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    eligibility_enabled boolean NOT NULL,
    retention_days smallint DEFAULT 30 NOT NULL,
    supersedes_policy_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid CONSTRAINT retention_library_policy_revisio_created_by_session_id_not_null NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT retention_library_policy_days CHECK ((retention_days = 30)),
    CONSTRAINT retention_library_policy_digest CHECK ((command_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT retention_library_policy_generation CHECK ((generation > 0)),
    CONSTRAINT retention_library_policy_key CHECK (((idempotency_key = btrim(idempotency_key))
        AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512))
        AND (idempotency_key !~ '[[:cntrl:]]'::text))),
    CONSTRAINT retention_library_policy_request CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128))
        AND (request_id !~ '[[:cntrl:]]'::text))),
    CONSTRAINT retention_library_policy_generation_unique UNIQUE (library_id, generation),
    CONSTRAINT retention_library_policy_identity UNIQUE (policy_revision_id, library_id),
    CONSTRAINT retention_library_policy_replay UNIQUE (library_id, created_by_user_id, idempotency_key),
    CONSTRAINT retention_library_policy_revisions_pkey PRIMARY KEY (policy_revision_id)
);

CREATE TRIGGER retention_library_policy_revisions_immutable BEFORE DELETE
    OR UPDATE ON carlina.retention_library_policy_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER retention_library_policy_revisions_truncate_guard BEFORE TRUNCATE ON carlina.retention_library_policy_revisions
    FOR EACH STATEMENT
    EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE CONSTRAINT TRIGGER retention_library_policy_revisions_valid AFTER INSERT ON carlina.retention_library_policy_revisions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_retention_policy_revision();

CREATE TABLE carlina.retention_library_policy_states (
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    head_policy_revision_id uuid,
    eligibility_enabled boolean DEFAULT true NOT NULL,
    retention_days smallint DEFAULT 30 NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT retention_library_policy_state_days CHECK ((retention_days = 30)),
    CONSTRAINT retention_library_policy_state_generation CHECK ((generation >= 0)),
    CONSTRAINT retention_library_policy_state_shape CHECK ((((generation = 0)
        AND (head_policy_revision_id IS NULL))
        OR ((generation > 0) AND (head_policy_revision_id IS NOT NULL)))),
    CONSTRAINT retention_library_policy_states_pkey PRIMARY KEY (library_id)
);
COMMENT ON TABLE carlina.retention_library_policy_states IS 'Fixed 30-day managed-original eligibility policy state; it does not authorize deletion or expose a deadline.';

CREATE TRIGGER retention_library_policy_states_delete_guard BEFORE DELETE ON carlina.retention_library_policy_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER retention_library_policy_states_truncate_guard BEFORE TRUNCATE ON carlina.retention_library_policy_states
    FOR EACH STATEMENT
    EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE CONSTRAINT TRIGGER retention_library_policy_states_valid AFTER INSERT
    OR UPDATE ON carlina.retention_library_policy_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_retention_library_policy_state();

-- This event is a private append-only proof that a retention head and the Trash cursor generation
-- moved atomically. It contains no deadline or free text reason; the policy remains a fixed 30-day
-- eligibility rule.
CREATE TABLE carlina.retention_projection_events (
    retention_projection_event_id uuid DEFAULT gen_random_uuid() CONSTRAINT retention_projection_events_retention_projection_event_not_null NOT NULL,
    library_id uuid NOT NULL,
    asset_id uuid,
    event_kind text NOT NULL,
    policy_revision_id uuid,
    hold_revision_id uuid,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT retention_projection_event_kind CHECK ((event_kind = ANY (ARRAY['policy'::text, 'hold'::text]))),
    CONSTRAINT retention_projection_event_shape CHECK ((((event_kind = 'policy'::text)
        AND (asset_id IS NULL)
        AND (policy_revision_id IS NOT NULL)
        AND (hold_revision_id IS NULL))
        OR ((event_kind = 'hold'::text)
            AND (asset_id IS NOT NULL)
            AND (policy_revision_id IS NULL)
            AND (hold_revision_id IS NOT NULL)))),
    CONSTRAINT retention_projection_events_pkey PRIMARY KEY (retention_projection_event_id)
);
CREATE INDEX retention_projection_events_library_xid ON carlina.retention_projection_events (library_id, created_at DESC);

CREATE TRIGGER retention_projection_events_immutable BEFORE DELETE
    OR UPDATE ON carlina.retention_projection_events
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER retention_projection_events_truncate_guard BEFORE TRUNCATE ON carlina.retention_projection_events
    FOR EACH STATEMENT
    EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE CONSTRAINT TRIGGER retention_projection_events_valid AFTER INSERT ON carlina.retention_projection_events DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_retention_projection_event();

CREATE TABLE carlina.sessions (
    session_id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    token_hash character(64) NOT NULL,
    csrf_hash character(64) NOT NULL,
    auth_revision bigint NOT NULL,
    client_label text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_seen_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    rotated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    idle_expires_at timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    revocation_reason text,
    -- Somebody lets a program work with the gallery in their name. Its key is a session of another
    -- kind, so whatever checks a session checks a key as well, and the history of a photo says
    -- which program it was.
    kind text DEFAULT 'browser'::text NOT NULL,
    CONSTRAINT sessions_auth_revision_positive CHECK ((auth_revision > 0)),
    CONSTRAINT sessions_client_label_format CHECK (((client_label IS NULL)
        OR ((client_label = btrim(client_label))
            AND ((length(client_label) >= 1) AND (length(client_label) <= 200))))),
    CONSTRAINT sessions_csrf_hash_format CHECK ((csrf_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT sessions_expiry_shape CHECK (((idle_expires_at > created_at)
        AND (absolute_expires_at >= idle_expires_at)
        AND (last_seen_at >= created_at)
        AND (rotated_at >= created_at))),
    CONSTRAINT sessions_kind_value CHECK ((kind = ANY (ARRAY['browser'::text, 'program'::text]))),
    CONSTRAINT sessions_revocation_shape CHECK ((((revoked_at IS NULL) AND (revocation_reason IS NULL))
        OR ((revoked_at IS NOT NULL)
            AND (revocation_reason IS NOT NULL)
            AND (revocation_reason ~ '^[a-z][a-z0-9._-]{0,99}$'::text)))),
    CONSTRAINT sessions_token_hash_format CHECK ((token_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT sessions_pkey PRIMARY KEY (session_id),
    CONSTRAINT sessions_session_id_user_id_key UNIQUE (session_id, user_id),
    CONSTRAINT sessions_token_hash_key UNIQUE (token_hash)
);
COMMENT ON TABLE carlina.sessions IS 'Hashed, revocable browser sessions bound to a user authorization revision';
CREATE INDEX sessions_active_user_expiry ON carlina.sessions (user_id, idle_expires_at, absolute_expires_at)
    WHERE (revoked_at IS NULL);

-- What an administrator edits in the web interface: one record per topic, in effect as soon as it
-- is saved.
CREATE TABLE carlina.settings (
    topic text NOT NULL,
    value jsonb NOT NULL,
    updated_at timestamptz DEFAULT statement_timestamp() NOT NULL,
    updated_by uuid,
    version bigint DEFAULT 1 NOT NULL,
    CONSTRAINT settings_topic_check CHECK ((topic ~ '^[a-z][a-z_]{0,31}$'::text)),
    CONSTRAINT settings_value_check CHECK ((jsonb_typeof(value) = 'object'::text)),
    CONSTRAINT settings_version_check CHECK ((version > 0)),
    CONSTRAINT settings_pkey PRIMARY KEY (topic)
);
COMMENT ON COLUMN carlina.settings.version IS 'Grows with every save, so that a process can tell whether what it has read is still current';

CREATE TABLE carlina.source_assets (
    source_object_id uuid NOT NULL,
    source_grant_id uuid,
    connector_account_id uuid,
    library_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    source_binding_id uuid NOT NULL,
    CONSTRAINT source_assets_asset_id_key UNIQUE (asset_id),
    CONSTRAINT source_assets_pkey PRIMARY KEY (source_object_id),
    CONSTRAINT source_assets_source_object_id_asset_id_library_id_key UNIQUE (source_object_id, asset_id, library_id)
);
COMMENT ON TABLE carlina.source_assets IS 'Stable catalog asset identities whose release remains gated by one live external source object';
CREATE INDEX source_assets_binding_asset ON carlina.source_assets (source_binding_id, asset_id);

CREATE TRIGGER source_assets_advance_attachment_generation BEFORE INSERT
    OR UPDATE OF asset_id, library_id ON carlina.source_assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.advance_source_attachment_generation();
CREATE TRIGGER source_assets_enforce_provider_shape BEFORE INSERT
    OR UPDATE OF source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id ON carlina.source_assets
    FOR EACH ROW
    EXECUTE FUNCTION carlina.enforce_source_asset_provider_shape();

CREATE TABLE carlina.source_bindings (
    source_binding_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    kind text NOT NULL,
    nextcloud_source_grant_id uuid,
    root_reference text NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    active_policy_id uuid NOT NULL,
    selection_generation bigint DEFAULT 1 NOT NULL,
    activated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    created_by uuid NOT NULL,
    provenance text DEFAULT 'migration-000013'::text NOT NULL,
    authority_revision bigint DEFAULT 1 NOT NULL,
    next_scan_at timestamptz DEFAULT clock_timestamp() CONSTRAINT source_bindings_next_reconcile_at_not_null NOT NULL,
    -- A local source binding names one opaque operator configured root plus one immutable canonical
    -- descendant. The descendant is always relative to the configured root; it is never a host
    -- path.
    local_root_path text,
    -- Which folder was at the path when a scan last read it. The empty folder in the place of a
    -- drive that is not there is another one. Empty if the disk cannot say.
    local_folder_identity text DEFAULT ''::text NOT NULL,
    scan_started_at timestamptz,
    scan_finished_at timestamptz,
    -- When a scan last began to list every folder. Empty asks for it.
    full_check_at timestamptz,
    -- Only while a scan runs.
    folders_left integer,
    unavailable_since timestamptz,
    unavailable_reason text,
    -- What the page of the sources shows. A worker counts.
    photos integer DEFAULT 0 NOT NULL,
    waiting integer DEFAULT 0 NOT NULL,
    failed integer DEFAULT 0 NOT NULL,
    skipped jsonb DEFAULT '[]'::jsonb NOT NULL,
    trash_checked_at timestamptz,
    -- An administrator can let the gallery change a folder on this server: upload into it, and move
    -- photos to the trash and back. The kind of such a source stays local_readonly, because it is
    -- what all of them are until somebody decides otherwise. In Nextcloud nobody has to allow it
    -- here, because Nextcloud itself says what a person may do.
    may_change boolean DEFAULT false NOT NULL,
    -- How long a change in a source can go unnoticed. It is zero while the system tells the gallery
    -- of changes in a folder on this server, and empty before the first scan.
    changes_after_seconds integer,
    compare_in_whole_seconds boolean DEFAULT false NOT NULL,
    -- A Nextcloud source can read the same files straight from a folder on this server. It still
    -- changes them through WebDAV. Both paths name the configured root and the chosen folder below
    -- it, or neither, and only Nextcloud sources can have them.
    disk_root_reference text,
    disk_path text,
    CONSTRAINT source_bindings_authority_revision_positive CHECK ((authority_revision > 0)),
    CONSTRAINT source_bindings_changes_after_seconds_check CHECK ((changes_after_seconds >= 0)),
    CONSTRAINT source_bindings_failed_check CHECK ((failed >= 0)),
    CONSTRAINT source_bindings_folders_left_check CHECK ((folders_left >= 0)),
    CONSTRAINT source_bindings_kind_shape CHECK ((((kind = 'nextcloud_dav'::text)
        AND (nextcloud_source_grant_id IS NOT NULL)
        AND (root_reference ~~ '/%'::text)
        AND (local_root_path IS NULL)
        AND (((disk_root_reference IS NULL) AND (disk_path IS NULL))
            OR ((disk_root_reference IS NOT NULL)
                AND (disk_root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'::text)
                AND (disk_path IS NOT NULL)
                AND ((length(disk_path) >= 1) AND (length(disk_path) <= 4096))
                AND (disk_path ~~ '/%'::text)
                AND ((disk_path = '/'::text) OR (disk_path !~ '/$'::text))
                AND (disk_path !~ '//'::text)
                AND (disk_path !~ '(^|/)[.][.]?($|/)'::text)
                AND (disk_path !~ '[[:cntrl:]]'::text)
                AND (POSITION((chr(92)) IN (disk_path)) = 0)
                AND (NOT ('.carlina-trash'::text = ANY (string_to_array(TRIM(BOTH '/'::text FROM disk_path), '/'::text)))))))
        OR ((kind = 'local_readonly'::text)
            AND (nextcloud_source_grant_id IS NULL)
            AND (root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'::text)
            AND (local_root_path IS NOT NULL)
            AND ((length(local_root_path) >= 1) AND (length(local_root_path) <= 4096))
            AND (local_root_path ~~ '/%'::text)
            AND (local_root_path !~ '//'::text)
            AND (local_root_path !~ '(^|/)[.][.]?($|/)'::text)
            AND (disk_root_reference IS NULL)
            AND (disk_path IS NULL)))),
    CONSTRAINT source_bindings_kind_value CHECK ((kind = ANY (ARRAY['nextcloud_dav'::text, 'local_readonly'::text]))),
    CONSTRAINT source_bindings_photos_check CHECK ((photos >= 0)),
    CONSTRAINT source_bindings_provenance_format CHECK (((provenance = btrim(provenance))
        AND ((length(provenance) >= 1) AND (length(provenance) <= 200)))),
    CONSTRAINT source_bindings_root_reference_format CHECK (((length(root_reference) >= 1)
        AND (length(root_reference) <= 4096))),
    CONSTRAINT source_bindings_selection_generation_positive CHECK ((selection_generation > 0)),
    CONSTRAINT source_bindings_skipped_check CHECK ((jsonb_typeof(skipped) = 'array'::text)),
    CONSTRAINT source_bindings_state_value CHECK ((state = ANY (ARRAY['active'::text, 'revoked'::text]))),
    CONSTRAINT source_bindings_unavailable_reason_format CHECK ((unavailable_reason ~ '^[a-z][a-z_]{0,39}$'::text)),
    CONSTRAINT source_bindings_unavailable_shape CHECK ((num_nulls(unavailable_since, unavailable_reason) = ANY (ARRAY[0, 2]))),
    CONSTRAINT source_bindings_waiting_check CHECK ((waiting >= 0)),
    CONSTRAINT source_bindings_nextcloud_source_grant_id_key UNIQUE (nextcloud_source_grant_id),
    CONSTRAINT source_bindings_pkey PRIMARY KEY (source_binding_id),
    CONSTRAINT source_bindings_source_binding_id_library_id_key UNIQUE (source_binding_id, library_id),
    CONSTRAINT source_bindings_source_binding_id_nextcloud_source_grant_id_key UNIQUE (source_binding_id, nextcloud_source_grant_id)
);
COMMENT ON TABLE carlina.source_bindings IS 'Generic source roots; existing Nextcloud grants remain one concrete binding kind.';
COMMENT ON COLUMN carlina.source_bindings.root_reference IS 'DAV: canonical DAV root. Local: opaque operator configured-root ID; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.local_root_path IS 'Local only: immutable canonical NFC descendant relative to the configured root; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.disk_root_reference IS 'Nextcloud only: the configured root that holds a copy of the files on this server; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.disk_path IS 'Nextcloud only: the folder below that root with the same files; never a host path.';
CREATE INDEX source_bindings_active_library ON carlina.source_bindings (library_id, kind, source_binding_id)
    WHERE (state = 'active'::text);
CREATE INDEX source_bindings_active_nextcloud_grant ON carlina.source_bindings (nextcloud_source_grant_id, source_binding_id)
    WHERE ((state = 'active'::text) AND (nextcloud_source_grant_id IS NOT NULL));
CREATE UNIQUE INDEX source_bindings_local_root_unique ON carlina.source_bindings (library_id, root_reference, local_root_path)
    WHERE ((kind = 'local_readonly'::text) AND (state = 'active'::text));
CREATE INDEX source_bindings_reconcile_due ON carlina.source_bindings (next_scan_at, source_binding_id)
    WHERE (state = 'active'::text);

CREATE TRIGGER source_bindings_reject_identity_mutation BEFORE UPDATE OF created_by, provenance, root_reference, local_root_path, kind, library_id, nextcloud_source_grant_id ON carlina.source_bindings
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_binding_identity_mutation();

-- A scan compares one folder with what is known of it and writes the differences. The table of the
-- folders is also its list of what is left to do, so that it goes on where it was interrupted.
-- There is no job for it, and no record of every scan.
CREATE TABLE carlina.source_folders (
    folder_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    -- Only the chosen folder has none.
    parent_id uuid,
    external_id text NOT NULL,
    path text NOT NULL,
    -- The ETag that Nextcloud last reported, and the one at which the content was last compared.
    -- The folder has to be listed again while they differ.
    etag text DEFAULT ''::text NOT NULL,
    listed_etag text,
    -- When the folder was last left for the next scan.
    tried_at timestamptz,
    -- Since when it is not where it was. A later scan has to confirm that.
    absent_since timestamptz,
    external_storage boolean DEFAULT false NOT NULL,
    -- What the gallery leaves out here: per reason the number and some names.
    skipped jsonb DEFAULT '[]'::jsonb NOT NULL,
    -- A folder in the trash of the gallery keeps its row, with its path there, so that it is the
    -- same one when it comes back. Scans and lists leave it out.
    in_trash boolean DEFAULT false NOT NULL,
    CONSTRAINT source_folders_external_id_check CHECK (((length(external_id) >= 1)
        AND (length(external_id) <= 1024))),
    CONSTRAINT source_folders_path_check CHECK ((((length(path) >= 1) AND (length(path) <= 4096))
        AND (path ~~ '/%'::text))),
    CONSTRAINT source_folders_folder_id_source_binding_id_key UNIQUE (folder_id, source_binding_id),
    CONSTRAINT source_folders_pkey PRIMARY KEY (folder_id),
    CONSTRAINT source_folders_source_binding_id_external_id_key UNIQUE (source_binding_id, external_id)
);
CREATE INDEX source_folders_absent ON carlina.source_folders (source_binding_id)
    WHERE (absent_since IS NOT NULL);
CREATE UNIQUE INDEX source_folders_chosen ON carlina.source_folders (source_binding_id)
    WHERE (parent_id IS NULL);
CREATE INDEX source_folders_parent ON carlina.source_folders (parent_id);
CREATE INDEX source_folders_path ON carlina.source_folders (source_binding_id, path);
CREATE INDEX source_folders_to_list ON carlina.source_folders (source_binding_id, path)
    WHERE (listed_etag IS DISTINCT FROM etag);

CREATE TABLE carlina.source_grants (
    source_grant_id uuid DEFAULT gen_random_uuid() NOT NULL,
    connector_account_id uuid NOT NULL,
    library_id uuid NOT NULL,
    root_path text NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    grant_revision bigint DEFAULT 1 NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    revoked_at timestamptz,
    -- A folder of Nextcloud can become a folder on this server without importing its photos again.
    -- The old grant is marked as changed over, so its path can be added to Nextcloud again later as
    -- a new source. Source paths are rewritten with one helper, and the first scan after the change
    -- compares full seconds.
    changed_over_at timestamptz,
    CONSTRAINT source_grants_revision_positive CHECK ((grant_revision > 0)),
    CONSTRAINT source_grants_revocation_shape CHECK (((state = 'revoked'::text) = (revoked_at IS NOT NULL))),
    CONSTRAINT source_grants_root_path_format CHECK ((((length(root_path) >= 1)
        AND (length(root_path) <= 2048))
        AND (root_path ~~ '/%'::text))),
    CONSTRAINT source_grants_state_value CHECK ((state = ANY (ARRAY['active'::text, 'revoked'::text]))),
    CONSTRAINT source_grants_object_identity_unique UNIQUE (source_grant_id, connector_account_id, library_id),
    CONSTRAINT source_grants_pkey PRIMARY KEY (source_grant_id)
);
CREATE INDEX source_grants_library_state ON carlina.source_grants (library_id, state, connector_account_id);
CREATE UNIQUE INDEX source_grants_root_path_current ON carlina.source_grants (connector_account_id, library_id, root_path)
    WHERE (changed_over_at IS NULL);

CREATE TRIGGER source_grants_provision_selection_binding AFTER INSERT ON carlina.source_grants
    FOR EACH ROW
    EXECUTE FUNCTION carlina.provision_nextcloud_source_selection_binding();
CREATE TRIGGER source_grants_synchronize_selection_binding AFTER UPDATE OF state, root_path, library_id ON carlina.source_grants
    FOR EACH ROW
    WHEN (((old.state IS DISTINCT FROM new.state)
        OR (old.root_path IS DISTINCT FROM new.root_path)
        OR (old.library_id IS DISTINCT FROM new.library_id)))
    EXECUTE FUNCTION carlina.synchronize_nextcloud_source_selection_binding();

CREATE TABLE carlina.source_input_budgets (
    store_id uuid NOT NULL,
    CONSTRAINT source_input_budgets_pkey PRIMARY KEY (store_id)
);
COMMENT ON TABLE carlina.source_input_budgets IS 'The row that is locked while temporary source inputs of a local store are reserved or removed';

CREATE TABLE carlina.source_input_holds (
    hold_id uuid DEFAULT gen_random_uuid() NOT NULL,
    input_id uuid NOT NULL,
    job_id uuid NOT NULL,
    lease_token uuid NOT NULL,
    lease_owner text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_input_holds_owner_format CHECK (((lease_owner = btrim(lease_owner))
        AND ((length(lease_owner) >= 1) AND (length(lease_owner) <= 200)))),
    CONSTRAINT source_input_holds_identity_unique UNIQUE (input_id, job_id, lease_token),
    CONSTRAINT source_input_holds_pkey PRIMARY KEY (hold_id)
);
COMMENT ON TABLE carlina.source_input_holds IS 'Lease-owned active consumers of ready temporary source inputs';
-- Finished jobs are deleted. PostgreSQL then looks in every table that points to a job, which
-- without an index means reading the table once for each job.
CREATE INDEX source_input_holds_job ON carlina.source_input_holds (job_id);

CREATE TABLE carlina.source_input_reservations (
    input_id uuid DEFAULT gen_random_uuid() NOT NULL,
    store_id uuid NOT NULL,
    producer_job_id uuid NOT NULL,
    producer_lease_token uuid NOT NULL,
    producer_lease_owner text NOT NULL,
    reserved_bytes bigint NOT NULL,
    object_key text NOT NULL,
    state text DEFAULT 'staging'::text NOT NULL,
    sha256 text,
    ready_at timestamptz,
    last_used_at timestamptz,
    reclaim_token uuid,
    reclaim_expires_at timestamptz,
    CONSTRAINT source_input_reservations_bytes_positive CHECK ((reserved_bytes > 0)),
    CONSTRAINT source_input_reservations_content_shape CHECK ((((state = 'staging'::text)
        AND (sha256 IS NULL)
        AND (ready_at IS NULL)
        AND (last_used_at IS NULL))
        OR ((state = 'ready'::text) AND (sha256 IS NOT NULL) AND (ready_at IS NOT NULL))
        OR ((state = 'reclaiming'::text)
            AND (((sha256 IS NULL) AND (ready_at IS NULL) AND (last_used_at IS NULL))
                OR ((sha256 IS NOT NULL) AND (ready_at IS NOT NULL)))))),
    CONSTRAINT source_input_reservations_object_key_canonical CHECK ((object_key = (('inputs/'::text || (input_id)::text) || '/original'::text))),
    CONSTRAINT source_input_reservations_owner_format CHECK (((producer_lease_owner = btrim(producer_lease_owner))
        AND ((length(producer_lease_owner) >= 1) AND (length(producer_lease_owner) <= 200)))),
    CONSTRAINT source_input_reservations_reclaim_shape CHECK ((((state = 'reclaiming'::text)
        AND (reclaim_token IS NOT NULL)
        AND (reclaim_expires_at IS NOT NULL))
        OR ((state <> 'reclaiming'::text) AND (reclaim_token IS NULL) AND (reclaim_expires_at IS NULL)))),
    CONSTRAINT source_input_reservations_sha256_format CHECK (((sha256 IS NULL)
        OR (sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT source_input_reservations_state_value CHECK ((state = ANY (ARRAY['staging'::text, 'ready'::text, 'reclaiming'::text]))),
    CONSTRAINT source_input_reservations_pkey PRIMARY KEY (input_id),
    CONSTRAINT source_input_reservations_producer_unique UNIQUE (producer_job_id, producer_lease_token),
    CONSTRAINT source_input_reservations_store_key_unique UNIQUE (store_id, object_key)
);
COMMENT ON TABLE carlina.source_input_reservations IS 'Lease-owned temporary source inputs; capacity remains charged through exact external deletion';
CREATE INDEX source_input_reservations_reclaim_expiry ON carlina.source_input_reservations (store_id, reclaim_expires_at, input_id)
    WHERE (state = 'reclaiming'::text);
CREATE INDEX source_input_reservations_store_state_ready ON carlina.source_input_reservations (store_id, state, ready_at, last_used_at, input_id);

CREATE TABLE carlina.source_materializations (
    materialization_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_object_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    materialization_job_id uuid NOT NULL,
    state text DEFAULT 'requested'::text NOT NULL,
    cache_blob_id uuid,
    revision_id uuid,
    inspection_job_id uuid,
    failure_code text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamptz,
    source_binding_id uuid NOT NULL,
    source_version text,
    CONSTRAINT source_materializations_failure_code_format CHECK (((failure_code IS NULL)
        OR (failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT source_materializations_state_shape CHECK ((((state = 'requested'::text)
        AND (cache_blob_id IS NULL)
        AND (revision_id IS NULL)
        AND (inspection_job_id IS NULL)
        AND (failure_code IS NULL)
        AND (completed_at IS NULL))
        OR ((state = 'cached'::text)
            AND (cache_blob_id IS NOT NULL)
            AND (revision_id IS NOT NULL)
            AND (inspection_job_id IS NOT NULL)
            AND (failure_code IS NULL)
            AND (completed_at IS NOT NULL))
        OR ((state = 'failed'::text)
            AND (cache_blob_id IS NULL)
            AND (revision_id IS NULL)
            AND (inspection_job_id IS NULL)
            AND (failure_code IS NOT NULL)
            AND (completed_at IS NOT NULL)))),
    CONSTRAINT source_materializations_state_value CHECK ((state = ANY (ARRAY['requested'::text, 'cached'::text, 'failed'::text]))),
    CONSTRAINT source_materializations_materialization_job_id_key UNIQUE (materialization_job_id),
    CONSTRAINT source_materializations_pkey PRIMARY KEY (materialization_id),
    CONSTRAINT source_materializations_revision_input_identity_unique UNIQUE (materialization_id, revision_id, library_id),
    CONSTRAINT source_materializations_upload_identity_unique UNIQUE (materialization_id, source_object_id, source_binding_id, library_id),
    CONSTRAINT source_materializations_version_unique UNIQUE (source_object_id, source_version)
);
COMMENT ON TABLE carlina.source_materializations IS 'Idempotent ETag/length-pinned source versions cached into immutable catalog revisions';
CREATE INDEX source_materializations_cache_blob ON carlina.source_materializations (cache_blob_id)
    WHERE (cache_blob_id IS NOT NULL);
CREATE INDEX source_materializations_inspection_job ON carlina.source_materializations (inspection_job_id);
CREATE INDEX source_materializations_object_created ON carlina.source_materializations (source_object_id, created_at DESC, materialization_id);
CREATE INDEX source_materializations_revision ON carlina.source_materializations (revision_id)
    WHERE (revision_id IS NOT NULL);
CREATE INDEX source_materializations_under_way ON carlina.source_materializations (source_binding_id)
    WHERE (state = 'requested'::text);

CREATE TRIGGER source_materialization_sync_upload_intent AFTER UPDATE OF state ON carlina.source_materializations
    FOR EACH ROW
    WHEN (((old.state IS DISTINCT FROM new.state)
        AND (new.state = ANY (ARRAY['cached'::text, 'failed'::text]))))
    EXECUTE FUNCTION carlina.sync_upload_intent_from_source_materialization();
CREATE TRIGGER source_materializations_mutation_fence BEFORE INSERT
    OR UPDATE OF state, revision_id ON carlina.source_materializations
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_source_materialization_mutation_fence();
CREATE TRIGGER source_materializations_purged_blob_guard BEFORE INSERT
    OR UPDATE OF cache_blob_id, library_id ON carlina.source_materializations
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_purged_blob_reference_cache();

CREATE TABLE carlina.source_mutation_intents (
    mutation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    execution_generation bigint NOT NULL,
    operation text NOT NULL,
    target_kind text NOT NULL,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_mutation_intents_generation_positive CHECK ((execution_generation > 0)),
    CONSTRAINT source_mutation_intents_operation CHECK ((operation = ANY (ARRAY['trash'::text, 'restore'::text]))),
    CONSTRAINT source_mutation_intents_request_id CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128)))),
    CONSTRAINT source_mutation_intents_target_kind CHECK ((target_kind = ANY (ARRAY['managed_original'::text, 'nextcloud_dav'::text, 'local_folder'::text]))),
    CONSTRAINT source_mutation_intents_mutation_id_asset_id_library_id_key UNIQUE (mutation_id, asset_id, library_id),
    CONSTRAINT source_mutation_intents_pkey PRIMARY KEY (mutation_id)
);
COMMENT ON TABLE carlina.source_mutation_intents IS 'Immutable, redacted durable source-mutation commands. The first target is logical managed-original trash/restore only.';
CREATE INDEX source_mutation_intents_asset_created ON carlina.source_mutation_intents (asset_id, created_at DESC, mutation_id);
CREATE INDEX source_mutation_intents_person ON carlina.source_mutation_intents (created_by_user_id, created_at);

CREATE TRIGGER source_mutation_intents_immutable BEFORE DELETE OR UPDATE ON carlina.source_mutation_intents
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_mutation_immutable();
CREATE CONSTRAINT TRIGGER source_mutation_intents_nextcloud_publication AFTER INSERT ON carlina.source_mutation_intents DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_intent_publication();
CREATE CONSTRAINT TRIGGER source_mutation_intents_publication AFTER INSERT ON carlina.source_mutation_intents DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_source_mutation_intent_publication();

CREATE TABLE carlina.source_objects (
    source_object_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_grant_id uuid,
    connector_account_id uuid,
    library_id uuid NOT NULL,
    external_id text NOT NULL,
    identity_kind text NOT NULL,
    path text NOT NULL,
    name text NOT NULL,
    media_type text,
    etag text,
    content_length bigint,
    modified_at timestamptz,
    permissions text,
    state text DEFAULT 'active'::text NOT NULL,
    first_seen_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    missing_at timestamptz,
    source_binding_id uuid NOT NULL,
    -- state is what a scan has found. mutation_state keeps a file that is on its way to the trash,
    -- or there, from being imported like any other.
    mutation_generation bigint DEFAULT 0 NOT NULL,
    mutation_state text DEFAULT 'active'::text NOT NULL,
    mutation_id uuid,
    -- What a file contains and what it is called are two things. The version says which content a
    -- file has: its size, its time and its type, and for a file on this server also which file it
    -- is. A new name or place does not change it, and neither does a new ETag.
    version text GENERATED ALWAYS AS ((((((COALESCE((content_length)::text, ''::text) || ' '::text) || COALESCE((EXTRACT(epoch FROM (modified_at AT TIME ZONE 'UTC'::text)))::text, etag, ''::text)) || ' '::text) || COALESCE(media_type, ''::text)) ||
CASE identity_kind
    WHEN 'local_statx'::text THEN (' '::text || external_id)
    ELSE ''::text
END)) STORED NOT NULL,
    -- The version that the photo in the gallery was made from. NULL if the file was never imported.
    handled_version text,
    -- Why the present content of a file could not be imported. The ETag says which content that
    -- was, so that any change of the file ends it.
    failed_etag text,
    failure text,
    failed_at timestamptz,
    folder_id uuid,
    absent_since timestamptz,
    -- Somebody can restore a file in Nextcloud itself, and Nextcloud empties its trash after some
    -- time. The gallery notices both.
    trash_emptied_at timestamptz,
    -- Nextcloud has a trash of its own. In a folder on this server, the gallery moves the file to a
    -- place in a hidden folder: trash_path, while the photo is in the trash. moving_to is written
    -- before a file moves and forgotten when it is certain where it is, so that a worker that
    -- begins after a crash knows where to look.
    trash_path text,
    moving_to text,
    CONSTRAINT source_objects_content_length_shape CHECK (((content_length IS NULL)
        OR (content_length >= 0))),
    CONSTRAINT source_objects_etag_bounded CHECK (((etag IS NULL)
        OR ((length(etag) >= 1) AND (length(etag) <= 1024)))),
    CONSTRAINT source_objects_external_id_format CHECK (((length(external_id) >= 1)
        AND (length(external_id) <= 1024))),
    CONSTRAINT source_objects_failure_format CHECK ((failure ~ '^[a-z][a-z_]{0,39}$'::text)),
    CONSTRAINT source_objects_failure_shape CHECK ((num_nulls(failed_etag, failure, failed_at) = ANY (ARRAY[0, 3]))),
    CONSTRAINT source_objects_identity_kind_value CHECK ((identity_kind = ANY (ARRAY['fileid'::text, 'path'::text, 'local_statx'::text]))),
    CONSTRAINT source_objects_media_type_format CHECK (((media_type IS NULL)
        OR ((media_type = lower(media_type))
            AND (media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text)))),
    CONSTRAINT source_objects_missing_shape CHECK ((((state = 'active'::text) AND (missing_at IS NULL))
        OR ((state = 'missing'::text) AND (missing_at IS NOT NULL)))),
    CONSTRAINT source_objects_moving_to CHECK (((moving_to IS NULL)
        OR (mutation_state = ANY (ARRAY['trash_pending'::text, 'restore_pending'::text])))),
    CONSTRAINT source_objects_mutation_generation_nonnegative CHECK ((mutation_generation >= 0)),
    CONSTRAINT source_objects_mutation_state CHECK ((mutation_state = ANY (ARRAY['active'::text, 'trash_pending'::text, 'trashed'::text, 'restore_pending'::text]))),
    CONSTRAINT source_objects_name_format CHECK (((length(name) >= 1) AND (length(name) <= 1024))),
    CONSTRAINT source_objects_path_format CHECK ((((length(path) >= 1) AND (length(path) <= 4096))
        AND (path ~~ '/%'::text))),
    CONSTRAINT source_objects_state_value CHECK ((state = ANY (ARRAY['active'::text, 'missing'::text]))),
    CONSTRAINT source_objects_trash_emptied CHECK (((trash_emptied_at IS NULL)
        OR (mutation_state = 'trashed'::text))),
    CONSTRAINT source_objects_trash_path CHECK (((trash_path IS NULL)
        OR (mutation_state = ANY (ARRAY['trashed'::text, 'restore_pending'::text])))),
    CONSTRAINT source_objects_binding_external_identity_unique UNIQUE (source_binding_id, external_id),
    CONSTRAINT source_objects_binding_identity_unique UNIQUE (source_object_id, source_binding_id, library_id),
    CONSTRAINT source_objects_dav_materialization_identity_unique UNIQUE (source_object_id, source_grant_id, connector_account_id, library_id),
    CONSTRAINT source_objects_pkey PRIMARY KEY (source_object_id),
    CONSTRAINT source_objects_source_grant_id_external_id_key UNIQUE (source_grant_id, external_id),
    CONSTRAINT source_objects_source_object_id_library_id_key UNIQUE (source_object_id, library_id)
);
COMMENT ON TABLE carlina.source_objects IS 'Reconciled Nextcloud DAV facts; discovery does not imply that original bytes were materialized or hashed';
COMMENT ON COLUMN carlina.source_objects.path IS 'DAV: absolute canonical DAV path. Local: canonical NFC root-relative path with one leading slash.';
COMMENT ON COLUMN carlina.source_objects.trash_emptied_at IS 'When a scan noticed that Nextcloud no longer keeps the file in its trash. Nobody can restore it then.';
CREATE INDEX source_objects_binding_active ON carlina.source_objects (source_binding_id, state, source_object_id);
CREATE INDEX source_objects_connector_active ON carlina.source_objects (connector_account_id, state, source_object_id);
CREATE INDEX source_objects_failed ON carlina.source_objects (source_binding_id, failed_at DESC, source_object_id)
    WHERE ((state = 'active'::text)
        AND (mutation_state = 'active'::text)
        AND (handled_version IS DISTINCT FROM version)
        AND (failed_etag = COALESCE(etag, ''::text)));
CREATE INDEX source_objects_folder ON carlina.source_objects (folder_id);
-- A place belongs to one photo in all sources with the same folder. Many network drives and memory
-- cards take a.jpg and A.jpg for the same name.
CREATE INDEX source_objects_in_trash ON carlina.source_objects (lower(NORMALIZE(trash_path)))
    WHERE (trash_path IS NOT NULL);
CREATE INDEX source_objects_library_active ON carlina.source_objects (library_id, updated_at DESC, source_object_id)
    WHERE (state = 'active'::text);
CREATE INDEX source_objects_moving ON carlina.source_objects (lower(NORMALIZE(moving_to)))
    WHERE (moving_to IS NOT NULL);
-- Not unique, because two files can swap their names.
CREATE INDEX source_objects_path ON carlina.source_objects (source_binding_id, path);
CREATE INDEX source_objects_selection_activation_frontier ON carlina.source_objects (source_binding_id, source_object_id)
    WHERE ((state = 'active'::text) AND (mutation_state = 'active'::text));
-- The newest photos to import, and those that failed.
CREATE INDEX source_objects_to_import ON carlina.source_objects (source_binding_id, modified_at DESC NULLS LAST, source_object_id)
    WHERE ((state = 'active'::text)
        AND (mutation_state = 'active'::text)
        AND (handled_version IS DISTINCT FROM version)
        AND (failed_etag IS DISTINCT FROM COALESCE(etag, ''::text)));
CREATE INDEX source_objects_trashed ON carlina.source_objects (source_binding_id)
    WHERE (mutation_state = 'trashed'::text);
-- Files that a scan did not find where they were, or whose folder is gone.
CREATE INDEX source_objects_unplaced ON carlina.source_objects (source_binding_id)
    WHERE ((state = 'active'::text)
        AND (mutation_state = 'active'::text)
        AND ((absent_since IS NOT NULL) OR (folder_id IS NULL)));

CREATE TRIGGER source_objects_enforce_provider_shape BEFORE INSERT
    OR UPDATE OF source_binding_id, source_grant_id, connector_account_id, library_id, identity_kind, path ON carlina.source_objects
    FOR EACH ROW
    EXECUTE FUNCTION carlina.enforce_source_object_provider_shape();
CREATE CONSTRAINT TRIGGER source_objects_found_again AFTER UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (((old.mutation_state = 'trashed'::text) AND (new.mutation_state = 'active'::text)))
    EXECUTE FUNCTION carlina.validate_found_nextcloud_photo();
CREATE TRIGGER source_objects_local_transition BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects
    FOR EACH ROW
    WHEN ((((new.source_grant_id IS NULL)
        OR (COALESCE(old.trash_path, old.moving_to, new.moving_to) IS NOT NULL))
        AND (NOT ((old.mutation_state = 'trashed'::text) AND (new.mutation_state = 'active'::text)))))
    EXECUTE FUNCTION carlina.validate_local_file_transition();
CREATE TRIGGER source_objects_nextcloud_mutation_transition BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects
    FOR EACH ROW
    WHEN (((new.source_grant_id IS NOT NULL)
        AND (COALESCE(old.trash_path, old.moving_to, new.moving_to) IS NULL)
        AND (NOT ((old.mutation_state = 'trashed'::text) AND (new.mutation_state = 'active'::text)))))
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_object_transition();
CREATE TRIGGER source_objects_preserve_pending_nextcloud_mutation BEFORE UPDATE ON carlina.source_objects
    FOR EACH ROW
    EXECUTE FUNCTION carlina.preserve_pending_nextcloud_mutation_object();
CREATE TRIGGER source_objects_seed_default_selection_decision AFTER INSERT
    OR UPDATE OF path, source_grant_id, source_binding_id ON carlina.source_objects
    FOR EACH ROW
    EXECUTE FUNCTION carlina.seed_default_source_selection_decision();

CREATE TABLE carlina.source_processing_bindings (
    source_binding_id uuid NOT NULL,
    purpose text NOT NULL,
    active_policy_id uuid,
    generation bigint NOT NULL,
    activated_by uuid NOT NULL,
    activated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_processing_bindings_generation_check CHECK ((generation >= 1)),
    CONSTRAINT source_processing_bindings_purpose_check CHECK ((purpose = ANY (ARRAY['embedding'::text, 'visual_analysis'::text]))),
    CONSTRAINT source_processing_bindings_pkey PRIMARY KEY (source_binding_id, purpose)
);
COMMENT ON TABLE carlina.source_processing_bindings IS 'Independent processing purpose heads. Missing means follow general inclusion at generation zero; reset retains and advances the head.';

CREATE TRIGGER source_processing_bindings_generation BEFORE INSERT
    OR DELETE
    OR UPDATE ON carlina.source_processing_bindings
    FOR EACH ROW
    EXECUTE FUNCTION carlina.guard_source_processing_head();

-- Independent processing scopes never change general source visibility.
CREATE TABLE carlina.source_processing_policies (
    policy_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    purpose text NOT NULL,
    version integer NOT NULL,
    definition jsonb NOT NULL,
    definition_digest character(64) NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_processing_policies_definition_check CHECK (((jsonb_typeof(definition) = 'object'::text)
        AND (octet_length((definition)::text) <= 262144))),
    CONSTRAINT source_processing_policies_definition_digest_check CHECK ((definition_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT source_processing_policies_purpose_check CHECK ((purpose = ANY (ARRAY['embedding'::text, 'visual_analysis'::text]))),
    CONSTRAINT source_processing_policies_version_check CHECK ((version > 0)),
    CONSTRAINT source_processing_policies_pkey PRIMARY KEY (policy_id),
    CONSTRAINT source_processing_policies_policy_id_source_binding_id_purp_key UNIQUE (policy_id, source_binding_id, purpose),
    CONSTRAINT source_processing_policies_source_binding_id_purpose_defini_key UNIQUE (source_binding_id, purpose, definition_digest),
    CONSTRAINT source_processing_policies_source_binding_id_purpose_versio_key UNIQUE (source_binding_id, purpose, version)
);
COMMENT ON TABLE carlina.source_processing_policies IS 'Immutable root-relative processing rules, evaluated on demand without a per-object decision matrix.';

CREATE TRIGGER source_processing_policies_immutable BEFORE DELETE
    OR UPDATE ON carlina.source_processing_policies
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TABLE carlina.source_revision_inputs (
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL,
    materialization_id uuid NOT NULL,
    acquisition_job_id uuid NOT NULL,
    acquisition_generation bigint DEFAULT 1 NOT NULL,
    input_id uuid,
    CONSTRAINT source_revision_inputs_acquisition_generation_positive CHECK ((acquisition_generation > 0)),
    CONSTRAINT source_revision_inputs_input_id_key UNIQUE (input_id),
    CONSTRAINT source_revision_inputs_pkey PRIMARY KEY (revision_id)
);
COMMENT ON TABLE carlina.source_revision_inputs IS 'Physical-input acquisition coordinates for a source revision; durable content facts remain on the revision and blob';
CREATE INDEX source_revision_inputs_job ON carlina.source_revision_inputs (acquisition_job_id);

-- Candidate decisions are prepared under the old policy. Only complete current inventory coverage
-- permits the atomic selection/authority switch.
CREATE TABLE carlina.source_selection_activation_work (
    work_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    previous_policy_id uuid NOT NULL,
    expected_selection_generation bigint CONSTRAINT source_selection_activation_expected_selection_generat_not_null NOT NULL,
    expected_authority_revision bigint CONSTRAINT source_selection_activation_expected_authority_revisio_not_null NOT NULL,
    actor_user_id uuid NOT NULL,
    actor_session_id uuid NOT NULL,
    request_id text NOT NULL,
    state text DEFAULT 'queued'::text NOT NULL,
    cursor_source_object_id uuid,
    sequence bigint DEFAULT 1 NOT NULL,
    checks_completed bigint DEFAULT 0 NOT NULL,
    passes integer DEFAULT 1 NOT NULL,
    job_id uuid NOT NULL,
    evaluation jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamptz,
    failure_code text,
    -- Another choice of folders can take a while, also one that takes back what a program has
    -- chosen. This is the entry in the log of changes that is done when it takes effect. It does
    -- not refer to the log, from which old entries go.
    takes_back uuid,
    -- Whoever only adds photos may leave folders out while they add one of their own, but not
    -- later. With many photos the choice takes effect in the background, where this says that it
    -- was made while the folder was added.
    adding boolean DEFAULT false NOT NULL,
    CONSTRAINT source_selection_activation__expected_selection_generatio_check CHECK ((expected_selection_generation > 0)),
    CONSTRAINT source_selection_activation_w_expected_authority_revision_check CHECK ((expected_authority_revision > 0)),
    CONSTRAINT source_selection_activation_work_check CHECK ((((state = ANY (ARRAY['queued'::text, 'running'::text, 'cleaning'::text]))
        AND (completed_at IS NULL)
        AND (failure_code IS NULL))
        OR ((state = ANY (ARRAY['completed'::text, 'cancelled'::text]))
            AND (completed_at IS NOT NULL)
            AND (failure_code IS NULL))
        OR ((state = 'failed'::text) AND (completed_at IS NOT NULL) AND (failure_code IS NOT NULL)))),
    CONSTRAINT source_selection_activation_work_checks_completed_check CHECK ((checks_completed >= 0)),
    CONSTRAINT source_selection_activation_work_evaluation_check CHECK ((jsonb_typeof(evaluation) = 'object'::text)),
    CONSTRAINT source_selection_activation_work_failure_code_check CHECK (((failure_code IS NULL)
        OR (failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT source_selection_activation_work_passes_check CHECK ((passes > 0)),
    CONSTRAINT source_selection_activation_work_request_id_check CHECK (((octet_length(request_id) >= 1)
        AND (octet_length(request_id) <= 200))),
    CONSTRAINT source_selection_activation_work_sequence_check CHECK ((sequence > 0)),
    CONSTRAINT source_selection_activation_work_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'completed'::text, 'cancelled'::text, 'failed'::text]))),
    CONSTRAINT source_selection_activation_work_job_id_key UNIQUE (job_id),
    CONSTRAINT source_selection_activation_work_pkey PRIMARY KEY (work_id)
);
CREATE INDEX source_selection_activation_binding_created ON carlina.source_selection_activation_work (source_binding_id, created_at DESC, work_id DESC);
CREATE UNIQUE INDEX source_selection_activation_one_pending ON carlina.source_selection_activation_work (source_binding_id)
    WHERE (state = ANY (ARRAY['queued'::text, 'running'::text, 'cleaning'::text]));

CREATE TRIGGER source_selection_activation_intent_immutable BEFORE UPDATE ON carlina.source_selection_activation_work
    FOR EACH ROW
    EXECUTE FUNCTION carlina.guard_source_selection_activation_intent();

CREATE TABLE carlina.source_selection_activations (
    activation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    previous_policy_id uuid,
    new_policy_id uuid NOT NULL,
    generation bigint NOT NULL,
    activated_by uuid NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_selection_activations_generation_positive CHECK ((generation > 0)),
    CONSTRAINT source_selection_activations_request_id_format CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 200)))),
    CONSTRAINT source_selection_activations_pkey PRIMARY KEY (activation_id),
    CONSTRAINT source_selection_activations_source_binding_id_generation_key UNIQUE (source_binding_id, generation),
    CONSTRAINT source_selection_activations_source_binding_id_generation_n_key UNIQUE (source_binding_id, generation, new_policy_id)
);
COMMENT ON TABLE carlina.source_selection_activations IS 'Append-only source selection activation audit; migration seeds request_id migration-000012-initial.';

CREATE TRIGGER source_selection_activations_immutable BEFORE DELETE
    OR UPDATE ON carlina.source_selection_activations
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TABLE carlina.source_selection_decisions (
    source_object_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    normalized_path text NOT NULL,
    action text NOT NULL,
    winning_rule_ordinal smallint,
    evaluated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_selection_decisions_action_value CHECK ((action = ANY (ARRAY['include'::text, 'exclude'::text]))),
    CONSTRAINT source_selection_decisions_normalized_path_format CHECK ((((octet_length(normalized_path) >= 1)
        AND (octet_length(normalized_path) <= 4096))
        AND (normalized_path ~~ '/%'::text)
        AND (normalized_path !~ '//'::text)
        AND (normalized_path !~ '(^|/)(\.{1,2})(/|$)'::text))),
    CONSTRAINT source_selection_decisions_winning_rule_ordinal_bounds CHECK (((winning_rule_ordinal IS NULL)
        OR ((winning_rule_ordinal >= 0) AND (winning_rule_ordinal <= 127)))),
    CONSTRAINT source_selection_decisions_pkey PRIMARY KEY (source_object_id, policy_id)
);
COMMENT ON TABLE carlina.source_selection_decisions IS 'Per-object evaluated selection facts keyed by immutable policy identity.';
CREATE INDEX source_selection_decisions_binding_policy_action ON carlina.source_selection_decisions (source_binding_id, policy_id, action, source_object_id);

CREATE TABLE carlina.source_selection_policies (
    policy_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_binding_id uuid NOT NULL,
    version integer NOT NULL,
    name text NOT NULL,
    default_action text NOT NULL,
    case_mode text NOT NULL,
    definition_digest character(64) NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_selection_policies_case_mode_value CHECK ((case_mode = ANY (ARRAY['sensitive'::text, 'folded'::text]))),
    CONSTRAINT source_selection_policies_default_action_value CHECK ((default_action = ANY (ARRAY['include'::text, 'exclude'::text]))),
    CONSTRAINT source_selection_policies_digest_format CHECK ((definition_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT source_selection_policies_name_format CHECK (((name = btrim(name))
        AND ((length(name) >= 1) AND (length(name) <= 200)))),
    CONSTRAINT source_selection_policies_version_positive CHECK ((version > 0)),
    CONSTRAINT source_selection_policies_pkey PRIMARY KEY (policy_id),
    CONSTRAINT source_selection_policies_policy_id_source_binding_id_defin_key UNIQUE (policy_id, source_binding_id, definition_digest),
    CONSTRAINT source_selection_policies_policy_id_source_binding_id_key UNIQUE (policy_id, source_binding_id),
    CONSTRAINT source_selection_policies_source_binding_id_definition_dige_key UNIQUE (source_binding_id, definition_digest),
    CONSTRAINT source_selection_policies_source_binding_id_version_key UNIQUE (source_binding_id, version)
);
COMMENT ON TABLE carlina.source_selection_policies IS 'Immutable versioned relational include/exclude policy definitions without opaque policy JSON.';

CREATE TRIGGER source_selection_policies_immutable BEFORE DELETE
    OR UPDATE ON carlina.source_selection_policies
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TABLE carlina.source_selection_rules (
    rule_id uuid DEFAULT gen_random_uuid() NOT NULL,
    policy_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    action text NOT NULL,
    matcher text NOT NULL,
    pattern text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_selection_rules_action_value CHECK ((action = ANY (ARRAY['include'::text, 'exclude'::text]))),
    CONSTRAINT source_selection_rules_matcher_value CHECK ((matcher = ANY (ARRAY['exact'::text, 'prefix'::text, 'glob'::text, 'regex'::text]))),
    CONSTRAINT source_selection_rules_ordinal_bounds CHECK (((ordinal >= 0) AND (ordinal <= 127))),
    CONSTRAINT source_selection_rules_pattern_format CHECK (((octet_length(pattern) >= 1)
        AND (octet_length(pattern) <= 1024))),
    CONSTRAINT source_selection_rules_pkey PRIMARY KEY (rule_id),
    CONSTRAINT source_selection_rules_policy_id_ordinal_key UNIQUE (policy_id, ordinal),
    CONSTRAINT source_selection_rules_rule_id_policy_id_source_binding_id_key UNIQUE (rule_id, policy_id, source_binding_id)
);
COMMENT ON TABLE carlina.source_selection_rules IS 'Ordered immutable exact, prefix, glob, and regex matchers for one source selection policy.';

CREATE TRIGGER source_selection_rules_immutable BEFORE DELETE OR UPDATE ON carlina.source_selection_rules
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TABLE carlina.stores (
    store_id uuid DEFAULT gen_random_uuid() NOT NULL,
    backend_key text NOT NULL,
    kind text NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT stores_backend_key_format CHECK ((backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'::text)),
    CONSTRAINT stores_kind_value CHECK ((kind = ANY (ARRAY['local'::text, 's3'::text, 'nextcloud'::text]))),
    CONSTRAINT stores_state_value CHECK ((state = ANY (ARRAY['active'::text, 'read_only'::text, 'offline'::text, 'retired'::text]))),
    CONSTRAINT stores_backend_key_key UNIQUE (backend_key),
    CONSTRAINT stores_pkey PRIMARY KEY (store_id)
);
COMMENT ON TABLE carlina.stores IS 'Configured managed-blob backends identified by non-secret backend keys';

-- What people have made of names that models proposed: a tag, or nothing.
CREATE TABLE carlina.tag_decisions (
    library_id uuid NOT NULL,
    -- The name in lower case.
    called text NOT NULL,
    tag_id uuid,
    CONSTRAINT tag_decisions_pkey PRIMARY KEY (library_id, called)
);

CREATE TABLE carlina.taxonomy_versions (
    taxonomy_version_id uuid DEFAULT gen_random_uuid() NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_version_id uuid,
    restores_version_id uuid,
    created_by_user_id uuid,
    created_by_session_id uuid,
    request_id text,
    idempotency_key text,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT taxonomy_versions_digest_format CHECK ((command_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT taxonomy_versions_generation_positive CHECK ((generation > 0)),
    CONSTRAINT taxonomy_versions_idempotency_format CHECK (((idempotency_key IS NULL)
        OR ((idempotency_key = btrim(idempotency_key))
            AND ((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 512))
            AND (idempotency_key !~ '[[:cntrl:]]'::text)))),
    CONSTRAINT taxonomy_versions_operation_value CHECK ((operation = ANY (ARRAY['seed'::text, 'create'::text, 'rename'::text, 'describe'::text, 'move'::text, 'merge'::text, 'deprecate'::text, 'reactivate'::text, 'restore'::text, 'undo'::text]))),
    CONSTRAINT taxonomy_versions_request_format CHECK (((request_id IS NULL)
        OR ((request_id = btrim(request_id))
            AND ((length(request_id) >= 1) AND (length(request_id) <= 128))))),
    CONSTRAINT taxonomy_versions_system_or_actor CHECK ((((operation = 'seed'::text)
        AND (created_by_user_id IS NULL)
        AND (created_by_session_id IS NULL)
        AND (request_id IS NULL)
        AND (idempotency_key IS NULL))
        OR ((operation <> 'seed'::text)
            AND (created_by_user_id IS NOT NULL)
            AND (created_by_session_id IS NOT NULL)
            AND (request_id IS NOT NULL)
            AND (idempotency_key IS NOT NULL)))),
    CONSTRAINT taxonomy_versions_generation_unique UNIQUE (library_id, generation),
    CONSTRAINT taxonomy_versions_identity_unique UNIQUE (taxonomy_version_id, library_id),
    CONSTRAINT taxonomy_versions_pkey PRIMARY KEY (taxonomy_version_id)
);
COMMENT ON TABLE carlina.taxonomy_versions IS 'Complete immutable per-library taxonomy snapshots; stable node IDs never disappear from a later snapshot.';
CREATE INDEX taxonomy_versions_library_history ON carlina.taxonomy_versions (library_id, generation DESC, taxonomy_version_id DESC);
CREATE UNIQUE INDEX taxonomy_versions_replay ON carlina.taxonomy_versions (library_id, created_by_user_id, idempotency_key)
    WHERE (idempotency_key IS NOT NULL);

-- A node-row trigger alone cannot see a zero-node version. The version-level deferred trigger
-- closes that hole and also makes direct SQL obey the same complete-snapshot contract as repository
-- commands.
CREATE CONSTRAINT TRIGGER taxonomy_versions_complete AFTER INSERT ON carlina.taxonomy_versions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_taxonomy_version_snapshot();
CREATE TRIGGER taxonomy_versions_immutable BEFORE DELETE OR UPDATE ON carlina.taxonomy_versions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE CONSTRAINT TRIGGER taxonomy_versions_state_link AFTER INSERT ON carlina.taxonomy_versions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_taxonomy_version_state_link();

CREATE TABLE carlina.trash_library_projection_states (
    library_id uuid NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    last_projection_xid xid8 DEFAULT '0'::xid8 NOT NULL,
    CONSTRAINT trash_library_projection_states_generation_nonnegative CHECK ((generation >= 0)),
    CONSTRAINT trash_library_projection_states_pkey PRIMARY KEY (library_id)
);
COMMENT ON TABLE carlina.trash_library_projection_states IS 'Monotonic per-library Trash cursor authority; no retention or source identity is stored here.';

CREATE TRIGGER trash_library_projection_states_delete_guard BEFORE DELETE ON carlina.trash_library_projection_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_trash_library_projection_delete();
CREATE CONSTRAINT TRIGGER trash_library_projection_states_event_link AFTER UPDATE ON carlina.trash_library_projection_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_trash_library_projection_event_link();
CREATE TRIGGER trash_library_projection_states_stamp_xid BEFORE UPDATE ON carlina.trash_library_projection_states
    FOR EACH ROW
    EXECUTE FUNCTION carlina.stamp_trash_library_projection_xid();
CREATE CONSTRAINT TRIGGER trash_library_projection_states_valid AFTER INSERT
    OR UPDATE ON carlina.trash_library_projection_states DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_trash_library_projection_state();

-- What each of them has not heard yet. Paths begin at the top of the folder that the operator
-- offers. A new file comes from nowhere, and one that is deleted for good goes there.
CREATE TABLE carlina.unheard_changes (
    change_id bigint NOT NULL,
    listener_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    root_reference text NOT NULL,
    from_path text,
    to_path text,
    is_folder boolean NOT NULL,
    changed_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT unheard_changes_check CHECK ((num_nonnulls(from_path, to_path) > 0)),
    CONSTRAINT unheard_changes_pkey PRIMARY KEY (change_id)
);
ALTER TABLE carlina.unheard_changes ALTER COLUMN change_id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME carlina.unheard_changes_change_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);
CREATE INDEX unheard_changes_by_listener ON carlina.unheard_changes (listener_id, change_id);
CREATE INDEX unheard_changes_by_source ON carlina.unheard_changes (source_binding_id);

CREATE TABLE carlina.upload_intents (
    upload_id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_user_id uuid NOT NULL,
    actor_session_id uuid NOT NULL,
    library_id uuid NOT NULL,
    membership_revision bigint NOT NULL,
    destination_kind text NOT NULL,
    destination_id text NOT NULL,
    source_binding_id uuid,
    relative_child text DEFAULT '/'::text NOT NULL,
    filename text NOT NULL,
    declared_media_type text NOT NULL,
    detected_media_type text,
    byte_length bigint,
    sha256 character(64),
    state text DEFAULT 'receiving'::text NOT NULL,
    job_id uuid,
    asset_id uuid,
    revision_id uuid,
    idempotency_key text NOT NULL,
    initial_request_id text,
    failure_code text,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    completed_at timestamptz,
    -- Durable private facts for a Nextcloud browser upload. These values stay server-side: no
    -- credential, DAV origin, or provider URL is stored here.
    remote_transport text,
    spool_token character(43),
    remote_upload_id character(43),
    remote_final_path text,
    remote_outcome text,
    remote_etag text,
    remote_file_id text,
    source_object_id uuid,
    materialization_id uuid,
    CONSTRAINT upload_intents_catalog_effect_shape CHECK ((((asset_id IS NULL)
        AND (revision_id IS NULL)
        AND (job_id IS NULL))
        OR ((asset_id IS NOT NULL) AND (revision_id IS NOT NULL) AND (job_id IS NOT NULL)))),
    CONSTRAINT upload_intents_declared_media_type_format CHECK ((declared_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text)),
    CONSTRAINT upload_intents_destination_id_format CHECK (((destination_id = btrim(destination_id))
        AND ((length(destination_id) >= 1) AND (length(destination_id) <= 200))
        AND (destination_id ~ '^[a-z][a-z0-9._:-]{0,199}$'::text))),
    CONSTRAINT upload_intents_destination_kind_value CHECK ((destination_kind = ANY (ARRAY['managed_originals'::text, 'nextcloud_dav'::text, 'local_folder'::text]))),
    CONSTRAINT upload_intents_destination_shape CHECK (((destination_kind = 'managed_originals'::text) = (source_binding_id IS NULL))),
    CONSTRAINT upload_intents_detected_media_type_format CHECK (((detected_media_type IS NULL)
        OR (detected_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'::text))),
    CONSTRAINT upload_intents_failure_code_format CHECK (((failure_code IS NULL)
        OR (failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'::text))),
    CONSTRAINT upload_intents_failure_shape CHECK ((((state = 'failed'::text) AND (failure_code IS NOT NULL))
        OR ((state <> 'failed'::text) AND (failure_code IS NULL)))),
    CONSTRAINT upload_intents_filename_format CHECK (((filename = btrim(filename))
        AND ((length(filename) >= 1) AND (length(filename) <= 1024))
        AND (POSITION(('/'::text) IN (filename)) = 0)
        AND (POSITION(('\'::text) IN (filename)) = 0))),
    CONSTRAINT upload_intents_idempotency_key_format CHECK (((idempotency_key = btrim(idempotency_key))
        AND ((octet_length(idempotency_key) >= 1) AND (octet_length(idempotency_key) <= 512)))),
    CONSTRAINT upload_intents_initial_request_id_format CHECK (((initial_request_id IS NULL)
        OR ((initial_request_id = btrim(initial_request_id))
            AND ((length(initial_request_id) >= 1) AND (length(initial_request_id) <= 128))))),
    CONSTRAINT upload_intents_membership_revision_positive CHECK ((membership_revision > 0)),
    CONSTRAINT upload_intents_relative_child_format CHECK ((((octet_length(relative_child) >= 1)
        AND (octet_length(relative_child) <= 4096))
        AND (relative_child ~~ '/%'::text)
        AND (relative_child !~ '//'::text)
        AND (relative_child !~ '(^|/)(\.{1,2})(/|$)'::text)
        AND ((destination_kind = 'local_folder'::text)
            OR ((relative_child = btrim(relative_child))
                AND (POSITION(('\'::text) IN (relative_child)) = 0))))),
    CONSTRAINT upload_intents_remote_etag_format CHECK (((remote_etag IS NULL)
        OR ((remote_etag = btrim(remote_etag))
            AND ((length(remote_etag) >= 1) AND (length(remote_etag) <= 1024))
            AND (remote_etag !~ '[[:cntrl:]]'::text)))),
    CONSTRAINT upload_intents_remote_file_id_format CHECK (((remote_file_id IS NULL)
        OR ((remote_file_id = btrim(remote_file_id))
            AND ((length(remote_file_id) >= 1) AND (length(remote_file_id) <= 1024))
            AND (remote_file_id !~ '[[:cntrl:]]'::text)))),
    CONSTRAINT upload_intents_remote_final_path_format CHECK (((remote_final_path IS NULL)
        OR (((octet_length(remote_final_path) >= 2) AND (octet_length(remote_final_path) <= 4096))
            AND (remote_final_path ~~ '/%'::text)
            AND (remote_final_path !~ '//'::text)
            AND (remote_final_path !~ '(^|/)(\.{1,2})(/|$)'::text)
            AND ((destination_kind = 'local_folder'::text)
                OR ((remote_final_path = btrim(remote_final_path))
                    AND (POSITION(('\'::text) IN (remote_final_path)) = 0)
                    AND (remote_final_path !~ '[[:cntrl:]]'::text)))))),
    CONSTRAINT upload_intents_remote_outcome_value CHECK (((remote_outcome IS NULL)
        OR (remote_outcome = ANY (ARRAY['pending'::text, 'verified'::text, 'conflict'::text])))),
    CONSTRAINT upload_intents_remote_shape CHECK ((((source_object_id IS NULL) = (materialization_id IS NULL)) AND
CASE destination_kind
    WHEN 'managed_originals'::text THEN (num_nonnulls(remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome, remote_etag, remote_file_id) = 0)
    WHEN 'nextcloud_dav'::text THEN ((num_nulls(remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome) = 0)
        AND ((remote_outcome = 'verified'::text) OR (num_nonnulls(remote_etag, remote_file_id) = 0)))
    ELSE ((num_nulls(remote_final_path, remote_outcome) = 0)
        AND (num_nonnulls(remote_transport, remote_upload_id, remote_file_id) = 0)
        AND ((remote_outcome <> 'verified'::text) OR (remote_etag IS NOT NULL))
        AND ((remote_etag IS NULL) OR (sha256 IS NOT NULL)))
END)),
    CONSTRAINT upload_intents_remote_transport_value CHECK (((remote_transport IS NULL)
        OR (remote_transport = ANY (ARRAY['ordinary'::text, 'chunked_v2'::text])))),
    CONSTRAINT upload_intents_remote_upload_id_format CHECK (((remote_upload_id IS NULL)
        OR (remote_upload_id ~ '^[A-Za-z0-9_-]{43}$'::text))),
    CONSTRAINT upload_intents_source_link_requires_verified_remote CHECK ((((source_object_id IS NULL)
        AND (materialization_id IS NULL))
        OR ((destination_kind = ANY (ARRAY['nextcloud_dav'::text, 'local_folder'::text]))
            AND (remote_outcome = 'verified'::text)))),
    CONSTRAINT upload_intents_spool_token_format CHECK (((spool_token IS NULL)
        OR (spool_token ~ '^[A-Za-z0-9_-]{43}$'::text))),
    CONSTRAINT upload_intents_staged_fact_shape CHECK ((((byte_length IS NULL)
        AND (sha256 IS NULL)
        AND (detected_media_type IS NULL))
        OR ((byte_length > 0) AND (sha256 ~ '^[0-9a-f]{64}$'::text) AND (detected_media_type IS NOT NULL)))),
    CONSTRAINT upload_intents_state_value CHECK ((state = ANY (ARRAY['receiving'::text, 'publishing'::text, 'inspecting'::text, 'reconciling'::text, 'ready'::text, 'conflict'::text, 'failed'::text, 'cancelled'::text]))),
    CONSTRAINT upload_intents_terminal_shape CHECK (((state = ANY (ARRAY['ready'::text, 'conflict'::text, 'failed'::text, 'cancelled'::text])) = (completed_at IS NOT NULL))),
    CONSTRAINT upload_intents_actor_user_id_idempotency_key_key UNIQUE (actor_user_id, idempotency_key),
    CONSTRAINT upload_intents_pkey PRIMARY KEY (upload_id),
    CONSTRAINT upload_intents_upload_id_actor_user_id_key UNIQUE (upload_id, actor_user_id),
    CONSTRAINT upload_intents_upload_id_library_id_key UNIQUE (upload_id, library_id)
);
COMMENT ON TABLE carlina.upload_intents IS 'Browser upload intent and repair ledger. A receiving row may follow a storage or catalog ambiguity; replay with the actor-scoped key reuses the durable catalog idempotency effect.';
COMMENT ON COLUMN carlina.upload_intents.destination_id IS 'Opaque browser destination identity, never a storage key, provider path, or credential reference.';
COMMENT ON COLUMN carlina.upload_intents.relative_child IS 'Canonical root-relative future destination child; managed-original intake currently accepts only root.';
COMMENT ON COLUMN carlina.upload_intents.spool_token IS 'Opaque server-side 256-bit upload-spool token; it is not a filesystem path and is never serialized to the browser.';
COMMENT ON COLUMN carlina.upload_intents.remote_upload_id IS 'Opaque caller-owned high-entropy Nextcloud resumable-upload collection identity; never a URL.';
COMMENT ON COLUMN carlina.upload_intents.remote_final_path IS 'Canonical DAV path relative to the authenticated Files root; no DAV origin or credential is persisted.';
CREATE INDEX upload_intents_actor_created ON carlina.upload_intents (actor_user_id, created_at DESC, upload_id DESC);
-- Who has added a photo.
CREATE INDEX upload_intents_asset ON carlina.upload_intents (asset_id) WHERE (asset_id IS NOT NULL);
CREATE INDEX upload_intents_job ON carlina.upload_intents (job_id);
CREATE INDEX upload_intents_left_parts ON carlina.upload_intents (updated_at)
    WHERE ((destination_kind = 'local_folder'::text)
        AND (spool_token IS NOT NULL)
        AND (state = ANY (ARRAY['failed'::text, 'conflict'::text])));
CREATE INDEX upload_intents_library_state_updated ON carlina.upload_intents (library_id, state, updated_at DESC, upload_id DESC);
CREATE UNIQUE INDEX upload_intents_materialization_unique ON carlina.upload_intents (materialization_id)
    WHERE (materialization_id IS NOT NULL);
CREATE INDEX upload_intents_nextcloud_resume ON carlina.upload_intents (source_binding_id, state, updated_at, upload_id)
    WHERE ((destination_kind = 'nextcloud_dav'::text) AND (remote_outcome = 'pending'::text));
CREATE UNIQUE INDEX upload_intents_spool_token_unique ON carlina.upload_intents (spool_token)
    WHERE (spool_token IS NOT NULL);

CREATE TRIGGER upload_intents_log AFTER UPDATE OF remote_outcome, asset_id ON carlina.upload_intents
    FOR EACH ROW
    WHEN ((((new.asset_id IS NOT NULL) AND (old.asset_id IS NULL))
        OR ((new.remote_outcome = 'verified'::text) AND (old.remote_outcome <> 'verified'::text))))
    EXECUTE FUNCTION carlina.log_upload_of_a_program();

CREATE TABLE carlina.user_tag_revisions (
    user_tag_revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    observed_revision_id uuid CONSTRAINT user_tag_revisions_revision_id_not_null NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    taxonomy_version_id uuid NOT NULL,
    taxonomy_generation bigint NOT NULL,
    supersedes_revision_id uuid,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT user_tag_revisions_generation_positive CHECK ((generation > 0)),
    CONSTRAINT user_tag_revisions_request_format CHECK (((request_id = btrim(request_id))
        AND ((length(request_id) >= 1) AND (length(request_id) <= 128)))),
    CONSTRAINT user_tag_revisions_generation_unique UNIQUE (asset_id, generation),
    CONSTRAINT user_tag_revisions_identity_unique UNIQUE (user_tag_revision_id, asset_id, library_id),
    CONSTRAINT user_tag_revisions_pkey PRIMARY KEY (user_tag_revision_id)
);
COMMENT ON TABLE carlina.user_tag_revisions IS 'Append-only exact-current-revision user tag snapshots; no source path, raw metadata, or private evidence is retained here.';

CREATE CONSTRAINT TRIGGER user_tag_revisions_complete AFTER INSERT ON carlina.user_tag_revisions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_user_tag_revision_snapshot();
CREATE TRIGGER user_tag_revisions_immutable BEFORE DELETE OR UPDATE ON carlina.user_tag_revisions
    FOR EACH ROW
    EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();
CREATE CONSTRAINT TRIGGER user_tag_revisions_state_link AFTER INSERT ON carlina.user_tag_revisions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION carlina.validate_user_tag_revision_state_link();

CREATE TABLE carlina.users (
    user_id uuid DEFAULT gen_random_uuid() NOT NULL,
    username text,
    display_name text NOT NULL,
    email text,
    state text DEFAULT 'active'::text NOT NULL,
    system_role text DEFAULT 'user'::text NOT NULL,
    auth_revision bigint DEFAULT 1 NOT NULL,
    created_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamptz DEFAULT clock_timestamp() NOT NULL,
    disabled_at timestamptz,
    -- Whether this person may connect programs. Administrators always may.
    programs boolean DEFAULT false NOT NULL,
    CONSTRAINT users_auth_revision_positive CHECK ((auth_revision > 0)),
    CONSTRAINT users_disabled_shape CHECK ((((state = 'active'::text) AND (disabled_at IS NULL))
        OR ((state = 'disabled'::text) AND (disabled_at IS NOT NULL)))),
    CONSTRAINT users_display_name_format CHECK (((display_name = btrim(display_name))
        AND ((length(display_name) >= 1) AND (length(display_name) <= 200)))),
    CONSTRAINT users_email_format CHECK (((email IS NULL)
        OR ((email = lower(btrim(email)))
            AND ((length(email) >= 3) AND (length(email) <= 320))
            AND (email ~~ '%_@_%._%'::text)))),
    CONSTRAINT users_state_value CHECK ((state = ANY (ARRAY['active'::text, 'disabled'::text]))),
    CONSTRAINT users_system_role_value CHECK ((system_role = ANY (ARRAY['user'::text, 'admin'::text]))),
    CONSTRAINT users_username_format CHECK (((username IS NULL)
        OR ((username = lower(btrim(username))) AND (username ~ '^[a-z0-9][a-z0-9._-]{2,63}$'::text)))),
    CONSTRAINT users_pkey PRIMARY KEY (user_id)
);
COMMENT ON TABLE carlina.users IS 'Stable provider-neutral Carlina principals and global lifecycle state';
CREATE INDEX users_state_created ON carlina.users (state, created_at, user_id);
CREATE UNIQUE INDEX users_username_unique ON carlina.users (username) WHERE (username IS NOT NULL);

-- What people and models say about photos, as lists and pages read it.
-- Every tag of the present taxonomies with the tags above it. counts_as is the tag itself, or the
-- one that it is a part of. Then own_name has the name that it had before.
CREATE VIEW carlina.active_tags AS
 WITH RECURSIVE tag AS (
         SELECT node.library_id,
            node.taxonomy_version_id,
            node.node_id,
            node.label,
            stable.node_key AS facet,
            ARRAY[]::uuid[] AS ancestors,
            node.deprecated,
            node.description,
            node.node_id AS counts_as,
            NULL::text AS own_name
           FROM ((carlina.taxonomy_states state
             JOIN carlina.taxonomy_version_nodes node ON (((node.taxonomy_version_id = state.active_taxonomy_version_id) AND (node.library_id = state.library_id))))
             JOIN carlina.taxonomy_stable_nodes stable ON (((stable.node_id = node.node_id) AND (stable.library_id = node.library_id))))
          WHERE (node.parent_node_id IS NULL)
        UNION ALL
         SELECT node.library_id,
            node.taxonomy_version_id,
            node.node_id,
                CASE
                    WHEN node.merged THEN parent.label
                    ELSE node.label
                END AS label,
            parent.facet,
            (parent.ancestors || parent.node_id),
            node.deprecated,
            node.description,
                CASE
                    WHEN node.merged THEN parent.counts_as
                    ELSE node.node_id
                END AS node_id,
                CASE
                    WHEN node.merged THEN node.label
                    ELSE NULL::text
                END AS "case"
           FROM (tag parent
             JOIN carlina.taxonomy_version_nodes node ON (((node.taxonomy_version_id = parent.taxonomy_version_id) AND (node.parent_node_id = parent.node_id))))
        )
 SELECT library_id,
    node_id,
    label,
    facet,
    ancestors,
    deprecated,
    description,
    counts_as,
    own_name
   FROM tag;

-- The details, as models call them, in which people have the last word.
CREATE VIEW carlina.corrected_details AS
 SELECT photo_corrections.asset_id,
    said.detail
   FROM (carlina.photo_corrections
     CROSS JOIN LATERAL ( VALUES ('caption'::text,photo_corrections.caption), ('text'::text,photo_corrections.text), ('landmarks'::text,photo_corrections.landmarks)) said(detail, value))
  WHERE (said.value IS NOT NULL);

-- The details that a photo has. What a person has said never gets old, also if they said that there
-- is nothing.
CREATE VIEW carlina.known_details AS
 SELECT photo_descriptions.asset_id,
    photo_descriptions.revision_id,
    photo_descriptions.detail,
    photo_descriptions.made_at
   FROM carlina.photo_descriptions
  WHERE photo_descriptions.shown
UNION ALL
 SELECT corrected.asset_id,
    asset.current_revision_id AS revision_id,
    corrected.detail,
    'infinity'::timestamp with time zone AS made_at
   FROM (carlina.corrected_details corrected
     JOIN carlina.assets asset USING (asset_id));

-- The stars in the file count until a person rates the photo for the library, or takes its rating
-- away. No stars are no rating.
CREATE VIEW carlina.photo_file_ratings AS
 SELECT asset.asset_id,
    asset.library_id,
    details.rating
   FROM (carlina.photo_details details
     JOIN carlina.assets asset ON ((asset.current_revision_id = details.revision_id)))
  WHERE (details.rating <> 0);

-- What photo_tags has to say, worked out from its sources. A tag of a person counts before the same
-- tag of an AI service, and a tag that a person has removed from the photo does not count, nor what
-- is below it. A person who says what kind of picture it is has the last word on that. Keywords are
-- tags too. Those of the present version of the file count.
CREATE VIEW carlina.photo_tags_now AS
 SELECT DISTINCT ON (asset_id, tag_id) asset_id,
    tag_id,
    origin
   FROM ( SELECT state.asset_id,
            member.node_id AS tag_id,
            'person'::text AS origin,
            1 AS rank
           FROM (carlina.user_tag_states state
             JOIN carlina.user_tag_revision_members member ON ((member.user_tag_revision_id = state.active_user_tag_revision_id)))
        UNION ALL
         SELECT asset.asset_id,
            tag.node_id,
            'ai'::text,
            2
           FROM ((carlina.assets asset
             JOIN carlina.photo_descriptions seen ON (((seen.asset_id = asset.asset_id) AND (seen.revision_id = asset.current_revision_id) AND (seen.detail = 'tags'::text) AND seen.shown)))
             JOIN carlina.active_tags tag ON (((tag.library_id = asset.library_id) AND (tag.node_id = ANY (seen.tag_ids)))))
          WHERE ((NOT (EXISTS ( SELECT
                   FROM carlina.photo_corrections correction
                  WHERE ((correction.asset_id = asset.asset_id) AND (correction.hidden_tags && (tag.ancestors || tag.node_id)))))) AND (NOT ((tag.facet = 'media'::text) AND (EXISTS ( SELECT
                   FROM ((carlina.user_tag_states state
                     JOIN carlina.user_tag_revision_members member ON ((member.user_tag_revision_id = state.active_user_tag_revision_id)))
                     JOIN carlina.active_tags chosen ON (((chosen.library_id = state.library_id) AND (chosen.node_id = member.node_id))))
                  WHERE ((state.asset_id = asset.asset_id) AND (chosen.facet = 'media'::text)))))))
        UNION ALL
         SELECT asset.asset_id,
            given.keyword_id,
            'file'::text,
            3
           FROM (carlina.assets asset
             JOIN carlina.revision_keywords given ON ((given.revision_id = asset.current_revision_id)))
          WHERE (NOT (EXISTS ( SELECT
                   FROM carlina.photo_corrections correction
                  WHERE ((correction.asset_id = asset.asset_id) AND (given.keyword_id = ANY (correction.hidden_tags))))))) source
  ORDER BY asset_id, tag_id, rank;

-- Which rows belong to which. They are here at the end, because some tables point at each other.
ALTER TABLE carlina.album_photos
    ADD CONSTRAINT album_photos_album_id_fkey FOREIGN KEY (album_id)
        REFERENCES carlina.albums(album_id) ON DELETE CASCADE,
    ADD CONSTRAINT album_photos_asset_id_fkey FOREIGN KEY (asset_id)
        REFERENCES carlina.assets(asset_id) ON DELETE CASCADE;

ALTER TABLE carlina.albums
    ADD CONSTRAINT albums_cover_in_album FOREIGN KEY (album_id, cover_id)
        REFERENCES carlina.album_photos(album_id, asset_id) ON DELETE SET NULL (cover_id),
    ADD CONSTRAINT albums_created_by_fkey FOREIGN KEY (created_by) REFERENCES carlina.users(user_id),
    ADD CONSTRAINT albums_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.asset_lifecycle_events
    ADD CONSTRAINT asset_lifecycle_events_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_lifecycle_events_intent_fk FOREIGN KEY (mutation_id, asset_id, library_id)
        REFERENCES carlina.source_mutation_intents(mutation_id, asset_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT asset_lifecycle_events_revision_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id) ON DELETE RESTRICT;

ALTER TABLE carlina.asset_location_authority_revisions
    ADD CONSTRAINT asset_location_authority_revisions_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT asset_location_authority_revisions_created_by_session_id_fkey FOREIGN KEY (created_by_session_id)
        REFERENCES carlina.sessions(session_id),
    ADD CONSTRAINT asset_location_authority_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT asset_location_authority_revisions_observed_asset_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id),
    ADD CONSTRAINT asset_location_authority_revisions_observed_library_fk FOREIGN KEY (observed_revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id),
    ADD CONSTRAINT asset_location_authority_revisions_predecessor_fk FOREIGN KEY (supersedes_authority_revision_id, asset_id, library_id)
        REFERENCES carlina.asset_location_authority_revisions(authority_revision_id, asset_id, library_id);

ALTER TABLE carlina.asset_location_authority_states
    ADD CONSTRAINT asset_location_authority_states_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT asset_location_authority_states_head_fk FOREIGN KEY (head_authority_revision_id, asset_id, library_id)
        REFERENCES carlina.asset_location_authority_revisions(authority_revision_id, asset_id, library_id);

ALTER TABLE carlina.asset_locations
    ADD CONSTRAINT asset_locations_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT asset_locations_asset_revision_fk FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id),
    ADD CONSTRAINT asset_locations_place_id_fkey FOREIGN KEY (place_id) REFERENCES carlina.places(place_id),
    ADD CONSTRAINT asset_locations_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id);

ALTER TABLE carlina.asset_preference_revisions
    ADD CONSTRAINT asset_preference_revisions_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_preference_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_preference_revisions_observed_revision_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id),
    ADD CONSTRAINT asset_preference_revisions_scope_user_fk FOREIGN KEY (scope_user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_preference_revisions_session_actor_fk FOREIGN KEY (created_by_session_id, created_by_user_id)
        REFERENCES carlina.sessions(session_id, user_id),
    ADD CONSTRAINT asset_preference_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, library_id, scope_kind, scope_user_id)
        REFERENCES carlina.asset_preference_revisions(asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.asset_preference_states
    ADD CONSTRAINT asset_preference_states_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_preference_states_head_fk FOREIGN KEY (head_asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id)
        REFERENCES carlina.asset_preference_revisions(asset_preference_revision_id, asset_id, library_id, scope_kind, scope_user_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT asset_preference_states_scope_user_fk FOREIGN KEY (scope_user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.asset_retention_hold_revisions
    ADD CONSTRAINT asset_retention_hold_actor_fk FOREIGN KEY (created_by_session_id, created_by_user_id)
        REFERENCES carlina.sessions(session_id, user_id),
    ADD CONSTRAINT asset_retention_hold_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_retention_hold_revision_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id) ON DELETE RESTRICT,
    ADD CONSTRAINT asset_retention_hold_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT asset_retention_hold_supersedes_fk FOREIGN KEY (supersedes_hold_revision_id, asset_id, library_id)
        REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id, asset_id, library_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.asset_retention_hold_states
    ADD CONSTRAINT asset_retention_hold_state_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT asset_retention_hold_state_head_fk FOREIGN KEY (head_hold_revision_id, asset_id, library_id)
        REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id, asset_id, library_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.asset_revision_location_facts
    ADD CONSTRAINT asset_revision_location_facts_revision_asset_fk FOREIGN KEY (revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id),
    ADD CONSTRAINT asset_revision_location_facts_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id);

ALTER TABLE carlina.asset_revisions
    ADD CONSTRAINT asset_revisions_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT asset_revisions_blob_library_fk FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id),
    ADD CONSTRAINT asset_revisions_inspection_job_id_fkey FOREIGN KEY (inspection_job_id)
        REFERENCES carlina.jobs(job_id);

ALTER TABLE carlina.assets
    ADD CONSTRAINT assets_current_revision_fk FOREIGN KEY (asset_id, current_revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT assets_library_id_fkey FOREIGN KEY (library_id) REFERENCES carlina.libraries(library_id),
    ADD CONSTRAINT assets_lifecycle_mutation_fk FOREIGN KEY (lifecycle_mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT assets_lifecycle_purge_fk FOREIGN KEY (lifecycle_purge_id)
        REFERENCES carlina.managed_purge_intents(purge_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.audit_events
    ADD CONSTRAINT audit_events_actor_session_id_fkey FOREIGN KEY (actor_session_id)
        REFERENCES carlina.sessions(session_id) ON DELETE SET NULL,
    ADD CONSTRAINT audit_events_actor_user_id_fkey FOREIGN KEY (actor_user_id)
        REFERENCES carlina.users(user_id) ON DELETE SET NULL,
    ADD CONSTRAINT audit_events_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE SET NULL;

ALTER TABLE carlina.blobs
    ADD CONSTRAINT blobs_library_id_fkey FOREIGN KEY (library_id) REFERENCES carlina.libraries(library_id),
    ADD CONSTRAINT blobs_store_id_fkey FOREIGN KEY (store_id) REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.capture_date_correction_revisions
    ADD CONSTRAINT capture_date_correction_revisions_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT capture_date_correction_revisions_created_by_session_id_fkey FOREIGN KEY (created_by_session_id)
        REFERENCES carlina.sessions(session_id),
    ADD CONSTRAINT capture_date_correction_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT capture_date_correction_revisions_observed_asset_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id),
    ADD CONSTRAINT capture_date_correction_revisions_observed_revision_fk FOREIGN KEY (observed_revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id),
    ADD CONSTRAINT capture_date_correction_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions(correction_revision_id, asset_id, library_id);

ALTER TABLE carlina.capture_date_correction_states
    ADD CONSTRAINT capture_date_correction_states_active_fk FOREIGN KEY (active_correction_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions(correction_revision_id, asset_id, library_id),
    ADD CONSTRAINT capture_date_correction_states_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT capture_date_correction_states_head_fk FOREIGN KEY (head_correction_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions(correction_revision_id, asset_id, library_id);

ALTER TABLE carlina.change_listeners
    ADD CONSTRAINT change_listeners_connector_account_id_fkey FOREIGN KEY (connector_account_id)
        REFERENCES carlina.connector_accounts(connector_account_id) ON DELETE CASCADE,
    ADD CONSTRAINT change_listeners_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.change_log
    ADD CONSTRAINT change_log_session_id_fkey FOREIGN KEY (session_id)
        REFERENCES carlina.programs(session_id) ON DELETE CASCADE,
    ADD CONSTRAINT change_log_session_id_user_id_fkey FOREIGN KEY (session_id, user_id)
        REFERENCES carlina.sessions(session_id, user_id),
    ADD CONSTRAINT change_log_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.change_log_undo
    ADD CONSTRAINT change_log_undo_change_id_fkey FOREIGN KEY (change_id)
        REFERENCES carlina.change_log(change_id) ON DELETE CASCADE;

ALTER TABLE carlina.connector_accounts
    ADD CONSTRAINT connector_accounts_external_identity_owner FOREIGN KEY (external_identity_id, user_id)
        REFERENCES carlina.external_identities(identity_id, user_id),
    ADD CONSTRAINT connector_accounts_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.connector_credentials
    ADD CONSTRAINT connector_credentials_connector_account_id_fkey FOREIGN KEY (connector_account_id)
        REFERENCES carlina.connector_accounts(connector_account_id) ON DELETE CASCADE;

ALTER TABLE carlina.consents
    ADD CONSTRAINT consents_given_by_fkey FOREIGN KEY (given_by) REFERENCES carlina.users(user_id),
    ADD CONSTRAINT consents_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT consents_provider_id_fkey FOREIGN KEY (provider_id)
        REFERENCES carlina.embedding_provider_profiles(provider_id) ON DELETE CASCADE,
    ADD CONSTRAINT consents_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.deep_zoom_eviction_blobs
    ADD CONSTRAINT deep_zoom_eviction_blobs_eviction_id_fkey FOREIGN KEY (eviction_id)
        REFERENCES carlina.deep_zoom_evictions(eviction_id) ON DELETE CASCADE,
    ADD CONSTRAINT deep_zoom_eviction_blobs_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id);

ALTER TABLE carlina.deep_zoom_evictions
    ADD CONSTRAINT deep_zoom_evictions_job_id_fkey FOREIGN KEY (job_id) REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT deep_zoom_evictions_pyramid_fk FOREIGN KEY (pyramid_id, revision_id, asset_id, library_id)
        REFERENCES carlina.deep_zoom_pyramids(pyramid_id, revision_id, asset_id, library_id);

ALTER TABLE carlina.deep_zoom_pyramids
    ADD CONSTRAINT deep_zoom_pyramids_job_id_fkey FOREIGN KEY (job_id) REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT deep_zoom_pyramids_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id),
    ADD CONSTRAINT deep_zoom_pyramids_revision_asset_fk FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id),
    ADD CONSTRAINT deep_zoom_pyramids_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id),
    ADD CONSTRAINT deep_zoom_pyramids_source_blob_library_fk FOREIGN KEY (source_blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id);

ALTER TABLE carlina.deep_zoom_tiles
    ADD CONSTRAINT deep_zoom_tiles_blob_library_fk FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id),
    ADD CONSTRAINT deep_zoom_tiles_pyramid_fk FOREIGN KEY (pyramid_id, revision_id, asset_id, library_id)
        REFERENCES carlina.deep_zoom_pyramids(pyramid_id, revision_id, asset_id, library_id) ON DELETE CASCADE;

ALTER TABLE carlina.embedding_spaces
    ADD CONSTRAINT embedding_spaces_provider_id_fkey FOREIGN KEY (provider_id)
        REFERENCES carlina.embedding_provider_profiles(provider_id);

ALTER TABLE carlina.exemplars
    ADD CONSTRAINT exemplars_face_id_fkey FOREIGN KEY (face_id)
        REFERENCES carlina.person_faces(face_id) ON DELETE CASCADE,
    ADD CONSTRAINT exemplars_person_id_fkey FOREIGN KEY (person_id)
        REFERENCES carlina.people(person_id) ON DELETE CASCADE;

ALTER TABLE carlina.external_identities
    ADD CONSTRAINT external_identities_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.face_searches
    ADD CONSTRAINT face_searches_asset_id_library_id_fkey FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT face_searches_asset_id_revision_id_fkey FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id);

ALTER TABLE carlina.face_vectors
    ADD CONSTRAINT face_vectors_face_id_fkey FOREIGN KEY (face_id)
        REFERENCES carlina.faces(face_id) ON DELETE CASCADE;

ALTER TABLE carlina.faces
    ADD CONSTRAINT faces_revision_id_fkey FOREIGN KEY (revision_id)
        REFERENCES carlina.asset_revisions(revision_id),
    ADD CONSTRAINT faces_store_id_fkey FOREIGN KEY (store_id) REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.faces_taken_away
    ADD CONSTRAINT faces_taken_away_face_id_fkey FOREIGN KEY (face_id)
        REFERENCES carlina.faces(face_id) ON DELETE CASCADE,
    ADD CONSTRAINT faces_taken_away_person_id_fkey FOREIGN KEY (person_id)
        REFERENCES carlina.people(person_id) ON DELETE CASCADE;

ALTER TABLE carlina.file_keywords
    ADD CONSTRAINT file_keywords_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.file_moves
    ADD CONSTRAINT file_moves_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.installation
    ADD CONSTRAINT installation_next_search_space_id_fkey FOREIGN KEY (next_search_space_id)
        REFERENCES carlina.embedding_spaces(space_id),
    ADD CONSTRAINT installation_search_space_id_fkey FOREIGN KEY (search_space_id)
        REFERENCES carlina.embedding_spaces(space_id);

ALTER TABLE carlina.job_attempts
    ADD CONSTRAINT job_attempts_job_id_fkey FOREIGN KEY (job_id)
        REFERENCES carlina.jobs(job_id) ON DELETE CASCADE;

ALTER TABLE carlina.libraries
    ADD CONSTRAINT libraries_original_store_id_fkey FOREIGN KEY (original_store_id)
        REFERENCES carlina.stores(store_id),
    ADD CONSTRAINT libraries_preview_store_id_fkey FOREIGN KEY (preview_store_id)
        REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.library_memberships
    ADD CONSTRAINT library_memberships_created_by_fkey FOREIGN KEY (created_by)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT library_memberships_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT library_memberships_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.library_search
    ADD CONSTRAINT library_search_changed_by_fkey FOREIGN KEY (changed_by) REFERENCES carlina.users(user_id),
    ADD CONSTRAINT library_search_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.listed_photos
    ADD CONSTRAINT listed_photos_asset_id_fkey FOREIGN KEY (asset_id)
        REFERENCES carlina.assets(asset_id) ON DELETE CASCADE,
    ADD CONSTRAINT listed_photos_folder_id_fkey FOREIGN KEY (folder_id)
        REFERENCES carlina.source_folders(folder_id) ON DELETE SET NULL;

ALTER TABLE carlina.local_credentials
    ADD CONSTRAINT local_credentials_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.managed_ingests
    ADD CONSTRAINT managed_ingests_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT managed_ingests_blob_library_fk FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id),
    ADD CONSTRAINT managed_ingests_job_id_fkey FOREIGN KEY (job_id) REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT managed_ingests_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id),
    ADD CONSTRAINT managed_ingests_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id);

ALTER TABLE carlina.managed_purge_confirmations
    ADD CONSTRAINT managed_purge_confirmations_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_confirmations_revision_fk FOREIGN KEY (revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_confirmations_session_fk FOREIGN KEY (session_id, user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_confirmations_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT;

ALTER TABLE carlina.managed_purge_events
    ADD CONSTRAINT managed_purge_events_purge_id_fkey FOREIGN KEY (purge_id)
        REFERENCES carlina.managed_purge_intents(purge_id) ON DELETE RESTRICT;

ALTER TABLE carlina.managed_purge_intents
    ADD CONSTRAINT managed_purge_intents_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_intents_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_intents_revision_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_intents_session_fk FOREIGN KEY (created_by_session_id, created_by_user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE RESTRICT;

ALTER TABLE carlina.managed_purge_plan_items
    ADD CONSTRAINT managed_purge_plan_items_blob_fk FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_plan_items_intent_fk FOREIGN KEY (purge_id)
        REFERENCES carlina.managed_purge_intents(purge_id) ON DELETE RESTRICT,
    ADD CONSTRAINT managed_purge_plan_items_store_fk FOREIGN KEY (store_id)
        REFERENCES carlina.stores(store_id) ON DELETE RESTRICT;

ALTER TABLE carlina.nextcloud_login_flows
    ADD CONSTRAINT nextcloud_login_flows_initiated_by_session_fkey FOREIGN KEY (initiated_by_session)
        REFERENCES carlina.sessions(session_id) ON DELETE SET NULL;

ALTER TABLE carlina.nextcloud_mutation_credential_holds
    ADD CONSTRAINT nextcloud_mutation_credential_holds_credential_id_fkey FOREIGN KEY (credential_id)
        REFERENCES carlina.connector_credentials(credential_id) ON DELETE RESTRICT,
    ADD CONSTRAINT nextcloud_mutation_credential_holds_mutation_id_fkey FOREIGN KEY (mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE;

ALTER TABLE carlina.nextcloud_mutation_remote_evidence
    ADD CONSTRAINT nextcloud_mutation_remote_evidence_mutation_id_fkey FOREIGN KEY (mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE;

ALTER TABLE carlina.nextcloud_mutation_remote_states
    ADD CONSTRAINT nextcloud_mutation_remote_states_mutation_id_fkey FOREIGN KEY (mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE;

ALTER TABLE carlina.nextcloud_mutation_targets
    ADD CONSTRAINT nextcloud_mutation_targets_credential_id_fkey FOREIGN KEY (credential_id)
        REFERENCES carlina.connector_credentials(credential_id) ON DELETE RESTRICT,
    ADD CONSTRAINT nextcloud_mutation_targets_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT nextcloud_mutation_targets_mutation_id_fkey FOREIGN KEY (mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE,
    ADD CONSTRAINT nextcloud_mutation_targets_restore_from_mutation_id_fkey FOREIGN KEY (restore_from_mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE RESTRICT,
    ADD CONSTRAINT nextcloud_mutation_targets_source_fk FOREIGN KEY (source_object_id, source_binding_id, library_id)
        REFERENCES carlina.source_objects(source_object_id, source_binding_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT nextcloud_mutation_targets_source_grant_fk FOREIGN KEY (source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_grants(source_grant_id, connector_account_id, library_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.people
    ADD CONSTRAINT people_cover_id_fkey FOREIGN KEY (cover_id)
        REFERENCES carlina.faces(face_id) ON DELETE SET NULL,
    ADD CONSTRAINT people_library_id_fkey FOREIGN KEY (library_id) REFERENCES carlina.libraries(library_id);

ALTER TABLE carlina.people_joined
    ADD CONSTRAINT people_joined_person_id_fkey FOREIGN KEY (person_id)
        REFERENCES carlina.people(person_id) ON DELETE CASCADE;

ALTER TABLE carlina.people_pairs
    ADD CONSTRAINT people_pairs_one_fkey FOREIGN KEY (one)
        REFERENCES carlina.people(person_id) ON DELETE CASCADE,
    ADD CONSTRAINT people_pairs_other_fkey FOREIGN KEY (other)
        REFERENCES carlina.people(person_id) ON DELETE CASCADE;

ALTER TABLE carlina.people_steps
    ADD CONSTRAINT people_steps_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id),
    ADD CONSTRAINT people_steps_user_id_fkey FOREIGN KEY (user_id) REFERENCES carlina.users(user_id);

ALTER TABLE carlina.person_faces
    ADD CONSTRAINT person_faces_face_id_fkey FOREIGN KEY (face_id)
        REFERENCES carlina.faces(face_id) ON DELETE CASCADE,
    ADD CONSTRAINT person_faces_person_id_fkey FOREIGN KEY (person_id) REFERENCES carlina.people(person_id);

ALTER TABLE carlina.photo_corrections
    ADD CONSTRAINT photo_corrections_asset_id_fkey FOREIGN KEY (asset_id)
        REFERENCES carlina.assets(asset_id) ON DELETE CASCADE,
    ADD CONSTRAINT photo_corrections_changed_by_fkey FOREIGN KEY (changed_by)
        REFERENCES carlina.users(user_id);

ALTER TABLE carlina.photo_descriptions
    ADD CONSTRAINT photo_descriptions_asset_id_revision_id_fkey FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id) ON DELETE CASCADE,
    ADD CONSTRAINT photo_descriptions_entry_id_fkey FOREIGN KEY (entry_id)
        REFERENCES carlina.queue_entries(entry_id);

ALTER TABLE carlina.photo_details
    ADD CONSTRAINT photo_details_revision_id_library_id_fkey FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id);

ALTER TABLE carlina.photo_tags
    ADD CONSTRAINT photo_tags_asset_id_fkey FOREIGN KEY (asset_id)
        REFERENCES carlina.assets(asset_id) ON DELETE CASCADE;

ALTER TABLE carlina.photo_vectors
    ADD CONSTRAINT photo_vectors_revision_id_fkey FOREIGN KEY (revision_id)
        REFERENCES carlina.asset_revisions(revision_id) ON DELETE CASCADE,
    ADD CONSTRAINT photo_vectors_space_id_fkey FOREIGN KEY (space_id)
        REFERENCES carlina.embedding_spaces(space_id) ON DELETE CASCADE;

ALTER TABLE carlina.places
    ADD CONSTRAINT places_region_id_fkey FOREIGN KEY (region_id) REFERENCES carlina.places(place_id);

ALTER TABLE carlina.preview_files_to_delete
    ADD CONSTRAINT preview_files_to_delete_store_id_fkey FOREIGN KEY (store_id)
        REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.previews
    ADD CONSTRAINT previews_asset_id_library_id_fkey FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT previews_asset_id_revision_id_fkey FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id),
    ADD CONSTRAINT previews_store_id_fkey FOREIGN KEY (store_id) REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.programs
    ADD CONSTRAINT programs_session_id_fkey FOREIGN KEY (session_id)
        REFERENCES carlina.sessions(session_id) ON DELETE CASCADE;

ALTER TABLE carlina.queue_entries
    ADD CONSTRAINT queue_entries_user_id_fkey FOREIGN KEY (user_id) REFERENCES carlina.users(user_id);

ALTER TABLE carlina.queue_photos
    ADD CONSTRAINT queue_photos_asset_id_fkey FOREIGN KEY (asset_id)
        REFERENCES carlina.assets(asset_id) ON DELETE CASCADE,
    ADD CONSTRAINT queue_photos_entry_id_fkey FOREIGN KEY (entry_id)
        REFERENCES carlina.queue_entries(entry_id) ON DELETE CASCADE,
    ADD CONSTRAINT queue_photos_session_id_fkey FOREIGN KEY (session_id)
        REFERENCES carlina.sessions(session_id) ON DELETE SET NULL;

ALTER TABLE carlina.retention_library_policy_revisions
    ADD CONSTRAINT retention_library_policy_actor_fk FOREIGN KEY (created_by_session_id, created_by_user_id)
        REFERENCES carlina.sessions(session_id, user_id),
    ADD CONSTRAINT retention_library_policy_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT retention_library_policy_revisions_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT retention_library_policy_supersedes_fk FOREIGN KEY (supersedes_policy_revision_id, library_id)
        REFERENCES carlina.retention_library_policy_revisions(policy_revision_id, library_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.retention_library_policy_states
    ADD CONSTRAINT retention_library_policy_state_head_fk FOREIGN KEY (head_policy_revision_id, library_id)
        REFERENCES carlina.retention_library_policy_revisions(policy_revision_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT retention_library_policy_states_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.retention_projection_events
    ADD CONSTRAINT retention_projection_event_hold_fk FOREIGN KEY (hold_revision_id, asset_id, library_id)
        REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id, asset_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT retention_projection_event_policy_fk FOREIGN KEY (policy_revision_id, library_id)
        REFERENCES carlina.retention_library_policy_revisions(policy_revision_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT retention_projection_events_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.revision_keywords
    ADD CONSTRAINT revision_keywords_library_id_keyword_id_fkey FOREIGN KEY (library_id, keyword_id)
        REFERENCES carlina.file_keywords(library_id, keyword_id),
    ADD CONSTRAINT revision_keywords_revision_id_library_id_fkey FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id);

ALTER TABLE carlina.sessions
    ADD CONSTRAINT sessions_user_id_fkey FOREIGN KEY (user_id)
        REFERENCES carlina.users(user_id) ON DELETE CASCADE;

ALTER TABLE carlina.settings
    ADD CONSTRAINT settings_updated_by_fkey FOREIGN KEY (updated_by)
        REFERENCES carlina.users(user_id) ON DELETE SET NULL;

ALTER TABLE carlina.source_assets
    ADD CONSTRAINT source_assets_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_assets_dav_source_identity_fk FOREIGN KEY (source_object_id, source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_objects(source_object_id, source_grant_id, connector_account_id, library_id) ON DELETE CASCADE DEFERRABLE,
    ADD CONSTRAINT source_assets_source_binding_identity_fk FOREIGN KEY (source_object_id, source_binding_id, library_id)
        REFERENCES carlina.source_objects(source_object_id, source_binding_id, library_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_bindings
    ADD CONSTRAINT source_bindings_active_policy_binding_fk FOREIGN KEY (active_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT source_bindings_active_selection_fk FOREIGN KEY (source_binding_id, selection_generation, active_policy_id)
        REFERENCES carlina.source_selection_activations(source_binding_id, generation, new_policy_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT source_bindings_created_by_fkey FOREIGN KEY (created_by)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT source_bindings_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_bindings_nextcloud_source_grant_id_fkey FOREIGN KEY (nextcloud_source_grant_id)
        REFERENCES carlina.source_grants(source_grant_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_folders
    ADD CONSTRAINT source_folders_parent_id_source_binding_id_fkey FOREIGN KEY (parent_id, source_binding_id)
        REFERENCES carlina.source_folders(folder_id, source_binding_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_folders_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_grants
    ADD CONSTRAINT source_grants_connector_account_id_fkey FOREIGN KEY (connector_account_id)
        REFERENCES carlina.connector_accounts(connector_account_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_grants_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_input_budgets
    ADD CONSTRAINT source_input_budgets_store_id_fkey FOREIGN KEY (store_id)
        REFERENCES carlina.stores(store_id);

ALTER TABLE carlina.source_input_holds
    ADD CONSTRAINT source_input_holds_input_id_fkey FOREIGN KEY (input_id)
        REFERENCES carlina.source_input_reservations(input_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_input_holds_job_id_fkey FOREIGN KEY (job_id) REFERENCES carlina.jobs(job_id);

ALTER TABLE carlina.source_input_reservations
    ADD CONSTRAINT source_input_reservations_producer_job_id_fkey FOREIGN KEY (producer_job_id)
        REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT source_input_reservations_store_id_fkey FOREIGN KEY (store_id)
        REFERENCES carlina.source_input_budgets(store_id);

ALTER TABLE carlina.source_materializations
    ADD CONSTRAINT source_materializations_asset_revision_fk FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions(asset_id, revision_id),
    ADD CONSTRAINT source_materializations_cache_blob_fk FOREIGN KEY (cache_blob_id, library_id)
        REFERENCES carlina.blobs(blob_id, library_id),
    ADD CONSTRAINT source_materializations_inspection_job_id_fkey FOREIGN KEY (inspection_job_id)
        REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT source_materializations_materialization_job_id_fkey FOREIGN KEY (materialization_job_id)
        REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT source_materializations_revision_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id),
    ADD CONSTRAINT source_materializations_source_asset_fk FOREIGN KEY (source_object_id, asset_id, library_id)
        REFERENCES carlina.source_assets(source_object_id, asset_id, library_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_mutation_intents
    ADD CONSTRAINT source_mutation_intents_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_mutation_intents_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT source_mutation_intents_revision_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id) ON DELETE RESTRICT,
    ADD CONSTRAINT source_mutation_intents_session_actor_fk FOREIGN KEY (created_by_session_id, created_by_user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE RESTRICT;

ALTER TABLE carlina.source_objects
    ADD CONSTRAINT source_objects_binding_library_fk FOREIGN KEY (source_binding_id, library_id)
        REFERENCES carlina.source_bindings(source_binding_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_objects_connector_account_id_fkey FOREIGN KEY (connector_account_id)
        REFERENCES carlina.connector_accounts(connector_account_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_objects_dav_grant_identity_fk FOREIGN KEY (source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_grants(source_grant_id, connector_account_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_objects_folder_id_fkey FOREIGN KEY (folder_id)
        REFERENCES carlina.source_folders(folder_id) ON DELETE SET NULL,
    ADD CONSTRAINT source_objects_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_objects_mutation_intent_fk FOREIGN KEY (mutation_id)
        REFERENCES carlina.source_mutation_intents(mutation_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT source_objects_source_grant_id_fkey FOREIGN KEY (source_grant_id)
        REFERENCES carlina.source_grants(source_grant_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_processing_bindings
    ADD CONSTRAINT source_processing_bindings_activated_by_fkey FOREIGN KEY (activated_by)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT source_processing_bindings_active_policy_id_source_binding_fkey FOREIGN KEY (active_policy_id, source_binding_id, purpose)
        REFERENCES carlina.source_processing_policies(policy_id, source_binding_id, purpose),
    ADD CONSTRAINT source_processing_bindings_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_processing_policies
    ADD CONSTRAINT source_processing_policies_created_by_fkey FOREIGN KEY (created_by)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT source_processing_policies_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_revision_inputs
    ADD CONSTRAINT source_revision_inputs_acquisition_job_id_fkey FOREIGN KEY (acquisition_job_id)
        REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT source_revision_inputs_input_id_fkey FOREIGN KEY (input_id)
        REFERENCES carlina.source_input_reservations(input_id) ON DELETE SET NULL,
    ADD CONSTRAINT source_revision_inputs_materialization_revision_library_fk FOREIGN KEY (materialization_id, revision_id, library_id)
        REFERENCES carlina.source_materializations(materialization_id, revision_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_revision_inputs_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_selection_activation_work
    ADD CONSTRAINT source_selection_activation_w_previous_policy_id_source_bi_fkey FOREIGN KEY (previous_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id),
    ADD CONSTRAINT source_selection_activation_wo_policy_id_source_binding_id_fkey FOREIGN KEY (policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id),
    ADD CONSTRAINT source_selection_activation_work_actor_user_id_fkey FOREIGN KEY (actor_user_id)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT source_selection_activation_work_job_id_fkey FOREIGN KEY (job_id)
        REFERENCES carlina.jobs(job_id),
    ADD CONSTRAINT source_selection_activation_work_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_selection_activations
    ADD CONSTRAINT source_selection_activations_activated_by_fkey FOREIGN KEY (activated_by)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT source_selection_activations_new_policy_fk FOREIGN KEY (new_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_selection_activations_previous_policy_fk FOREIGN KEY (previous_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_selection_activations_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_selection_decisions
    ADD CONSTRAINT source_selection_decisions_policy_binding_fk FOREIGN KEY (policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_selection_decisions_source_object_id_fkey FOREIGN KEY (source_object_id)
        REFERENCES carlina.source_objects(source_object_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_selection_decisions_winning_rule_fk FOREIGN KEY (policy_id, winning_rule_ordinal)
        REFERENCES carlina.source_selection_rules(policy_id, ordinal);

ALTER TABLE carlina.source_selection_policies
    ADD CONSTRAINT source_selection_policies_created_by_fkey FOREIGN KEY (created_by)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT source_selection_policies_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.source_selection_rules
    ADD CONSTRAINT source_selection_rules_policy_binding_fk FOREIGN KEY (policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies(policy_id, source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.tag_decisions
    ADD CONSTRAINT tag_decisions_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT tag_decisions_library_id_tag_id_fkey FOREIGN KEY (library_id, tag_id)
        REFERENCES carlina.taxonomy_stable_nodes(library_id, node_id) ON DELETE CASCADE;

ALTER TABLE carlina.taxonomy_stable_nodes
    ADD CONSTRAINT taxonomy_stable_nodes_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.taxonomy_states
    ADD CONSTRAINT taxonomy_states_active_fk FOREIGN KEY (active_taxonomy_version_id, library_id)
        REFERENCES carlina.taxonomy_versions(taxonomy_version_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT taxonomy_states_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.taxonomy_version_nodes
    ADD CONSTRAINT taxonomy_version_nodes_stable_fk FOREIGN KEY (library_id, node_id)
        REFERENCES carlina.taxonomy_stable_nodes(library_id, node_id) ON DELETE CASCADE,
    ADD CONSTRAINT taxonomy_version_nodes_version_fk FOREIGN KEY (taxonomy_version_id, library_id)
        REFERENCES carlina.taxonomy_versions(taxonomy_version_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.taxonomy_versions
    ADD CONSTRAINT taxonomy_versions_created_by_session_id_fkey FOREIGN KEY (created_by_session_id)
        REFERENCES carlina.sessions(session_id),
    ADD CONSTRAINT taxonomy_versions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT taxonomy_versions_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT taxonomy_versions_predecessor_fk FOREIGN KEY (predecessor_version_id, library_id)
        REFERENCES carlina.taxonomy_versions(taxonomy_version_id, library_id),
    ADD CONSTRAINT taxonomy_versions_restores_fk FOREIGN KEY (restores_version_id, library_id)
        REFERENCES carlina.taxonomy_versions(taxonomy_version_id, library_id);

ALTER TABLE carlina.trash_library_projection_states
    ADD CONSTRAINT trash_library_projection_states_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE;

ALTER TABLE carlina.unheard_changes
    ADD CONSTRAINT unheard_changes_listener_id_fkey FOREIGN KEY (listener_id)
        REFERENCES carlina.change_listeners(listener_id) ON DELETE CASCADE,
    ADD CONSTRAINT unheard_changes_source_binding_id_fkey FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE;

ALTER TABLE carlina.upload_intents
    ADD CONSTRAINT upload_intents_actor_session_fk FOREIGN KEY (actor_session_id, actor_user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_actor_user_id_fkey FOREIGN KEY (actor_user_id)
        REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_asset_library_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_job_id_fkey FOREIGN KEY (job_id)
        REFERENCES carlina.jobs(job_id) ON DELETE SET NULL,
    ADD CONSTRAINT upload_intents_library_id_fkey FOREIGN KEY (library_id)
        REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    ADD CONSTRAINT upload_intents_materialization_source_identity_fk FOREIGN KEY (materialization_id, source_object_id, source_binding_id, library_id)
        REFERENCES carlina.source_materializations(materialization_id, source_object_id, source_binding_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_source_binding_library_fk FOREIGN KEY (source_binding_id, library_id)
        REFERENCES carlina.source_bindings(source_binding_id, library_id) ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_source_object_binding_library_fk FOREIGN KEY (source_object_id, source_binding_id, library_id)
        REFERENCES carlina.source_objects(source_object_id, source_binding_id, library_id) ON DELETE RESTRICT;

ALTER TABLE carlina.user_tag_revision_members
    ADD CONSTRAINT user_tag_revision_members_node_fk FOREIGN KEY (library_id, node_id)
        REFERENCES carlina.taxonomy_stable_nodes(library_id, node_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_tag_revision_members_revision_fk FOREIGN KEY (user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions(user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.user_tag_revisions
    ADD CONSTRAINT user_tag_revisions_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT user_tag_revisions_created_by_session_id_fkey FOREIGN KEY (created_by_session_id)
        REFERENCES carlina.sessions(session_id),
    ADD CONSTRAINT user_tag_revisions_created_by_user_id_fkey FOREIGN KEY (created_by_user_id)
        REFERENCES carlina.users(user_id),
    ADD CONSTRAINT user_tag_revisions_revision_asset_fk FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions(revision_id, asset_id),
    ADD CONSTRAINT user_tag_revisions_revision_library_fk FOREIGN KEY (observed_revision_id, library_id)
        REFERENCES carlina.asset_revisions(revision_id, library_id),
    ADD CONSTRAINT user_tag_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions(user_tag_revision_id, asset_id, library_id),
    ADD CONSTRAINT user_tag_revisions_taxonomy_fk FOREIGN KEY (taxonomy_version_id, library_id)
        REFERENCES carlina.taxonomy_versions(taxonomy_version_id, library_id) ON DELETE CASCADE;

ALTER TABLE carlina.user_tag_states
    ADD CONSTRAINT user_tag_states_active_fk FOREIGN KEY (active_user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions(user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_tag_states_asset_fk FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets(asset_id, library_id),
    ADD CONSTRAINT user_tag_states_head_fk FOREIGN KEY (head_user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions(user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE;

-- What a new gallery begins with.
INSERT INTO carlina.installation (singleton) VALUES (TRUE);

-- If the worker of such a job stops, another one cannot just begin again. The code for the job
-- first takes back what was half done.
INSERT INTO carlina.domain_recovered_job_kinds (queue, kind) VALUES
    ('media', 'media.inspect'),
    ('source', 'source.mutation'),
    ('source', 'source.purge');
