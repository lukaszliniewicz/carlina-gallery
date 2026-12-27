-- Schema 63 keeps immutable inspected GPS, editable per-asset authority, and
-- the mutable Places projection deliberately separate.
CREATE TABLE carlina.asset_revision_location_facts (
    revision_id uuid PRIMARY KEY,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source_revision text NOT NULL,
    point geometry(Point, 4326) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_revision_location_facts_revision_library_fk FOREIGN KEY (revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT asset_revision_location_facts_revision_asset_fk FOREIGN KEY (revision_id, asset_id) REFERENCES carlina.asset_revisions (revision_id, asset_id),
    CONSTRAINT asset_revision_location_facts_source_revision_format CHECK (source_revision ~ '^[a-z][a-z0-9._:-]{0,199}$'),
    CONSTRAINT asset_revision_location_facts_point_shape CHECK (NOT ST_IsEmpty(point) AND ST_IsValid(point) AND GeometryType(point) = 'POINT' AND ST_SRID(point) = 4326 AND ST_X(point) BETWEEN -180.0 AND 180.0 AND ST_Y(point) BETWEEN -90.0 AND 90.0)
);

CREATE FUNCTION carlina.reject_asset_revision_location_fact_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'asset revision location facts are immutable' USING ERRCODE = '55000'; END;
$$;
CREATE TRIGGER asset_revision_location_facts_immutable BEFORE UPDATE OR DELETE ON carlina.asset_revision_location_facts FOR EACH ROW EXECUTE FUNCTION carlina.reject_asset_revision_location_fact_mutation();

CREATE TABLE carlina.asset_location_authority_revisions (
    authority_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    coordinate_mode text NOT NULL,
    manual_point geometry(Point, 4326),
    release_policy text NOT NULL,
    observed_revision_id uuid NOT NULL,
    supersedes_authority_revision_id uuid,
    restores_authority_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id),
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions(session_id),
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_location_authority_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets(asset_id, library_id),
    CONSTRAINT asset_location_authority_revisions_observed_library_fk FOREIGN KEY (observed_revision_id, library_id) REFERENCES carlina.asset_revisions(revision_id, library_id),
    CONSTRAINT asset_location_authority_revisions_observed_asset_fk FOREIGN KEY (observed_revision_id, asset_id) REFERENCES carlina.asset_revisions(revision_id, asset_id),
    CONSTRAINT asset_location_authority_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT asset_location_authority_revisions_operation CHECK (operation IN ('set','source','restore')),
    CONSTRAINT asset_location_authority_revisions_mode CHECK (coordinate_mode IN ('source','manual')),
    CONSTRAINT asset_location_authority_revisions_release CHECK (release_policy IN ('exact','coarse','hidden')),
    CONSTRAINT asset_location_authority_revisions_manual_shape CHECK ((coordinate_mode='manual' AND manual_point IS NOT NULL) OR (coordinate_mode='source' AND manual_point IS NULL)),
    CONSTRAINT asset_location_authority_revisions_point_shape CHECK (manual_point IS NULL OR (NOT ST_IsEmpty(manual_point) AND ST_IsValid(manual_point) AND GeometryType(manual_point)='POINT' AND ST_SRID(manual_point)=4326 AND ST_X(manual_point) BETWEEN -180.0 AND 180.0 AND ST_Y(manual_point) BETWEEN -90.0 AND 90.0)),
    CONSTRAINT asset_location_authority_revisions_request_format CHECK (request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128),
    CONSTRAINT asset_location_authority_revisions_idempotency_format CHECK (length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key=btrim(idempotency_key) AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT asset_location_authority_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT asset_location_authority_revisions_identity UNIQUE(authority_revision_id,asset_id,library_id),
    CONSTRAINT asset_location_authority_revisions_generation UNIQUE(asset_id,generation),
    CONSTRAINT asset_location_authority_revisions_predecessor_fk FOREIGN KEY (supersedes_authority_revision_id,asset_id,library_id) REFERENCES carlina.asset_location_authority_revisions(authority_revision_id,asset_id,library_id),
    CONSTRAINT asset_location_authority_revisions_restore_fk FOREIGN KEY (restores_authority_revision_id,asset_id,library_id) REFERENCES carlina.asset_location_authority_revisions(authority_revision_id,asset_id,library_id)
);
CREATE UNIQUE INDEX asset_location_authority_revisions_replay ON carlina.asset_location_authority_revisions(created_by_user_id,asset_id,idempotency_key);
CREATE INDEX asset_location_authority_revisions_history ON carlina.asset_location_authority_revisions(asset_id,generation DESC,authority_revision_id DESC);

CREATE FUNCTION carlina.validate_asset_location_authority_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior_generation bigint; target carlina.asset_location_authority_revisions%ROWTYPE;
BEGIN
  IF NEW.generation=1 THEN
    IF NEW.supersedes_authority_revision_id IS NOT NULL THEN RAISE EXCEPTION 'first location authority cannot supersede history' USING ERRCODE='23514'; END IF;
  ELSE
    SELECT generation INTO prior_generation FROM carlina.asset_location_authority_revisions WHERE authority_revision_id=NEW.supersedes_authority_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    IF prior_generation IS NULL OR prior_generation <> NEW.generation-1 THEN RAISE EXCEPTION 'location authority predecessor generation mismatch' USING ERRCODE='23514'; END IF;
  END IF;
  IF NEW.operation='set' THEN
    IF NEW.coordinate_mode <> 'manual' OR NEW.restores_authority_revision_id IS NOT NULL THEN RAISE EXCEPTION 'location set must be manual' USING ERRCODE='23514'; END IF;
  ELSIF NEW.operation='source' THEN
    IF NEW.coordinate_mode <> 'source' OR NEW.restores_authority_revision_id IS NOT NULL THEN RAISE EXCEPTION 'location source must clear manual point' USING ERRCODE='23514'; END IF;
  ELSE
    SELECT * INTO target FROM carlina.asset_location_authority_revisions WHERE authority_revision_id=NEW.restores_authority_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    IF target.authority_revision_id IS NULL OR NEW.coordinate_mode IS DISTINCT FROM target.coordinate_mode OR NEW.manual_point IS DISTINCT FROM target.manual_point OR NEW.release_policy IS DISTINCT FROM target.release_policy THEN RAISE EXCEPTION 'location restore must clone its source' USING ERRCODE='23514'; END IF;
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER asset_location_authority_revisions_valid BEFORE INSERT ON carlina.asset_location_authority_revisions FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_location_authority_revision();
CREATE FUNCTION carlina.reject_asset_location_authority_revision_mutation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'location authority revisions are immutable' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER asset_location_authority_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.asset_location_authority_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_asset_location_authority_revision_mutation();

CREATE TABLE carlina.asset_location_authority_states (
  asset_id uuid PRIMARY KEY,
  library_id uuid NOT NULL,
  generation bigint NOT NULL DEFAULT 0,
  head_authority_revision_id uuid,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT asset_location_authority_states_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
  CONSTRAINT asset_location_authority_states_generation CHECK(generation>=0),
  CONSTRAINT asset_location_authority_states_head_fk FOREIGN KEY(head_authority_revision_id,asset_id,library_id) REFERENCES carlina.asset_location_authority_revisions(authority_revision_id,asset_id,library_id),
  CONSTRAINT asset_location_authority_states_shape CHECK ((generation=0 AND head_authority_revision_id IS NULL) OR (generation>0 AND head_authority_revision_id IS NOT NULL)),
  CONSTRAINT asset_location_authority_states_identity UNIQUE(asset_id,library_id)
);
CREATE FUNCTION carlina.validate_asset_location_authority_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE head_generation bigint;
BEGIN
  IF NEW.head_authority_revision_id IS NOT NULL THEN SELECT generation INTO head_generation FROM carlina.asset_location_authority_revisions WHERE authority_revision_id=NEW.head_authority_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF head_generation IS NULL OR head_generation<>NEW.generation THEN RAISE EXCEPTION 'location authority state head generation mismatch' USING ERRCODE='23514'; END IF; END IF;
  RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER asset_location_authority_states_valid AFTER INSERT OR UPDATE ON carlina.asset_location_authority_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_location_authority_state();

COMMENT ON TABLE carlina.asset_revision_location_facts IS 'Immutable normalized EXIF point observations; raw EXIF and source identity never enter this table.';
COMMENT ON TABLE carlina.asset_location_authority_revisions IS 'Append-only owner/manager location/privacy authority; coordinates never enter audit details.';
