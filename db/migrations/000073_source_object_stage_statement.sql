-- A grant invalidation can change thousands of objects under the fixed failure
-- persistence budget. Dirty each binding once per statement event, not
-- once per object. Keep the existing current-scope and dirty-generation helper;
-- separate statements (including restored authority) still recheck that scope.
-- A mixed INSERT ... ON CONFLICT UPDATE has separate insert/update events;
-- each may advance the same binding once, which remains safe under the CAS.
DROP TRIGGER source_objects_stage_projection_dirty ON carlina.source_objects;
DROP FUNCTION carlina.source_preparation_stage_projection_object_dirty();

CREATE FUNCTION carlina.source_preparation_stage_projection_objects_dirty()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE binding uuid;
BEGIN
 IF TG_OP='INSERT' THEN
  FOR binding IN SELECT DISTINCT source_binding_id FROM stage_objects_new ORDER BY source_binding_id LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 ELSIF TG_OP='DELETE' THEN
  FOR binding IN SELECT DISTINCT source_binding_id FROM stage_objects_old ORDER BY source_binding_id LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 ELSE
  -- Transition tables require an UPDATE trigger without an OF column list.
  -- Compare the actual projection inputs, including any BEFORE-trigger edits;
  -- timestamp-only and no-op updates need no new projection generation.
  FOR binding IN
   WITH changed AS (
    SELECT o.source_binding_id AS old_binding, n.source_binding_id AS new_binding
    FROM stage_objects_old o FULL JOIN stage_objects_new n USING(source_object_id)
    WHERE ROW(o.source_binding_id,o.seen_scan_id,o.state,o.mutation_state,o.is_collection,
              o.etag,o.content_length,o.media_type,o.name,o.modified_at)
       IS DISTINCT FROM
          ROW(n.source_binding_id,n.seen_scan_id,n.state,n.mutation_state,n.is_collection,
              n.etag,n.content_length,n.media_type,n.name,n.modified_at)
   ), bindings AS (
    SELECT old_binding AS id FROM changed UNION SELECT new_binding FROM changed
   )
   SELECT id FROM bindings WHERE id IS NOT NULL ORDER BY id
  LOOP
   PERFORM carlina.mark_source_preparation_stage_projection_binding_dirty(binding);
  END LOOP;
 END IF;
 RETURN NULL;
END; $$;

CREATE TRIGGER source_objects_stage_projection_insert
AFTER INSERT ON carlina.source_objects REFERENCING NEW TABLE AS stage_objects_new
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_preparation_stage_projection_objects_dirty();
CREATE TRIGGER source_objects_stage_projection_update
AFTER UPDATE ON carlina.source_objects
REFERENCING OLD TABLE AS stage_objects_old NEW TABLE AS stage_objects_new
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_preparation_stage_projection_objects_dirty();
CREATE TRIGGER source_objects_stage_projection_delete
AFTER DELETE ON carlina.source_objects REFERENCING OLD TABLE AS stage_objects_old
FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_preparation_stage_projection_objects_dirty();
