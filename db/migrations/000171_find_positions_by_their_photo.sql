-- Whenever a photo gets another place, its positions are looked up by the photo.
-- Without an index, that read all positions of the gallery for every photo.
CREATE INDEX asset_locations_asset ON carlina.asset_locations (asset_id);

-- Nothing has ever read this number.
ALTER TABLE carlina.asset_locations DROP COLUMN location_revision;
