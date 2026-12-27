-- Schema 42: collaborative library-owned favorite/rating authority.
-- This intentionally does not alter schema 37's private user preferences.

CREATE TABLE carlina.library_asset_preference_revisions (
    library_asset_preference_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    favorite boolean NOT NULL,
    rating smallint,
    supersedes_revision_id uuid,
    restores_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id),
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT library_asset_preference_revisions_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT library_asset_preference_revisions_observed_fk FOREIGN KEY(observed_revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id),
    CONSTRAINT library_asset_preference_revisions_actor_session_fk FOREIGN KEY(created_by_session_id,created_by_user_id) REFERENCES carlina.sessions(session_id,user_id),
    CONSTRAINT library_asset_preference_revisions_generation_positive CHECK(generation>0),
    CONSTRAINT library_asset_preference_revisions_operation CHECK(operation IN ('set','clear','restore')),
    CONSTRAINT library_asset_preference_revisions_rating CHECK(rating IS NULL OR rating BETWEEN 1 AND 5),
    CONSTRAINT library_asset_preference_revisions_shape CHECK((operation='set' AND (favorite OR rating IS NOT NULL) AND restores_revision_id IS NULL) OR (operation='clear' AND NOT favorite AND rating IS NULL AND restores_revision_id IS NULL) OR (operation='restore' AND restores_revision_id IS NOT NULL)),
    CONSTRAINT library_asset_preference_revisions_request CHECK(request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT library_asset_preference_revisions_key CHECK(idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT library_asset_preference_revisions_digest CHECK(command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT library_asset_preference_revisions_identity UNIQUE(library_asset_preference_revision_id,asset_id,library_id),
    CONSTRAINT library_asset_preference_revisions_generation UNIQUE(asset_id,generation),
    CONSTRAINT library_asset_preference_revisions_supersedes_fk FOREIGN KEY(supersedes_revision_id,asset_id,library_id) REFERENCES carlina.library_asset_preference_revisions(library_asset_preference_revision_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT library_asset_preference_revisions_restores_fk FOREIGN KEY(restores_revision_id,asset_id,library_id) REFERENCES carlina.library_asset_preference_revisions(library_asset_preference_revision_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE UNIQUE INDEX library_asset_preference_revisions_replay ON carlina.library_asset_preference_revisions(asset_id,created_by_user_id,idempotency_key);
CREATE INDEX library_asset_preference_revisions_history ON carlina.library_asset_preference_revisions(asset_id,generation DESC,library_asset_preference_revision_id DESC);

CREATE TABLE carlina.library_asset_preference_states (
    asset_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 0,
    head_library_asset_preference_revision_id uuid,
    favorite boolean,
    rating smallint,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT library_asset_preference_states_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT library_asset_preference_states_generation CHECK(generation>=0),
    CONSTRAINT library_asset_preference_states_rating CHECK(rating IS NULL OR rating BETWEEN 1 AND 5),
    CONSTRAINT library_asset_preference_states_head_fk FOREIGN KEY(head_library_asset_preference_revision_id,asset_id,library_id) REFERENCES carlina.library_asset_preference_revisions(library_asset_preference_revision_id,asset_id,library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT library_asset_preference_states_shape CHECK((generation=0 AND head_library_asset_preference_revision_id IS NULL AND favorite IS NULL AND rating IS NULL) OR (generation>0 AND head_library_asset_preference_revision_id IS NOT NULL AND favorite IS NOT NULL))
);
CREATE INDEX library_asset_preference_states_favorite_current ON carlina.library_asset_preference_states(library_id,asset_id) WHERE favorite;
CREATE INDEX library_asset_preference_states_rating_current ON carlina.library_asset_preference_states(library_id,rating,asset_id) WHERE rating IS NOT NULL;

CREATE TABLE carlina.catalog_library_preference_projection_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_library_preference_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    CONSTRAINT catalog_library_preference_projection_states_generation CHECK(generation>=0)
);

CREATE FUNCTION carlina.reject_library_asset_preference_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'library asset preference history is immutable' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER library_asset_preference_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.library_asset_preference_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_library_asset_preference_mutation();
CREATE TRIGGER library_asset_preference_states_delete_guard BEFORE DELETE ON carlina.library_asset_preference_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_library_asset_preference_mutation();
CREATE TRIGGER catalog_library_preference_projection_states_delete_guard BEFORE DELETE ON carlina.catalog_library_preference_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_library_asset_preference_mutation();

CREATE FUNCTION carlina.validate_library_asset_preference_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE source_kind text;
DECLARE source_locked boolean;
BEGIN
  -- A source-backed publication locks every mutable witness it will trust.
  -- In particular this makes a Repeatable Read snapshot serialize/abort if a
  -- grant, binding, selection or credential was revoked after that snapshot.
  SELECT sb.kind INTO source_kind FROM carlina.source_assets sa JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE OF sa,sb;
  IF source_kind='nextcloud_dav' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_grant_id=sa.source_grant_id AND so.connector_account_id=sa.connector_account_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.nextcloud_source_grant_id=sg.source_grant_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.users su ON su.user_id=ca.user_id JOIN carlina.library_memberships smem ON smem.library_id=sa.library_id AND smem.user_id=ca.user_id JOIN carlina.connector_credentials cc ON cc.connector_account_id=ca.connector_account_id AND cc.secret_kind='app_password' WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sg.state='active' AND sb.state='active' AND sd.action='include' AND ca.state='active' AND su.state='active' AND smem.state='active' AND cc.state='active' FOR SHARE OF sa,so,sm,sg,sb,sp,sd,ca,su,smem,cc;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF source_kind='local_readonly' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.users su ON su.user_id=sb.created_by JOIN carlina.library_memberships smem ON smem.library_id=sb.library_id AND smem.user_id=sb.created_by WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sb.runtime_available AND sd.action='include' AND su.state='active' AND smem.state='active' AND smem.role IN ('owner','manager','contributor') FOR SHARE OF sa,so,sm,sb,sp,sd,su,smem;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='active' AND a.current_revision_id=NEW.observed_revision_id AND r.state='ready' AND b.state='available' AND b.purpose IN ('original','cache') AND ((NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id) AND b.purpose='original') OR EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id AND so.state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=a.current_revision_id AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sd.action='include')) FOR SHARE OF a,r,b) THEN RAISE EXCEPTION 'library preference publication must observe exact current ready deliverable source-visible revision' USING ERRCODE='23514'; END IF;
  IF NEW.generation=1 THEN IF NEW.supersedes_revision_id IS NOT NULL THEN RAISE EXCEPTION 'first library preference cannot supersede history' USING ERRCODE='23514'; END IF;
  ELSE SELECT * INTO prior FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.supersedes_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF prior.library_asset_preference_revision_id IS NULL OR prior.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'library preference predecessor must be adjacent' USING ERRCODE='23514'; END IF; END IF;
  IF NEW.operation='restore' THEN SELECT * INTO restored FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.restores_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF restored.library_asset_preference_revision_id IS NULL OR restored.generation>=NEW.generation OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN RAISE EXCEPTION 'library preference restore must clone older history' USING ERRCODE='23514'; END IF; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.library_asset_preference_states s WHERE s.asset_id=NEW.asset_id AND s.library_id=NEW.library_id AND s.generation>=NEW.generation) THEN RAISE EXCEPTION 'library preference revision requires state publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER library_asset_preference_revisions_valid AFTER INSERT ON carlina.library_asset_preference_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_asset_preference_revision();

CREATE FUNCTION carlina.validate_library_asset_preference_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE h carlina.library_asset_preference_revisions%ROWTYPE;
BEGIN
  IF TG_OP='INSERT' THEN IF NEW.generation<>0 OR NEW.head_library_asset_preference_revision_id IS NOT NULL OR NEW.favorite IS NOT NULL OR NEW.rating IS NOT NULL THEN RAISE EXCEPTION 'library preference state must initialize empty' USING ERRCODE='23514'; END IF; RETURN NEW; END IF;
  IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN RAISE EXCEPTION 'library preference state must advance one generation' USING ERRCODE='23514'; END IF;
  SELECT * INTO h FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.head_library_asset_preference_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
  IF h.library_asset_preference_revision_id IS NULL OR h.generation<>NEW.generation OR h.supersedes_revision_id IS DISTINCT FROM OLD.head_library_asset_preference_revision_id OR h.favorite IS DISTINCT FROM NEW.favorite OR h.rating IS DISTINCT FROM NEW.rating THEN RAISE EXCEPTION 'library preference state must equal adjacent immutable head' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER library_asset_preference_states_valid AFTER INSERT OR UPDATE ON carlina.library_asset_preference_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_asset_preference_state();

CREATE FUNCTION carlina.validate_catalog_library_preference_projection_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='INSERT' THEN IF NEW.generation<>0 OR NEW.last_library_preference_projection_xid<>'0'::xid8 THEN RAISE EXCEPTION 'library preference projection must initialize empty' USING ERRCODE='23514'; END IF;
  ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN RAISE EXCEPTION 'library preference projection must advance one generation' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER catalog_library_preference_projection_states_valid AFTER INSERT OR UPDATE ON carlina.catalog_library_preference_projection_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_catalog_library_preference_projection_state();
CREATE FUNCTION carlina.stamp_catalog_library_preference_projection_xid() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.last_library_preference_projection_xid:=pg_current_xact_id(); RETURN NEW; END; $$;
CREATE TRIGGER catalog_library_preference_projection_states_stamp_xid BEFORE UPDATE ON carlina.catalog_library_preference_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.stamp_catalog_library_preference_projection_xid();

CREATE FUNCTION carlina.validate_library_asset_preference_epoch_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.head_library_asset_preference_revision_id IS NOT DISTINCT FROM OLD.head_library_asset_preference_revision_id THEN RETURN NULL; END IF;
 IF NOT EXISTS(SELECT 1 FROM carlina.catalog_library_preference_projection_states e WHERE e.library_id=NEW.library_id AND e.last_library_preference_projection_xid=pg_current_xact_id()) THEN RAISE EXCEPTION 'library preference head requires same-transaction projection epoch' USING ERRCODE='23514'; END IF; RETURN NULL; END; $$;
CREATE CONSTRAINT TRIGGER library_asset_preference_states_epoch_link AFTER UPDATE OF head_library_asset_preference_revision_id ON carlina.library_asset_preference_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_asset_preference_epoch_link();

CREATE FUNCTION carlina.validate_library_asset_preference_publication_authority() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE epoch bigint;
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=s.user_id WHERE s.session_id=NEW.created_by_session_id AND s.user_id=NEW.created_by_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF s,u,m) THEN RAISE EXCEPTION 'library preference publication requires live contributor authority' USING ERRCODE='23514'; END IF;
 SELECT generation INTO epoch FROM carlina.catalog_library_preference_projection_states WHERE library_id=NEW.library_id;
 IF epoch IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=NEW.created_by_user_id AND a.actor_session_id=NEW.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='library_asset_preference.'||NEW.operation AND a.subject_type='library_asset_preference' AND a.subject_id=NEW.asset_id::text AND a.outcome='success' AND a.request_id=NEW.request_id AND a.details->>'operation'=NEW.operation AND a.details->>'generation'=NEW.generation::text AND a.details->>'catalog_library_preference_projection_generation'=epoch::text AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'library preference publication requires matching same-transaction audit' USING ERRCODE='23514'; END IF; RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER library_asset_preference_revisions_publication_authority AFTER INSERT ON carlina.library_asset_preference_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_asset_preference_publication_authority();

CREATE FUNCTION carlina.seed_catalog_library_preference_projection_after_library_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO carlina.catalog_library_preference_projection_states(library_id) VALUES(NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER libraries_catalog_library_preference_projection_seed AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.seed_catalog_library_preference_projection_after_library_insert();
INSERT INTO carlina.catalog_library_preference_projection_states(library_id) SELECT library_id FROM carlina.libraries ON CONFLICT DO NOTHING;

COMMENT ON TABLE carlina.library_asset_preference_revisions IS 'Append-only collaborative library-owned preference snapshots; separate from private user preferences.';
COMMENT ON TABLE carlina.catalog_library_preference_projection_states IS 'Monotonic per-library epoch for collaborative current preference catalog predicates.';
