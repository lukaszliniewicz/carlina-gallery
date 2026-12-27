-- Schema 72 moves the public map profile from mutable process configuration to
-- one installation-wide, append-only authority. Documents contain only the
-- normalised public open-vector projection: never a style document, network
-- observation, credential, provider token, or request trace.

CREATE FUNCTION carlina.map_runtime_document_digest_v1(
    profile_value text, style_path_value text, attribution_value text, attribution_url_value text,
    center_longitude_value double precision, center_latitude_value double precision, initial_zoom_value double precision,
    bounds_west_value double precision, bounds_south_value double precision, bounds_east_value double precision, bounds_north_value double precision,
    min_zoom_value double precision, max_zoom_value double precision
) RETURNS character(64) LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(
   CASE WHEN profile_value='disabled' THEN 'carlina.map-runtime-document.v1' || E'\n' || 'disabled'
   ELSE array_to_string(ARRAY['carlina.map-runtime-document.v1',profile_value,style_path_value,attribution_value,COALESCE(attribution_url_value,''),
     encode(float8send(center_longitude_value),'hex'),encode(float8send(center_latitude_value),'hex'),encode(float8send(initial_zoom_value),'hex'),
     CASE WHEN bounds_west_value IS NULL THEN '' ELSE encode(float8send(bounds_west_value),'hex') || ',' || encode(float8send(bounds_south_value),'hex') || ',' || encode(float8send(bounds_east_value),'hex') || ',' || encode(float8send(bounds_north_value),'hex') END,
     CASE WHEN min_zoom_value IS NULL THEN '' ELSE encode(float8send(min_zoom_value),'hex') END,CASE WHEN max_zoom_value IS NULL THEN '' ELSE encode(float8send(max_zoom_value),'hex') END], E'\n') END, 'UTF8')), 'hex')::character(64)
$$;

CREATE FUNCTION carlina.map_runtime_https_attribution_url_v1(value text) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE authority text; host_value text; port_value text; close_at integer; marker integer; remainder text;
BEGIN
  IF position(' ' IN value)>0 THEN RETURN false; END IF;
  IF value !~ '^https://[^/?#]+($|[/?#])' THEN RETURN false; END IF;
  authority := substring(value FROM '^https://([^/?#]+)');
  IF authority IS NULL OR authority='' OR position('@' IN authority)>0 THEN RETURN false; END IF;
	-- url.Parse rejects malformed escapes; preserve that property without
	-- treating textual float or locale settings as authority.
  remainder := value;
  marker := position('%' IN remainder);
  WHILE marker>0 LOOP
    IF substring(remainder FROM marker FOR 3) !~ '^%[0-9A-Fa-f]{2}$' THEN RETURN false; END IF;
    remainder := substring(remainder FROM marker+3);
    marker := position('%' IN remainder);
  END LOOP;
  IF left(authority,1)='[' THEN
    close_at := position(']' IN authority);
    IF close_at<=1 THEN RETURN false; END IF;
    host_value := substring(authority FROM 2 FOR close_at-2);
    port_value := substring(authority FROM close_at+1);
    IF port_value<>'' AND (port_value !~ '^:[0-9]{1,5}$' OR substring(port_value FROM 2)::integer NOT BETWEEN 1 AND 65535) THEN RETURN false; END IF;
    BEGIN
      IF family(host_value::inet)<>6 THEN RETURN false; END IF;
    EXCEPTION WHEN OTHERS THEN RETURN false;
    END;
    RETURN true;
  END IF;
  IF authority !~ '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?([.][a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*)(:[0-9]{1,5})?$' THEN RETURN false; END IF;
  IF length(split_part(authority,':',1))>253 THEN RETURN false; END IF;
  marker := position(':' IN authority);
  IF marker>0 AND substring(authority FROM marker+1)::integer NOT BETWEEN 1 AND 65535 THEN RETURN false; END IF;
  RETURN true;
END $$;

CREATE FUNCTION carlina.map_runtime_validation_digest_v1(document_digest_value character(64), contract_value text, scope_digest_value character(64), state_value text)
RETURNS character(64) LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(array_to_string(ARRAY['carlina.map-runtime-validation.v1',document_digest_value,contract_value,scope_digest_value,state_value], E'\n'), 'UTF8')), 'hex')::character(64)
$$;

CREATE TABLE carlina.map_runtime_documents (
    document_id uuid PRIMARY KEY,
    document_version integer NOT NULL DEFAULT 1,
    profile text NOT NULL,
    document_digest character(64) NOT NULL UNIQUE,
    style_path text,
    attribution text,
    attribution_url text,
    center_longitude double precision,
    center_latitude double precision,
    initial_zoom double precision,
    bounds_west double precision,
    bounds_south double precision,
    bounds_east double precision,
    bounds_north double precision,
    min_zoom double precision,
    max_zoom double precision,
    created_by uuid REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    audit_event_id bigint REFERENCES carlina.audit_events(event_id) ON DELETE RESTRICT,
    command_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT map_runtime_documents_exact UNIQUE(document_id,document_version,document_digest),
    CONSTRAINT map_runtime_documents_version CHECK (document_version=1),
    CONSTRAINT map_runtime_documents_digest CHECK (document_digest ~ '^[0-9a-f]{64}$' AND document_digest=carlina.map_runtime_document_digest_v1(profile,style_path,attribution,attribution_url,center_longitude,center_latitude,initial_zoom,bounds_west,bounds_south,bounds_east,bounds_north,min_zoom,max_zoom)),
    CONSTRAINT map_runtime_documents_actor_shape CHECK (
      (created_by IS NULL AND actor_session_id IS NULL AND audit_event_id IS NULL AND command_id IS NULL)
      OR (created_by IS NOT NULL AND actor_session_id IS NOT NULL AND audit_event_id IS NOT NULL AND command_id IS NOT NULL)
    ),
    CONSTRAINT map_runtime_documents_actor_session FOREIGN KEY(actor_session_id,created_by)
      REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
    CONSTRAINT map_runtime_documents_profile_shape CHECK (
      (profile='disabled' AND style_path IS NULL AND attribution IS NULL AND attribution_url IS NULL
       AND center_longitude IS NULL AND center_latitude IS NULL AND initial_zoom IS NULL
       AND bounds_west IS NULL AND bounds_south IS NULL AND bounds_east IS NULL AND bounds_north IS NULL
       AND min_zoom IS NULL AND max_zoom IS NULL)
      OR
      (profile='open-vector' AND style_path ~ '^/[A-Za-z0-9._~!$&()*+,;=:@/-]+$'
       AND length(style_path)<=1024 AND right(style_path,1)<>'/' AND style_path !~ '//' AND style_path !~ '(^|/)\\.\\.?($|/)'
       AND attribution=btrim(attribution) AND attribution !~ '^[[:space:]]|[[:space:]]$' AND length(attribution) BETWEEN 1 AND 256
       AND attribution !~ '[[:cntrl:]<>\\"'']' AND attribution !~ U&'\FEFF' AND attribution !~ U&'[\FDD0-\FDEF]' AND attribution !~ U&'[\FFFE\FFFF]'
       AND attribution !~ U&'[\0085\00A0\1680\2000-\200A\2028-\2029\202F\205F\3000]'
       AND (attribution_url IS NULL OR (attribution_url=btrim(attribution_url) AND length(attribution_url)<=2048
         AND attribution_url !~ '^[[:space:]]|[[:space:]]$' AND carlina.map_runtime_https_attribution_url_v1(attribution_url)
         AND attribution_url !~ '[[:cntrl:]\\"'']' AND attribution_url !~ U&'\FEFF' AND attribution_url !~ U&'[\FDD0-\FDEF]' AND attribution_url !~ U&'[\FFFE\FFFF]'
         AND attribution_url !~ U&'[\0085\00A0\1680\2000-\200A\2028-\2029\202F\205F\3000]'))
       AND center_longitude NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
       AND center_latitude NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
       AND center_longitude BETWEEN -180 AND 180 AND center_latitude BETWEEN -85.05112878 AND 85.05112878
       AND initial_zoom NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision) AND initial_zoom BETWEEN 0 AND 22
       AND ((bounds_west IS NULL AND bounds_south IS NULL AND bounds_east IS NULL AND bounds_north IS NULL)
         OR (bounds_west NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
             AND bounds_south NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
             AND bounds_east NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
             AND bounds_north NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision)
             AND bounds_west>=-180 AND bounds_west<bounds_east AND bounds_east<=180
             AND bounds_south>=-85.05112878 AND bounds_south<bounds_north AND bounds_north<=85.05112878
             AND center_longitude BETWEEN bounds_west AND bounds_east AND center_latitude BETWEEN bounds_south AND bounds_north))
       AND (min_zoom IS NULL OR (min_zoom NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision) AND min_zoom BETWEEN 0 AND 22))
       AND (max_zoom IS NULL OR (max_zoom NOT IN ('Infinity'::double precision,'-Infinity'::double precision,'NaN'::double precision) AND max_zoom BETWEEN 0 AND 22))
       AND COALESCE(min_zoom,0)<=COALESCE(max_zoom,22)
       AND initial_zoom BETWEEN COALESCE(min_zoom,0) AND COALESCE(max_zoom,22))
    )
);

CREATE TABLE carlina.map_runtime_validations (
    validation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    document_id uuid NOT NULL,
    document_version integer NOT NULL,
    document_digest character(64) NOT NULL,
    validation_contract text NOT NULL,
    validation_state text NOT NULL,
    validator_scope_digest character(64) NOT NULL,
    observation_digest character(64) NOT NULL,
    created_by uuid REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    audit_event_id bigint REFERENCES carlina.audit_events(event_id) ON DELETE RESTRICT,
    command_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT map_runtime_validations_document FOREIGN KEY(document_id,document_version,document_digest)
      REFERENCES carlina.map_runtime_documents(document_id,document_version,document_digest) ON DELETE RESTRICT,
    CONSTRAINT map_runtime_validations_actor_shape CHECK (
      (created_by IS NULL AND actor_session_id IS NULL AND audit_event_id IS NULL AND command_id IS NULL)
      OR (created_by IS NOT NULL AND actor_session_id IS NOT NULL AND audit_event_id IS NOT NULL AND command_id IS NOT NULL)
    ),
    CONSTRAINT map_runtime_validations_actor_session FOREIGN KEY(actor_session_id,created_by)
      REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
    CONSTRAINT map_runtime_validations_shape CHECK (validation_contract='map-profile-validator-v1'
      AND validation_state IN ('succeeded','failed')
      AND validator_scope_digest ~ '^[0-9a-f]{64}$' AND observation_digest ~ '^[0-9a-f]{64}$'
      AND observation_digest=carlina.map_runtime_validation_digest_v1(document_digest,validation_contract,validator_scope_digest,validation_state)),
    UNIQUE(validation_id,document_id,document_version,document_digest,validation_state,validation_contract,validator_scope_digest,observation_digest)
);

CREATE TABLE carlina.map_runtime_commands (
    command_id uuid PRIMARY KEY,
    command text NOT NULL CHECK (command IN ('stage','validate','activate','synchronize')),
    actor_user_id uuid REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    request_id text,
    idempotency_key text,
    input_digest character(64) NOT NULL CHECK (input_digest ~ '^[0-9a-f]{64}$'),
    document_id uuid,
    validation_id bigint,
    expected_generation bigint,
    result_generation bigint,
    audit_event_id bigint REFERENCES carlina.audit_events(event_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT map_runtime_commands_actor_shape CHECK (
      (command='synchronize' AND actor_user_id IS NULL AND actor_session_id IS NULL AND request_id IS NULL AND idempotency_key IS NULL AND audit_event_id IS NULL)
      OR (command<>'synchronize' AND actor_user_id IS NOT NULL AND actor_session_id IS NOT NULL AND audit_event_id IS NOT NULL
          AND request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'
          AND idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]')
    ),
    CONSTRAINT map_runtime_commands_actor_session FOREIGN KEY(actor_session_id,actor_user_id)
      REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
    CONSTRAINT map_runtime_commands_shape CHECK (
      (command='stage' AND document_id IS NOT NULL AND validation_id IS NULL AND expected_generation IS NULL AND result_generation IS NULL)
      OR (command='validate' AND document_id IS NOT NULL AND validation_id IS NOT NULL AND expected_generation IS NULL AND result_generation IS NULL)
      OR (command='activate' AND document_id IS NOT NULL AND validation_id IS NOT NULL AND expected_generation>=0 AND result_generation=expected_generation+1)
      OR (command='synchronize' AND document_id IS NOT NULL AND validation_id IS NULL AND expected_generation=0 AND result_generation=1)
    )
);
CREATE UNIQUE INDEX map_runtime_commands_idempotency ON carlina.map_runtime_commands (actor_session_id,idempotency_key)
WHERE command<>'synchronize';

ALTER TABLE carlina.map_runtime_documents ADD CONSTRAINT map_runtime_documents_command
  FOREIGN KEY(command_id) REFERENCES carlina.map_runtime_commands(command_id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE carlina.map_runtime_validations ADD CONSTRAINT map_runtime_validations_command
  FOREIGN KEY(command_id) REFERENCES carlina.map_runtime_commands(command_id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE carlina.map_runtime_activations (
    activation_generation bigint PRIMARY KEY CHECK (activation_generation>0),
    document_id uuid NOT NULL,
    document_version integer NOT NULL,
    document_digest character(64) NOT NULL,
    validation_id bigint,
    validation_state text,
    validation_contract text,
    validator_scope_digest character(64),
    observation_digest character(64),
    command_id uuid NOT NULL REFERENCES carlina.map_runtime_commands(command_id) ON DELETE RESTRICT,
    audit_event_id bigint REFERENCES carlina.audit_events(event_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY(validation_id,document_id,document_version,document_digest,validation_state,validation_contract,validator_scope_digest,observation_digest)
      REFERENCES carlina.map_runtime_validations(validation_id,document_id,document_version,document_digest,validation_state,validation_contract,validator_scope_digest,observation_digest) ON DELETE RESTRICT,
    CONSTRAINT map_runtime_activations_shape CHECK (
      (activation_generation=1 AND validation_id IS NULL AND validation_state IS NULL AND validation_contract IS NULL AND validator_scope_digest IS NULL AND observation_digest IS NULL AND audit_event_id IS NULL)
      OR (activation_generation>1 AND validation_id IS NOT NULL AND validation_state='succeeded' AND validation_contract='map-profile-validator-v1'
          AND validator_scope_digest ~ '^[0-9a-f]{64}$' AND observation_digest ~ '^[0-9a-f]{64}$' AND audit_event_id IS NOT NULL)
    ),
    UNIQUE(activation_generation,document_id,document_version,document_digest,validation_id,validator_scope_digest,observation_digest,command_id)
);

CREATE TABLE carlina.map_runtime_head (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    activation_generation bigint NOT NULL DEFAULT 0 CHECK (activation_generation>=0),
    document_id uuid,
    document_version integer,
    document_digest character(64),
    validation_id bigint,
    validator_scope_digest character(64),
    observation_digest character(64),
    command_id uuid,
    CONSTRAINT map_runtime_head_shape CHECK (
      (activation_generation=0 AND document_id IS NULL AND document_version IS NULL AND document_digest IS NULL AND validation_id IS NULL AND validator_scope_digest IS NULL AND observation_digest IS NULL AND command_id IS NULL)
      OR (activation_generation=1 AND document_id IS NOT NULL AND document_version=1 AND document_digest ~ '^[0-9a-f]{64}$' AND validation_id IS NULL
          AND validator_scope_digest IS NULL AND observation_digest IS NULL AND command_id IS NOT NULL)
      OR (activation_generation>1 AND document_id IS NOT NULL AND document_version=1 AND document_digest ~ '^[0-9a-f]{64}$' AND validation_id IS NOT NULL
          AND validator_scope_digest ~ '^[0-9a-f]{64}$' AND observation_digest ~ '^[0-9a-f]{64}$' AND command_id IS NOT NULL)
    ),
    CONSTRAINT map_runtime_head_activation FOREIGN KEY(activation_generation,document_id,document_version,document_digest,validation_id,validator_scope_digest,observation_digest,command_id)
      REFERENCES carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,validation_id,validator_scope_digest,observation_digest,command_id) DEFERRABLE INITIALLY DEFERRED
);
INSERT INTO carlina.map_runtime_head(singleton) VALUES (true);

CREATE FUNCTION carlina.reject_map_runtime_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'map runtime authority facts are append-only' USING ERRCODE='55000'; END $$;
CREATE FUNCTION carlina.reject_map_runtime_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'map runtime authority cannot be truncated' USING ERRCODE='55000'; END $$;

-- Deferred proofs intentionally permit the command, fact, and witness to be
-- assembled in any statement order. Once a map command exists, however, an
-- additional audit witness cannot be appended after an early SET CONSTRAINTS
-- IMMEDIATE evaluation. Ordinary audit-only transactions remain untouched.
CREATE FUNCTION carlina.guard_map_runtime_audit_append() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS(SELECT 1 FROM carlina.map_runtime_commands c WHERE c.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'map runtime command transaction cannot append an extra audit witness' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END $$;

CREATE FUNCTION carlina.guard_map_runtime_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.activation_generation=OLD.activation_generation AND NEW.document_id IS NOT DISTINCT FROM OLD.document_id
     AND NEW.document_version IS NOT DISTINCT FROM OLD.document_version AND NEW.document_digest IS NOT DISTINCT FROM OLD.document_digest
     AND NEW.validation_id IS NOT DISTINCT FROM OLD.validation_id AND NEW.validator_scope_digest IS NOT DISTINCT FROM OLD.validator_scope_digest
     AND NEW.observation_digest IS NOT DISTINCT FROM OLD.observation_digest AND NEW.command_id IS NOT DISTINCT FROM OLD.command_id THEN RETURN NEW; END IF;
  IF NEW.activation_generation<>OLD.activation_generation+1 THEN RAISE EXCEPTION 'map runtime activation generation must advance exactly once' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.map_runtime_activations a WHERE a.activation_generation=NEW.activation_generation
      AND a.document_id=NEW.document_id AND a.document_version=NEW.document_version AND a.document_digest=NEW.document_digest
      AND a.validation_id IS NOT DISTINCT FROM NEW.validation_id AND a.validator_scope_digest IS NOT DISTINCT FROM NEW.validator_scope_digest
      AND a.observation_digest IS NOT DISTINCT FROM NEW.observation_digest AND a.command_id=NEW.command_id) THEN
    RAISE EXCEPTION 'map runtime activation head requires exact activation' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
END $$;

CREATE FUNCTION carlina.require_map_runtime_admin_audit(p_audit_id bigint, p_user_id uuid, p_session_id uuid, p_event text, p_document_id uuid) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id
    WHERE s.session_id=p_session_id AND s.user_id=p_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
      AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND u.system_role='admin'
    FOR SHARE OF s,u;
  IF NOT FOUND THEN RAISE EXCEPTION 'map runtime command requires current administrator session' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.event_id=p_audit_id AND a.actor_user_id=p_user_id AND a.actor_session_id=p_session_id
      AND a.event_type=p_event AND a.subject_type='installation_map_runtime' AND a.subject_id=p_document_id::text AND a.outcome='success'
      AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'map runtime command requires matching same-transaction audit witness' USING ERRCODE='23514';
  END IF;
END $$;

CREATE FUNCTION carlina.validate_map_runtime_document() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.created_by IS NULL THEN
    IF NOT EXISTS(SELECT 1 FROM carlina.map_runtime_commands c WHERE c.command='synchronize' AND c.document_id=NEW.document_id AND c.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'map runtime genesis document requires synchronize command' USING ERRCODE='23514'; END IF;
  ELSE
    PERFORM carlina.require_map_runtime_admin_audit(NEW.audit_event_id,NEW.created_by,NEW.actor_session_id,'map_runtime.document_staged',NEW.document_id);
    IF NOT EXISTS(SELECT 1 FROM carlina.map_runtime_commands c WHERE c.command_id=NEW.command_id AND c.command='stage' AND c.document_id=NEW.document_id AND c.audit_event_id=NEW.audit_event_id AND c.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'map runtime document requires exact stage command' USING ERRCODE='23514'; END IF;
  END IF;
  RETURN NULL;
END $$;
CREATE FUNCTION carlina.validate_map_runtime_validation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.created_by IS NULL THEN
    RAISE EXCEPTION 'map runtime genesis must not invent a validation fact' USING ERRCODE='23514';
  ELSE
    PERFORM carlina.require_map_runtime_admin_audit(NEW.audit_event_id,NEW.created_by,NEW.actor_session_id,'map_runtime.validation_published',NEW.document_id);
    IF NOT EXISTS(SELECT 1 FROM carlina.map_runtime_commands c WHERE c.command_id=NEW.command_id AND c.command='validate' AND c.document_id=NEW.document_id AND c.validation_id=NEW.validation_id AND c.audit_event_id=NEW.audit_event_id AND c.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'map runtime validation requires exact publish command' USING ERRCODE='23514'; END IF;
  END IF;
  RETURN NULL;
END $$;
CREATE FUNCTION carlina.validate_map_runtime_command() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d record; v record;
BEGIN
  SELECT * INTO d FROM carlina.map_runtime_documents WHERE document_id=NEW.document_id;
  IF NOT FOUND THEN RAISE EXCEPTION 'map runtime command target is absent' USING ERRCODE='23514'; END IF;
  IF NEW.command='synchronize' THEN
    IF d.created_by IS NOT NULL
       OR (SELECT count(*) FROM carlina.map_runtime_documents WHERE xmin::text::xid8=pg_current_xact_id())<>1
       OR (SELECT count(*) FROM carlina.map_runtime_validations WHERE xmin::text::xid8=pg_current_xact_id())<>0
       OR (SELECT count(*) FROM carlina.map_runtime_commands WHERE xmin::text::xid8=pg_current_xact_id())<>1
       OR (SELECT count(*) FROM carlina.map_runtime_activations WHERE xmin::text::xid8=pg_current_xact_id())<>1
       OR (SELECT count(*) FROM carlina.audit_events WHERE xmin::text::xid8=pg_current_xact_id())<>0 THEN RAISE EXCEPTION 'map runtime synchronize proof is incomplete' USING ERRCODE='23514'; END IF;
  ELSE
    PERFORM carlina.require_map_runtime_admin_audit(NEW.audit_event_id,NEW.actor_user_id,NEW.actor_session_id,CASE NEW.command WHEN 'stage' THEN 'map_runtime.document_staged' WHEN 'validate' THEN 'map_runtime.validation_published' ELSE 'map_runtime.activated' END,NEW.document_id);
    IF NEW.command='validate' THEN
      SELECT * INTO v FROM carlina.map_runtime_validations WHERE validation_id=NEW.validation_id AND command_id=NEW.command_id AND xmin::text::xid8=pg_current_xact_id();
      IF NOT FOUND OR v.document_id<>d.document_id OR v.document_version<>d.document_version OR v.document_digest<>d.document_digest OR v.audit_event_id<>NEW.audit_event_id
         OR (SELECT count(*) FROM carlina.map_runtime_validations WHERE xmin::text::xid8=pg_current_xact_id())<>1
         OR (SELECT count(*) FROM carlina.map_runtime_documents WHERE xmin::text::xid8=pg_current_xact_id())<>0
         OR (SELECT count(*) FROM carlina.map_runtime_commands WHERE xmin::text::xid8=pg_current_xact_id())<>1
         OR (SELECT count(*) FROM carlina.map_runtime_activations WHERE xmin::text::xid8=pg_current_xact_id())<>0
         OR (SELECT count(*) FROM carlina.audit_events WHERE xmin::text::xid8=pg_current_xact_id())<>1 THEN RAISE EXCEPTION 'map runtime validation command proof is incomplete' USING ERRCODE='23514'; END IF;
    ELSIF NEW.command='stage' AND (d.command_id IS DISTINCT FROM NEW.command_id OR d.audit_event_id IS DISTINCT FROM NEW.audit_event_id
         OR (SELECT count(*) FROM carlina.map_runtime_documents WHERE xmin::text::xid8=pg_current_xact_id())<>1
         OR (SELECT count(*) FROM carlina.map_runtime_validations WHERE xmin::text::xid8=pg_current_xact_id())<>0
         OR (SELECT count(*) FROM carlina.map_runtime_commands WHERE xmin::text::xid8=pg_current_xact_id())<>1
         OR (SELECT count(*) FROM carlina.map_runtime_activations WHERE xmin::text::xid8=pg_current_xact_id())<>0
         OR (SELECT count(*) FROM carlina.audit_events WHERE xmin::text::xid8=pg_current_xact_id())<>1) THEN RAISE EXCEPTION 'map runtime stage command proof is incomplete' USING ERRCODE='23514';
    END IF;
  END IF;
  RETURN NULL;
END $$;
CREATE FUNCTION carlina.validate_map_runtime_activation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE c record;
BEGIN
  SELECT * INTO c FROM carlina.map_runtime_commands WHERE command_id=NEW.command_id AND xmin::text::xid8=pg_current_xact_id();
  IF NOT FOUND OR (c.command='synchronize' AND NEW.activation_generation<>1) OR (c.command='activate' AND NEW.activation_generation<>c.result_generation)
     OR c.command NOT IN ('activate','synchronize') OR c.document_id<>NEW.document_id OR c.validation_id<>NEW.validation_id
     OR (c.command='activate' AND NEW.audit_event_id IS DISTINCT FROM c.audit_event_id) OR (c.command='synchronize' AND (NEW.validation_id IS NOT NULL OR NEW.validation_state IS NOT NULL OR NEW.validation_contract IS NOT NULL OR NEW.validator_scope_digest IS NOT NULL OR NEW.observation_digest IS NOT NULL OR NEW.audit_event_id IS NOT NULL))
     OR NOT EXISTS(SELECT 1 FROM carlina.map_runtime_head h WHERE h.singleton AND h.activation_generation=NEW.activation_generation AND h.document_id=NEW.document_id AND h.document_version=NEW.document_version AND h.document_digest=NEW.document_digest AND h.validation_id IS NOT DISTINCT FROM NEW.validation_id AND h.validator_scope_digest IS NOT DISTINCT FROM NEW.validator_scope_digest AND h.observation_digest IS NOT DISTINCT FROM NEW.observation_digest AND h.command_id=NEW.command_id AND h.xmin::text::xid8=pg_current_xact_id())
     OR (SELECT count(*) FROM carlina.map_runtime_activations WHERE xmin::text::xid8=pg_current_xact_id())<>1 THEN RAISE EXCEPTION 'map runtime activation proof is incomplete' USING ERRCODE='23514'; END IF;
  IF c.command='activate' AND ((SELECT count(*) FROM carlina.map_runtime_documents WHERE xmin::text::xid8=pg_current_xact_id())<>0
     OR (SELECT count(*) FROM carlina.map_runtime_validations WHERE xmin::text::xid8=pg_current_xact_id())<>0
     OR (SELECT count(*) FROM carlina.map_runtime_commands WHERE xmin::text::xid8=pg_current_xact_id())<>1
     OR (SELECT count(*) FROM carlina.audit_events WHERE xmin::text::xid8=pg_current_xact_id())<>1) THEN RAISE EXCEPTION 'map runtime activation has extra same-transaction facts' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END $$;

CREATE TRIGGER map_runtime_documents_reject_mutation BEFORE UPDATE OR DELETE ON carlina.map_runtime_documents FOR EACH ROW EXECUTE FUNCTION carlina.reject_map_runtime_mutation();
CREATE TRIGGER map_runtime_validations_reject_mutation BEFORE UPDATE OR DELETE ON carlina.map_runtime_validations FOR EACH ROW EXECUTE FUNCTION carlina.reject_map_runtime_mutation();
CREATE TRIGGER map_runtime_commands_reject_mutation BEFORE UPDATE OR DELETE ON carlina.map_runtime_commands FOR EACH ROW EXECUTE FUNCTION carlina.reject_map_runtime_mutation();
CREATE TRIGGER map_runtime_activations_reject_mutation BEFORE UPDATE OR DELETE ON carlina.map_runtime_activations FOR EACH ROW EXECUTE FUNCTION carlina.reject_map_runtime_mutation();
CREATE TRIGGER map_runtime_head_reject_insert_delete BEFORE INSERT OR DELETE ON carlina.map_runtime_head FOR EACH ROW EXECUTE FUNCTION carlina.reject_map_runtime_mutation();
CREATE TRIGGER map_runtime_audit_append_guard BEFORE INSERT ON carlina.audit_events FOR EACH ROW EXECUTE FUNCTION carlina.guard_map_runtime_audit_append();
CREATE TRIGGER map_runtime_documents_reject_truncate BEFORE TRUNCATE ON carlina.map_runtime_documents EXECUTE FUNCTION carlina.reject_map_runtime_truncate();
CREATE TRIGGER map_runtime_validations_reject_truncate BEFORE TRUNCATE ON carlina.map_runtime_validations EXECUTE FUNCTION carlina.reject_map_runtime_truncate();
CREATE TRIGGER map_runtime_commands_reject_truncate BEFORE TRUNCATE ON carlina.map_runtime_commands EXECUTE FUNCTION carlina.reject_map_runtime_truncate();
CREATE TRIGGER map_runtime_activations_reject_truncate BEFORE TRUNCATE ON carlina.map_runtime_activations EXECUTE FUNCTION carlina.reject_map_runtime_truncate();
CREATE TRIGGER map_runtime_head_reject_truncate BEFORE TRUNCATE ON carlina.map_runtime_head EXECUTE FUNCTION carlina.reject_map_runtime_truncate();
CREATE TRIGGER map_runtime_head_guard BEFORE UPDATE ON carlina.map_runtime_head FOR EACH ROW EXECUTE FUNCTION carlina.guard_map_runtime_head();
CREATE CONSTRAINT TRIGGER map_runtime_documents_authority_valid AFTER INSERT ON carlina.map_runtime_documents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_map_runtime_document();
CREATE CONSTRAINT TRIGGER map_runtime_validations_authority_valid AFTER INSERT ON carlina.map_runtime_validations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_map_runtime_validation();
CREATE CONSTRAINT TRIGGER map_runtime_commands_authority_valid AFTER INSERT ON carlina.map_runtime_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_map_runtime_command();
CREATE CONSTRAINT TRIGGER map_runtime_activations_authority_valid AFTER INSERT ON carlina.map_runtime_activations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_map_runtime_activation();

COMMENT ON TABLE carlina.map_runtime_documents IS 'Immutable public map-runtime profile documents; no style JSON, credentials, network evidence, or provider data.';
COMMENT ON TABLE carlina.map_runtime_validations IS 'Append-only opaque map profile validation outcomes bound to one exact document.';
COMMENT ON TABLE carlina.map_runtime_activations IS 'Append-only validated map-profile activations; each activation is a new generation.';
