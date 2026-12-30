-- A folder of this server can have a space at the end of its name. It is chosen like
-- any other, so it can be the one with the files of a Nextcloud source. A path without
-- its root is not enough, which the rule before this one let through for "/".
ALTER TABLE carlina.source_bindings
    DROP CONSTRAINT source_bindings_kind_shape,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND local_root_path IS NULL
            AND (
                (disk_root_reference IS NULL AND disk_path IS NULL)
                OR (disk_root_reference IS NOT NULL
                    AND disk_root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
                    AND disk_path IS NOT NULL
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
