-- What a photo shows, in 64 bits: internal/media.Fingerprint of its small
-- preview. Copies that were scaled or saved again differ in a few bits. Nothing
-- reads it yet. Together with the SHA-256 of the originals it will find photos
-- that are there twice.
ALTER TABLE carlina.previews
    ADD COLUMN fingerprint bigint,
    ADD CONSTRAINT previews_fingerprint_of_small CHECK (fingerprint IS NULL OR size = 'small');
