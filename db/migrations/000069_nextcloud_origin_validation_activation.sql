-- Schema 69 adds only local publication of an externally obtained validation
-- outcome and activation. It stores no transport transcript or remote identity.

ALTER TABLE carlina.nextcloud_origin_commands
  ADD COLUMN input_version smallint NOT NULL DEFAULT 1,
  ADD COLUMN validation_outcome text,
  ADD COLUMN validation_proof_digest character(64),
  ADD COLUMN expected_validation_id bigint;
ALTER TABLE carlina.nextcloud_origin_commands
  ADD CONSTRAINT nextcloud_origin_commands_input_version CHECK (input_version IN (1,2)),
  ADD CONSTRAINT nextcloud_origin_commands_validation_shape CHECK (
    (command='validate' AND input_version=2 AND previous_lifecycle_generation>0 AND previous_lifecycle_state='staged'
      AND validation_outcome IN ('succeeded','failed')
      AND ((validation_outcome='succeeded' AND validation_proof_digest ~ '^[0-9a-f]{64}$') OR (validation_outcome='failed' AND validation_proof_digest IS NULL))
      AND expected_validation_id IS NULL)
    OR (command='activate' AND input_version=2 AND previous_lifecycle_generation>0 AND previous_lifecycle_state='staged'
      AND validation_outcome IS NULL AND validation_proof_digest IS NULL AND expected_validation_id>0)
    OR (command IN ('stage','pause','resume') AND input_version=1 AND validation_outcome IS NULL AND validation_proof_digest IS NULL AND expected_validation_id IS NULL)
  );
ALTER TABLE carlina.nextcloud_origin_commands DROP CONSTRAINT nextcloud_origin_commands_kind;
ALTER TABLE carlina.nextcloud_origin_commands ADD CONSTRAINT nextcloud_origin_commands_kind CHECK (command IN ('stage','pause','resume','validate','activate'));
ALTER TABLE carlina.nextcloud_origin_commands DROP CONSTRAINT nextcloud_origin_commands_target_shape;
ALTER TABLE carlina.nextcloud_origin_commands ADD CONSTRAINT nextcloud_origin_commands_target_shape CHECK (
  (command='stage' AND previous_lifecycle_generation IS NULL AND previous_lifecycle_state IS NULL AND stage_canonical_origin IS NOT NULL AND carlina.nextcloud_origin_canonical_shape_v1(stage_canonical_origin) AND stage_network_policy IN ('public','private_lan'))
  OR (command IN ('pause','resume','validate','activate') AND previous_lifecycle_generation>0 AND previous_lifecycle_state IN ('staged','active','paused') AND stage_canonical_origin IS NULL AND stage_network_policy IS NULL)
);

ALTER TABLE carlina.nextcloud_origin_validation_facts
  ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;

CREATE FUNCTION carlina.nextcloud_origin_command_digest_v2(
  command_name text, expected_generation bigint, expected_generation_id uuid, expected_digest character(64), target_revision_id uuid,
  previous_generation bigint, previous_state text, validation_outcome text, validation_proof_digest character(64)
) RETURNS character(64) LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to('carlina.nextcloud-origin-command.v2' || E'\n' || command_name || E'\n' || expected_generation::text || E'\n' || expected_generation_id::text || E'\n' || expected_digest || E'\n' || target_revision_id::text || E'\n' || previous_generation::text || E'\n' || previous_state || E'\n' || COALESCE(validation_outcome,'') || E'\n' || COALESCE(validation_proof_digest,''),'UTF8')),'hex')::character(64)
$$;

-- Keep schema-68 proof unchanged for its three command kinds and dispatch the
-- new two kinds to a separate verifier. The old routine remains an immutable
-- regression guard rather than being subtly rewritten in place.
ALTER FUNCTION carlina.validate_nextcloud_origin_command_proof(uuid) RENAME TO validate_nextcloud_origin_command_proof_v1;

CREATE FUNCTION carlina.validate_nextcloud_origin_validation_command_proof(proof_command_id uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE c record; r record; h record; target record; fact record; expected_digest text; n bigint; actor_ok boolean;
BEGIN
 SELECT * INTO c FROM carlina.nextcloud_origin_commands WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR c.command NOT IN ('validate','activate') OR c.input_version<>2 OR c.input_digest IS DISTINCT FROM carlina.nextcloud_origin_command_digest_v2(c.command,c.expected_authority_generation,c.expected_authority_generation_id,c.expected_authority_digest,c.target_origin_revision_id,c.previous_lifecycle_generation,c.previous_lifecycle_state,c.validation_outcome,c.validation_proof_digest) THEN RAISE EXCEPTION 'Nextcloud origin validation command is invalid' USING ERRCODE='55000'; END IF;
 SELECT * INTO r FROM carlina.nextcloud_origin_command_results WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 SELECT * INTO h FROM carlina.nextcloud_origin_authority_head WHERE singleton AND command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
 IF NOT FOUND OR r.authority_generation IS DISTINCT FROM h.authority_generation OR r.authority_generation_id IS DISTINCT FROM h.authority_generation_id OR r.authority_digest IS DISTINCT FROM h.authority_digest THEN RAISE EXCEPTION 'Nextcloud origin validation result/head proof is incomplete' USING ERRCODE='55000'; END IF;
 SELECT true INTO actor_ok FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=c.actor_session_id AND s.user_id=c.actor_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND u.system_role='admin' FOR SHARE OF s,u;
 IF NOT COALESCE(actor_ok,false) THEN RAISE EXCEPTION 'Nextcloud origin validation actor is not authorized' USING ERRCODE='55000'; END IF;
 SELECT revision.origin_id, definition.canonical_origin INTO target FROM carlina.nextcloud_origin_revisions revision JOIN carlina.nextcloud_origin_definitions definition ON definition.origin_id=revision.origin_id WHERE revision.origin_revision_id=c.target_origin_revision_id;
 IF NOT FOUND THEN RAISE EXCEPTION 'Nextcloud origin validation target is absent' USING ERRCODE='55000'; END IF;
 SELECT count(*), carlina.nextcloud_origin_authority_digest_v1(COALESCE(string_agg(m.canonical_origin || E'\n' || m.lifecycle_revision_id::text || E'\n' || m.state,E'\n' ORDER BY m.canonical_origin),'')) INTO n,expected_digest FROM carlina.nextcloud_origin_authority_memberships m WHERE m.authority_generation=r.authority_generation;
 IF n>64 OR r.authority_digest<>expected_digest OR n<>(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads) OR n<>(SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships m JOIN carlina.nextcloud_origin_lifecycle_heads h2 ON h2.origin_id=m.origin_id AND h2.canonical_origin=m.canonical_origin AND h2.lifecycle_revision_id=m.lifecycle_revision_id AND h2.lifecycle_generation=m.lifecycle_generation AND h2.state=m.state WHERE m.authority_generation=r.authority_generation) OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_generations g WHERE g.command_id=proof_command_id AND g.xmin::text::xid8=pg_current_xact_id())<>1 OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships m WHERE m.authority_generation=r.authority_generation AND m.command_id=proof_command_id AND m.xmin::text::xid8=pg_current_xact_id())<>n OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions l WHERE l.command_id=proof_command_id AND l.xmin::text::xid8=pg_current_xact_id())<>1 OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads h2 WHERE h2.command_id=proof_command_id AND h2.xmin::text::xid8=pg_current_xact_id())<>1 OR (SELECT count(*) FROM carlina.nextcloud_origin_definitions d WHERE d.command_id=proof_command_id AND d.xmin::text::xid8=pg_current_xact_id())<>0 OR (SELECT count(*) FROM carlina.nextcloud_origin_revisions v WHERE v.command_id=proof_command_id AND v.xmin::text::xid8=pg_current_xact_id())<>0 OR (SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses w WHERE w.command_id=proof_command_id AND w.xmin::text::xid8=pg_current_xact_id())<>0 OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_authority_generations g WHERE g.authority_generation=c.expected_authority_generation AND g.authority_generation_id=c.expected_authority_generation_id AND g.authority_digest=c.expected_authority_digest) THEN RAISE EXCEPTION 'Nextcloud origin validation authority proof is incomplete' USING ERRCODE='55000'; END IF;
 IF (SELECT count(*) FROM carlina.audit_events a WHERE a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id AND a.request_id=c.request_id AND a.event_type='nextcloud_origin.'||c.command AND a.subject_type='nextcloud_origin' AND a.subject_id=c.target_origin_revision_id::text AND a.outcome='success' AND a.details=jsonb_build_object('authority_generation',r.authority_generation,'lifecycle_generation',r.target_lifecycle_generation,'state',r.target_state) AND a.xmin::text::xid8=pg_current_xact_id())<>1 THEN RAISE EXCEPTION 'Nextcloud origin validation audit proof is incomplete' USING ERRCODE='55000'; END IF;
 IF c.command='validate' THEN
   SELECT * INTO fact FROM carlina.nextcloud_origin_validation_facts WHERE command_id=proof_command_id AND xmin::text::xid8=pg_current_xact_id();
   IF NOT FOUND OR fact.origin_revision_id<>c.target_origin_revision_id OR fact.validation_kind<>'login_flow_ocs_dav' OR fact.validation_state<>c.validation_outcome OR fact.proof_digest IS DISTINCT FROM c.validation_proof_digest OR (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts WHERE command_id=proof_command_id)<>1 OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_lifecycle_revisions l JOIN carlina.nextcloud_origin_lifecycle_revisions p ON p.lifecycle_revision_id=l.predecessor_lifecycle_revision_id WHERE l.command_id=proof_command_id AND l.lifecycle_revision_id=r.target_lifecycle_revision_id AND l.origin_revision_id=c.target_origin_revision_id AND l.state='staged' AND l.validation_fact_id=fact.validation_id AND l.validation_fact_state=c.validation_outcome AND l.validation_state=CASE WHEN c.validation_outcome='succeeded' THEN 'validated' ELSE 'validation_failed' END AND p.lifecycle_generation=c.previous_lifecycle_generation AND p.state=c.previous_lifecycle_state) THEN RAISE EXCEPTION 'Nextcloud origin validation fact/lifecycle proof is invalid' USING ERRCODE='55000'; END IF;
 ELSE
   IF (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts WHERE xmin::text::xid8=pg_current_xact_id())<>0 OR NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_lifecycle_revisions l JOIN carlina.nextcloud_origin_lifecycle_revisions p ON p.lifecycle_revision_id=l.predecessor_lifecycle_revision_id JOIN carlina.nextcloud_origin_validation_facts f ON f.validation_id=p.validation_fact_id AND f.origin_revision_id=p.origin_revision_id AND f.validation_state='succeeded' WHERE l.command_id=proof_command_id AND l.lifecycle_revision_id=r.target_lifecycle_revision_id AND l.origin_revision_id=c.target_origin_revision_id AND l.state='active' AND l.validation_state='validated' AND l.validation_fact_id=c.expected_validation_id AND f.validation_id=c.expected_validation_id AND p.lifecycle_generation=c.previous_lifecycle_generation AND p.state='staged') THEN RAISE EXCEPTION 'Nextcloud origin activation proof is invalid' USING ERRCODE='55000'; END IF;
 END IF;
 IF NOT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_lifecycle_heads h2 JOIN carlina.nextcloud_origin_authority_memberships m ON m.authority_generation=r.authority_generation AND m.origin_id=h2.origin_id AND m.lifecycle_revision_id=h2.lifecycle_revision_id AND m.lifecycle_generation=h2.lifecycle_generation AND m.state=h2.state WHERE h2.command_id=proof_command_id AND h2.origin_id=target.origin_id AND h2.lifecycle_revision_id=r.target_lifecycle_revision_id AND h2.lifecycle_generation=r.target_lifecycle_generation AND h2.state=r.target_state) THEN RAISE EXCEPTION 'Nextcloud origin validation result target is invalid' USING ERRCODE='55000'; END IF;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE action text;
BEGIN
 SELECT command INTO action FROM carlina.nextcloud_origin_commands WHERE command_id=NEW.command_id;
 IF action IN ('validate','activate') THEN PERFORM carlina.validate_nextcloud_origin_validation_command_proof(NEW.command_id); ELSE PERFORM carlina.validate_nextcloud_origin_command_proof_v1(NEW.command_id); END IF;
 RETURN NULL;
END; $$;

-- Schema-68's generic row-link guard remains useful, but validation and
-- activation are lifecycle successors too. Their stronger fact-specific proof
-- above runs independently at the same deferred commit boundary.
CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_command_link()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE linked boolean; predecessor_linked boolean;
BEGIN
 IF NEW.command_id IS NULL THEN RAISE EXCEPTION 'Nextcloud origin authority facts require one administrator command' USING ERRCODE='55000'; END IF;
 SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c JOIN carlina.nextcloud_origin_command_results r ON r.command_id=c.command_id AND r.xmin::text::xid8=pg_current_xact_id() JOIN carlina.nextcloud_origin_authority_head h ON h.command_id=c.command_id AND h.authority_generation=r.authority_generation AND h.authority_generation_id=r.authority_generation_id AND h.authority_digest=r.authority_digest AND h.xmin::text::xid8=pg_current_xact_id() WHERE c.command_id=NEW.command_id AND c.xmin::text::xid8=pg_current_xact_id()) INTO linked;
 IF NOT linked THEN RAISE EXCEPTION 'Nextcloud origin authority fact is not linked to the published command result' USING ERRCODE='55000'; END IF;
 IF TG_TABLE_NAME='nextcloud_origin_authority_head' AND TG_OP='UPDATE' THEN
   SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c WHERE c.command_id=NEW.command_id AND c.expected_authority_generation=OLD.authority_generation AND c.expected_authority_generation_id=OLD.authority_generation_id AND c.expected_authority_digest=OLD.authority_digest AND c.xmin::text::xid8=pg_current_xact_id()) INTO predecessor_linked;
   IF NOT predecessor_linked THEN RAISE EXCEPTION 'Nextcloud origin command does not follow the exact authority head' USING ERRCODE='55000'; END IF;
 ELSIF TG_TABLE_NAME='nextcloud_origin_lifecycle_heads' AND TG_OP='UPDATE' THEN
   SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_commands c JOIN carlina.nextcloud_origin_lifecycle_revisions l ON l.command_id=c.command_id AND l.lifecycle_revision_id=NEW.lifecycle_revision_id AND l.lifecycle_generation=NEW.lifecycle_generation AND l.origin_id=NEW.origin_id AND l.state=NEW.state WHERE c.command_id=NEW.command_id AND c.command IN ('pause','resume','validate','activate') AND c.target_origin_revision_id=l.origin_revision_id AND c.previous_lifecycle_generation=OLD.lifecycle_generation AND c.previous_lifecycle_state=OLD.state AND l.predecessor_lifecycle_revision_id=OLD.lifecycle_revision_id AND NEW.origin_id=OLD.origin_id AND NEW.canonical_origin=OLD.canonical_origin AND c.xmin::text::xid8=pg_current_xact_id() AND l.xmin::text::xid8=pg_current_xact_id()) INTO predecessor_linked;
   IF NOT predecessor_linked THEN RAISE EXCEPTION 'Nextcloud origin lifecycle command does not follow the exact current head' USING ERRCODE='55000'; END IF;
 END IF;
 RETURN NULL;
END; $$;

DROP TRIGGER nextcloud_origin_validation_facts_command_reject ON carlina.nextcloud_origin_validation_facts;
CREATE CONSTRAINT TRIGGER nextcloud_origin_validation_facts_command_link AFTER INSERT ON carlina.nextcloud_origin_validation_facts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot();
COMMENT ON TABLE carlina.nextcloud_origin_validation_facts IS 'Immutable command-linked Login Flow/OCS/DAV validation outcomes; proofs are opaque digests only.';
