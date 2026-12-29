-- An administrator can let the gallery change a folder on this server: upload into it,
-- and move photos to the trash and back. The kind of such a source stays
-- local_readonly, because it is what all of them are until somebody decides otherwise.
ALTER TABLE carlina.source_bindings
    ADD COLUMN may_change boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT source_bindings_may_change CHECK (NOT may_change OR kind = 'local_readonly');

-- Nextcloud has a trash of its own. In a folder on this server, the gallery moves the
-- file to a place in a hidden folder: trash_path, while the photo is in the trash.
-- moving_to is written before a file moves and forgotten when it is certain where it
-- is, so that a worker that begins after a crash knows where to look.
ALTER TABLE carlina.source_objects
    ADD COLUMN trash_path text,
    ADD COLUMN moving_to text,
    ADD CONSTRAINT source_objects_trash_path CHECK (
        trash_path IS NULL OR source_grant_id IS NULL AND mutation_state IN ('trashed', 'restore_pending')),
    ADD CONSTRAINT source_objects_moving_to CHECK (
        moving_to IS NULL OR source_grant_id IS NULL AND mutation_state IN ('trash_pending', 'restore_pending'));

-- A place belongs to one photo in all sources with the same folder. Many network drives
-- and memory cards take a.jpg and A.jpg for the same name.
CREATE INDEX source_objects_in_trash ON carlina.source_objects (lower(normalize(trash_path))) WHERE trash_path IS NOT NULL;
CREATE INDEX source_objects_moving ON carlina.source_objects (lower(normalize(moving_to))) WHERE moving_to IS NOT NULL;

-- Whatever a scan finds, the gallery keeps what it knows of a file in the trash or on
-- its way. Only the ETag of a file in a trash on this server can change: after the
-- folder was copied to a new disk, the check of the trash stores the new one.
CREATE OR REPLACE FUNCTION carlina.preserve_pending_nextcloud_mutation_object() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.mutation_state <> 'active' AND NEW.mutation_generation = OLD.mutation_generation
        AND NEW.mutation_state = OLD.mutation_state AND NEW.mutation_id IS NOT DISTINCT FROM OLD.mutation_id THEN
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

ALTER TABLE carlina.source_mutation_intents
    DROP CONSTRAINT source_mutation_intents_target_kind,
    ADD CONSTRAINT source_mutation_intents_target_kind CHECK (target_kind IN ('managed_original', 'nextcloud_dav', 'local_folder'));

ALTER TABLE carlina.asset_lifecycle_events
    DROP CONSTRAINT asset_lifecycle_events_failure_code,
    ADD CONSTRAINT asset_lifecycle_events_failure_code CHECK (failure_code IN (
        'source.authority_lost', 'source.execution_failed', 'source.cancelled',
        'source.refused', 'source.busy', 'source.no_trash', 'source.outcome_unknown',
        'source.changed', 'source.away', 'source.read_only', 'source.not_permitted', 'source.disk_full', 'source.drive_unsuitable'));

-- A file on this server changes its state one step at a time, and only for a move of
-- its photo. When a photo is deleted for good, its file gives up its identity.
CREATE FUNCTION carlina.validate_local_file_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.mutation_generation <> OLD.mutation_generation + 1 OR NOT EXISTS (
        SELECT FROM carlina.source_assets AS shown
        JOIN carlina.assets AS photo ON photo.asset_id = shown.asset_id
        JOIN carlina.source_mutation_intents AS move ON move.asset_id = shown.asset_id
        WHERE shown.source_object_id = NEW.source_object_id AND move.mutation_id = NEW.mutation_id AND move.target_kind = 'local_folder'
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

DROP TRIGGER source_objects_nextcloud_mutation_transition ON carlina.source_objects;
CREATE TRIGGER source_objects_nextcloud_mutation_transition
BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects FOR EACH ROW
WHEN (new.source_grant_id IS NOT NULL AND NOT (old.mutation_state = 'trashed' AND new.mutation_state = 'active'))
EXECUTE FUNCTION carlina.validate_nextcloud_mutation_object_transition();
CREATE TRIGGER source_objects_local_transition
BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects FOR EACH ROW
WHEN (new.source_grant_id IS NULL AND NOT (old.mutation_state = 'trashed' AND new.mutation_state = 'active'))
EXECUTE FUNCTION carlina.validate_local_file_transition();

-- A scan also finds photos on this server that somebody has taken out of the trash by
-- hand. Between such a move and now, somebody can have tried to delete the photo for
-- good, so that the numbers of the photo and of its file are not those of the move.
CREATE OR REPLACE FUNCTION carlina.validate_found_nextcloud_photo() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE OR REPLACE FUNCTION carlina.validate_source_mutation_asset_transition()
RETURNS trigger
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
