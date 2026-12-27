-- Schema 68 turns the dormant schema-66 authority from a migration-only
-- record into an audited administrator command surface.  The command rows are
-- deliberately local: remote validation/activation and retirement come later.

CREATE TABLE carlina.nextcloud_origin_commands (
    command_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    command text NOT NULL,
    actor_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    actor_session_id uuid NOT NULL REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    request_id text NOT NULL,
    input_digest character(64) NOT NULL,
    expected_authority_generation bigint NOT NULL,
    expected_authority_generation_id uuid NOT NULL,
    expected_authority_digest character(64) NOT NULL,
    target_origin_revision_id uuid NOT NULL,
    stage_canonical_origin text,
    stage_network_policy text,
    previous_lifecycle_generation bigint,
    previous_lifecycle_state text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_commands_kind CHECK (command IN ('stage','pause','resume')),
    CONSTRAINT nextcloud_origin_commands_request CHECK (request_id=btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT nextcloud_origin_commands_input_digest CHECK (input_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT nextcloud_origin_commands_authority_digest CHECK (expected_authority_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT nextcloud_origin_commands_expected_generation CHECK (expected_authority_generation > 0),
    CONSTRAINT nextcloud_origin_commands_target_shape CHECK (
        (command='stage' AND previous_lifecycle_generation IS NULL AND previous_lifecycle_state IS NULL
         AND stage_canonical_origin IS NOT NULL AND carlina.nextcloud_origin_canonical_shape_v1(stage_canonical_origin)
         AND stage_network_policy IN ('public','private_lan'))
        OR (command IN ('pause','resume') AND previous_lifecycle_generation > 0 AND previous_lifecycle_state IN ('staged','active','paused')
         AND stage_canonical_origin IS NULL AND stage_network_policy IS NULL)
    ),
    UNIQUE (actor_user_id, actor_session_id, request_id)
);
ALTER TABLE carlina.nextcloud_origin_commands
    ADD CONSTRAINT nextcloud_origin_commands_target_revision_fk FOREIGN KEY (target_origin_revision_id)
    REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE carlina.nextcloud_origin_command_results (
    command_id uuid PRIMARY KEY REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT,
    authority_generation bigint NOT NULL REFERENCES carlina.nextcloud_origin_authority_generations(authority_generation) ON DELETE RESTRICT,
    authority_generation_id uuid NOT NULL,
    authority_digest character(64) NOT NULL,
    target_lifecycle_revision_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_lifecycle_revisions(lifecycle_revision_id) ON DELETE RESTRICT,
    target_lifecycle_generation bigint NOT NULL,
    target_state text NOT NULL CHECK (target_state IN ('staged','active','paused')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(authority_generation, authority_generation_id, authority_digest),
    CONSTRAINT nextcloud_origin_command_results_generation_fk FOREIGN KEY (authority_generation,authority_generation_id,authority_digest)
      REFERENCES carlina.nextcloud_origin_authority_generations(authority_generation,authority_generation_id,authority_digest) ON DELETE RESTRICT
);

ALTER TABLE carlina.nextcloud_origin_definitions ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_revisions ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_lifecycle_revisions ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_pin_witnesses ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_lifecycle_heads ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_authority_generations ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_authority_memberships ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_origin_authority_head ADD COLUMN command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT;

-- Keep the imported root exact, while allowing only command-linked successors
-- to preserve its bootstrap validation label through pause/resume.
ALTER TABLE carlina.nextcloud_origin_lifecycle_revisions
  DROP CONSTRAINT nextcloud_origin_lifecycle_revisions_shape,
  ADD CONSTRAINT nextcloud_origin_lifecycle_revisions_shape CHECK (
    (provenance='migration' AND validation_state='unvalidated_bootstrap' AND validation_fact_id IS NULL
     AND state IN ('staged','active') AND predecessor_lifecycle_revision_id IS NULL AND command_id IS NULL)
    OR (provenance='administrator' AND validation_state='unvalidated_bootstrap' AND validation_fact_id IS NULL
        AND state IN ('paused','active') AND predecessor_lifecycle_revision_id IS NOT NULL AND command_id IS NOT NULL)
    OR (provenance='administrator' AND validation_state='unvalidated' AND validation_fact_id IS NULL AND state IN ('staged','paused','retired')
        AND (predecessor_lifecycle_revision_id IS NOT NULL OR state='staged'))
    OR (provenance='administrator' AND validation_state='validation_failed' AND validation_fact_id IS NOT NULL AND validation_fact_state='failed' AND state IN ('staged','paused','retired') AND predecessor_lifecycle_revision_id IS NOT NULL)
    OR (provenance='administrator' AND validation_state='validated' AND validation_fact_id IS NOT NULL AND validation_fact_state='succeeded' AND predecessor_lifecycle_revision_id IS NOT NULL)
  );

CREATE FUNCTION carlina.nextcloud_origin_command_digest_v1(
    command_name text,
    expected_generation bigint,
    expected_generation_id uuid,
    expected_digest character(64),
    stage_origin text,
    stage_policy text,
    target_revision_id uuid,
    previous_generation bigint,
    previous_state text
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE PARALLEL SAFE
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.nextcloud-origin-command.v1' || E'\n' || command_name || E'\n' ||
        expected_generation::text || E'\n' || expected_generation_id::text || E'\n' || expected_digest || E'\n' ||
        COALESCE(stage_origin, '') || E'\n' || COALESCE(stage_policy, '') || E'\n' ||
        CASE WHEN command_name='stage' THEN '' ELSE target_revision_id::text END || E'\n' ||
        COALESCE(previous_generation, 0)::text || E'\n' ||
        COALESCE(previous_state, ''), 'UTF8')), 'hex')::character(64)
$$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_command_link()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE linked boolean;
DECLARE predecessor_linked boolean;
BEGIN
    IF NEW.command_id IS NULL THEN
        RAISE EXCEPTION 'Nextcloud origin authority facts require one administrator command' USING ERRCODE='55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
        FROM carlina.nextcloud_origin_commands AS command
        JOIN carlina.nextcloud_origin_command_results AS result
          ON result.command_id=command.command_id
         AND result.xmin::text::xid8=pg_current_xact_id()
        JOIN carlina.nextcloud_origin_authority_head AS head
          ON head.command_id=command.command_id
         AND head.authority_generation=result.authority_generation
         AND head.authority_generation_id=result.authority_generation_id
         AND head.authority_digest=result.authority_digest
         AND head.xmin::text::xid8=pg_current_xact_id()
        WHERE command.command_id=NEW.command_id
          AND command.xmin::text::xid8=pg_current_xact_id()
    ) INTO linked;
    IF NOT linked THEN
        RAISE EXCEPTION 'Nextcloud origin authority fact is not linked to the published command result' USING ERRCODE='55000';
    END IF;
    IF TG_TABLE_NAME='nextcloud_origin_authority_head' AND TG_OP='UPDATE' THEN
        SELECT EXISTS (
            SELECT 1 FROM carlina.nextcloud_origin_commands AS command
             WHERE command.command_id=NEW.command_id
               AND command.expected_authority_generation=OLD.authority_generation
               AND command.expected_authority_generation_id=OLD.authority_generation_id
               AND command.expected_authority_digest=OLD.authority_digest
               AND command.xmin::text::xid8=pg_current_xact_id()
        ) INTO predecessor_linked;
        IF NOT predecessor_linked THEN
            RAISE EXCEPTION 'Nextcloud origin command does not follow the exact authority head' USING ERRCODE='55000';
        END IF;
    ELSIF TG_TABLE_NAME='nextcloud_origin_lifecycle_heads' AND TG_OP='UPDATE' THEN
        SELECT EXISTS (
            SELECT 1
              FROM carlina.nextcloud_origin_commands AS command
              JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
                ON lifecycle.command_id=command.command_id
               AND lifecycle.lifecycle_revision_id=NEW.lifecycle_revision_id
               AND lifecycle.lifecycle_generation=NEW.lifecycle_generation
               AND lifecycle.origin_id=NEW.origin_id
               AND lifecycle.state=NEW.state
             WHERE command.command_id=NEW.command_id
               AND command.command IN ('pause','resume')
               AND command.target_origin_revision_id=lifecycle.origin_revision_id
               AND command.previous_lifecycle_generation=OLD.lifecycle_generation
               AND command.previous_lifecycle_state=OLD.state
               AND lifecycle.predecessor_lifecycle_revision_id=OLD.lifecycle_revision_id
               AND NEW.origin_id=OLD.origin_id
               AND NEW.canonical_origin=OLD.canonical_origin
               AND command.xmin::text::xid8=pg_current_xact_id()
               AND lifecycle.xmin::text::xid8=pg_current_xact_id()
        ) INTO predecessor_linked;
        IF NOT predecessor_linked THEN
            RAISE EXCEPTION 'Nextcloud origin lifecycle command does not follow the exact current head' USING ERRCODE='55000';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_command_proof(proof_command_id uuid)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE command_row record;
DECLARE result_row record;
DECLARE authority_row record;
DECLARE target_row record;
DECLARE actor_ok boolean;
DECLARE expected_digest text;
DECLARE member_count bigint;
DECLARE changed_count bigint;
DECLARE target_changed_count bigint;
DECLARE current_membership_count bigint;
DECLARE matching_membership_count bigint;
DECLARE current_head_count bigint;
DECLARE matching_head_count bigint;
BEGIN
    SELECT command.* INTO command_row
      FROM carlina.nextcloud_origin_commands AS command
     WHERE command.command_id=proof_command_id
       AND command.xmin::text::xid8=pg_current_xact_id();
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Nextcloud origin command proof is not current' USING ERRCODE='55000';
    END IF;
    IF command_row.input_digest IS DISTINCT FROM carlina.nextcloud_origin_command_digest_v1(
        command_row.command,
        command_row.expected_authority_generation,
        command_row.expected_authority_generation_id,
        command_row.expected_authority_digest,
        command_row.stage_canonical_origin,
        command_row.stage_network_policy,
        command_row.target_origin_revision_id,
        command_row.previous_lifecycle_generation,
        command_row.previous_lifecycle_state
    ) THEN
        RAISE EXCEPTION 'Nextcloud origin command input digest is invalid' USING ERRCODE='55000';
    END IF;

    SELECT result.* INTO result_row
      FROM carlina.nextcloud_origin_command_results AS result
     WHERE result.command_id=proof_command_id
       AND result.xmin::text::xid8=pg_current_xact_id();
    IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_command_results WHERE command_id=proof_command_id) <> 1 THEN
        RAISE EXCEPTION 'Nextcloud origin command result proof is incomplete' USING ERRCODE='55000';
    END IF;

    SELECT head.* INTO authority_row
      FROM carlina.nextcloud_origin_authority_head AS head
     WHERE head.singleton
       AND head.command_id=proof_command_id
       AND head.xmin::text::xid8=pg_current_xact_id();
    IF NOT FOUND OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_head WHERE command_id=proof_command_id) <> 1
       OR result_row.command_id <> proof_command_id THEN
        RAISE EXCEPTION 'Nextcloud origin authority head proof is incomplete' USING ERRCODE='55000';
    END IF;
    IF authority_row.authority_generation IS DISTINCT FROM result_row.authority_generation
       OR authority_row.authority_generation_id IS DISTINCT FROM result_row.authority_generation_id
       OR authority_row.authority_digest IS DISTINCT FROM result_row.authority_digest THEN
        RAISE EXCEPTION 'Nextcloud origin authority head does not match command result' USING ERRCODE='55000';
    END IF;

    SELECT true INTO actor_ok
      FROM carlina.sessions AS session_row
      JOIN carlina.users AS user_row ON user_row.user_id=session_row.user_id
     WHERE session_row.session_id=command_row.actor_session_id
       AND session_row.user_id=command_row.actor_user_id
       AND session_row.revoked_at IS NULL
       AND session_row.auth_revision=user_row.auth_revision
       AND session_row.idle_expires_at>clock_timestamp()
       AND session_row.absolute_expires_at>clock_timestamp()
       AND user_row.state='active'
       AND user_row.system_role='admin'
     LIMIT 1
     FOR SHARE OF session_row,user_row;
    IF NOT COALESCE(actor_ok, false) THEN
        RAISE EXCEPTION 'Nextcloud origin administrator actor is not authorized' USING ERRCODE='55000';
    END IF;

    IF (SELECT count(*) FROM carlina.audit_events AS audit
         WHERE audit.actor_user_id=command_row.actor_user_id
           AND audit.actor_session_id=command_row.actor_session_id
           AND audit.request_id=command_row.request_id
           AND audit.event_type='nextcloud_origin.' || command_row.command
           AND audit.subject_type='nextcloud_origin'
           AND audit.subject_id=command_row.target_origin_revision_id::text
           AND audit.outcome='success'
           AND audit.details=jsonb_build_object('authority_generation',result_row.authority_generation,
                                                  'lifecycle_generation',result_row.target_lifecycle_generation,
                                                  'state',result_row.target_state)
           AND audit.xmin::text::xid8=pg_current_xact_id()) <> 1 THEN
        RAISE EXCEPTION 'Nextcloud origin administrator audit proof is incomplete' USING ERRCODE='55000';
    END IF;
    IF (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts AS fact WHERE fact.xmin::text::xid8=pg_current_xact_id()) <> 0 THEN
        RAISE EXCEPTION 'Nextcloud origin administrator commands cannot insert validation facts' USING ERRCODE='55000';
    END IF;

    SELECT revision.origin_id, definition.canonical_origin
      INTO target_row
      FROM carlina.nextcloud_origin_revisions AS revision
      JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id
     WHERE revision.origin_revision_id=command_row.target_origin_revision_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Nextcloud origin command target is missing' USING ERRCODE='55000';
    END IF;

    SELECT count(*) INTO current_membership_count
      FROM carlina.nextcloud_origin_authority_memberships AS membership
     WHERE membership.authority_generation=result_row.authority_generation;
    SELECT count(*) INTO matching_membership_count
      FROM carlina.nextcloud_origin_authority_memberships AS membership
      JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
        ON lifecycle_head.origin_id=membership.origin_id
       AND lifecycle_head.canonical_origin=membership.canonical_origin
       AND lifecycle_head.lifecycle_revision_id=membership.lifecycle_revision_id
       AND lifecycle_head.lifecycle_generation=membership.lifecycle_generation
       AND lifecycle_head.state=membership.state
     WHERE membership.authority_generation=result_row.authority_generation;
    SELECT count(*), carlina.nextcloud_origin_authority_digest_v1(COALESCE(string_agg(
        membership.canonical_origin || E'\n' || membership.lifecycle_revision_id::text || E'\n' || membership.state,
        E'\n' ORDER BY membership.canonical_origin), ''))
      INTO member_count, expected_digest
      FROM carlina.nextcloud_origin_authority_memberships AS membership
     WHERE membership.authority_generation=result_row.authority_generation;
    SELECT count(*) INTO current_head_count FROM carlina.nextcloud_origin_lifecycle_heads;
    SELECT count(*) INTO matching_head_count
      FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
      JOIN carlina.nextcloud_origin_authority_memberships AS membership
        ON membership.authority_generation=result_row.authority_generation
       AND membership.origin_id=lifecycle_head.origin_id
       AND membership.canonical_origin=lifecycle_head.canonical_origin
       AND membership.lifecycle_revision_id=lifecycle_head.lifecycle_revision_id
       AND membership.lifecycle_generation=lifecycle_head.lifecycle_generation
       AND membership.state=lifecycle_head.state;
    IF current_membership_count > 64 OR current_membership_count <> current_head_count
       OR matching_membership_count <> current_membership_count
       OR result_row.authority_digest <> expected_digest
       OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_generations AS generation
            WHERE generation.command_id=proof_command_id
              AND generation.xmin::text::xid8=pg_current_xact_id()) <> 1
       OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships AS membership
            WHERE membership.command_id=proof_command_id
              AND membership.xmin::text::xid8=pg_current_xact_id()) <> current_membership_count
       OR (SELECT count(*)
             FROM carlina.nextcloud_origin_authority_generations AS generation
             WHERE generation.authority_generation=result_row.authority_generation
               AND generation.authority_generation_id=result_row.authority_generation_id
               AND generation.authority_digest=result_row.authority_digest
               AND generation.authority_digest=expected_digest
               AND generation.predecessor_authority_generation=command_row.expected_authority_generation
               AND generation.command_id=proof_command_id
               AND generation.xmin::text::xid8=pg_current_xact_id()) <> 1
       OR NOT EXISTS (
            SELECT 1 FROM carlina.nextcloud_origin_authority_generations AS predecessor
             WHERE predecessor.authority_generation=command_row.expected_authority_generation
               AND predecessor.authority_generation_id=command_row.expected_authority_generation_id
               AND predecessor.authority_digest=command_row.expected_authority_digest)
       OR matching_head_count <> current_membership_count THEN
        RAISE EXCEPTION 'Nextcloud origin authority snapshot is incomplete or inconsistent' USING ERRCODE='55000';
    END IF;

    IF command_row.command='stage' THEN
        IF (SELECT count(*) FROM carlina.nextcloud_origin_definitions AS definition WHERE definition.command_id=proof_command_id AND definition.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_definitions AS definition WHERE definition.canonical_origin=target_row.canonical_origin) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_revisions AS revision WHERE revision.command_id=proof_command_id AND revision.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses AS witness WHERE witness.command_id=proof_command_id AND witness.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle WHERE lifecycle.command_id=proof_command_id AND lifecycle.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head WHERE lifecycle_head.command_id=proof_command_id AND lifecycle_head.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR target_row.canonical_origin IS DISTINCT FROM command_row.stage_canonical_origin
           OR EXISTS (SELECT 1 FROM carlina.nextcloud_origin_authority_memberships AS old_member WHERE old_member.authority_generation=command_row.expected_authority_generation AND old_member.canonical_origin=target_row.canonical_origin)
           OR NOT EXISTS (SELECT 1 FROM carlina.nextcloud_origin_definitions AS definition WHERE definition.command_id=proof_command_id AND definition.origin_id=target_row.origin_id AND definition.canonical_origin=target_row.canonical_origin AND definition.network_policy=command_row.stage_network_policy)
           OR NOT EXISTS (SELECT 1 FROM carlina.nextcloud_origin_revisions AS revision WHERE revision.command_id=proof_command_id AND revision.origin_revision_id=command_row.target_origin_revision_id AND revision.origin_id=target_row.origin_id AND revision.predecessor_origin_revision_id IS NULL AND revision.provenance='administrator')
           OR NOT EXISTS (SELECT 1 FROM carlina.nextcloud_origin_pin_witnesses AS witness WHERE witness.command_id=proof_command_id AND witness.origin_revision_id=command_row.target_origin_revision_id AND witness.origin_id=target_row.origin_id AND witness.canonical_origin=target_row.canonical_origin)
           OR NOT EXISTS (SELECT 1 FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle WHERE lifecycle.command_id=proof_command_id AND lifecycle.lifecycle_revision_id=result_row.target_lifecycle_revision_id AND lifecycle.origin_revision_id=command_row.target_origin_revision_id AND lifecycle.state='staged' AND lifecycle.validation_state='unvalidated' AND lifecycle.validation_fact_id IS NULL AND lifecycle.validation_fact_state IS NULL AND lifecycle.predecessor_lifecycle_revision_id IS NULL)
           OR member_count <> (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=command_row.expected_authority_generation) + 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships AS member WHERE member.authority_generation=result_row.authority_generation AND member.command_id=proof_command_id AND member.xmin::text::xid8=pg_current_xact_id()) <> member_count
           OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships AS member WHERE member.authority_generation=result_row.authority_generation AND NOT EXISTS (SELECT 1 FROM carlina.nextcloud_origin_authority_memberships AS old_member WHERE old_member.authority_generation=command_row.expected_authority_generation AND old_member.origin_id=member.origin_id AND old_member.canonical_origin=member.canonical_origin AND old_member.lifecycle_revision_id=member.lifecycle_revision_id AND old_member.lifecycle_generation=member.lifecycle_generation AND old_member.state=member.state)) <> 1 THEN
            RAISE EXCEPTION 'Nextcloud origin stage proof is invalid' USING ERRCODE='55000';
        END IF;
    ELSE
        IF (SELECT count(*) FROM carlina.nextcloud_origin_definitions AS definition WHERE definition.command_id=proof_command_id AND definition.xmin::text::xid8=pg_current_xact_id()) <> 0
           OR (SELECT count(*) FROM carlina.nextcloud_origin_revisions AS revision WHERE revision.command_id=proof_command_id AND revision.xmin::text::xid8=pg_current_xact_id()) <> 0
           OR (SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses AS witness WHERE witness.command_id=proof_command_id AND witness.xmin::text::xid8=pg_current_xact_id()) <> 0
           OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle WHERE lifecycle.command_id=proof_command_id AND lifecycle.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head WHERE lifecycle_head.command_id=proof_command_id AND lifecycle_head.xmin::text::xid8=pg_current_xact_id()) <> 1
           OR (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships AS member WHERE member.authority_generation=result_row.authority_generation AND member.command_id=proof_command_id AND member.xmin::text::xid8=pg_current_xact_id()) <> member_count
           OR member_count <> (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=command_row.expected_authority_generation) THEN
            RAISE EXCEPTION 'Nextcloud origin lifecycle command counts are invalid' USING ERRCODE='55000';
        END IF;
        SELECT count(*) INTO changed_count
          FROM carlina.nextcloud_origin_authority_memberships AS old_member
          JOIN carlina.nextcloud_origin_authority_memberships AS member
            ON member.authority_generation=result_row.authority_generation
           AND member.origin_id=old_member.origin_id
         WHERE old_member.authority_generation=command_row.expected_authority_generation
           AND (member.canonical_origin IS DISTINCT FROM old_member.canonical_origin
             OR member.lifecycle_revision_id IS DISTINCT FROM old_member.lifecycle_revision_id
             OR member.lifecycle_generation IS DISTINCT FROM old_member.lifecycle_generation
             OR member.state IS DISTINCT FROM old_member.state);
        SELECT count(*) INTO target_changed_count
          FROM carlina.nextcloud_origin_authority_memberships AS member
         WHERE member.authority_generation=result_row.authority_generation
           AND member.origin_id=(SELECT origin_id FROM carlina.nextcloud_origin_revisions WHERE origin_revision_id=command_row.target_origin_revision_id);
        IF changed_count <> 1 OR target_changed_count <> 1
           OR EXISTS (
                SELECT 1
                  FROM carlina.nextcloud_origin_authority_memberships AS old_member
                  JOIN carlina.nextcloud_origin_authority_memberships AS member
                    ON member.authority_generation=result_row.authority_generation
                   AND member.origin_id=old_member.origin_id
                 WHERE old_member.authority_generation=command_row.expected_authority_generation
                   AND old_member.origin_id<>(SELECT origin_id FROM carlina.nextcloud_origin_revisions WHERE origin_revision_id=command_row.target_origin_revision_id)
                   AND (member.canonical_origin IS DISTINCT FROM old_member.canonical_origin
                     OR member.lifecycle_revision_id IS DISTINCT FROM old_member.lifecycle_revision_id
                     OR member.lifecycle_generation IS DISTINCT FROM old_member.lifecycle_generation
                     OR member.state IS DISTINCT FROM old_member.state))
           OR NOT EXISTS (
                SELECT 1
                  FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
                  JOIN carlina.nextcloud_origin_lifecycle_revisions AS predecessor
                    ON predecessor.lifecycle_revision_id=lifecycle.predecessor_lifecycle_revision_id
                 WHERE lifecycle.command_id=proof_command_id
                   AND lifecycle.lifecycle_revision_id=result_row.target_lifecycle_revision_id
                   AND lifecycle.origin_revision_id=command_row.target_origin_revision_id
                   AND lifecycle.lifecycle_generation=result_row.target_lifecycle_generation
                   AND predecessor.lifecycle_generation=command_row.previous_lifecycle_generation
                   AND predecessor.state=command_row.previous_lifecycle_state
                   AND lifecycle.validation_state=predecessor.validation_state
                   AND lifecycle.validation_fact_id IS NOT DISTINCT FROM predecessor.validation_fact_id
                   AND lifecycle.validation_fact_state IS NOT DISTINCT FROM predecessor.validation_fact_state
                   AND ((command_row.command='pause' AND predecessor.state IN ('active','staged') AND lifecycle.state='paused')
                     OR (command_row.command='resume' AND predecessor.state='paused' AND lifecycle.state='active'
                       AND (lifecycle.validation_state='validated'
                         OR (lifecycle.validation_state='unvalidated_bootstrap' AND EXISTS (SELECT 1 FROM carlina.installation AS installation WHERE installation.singleton AND installation.nextcloud_runtime_revision_id=lifecycle.origin_revision_id AND installation.nextcloud_runtime_origin=target_row.canonical_origin AND installation.nextcloud_runtime_generation>0)))))
           ) THEN
            RAISE EXCEPTION 'Nextcloud origin lifecycle transition proof is invalid' USING ERRCODE='55000';
        END IF;
    END IF;

    IF NOT EXISTS (
        SELECT 1
          FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
          JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
            ON lifecycle_head.origin_id=lifecycle.origin_id
           AND lifecycle_head.lifecycle_revision_id=lifecycle.lifecycle_revision_id
           AND lifecycle_head.lifecycle_generation=lifecycle.lifecycle_generation
           AND lifecycle_head.state=lifecycle.state
          JOIN carlina.nextcloud_origin_authority_memberships AS membership
            ON membership.authority_generation=result_row.authority_generation
           AND membership.origin_id=lifecycle_head.origin_id
           AND membership.canonical_origin=lifecycle_head.canonical_origin
           AND membership.lifecycle_revision_id=lifecycle_head.lifecycle_revision_id
           AND membership.lifecycle_generation=lifecycle_head.lifecycle_generation
           AND membership.state=lifecycle_head.state
         WHERE lifecycle.lifecycle_revision_id=result_row.target_lifecycle_revision_id
           AND lifecycle.origin_revision_id=command_row.target_origin_revision_id
           AND lifecycle.lifecycle_generation=result_row.target_lifecycle_generation
           AND lifecycle.state=result_row.target_state
    ) THEN
        RAISE EXCEPTION 'Nextcloud origin command result does not match the target lifecycle' USING ERRCODE='55000';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM carlina.validate_nextcloud_origin_command_proof(NEW.command_id);
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.reject_nextcloud_origin_command_validation_fact()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.nextcloud_origin_commands AS command WHERE command.xmin::text::xid8=pg_current_xact_id()) THEN
        RAISE EXCEPTION 'Nextcloud origin administrator commands cannot insert validation facts' USING ERRCODE='55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.reject_nextcloud_origin_command_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin commands are immutable' USING ERRCODE='55000';
END;
$$;

-- Replace schema-66's temporary all-write guards only for publication heads.
-- Immutable history continues to reject UPDATE/DELETE/TRUNCATE as before;
-- their INSERT facts are now commit-validated against the command/audit pair.
DROP TRIGGER nextcloud_origin_lifecycle_heads_reject_mutation ON carlina.nextcloud_origin_lifecycle_heads;
DROP TRIGGER nextcloud_origin_authority_memberships_reject_mutation ON carlina.nextcloud_origin_authority_memberships;
DROP TRIGGER nextcloud_origin_authority_head_reject_mutation ON carlina.nextcloud_origin_authority_head;
CREATE TRIGGER nextcloud_origin_lifecycle_heads_reject_delete BEFORE DELETE ON carlina.nextcloud_origin_lifecycle_heads FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_memberships_reject_update BEFORE UPDATE ON carlina.nextcloud_origin_authority_memberships FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_memberships_reject_delete BEFORE DELETE ON carlina.nextcloud_origin_authority_memberships FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_head_reject_delete BEFORE DELETE ON carlina.nextcloud_origin_authority_head FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_authority_head_mutation();

CREATE CONSTRAINT TRIGGER nextcloud_origin_definitions_command_link AFTER INSERT ON carlina.nextcloud_origin_definitions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_revisions_command_link AFTER INSERT ON carlina.nextcloud_origin_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_lifecycle_revisions_command_link AFTER INSERT ON carlina.nextcloud_origin_lifecycle_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_pin_witnesses_command_link AFTER INSERT ON carlina.nextcloud_origin_pin_witnesses DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_lifecycle_heads_command_link AFTER INSERT OR UPDATE ON carlina.nextcloud_origin_lifecycle_heads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_authority_generations_command_link AFTER INSERT ON carlina.nextcloud_origin_authority_generations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_authority_memberships_command_link AFTER INSERT ON carlina.nextcloud_origin_authority_memberships DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_authority_head_command_link AFTER UPDATE ON carlina.nextcloud_origin_authority_head DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_authority_head_snapshot AFTER UPDATE ON carlina.nextcloud_origin_authority_head DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot();
CREATE CONSTRAINT TRIGGER nextcloud_origin_commands_proof AFTER INSERT ON carlina.nextcloud_origin_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_authority_snapshot();
CREATE CONSTRAINT TRIGGER nextcloud_origin_command_results_link AFTER INSERT ON carlina.nextcloud_origin_command_results DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_nextcloud_origin_command_link();
CREATE CONSTRAINT TRIGGER nextcloud_origin_validation_facts_command_reject AFTER INSERT ON carlina.nextcloud_origin_validation_facts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_command_validation_fact();
CREATE TRIGGER nextcloud_origin_commands_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_commands FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_command_mutation();
CREATE TRIGGER nextcloud_origin_commands_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_commands FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_command_mutation();
CREATE TRIGGER nextcloud_origin_command_results_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_command_results FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_command_mutation();
CREATE TRIGGER nextcloud_origin_command_results_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_command_results FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_command_mutation();

COMMENT ON TABLE carlina.nextcloud_origin_commands IS
    'Immutable serializable administrator command witnesses for schema-68 local stage/pause/resume. Remote validation and activation remain separate.';
