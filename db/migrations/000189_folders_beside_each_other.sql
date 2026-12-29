-- A library can have several folders of one disk, as it can of one Nextcloud. The
-- gallery makes sure that none lies in another.
DROP INDEX carlina.source_bindings_local_root_unique;
CREATE UNIQUE INDEX source_bindings_local_root_unique
    ON carlina.source_bindings (library_id, root_reference, local_root_path)
    WHERE kind = 'local_readonly' AND state = 'active';
