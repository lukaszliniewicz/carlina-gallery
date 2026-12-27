-- Existing immutable profiles, current heads, and coordinator jobs are retained.
-- Only future libraries receive the automatic refinement generation-one default.
ALTER TABLE carlina.library_background_pregeneration_profiles
    DROP CONSTRAINT library_background_pregeneration_profiles_mode_check,
    DROP CONSTRAINT library_background_pregeneration_profiles_check2;

ALTER TABLE carlina.library_background_pregeneration_profiles
    ADD CONSTRAINT library_background_pregeneration_profiles_mode_check
      CHECK(mode IN ('off','selected','all','policy','policy_refinement')),
    ADD CONSTRAINT library_background_pregeneration_profiles_check2
      CHECK((mode='off' AND cardinality(recipes)=0 AND cardinality(formats)=0)
         OR (mode='selected' AND cardinality(recipes)>0 AND cardinality(formats)>0)
         OR mode='all'
         OR (mode IN ('policy','policy_refinement') AND cardinality(recipes)=0 AND cardinality(formats)=0));

CREATE OR REPLACE FUNCTION carlina.create_default_background_pregeneration_profile() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE profile_identity uuid;
BEGIN
  INSERT INTO carlina.library_background_pregeneration_profiles
    (library_id,generation,mode,recipes,formats,recent_days,recent_limit,lightbox_recent_limit,max_outstanding,max_schedule_per_pass)
  VALUES(NEW.library_id,1,'policy_refinement','{}'::text[],'{}'::text[],30,1000,100,64,2)
  RETURNING profile_id INTO profile_identity;
  INSERT INTO carlina.library_background_pregeneration_current(library_id,profile_id,generation)
  VALUES(NEW.library_id,profile_identity,1);
  RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_background_pregeneration_profile() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE current_profile uuid; current_generation bigint;
BEGIN
  IF NEW.generation=1 THEN
    IF NEW.mode <> 'policy_refinement'
       OR cardinality(NEW.recipes) <> 0
       OR cardinality(NEW.formats) <> 0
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
