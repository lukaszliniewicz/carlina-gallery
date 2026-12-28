-- Previews can be JPEG XL, and there are three qualities. The names of their files end
-- in .jpg or .jxl. All that a gallery has by now are JPEG by libjpeg-turbo, which wrote
-- them with its quality 85.
ALTER TABLE carlina.previews
    ADD COLUMN format text NOT NULL DEFAULT 'jpeg' CHECK (format IN ('jpeg', 'jxl')),
    ADD COLUMN quality text NOT NULL DEFAULT 'libjpeg-85' CHECK (quality IN ('libjpeg-85', 'compact', 'balanced', 'fine'));

ALTER TABLE carlina.previews
    ALTER COLUMN format DROP DEFAULT,
    ALTER COLUMN quality DROP DEFAULT;
