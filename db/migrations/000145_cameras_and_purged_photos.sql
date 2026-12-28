-- The cameras of a library, without reading what else is known about its photos.
CREATE INDEX photo_details_camera ON carlina.photo_details (library_id, camera_model, COALESCE(camera_make, ''));

-- The program now takes finally deleted photos out of the list itself.
DROP TRIGGER assets_unlist_purged ON carlina.assets;
DROP FUNCTION carlina.unlist_purged_photo();
