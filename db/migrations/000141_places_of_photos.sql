-- Every position knows its place, so that lists can name it and find it.
ALTER TABLE carlina.asset_locations ADD COLUMN place_id integer REFERENCES carlina.places (place_id);
COMMENT ON COLUMN carlina.asset_locations.place_id IS
    'What internal/placenames finds for the position. A person may only see the region, so nothing is read from here without ShownPlaceSQL';
CREATE INDEX asset_locations_place ON carlina.asset_locations (library_id, place_id) WHERE place_id IS NOT NULL;

-- A new list of places changes no position on the map.
DROP TRIGGER asset_locations_places_result_epoch ON carlina.asset_locations;
CREATE TRIGGER asset_locations_places_result_epoch
    AFTER INSERT OR DELETE OR UPDATE OF revision_id, library_id, point, release_policy ON carlina.asset_locations
    FOR EACH ROW EXECUTE FUNCTION carlina.bump_places_result_location_epoch();

-- The program fills the list again when it starts, and finds the place of every
-- photo.
UPDATE carlina.installation SET places_version = NULL;
