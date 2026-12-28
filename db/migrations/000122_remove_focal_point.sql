-- The focal point chose what a cropped preview showed. No preview is cropped any
-- more.
ALTER TABLE carlina.assets DROP COLUMN focal_x, DROP COLUMN focal_y, DROP COLUMN focal_revision;
