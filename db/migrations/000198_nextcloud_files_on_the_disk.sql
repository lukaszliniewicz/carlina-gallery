-- A Nextcloud source can read the same files straight from a folder on this
-- server. It still changes them through WebDAV. Both paths name the configured
-- root and the chosen folder below it, or neither, and only Nextcloud sources
-- can have them.
ALTER TABLE carlina.source_bindings
    ADD COLUMN disk_root_reference text,
    ADD COLUMN disk_path text,
    DROP CONSTRAINT source_bindings_kind_shape,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND local_root_path IS NULL
            AND (
                (disk_root_reference IS NULL AND disk_path IS NULL)
                OR (disk_root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
                    AND disk_path IS NOT NULL
                    AND disk_path = btrim(disk_path)
                    AND length(disk_path) BETWEEN 1 AND 4096
                    AND disk_path LIKE '/%'
                    AND (disk_path = '/' OR disk_path !~ '/$')
                    AND disk_path !~ '//'
                    AND disk_path !~ '(^|/)[.][.]?($|/)'
                    AND disk_path !~ '[[:cntrl:]]'
                    AND position(chr(92) in disk_path) = 0
                    AND NOT ('.carlina-trash' = ANY(string_to_array(trim(both '/' from disk_path), '/'))))
            ))
        OR
        (kind = 'local_readonly'
            AND nextcloud_source_grant_id IS NULL
            AND root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
            AND local_root_path IS NOT NULL
            AND length(local_root_path) BETWEEN 1 AND 4096
            AND local_root_path LIKE '/%'
            AND local_root_path !~ '//'
            AND local_root_path !~ '(^|/)[.][.]?($|/)'
            AND disk_root_reference IS NULL
            AND disk_path IS NULL)
    );

COMMENT ON COLUMN carlina.source_bindings.disk_root_reference IS
    'Nextcloud only: the configured root that holds a copy of the files on this server; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.disk_path IS
    'Nextcloud only: the folder below that root with the same files; never a host path.';
