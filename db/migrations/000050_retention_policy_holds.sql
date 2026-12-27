-- Phase 2D: retention eligibility authority only. This migration deliberately
-- creates neither a purge command nor a worker, scheduler, remote call, blob
-- deletion, deadline projection, or browser-visible reason.

CREATE TABLE carlina.retention_library_policy_revisions (
    policy_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    generation bigint NOT NULL,
    eligibility_enabled boolean NOT NULL,
    retention_days smallint NOT NULL DEFAULT 30,
    supersedes_policy_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT retention_library_policy_generation CHECK(generation>0),
    CONSTRAINT retention_library_policy_days CHECK(retention_days=30),
    CONSTRAINT retention_library_policy_request CHECK(request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT retention_library_policy_key CHECK(idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT retention_library_policy_digest CHECK(command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT retention_library_policy_actor_fk FOREIGN KEY(created_by_session_id,created_by_user_id) REFERENCES carlina.sessions(session_id,user_id),
    CONSTRAINT retention_library_policy_identity UNIQUE(policy_revision_id,library_id),
    CONSTRAINT retention_library_policy_generation_unique UNIQUE(library_id,generation),
    CONSTRAINT retention_library_policy_replay UNIQUE(library_id,created_by_user_id,idempotency_key),
    CONSTRAINT retention_library_policy_supersedes_fk FOREIGN KEY(supersedes_policy_revision_id,library_id) REFERENCES carlina.retention_library_policy_revisions(policy_revision_id,library_id) DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE carlina.retention_library_policy_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    head_policy_revision_id uuid,
    eligibility_enabled boolean NOT NULL DEFAULT TRUE,
    retention_days smallint NOT NULL DEFAULT 30,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT retention_library_policy_state_generation CHECK(generation>=0),
    CONSTRAINT retention_library_policy_state_days CHECK(retention_days=30),
    CONSTRAINT retention_library_policy_state_head_fk FOREIGN KEY(head_policy_revision_id,library_id) REFERENCES carlina.retention_library_policy_revisions(policy_revision_id,library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT retention_library_policy_state_shape CHECK((generation=0 AND head_policy_revision_id IS NULL) OR (generation>0 AND head_policy_revision_id IS NOT NULL))
);

CREATE TABLE carlina.asset_retention_hold_revisions (
    hold_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    closed_reason_category text,
    supersedes_hold_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_retention_hold_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT asset_retention_hold_revision_fk FOREIGN KEY(observed_revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id) ON DELETE RESTRICT,
    CONSTRAINT asset_retention_hold_generation CHECK(generation>0),
    CONSTRAINT asset_retention_hold_operation CHECK(operation IN ('apply','release')),
    CONSTRAINT asset_retention_hold_closed_reason CHECK((operation='apply' AND closed_reason_category IS NULL) OR (operation='release' AND closed_reason_category='administrative')),
    CONSTRAINT asset_retention_hold_request CHECK(request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT asset_retention_hold_key CHECK(idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT asset_retention_hold_digest CHECK(command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT asset_retention_hold_actor_fk FOREIGN KEY(created_by_session_id,created_by_user_id) REFERENCES carlina.sessions(session_id,user_id),
    CONSTRAINT asset_retention_hold_identity UNIQUE(hold_revision_id,asset_id,library_id),
    CONSTRAINT asset_retention_hold_generation_unique UNIQUE(asset_id,generation),
    CONSTRAINT asset_retention_hold_replay UNIQUE(asset_id,created_by_user_id,idempotency_key),
    CONSTRAINT asset_retention_hold_supersedes_fk FOREIGN KEY(supersedes_hold_revision_id,asset_id,library_id) REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE carlina.asset_retention_hold_states (
    asset_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 0,
    head_hold_revision_id uuid,
    held boolean NOT NULL DEFAULT FALSE,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_retention_hold_state_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT asset_retention_hold_state_generation CHECK(generation>=0),
    CONSTRAINT asset_retention_hold_state_head_fk FOREIGN KEY(head_hold_revision_id,asset_id,library_id) REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT asset_retention_hold_state_shape CHECK((generation=0 AND head_hold_revision_id IS NULL AND NOT held) OR (generation>0 AND head_hold_revision_id IS NOT NULL))
);

-- This event is a private append-only proof that a retention head and the
-- Trash cursor generation moved atomically. It contains no deadline or free
-- text reason; the policy remains a fixed 30-day eligibility rule.
CREATE TABLE carlina.retention_projection_events (
    retention_projection_event_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    asset_id uuid,
    event_kind text NOT NULL,
    policy_revision_id uuid,
    hold_revision_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT retention_projection_event_kind CHECK(event_kind IN ('policy','hold')),
    CONSTRAINT retention_projection_event_shape CHECK((event_kind='policy' AND asset_id IS NULL AND policy_revision_id IS NOT NULL AND hold_revision_id IS NULL) OR (event_kind='hold' AND asset_id IS NOT NULL AND policy_revision_id IS NULL AND hold_revision_id IS NOT NULL)),
    CONSTRAINT retention_projection_event_policy_fk FOREIGN KEY(policy_revision_id,library_id) REFERENCES carlina.retention_library_policy_revisions(policy_revision_id,library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT retention_projection_event_hold_fk FOREIGN KEY(hold_revision_id,asset_id,library_id) REFERENCES carlina.asset_retention_hold_revisions(hold_revision_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX retention_projection_events_library_xid ON carlina.retention_projection_events(library_id,created_at DESC);

CREATE FUNCTION carlina.reject_retention_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND (
    ((to_jsonb(OLD)->>'library_id') IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=(to_jsonb(OLD)->>'library_id')::uuid)) OR
    ((to_jsonb(OLD)->>'asset_id') IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.assets WHERE asset_id=(to_jsonb(OLD)->>'asset_id')::uuid AND library_id=(to_jsonb(OLD)->>'library_id')::uuid))
  ) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'retention history and state may not be rewritten directly' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER retention_library_policy_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.retention_library_policy_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER asset_retention_hold_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.asset_retention_hold_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER retention_projection_events_immutable BEFORE UPDATE OR DELETE ON carlina.retention_projection_events FOR EACH ROW EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER retention_library_policy_states_delete_guard BEFORE DELETE ON carlina.retention_library_policy_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE TRIGGER asset_retention_hold_states_delete_guard BEFORE DELETE ON carlina.asset_retention_hold_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_retention_rewrite();
CREATE FUNCTION carlina.reject_retention_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'retention authority tables may not be truncated' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER retention_library_policy_revisions_truncate_guard BEFORE TRUNCATE ON carlina.retention_library_policy_revisions EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE TRIGGER retention_library_policy_states_truncate_guard BEFORE TRUNCATE ON carlina.retention_library_policy_states EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE TRIGGER asset_retention_hold_revisions_truncate_guard BEFORE TRUNCATE ON carlina.asset_retention_hold_revisions EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE TRIGGER asset_retention_hold_states_truncate_guard BEFORE TRUNCATE ON carlina.asset_retention_hold_states EXECUTE FUNCTION carlina.reject_retention_truncate();
CREATE TRIGGER retention_projection_events_truncate_guard BEFORE TRUNCATE ON carlina.retention_projection_events EXECUTE FUNCTION carlina.reject_retention_truncate();

CREATE FUNCTION carlina.validate_retention_library_policy_state() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE CONSTRAINT TRIGGER retention_library_policy_states_valid AFTER INSERT OR UPDATE ON carlina.retention_library_policy_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_retention_library_policy_state();

CREATE FUNCTION carlina.validate_asset_retention_hold_state() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE CONSTRAINT TRIGGER asset_retention_hold_states_valid AFTER INSERT OR UPDATE ON carlina.asset_retention_hold_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_retention_hold_state();

CREATE FUNCTION carlina.validate_retention_policy_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE s carlina.retention_library_policy_states%ROWTYPE;
BEGIN
  SELECT * INTO s FROM carlina.retention_library_policy_states WHERE library_id=NEW.library_id;
  IF s.library_id IS NULL OR s.generation<>NEW.generation OR s.head_policy_revision_id<>NEW.policy_revision_id THEN RAISE EXCEPTION 'retention policy revision requires exact state head publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER retention_library_policy_revisions_valid AFTER INSERT ON carlina.retention_library_policy_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_retention_policy_revision();

CREATE FUNCTION carlina.validate_retention_hold_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE s carlina.asset_retention_hold_states%ROWTYPE;
BEGIN
  SELECT * INTO s FROM carlina.asset_retention_hold_states WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id;
  IF s.asset_id IS NULL OR s.generation<>NEW.generation OR s.head_hold_revision_id<>NEW.hold_revision_id THEN RAISE EXCEPTION 'retention hold revision requires exact state head publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER asset_retention_hold_revisions_valid AFTER INSERT ON carlina.asset_retention_hold_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_retention_hold_revision();

CREATE FUNCTION carlina.validate_retention_projection_event() RETURNS trigger LANGUAGE plpgsql AS $$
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
          AND so.mutation_id=intent.mutation_id AND so.mutation_generation=a.lifecycle_generation AND NOT so.is_collection
          AND ((a.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND intent.operation='trash' AND intent.execution_generation+1=a.lifecycle_generation))
          AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND decision.action='include'
        FOR SHARE OF a,r,b,sa,so,sb,sg,ca,owner_user,owner_membership,credential,policy,decision,intent;
    END IF;
    IF target_live IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'retention hold publication requires exact current Trash source authority' USING ERRCODE='23514'; END IF;
  END IF;
  IF actor_user IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=s.user_id WHERE s.session_id=actor_session AND s.user_id=actor_user AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner' FOR SHARE OF s,u,m) THEN RAISE EXCEPTION 'retention publication requires live owner session authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=actor_user AND a.actor_session_id=actor_session AND a.library_id=NEW.library_id AND a.event_type=event_type_name AND a.subject_type='retention' AND a.subject_id=subject AND a.outcome='success' AND (a.details->>'generation')=g::text AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'retention publication requires matching same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER retention_projection_events_valid AFTER INSERT ON carlina.retention_projection_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_retention_projection_event();

-- Retention heads affect the safe Trash status projection, so they use the
-- existing per-library cursor authority. Lifecycle is no longer its sole
-- permitted same-transaction cause.
CREATE OR REPLACE FUNCTION carlina.validate_trash_library_projection_event_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='UPDATE' AND NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id())
     AND NOT EXISTS(SELECT 1 FROM carlina.retention_projection_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'trash library projection requires same-transaction lifecycle or retention event' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.seed_retention_policy_after_library_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO carlina.retention_library_policy_states(library_id) VALUES(NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER libraries_retention_policy_seed AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.seed_retention_policy_after_library_insert();
INSERT INTO carlina.retention_library_policy_states(library_id) SELECT library_id FROM carlina.libraries ON CONFLICT DO NOTHING;

CREATE FUNCTION carlina.seed_retention_hold_after_asset_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO carlina.asset_retention_hold_states(asset_id,library_id) VALUES(NEW.asset_id,NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER assets_retention_hold_seed AFTER INSERT ON carlina.assets FOR EACH ROW EXECUTE FUNCTION carlina.seed_retention_hold_after_asset_insert();
INSERT INTO carlina.asset_retention_hold_states(asset_id,library_id) SELECT asset_id,library_id FROM carlina.assets ON CONFLICT DO NOTHING;

COMMENT ON TABLE carlina.retention_library_policy_states IS 'Fixed 30-day managed-original eligibility policy state; it does not authorize deletion or expose a deadline.';
COMMENT ON TABLE carlina.asset_retention_hold_states IS 'Logical-asset retention hold head; it blocks eligibility but never performs a purge.';
