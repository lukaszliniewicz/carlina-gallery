-- Bulk source invalidation must not repeat the derivative visibility callback
-- for every object. The existing helper retains transaction-local coalescing,
-- epoch-scoped jobs and execution lease fencing for each affected library.
DROP TRIGGER source_objects_derivative_preparation_execution_visibility_epoch ON carlina.source_objects;
DROP TRIGGER source_objects_dprep_exec_id ON carlina.source_objects;

CREATE FUNCTION carlina.source_objects_derivative_preparation_execution_dirty()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
 IF TG_OP='INSERT' THEN
  FOR affected_library IN SELECT DISTINCT library_id FROM derivative_objects_new ORDER BY library_id LOOP
   PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END LOOP;
 ELSIF TG_OP='DELETE' THEN
  FOR affected_library IN SELECT DISTINCT library_id FROM derivative_objects_old ORDER BY library_id LOOP
   PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END LOOP;
 ELSE
  -- UPDATE transition tables cannot use an OF list. Compare the actual
  -- visibility inputs, including BEFORE-trigger edits, and retain both scopes
  -- if an object's identity or library changes. Observation-only/no-op writes
  -- must not put derivative status into permanent refresh.
  FOR affected_library IN
   WITH changed AS (
    SELECT o.library_id AS old_library, n.library_id AS new_library
    FROM derivative_objects_old o FULL JOIN derivative_objects_new n USING(source_object_id)
    WHERE ROW(o.library_id,o.state,o.mutation_state,o.is_collection,o.etag,
              o.content_length,o.media_type,o.name,o.modified_at)
       IS DISTINCT FROM
          ROW(n.library_id,n.state,n.mutation_state,n.is_collection,n.etag,
              n.content_length,n.media_type,n.name,n.modified_at)
   ), libraries AS (
    SELECT old_library AS id FROM changed UNION SELECT new_library FROM changed
   )
   SELECT id FROM libraries WHERE id IS NOT NULL ORDER BY id
  LOOP
   PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END LOOP;
 END IF;
 RETURN NULL;
END; $$;

CREATE TRIGGER source_objects_derivative_preparation_execution_insert
AFTER INSERT ON carlina.source_objects REFERENCING NEW TABLE AS derivative_objects_new
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_objects_derivative_preparation_execution_dirty();
CREATE TRIGGER source_objects_derivative_preparation_execution_update
AFTER UPDATE ON carlina.source_objects
REFERENCING OLD TABLE AS derivative_objects_old NEW TABLE AS derivative_objects_new
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_objects_derivative_preparation_execution_dirty();
CREATE TRIGGER source_objects_derivative_preparation_execution_delete
AFTER DELETE ON carlina.source_objects REFERENCING OLD TABLE AS derivative_objects_old
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_objects_derivative_preparation_execution_dirty();
