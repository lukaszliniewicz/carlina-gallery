-- A scan compares one folder with what is known of it and writes the
-- differences. The table of the folders is also its list of what is left to do,
-- so that it goes on where it was interrupted. There is no job for it, and no
-- record of every scan.
CREATE TABLE carlina.source_folders (
    folder_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    -- Only the chosen folder has none.
    parent_id uuid,
    external_id text NOT NULL CHECK (length(external_id) BETWEEN 1 AND 1024),
    path text NOT NULL CHECK (length(path) BETWEEN 1 AND 4096 AND path LIKE '/%'),
    -- The ETag that Nextcloud last reported, and the one at which the content was
    -- last compared. The folder has to be listed again while they differ.
    etag text NOT NULL DEFAULT '',
    listed_etag text,
    -- When the folder was last left for the next scan.
    tried_at timestamptz,
    -- Since when it is not where it was. A later scan has to confirm that.
    absent_since timestamptz,
    external_storage boolean NOT NULL DEFAULT FALSE,
    -- What the gallery leaves out here: per reason the number and some names.
    skipped jsonb NOT NULL DEFAULT '[]',
    UNIQUE (source_binding_id, external_id),
    UNIQUE (folder_id, source_binding_id),
    FOREIGN KEY (parent_id, source_binding_id)
        REFERENCES carlina.source_folders (folder_id, source_binding_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX source_folders_chosen ON carlina.source_folders (source_binding_id) WHERE parent_id IS NULL;
CREATE INDEX source_folders_parent ON carlina.source_folders (parent_id);
CREATE INDEX source_folders_path ON carlina.source_folders (source_binding_id, path);
CREATE INDEX source_folders_to_list ON carlina.source_folders (source_binding_id, path)
    WHERE listed_etag IS DISTINCT FROM etag;
CREATE INDEX source_folders_absent ON carlina.source_folders (source_binding_id) WHERE absent_since IS NOT NULL;

ALTER TABLE carlina.source_bindings RENAME COLUMN next_reconcile_at TO next_scan_at;
ALTER TABLE carlina.source_bindings
    DROP COLUMN reconcile_generation, DROP COLUMN reconcile_job_id,
    ADD COLUMN scan_started_at timestamptz,
    ADD COLUMN scan_finished_at timestamptz,
    -- When a scan last began to list every folder. Empty asks for it.
    ADD COLUMN full_check_at timestamptz,
    -- Only while a scan runs.
    ADD COLUMN folders_left integer CHECK (folders_left >= 0),
    ADD COLUMN unavailable_since timestamptz,
    ADD COLUMN unavailable_reason text,
    ADD CONSTRAINT source_bindings_unavailable_shape
        CHECK (num_nulls(unavailable_since, unavailable_reason) IN (0, 2)),
    ADD CONSTRAINT source_bindings_unavailable_reason_format
        CHECK (unavailable_reason ~ '^[a-z][a-z_]{0,39}$');
ALTER TABLE carlina.source_grants
    DROP COLUMN next_reconcile_at, DROP COLUMN reconcile_generation, DROP COLUMN reconcile_job_id;

-- Files only. Folders have a table of their own now, and the next scan fills it.
DELETE FROM carlina.source_objects WHERE is_collection;
DROP INDEX carlina.source_objects_library_active, carlina.source_objects_to_import,
    carlina.source_objects_active_path, carlina.source_objects_active_binding_path;
ALTER TABLE carlina.source_objects
    DROP COLUMN seen_scan_id, DROP COLUMN is_collection,
    -- Nobody has ever used these.
    DROP COLUMN owner_id, DROP COLUMN mount_type, DROP COLUMN encrypted,
    ADD COLUMN folder_id uuid REFERENCES carlina.source_folders (folder_id) ON DELETE SET NULL,
    ADD COLUMN absent_since timestamptz;
CREATE INDEX source_objects_library_active ON carlina.source_objects (library_id, updated_at DESC, source_object_id)
    WHERE state = 'active';
CREATE INDEX source_objects_to_import
    ON carlina.source_objects (source_binding_id, modified_at DESC NULLS LAST, source_object_id)
    WHERE state = 'active' AND mutation_state = 'active'
      AND handled_version IS DISTINCT FROM version AND failed_etag IS DISTINCT FROM COALESCE(etag, '');
CREATE INDEX source_objects_folder ON carlina.source_objects (folder_id);
-- Not unique, because two files can swap their names.
CREATE INDEX source_objects_path ON carlina.source_objects (source_binding_id, path);
-- Files that a scan did not find where they were, or whose folder is gone.
CREATE INDEX source_objects_unplaced ON carlina.source_objects (source_binding_id)
    WHERE state = 'active' AND mutation_state = 'active' AND (absent_since IS NOT NULL OR folder_id IS NULL);

DROP TABLE carlina.source_scans;
DROP FUNCTION carlina.populate_source_scan_selection_snapshot(), carlina.reject_source_scan_connector_witness_mutation();
UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running' AND job.kind = 'source.reconcile';
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE state IN ('queued', 'waiting', 'running') AND kind = 'source.reconcile';

CREATE OR REPLACE FUNCTION carlina.provision_nextcloud_source_selection_binding() RETURNS trigger LANGUAGE plpgsql AS $$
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
        authority_revision, runtime_available
    ) VALUES (
        NEW.source_grant_id, NEW.library_id, 'nextcloud_dav', NEW.source_grant_id,
        carlina.canonical_nextcloud_root_reference(NEW.root_path), NEW.state,
        default_policy_id, 1, NEW.created_at, NEW.created_at, NEW.updated_at,
        owner_user_id, 'nextcloud-dav-grant', NEW.grant_revision, TRUE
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

-- Files on the server keep their names too, also those with a tab or a backslash.
CREATE OR REPLACE FUNCTION carlina.enforce_source_object_provider_shape() RETURNS trigger LANGUAGE plpgsql AS $$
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

-- As before, without the columns that are gone.
CREATE OR REPLACE FUNCTION carlina.preserve_pending_nextcloud_mutation_object() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.mutation_state <> 'active' AND NEW.mutation_generation = OLD.mutation_generation
        AND NEW.mutation_state = OLD.mutation_state AND NEW.mutation_id IS NOT DISTINCT FROM OLD.mutation_id THEN
        NEW.external_id := OLD.external_id; NEW.identity_kind := OLD.identity_kind;
        NEW.path := OLD.path; NEW.name := OLD.name;
        NEW.media_type := OLD.media_type; NEW.etag := OLD.etag; NEW.content_length := OLD.content_length;
        NEW.modified_at := OLD.modified_at; NEW.permissions := OLD.permissions;
        NEW.state := OLD.state; NEW.missing_at := OLD.missing_at;
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE FUNCTION carlina.validate_retention_projection_event() RETURNS trigger LANGUAGE plpgsql AS $$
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
