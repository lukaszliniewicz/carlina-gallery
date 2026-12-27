-- The pictures that the gallery shows instead of the originals: up to three
-- sizes of a photo. The file of a row lies in its store at
-- previews/<first two characters of preview_id>/<preview_id>.jpg.
--
-- Nothing deletes these rows by cascade. The code that removes a photo has to
-- say what happens to the files, and fails if it forgets.
CREATE TABLE carlina.previews (
    preview_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    store_id uuid NOT NULL REFERENCES carlina.stores (store_id),
    size text NOT NULL CHECK (size IN ('small', 'medium', 'large')),
    width integer NOT NULL CHECK (width > 0),
    height integer NOT NULL CHECK (height > 0),
    byte_length bigint NOT NULL CHECK (byte_length > 0),
    sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    -- The round of the setting "previews" in which the picture was made.
    made_with integer NOT NULL CHECK (made_with > 0),
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    UNIQUE (revision_id, size),
    FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    FOREIGN KEY (asset_id, revision_id) REFERENCES carlina.asset_revisions (asset_id, revision_id)
);

CREATE INDEX previews_asset ON carlina.previews (asset_id);

-- Files that no row of carlina.previews names: replaced ones, and new ones
-- until their rows are published.
CREATE TABLE carlina.preview_files_to_delete (
    store_id uuid NOT NULL REFERENCES carlina.stores (store_id),
    object_key text NOT NULL,
    delete_after timestamptz NOT NULL,
    PRIMARY KEY (store_id, object_key)
);

CREATE INDEX preview_files_to_delete_due ON carlina.preview_files_to_delete (delete_after);

-- Finished preview jobs are deleted after a day. PostgreSQL then looks for
-- references in these tables, which have a row for every photo.
CREATE INDEX managed_ingests_job ON carlina.managed_ingests (job_id);
CREATE INDEX upload_intents_job ON carlina.upload_intents (job_id);
CREATE INDEX source_revision_inputs_job ON carlina.source_revision_inputs (acquisition_job_id);
CREATE INDEX asset_embeddings_job ON carlina.asset_embeddings (publication_job_id);
CREATE INDEX analysis_batch_items_job ON carlina.analysis_batch_items (job_id);
