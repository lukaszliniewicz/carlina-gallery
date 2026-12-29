-- A photo can also be uploaded into a folder on this server that the gallery may
-- change. Such an upload uses the columns that those to Nextcloud have:
--   spool_token        the name of the part in the folder that has the file until all
--                      of it is there. If the upload has failed, that is still there,
--                      unless this is NULL.
--   remote_final_path  where the file goes, in the paths of the source.
--   remote_etag        the ETag of the file. It is stored before the file gets its
--                      name, so that it is known again after an interruption.
--   remote_outcome     'verified' when it has its name, 'conflict' if that was taken.
-- Names on a disk can have characters and spaces that the ones in Nextcloud cannot.
ALTER TABLE carlina.upload_intents
    DROP CONSTRAINT upload_intents_destination_kind_value,
    ADD CONSTRAINT upload_intents_destination_kind_value CHECK (destination_kind IN ('managed_originals', 'nextcloud_dav', 'local_folder')),
    DROP CONSTRAINT upload_intents_destination_shape,
    ADD CONSTRAINT upload_intents_destination_shape CHECK ((destination_kind = 'managed_originals') = (source_binding_id IS NULL)),
    DROP CONSTRAINT upload_intents_relative_child_format,
    ADD CONSTRAINT upload_intents_relative_child_format CHECK (
        octet_length(relative_child) BETWEEN 1 AND 4096 AND relative_child LIKE '/%' AND relative_child !~ '//' AND relative_child !~ '(^|/)(\.{1,2})(/|$)'
        AND (destination_kind = 'local_folder' OR relative_child = btrim(relative_child) AND position('\' IN relative_child) = 0)),
    DROP CONSTRAINT upload_intents_remote_final_path_format,
    ADD CONSTRAINT upload_intents_remote_final_path_format CHECK (
        remote_final_path IS NULL
        OR octet_length(remote_final_path) BETWEEN 2 AND 4096 AND remote_final_path LIKE '/%' AND remote_final_path !~ '//'
        AND remote_final_path !~ '(^|/)(\.{1,2})(/|$)'
        AND (destination_kind = 'local_folder' OR remote_final_path = btrim(remote_final_path)
            AND position('\' IN remote_final_path) = 0 AND remote_final_path !~ '[[:cntrl:]]')),
    DROP CONSTRAINT upload_intents_source_link_requires_verified_remote,
    ADD CONSTRAINT upload_intents_source_link_requires_verified_remote CHECK (
        source_object_id IS NULL AND materialization_id IS NULL
        OR destination_kind IN ('nextcloud_dav', 'local_folder') AND remote_outcome = 'verified'),
    DROP CONSTRAINT upload_intents_nextcloud_remote_shape,
    ADD CONSTRAINT upload_intents_remote_shape CHECK (
        (source_object_id IS NULL) = (materialization_id IS NULL)
        AND CASE destination_kind
            WHEN 'managed_originals' THEN
                num_nonnulls(remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome, remote_etag, remote_file_id) = 0
            WHEN 'nextcloud_dav' THEN
                num_nulls(remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome) = 0
                AND (remote_outcome = 'verified' OR num_nonnulls(remote_etag, remote_file_id) = 0)
            ELSE
                num_nulls(remote_final_path, remote_outcome) = 0 AND num_nonnulls(remote_transport, remote_upload_id, remote_file_id) = 0
                AND (remote_outcome <> 'verified' OR remote_etag IS NOT NULL) AND (remote_etag IS NULL OR sha256 IS NOT NULL)
        END);

CREATE INDEX upload_intents_left_parts ON carlina.upload_intents (updated_at)
    WHERE destination_kind = 'local_folder' AND spool_token IS NOT NULL AND state IN ('failed', 'conflict');
