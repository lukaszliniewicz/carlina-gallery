-- This index is for the way from a tag to its photos. To see whether a photo has one of
-- several tags, the primary key is right, with one search for each photo. PostgreSQL 18
-- takes both for equally good if this one is sorted by photo as well, and then searches
-- for every tag of every photo.
DROP INDEX carlina.photo_tags_tag;
CREATE INDEX photo_tags_tag ON carlina.photo_tags (tag_id) INCLUDE (asset_id);
