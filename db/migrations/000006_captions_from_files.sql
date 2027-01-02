-- The captions that other programs wrote into files, so that the search finds them. This is the
-- text that the page of a photo shows. Most files have none.
CREATE INDEX photo_details_caption ON carlina.photo_details USING gin (carlina.searchable(COALESCE(description, title)) public.gin_trgm_ops)
    WHERE (COALESCE(description, title) IS NOT NULL);
