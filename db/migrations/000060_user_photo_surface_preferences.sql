-- Schema 60: durable current-user photo-surface display preferences.
--
-- This is intentionally a compact mutable projection.  An absent row is the
-- canonical generation-zero default, so this migration does not backfill any
-- existing user.  The service advances the row by compare-and-set and never
-- deletes it.

CREATE TABLE carlina.user_photo_surface_preferences (
    user_id uuid PRIMARY KEY REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    layout text NOT NULL DEFAULT 'mosaic',
    thumbnail_size text NOT NULL DEFAULT 'comfortable',
    show_details boolean NOT NULL DEFAULT true,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT user_photo_surface_preferences_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT user_photo_surface_preferences_layout_value CHECK (layout IN ('mosaic', 'grid')),
    CONSTRAINT user_photo_surface_preferences_thumbnail_size_value CHECK (thumbnail_size IN ('compact', 'comfortable', 'spacious'))
);
