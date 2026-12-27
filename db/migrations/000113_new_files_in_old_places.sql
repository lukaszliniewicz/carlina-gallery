-- A photo in the trash keeps the place it came from. Somebody can save another
-- file there, and both exist. Before, the second one made every scan of the
-- folder fail.
DROP INDEX carlina.source_objects_active_path;
CREATE UNIQUE INDEX source_objects_active_path
    ON carlina.source_objects (source_grant_id, path)
    WHERE state = 'active' AND mutation_state = 'active';
DROP INDEX carlina.source_objects_active_binding_path;
CREATE UNIQUE INDEX source_objects_active_binding_path
    ON carlina.source_objects (source_binding_id, path)
    WHERE state = 'active' AND mutation_state = 'active';
