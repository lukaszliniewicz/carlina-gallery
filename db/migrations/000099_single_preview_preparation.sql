-- Explicit plan2 presets coexist with unchanged plan1 captured intent.
ALTER TABLE carlina.library_derivative_preparation_refinement_plans
 DROP CONSTRAINT library_derivative_preparation_refinement_pl_plan_version_check,
 ADD COLUMN preparation_mode text NOT NULL DEFAULT 'policy',
 ADD COLUMN initial_pass_completed_at timestamptz,
 ADD CONSTRAINT derivative_preparation_mode_version CHECK (
  (plan_version=1 AND preparation_mode='policy' AND initial_pass_completed_at IS NULL)
  OR (plan_version=2 AND preparation_mode IN ('single_preview_quick','single_preview_direct'))
 );

CREATE OR REPLACE FUNCTION carlina.guard_derivative_preparation_refinement_plan() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' OR (TG_OP='UPDATE' AND (NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.library_id IS DISTINCT FROM OLD.library_id
  OR NEW.plan_version IS DISTINCT FROM OLD.plan_version OR NEW.preparation_mode IS DISTINCT FROM OLD.preparation_mode
  OR NEW.actor_auth_revision IS DISTINCT FROM OLD.actor_auth_revision OR NEW.created_at IS DISTINCT FROM OLD.created_at)) THEN
  RAISE EXCEPTION 'finite preparation captured intent is immutable' USING ERRCODE='55000';
 END IF;
 IF OLD.initial_pass_completed_at IS NOT NULL AND NEW.initial_pass_completed_at IS DISTINCT FROM OLD.initial_pass_completed_at THEN
  RAISE EXCEPTION 'initial preparation completion is one way' USING ERRCODE='55000';
 END IF;
 IF NEW.initial_pass_completed_at IS DISTINCT FROM OLD.initial_pass_completed_at AND (
  NEW.plan_version<>2 OR NEW.phase NOT IN ('preparing','completed','completed_with_issues')
  OR NEW.projection_state<>'clean'
  OR NOT carlina.has_derivative_preparation_refinement_worker_proof(NEW.run_id)
  OR NOT EXISTS (
   SELECT 1 FROM carlina.library_derivative_preparation_runs r
   JOIN carlina.library_derivative_preparation_states h ON h.latest_run_id=r.run_id
   JOIN carlina.library_derivative_preparation_execution_visibility_epochs e ON e.library_id=r.library_id
   WHERE r.run_id=NEW.run_id AND r.freeze_closed_at IS NOT NULL AND r.state='completed'
    AND e.generation=NEW.observed_visibility_generation
    AND r.frozen_count=(SELECT COALESCE(sum(s.initial_ready+s.failed+s.stale),0)
     FROM carlina.library_derivative_preparation_refinement_shards s WHERE s.run_id=r.run_id)
  )
 ) THEN
  RAISE EXCEPTION 'initial preparation completion requires the current closed cohort' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;

-- Start alone may create mode/version facts; a completion witness is always
-- earned by the live coordinator, including an empty captured cohort.
CREATE FUNCTION carlina.guard_single_preview_preparation_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.initial_pass_completed_at IS NOT NULL THEN
  RAISE EXCEPTION 'initial preparation begins incomplete' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER single_preview_preparation_insert_guard BEFORE INSERT
 ON carlina.library_derivative_preparation_refinement_plans FOR EACH ROW
 EXECUTE FUNCTION carlina.guard_single_preview_preparation_insert();

CREATE FUNCTION carlina.guard_single_preview_final_admission() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.final_operation_id IS NOT NULL AND (TG_OP='INSERT' OR NEW.final_operation_id IS DISTINCT FROM OLD.final_operation_id)
  AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_refinement_plans p
   WHERE p.run_id=NEW.run_id AND p.plan_version=2 AND p.initial_pass_completed_at IS NULL) THEN
  RAISE EXCEPTION 'single preview final work requires initial completion' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER single_preview_final_admission_guard BEFORE INSERT OR UPDATE OF final_operation_id
 ON carlina.library_derivative_preparation_refinement_items FOR EACH ROW
 EXECUTE FUNCTION carlina.guard_single_preview_final_admission();
