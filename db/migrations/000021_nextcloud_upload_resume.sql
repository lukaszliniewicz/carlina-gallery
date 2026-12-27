-- Durable private facts for a Nextcloud browser upload.  These values stay
-- server-side: no credential, DAV origin, or provider URL is stored here.
ALTER TABLE carlina.upload_intents
    ADD COLUMN remote_transport text,
    ADD COLUMN spool_token character(43),
    ADD COLUMN remote_upload_id character(43),
    ADD COLUMN remote_final_path text,
    ADD COLUMN remote_outcome text,
    ADD COLUMN remote_etag text,
    ADD COLUMN remote_file_id text,
    ADD COLUMN source_object_id uuid,
    ADD COLUMN materialization_id uuid,
    ADD CONSTRAINT upload_intents_remote_transport_value CHECK (
        remote_transport IS NULL OR remote_transport IN ('ordinary', 'chunked_v2')
    ),
    ADD CONSTRAINT upload_intents_spool_token_format CHECK (
        spool_token IS NULL OR spool_token ~ '^[A-Za-z0-9_-]{43}$'
    ),
    ADD CONSTRAINT upload_intents_remote_upload_id_format CHECK (
        remote_upload_id IS NULL OR remote_upload_id ~ '^[A-Za-z0-9_-]{43}$'
    ),
    ADD CONSTRAINT upload_intents_remote_final_path_format CHECK (
        remote_final_path IS NULL OR (
            remote_final_path = btrim(remote_final_path)
            AND octet_length(remote_final_path) BETWEEN 2 AND 4096
            AND remote_final_path LIKE '/%'
            AND remote_final_path NOT LIKE '//%'
            AND remote_final_path NOT LIKE '%//%'
            AND position(E'\\' IN remote_final_path) = 0
            AND remote_final_path !~ '[[:cntrl:]]'
            AND remote_final_path !~ E'(^|/)(\\.{1,2})(/|$)'
        )
    ),
    ADD CONSTRAINT upload_intents_remote_outcome_value CHECK (
        remote_outcome IS NULL OR remote_outcome IN ('pending', 'verified', 'conflict')
    ),
    ADD CONSTRAINT upload_intents_remote_etag_format CHECK (
        remote_etag IS NULL OR (
            remote_etag = btrim(remote_etag)
            AND length(remote_etag) BETWEEN 1 AND 1024
            AND remote_etag !~ '[[:cntrl:]]'
        )
    ),
    ADD CONSTRAINT upload_intents_remote_file_id_format CHECK (
        remote_file_id IS NULL OR (
            remote_file_id = btrim(remote_file_id)
            AND length(remote_file_id) BETWEEN 1 AND 1024
            AND remote_file_id !~ '[[:cntrl:]]'
        )
    ),
    ADD CONSTRAINT upload_intents_nextcloud_remote_shape CHECK (
        (
            destination_kind = 'managed_originals'
            AND remote_transport IS NULL AND spool_token IS NULL
            AND remote_upload_id IS NULL AND remote_final_path IS NULL
            AND remote_outcome IS NULL AND remote_etag IS NULL
            AND remote_file_id IS NULL AND source_object_id IS NULL
            AND materialization_id IS NULL
        )
        OR
        (
            destination_kind = 'nextcloud_dav'
            AND remote_transport IS NOT NULL AND spool_token IS NOT NULL
            AND remote_upload_id IS NOT NULL AND remote_final_path IS NOT NULL
            AND remote_outcome IS NOT NULL
            AND (
                (
                    remote_outcome = 'pending'
                    AND remote_etag IS NULL AND remote_file_id IS NULL
                    AND source_object_id IS NULL AND materialization_id IS NULL
                )
                OR (
                    remote_outcome = 'conflict'
                    AND remote_etag IS NULL AND remote_file_id IS NULL
                    AND source_object_id IS NULL AND materialization_id IS NULL
                )
                OR (
                    remote_outcome = 'verified'
                    AND (
                        (source_object_id IS NULL AND materialization_id IS NULL)
                        OR (source_object_id IS NOT NULL AND materialization_id IS NOT NULL)
                    )
                )
            )
        )
    ),
    ADD CONSTRAINT upload_intents_source_link_requires_verified_remote CHECK (
        (source_object_id IS NULL AND materialization_id IS NULL)
        OR (destination_kind = 'nextcloud_dav' AND remote_outcome = 'verified')
    );

-- These keys let upload_intents prove that both links belong to its exact
-- library and source binding, not merely to an unrelated globally valid UUID.
ALTER TABLE carlina.source_materializations
    ADD CONSTRAINT source_materializations_upload_identity_unique
    UNIQUE (materialization_id, source_object_id, source_binding_id, library_id);

ALTER TABLE carlina.upload_intents
    ADD CONSTRAINT upload_intents_source_object_binding_library_fk
    FOREIGN KEY (source_object_id, source_binding_id, library_id)
    REFERENCES carlina.source_objects (source_object_id, source_binding_id, library_id)
    ON DELETE RESTRICT,
    ADD CONSTRAINT upload_intents_materialization_source_identity_fk
    FOREIGN KEY (materialization_id, source_object_id, source_binding_id, library_id)
    REFERENCES carlina.source_materializations (
        materialization_id, source_object_id, source_binding_id, library_id
    )
    ON DELETE RESTRICT;

CREATE UNIQUE INDEX upload_intents_spool_token_unique
    ON carlina.upload_intents (spool_token)
    WHERE spool_token IS NOT NULL;

CREATE UNIQUE INDEX upload_intents_materialization_unique
    ON carlina.upload_intents (materialization_id)
    WHERE materialization_id IS NOT NULL;

CREATE INDEX upload_intents_nextcloud_resume
    ON carlina.upload_intents (source_binding_id, state, updated_at, upload_id)
    WHERE destination_kind = 'nextcloud_dav' AND remote_outcome = 'pending';

COMMENT ON COLUMN carlina.upload_intents.spool_token IS
    'Opaque server-side 256-bit upload-spool token; it is not a filesystem path and is never serialized to the browser.';
COMMENT ON COLUMN carlina.upload_intents.remote_upload_id IS
    'Opaque caller-owned high-entropy Nextcloud resumable-upload collection identity; never a URL.';
COMMENT ON COLUMN carlina.upload_intents.remote_final_path IS
    'Canonical DAV path relative to the authenticated Files root; no DAV origin or credential is persisted.';

CREATE FUNCTION carlina.sync_upload_intent_from_source_materialization()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.state = 'cached' THEN
        UPDATE carlina.upload_intents
        SET state = 'inspecting', asset_id = NEW.asset_id,
            revision_id = NEW.revision_id, job_id = NEW.inspection_job_id,
            failure_code = NULL, completed_at = NULL,
            updated_at = clock_timestamp()
        WHERE materialization_id = NEW.materialization_id
          AND state IN ('publishing', 'reconciling', 'inspecting');
    ELSIF NEW.state = 'failed' THEN
        UPDATE carlina.upload_intents
        SET state = 'failed', asset_id = NULL, revision_id = NULL, job_id = NULL,
            failure_code = 'source_materialization_failed',
            completed_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE materialization_id = NEW.materialization_id
          AND state IN ('publishing', 'reconciling', 'inspecting');
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER source_materialization_sync_upload_intent
AFTER UPDATE OF state ON carlina.source_materializations
FOR EACH ROW
WHEN (OLD.state IS DISTINCT FROM NEW.state AND NEW.state IN ('cached', 'failed'))
EXECUTE FUNCTION carlina.sync_upload_intent_from_source_materialization();

COMMENT ON FUNCTION carlina.sync_upload_intent_from_source_materialization() IS
    'Projects a linked source materialization outcome into a Nextcloud browser upload intent; source linking handles already-cached replays directly.';
