-- Somebody can be in a photo without a face that anybody could frame, for example from
-- behind. That is a mark without a place. It counts for the photos of the person, and never
-- stands for how they look.
ALTER TABLE carlina.faces
    ALTER COLUMN x DROP NOT NULL,
    ALTER COLUMN y DROP NOT NULL,
    ALTER COLUMN width DROP NOT NULL,
    ALTER COLUMN height DROP NOT NULL,
    ADD CONSTRAINT faces_place_complete CHECK (num_nulls(x, y, width, height) IN (0, 4)),
    ADD CONSTRAINT faces_without_a_place CHECK (x IS NOT NULL OR (by_hand AND NOT skip_points AND store_id IS NULL AND landmarks IS NULL));

-- The same for whoever compares or shows the faces of somebody, without looking there.
ALTER TABLE carlina.person_faces ADD COLUMN unseen boolean NOT NULL DEFAULT FALSE;
