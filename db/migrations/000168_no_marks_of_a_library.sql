-- Favourites and stars belong to people. A library had some of its own, which no
-- page shows any more.

CREATE OR REPLACE VIEW carlina.photo_file_ratings AS
SELECT asset.asset_id, asset.library_id, details.rating
FROM carlina.photo_details AS details
JOIN carlina.assets AS asset ON asset.current_revision_id = details.revision_id
WHERE details.rating <> 0;

DROP TABLE carlina.library_asset_preference_states, carlina.library_asset_preference_revisions;
DROP FUNCTION carlina.reject_library_asset_preference_mutation(), carlina.validate_library_asset_preference_revision(),
    carlina.validate_library_asset_preference_state();
