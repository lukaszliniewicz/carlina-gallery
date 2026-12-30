-- Many RAW files have a JPEG from the camera in them, which can be used in place of the photo
-- that the gallery develops. Everything made of a photo later has to come from the same picture,
-- and the size does not always tell the two apart. What was read before this step was developed.
ALTER TABLE carlina.asset_revisions ADD COLUMN camera_picture boolean DEFAULT false NOT NULL;
COMMENT ON COLUMN carlina.asset_revisions.camera_picture IS 'Read from the JPEG that the camera has put into the RAW file';
