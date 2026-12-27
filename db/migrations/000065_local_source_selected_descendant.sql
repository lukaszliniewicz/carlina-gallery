-- A local source binding names one opaque operator configured root plus one
-- immutable canonical descendant.  The descendant is always relative to the
-- configured root; it is never a host path.
ALTER TABLE carlina.source_bindings
    ADD COLUMN local_root_path text,
    ADD COLUMN local_root_directory_fingerprint character(64);

UPDATE carlina.source_bindings
SET local_root_path = '/',
    -- A fresh process must prove the actual selected directory before any
    -- legacy local binding can resume. No historical host descriptor is
    -- available to this migration, so this reserved zero sentinel is never a
    -- qualified identity and deliberately fails closed on every runtime sync.
    local_root_directory_fingerprint = repeat('0', 64),
    -- The migration has no retained descriptor for legacy bindings.  Keep
    -- them unavailable until an operator deliberately creates a new binding;
    -- otherwise an old path could silently become a different directory.
    runtime_available = FALSE
WHERE kind = 'local_readonly';

ALTER TABLE carlina.source_bindings
    DROP CONSTRAINT source_bindings_kind_shape,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND root_fingerprint IS NULL
            AND local_root_path IS NULL
            AND local_root_directory_fingerprint IS NULL
            AND runtime_available)
        OR
        (kind = 'local_readonly'
            AND nextcloud_source_grant_id IS NULL
            AND root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
            AND root_fingerprint IS NOT NULL
            AND local_root_path IS NOT NULL
            AND local_root_directory_fingerprint IS NOT NULL
            AND local_root_directory_fingerprint ~ '^[0-9a-f]{64}$'
            AND local_root_path = btrim(local_root_path)
            AND length(local_root_path) BETWEEN 1 AND 4096
            AND local_root_path LIKE '/%'
            AND local_root_path !~ '//'
            AND local_root_path !~ '(^|/)[.][.]?($|/)'
            AND local_root_path !~ '[[:cntrl:]]'
            AND position(chr(92) in local_root_path) = 0)
    );

CREATE OR REPLACE FUNCTION carlina.reject_source_binding_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.provenance IS DISTINCT FROM OLD.provenance
        OR NEW.root_reference IS DISTINCT FROM OLD.root_reference
        OR NEW.local_root_path IS DISTINCT FROM OLD.local_root_path
        OR NEW.local_root_directory_fingerprint IS DISTINCT FROM OLD.local_root_directory_fingerprint
        OR NEW.root_fingerprint IS DISTINCT FROM OLD.root_fingerprint
        OR NEW.kind IS DISTINCT FROM OLD.kind
        OR NEW.library_id IS DISTINCT FROM OLD.library_id
        OR NEW.nextcloud_source_grant_id IS DISTINCT FROM OLD.nextcloud_source_grant_id THEN
        RAISE EXCEPTION 'source binding identity and provenance are immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER source_bindings_reject_identity_mutation ON carlina.source_bindings;
CREATE TRIGGER source_bindings_reject_identity_mutation
    BEFORE UPDATE OF created_by, provenance, root_reference, local_root_path, local_root_directory_fingerprint, root_fingerprint, kind,
        library_id, nextcloud_source_grant_id ON carlina.source_bindings
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_binding_identity_mutation();

COMMENT ON COLUMN carlina.source_bindings.root_reference IS
    'DAV: canonical DAV root. Local: opaque operator configured-root ID; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.local_root_path IS
    'Local only: immutable canonical NFC descendant relative to the configured root; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.local_root_directory_fingerprint IS
    'Local only: private root-scoped immutable selected-directory provenance; never a host path or browser field.';
