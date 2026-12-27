-- Activation writes decisions in bounded pages. Dirty each affected binding
-- once per statement while preserving the decision fields that drive the
-- preparation-stage projection.
DROP TRIGGER source_selection_decisions_stage_projection_dirty
    ON carlina.source_selection_decisions;
DROP FUNCTION carlina.source_preparation_stage_projection_decision_dirty();

CREATE FUNCTION carlina.source_preparation_stage_projection_decisions_dirty()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE binding uuid;
BEGIN
 IF TG_OP = 'INSERT' THEN
  FOR binding IN
   SELECT DISTINCT decision.source_binding_id
   FROM selection_decisions_new AS decision
   ORDER BY decision.source_binding_id
  LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 ELSIF TG_OP = 'DELETE' THEN
  FOR binding IN
   SELECT DISTINCT decision.source_binding_id
   FROM selection_decisions_old AS decision
   ORDER BY decision.source_binding_id
  LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 ELSE
  -- The composite decision identity can change. Keep both old and new scopes
  -- for those rows, and ignore evaluation-only updates to path, ordinal, or time.
  FOR binding IN
   WITH changed AS (
    SELECT old_decision.source_binding_id AS old_binding,
           new_decision.source_binding_id AS new_binding
    FROM selection_decisions_old AS old_decision
    FULL JOIN selection_decisions_new AS new_decision
      USING (source_object_id, policy_id)
    WHERE ROW(old_decision.source_binding_id, old_decision.action)
       IS DISTINCT FROM
          ROW(new_decision.source_binding_id, new_decision.action)
   ), bindings AS (
    SELECT old_binding AS id FROM changed
    UNION
    SELECT new_binding FROM changed
   )
   SELECT id FROM bindings WHERE id IS NOT NULL ORDER BY id
  LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 END IF;
 RETURN NULL;
END; $$;

CREATE TRIGGER source_selection_decisions_stage_projection_insert
AFTER INSERT ON carlina.source_selection_decisions
REFERENCING NEW TABLE AS selection_decisions_new
FOR EACH STATEMENT
EXECUTE FUNCTION carlina.source_preparation_stage_projection_decisions_dirty();

CREATE TRIGGER source_selection_decisions_stage_projection_update
AFTER UPDATE ON carlina.source_selection_decisions
REFERENCING OLD TABLE AS selection_decisions_old
            NEW TABLE AS selection_decisions_new
FOR EACH STATEMENT
EXECUTE FUNCTION carlina.source_preparation_stage_projection_decisions_dirty();

CREATE TRIGGER source_selection_decisions_stage_projection_delete
AFTER DELETE ON carlina.source_selection_decisions
REFERENCING OLD TABLE AS selection_decisions_old
FOR EACH STATEMENT
EXECUTE FUNCTION carlina.source_preparation_stage_projection_decisions_dirty();
