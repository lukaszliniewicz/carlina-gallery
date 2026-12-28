-- What was called a derivative is a preview now. The default key of the store
-- changes with it.
ALTER TABLE carlina.libraries RENAME COLUMN derivative_store_id TO preview_store_id;
ALTER TABLE carlina.libraries RENAME CONSTRAINT libraries_derivative_store_id_fkey TO libraries_preview_store_id_fkey;
UPDATE carlina.stores SET backend_key = 'local-previews', updated_at = clock_timestamp()
WHERE backend_key = 'local-derivatives';
UPDATE carlina.deep_zoom_eviction_blobs SET backend_key = 'local-previews'
WHERE backend_key = 'local-derivatives';
COMMENT ON TABLE carlina.libraries IS 'A library of photos, with the stores of its originals and of its previews';
