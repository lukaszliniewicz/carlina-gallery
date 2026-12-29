-- The list, the map and the search of the old page kept what they had found, and
-- noticed changes by counters. The new lists look at the photos each time.
DROP TABLE carlina.places_result_scope_members, carlina.places_result_scopes,
    carlina.search_result_scope_items, carlina.search_result_scopes,
    carlina.map_filter_tokens, carlina.user_photo_surface_preferences;

DROP TRIGGER asset_locations_places_result_epoch ON carlina.asset_locations;
DROP TRIGGER library_memberships_places_result_epoch ON carlina.library_memberships;
DROP TABLE carlina.places_result_library_states;

DROP FUNCTION carlina.bump_places_result_location_epoch(), carlina.bump_places_result_membership_epoch(),
    carlina.bump_places_result_library_epoch(uuid),
    carlina.invalidate_places_result_scope_on_member_delete(), carlina.places_result_scope_immutable(),
    carlina.reject_places_result_scope_truncate(), carlina.validate_places_result_scope_member(),
    carlina.validate_places_result_scope_publication(),
    carlina.invalidate_search_result_scope_on_child_delete(), carlina.search_result_scope_immutable(),
    carlina.reject_search_result_scope_truncate(), carlina.validate_search_result_scope_child();
