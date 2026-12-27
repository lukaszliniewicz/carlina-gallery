-- One Nextcloud server, saved in carlina.settings, takes the place of origins that
-- were staged, validated, activated, paused and retired. Accounts and identities
-- are unique by address and user again.

DROP TRIGGER nextcloud_login_flows_reject_origin_pin_rewrite ON carlina.nextcloud_login_flows;
ALTER TABLE carlina.nextcloud_login_flows DROP COLUMN origin_revision_id;

DROP TRIGGER connector_accounts_reject_origin_pin_rewrite ON carlina.connector_accounts;
DROP INDEX carlina.connector_accounts_non_nextcloud_provider_server_subject_unique;
ALTER TABLE carlina.connector_accounts
    DROP COLUMN origin_revision_id,
    ADD UNIQUE (provider, server_url, external_subject);

DROP TRIGGER external_identities_reject_origin_pin_rewrite ON carlina.external_identities;
DROP INDEX carlina.external_identities_non_nextcloud_provider_issuer_subject_uniqu;
ALTER TABLE carlina.external_identities
    DROP COLUMN origin_revision_id,
    ADD UNIQUE (provider, issuer, subject);

-- An app password is deleted from the server that issued it, also after another
-- server has been saved. The row therefore says how to reach its own server.
DROP TRIGGER nextcloud_credential_cleanups_reject_origin_pin_rewrite ON carlina.nextcloud_credential_cleanups;
DROP TRIGGER nextcloud_credential_cleanups_reject_authority_rewrite ON carlina.nextcloud_credential_cleanups;
DROP FUNCTION carlina.reject_nextcloud_credential_cleanup_authority_rewrite();
ALTER TABLE carlina.nextcloud_credential_cleanups
    DROP COLUMN origin_validation_attempt_id,
    DROP COLUMN origin_revision_id,
    DROP COLUMN cleanup_scope,
    DROP COLUMN cleanup_claim_id,
    DROP COLUMN cleanup_claimed_at,
    DROP COLUMN cleanup_claim_expires_at,
    ADD COLUMN own_network boolean NOT NULL DEFAULT false;
ALTER TABLE carlina.nextcloud_credential_cleanups ALTER COLUMN own_network DROP DEFAULT;

DROP TRIGGER installation_nextcloud_runtime_pointer_proof ON carlina.installation;
ALTER TABLE carlina.installation
    DROP COLUMN nextcloud_authority_initialized,
    DROP COLUMN nextcloud_runtime_revision_id,
    DROP COLUMN nextcloud_runtime_generation,
    DROP COLUMN nextcloud_runtime_origin;

DROP TABLE
    carlina.nextcloud_allowed_origins,
    carlina.nextcloud_origin_authority_generations,
    carlina.nextcloud_origin_authority_head,
    carlina.nextcloud_origin_authority_memberships,
    carlina.nextcloud_origin_command_results,
    carlina.nextcloud_origin_commands,
    carlina.nextcloud_origin_definitions,
    carlina.nextcloud_origin_lifecycle_heads,
    carlina.nextcloud_origin_lifecycle_revisions,
    carlina.nextcloud_origin_pin_witnesses,
    carlina.nextcloud_origin_revisions,
    carlina.nextcloud_origin_validation_attempts,
    carlina.nextcloud_origin_validation_facts,
    carlina.nextcloud_runtime_revisions;
DROP FUNCTION carlina.validate_nextcloud_origin_authority_snapshot();
DROP FUNCTION carlina.validate_nextcloud_origin_command_link();
DROP FUNCTION carlina.validate_nextcloud_origin_command_proof_v1(uuid);
DROP FUNCTION carlina.validate_nextcloud_origin_retire_proof_v1(uuid);
DROP FUNCTION carlina.validate_nextcloud_origin_validation_command_proof(uuid);
DROP FUNCTION carlina.validate_nextcloud_origin_validation_command_proof_v1(uuid);
DROP FUNCTION carlina.nextcloud_origin_authority_digest_v1(text);
DROP FUNCTION carlina.nextcloud_origin_canonical_shape_v1(text);
DROP FUNCTION carlina.nextcloud_origin_command_digest_v1(text, bigint, uuid, character, text, text, uuid, bigint, text);
DROP FUNCTION carlina.nextcloud_origin_command_digest_v2(text, bigint, uuid, character, uuid, bigint, text, text, character);
DROP FUNCTION carlina.nextcloud_origin_definition_digest_v1(text, text);
DROP FUNCTION carlina.nextcloud_origin_retirement_blocked_v1(uuid);
DROP FUNCTION carlina.reject_nextcloud_allowed_origin_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_authority_generation_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_authority_head_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_command_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_command_validation_fact();
DROP FUNCTION carlina.reject_nextcloud_origin_definition_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_head_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_lifecycle_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_pin_rewrite();
DROP FUNCTION carlina.reject_nextcloud_origin_pin_witness_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_revision_mutation();
DROP FUNCTION carlina.reject_nextcloud_origin_validation_attempt_delete();
DROP FUNCTION carlina.reject_nextcloud_origin_validation_attempt_rewrite();
DROP FUNCTION carlina.reject_nextcloud_origin_validation_mutation();
DROP FUNCTION carlina.reject_nextcloud_runtime_revision_mutation();
DROP FUNCTION carlina.validate_nextcloud_runtime_pointer_v1();
DROP FUNCTION carlina.validate_nextcloud_runtime_selection_v1();

-- The password of an account can be gone while a trash or restore waits to learn
-- what became of its request: because the encryption key was lost, or because the
-- address of the server has changed. Such an operation may be given up, which
-- takes the photo back to where it was. Nothing else about it changes.
ALTER TABLE carlina.nextcloud_mutation_remote_states
    DROP CONSTRAINT nextcloud_mutation_remote_state_value,
    DROP CONSTRAINT nextcloud_mutation_remote_shape,
    ADD CONSTRAINT nextcloud_mutation_remote_state_value CHECK (
        state IN ('not_sent', 'request_started', 'verified', 'not_applied', 'reconcile_required', 'given_up')
    ),
    ADD CONSTRAINT nextcloud_mutation_remote_shape CHECK (
        (request_started_at IS NULL) = (state = 'not_sent')
        AND (request_started_job_id IS NULL) = (state = 'not_sent')
        AND (request_started_attempt IS NULL) = (state = 'not_sent')
        AND (request_started_lease_token IS NULL) = (state = 'not_sent')
        AND (verified_at IS NOT NULL) = (state = 'verified')
        AND (not_applied_at IS NOT NULL) = (state = 'not_applied')
        AND (reconcile_required_at IS NOT NULL) = (state = 'reconcile_required')
    );

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_mutation_remote_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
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
  -- Only without the password that sent the request may its outcome stay unknown.
  IF OLD.state IN ('request_started','reconcile_required') AND NEW.state='given_up' AND NEW.request_started_at=OLD.request_started_at AND NEW.request_started_job_id=OLD.request_started_job_id AND NEW.request_started_attempt=OLD.request_started_attempt AND NEW.request_started_lease_token=OLD.request_started_lease_token AND NEW.verified_at IS NULL AND NEW.not_applied_at IS NULL AND NEW.reconcile_required_at IS NULL AND EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t JOIN carlina.connector_credentials c ON c.credential_id=t.credential_id WHERE t.mutation_id=NEW.mutation_id AND c.state='revoked') THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'nextcloud remote state transition is invalid or rewinds remote truth' USING ERRCODE='23514';
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_mutation_credential_hold()
RETURNS trigger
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

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_mutation_object_transition()
RETURNS trigger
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
