-- Phase 2B: Nextcloud DAV mutations use the immutable source-mutation command
-- ledger introduced in schema 43.  Source paths, ETags, DAV hrefs and file IDs
-- are intentionally private database facts; no browser projection reads them.

ALTER TABLE carlina.source_mutation_intents
    DROP CONSTRAINT source_mutation_intents_target_kind,
    ADD CONSTRAINT source_mutation_intents_target_kind
      CHECK(target_kind IN ('managed_original','nextcloud_dav'));

-- A restored object can retain the same DAV tuple while receiving a new name
-- or Last-Modified witness.  One immutable materialization record per tuple
-- would make that truthful successor collide with historical cache state. The
-- replacement identity below includes the complete source observation, while
-- request callers use it for deterministic exact replay.
ALTER TABLE carlina.source_materializations
    DROP CONSTRAINT source_materializations_source_object_id_source_etag_source_key;

-- A materialization is pinned to the complete immutable source observation,
-- not merely the DAV ETag/length/media tuple.  A provider can retain those
-- values while changing the source name or Last-Modified witness, so preserve
-- those facts beside the materialization and make them part of its identity.
ALTER TABLE carlina.source_materializations
    ADD COLUMN source_name text,
    ADD COLUMN source_modified_at timestamptz;

-- Cached rows inherit the immutable revision witness.  Requested/failed rows
-- without a revision use the current source-object observation that existed
-- when this migration ran; this is deterministic and leaves historical
-- revision facts untouched.
UPDATE carlina.source_materializations AS materialization
SET source_name = CASE
        WHEN materialization.revision_id IS NOT NULL THEN
          (SELECT revision.source_filename
           FROM carlina.asset_revisions AS revision
           WHERE revision.revision_id = materialization.revision_id
             AND revision.asset_id = materialization.asset_id
             AND revision.library_id = materialization.library_id)
        ELSE object.name
      END,
    source_modified_at = CASE
        WHEN materialization.revision_id IS NOT NULL THEN
          (SELECT revision.source_modified_at
           FROM carlina.asset_revisions AS revision
           WHERE revision.revision_id = materialization.revision_id
             AND revision.asset_id = materialization.asset_id
             AND revision.library_id = materialization.library_id)
        ELSE object.modified_at
      END
FROM carlina.source_objects AS object
WHERE object.source_object_id = materialization.source_object_id
  AND object.library_id = materialization.library_id;

ALTER TABLE carlina.source_materializations
    ALTER COLUMN source_name SET NOT NULL,
    ADD CONSTRAINT source_materializations_source_name CHECK (
        source_name = btrim(source_name)
        AND length(source_name) BETWEEN 1 AND 1024
    ),
    ADD CONSTRAINT source_materializations_source_observation_unique
      UNIQUE NULLS NOT DISTINCT (
        source_object_id, source_etag, source_byte_length, source_media_type,
        source_name, source_modified_at
      );

CREATE INDEX source_materializations_source_observation_lookup
    ON carlina.source_materializations (
        source_object_id, source_etag, source_byte_length, source_media_type,
        source_name, source_modified_at, created_at DESC, materialization_id DESC
    );

-- The source object gets its own fenced mutation head.  `state` remains the
-- discovery state; mutation_state prevents discovery/materialization code from
-- treating a pending or trashed remote object as normally publishable.
ALTER TABLE carlina.source_objects
    ADD COLUMN mutation_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN mutation_state text NOT NULL DEFAULT 'active',
    ADD COLUMN mutation_id uuid,
    ADD CONSTRAINT source_objects_mutation_generation_nonnegative CHECK(mutation_generation >= 0),
    ADD CONSTRAINT source_objects_mutation_state CHECK(mutation_state IN ('active','trash_pending','trashed','restore_pending'));

ALTER TABLE carlina.source_objects
    ADD CONSTRAINT source_objects_mutation_intent_fk
      FOREIGN KEY(mutation_id) REFERENCES carlina.source_mutation_intents(mutation_id)
      DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE carlina.nextcloud_mutation_targets (
    mutation_id uuid PRIMARY KEY REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    source_binding_id uuid NOT NULL,
    source_grant_id uuid NOT NULL,
    connector_account_id uuid NOT NULL,
    credential_id uuid NOT NULL REFERENCES carlina.connector_credentials(credential_id) ON DELETE RESTRICT,
    source_object_id uuid NOT NULL,
    restore_from_mutation_id uuid REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE RESTRICT,
    source_attachment_generation bigint NOT NULL,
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
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_mutation_targets_source_fk
      FOREIGN KEY(source_object_id,source_binding_id,library_id) REFERENCES carlina.source_objects(source_object_id,source_binding_id,library_id)
      DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT nextcloud_mutation_targets_source_grant_fk
      FOREIGN KEY(source_grant_id,connector_account_id,library_id) REFERENCES carlina.source_grants(source_grant_id,connector_account_id,library_id)
      DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT nextcloud_mutation_targets_attachment_generation_nonnegative CHECK(source_attachment_generation > 0),
    CONSTRAINT nextcloud_mutation_targets_binding_revision_positive CHECK(binding_authority_revision > 0 AND grant_revision > 0 AND selection_generation > 0),
    CONSTRAINT nextcloud_mutation_targets_file_id CHECK(file_id=btrim(file_id) AND length(file_id) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_targets_private_path CHECK(source_path=btrim(source_path) AND length(source_path) BETWEEN 1 AND 4096 AND source_path LIKE '/%'),
    CONSTRAINT nextcloud_mutation_targets_name CHECK(source_name=btrim(source_name) AND length(source_name) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_targets_etag CHECK(length(source_etag) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_targets_length CHECK(source_byte_length >= 0),
    CONSTRAINT nextcloud_mutation_targets_media_type CHECK(source_media_type=lower(source_media_type) AND source_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'),
    CONSTRAINT nextcloud_mutation_targets_permissions CHECK(source_permissions=btrim(source_permissions) AND length(source_permissions) BETWEEN 1 AND 256 AND position('D' in upper(source_permissions))>0),
    CONSTRAINT nextcloud_mutation_targets_digest CHECK(selection_digest ~ '^[0-9a-f]{64}$')
);

CREATE TABLE carlina.nextcloud_mutation_credential_holds (
    mutation_id uuid PRIMARY KEY REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE,
    credential_id uuid NOT NULL REFERENCES carlina.connector_credentials(credential_id) ON DELETE RESTRICT,
    released_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_mutation_credential_holds_unique UNIQUE(mutation_id,credential_id)
);

-- PostgreSQL CHECK constraints cannot contain subqueries. Keep the library
-- fact on the target explicitly, then enforce it with a deferred trigger.

CREATE TABLE carlina.nextcloud_mutation_remote_states (
    mutation_id uuid PRIMARY KEY REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE,
    state text NOT NULL DEFAULT 'not_sent',
    request_started_at timestamptz,
    request_started_job_id uuid,
    request_started_attempt integer,
    request_started_lease_token uuid,
    verified_at timestamptz,
    not_applied_at timestamptz,
    reconcile_required_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    generation bigint NOT NULL DEFAULT 0,
    CONSTRAINT nextcloud_mutation_remote_state_value CHECK(state IN ('not_sent','request_started','verified','not_applied','reconcile_required')),
    CONSTRAINT nextcloud_mutation_remote_generation_nonnegative CHECK(generation >= 0),
    CONSTRAINT nextcloud_mutation_remote_shape CHECK(
      (state='not_sent' AND request_started_at IS NULL AND request_started_job_id IS NULL AND request_started_attempt IS NULL AND request_started_lease_token IS NULL AND verified_at IS NULL AND not_applied_at IS NULL AND reconcile_required_at IS NULL) OR
      (state='request_started' AND request_started_at IS NOT NULL AND request_started_job_id IS NOT NULL AND request_started_attempt IS NOT NULL AND request_started_lease_token IS NOT NULL AND verified_at IS NULL AND not_applied_at IS NULL AND reconcile_required_at IS NULL) OR
      (state='verified' AND request_started_at IS NOT NULL AND request_started_job_id IS NOT NULL AND request_started_attempt IS NOT NULL AND request_started_lease_token IS NOT NULL AND verified_at IS NOT NULL AND not_applied_at IS NULL AND reconcile_required_at IS NULL) OR
      (state='not_applied' AND request_started_at IS NOT NULL AND request_started_job_id IS NOT NULL AND request_started_attempt IS NOT NULL AND request_started_lease_token IS NOT NULL AND verified_at IS NULL AND not_applied_at IS NOT NULL AND reconcile_required_at IS NULL) OR
      (state='reconcile_required' AND request_started_at IS NOT NULL AND request_started_job_id IS NOT NULL AND request_started_attempt IS NOT NULL AND request_started_lease_token IS NOT NULL AND verified_at IS NULL AND not_applied_at IS NULL AND reconcile_required_at IS NOT NULL)
    )
);

CREATE TABLE carlina.nextcloud_mutation_remote_evidence (
    evidence_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    mutation_id uuid NOT NULL REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE CASCADE,
    evidence_kind text NOT NULL,
    remote_file_id text NOT NULL,
    private_href text NOT NULL,
    observed_path text NOT NULL,
    observed_name text NOT NULL,
    observed_etag text NOT NULL,
    observed_byte_length bigint NOT NULL,
    observed_media_type text NOT NULL,
    observed_modified_at timestamptz,
    observed_permissions text NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_mutation_remote_evidence_kind CHECK(evidence_kind IN ('trashbin_verified','restore_verified','source_present_verified','trash_present_verified')),
    CONSTRAINT nextcloud_mutation_remote_evidence_file_id CHECK(remote_file_id=btrim(remote_file_id) AND length(remote_file_id) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_remote_evidence_href CHECK(private_href=btrim(private_href) AND length(private_href) BETWEEN 1 AND 8192 AND private_href LIKE '/%'),
    CONSTRAINT nextcloud_mutation_remote_evidence_path CHECK(observed_path=btrim(observed_path) AND length(observed_path) BETWEEN 1 AND 4096 AND observed_path LIKE '/%'),
    CONSTRAINT nextcloud_mutation_remote_evidence_name CHECK(observed_name=btrim(observed_name) AND length(observed_name) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_remote_evidence_etag CHECK(length(observed_etag) BETWEEN 1 AND 1024),
    CONSTRAINT nextcloud_mutation_remote_evidence_length CHECK(observed_byte_length >= 0),
    CONSTRAINT nextcloud_mutation_remote_evidence_media_type CHECK(observed_media_type=lower(observed_media_type) AND observed_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'),
    CONSTRAINT nextcloud_mutation_remote_evidence_permissions CHECK(observed_permissions=btrim(observed_permissions) AND length(observed_permissions) BETWEEN 1 AND 256),
    UNIQUE(mutation_id,evidence_kind)
);

CREATE INDEX nextcloud_mutation_targets_object ON carlina.nextcloud_mutation_targets(source_object_id, mutation_id);
CREATE INDEX nextcloud_mutation_remote_evidence_mutation ON carlina.nextcloud_mutation_remote_evidence(mutation_id,evidence_kind);
CREATE INDEX nextcloud_mutation_credential_holds_unreleased_credential
    ON carlina.nextcloud_mutation_credential_holds(credential_id)
    WHERE released_at IS NULL;

CREATE FUNCTION carlina.reject_nextcloud_mutation_private_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.source_mutation_intents i ON i.asset_id=a.asset_id AND i.library_id=a.library_id WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'nextcloud mutation target and evidence history are immutable' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER nextcloud_mutation_targets_immutable BEFORE UPDATE OR DELETE ON carlina.nextcloud_mutation_targets FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_mutation_private_history();
CREATE TRIGGER nextcloud_mutation_remote_evidence_immutable BEFORE UPDATE OR DELETE ON carlina.nextcloud_mutation_remote_evidence FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_mutation_private_history();

-- A credential hold is a private cleanup obligation, not mutable state.  The
-- only permitted mutation is the terminal NULL->timestamp release; parent
-- intent cascade remains the single cleanup delete path.
CREATE FUNCTION carlina.reject_nextcloud_mutation_credential_hold_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    IF pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'nextcloud mutation credential hold is immutable except parent cascade' USING ERRCODE='55000';
  END IF;
  IF OLD.mutation_id=NEW.mutation_id AND OLD.credential_id=NEW.credential_id AND OLD.released_at IS NULL AND NEW.released_at IS NOT NULL AND NEW.created_at=OLD.created_at THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'nextcloud mutation credential hold may only be terminally released' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER nextcloud_mutation_credential_holds_immutable BEFORE UPDATE OR DELETE ON carlina.nextcloud_mutation_credential_holds FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_mutation_credential_hold_rewrite();

CREATE FUNCTION carlina.validate_nextcloud_mutation_target() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE CONSTRAINT TRIGGER nextcloud_mutation_targets_valid AFTER INSERT ON carlina.nextcloud_mutation_targets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_target();

CREATE FUNCTION carlina.validate_nextcloud_mutation_credential_hold() RETURNS trigger LANGUAGE plpgsql AS $$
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
      AND rs.state IN ('verified','not_applied','not_sent') AND j.state IN ('succeeded','dead','cancelled')
  ) THEN RAISE EXCEPTION 'nextcloud credential hold release requires exact terminal lifecycle and job' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER nextcloud_mutation_credential_holds_valid AFTER INSERT OR UPDATE OF released_at ON carlina.nextcloud_mutation_credential_holds DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_credential_hold();

CREATE FUNCTION carlina.validate_nextcloud_mutation_target_head() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE CONSTRAINT TRIGGER nextcloud_mutation_targets_head AFTER INSERT ON carlina.nextcloud_mutation_targets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_target_head();

CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.state<>'not_sent' OR NEW.generation<>0 OR NEW.request_started_at IS NOT NULL OR NEW.request_started_job_id IS NOT NULL OR NEW.request_started_attempt IS NOT NULL OR NEW.request_started_lease_token IS NOT NULL OR NEW.verified_at IS NOT NULL OR NEW.not_applied_at IS NOT NULL OR NEW.reconcile_required_at IS NOT NULL THEN
      RAISE EXCEPTION 'nextcloud mutation remote state must initialize not_sent' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.mutation_id<>OLD.mutation_id OR NEW.generation<>OLD.generation+1 THEN RAISE EXCEPTION 'nextcloud remote state requires one CAS generation step' USING ERRCODE='23514'; END IF;
  IF OLD.state='not_sent' AND NEW.state='request_started' AND NEW.request_started_at IS NOT NULL AND NEW.request_started_job_id IS NOT NULL AND NEW.request_started_attempt IS NOT NULL AND NEW.request_started_lease_token IS NOT NULL AND NEW.verified_at IS NULL AND NEW.not_applied_at IS NULL AND NEW.reconcile_required_at IS NULL AND EXISTS(SELECT 1 FROM carlina.jobs j JOIN carlina.job_attempts a ON a.job_id=j.job_id AND a.attempt_number=NEW.request_started_attempt AND a.lease_token=NEW.request_started_lease_token AND a.status='running' WHERE j.job_id=NEW.request_started_job_id AND j.queue='source' AND j.kind='source.mutation' AND j.idempotency_key='source.mutation.'||NEW.mutation_id::text AND j.state='running' AND j.lease_token=NEW.request_started_lease_token) THEN RETURN NEW; END IF;
  IF OLD.state IN ('request_started','reconcile_required') AND NEW.state='reconcile_required' AND NEW.request_started_at=OLD.request_started_at AND NEW.request_started_job_id=OLD.request_started_job_id AND NEW.request_started_attempt=OLD.request_started_attempt AND NEW.request_started_lease_token=OLD.request_started_lease_token AND NEW.verified_at IS NULL AND NEW.not_applied_at IS NULL AND NEW.reconcile_required_at IS NOT NULL THEN RETURN NEW; END IF;
  IF OLD.state IN ('request_started','reconcile_required') AND NEW.state='verified' AND NEW.request_started_at=OLD.request_started_at AND NEW.request_started_job_id=OLD.request_started_job_id AND NEW.request_started_attempt=OLD.request_started_attempt AND NEW.request_started_lease_token=OLD.request_started_lease_token AND NEW.verified_at IS NOT NULL AND NEW.not_applied_at IS NULL AND NEW.reconcile_required_at IS NULL THEN RETURN NEW; END IF;
  IF OLD.state IN ('request_started','reconcile_required') AND NEW.state='not_applied' AND NEW.request_started_at=OLD.request_started_at AND NEW.request_started_job_id=OLD.request_started_job_id AND NEW.request_started_attempt=OLD.request_started_attempt AND NEW.request_started_lease_token=OLD.request_started_lease_token AND NEW.verified_at IS NULL AND NEW.not_applied_at IS NOT NULL AND NEW.reconcile_required_at IS NULL THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'nextcloud remote state transition is invalid or rewinds remote truth' USING ERRCODE='23514';
END;
$$;
CREATE TRIGGER nextcloud_mutation_remote_state_transition BEFORE INSERT OR UPDATE ON carlina.nextcloud_mutation_remote_states FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_state();

-- A terminal remote state without its immutable same-transaction evidence is
-- an orphaned assertion of external truth. Keep the reverse edge in addition
-- to the evidence trigger below, so direct state DML cannot wedge a pending
-- asset in verified/not_applied.
CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE expected_kind text;
BEGIN
  IF NEW.state NOT IN ('verified','not_applied') THEN RETURN NULL; END IF;
  SELECT CASE WHEN i.operation='trash' THEN CASE WHEN NEW.state='verified' THEN 'trashbin_verified' ELSE 'source_present_verified' END ELSE CASE WHEN NEW.state='verified' THEN 'restore_verified' ELSE 'trash_present_verified' END END INTO expected_kind FROM carlina.source_mutation_intents i WHERE i.mutation_id=NEW.mutation_id;
  IF expected_kind IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=NEW.mutation_id AND e.evidence_kind=expected_kind AND e.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'nextcloud terminal remote state requires matching same-transaction evidence' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER nextcloud_mutation_remote_publication_valid AFTER INSERT OR UPDATE OF state ON carlina.nextcloud_mutation_remote_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_publication();

CREATE FUNCTION carlina.validate_nextcloud_mutation_request_started() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state<>'request_started' THEN RETURN NULL; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=i.mutation_id JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id JOIN carlina.source_assets sa ON sa.asset_id=i.asset_id AND sa.library_id=i.library_id AND sa.source_object_id=t.source_object_id AND sa.source_binding_id=t.source_binding_id AND sa.source_grant_id=t.source_grant_id AND sa.connector_account_id=t.connector_account_id JOIN carlina.source_objects so ON so.source_object_id=t.source_object_id AND so.source_binding_id=t.source_binding_id AND so.library_id=t.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=t.source_binding_id AND sb.library_id=t.library_id JOIN carlina.source_grants sg ON sg.source_grant_id=t.source_grant_id AND sg.connector_account_id=t.connector_account_id AND sg.library_id=t.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=t.selection_policy_id AND sp.source_binding_id=t.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=t.source_object_id AND sd.source_binding_id=t.source_binding_id AND sd.policy_id=t.selection_policy_id JOIN carlina.connector_credentials c ON c.credential_id=t.credential_id AND c.connector_account_id=t.connector_account_id AND c.secret_kind='app_password' JOIN carlina.nextcloud_mutation_credential_holds h ON h.mutation_id=t.mutation_id AND h.credential_id=t.credential_id AND h.released_at IS NULL WHERE i.mutation_id=NEW.mutation_id AND i.target_kind='nextcloud_dav' AND a.lifecycle_mutation_id=i.mutation_id AND a.lifecycle_generation=i.execution_generation AND a.current_revision_id=i.observed_revision_id AND a.source_attachment_generation=t.source_attachment_generation AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END AND so.mutation_id=i.mutation_id AND so.mutation_generation=i.execution_generation AND so.mutation_state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END AND so.identity_kind='fileid' AND so.external_id='fileid:'||t.file_id AND so.path=t.source_path AND so.name=t.source_name AND so.etag=t.source_etag AND so.content_length=t.source_byte_length AND so.media_type=t.source_media_type AND so.modified_at IS NOT DISTINCT FROM t.source_modified_at AND so.permissions=t.source_permissions AND sb.state='active' AND sb.authority_revision=t.binding_authority_revision AND sb.active_policy_id=t.selection_policy_id AND sb.selection_generation=t.selection_generation AND sp.definition_digest=t.selection_digest AND sd.action='include' AND sg.state='active' AND sg.grant_revision=t.grant_revision AND c.state IN ('active','superseded')) THEN RAISE EXCEPTION 'nextcloud request_started requires exact pending source and authority heads' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER nextcloud_mutation_request_started_valid AFTER INSERT OR UPDATE OF state ON carlina.nextcloud_mutation_remote_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_request_started();

CREATE FUNCTION carlina.reject_nextcloud_mutation_remote_state_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- Parent-intent FK cascade is the only cleanup path. A direct delete could
  -- otherwise erase request_started truth and forge a second not_sent start.
  IF pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_intents i WHERE i.mutation_id=OLD.mutation_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'nextcloud mutation remote state is immutable except parent cascade' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER nextcloud_mutation_remote_states_no_delete BEFORE DELETE ON carlina.nextcloud_mutation_remote_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_mutation_remote_state_delete();

CREATE FUNCTION carlina.validate_nextcloud_mutation_remote_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE CONSTRAINT TRIGGER nextcloud_mutation_remote_evidence_valid AFTER INSERT ON carlina.nextcloud_mutation_remote_evidence DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_remote_evidence();

CREATE FUNCTION carlina.validate_nextcloud_mutation_object_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record; expected_state text; remote_state text;
BEGIN
  IF NEW.mutation_generation<>OLD.mutation_generation+1 THEN RAISE EXCEPTION 'source object mutation must advance exact generation' USING ERRCODE='23514'; END IF;
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.target_kind<>'nextcloud_dav' THEN RAISE EXCEPTION 'source object mutation lacks nextcloud intent' USING ERRCODE='23514'; END IF;
  SELECT state INTO remote_state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=i.mutation_id FOR SHARE;
  expected_state:=CASE
    WHEN NEW.mutation_generation=i.execution_generation THEN CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
    WHEN remote_state='verified' THEN CASE i.operation WHEN 'trash' THEN 'trashed' ELSE 'active' END
    WHEN remote_state IN ('not_sent','not_applied') THEN CASE i.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END
    ELSE NULL END;
  IF NEW.mutation_state<>expected_state OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t WHERE t.mutation_id=i.mutation_id AND t.source_object_id=NEW.source_object_id AND t.source_binding_id=NEW.source_binding_id) THEN RAISE EXCEPTION 'source object mutation transition is unlinked' USING ERRCODE='23514'; END IF;
  IF NEW.mutation_generation=i.execution_generation+1 AND remote_state NOT IN ('verified','not_sent','not_applied') THEN RAISE EXCEPTION 'source object terminal mutation requires verified remote truth or definite no-effect rollback' USING ERRCODE='23514'; END IF;
  IF NEW.mutation_generation=i.execution_generation+1 AND i.operation='restore' AND remote_state='verified' AND NEW.state<>'missing' THEN RAISE EXCEPTION 'restored source object must await fresh root and selection requalification' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER source_objects_nextcloud_mutation_transition BEFORE UPDATE OF mutation_generation,mutation_state,mutation_id ON carlina.source_objects FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_object_transition();

-- A scan may still be holding an old remote listing while a mutation command
-- advances the binding authority. Do not allow its ordinary inventory upsert
-- to revive or replace a pinned object identity. It may update only its own
-- scan bookkeeping; terminal mutation code updates the head explicitly.
CREATE FUNCTION carlina.preserve_pending_nextcloud_mutation_object() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.mutation_state<>'active' AND NEW.mutation_generation=OLD.mutation_generation AND NEW.mutation_state=OLD.mutation_state AND NEW.mutation_id IS NOT DISTINCT FROM OLD.mutation_id THEN
    NEW.external_id:=OLD.external_id; NEW.identity_kind:=OLD.identity_kind; NEW.path:=OLD.path; NEW.name:=OLD.name; NEW.is_collection:=OLD.is_collection; NEW.media_type:=OLD.media_type; NEW.etag:=OLD.etag; NEW.content_length:=OLD.content_length; NEW.modified_at:=OLD.modified_at; NEW.permissions:=OLD.permissions; NEW.owner_id:=OLD.owner_id; NEW.mount_type:=OLD.mount_type; NEW.encrypted:=OLD.encrypted; NEW.state:=OLD.state; NEW.missing_at:=OLD.missing_at;
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER source_objects_preserve_pending_nextcloud_mutation BEFORE UPDATE ON carlina.source_objects FOR EACH ROW EXECUTE FUNCTION carlina.preserve_pending_nextcloud_mutation_object();

CREATE FUNCTION carlina.validate_source_materialization_mutation_fence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state='cached' AND EXISTS(SELECT 1 FROM carlina.source_objects so WHERE so.source_object_id=NEW.source_object_id AND so.source_binding_id=NEW.source_binding_id AND so.library_id=NEW.library_id AND so.mutation_state<>'active') THEN
    RAISE EXCEPTION 'source materialization may not publish while object mutation is pending or trashed' USING ERRCODE='23514';
  END IF;
  IF NEW.state='cached' AND NOT EXISTS(
    SELECT 1
    FROM carlina.source_objects so
    WHERE so.source_object_id=NEW.source_object_id
      AND so.source_binding_id=NEW.source_binding_id
      AND so.library_id=NEW.library_id
      AND so.mutation_state='active'
      AND so.name=NEW.source_name
      AND so.modified_at IS NOT DISTINCT FROM NEW.source_modified_at
  ) THEN
    RAISE EXCEPTION 'source materialization may not publish a stale source observation' USING ERRCODE='23514';
  END IF;
  IF NEW.state='cached' AND NOT EXISTS(
    SELECT 1
    FROM carlina.asset_revisions revision
    WHERE revision.revision_id=NEW.revision_id
      AND revision.asset_id=NEW.asset_id
      AND revision.library_id=NEW.library_id
      AND revision.source_filename=NEW.source_name
      AND revision.source_modified_at IS NOT DISTINCT FROM NEW.source_modified_at
  ) THEN
    RAISE EXCEPTION 'source materialization revision must retain exact source observation' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER source_materializations_mutation_fence BEFORE INSERT OR UPDATE OF state,revision_id,source_etag,source_byte_length,source_media_type,source_name,source_modified_at ON carlina.source_materializations FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_materialization_mutation_fence();

-- Extend the immutable command-publication proof to require the private DAV
-- target and initial remote state in the very same transaction.
CREATE FUNCTION carlina.validate_nextcloud_mutation_intent_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.target_kind='nextcloud_dav' AND (
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t WHERE t.mutation_id=NEW.mutation_id) OR
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states s WHERE s.mutation_id=NEW.mutation_id AND s.state='not_sent' AND s.generation=0) OR
    NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=h.mutation_id AND t.credential_id=h.credential_id WHERE h.mutation_id=NEW.mutation_id AND h.released_at IS NULL)
  ) THEN RAISE EXCEPTION 'nextcloud source mutation requires same-transaction private target and remote state' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER source_mutation_intents_nextcloud_publication AFTER INSERT ON carlina.source_mutation_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_mutation_intent_publication();

-- Schema 44's transition guard intentionally admitted managed originals only.
-- Extend that same guard rather than weakening it: a DAV terminal publication
-- now additionally requires private verified remote evidence and the exact
-- paired source-object head in this transaction.
CREATE OR REPLACE FUNCTION carlina.validate_source_mutation_asset_transition() RETURNS trigger LANGUAGE plpgsql AS $$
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
    IF transition_name='rolled_back' AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_states rs WHERE rs.mutation_id=i.mutation_id AND ((rs.state='not_sent') OR (rs.state='not_applied' AND EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_remote_evidence e WHERE e.mutation_id=i.mutation_id AND e.evidence_kind=CASE i.operation WHEN 'trash' THEN 'source_present_verified' ELSE 'trash_present_verified' END)))) THEN RAISE EXCEPTION 'nextcloud rollback requires definite no-effect remote truth' USING ERRCODE='23514'; END IF;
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

COMMENT ON TABLE carlina.nextcloud_mutation_targets IS 'Immutable private DAV target facts pinned by an audited source-mutation intent.';
COMMENT ON TABLE carlina.nextcloud_mutation_remote_states IS 'CAS-fenced remote request state; request_started is durable before any DAV side effect.';
COMMENT ON TABLE carlina.nextcloud_mutation_remote_evidence IS 'Append-only private DAV Trashbin/restore proof; never a browser projection.';

-- Schema 42's library-preference trigger remains the authority for every
-- historical/generation/asset guard.  The replacement only tightens the
-- source-backed witnesses to schema45's mutation head and full observation;
-- it does not make preference history mutable or introduce a second guard.
CREATE OR REPLACE FUNCTION carlina.validate_library_asset_preference_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE source_kind text;
DECLARE source_locked boolean;
BEGIN
  SELECT sb.kind INTO source_kind FROM carlina.source_assets sa JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE OF sa,sb;
  IF source_kind='nextcloud_dav' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_grant_id=sa.source_grant_id AND so.connector_account_id=sa.connector_account_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.nextcloud_source_grant_id=sg.source_grant_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.users su ON su.user_id=ca.user_id JOIN carlina.library_memberships smem ON smem.library_id=sa.library_id AND smem.user_id=ca.user_id JOIN carlina.connector_credentials cc ON cc.connector_account_id=ca.connector_account_id AND cc.secret_kind='app_password' WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sg.state='active' AND sb.state='active' AND sd.action='include' AND ca.state='active' AND su.state='active' AND smem.state='active' AND cc.state='active' FOR SHARE OF sa,so,sm,sg,sb,sp,sd,ca,su,smem,cc;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF source_kind='local_readonly' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.users su ON su.user_id=sb.created_by JOIN carlina.library_memberships smem ON smem.library_id=sb.library_id AND smem.user_id=sb.created_by WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sb.runtime_available AND sd.action='include' AND su.state='active' AND smem.state='active' AND smem.role IN ('owner','manager','contributor') FOR SHARE OF sa,so,sm,sb,sp,sd,su,smem;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='active' AND a.current_revision_id=NEW.observed_revision_id AND r.state='ready' AND b.state='available' AND b.purpose IN ('original','cache') AND ((NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id) AND b.purpose='original') OR EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=a.current_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sd.action='include')) FOR SHARE OF a,r,b) THEN RAISE EXCEPTION 'library preference publication must observe exact current ready deliverable source-visible revision' USING ERRCODE='23514'; END IF;
  IF NEW.generation=1 THEN IF NEW.supersedes_revision_id IS NOT NULL THEN RAISE EXCEPTION 'first library preference cannot supersede history' USING ERRCODE='23514'; END IF;
  ELSE SELECT * INTO prior FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.supersedes_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF prior.library_asset_preference_revision_id IS NULL OR prior.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'library preference predecessor must be adjacent' USING ERRCODE='23514'; END IF; END IF;
  IF NEW.operation='restore' THEN SELECT * INTO restored FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.restores_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF restored.library_asset_preference_revision_id IS NULL OR restored.generation>=NEW.generation OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN RAISE EXCEPTION 'library preference restore must clone older history' USING ERRCODE='23514'; END IF; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.library_asset_preference_states s WHERE s.asset_id=NEW.asset_id AND s.library_id=NEW.library_id AND s.generation>=NEW.generation) THEN RAISE EXCEPTION 'library preference revision requires state publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
