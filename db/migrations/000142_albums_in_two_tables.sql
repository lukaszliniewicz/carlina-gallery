-- An album is a row with its name, and one row for each photo in it. There is no
-- history of its changes. Smart albums will be in the same table.
DROP TRIGGER libraries_album_projection_seed ON carlina.libraries;
DROP TRIGGER libraries_smart_album_projection_seed ON carlina.libraries;
DROP TABLE carlina.smart_album_library_projection_states, carlina.smart_album_states, carlina.smart_album_revisions, carlina.smart_albums,
    carlina.album_library_projection_states, carlina.album_member_order_states, carlina.album_member_order_revisions,
    carlina.album_member_order_bootstraps, carlina.album_member_caption_states, carlina.album_member_caption_revisions,
    carlina.album_member_states, carlina.album_member_revisions, carlina.album_states, carlina.album_revisions, carlina.albums;
DROP FUNCTION carlina.reject_album_immutable_mutation(), carlina.reject_album_library_projection_delete(),
    carlina.reject_album_member_order_bootstrap_insert(), carlina.reject_published_album_member_caption_insert(),
    carlina.reject_published_album_member_insert(), carlina.reject_published_album_member_order_insert(),
    carlina.reject_smart_album_immutable_mutation(), carlina.reject_smart_album_library_projection_delete(),
    carlina.seed_album_library_projection_after_library_insert(), carlina.seed_smart_album_library_projection_after_library_insert(),
    carlina.smart_album_text_array_canonical(text[]), carlina.smart_album_uuid_array_canonical(uuid[]),
    carlina.stamp_album_library_projection_xid(), carlina.stamp_smart_album_library_projection_xid(),
    carlina.validate_album_head_projection_epoch_link(), carlina.validate_album_library_projection_state(),
    carlina.validate_album_member_caption_revision(), carlina.validate_album_member_caption_state(),
    carlina.validate_album_member_order_revision(), carlina.validate_album_member_order_state(),
    carlina.validate_album_member_revision(), carlina.validate_album_member_state(),
    carlina.validate_album_revision_provenance(), carlina.validate_album_revision_snapshot(), carlina.validate_album_state(),
    carlina.validate_smart_album_head_projection_epoch_link(), carlina.validate_smart_album_library_projection_state(),
    carlina.validate_smart_album_revision_publication_authority(), carlina.validate_smart_album_revision_snapshot(),
    carlina.validate_smart_album_root_publication(), carlina.validate_smart_album_state();

CREATE TABLE carlina.albums (
    album_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id),
    private boolean NOT NULL,
    name text NOT NULL CHECK (name = btrim(name) AND length(name) BETWEEN 1 AND 160),
    description text NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    photo_order text NOT NULL DEFAULT 'date' CHECK (photo_order IN ('date', 'hand')),
    cover_id uuid,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE carlina.album_photos (
    album_id uuid NOT NULL REFERENCES carlina.albums (album_id) ON DELETE CASCADE,
    asset_id uuid NOT NULL REFERENCES carlina.assets (asset_id) ON DELETE CASCADE,
    position integer NOT NULL,
    PRIMARY KEY (album_id, asset_id)
);
CREATE INDEX album_photos_position ON carlina.album_photos (album_id, position, asset_id);
CREATE INDEX album_photos_asset ON carlina.album_photos (asset_id);
CREATE INDEX albums_library ON carlina.albums (library_id);
-- A photo that leaves the album is not its cover any more.
ALTER TABLE carlina.albums ADD CONSTRAINT albums_cover_in_album
    FOREIGN KEY (album_id, cover_id) REFERENCES carlina.album_photos (album_id, asset_id) ON DELETE SET NULL (cover_id);
COMMENT ON COLUMN carlina.albums.private IS 'Whether only the person who created the album sees it';
COMMENT ON COLUMN carlina.albums.photo_order IS 'How its page shows the photos. The positions of the order by hand stay when it is "date"';
