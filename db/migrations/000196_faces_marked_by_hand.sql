-- A face that somebody has marked: its place, without what a detector found.
-- The cut-out, points and vector may come later from a job. A mark belongs to the
-- photo's revision directly, so it does not depend on a face search being there.
ALTER TABLE carlina.faces
    ADD COLUMN by_hand boolean NOT NULL DEFAULT FALSE,
    -- A mark on a photo whose size changed may show somebody else now. Its job
    -- makes only the cut-out and looks for no points.
    ADD COLUMN skip_points boolean NOT NULL DEFAULT FALSE,
    ALTER COLUMN landmarks DROP NOT NULL,
    ALTER COLUMN score DROP NOT NULL,
    ALTER COLUMN pixels DROP NOT NULL,
    ALTER COLUMN store_id DROP NOT NULL,
    ALTER COLUMN cutout_x DROP NOT NULL,
    ALTER COLUMN cutout_y DROP NOT NULL,
    ALTER COLUMN cutout_width DROP NOT NULL,
    ALTER COLUMN cutout_height DROP NOT NULL,
    ALTER COLUMN byte_length DROP NOT NULL,
    ALTER COLUMN sha256 DROP NOT NULL;

ALTER TABLE carlina.faces
    DROP CONSTRAINT faces_revision_id_fkey,
    ADD CONSTRAINT faces_revision_id_fkey FOREIGN KEY (revision_id) REFERENCES carlina.asset_revisions (revision_id);

ALTER TABLE carlina.faces
    ADD CONSTRAINT faces_by_hand_score CHECK (by_hand = (score IS NULL)),
    ADD CONSTRAINT faces_points_pair CHECK ((landmarks IS NULL) = (pixels IS NULL)),
    ADD CONSTRAINT faces_points_need_cutout CHECK (landmarks IS NULL OR store_id IS NOT NULL),
    ADD CONSTRAINT faces_cutout_complete CHECK (
        (store_id IS NULL AND cutout_x IS NULL AND cutout_y IS NULL AND cutout_width IS NULL
            AND cutout_height IS NULL AND byte_length IS NULL AND sha256 IS NULL)
        OR (store_id IS NOT NULL AND cutout_x IS NOT NULL AND cutout_y IS NOT NULL AND cutout_width IS NOT NULL
            AND cutout_height IS NOT NULL AND byte_length IS NOT NULL AND sha256 IS NOT NULL)),
    ADD CONSTRAINT faces_finds_complete CHECK (
        by_hand OR (landmarks IS NOT NULL AND pixels IS NOT NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL)),
    ADD CONSTRAINT faces_only_marks_skip_points CHECK (by_hand OR NOT skip_points);

CREATE INDEX faces_by_hand_revision ON carlina.faces (revision_id) WHERE by_hand;
