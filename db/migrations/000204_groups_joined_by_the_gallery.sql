-- The gallery now makes one group of two that are clearly the same person. That is no
-- decision of somebody, so the group can become part of another one later.
ALTER TABLE carlina.people_joined ADD COLUMN by_gallery boolean NOT NULL DEFAULT FALSE;

-- The detector has to be surer of a face now that others are compared with. This leaves
-- fewer faces for some people. More are chosen as soon as somebody says something about
-- them.
DELETE FROM carlina.exemplars AS exemplar USING carlina.faces AS face
WHERE face.face_id = exemplar.face_id AND NOT face.by_hand AND face.score < 0.85;
