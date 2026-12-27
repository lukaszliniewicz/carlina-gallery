-- Schema 71 makes multi-origin authority the exact backing witness for each
-- schema-16 runtime selection. A selection UUID is deliberately distinct from
-- the immutable origin-revision UUID: selecting an already active server later
-- creates a new immutable selection revision rather than rewriting history.

ALTER TABLE carlina.nextcloud_runtime_revisions
    ADD COLUMN origin_revision_id uuid;

DROP TRIGGER nextcloud_runtime_revisions_reject_mutation ON carlina.nextcloud_runtime_revisions;
UPDATE carlina.nextcloud_runtime_revisions AS runtime
SET origin_revision_id=runtime.revision_id
FROM carlina.installation AS installation
JOIN carlina.nextcloud_origin_pin_witnesses AS witness
  ON witness.origin_revision_id=installation.nextcloud_runtime_revision_id
 AND witness.canonical_origin=installation.nextcloud_runtime_origin
WHERE installation.singleton
  AND runtime.revision_id=installation.nextcloud_runtime_revision_id
  AND runtime.revision_id=witness.origin_revision_id
  AND runtime.origin=installation.nextcloud_runtime_origin;
CREATE TRIGGER nextcloud_runtime_revisions_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.nextcloud_runtime_revisions
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_runtime_revision_mutation();

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM carlina.installation AS installation
        LEFT JOIN carlina.nextcloud_runtime_revisions AS runtime
          ON runtime.revision_id=installation.nextcloud_runtime_revision_id
        LEFT JOIN carlina.nextcloud_origin_pin_witnesses AS witness
          ON witness.origin_revision_id=runtime.origin_revision_id
         AND witness.canonical_origin=runtime.origin
        WHERE installation.singleton AND installation.nextcloud_runtime_generation>0
          AND (runtime.origin_revision_id IS NULL OR witness.origin_revision_id IS NULL)
    ) THEN
        RAISE EXCEPTION 'current schema 16 runtime pointer has no exact multi-origin pin' USING ERRCODE='23514';
    END IF;
END;
$$;

ALTER TABLE carlina.nextcloud_runtime_revisions
    ADD CONSTRAINT nextcloud_runtime_revisions_origin_pin_fk
      FOREIGN KEY(origin_revision_id,origin)
      REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id,canonical_origin)
      ON DELETE RESTRICT;

ALTER TABLE carlina.nextcloud_runtime_revisions
    DROP CONSTRAINT nextcloud_runtime_revisions_origin_fkey;
COMMENT ON TABLE carlina.nextcloud_allowed_origins IS
    'Immutable setup bootstrap history; current runtime selections are pinned to schema-66 origin witnesses.';

ALTER TABLE carlina.nextcloud_origin_commands
    DROP CONSTRAINT nextcloud_origin_commands_kind,
    ADD CONSTRAINT nextcloud_origin_commands_kind CHECK (command IN ('stage','pause','resume','validate','activate','retire'));
ALTER TABLE carlina.nextcloud_origin_commands
    DROP CONSTRAINT nextcloud_origin_commands_validation_shape,
    ADD CONSTRAINT nextcloud_origin_commands_validation_shape CHECK (
      (command='validate' AND input_version=2 AND previous_lifecycle_generation>0 AND previous_lifecycle_state='staged'
       AND validation_outcome IN ('succeeded','failed') AND ((validation_outcome='succeeded' AND validation_proof_digest ~ '^[0-9a-f]{64}$') OR (validation_outcome='failed' AND validation_proof_digest IS NULL)) AND expected_validation_id IS NULL)
      OR (command='activate' AND input_version=2 AND previous_lifecycle_generation>0 AND previous_lifecycle_state='staged'
       AND validation_outcome IS NULL AND validation_proof_digest IS NULL AND expected_validation_id > 0)
      OR (command='retire' AND input_version=1 AND previous_lifecycle_generation>0 AND previous_lifecycle_state IN ('staged','active','paused') AND validation_outcome IS NULL AND validation_proof_digest IS NULL AND expected_validation_id IS NULL)
      OR (command IN ('stage','pause','resume') AND input_version=1 AND validation_outcome IS NULL AND validation_proof_digest IS NULL AND expected_validation_id IS NULL)
    ),
    DROP CONSTRAINT nextcloud_origin_commands_target_shape,
    ADD CONSTRAINT nextcloud_origin_commands_target_shape CHECK (
      (command='stage' AND previous_lifecycle_generation IS NULL AND previous_lifecycle_state IS NULL AND stage_canonical_origin IS NOT NULL AND carlina.nextcloud_origin_canonical_shape_v1(stage_canonical_origin) AND stage_network_policy IN ('public','private_lan'))
      OR (command IN ('pause','resume','retire') AND previous_lifecycle_generation>0 AND previous_lifecycle_state IN ('staged','active','paused') AND stage_canonical_origin IS NULL AND stage_network_policy IS NULL)
      OR (command IN ('validate','activate') AND previous_lifecycle_generation>0 AND previous_lifecycle_state='staged' AND stage_canonical_origin IS NULL AND stage_network_policy IS NULL)
    );
ALTER TABLE carlina.nextcloud_origin_command_results
    DROP CONSTRAINT nextcloud_origin_command_results_target_state_check,
    ADD CONSTRAINT nextcloud_origin_command_results_target_state CHECK (target_state IN ('staged','active','paused','retired'));

ALTER TABLE carlina.nextcloud_origin_lifecycle_revisions
  DROP CONSTRAINT nextcloud_origin_lifecycle_revisions_shape,
  ADD CONSTRAINT nextcloud_origin_lifecycle_revisions_shape CHECK (
    (provenance='migration' AND validation_state='unvalidated_bootstrap' AND validation_fact_id IS NULL
      AND state IN ('staged','active') AND predecessor_lifecycle_revision_id IS NULL AND command_id IS NULL)
    OR (provenance='administrator' AND validation_state='unvalidated_bootstrap' AND validation_fact_id IS NULL
      AND state IN ('paused','active','retired') AND predecessor_lifecycle_revision_id IS NOT NULL AND command_id IS NOT NULL)
    OR (provenance='administrator' AND validation_state='unvalidated' AND validation_fact_id IS NULL AND state IN ('staged','paused','retired')
      AND (predecessor_lifecycle_revision_id IS NOT NULL OR state='staged'))
    OR (provenance='administrator' AND validation_state='validation_failed' AND validation_fact_id IS NOT NULL AND validation_fact_state='failed' AND state IN ('staged','paused','retired') AND predecessor_lifecycle_revision_id IS NOT NULL)
    OR (provenance='administrator' AND validation_state='validated' AND validation_fact_id IS NOT NULL AND validation_fact_state='succeeded' AND predecessor_lifecycle_revision_id IS NOT NULL)
  );

-- A runtime write can only accompany the current administrator activation
-- command. This is deliberately deferred: the lifecycle, authority result and
-- installation pointer are one serializable publication.
CREATE FUNCTION carlina.validate_nextcloud_runtime_selection_v1() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command_row record; lifecycle_ok boolean; installation_ok boolean;
BEGIN
  SELECT * INTO command_row FROM carlina.nextcloud_origin_commands
   WHERE command='activate' AND xmin::text::xid8=pg_current_xact_id();
  IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_commands WHERE command='activate' AND xmin::text::xid8=pg_current_xact_id())<>1 OR NEW.origin_revision_id IS NULL
     OR (SELECT count(*) FROM carlina.nextcloud_runtime_revisions WHERE xmin::text::xid8=pg_current_xact_id())<>1 THEN
    RAISE EXCEPTION 'Nextcloud runtime selection requires one activation command' USING ERRCODE='55000';
  END IF;
  SELECT EXISTS(
    SELECT 1 FROM carlina.nextcloud_origin_command_results r
    JOIN carlina.nextcloud_origin_lifecycle_revisions l ON l.lifecycle_revision_id=r.target_lifecycle_revision_id
    JOIN carlina.nextcloud_origin_pin_witnesses w ON w.origin_revision_id=l.origin_revision_id AND w.canonical_origin=NEW.origin
    WHERE r.command_id=command_row.command_id AND r.target_state='active'
      AND l.origin_revision_id=NEW.origin_revision_id AND l.state='active' AND l.validation_state='validated'
  ) INTO lifecycle_ok;
  SELECT EXISTS(
    SELECT 1 FROM carlina.installation i
    WHERE i.singleton AND i.nextcloud_runtime_revision_id=NEW.revision_id
      AND i.nextcloud_runtime_generation=NEW.generation AND i.nextcloud_runtime_origin=NEW.origin
  ) INTO installation_ok;
  IF NOT lifecycle_ok OR NOT installation_ok THEN
    RAISE EXCEPTION 'Nextcloud runtime selection proof is incomplete' USING ERRCODE='55000';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER nextcloud_runtime_revisions_selection_proof
  AFTER INSERT ON carlina.nextcloud_runtime_revisions DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_nextcloud_runtime_selection_v1();

-- Schema 69 remains the authoritative staged activation proof. The wrapper
-- only adds the runtime-selection/pointer part of the same publication. The
-- data model permits a future explicit selector; it is not implemented here.
ALTER FUNCTION carlina.validate_nextcloud_origin_validation_command_proof(uuid)
  RENAME TO validate_nextcloud_origin_validation_command_proof_v1;
CREATE FUNCTION carlina.validate_nextcloud_origin_validation_command_proof(proof_command_id uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE c record; selection record;
BEGIN
 SELECT * INTO c FROM carlina.nextcloud_origin_commands WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 PERFORM carlina.validate_nextcloud_origin_validation_command_proof_v1(proof_command_id);
 IF c.command='activate' THEN
   SELECT * INTO selection FROM carlina.nextcloud_runtime_revisions WHERE xmin::text::xid8=pg_current_xact_id();
   IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_runtime_revisions WHERE xmin::text::xid8=pg_current_xact_id())<>1 OR selection.origin_revision_id<>c.target_origin_revision_id OR NOT EXISTS(SELECT 1 FROM carlina.installation i WHERE i.singleton AND i.nextcloud_runtime_revision_id=selection.revision_id AND i.nextcloud_runtime_generation=selection.generation AND i.nextcloud_runtime_origin=selection.origin) THEN RAISE EXCEPTION 'Nextcloud activation runtime selection proof is incomplete' USING ERRCODE='55000'; END IF;
 END IF;
END; $$;

-- Installation cannot advance its selection pointer through raw SQL after the
-- cutover. The schema-16 bootstrap update predates this trigger and remains
-- immutable history.
CREATE FUNCTION carlina.validate_nextcloud_runtime_pointer_v1() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.nextcloud_runtime_revision_id IS DISTINCT FROM OLD.nextcloud_runtime_revision_id
     AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands WHERE command='activate' AND xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'Nextcloud runtime pointer requires an activation command' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER installation_nextcloud_runtime_pointer_proof BEFORE UPDATE OF nextcloud_runtime_revision_id ON carlina.installation
  FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_runtime_pointer_v1();

-- Retirement has the same one-head/one-successor publication shape as pause,
-- but its proof additionally insists that the selected runtime is untouched.
CREATE FUNCTION carlina.nextcloud_origin_retirement_blocked_v1(target uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM carlina.external_identities i WHERE i.origin_revision_id=target AND i.provider='nextcloud' AND i.state='linked')
 OR EXISTS(SELECT 1 FROM carlina.connector_accounts a WHERE a.origin_revision_id=target AND a.provider='nextcloud' AND a.state IN ('active','reauthorization_required'))
 OR EXISTS(SELECT 1 FROM carlina.source_grants g JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id LEFT JOIN carlina.source_bindings b ON b.nextcloud_source_grant_id=g.source_grant_id WHERE a.origin_revision_id=target AND (g.state='active' OR b.state='active'))
 OR EXISTS(SELECT 1 FROM carlina.source_scans s JOIN carlina.source_grants g ON g.source_grant_id=s.source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND s.state='running')
 OR EXISTS(SELECT 1 FROM carlina.source_preparations p JOIN carlina.source_bindings b ON b.source_binding_id=p.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND p.state IN ('queued','running'))
 OR EXISTS(SELECT 1 FROM carlina.source_materializations m JOIN carlina.source_objects o ON o.source_object_id=m.source_object_id JOIN carlina.connector_accounts a ON a.connector_account_id=o.connector_account_id WHERE a.origin_revision_id=target AND m.state='requested')
 OR EXISTS(SELECT 1 FROM carlina.upload_intents u JOIN carlina.source_bindings b ON b.source_binding_id=u.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND (u.state IN ('receiving','publishing','inspecting','reconciling') OR u.remote_outcome='pending'))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t JOIN carlina.connector_accounts a ON a.connector_account_id=t.connector_account_id LEFT JOIN carlina.nextcloud_mutation_credential_holds h ON h.mutation_id=t.mutation_id LEFT JOIN carlina.nextcloud_mutation_remote_states r ON r.mutation_id=t.mutation_id WHERE a.origin_revision_id=target AND ((h.mutation_id IS NOT NULL AND h.released_at IS NULL) OR r.state IN ('request_started','reconcile_required')))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_origin_validation_attempts v WHERE v.origin_revision_id=target AND v.state IN ('starting','pending','ready_succeeded','ready_failed'))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_credential_cleanups c WHERE c.origin_revision_id=target AND c.state='pending')
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_login_flows f WHERE f.origin_revision_id=target AND f.state='pending')
 OR EXISTS(SELECT 1 FROM carlina.installation i JOIN carlina.nextcloud_runtime_revisions s ON s.revision_id=i.nextcloud_runtime_revision_id WHERE i.singleton AND s.origin_revision_id=target AND i.nextcloud_runtime_generation>0)
$$;
CREATE FUNCTION carlina.validate_nextcloud_origin_retire_proof_v1(proof_command_id uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE c record; r record; h record; g record; l record; p record;
        expected_digest text; member_count bigint; matching_member_count bigint;
        changed_count bigint; target_member_count bigint; audit_count bigint; actor_ok boolean;
BEGIN
 SELECT * INTO c FROM carlina.nextcloud_origin_commands WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR c.command<>'retire' OR c.input_version<>1 OR c.previous_lifecycle_generation<1 OR c.previous_lifecycle_state NOT IN ('staged','active','paused') OR c.input_digest IS DISTINCT FROM carlina.nextcloud_origin_command_digest_v1(c.command,c.expected_authority_generation,c.expected_authority_generation_id,c.expected_authority_digest,NULL,NULL,c.target_origin_revision_id,c.previous_lifecycle_generation,c.previous_lifecycle_state) THEN RAISE EXCEPTION 'Nextcloud retirement command is invalid' USING ERRCODE='55000'; END IF;

 SELECT * INTO r FROM carlina.nextcloud_origin_command_results WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 SELECT * INTO h FROM carlina.nextcloud_origin_authority_head WHERE singleton AND command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_command_results WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>1 OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_head WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>1 OR r.authority_generation IS DISTINCT FROM h.authority_generation OR r.authority_generation_id IS DISTINCT FROM h.authority_generation_id OR r.authority_digest IS DISTINCT FROM h.authority_digest THEN RAISE EXCEPTION 'Nextcloud retirement result/head proof is incomplete' USING ERRCODE='55000'; END IF;

 SELECT * INTO g FROM carlina.nextcloud_origin_authority_generations WHERE authority_generation=r.authority_generation AND authority_generation_id=r.authority_generation_id AND authority_digest=r.authority_digest AND predecessor_authority_generation=c.expected_authority_generation AND command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_generations WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>1 OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_authority_generations AS predecessor_generation WHERE predecessor_generation.authority_generation=c.expected_authority_generation AND predecessor_generation.authority_generation_id=c.expected_authority_generation_id AND predecessor_generation.authority_digest=c.expected_authority_digest) THEN RAISE EXCEPTION 'Nextcloud retirement generation proof is incomplete' USING ERRCODE='55000'; END IF;

 SELECT true INTO actor_ok FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=c.actor_session_id AND s.user_id=c.actor_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND u.system_role='admin' FOR SHARE OF s,u;
 IF NOT COALESCE(actor_ok,false) THEN RAISE EXCEPTION 'Nextcloud retirement actor is not authorized' USING ERRCODE='55000'; END IF;

 IF (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts WHERE xmin::text::xid8=pg_current_xact_id())<>0
    OR (SELECT count(*) FROM carlina.nextcloud_origin_definitions WHERE xmin::text::xid8=pg_current_xact_id())<>0
    OR (SELECT count(*) FROM carlina.nextcloud_origin_revisions WHERE xmin::text::xid8=pg_current_xact_id())<>0
    OR (SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses WHERE xmin::text::xid8=pg_current_xact_id())<>0 THEN
   RAISE EXCEPTION 'Nextcloud retirement cannot publish extra origin facts' USING ERRCODE='55000';
 END IF;

 SELECT * INTO l FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=r.target_lifecycle_revision_id AND command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>1 OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>1 THEN RAISE EXCEPTION 'Nextcloud retirement lifecycle publication is incomplete' USING ERRCODE='55000'; END IF;
 SELECT * INTO p FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=l.predecessor_lifecycle_revision_id;
 IF NOT FOUND OR r.target_state<>'retired' OR l.origin_revision_id<>c.target_origin_revision_id OR l.lifecycle_generation<>r.target_lifecycle_generation OR l.state<>r.target_state OR p.lifecycle_generation<>c.previous_lifecycle_generation OR p.state<>c.previous_lifecycle_state OR l.validation_state IS DISTINCT FROM p.validation_state OR l.validation_fact_id IS DISTINCT FROM p.validation_fact_id OR l.validation_fact_state IS DISTINCT FROM p.validation_fact_state OR carlina.nextcloud_origin_retirement_blocked_v1(c.target_origin_revision_id) THEN RAISE EXCEPTION 'Nextcloud retirement lifecycle proof is invalid' USING ERRCODE='55000'; END IF;

 SELECT count(*),carlina.nextcloud_origin_authority_digest_v1(COALESCE(string_agg(m.canonical_origin || E'\n' || m.lifecycle_revision_id::text || E'\n' || m.state,E'\n' ORDER BY m.canonical_origin),'')) INTO member_count,expected_digest FROM carlina.nextcloud_origin_authority_memberships m WHERE m.authority_generation=r.authority_generation;
 SELECT count(*) INTO matching_member_count FROM carlina.nextcloud_origin_authority_memberships m JOIN carlina.nextcloud_origin_lifecycle_heads q ON q.origin_id=m.origin_id AND q.canonical_origin=m.canonical_origin AND q.lifecycle_revision_id=m.lifecycle_revision_id AND q.lifecycle_generation=m.lifecycle_generation AND q.state=m.state WHERE m.authority_generation=r.authority_generation;
 IF member_count>64 OR r.authority_digest<>expected_digest OR member_count<>(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads) OR matching_member_count<>member_count OR member_count<>(SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=c.expected_authority_generation) OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=r.authority_generation AND command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id())<>member_count THEN RAISE EXCEPTION 'Nextcloud retirement authority snapshot is incomplete' USING ERRCODE='55000'; END IF;

 SELECT count(*) INTO changed_count FROM carlina.nextcloud_origin_authority_memberships o JOIN carlina.nextcloud_origin_authority_memberships n ON n.authority_generation=r.authority_generation AND n.origin_id=o.origin_id WHERE o.authority_generation=c.expected_authority_generation AND (n.canonical_origin IS DISTINCT FROM o.canonical_origin OR n.lifecycle_revision_id IS DISTINCT FROM o.lifecycle_revision_id OR n.lifecycle_generation IS DISTINCT FROM o.lifecycle_generation OR n.state IS DISTINCT FROM o.state);
 SELECT count(*) INTO target_member_count FROM carlina.nextcloud_origin_authority_memberships n JOIN carlina.nextcloud_origin_revisions v ON v.origin_id=n.origin_id WHERE n.authority_generation=r.authority_generation AND v.origin_revision_id=c.target_origin_revision_id AND n.lifecycle_revision_id=r.target_lifecycle_revision_id AND n.lifecycle_generation=r.target_lifecycle_generation AND n.state=r.target_state;
 IF changed_count<>1 OR target_member_count<>1 OR EXISTS(SELECT 1 FROM carlina.nextcloud_origin_authority_memberships o JOIN carlina.nextcloud_origin_authority_memberships n ON n.authority_generation=r.authority_generation AND n.origin_id=o.origin_id WHERE o.authority_generation=c.expected_authority_generation AND o.origin_id<>(SELECT origin_id FROM carlina.nextcloud_origin_revisions WHERE origin_revision_id=c.target_origin_revision_id) AND (n.canonical_origin IS DISTINCT FROM o.canonical_origin OR n.lifecycle_revision_id IS DISTINCT FROM o.lifecycle_revision_id OR n.lifecycle_generation IS DISTINCT FROM o.lifecycle_generation OR n.state IS DISTINCT FROM o.state)) THEN RAISE EXCEPTION 'Nextcloud retirement changed a non-target authority member' USING ERRCODE='55000'; END IF;

 SELECT count(*) INTO audit_count FROM carlina.audit_events a WHERE a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id AND a.request_id=c.request_id AND a.event_type='nextcloud_origin.retire' AND a.subject_type='nextcloud_origin' AND a.subject_id=c.target_origin_revision_id::text AND a.outcome='success' AND a.details=jsonb_build_object('authority_generation',r.authority_generation,'lifecycle_generation',r.target_lifecycle_generation,'state',r.target_state) AND a.xmin::text::xid8=pg_current_xact_id();
 IF audit_count<>1 THEN RAISE EXCEPTION 'Nextcloud retirement audit proof is incomplete' USING ERRCODE='55000'; END IF;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE action text;
BEGIN
 SELECT command INTO action FROM carlina.nextcloud_origin_commands WHERE command_id=NEW.command_id;
 IF action='retire' THEN PERFORM carlina.validate_nextcloud_origin_retire_proof_v1(NEW.command_id);
 ELSIF action IN ('validate','activate') THEN PERFORM carlina.validate_nextcloud_origin_validation_command_proof(NEW.command_id);
 ELSE PERFORM carlina.validate_nextcloud_origin_command_proof_v1(NEW.command_id); END IF;
 RETURN NULL;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_command_link()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE linked boolean; predecessor_linked boolean;
BEGIN
 IF NEW.command_id IS NULL THEN RAISE EXCEPTION 'Nextcloud origin authority facts require one administrator command' USING ERRCODE='55000'; END IF;
 SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c JOIN carlina.nextcloud_origin_command_results r ON r.command_id=c.command_id AND r.xmin::text::xid8=pg_current_xact_id() JOIN carlina.nextcloud_origin_authority_head h ON h.command_id=c.command_id AND h.authority_generation=r.authority_generation AND h.authority_generation_id=r.authority_generation_id AND h.authority_digest=r.authority_digest AND h.xmin::text::xid8=pg_current_xact_id() WHERE c.command_id=NEW.command_id AND c.xmin::text::xid8=pg_current_xact_id()) INTO linked;
 IF NOT linked THEN RAISE EXCEPTION 'Nextcloud origin authority fact is not linked to the published command result' USING ERRCODE='55000'; END IF;
 IF TG_TABLE_NAME='nextcloud_origin_authority_head' AND TG_OP='UPDATE' THEN
   SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c WHERE c.command_id=NEW.command_id AND c.expected_authority_generation=OLD.authority_generation AND c.expected_authority_generation_id=OLD.authority_generation_id AND c.expected_authority_digest=OLD.authority_digest AND c.xmin::text::xid8=pg_current_xact_id()) INTO predecessor_linked;
 ELSIF TG_TABLE_NAME='nextcloud_origin_lifecycle_heads' AND TG_OP='UPDATE' THEN
   SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c JOIN carlina.nextcloud_origin_lifecycle_revisions l ON l.command_id=c.command_id AND l.lifecycle_revision_id=NEW.lifecycle_revision_id AND l.lifecycle_generation=NEW.lifecycle_generation AND l.origin_id=NEW.origin_id AND l.state=NEW.state WHERE c.command_id=NEW.command_id AND c.command IN ('pause','resume','validate','activate','retire') AND c.target_origin_revision_id=l.origin_revision_id AND c.previous_lifecycle_generation=OLD.lifecycle_generation AND c.previous_lifecycle_state=OLD.state AND l.predecessor_lifecycle_revision_id=OLD.lifecycle_revision_id AND NEW.origin_id=OLD.origin_id AND NEW.canonical_origin=OLD.canonical_origin AND c.xmin::text::xid8=pg_current_xact_id() AND l.xmin::text::xid8=pg_current_xact_id()) INTO predecessor_linked;
 END IF;
 IF NOT predecessor_linked THEN RAISE EXCEPTION 'Nextcloud origin command does not follow the exact current head' USING ERRCODE='55000'; END IF;
 RETURN NULL;
END; $$;

COMMENT ON COLUMN carlina.nextcloud_runtime_revisions.origin_revision_id IS
  'Exact immutable multi-origin authority pin, distinct from this runtime selection revision UUID.';
