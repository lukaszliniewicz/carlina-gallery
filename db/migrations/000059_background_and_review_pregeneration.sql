-- Continuous derivative preparation is deliberately separate from the
-- historical schema-56/57 preparation-run domain. A profile is scheduling
-- configuration, never a derivative-policy identity or an authority to read
-- source media.
CREATE TABLE carlina.library_background_pregeneration_profiles (
    profile_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
    generation bigint NOT NULL CHECK(generation >= 1),
    mode text NOT NULL CHECK(mode IN ('off','selected','all')),
    recipes text[] NOT NULL DEFAULT '{}'::text[] CHECK(
      cardinality(recipes) <= 5 AND recipes <@ ARRAY['micro','dense','tile','catalogue','lightbox']::text[]
    ),
    formats text[] NOT NULL DEFAULT '{}'::text[] CHECK(
      cardinality(formats) <= 3 AND formats <@ ARRAY['jxl','avif','jpeg']::text[]
    ),
    recent_days integer NOT NULL DEFAULT 30 CHECK(recent_days BETWEEN 1 AND 365),
    recent_limit integer NOT NULL DEFAULT 1000 CHECK(recent_limit BETWEEN 1 AND 5000),
    lightbox_recent_limit integer NOT NULL DEFAULT 100 CHECK(lightbox_recent_limit BETWEEN 0 AND recent_limit),
    max_outstanding integer NOT NULL DEFAULT 64 CHECK(max_outstanding BETWEEN 1 AND 512),
    max_schedule_per_pass integer NOT NULL DEFAULT 2 CHECK(max_schedule_per_pass BETWEEN 1 AND 16),
    predecessor_profile_id uuid,
    actor_user_id uuid,
    actor_session_id uuid,
    audit_event_id bigint REFERENCES carlina.audit_events(event_id) ON DELETE RESTRICT,
    request_id text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(library_id,generation),
    UNIQUE(profile_id,library_id),
    UNIQUE(profile_id,library_id,generation),
    FOREIGN KEY(predecessor_profile_id,library_id)
      REFERENCES carlina.library_background_pregeneration_profiles(profile_id,library_id)
      ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED,
    FOREIGN KEY(actor_session_id,actor_user_id)
      REFERENCES carlina.sessions(session_id,user_id)
      ON DELETE RESTRICT,
    CHECK((generation=1 AND predecessor_profile_id IS NULL AND actor_user_id IS NULL AND actor_session_id IS NULL AND audit_event_id IS NULL AND request_id IS NULL)
       OR (generation>1 AND predecessor_profile_id IS NOT NULL AND actor_user_id IS NOT NULL AND actor_session_id IS NOT NULL AND audit_event_id IS NOT NULL
           AND request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]')),
    CHECK((mode='off' AND cardinality(recipes)=0 AND cardinality(formats)=0)
       OR (mode='selected' AND cardinality(recipes)>0 AND cardinality(formats)>0)
       OR mode='all')
);

CREATE TABLE carlina.library_background_pregeneration_current (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
    profile_id uuid NOT NULL,
    generation bigint NOT NULL CHECK(generation>=1),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY(profile_id,library_id,generation)
      REFERENCES carlina.library_background_pregeneration_profiles(profile_id,library_id,generation)
      ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED
);

-- The database creates the ordinary default for every present and future
-- library. It is a migration/onboarding fact rather than a privileged user
-- action, hence it has no actor or audit row.
INSERT INTO carlina.library_background_pregeneration_profiles
  (library_id,generation,mode,recipes,formats,recent_days,recent_limit,lightbox_recent_limit,max_outstanding,max_schedule_per_pass)
SELECT library_id,1,'selected',ARRAY['catalogue','dense','lightbox','micro']::text[],ARRAY['avif','jpeg']::text[],30,1000,100,64,2
FROM carlina.libraries;
INSERT INTO carlina.library_background_pregeneration_current(library_id,profile_id,generation)
SELECT library_id,profile_id,generation FROM carlina.library_background_pregeneration_profiles WHERE generation=1;

CREATE TABLE carlina.library_background_pregeneration_jobs (
    coordinator_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
    profile_id uuid NOT NULL,
    profile_generation bigint NOT NULL CHECK(profile_generation > 0),
    derivative_policy_binding_id uuid NOT NULL,
    derivative_policy_binding_generation bigint NOT NULL CHECK(derivative_policy_binding_generation > 0),
    derivative_policy_definition_digest character(64) NOT NULL,
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
    state text NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','running','complete','stale','cancelled')),
    cursor_created_at timestamptz,
    cursor_revision_id uuid,
    scanned_count integer NOT NULL DEFAULT 0 CHECK(scanned_count BETWEEN 0 AND 5000),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY(profile_id,library_id,profile_generation)
      REFERENCES carlina.library_background_pregeneration_profiles(profile_id,library_id,generation)
      ON DELETE RESTRICT,
    FOREIGN KEY(derivative_policy_binding_id,library_id,derivative_policy_binding_generation)
      REFERENCES carlina.library_derivative_policy_bindings(binding_id,library_id,generation)
      ON DELETE RESTRICT,
    CHECK((cursor_created_at IS NULL) = (cursor_revision_id IS NULL))
);
CREATE INDEX library_background_pregeneration_jobs_live
  ON carlina.library_background_pregeneration_jobs(library_id,profile_generation,created_at DESC)
  WHERE state IN ('queued','running');
INSERT INTO carlina.domain_recovered_job_kinds(queue,kind)
  VALUES('media','media.derivative_background_pregeneration') ON CONFLICT DO NOTHING;

-- Review has a durable session-bound desired set. The server owns derivative
-- and job identity; callers contribute only publicly addressable targets.
CREATE TABLE carlina.review_pregeneration_windows (
    session_id uuid PRIMARY KEY REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    generation bigint NOT NULL CHECK(generation > 0),
    expires_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(session_id,generation),
    CHECK(expires_at > updated_at)
);
CREATE TABLE carlina.review_pregeneration_claims (
    session_id uuid NOT NULL REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
    derivative_id uuid NOT NULL REFERENCES carlina.derivatives(derivative_id) ON DELETE RESTRICT,
    window_generation bigint NOT NULL CHECK(window_generation>0),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(session_id,derivative_id),
    FOREIGN KEY(session_id,window_generation) REFERENCES carlina.review_pregeneration_windows(session_id,generation) DEFERRABLE INITIALLY DEFERRED,
    CHECK(expires_at > created_at)
);
CREATE INDEX review_pregeneration_claim_expiry ON carlina.review_pregeneration_claims(expires_at,session_id);

CREATE TABLE carlina.review_pregeneration_origins (
    derivative_id uuid PRIMARY KEY REFERENCES carlina.derivatives(derivative_id) ON DELETE RESTRICT,
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
    protected_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION carlina.create_default_background_pregeneration_profile() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE profile_identity uuid;
BEGIN
  INSERT INTO carlina.library_background_pregeneration_profiles
    (library_id,generation,mode,recipes,formats,recent_days,recent_limit,lightbox_recent_limit,max_outstanding,max_schedule_per_pass)
  VALUES(NEW.library_id,1,'selected',ARRAY['catalogue','dense','lightbox','micro']::text[],ARRAY['avif','jpeg']::text[],30,1000,100,64,2)
  RETURNING profile_id INTO profile_identity;
  INSERT INTO carlina.library_background_pregeneration_current(library_id,profile_id,generation)
  VALUES(NEW.library_id,profile_identity,1);
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.reject_background_pregeneration_profile_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'background pregeneration profile history is immutable' USING ERRCODE='55000';
END; $$;
CREATE FUNCTION carlina.reject_background_pregeneration_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'background pregeneration authority cannot be truncated' USING ERRCODE='55000';
END; $$;

CREATE FUNCTION carlina.require_background_pregeneration_profile_authority(
  p_library_id uuid, p_generation bigint, p_predecessor_profile_id uuid,
  p_actor_user_id uuid, p_actor_session_id uuid, p_audit_event_id bigint,
  p_request_id text
) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF p_generation = 1 THEN
    IF p_predecessor_profile_id IS NOT NULL OR p_actor_user_id IS NOT NULL OR p_actor_session_id IS NOT NULL
       OR p_audit_event_id IS NOT NULL OR p_request_id IS NOT NULL THEN
      RAISE EXCEPTION 'generation-one background profile must be a system default' USING ERRCODE='23514';
    END IF;
    RETURN;
  END IF;

  -- Library authority is locked first so a concurrent membership or profile
  -- change cannot turn a stale actor proof into an accepted append.
  PERFORM 1 FROM carlina.libraries WHERE library_id=p_library_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'background profile requires a live library' USING ERRCODE='23514';
  END IF;
  PERFORM 1
  FROM carlina.sessions AS session
  JOIN carlina.users AS actor ON actor.user_id=session.user_id
  JOIN carlina.library_memberships AS membership
    ON membership.library_id=p_library_id AND membership.user_id=session.user_id
  WHERE session.session_id=p_actor_session_id
    AND session.user_id=p_actor_user_id
    AND session.revoked_at IS NULL
    AND session.auth_revision=actor.auth_revision
    AND session.idle_expires_at>clock_timestamp()
    AND session.absolute_expires_at>clock_timestamp()
    AND actor.state='active'
    AND membership.state='active'
    AND membership.role IN ('owner','manager')
  FOR SHARE OF session,actor,membership;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'background profile requires a live owner or manager session' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM carlina.library_background_pregeneration_profiles predecessor
    WHERE predecessor.profile_id=p_predecessor_profile_id
      AND predecessor.library_id=p_library_id
      AND predecessor.generation=p_generation-1
  ) THEN
    RAISE EXCEPTION 'background profile requires an exact adjacent predecessor' USING ERRCODE='23514';
  END IF;
  IF EXISTS (
    SELECT 1 FROM carlina.library_background_pregeneration_profiles later
    WHERE later.library_id=p_library_id AND later.generation>p_generation
  ) THEN
    RAISE EXCEPTION 'background profile cannot be appended behind a later generation' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM carlina.audit_events AS audit
    WHERE audit.event_id=p_audit_event_id
      AND audit.actor_user_id=p_actor_user_id
      AND audit.actor_session_id=p_actor_session_id
      AND audit.library_id=p_library_id
      AND audit.event_type='derivative_background_pregeneration.changed'
      AND audit.subject_type='library'
      AND audit.subject_id=p_library_id::text
      AND audit.outcome='success'
      AND audit.request_id=p_request_id
      AND audit.details=jsonb_build_object('operation','replace','generation',p_generation)
      AND audit.xmin::text::xid8=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'background profile requires matching same-transaction audit' USING ERRCODE='23514';
  END IF;
END; $$;

CREATE FUNCTION carlina.validate_background_pregeneration_profile() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE current_profile uuid; current_generation bigint;
BEGIN
  IF NEW.generation=1 THEN
    IF NEW.mode <> 'selected'
       OR NEW.recipes <> ARRAY['catalogue','dense','lightbox','micro']::text[]
       OR NEW.formats <> ARRAY['avif','jpeg']::text[]
       OR NEW.recent_days<>30 OR NEW.recent_limit<>1000 OR NEW.lightbox_recent_limit<>100
       OR NEW.max_outstanding<>64 OR NEW.max_schedule_per_pass<>2 THEN
      RAISE EXCEPTION 'generation-one background profile must equal the fixed system default' USING ERRCODE='23514';
    END IF;
  ELSE
    PERFORM carlina.require_background_pregeneration_profile_authority(
      NEW.library_id,NEW.generation,NEW.predecessor_profile_id,NEW.actor_user_id,
      NEW.actor_session_id,NEW.audit_event_id,NEW.request_id);
  END IF;
  SELECT current.profile_id,current.generation INTO current_profile,current_generation
  FROM carlina.library_background_pregeneration_current current
  WHERE current.library_id=NEW.library_id;
  IF current_profile IS NULL OR current_profile<>NEW.profile_id OR current_generation<>NEW.generation THEN
    RAISE EXCEPTION 'background profile requires exact current head publication' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.guard_background_pregeneration_current() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE profile carlina.library_background_pregeneration_profiles%ROWTYPE;
BEGIN
  IF TG_OP='DELETE' THEN
    RAISE EXCEPTION 'background pregeneration current head may not be deleted directly' USING ERRCODE='55000';
  END IF;
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>1 THEN
      RAISE EXCEPTION 'background pregeneration current head must begin at generation one' USING ERRCODE='23514';
    END IF;
  ELSE
    IF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN
      RAISE EXCEPTION 'background pregeneration current head must advance one adjacent generation' USING ERRCODE='23514';
    END IF;
  END IF;
  SELECT * INTO profile
  FROM carlina.library_background_pregeneration_profiles
  WHERE profile_id=NEW.profile_id AND library_id=NEW.library_id AND generation=NEW.generation;
  IF profile.profile_id IS NULL THEN
    RAISE EXCEPTION 'background pregeneration current head requires exact profile' USING ERRCODE='23514';
  END IF;
  IF TG_OP='UPDATE' AND profile.predecessor_profile_id IS DISTINCT FROM OLD.profile_id THEN
    RAISE EXCEPTION 'background pregeneration current head requires exact adjacent predecessor' USING ERRCODE='23514';
  END IF;
  IF EXISTS (
    SELECT 1 FROM carlina.library_background_pregeneration_profiles later
    WHERE later.library_id=NEW.library_id AND later.generation>NEW.generation
  ) THEN
    RAISE EXCEPTION 'background pregeneration current head cannot trail profile history' USING ERRCODE='23514';
  END IF;
  IF NEW.generation>1 THEN
    PERFORM carlina.require_background_pregeneration_profile_authority(
      profile.library_id,profile.generation,profile.predecessor_profile_id,profile.actor_user_id,
      profile.actor_session_id,profile.audit_event_id,profile.request_id);
  END IF;
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.guard_review_pregeneration_window() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    RAISE EXCEPTION 'Review pregeneration windows may not be deleted directly' USING ERRCODE='55000';
  END IF;
  IF TG_OP='UPDATE' AND (
    NEW.session_id IS DISTINCT FROM OLD.session_id OR NEW.generation<=OLD.generation
  ) THEN
    RAISE EXCEPTION 'Review pregeneration window generation must advance monotonically' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE FUNCTION carlina.validate_review_pregeneration_window() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE window_expiry timestamptz; current_window_generation bigint; claim_count integer;
BEGIN
  SELECT w.generation,w.expires_at INTO current_window_generation,window_expiry
  FROM carlina.review_pregeneration_windows AS w
  WHERE w.session_id=NEW.session_id
  FOR UPDATE;
  IF current_window_generation IS NULL OR current_window_generation<=0 OR window_expiry<=clock_timestamp() THEN
    RAISE EXCEPTION 'Review pregeneration claim requires a live window' USING ERRCODE='23514';
  END IF;
  SELECT count(*) INTO claim_count
  FROM carlina.review_pregeneration_claims claim
  WHERE claim.session_id=NEW.session_id;
  IF claim_count>3 THEN
    RAISE EXCEPTION 'Review pregeneration session may claim at most three derivatives' USING ERRCODE='23514';
  END IF;
  IF EXISTS (
    SELECT 1 FROM carlina.review_pregeneration_claims claim
    WHERE claim.session_id=NEW.session_id
      AND (claim.window_generation<>current_window_generation OR claim.expires_at>window_expiry)
  ) THEN
    RAISE EXCEPTION 'Review pregeneration claims must match the current window and expire no later' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE FUNCTION carlina.reject_review_pregeneration_claim_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'Review pregeneration claims are immutable; replace the desired set' USING ERRCODE='55000';
END; $$;

CREATE FUNCTION carlina.validate_review_pregeneration_origin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- Both rows must be born in this transaction. This is the database witness
  -- that a direct media.derivative job was created by the current Review
  -- scheduling request, rather than an old ordinary job being made
  -- cancellable after the fact.
  PERFORM 1
  FROM carlina.derivatives AS derivative
  JOIN carlina.jobs AS job ON job.job_id=derivative.job_id
  WHERE derivative.derivative_id=NEW.derivative_id
    AND derivative.job_id=NEW.job_id
    AND derivative.operation_id IS NULL
    AND derivative.blob_id IS NULL
    AND derivative.xmin::text::xid8=pg_current_xact_id()
    AND job.xmin::text::xid8=pg_current_xact_id()
    AND job.queue='media'
    AND job.kind='media.derivative'
    AND job.state='queued'
    AND job.cancel_requested_at IS NULL
  FOR KEY SHARE OF derivative,job;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'Review pregeneration origin requires a new exact direct derivative job' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE FUNCTION carlina.guard_review_pregeneration_origin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    RAISE EXCEPTION 'Review pregeneration origins are immutable' USING ERRCODE='55000';
  END IF;
  IF NEW.derivative_id IS DISTINCT FROM OLD.derivative_id
    OR NEW.job_id IS DISTINCT FROM OLD.job_id
    OR NEW.created_at IS DISTINCT FROM OLD.created_at
    OR (OLD.protected_at IS NOT NULL AND NEW.protected_at IS DISTINCT FROM OLD.protected_at)
    OR (OLD.protected_at IS NULL AND NEW.protected_at IS NULL) THEN
    RAISE EXCEPTION 'Review pregeneration origin is immutable except one-way protection' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
END; $$;

CREATE FUNCTION carlina.guard_background_pregeneration_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN
    RAISE EXCEPTION 'background pregeneration coordinators are immutable' USING ERRCODE='55000';
  END IF;
  IF TG_OP='INSERT' THEN
    IF NEW.state<>'queued' THEN
      RAISE EXCEPTION 'background pregeneration coordinator must begin queued' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.coordinator_id IS DISTINCT FROM OLD.coordinator_id
    OR NEW.library_id IS DISTINCT FROM OLD.library_id
    OR NEW.profile_id IS DISTINCT FROM OLD.profile_id
    OR NEW.profile_generation IS DISTINCT FROM OLD.profile_generation
    OR NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id
    OR NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation
    OR NEW.derivative_policy_definition_digest IS DISTINCT FROM OLD.derivative_policy_definition_digest
    OR NEW.job_id IS DISTINCT FROM OLD.job_id
    OR NEW.cursor_created_at IS DISTINCT FROM OLD.cursor_created_at
    OR NEW.cursor_revision_id IS DISTINCT FROM OLD.cursor_revision_id
    OR NEW.scanned_count IS DISTINCT FROM OLD.scanned_count
    OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'background pregeneration coordinator identity and cursor facts are immutable' USING ERRCODE='55000';
  END IF;
  IF NEW.updated_at<OLD.updated_at THEN
    RAISE EXCEPTION 'background pregeneration coordinator updated_at must not retreat' USING ERRCODE='23514';
  END IF;
  IF NEW.state<>OLD.state AND NOT (
    (OLD.state='queued' AND NEW.state IN ('running','complete','stale','cancelled'))
    OR (OLD.state='running' AND NEW.state IN ('complete','stale','cancelled'))
  ) THEN
    RAISE EXCEPTION 'background pregeneration coordinator state transition is invalid' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;

CREATE TRIGGER library_background_pregeneration_profiles_immutable
  BEFORE UPDATE OR DELETE ON carlina.library_background_pregeneration_profiles
  FOR EACH ROW EXECUTE FUNCTION carlina.reject_background_pregeneration_profile_rewrite();
CREATE TRIGGER library_background_pregeneration_profiles_truncate_guard
  BEFORE TRUNCATE ON carlina.library_background_pregeneration_profiles
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();
CREATE TRIGGER library_background_pregeneration_current_rewrite_guard
  BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_background_pregeneration_current
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_background_pregeneration_current();
CREATE TRIGGER library_background_pregeneration_current_truncate_guard
  BEFORE TRUNCATE ON carlina.library_background_pregeneration_current
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();
CREATE CONSTRAINT TRIGGER library_background_pregeneration_profiles_valid
  AFTER INSERT ON carlina.library_background_pregeneration_profiles
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_background_pregeneration_profile();

CREATE TRIGGER review_pregeneration_windows_rewrite_guard
  BEFORE UPDATE OR DELETE ON carlina.review_pregeneration_windows
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_review_pregeneration_window();
CREATE TRIGGER review_pregeneration_windows_truncate_guard
  BEFORE TRUNCATE ON carlina.review_pregeneration_windows
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();
CREATE TRIGGER review_pregeneration_claims_update_guard
  BEFORE UPDATE ON carlina.review_pregeneration_claims
  FOR EACH ROW EXECUTE FUNCTION carlina.reject_review_pregeneration_claim_update();
CREATE TRIGGER review_pregeneration_claims_truncate_guard
  BEFORE TRUNCATE ON carlina.review_pregeneration_claims
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();
CREATE CONSTRAINT TRIGGER review_pregeneration_windows_valid
  AFTER INSERT OR UPDATE ON carlina.review_pregeneration_windows
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_review_pregeneration_window();
CREATE CONSTRAINT TRIGGER review_pregeneration_claims_valid
  AFTER INSERT ON carlina.review_pregeneration_claims
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_review_pregeneration_window();

CREATE CONSTRAINT TRIGGER review_pregeneration_origin_valid
  AFTER INSERT ON carlina.review_pregeneration_origins DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION carlina.validate_review_pregeneration_origin();
CREATE TRIGGER review_pregeneration_origin_guard
  BEFORE UPDATE OR DELETE ON carlina.review_pregeneration_origins
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_review_pregeneration_origin();
CREATE TRIGGER review_pregeneration_origin_truncate_guard
  BEFORE TRUNCATE ON carlina.review_pregeneration_origins
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();

CREATE TRIGGER library_background_pregeneration_jobs_guard
  BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_background_pregeneration_jobs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_background_pregeneration_job();
CREATE TRIGGER library_background_pregeneration_jobs_truncate_guard
  BEFORE TRUNCATE ON carlina.library_background_pregeneration_jobs
  EXECUTE FUNCTION carlina.reject_background_pregeneration_truncate();

CREATE TRIGGER libraries_create_default_background_pregeneration_profile
  AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.create_default_background_pregeneration_profile();

COMMENT ON TABLE carlina.library_background_pregeneration_profiles IS 'Append-only owner/manager scheduling configuration; never derivative policy identity.';
COMMENT ON TABLE carlina.review_pregeneration_origins IS 'Private direct-job Review provenance; a one-way protection mark prevents cancellation after ordinary work adopts it.';
