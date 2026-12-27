-- The names of places, so that a photo can say where it was taken without asking
-- a service. The program brings the list and fills this table when it starts.
CREATE TABLE carlina.places (
    place_id integer PRIMARY KEY,
    name text NOT NULL,
    other_names jsonb NOT NULL,
    search text NOT NULL,
    country character(2) NOT NULL,
    region_id integer REFERENCES carlina.places (place_id),
    population integer NOT NULL,
    position geography (Point, 4326)
);
CREATE INDEX places_position ON carlina.places USING gist (position);

COMMENT ON TABLE carlina.places IS
    'Towns, villages and regions from GeoNames (CC BY 4.0). A place that a newer list no longer has loses its position and stays, because photos may refer to it';
COMMENT ON COLUMN carlina.places.place_id IS 'The number in GeoNames';
COMMENT ON COLUMN carlina.places.name IS 'As people there write it, in Latin letters';
COMMENT ON COLUMN carlina.places.other_names IS 'The names in other languages, where they differ: {"en": "Rome", "pl": "Rzym"}';
COMMENT ON COLUMN carlina.places.search IS 'All names in small letters without accents, one in each line';
COMMENT ON COLUMN carlina.places.region_id IS
    'The province, state or the like. A region is its own region. Empty where regions are so small that one says as much as a town';
COMMENT ON COLUMN carlina.places.position IS 'Only a place with a position is found from a photo, so a region has none';

ALTER TABLE carlina.installation ADD COLUMN places_version text;
COMMENT ON COLUMN carlina.installation.places_version IS 'SHA-256 of the list that is in carlina.places';
