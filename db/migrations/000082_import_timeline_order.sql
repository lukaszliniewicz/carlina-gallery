-- Import ordering spans all authorized libraries. Let the current-authority
-- Timeline query stop at its page limit instead of sorting every ready asset.
-- The inverse scan serves oldest-first ordering with the same UUID tie-breaker.
CREATE INDEX assets_import_timeline
    ON carlina.assets (created_at DESC, asset_id DESC)
    WHERE state = 'active';
