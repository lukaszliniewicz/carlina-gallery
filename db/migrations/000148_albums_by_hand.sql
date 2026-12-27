-- Whether somebody has put the photos of an album in order. Until then, an order
-- by hand begins with the one by date.
ALTER TABLE carlina.albums ADD COLUMN arranged boolean NOT NULL DEFAULT FALSE;
UPDATE carlina.albums SET arranged = TRUE WHERE photo_order = 'hand';

-- Who has added a photo.
CREATE INDEX upload_intents_asset ON carlina.upload_intents (asset_id) WHERE asset_id IS NOT NULL;
