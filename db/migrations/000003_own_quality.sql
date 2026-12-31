-- Somebody can choose a number of their own for the program that writes the previews, such as
-- "q72", in place of one of the three names.
ALTER TABLE carlina.previews DROP CONSTRAINT previews_quality_check;
ALTER TABLE carlina.previews ADD CONSTRAINT previews_quality_check
    CHECK (quality IN ('libjpeg-85', 'compact', 'balanced', 'fine') OR quality ~ '^q[5-9][0-9]$');
