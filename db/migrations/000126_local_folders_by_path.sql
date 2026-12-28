-- A folder on this server is opened by its path for every scan. Until now it was
-- recognised by the numbers of its disk. They change with a restart or another
-- cable, and then its photos stayed away until somebody added the folder again.
DROP TRIGGER source_bindings_reject_identity_mutation ON carlina.source_bindings;
ALTER TABLE carlina.source_bindings
    -- Which folder was at the path when a scan last read it. The empty folder in
    -- the place of a drive that is not there is another one. Empty if the disk
    -- cannot say.
    ADD COLUMN local_folder_identity text NOT NULL DEFAULT '',
    DROP CONSTRAINT source_bindings_kind_shape,
    DROP COLUMN root_fingerprint,
    DROP COLUMN local_root_directory_fingerprint,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND local_root_path IS NULL
            AND runtime_available)
        OR
        (kind = 'local_readonly'
            AND nextcloud_source_grant_id IS NULL
            AND root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
            AND local_root_path IS NOT NULL
            AND length(local_root_path) BETWEEN 1 AND 4096
            AND local_root_path LIKE '/%'
            AND local_root_path !~ '//'
            AND local_root_path !~ '(^|/)[.][.]?($|/)')
    );

CREATE OR REPLACE FUNCTION carlina.reject_source_binding_identity_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF ROW(NEW.created_by, NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind, NEW.library_id, NEW.nextcloud_source_grant_id)
        IS DISTINCT FROM
        ROW(OLD.created_by, OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind, OLD.library_id, OLD.nextcloud_source_grant_id) THEN
        RAISE EXCEPTION 'source binding identity and provenance are immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER source_bindings_reject_identity_mutation
    BEFORE UPDATE OF created_by, provenance, root_reference, local_root_path, kind, library_id, nextcloud_source_grant_id ON carlina.source_bindings
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_binding_identity_mutation();
