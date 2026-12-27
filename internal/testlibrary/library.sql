-- Adds the photos of an invented family to a migrated database: people,
-- libraries, folders on the server and in Nextcloud, dates of every kind, places,
-- tags, albums, favourites and a trash. There are no files behind them.
--
-- Everything follows from the number of photos, so two databases of the same size
-- are equal down to the IDs. The role has to be a superuser, because the triggers
-- that watch single changes are off. testlibrary_integration_test.go checks that
-- the result still fits together. Set these first:
--
--   library.photos   how many photos, for example 142000
--   library.person   the username of an existing account that owns the first
--                    library, or nothing to create one
BEGIN;

-- The ID of the n-th thing of a kind. ID in Go gives the same.
CREATE FUNCTION pg_temp.id(kind text, n bigint) RETURNS uuid LANGUAGE sql IMMUTABLE AS $$
    SELECT overlay(overlay(md5(kind || ' ' || n) PLACING '4' FROM 13) PLACING '8' FROM 17)::uuid
$$;
-- A number from 0 to 1 that looks random. Each salt gives another series.
CREATE FUNCTION pg_temp.chance(n bigint, salt integer) RETURNS double precision LANGUAGE sql IMMUTABLE AS $$
    SELECT (hashint8extended(n, salt) & 1048575) / 1048576.0::double precision
$$;
CREATE FUNCTION pg_temp.hash(n bigint) RETURNS text LANGUAGE sql IMMUTABLE AS $$
    SELECT md5(n::text) || md5('second half ' || n)
$$;

-- People and libraries. The first two libraries belong to person 2, too.
CREATE TEMP TABLE person ON COMMIT DROP AS
SELECT n, name, pg_temp.id('session', n) AS session_id, COALESCE(
    (SELECT user_id FROM carlina.users WHERE n = 1 AND username = current_setting('library.person', true)),
    pg_temp.id('person', n)) AS user_id
FROM (VALUES (1, 'anna'), (2, 'ben'), (3, 'clara'), (4, 'david'), (5, 'eva')) AS given (n, name);

INSERT INTO carlina.users (user_id, username, display_name)
SELECT user_id, 'library.' || name, initcap(name) FROM person
WHERE NOT EXISTS (SELECT FROM carlina.users AS known WHERE known.user_id = person.user_id);
INSERT INTO carlina.sessions (session_id, user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
SELECT session_id, user_id, encode(sha256(gen_random_uuid()::text::bytea), 'hex'), repeat('c', 64),
    (SELECT auth_revision FROM carlina.users WHERE users.user_id = person.user_id),
    clock_timestamp() + interval '1 hour', clock_timestamp() + interval '2 hours'
FROM person;

-- The stores of an existing library are used again.
CREATE TEMP TABLE store ON COMMIT DROP AS
SELECT original_store_id AS originals, preview_store_id AS previews
FROM carlina.libraries WHERE preview_store_id IS NOT NULL ORDER BY created_at LIMIT 1;
INSERT INTO carlina.stores (store_id, backend_key, kind)
SELECT pg_temp.id('store', n), 'library.' || n, 'local' FROM generate_series(1, 2) AS n
WHERE NOT EXISTS (SELECT FROM store);
INSERT INTO store SELECT pg_temp.id('store', 1), pg_temp.id('store', 2) WHERE NOT EXISTS (SELECT FROM store);

CREATE TEMP TABLE library ON COMMIT DROP AS
SELECT n, name, pg_temp.id('library', n) AS library_id
FROM (VALUES (1, 'Family'), (2, 'Ben''s photos'), (3, 'Grandparents')) AS given (n, name);
INSERT INTO carlina.libraries (library_id, library_key, name, original_store_id, preview_store_id)
SELECT library_id, 'library.' || n, name, originals, previews FROM library, store;
INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
SELECT library_id, user_id, role, user_id
FROM (VALUES (1, 1, 'owner'), (1, 2, 'manager'), (1, 3, 'contributor'), (1, 4, 'viewer'), (1, 5, 'viewer'),
             (2, 2, 'owner'), (2, 3, 'viewer'), (3, 5, 'owner'), (3, 1, 'manager')) AS given (library, person, role)
JOIN library ON library.n = given.library JOIN person ON person.n = given.person;

-- From here on, rows are written as they are. What the triggers have put off
-- until the end has to happen before that.
SET CONSTRAINTS ALL IMMEDIATE;
SET LOCAL session_replication_role = replica;
SET LOCAL work_mem = '128MB';
SET LOCAL maintenance_work_mem = '256MB';

-- Filling a table and then building its indexes is several times faster.
CREATE TEMP TABLE dropped_index ON COMMIT DROP AS
SELECT index.indexrelid::regclass::text AS name, pg_get_indexdef(index.indexrelid) AS definition
FROM pg_index AS index JOIN pg_class AS relation ON relation.oid = index.indrelid
WHERE relation.relnamespace = 'carlina'::regnamespace AND relation.relname = ANY(ARRAY[
        'assets', 'asset_revisions', 'blobs', 'jobs', 'previews', 'asset_revision_date_facts', 'asset_locations',
        'capture_timezone_policy_results', 'source_assets', 'source_objects', 'source_materializations',
        'source_folders', 'source_selection_decisions', 'user_tag_states', 'user_tag_revisions', 'user_tag_revision_members', 'photo_tags'])
    AND NOT EXISTS (SELECT FROM pg_constraint WHERE conindid = index.indexrelid)
    AND NOT EXISTS (SELECT FROM pg_depend WHERE refobjid = index.indexrelid);
DO $$ DECLARE index record; BEGIN
    FOR index IN SELECT * FROM dropped_index LOOP EXECUTE 'DROP INDEX ' || index.name; END LOOP;
END $$;

-- Where photos come from. A third is in one folder, as phones like to do it. The
-- photos of source 3 were uploaded, and the gallery keeps their files itself.
CREATE TEMP TABLE source ON COMMIT DROP AS
SELECT given.n, kind, library_id, user_id AS owner_id, pg_temp.id('source', given.n) AS source_id,
    pg_temp.id('policy', given.n) AS policy_id,
    CASE kind WHEN 'nextcloud_dav' THEN pg_temp.id('account', given.n) END AS account_id,
    floor(photos * first)::integer + 1 AS first_photo, floor(photos * last)::integer AS last_photo,
    greatest(3, floor(photos * (last - first) / 30)::integer) AS folders, photos
FROM (VALUES (1, 'local_readonly', 1, 1, 0.00, 0.56), (2, 'nextcloud_dav', 1, 2, 0.56, 0.74), (3, 'uploaded', 1, 1, 0.74, 0.78),
             (4, 'nextcloud_dav', 2, 2, 0.78, 0.92), (5, 'local_readonly', 3, 5, 0.92, 1.00)) AS given (n, kind, library, person, first, last)
JOIN library ON library.n = given.library JOIN person ON person.n = given.person,
    (SELECT current_setting('library.photos')::integer AS photos) AS size;

CREATE TEMP TABLE folder ON COMMIT DROP AS
SELECT source.n AS source, folder, starts,
    CASE WHEN source.n = 1 AND folder = 1 THEN '/Phone/Camera'
        ELSE CASE WHEN folder % 5 = 0 THEN '/Archive' ELSE '' END || to_char(starts, '/YYYY/MM-DD ')
            || (ARRAY['Holidays', 'Birthday', 'Walk', 'Wedding', 'Mountains', 'Garden', 'Christmas', 'School', 'Seaside', 'Trip'])[1 + folder % 10]
            || ' ' || folder END AS path
FROM source, generate_series(1, folders) AS folder,
    LATERAL (SELECT date_trunc('day', timestamp '1995-03-01' + sqrt(pg_temp.chance(folder, source.n)) * interval '11600 days') AS starts) AS day
WHERE kind <> 'uploaded';

-- Those folders, and all that are above them.
CREATE TEMP TABLE directory ON COMMIT DROP AS
WITH RECURSIVE above AS (
    SELECT source, path FROM folder
    UNION
    SELECT source, left(path, length(path) - strpos(reverse(path), '/')) FROM above WHERE path <> ''
)
SELECT source, path, pg_temp.id('folder', row_number() OVER (ORDER BY source, path COLLATE "C")) AS folder_id,
    source_id, account_id, CASE WHEN account_id IS NULL THEN '/photos/library-' || source ELSE '/Photos' END || path AS full_path
FROM above JOIN source ON source.n = above.source;
CREATE UNIQUE INDEX ON directory (source, path);
ANALYZE directory;

CREATE TEMP TABLE photo ON COMMIT DROP AS
SELECT dated.*, pg_temp.id('photo', n) AS asset_id, pg_temp.id('version', n) AS revision_id, pg_temp.id('file', n) AS file_id,
    pg_temp.id('original', n) AS blob_id, pg_temp.id('reading', n) AS reading_id, pg_temp.id('import', n) AS import_id,
    path || '/' || name AS file_path, 4000000 + n AS bytes, taken + interval '1 day' AS modified
FROM (
    SELECT n, placed.source, kind, library_id, owner_id, source_id, policy_id, account_id, placed.folder, path, taken,
        CASE WHEN pg_temp.chance(n, 2) < 0.5 THEN to_char(taken, '"IMG_"YYYYMMDD_HH24MISS_') || n ELSE 'DSC' || lpad(n::text, 6, '0') END || extension AS name,
        CASE extension WHEN '.jpg' THEN 'image/jpeg' WHEN '.heic' THEN 'image/heic' ELSE 'image/x-canon-cr2' END AS media_type,
        -- Where the date comes from: nowhere, the camera with or without its
        -- time zone, or only the file.
        CASE WHEN pg_temp.chance(n, 3) < 0.025 THEN 'none' WHEN pg_temp.chance(n, 3) < 0.47 THEN 'offset'
            WHEN pg_temp.chance(n, 3) < 0.92 THEN 'local' ELSE 'file' END AS date_kind
    FROM (
        SELECT number AS n, source.n AS source, kind, library_id, owner_id, source_id, policy_id, account_id,
            CASE WHEN pg_temp.chance(number, 4) > 0.95 THEN '.cr2' WHEN pg_temp.chance(number, 4) > 0.9 THEN '.heic' ELSE '.jpg' END AS extension,
            CASE WHEN kind = 'uploaded' THEN NULL WHEN source.n = 1 AND number <= photos * 0.352 THEN 1
                WHEN source.n = 1 THEN 2 + number % (folders - 1) ELSE 1 + number % folders END AS folder
        FROM source, generate_series(first_photo, last_photo) AS number
    ) AS placed
    LEFT JOIN folder ON folder.source = placed.source AND folder.folder = placed.folder,
        LATERAL (SELECT date_trunc('second', CASE WHEN placed.folder IS NULL OR placed.source = 1 AND placed.folder = 1
            THEN timestamp '2012-01-01' + pg_temp.chance(n, 5) * interval '5460 days'
            ELSE starts + pg_temp.chance(n, 5) * interval '3 days' END) AS taken) AS moment
) AS dated;
CREATE UNIQUE INDEX ON photo (n);
ANALYZE photo;

-- Sources. Nobody looks into them for ten years, since they do not exist.
INSERT INTO carlina.connector_accounts (connector_account_id, user_id, provider, server_url, external_subject, login_name)
SELECT account_id, owner_id, 'nextcloud', 'https://cloud.example.com', 'library-' || n, 'library-' || n FROM source WHERE account_id IS NOT NULL;
INSERT INTO carlina.connector_credentials (credential_id, connector_account_id, secret_kind, nonce, ciphertext)
SELECT pg_temp.id('credential', n), account_id, 'app_password', repeat('n', 12)::bytea, repeat('c', 17)::bytea FROM source WHERE account_id IS NOT NULL;
INSERT INTO carlina.source_grants (source_grant_id, connector_account_id, library_id, root_path)
SELECT source_id, account_id, library_id, '/Photos' FROM source WHERE account_id IS NOT NULL;
INSERT INTO carlina.source_bindings (source_binding_id, library_id, kind, nextcloud_source_grant_id, root_reference, active_policy_id,
    created_by, local_root_path, scan_finished_at, full_check_at, next_scan_at, photos)
SELECT source_id, library_id, kind, CASE WHEN account_id IS NOT NULL THEN source_id END, CASE WHEN account_id IS NULL THEN 'library-' || n ELSE '/Photos' END,
    policy_id, owner_id, CASE WHEN account_id IS NULL THEN '/photos/library-' || n END, now(), now(), now() + interval '10 years', last_photo - first_photo + 1
FROM source WHERE kind <> 'uploaded';
INSERT INTO carlina.source_selection_policies (policy_id, source_binding_id, version, name, default_action, case_mode, definition_digest, created_by)
SELECT policy_id, source_id, 1, 'Everything', 'include', 'sensitive', repeat('a', 64), owner_id FROM source WHERE kind <> 'uploaded';
INSERT INTO carlina.source_selection_activations (activation_id, source_binding_id, new_policy_id, generation, activated_by, request_id)
SELECT pg_temp.id('activation', n), source_id, policy_id, 1, owner_id, 'library' FROM source WHERE kind <> 'uploaded';
INSERT INTO carlina.source_folders (folder_id, source_binding_id, parent_id, external_id, path, etag, listed_etag)
SELECT here.folder_id, here.source_id, above.folder_id, CASE WHEN here.account_id IS NULL THEN 'local-library:' ELSE 'fileid:' END || 'folder ' || here.folder_id,
    here.full_path, '"1"', '"1"'
FROM directory AS here LEFT JOIN directory AS above
    ON here.path <> '' AND above.source = here.source AND above.path = left(here.path, length(here.path) - strpos(reverse(here.path), '/'));

-- Photos and their files.
INSERT INTO carlina.assets (asset_id, library_id, current_revision_id, created_at)
SELECT asset_id, library_id, revision_id, now() - n * interval '3 seconds' FROM photo ORDER BY asset_id;
INSERT INTO carlina.asset_retention_hold_states (asset_id, library_id) SELECT asset_id, library_id FROM photo ORDER BY asset_id;
INSERT INTO carlina.blobs (blob_id, library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
SELECT blob_id, library_id, originals, CASE kind WHEN 'uploaded' THEN 'original' ELSE 'source' END,
    CASE kind WHEN 'uploaded' THEN 'originals/' ELSE 'sources/' END || library_id || '/' || pg_temp.hash(n), pg_temp.hash(n), bytes, media_type
FROM photo, store ORDER BY blob_id;
INSERT INTO carlina.jobs (job_id, queue, kind, state, result, finished_at)
SELECT reading_id, 'media', 'media.inspect', 'succeeded', '{}'::jsonb, now() FROM photo
UNION ALL
SELECT import_id, 'source', 'source.materialize', 'succeeded', '{}', now() FROM photo WHERE kind <> 'uploaded';
INSERT INTO carlina.asset_revisions (revision_id, asset_id, library_id, blob_id, revision_number, source_filename, source_modified_at,
    media_type, byte_length, sha256, state, width, height, source_width, source_height, orientation, inspection_version, inspected_at,
    inspection_job_id, captured_at, captured_local, captured_offset_minutes)
SELECT revision_id, asset_id, library_id, blob_id, 1, name, modified AT TIME ZONE 'UTC',
    media_type, bytes, pg_temp.hash(n), 'ready', width, height, width, height, 1, 'library', now(),
    reading_id, CASE date_kind WHEN 'offset' THEN (taken - interval '2 hours') AT TIME ZONE 'UTC' END,
    CASE WHEN date_kind IN ('offset', 'local') THEN taken END, CASE date_kind WHEN 'offset' THEN 120 END
FROM photo, LATERAL (SELECT CASE WHEN n % 4 = 0 THEN 3000 ELSE 4000 END AS width, CASE WHEN n % 4 = 0 THEN 4000 ELSE 3000 END AS height) AS size
ORDER BY revision_id;
INSERT INTO carlina.source_objects (source_object_id, source_grant_id, connector_account_id, library_id, external_id, identity_kind,
    path, name, media_type, etag, content_length, modified_at, source_binding_id, folder_id)
SELECT file_id, CASE WHEN photo.account_id IS NOT NULL THEN photo.source_id END, photo.account_id, library_id,
    CASE WHEN photo.account_id IS NULL THEN 'local-library:' ELSE 'fileid:' END || n, CASE WHEN photo.account_id IS NULL THEN 'local_statx' ELSE 'fileid' END,
    full_path || '/' || name, name, media_type, '"' || n || '"', bytes, modified AT TIME ZONE 'UTC', photo.source_id, folder_id
FROM photo JOIN directory USING (source, path) ORDER BY file_id;
UPDATE carlina.source_objects SET handled_version = version WHERE source_binding_id IN (SELECT source_id FROM source);
INSERT INTO carlina.source_assets (source_object_id, source_grant_id, connector_account_id, library_id, asset_id, source_binding_id)
SELECT file_id, CASE WHEN account_id IS NOT NULL THEN source_id END, account_id, library_id, asset_id, source_id
FROM photo WHERE kind <> 'uploaded' ORDER BY file_id;
INSERT INTO carlina.source_selection_decisions (source_object_id, policy_id, source_binding_id, normalized_path, action)
SELECT file_id, policy_id, source_id, file_path, 'include' FROM photo WHERE kind <> 'uploaded' ORDER BY file_id;
INSERT INTO carlina.source_materializations (materialization_id, source_object_id, source_binding_id, source_version, asset_id, library_id,
    materialization_job_id, state, cache_blob_id, revision_id, inspection_job_id, completed_at)
SELECT pg_temp.id('fetched', n), file_id, source_id, file.version, asset_id, photo.library_id, import_id, 'cached', blob_id, revision_id, reading_id, now()
FROM photo JOIN carlina.source_objects AS file ON file.source_object_id = photo.file_id ORDER BY 1;

-- Dates. The first two libraries have a time zone for cameras that know none.
INSERT INTO carlina.asset_revision_date_facts (revision_id, asset_id, library_id, source, rule_version, status, confidence, captured_local, resolved_at, offset_minutes, precision)
SELECT revision_id, asset_id, library_id, 'source', 'source-modified-v1', 'resolved', 'source_reported', NULL, modified AT TIME ZONE 'UTC', NULL, 'second'
FROM photo WHERE date_kind <> 'none'
UNION ALL
SELECT revision_id, asset_id, library_id, 'exif', 'exif-original-v1', CASE date_kind WHEN 'offset' THEN 'resolved' ELSE 'unresolved_local' END, 'camera_reported',
    taken, CASE date_kind WHEN 'offset' THEN (taken - interval '2 hours') AT TIME ZONE 'UTC' END, CASE date_kind WHEN 'offset' THEN 120 END, NULL
FROM photo WHERE date_kind IN ('offset', 'local')
UNION ALL
SELECT revision_id, asset_id, library_id, 'filename', 'filename-date-v1', 'unresolved_local', 'filename_structured', taken, NULL, NULL, 'second'
FROM photo WHERE date_kind <> 'none' AND name LIKE 'IMG%';
INSERT INTO carlina.capture_timezone_policy_revisions (policy_revision_id, library_id, generation, canonical_zone, tzdata_version, resolver_version,
    created_by_user_id, created_by_session_id, request_id, interpretation_scope)
SELECT pg_temp.id('time zone', library.n), library_id, 1, 'Europe/Warsaw', '2026a', 'go-v1', user_id, session_id, 'library', 'exif-filename-v2'
FROM library, person WHERE library.n < 3 AND person.n = 2;
INSERT INTO carlina.capture_timezone_policy_states (library_id, generation, active_policy_revision_id)
SELECT library_id, 1, pg_temp.id('time zone', n) FROM library WHERE n < 3;
INSERT INTO carlina.capture_timezone_policy_results (policy_revision_id, fact_revision_id, asset_id, library_id, source, rule_version, status, captured_local, resolved_at, offset_seconds)
SELECT pg_temp.id('time zone', library.n), revision_id, asset_id, library_id, source, rule_version, 'resolved', captured_local, captured_local AT TIME ZONE 'Europe/Warsaw', 3600
FROM carlina.asset_revision_date_facts JOIN library USING (library_id) WHERE status = 'unresolved_local' AND library.n < 3;
INSERT INTO carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id, generation, operation, observed_revision_id,
    captured_local, resolved_at, offset_minutes, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('corrected date', photo.n), asset_id, library_id, 1, 'set', revision_id, taken - interval '1 year',
    (taken - interval '1 year' - interval '2 hours') AT TIME ZONE 'UTC', 120, user_id, session_id, 'library', 'library', repeat('a', 64)
FROM photo, person WHERE photo.n % 230 = 0 AND photo.source < 3 AND person.n = 1;
INSERT INTO carlina.capture_date_correction_states (asset_id, library_id, generation, head_correction_revision_id, active_correction_revision_id)
SELECT asset_id, library_id, 1, correction_revision_id, correction_revision_id FROM carlina.capture_date_correction_revisions WHERE request_id = 'library';

-- A third of the photos know where they were taken, at one of 150 places.
INSERT INTO carlina.asset_revision_location_facts (revision_id, asset_id, library_id, source_revision, point)
SELECT revision_id, asset_id, library_id, 'exif.v1', ST_SetSRID(ST_MakePoint(
    14 + 10 * pg_temp.chance(place, 6) + 0.05 * pg_temp.chance(n, 7), 49 + 5 * pg_temp.chance(place, 8) + 0.05 * pg_temp.chance(n, 9)), 4326)
FROM photo, LATERAL (SELECT CASE WHEN folder = 1 OR folder IS NULL THEN floor(150 * pg_temp.chance(n, 10)) ELSE (folder * 7 + source) % 150 END::bigint AS place) AS near
WHERE n % 3 = 0;
INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point, release_policy)
SELECT revision_id, asset_id, library_id, 'exif', source_revision, point, 'exact' FROM carlina.asset_revision_location_facts JOIN library USING (library_id);

INSERT INTO carlina.previews (preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with)
SELECT pg_temp.id(size, n), library_id, asset_id, revision_id, previews, size,
    CASE WHEN n % 4 = 0 THEN edge * 3 / 4 ELSE edge END, CASE WHEN n % 4 = 0 THEN edge ELSE edge * 3 / 4 END, edge * 40, pg_temp.hash(-n), 1
FROM photo, store, (VALUES ('small', 384), ('medium', 768), ('large', 2560)) AS pictures (size, edge)
WHERE size <> 'large' OR n % 5 = 0;

-- 200 tags in the first library and 60 in the others, below one of the five that
-- every library starts with. The first 20 are parents of the others.
CREATE TEMP TABLE tag ON COMMIT DROP AS
SELECT library.n AS library, library_id, tag, pg_temp.id('tag of library ' || library.n, tag) AS node_id,
    CASE WHEN tag > 20 THEN pg_temp.id('tag of library ' || library.n, 1 + tag % 20) ELSE (
        SELECT node_id FROM carlina.taxonomy_stable_nodes AS root
        WHERE root.library_id = library.library_id AND root_cardinality = 'multiple' ORDER BY node_key LIMIT 1
    ) END AS parent_id,
    pg_temp.id('tags', library.n) AS version_id
FROM library, generate_series(1, CASE library.n WHEN 1 THEN 200 ELSE 60 END) AS tag;
INSERT INTO carlina.taxonomy_versions (taxonomy_version_id, library_id, generation, operation, predecessor_version_id,
    created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('tags', library.n), library_id, generation + 1, 'create', active_taxonomy_version_id, user_id, session_id, 'library', 'library', repeat('a', 64)
FROM library JOIN carlina.taxonomy_states USING (library_id), person WHERE person.n = 2;
INSERT INTO carlina.taxonomy_version_nodes (taxonomy_version_id, library_id, node_id, parent_node_id, label, slug, cardinality, deprecated)
SELECT pg_temp.id('tags', library.n), library_id, node_id, parent_node_id, label, slug, cardinality, deprecated
FROM library JOIN carlina.taxonomy_states USING (library_id) JOIN carlina.taxonomy_version_nodes AS node USING (library_id)
WHERE node.taxonomy_version_id = active_taxonomy_version_id
UNION ALL
SELECT version_id, library_id, node_id, parent_id, 'Tag ' || tag, 'tag-' || tag, 'multiple', false FROM tag;
INSERT INTO carlina.taxonomy_stable_nodes (library_id, node_id, node_key)
SELECT library_id, node_id, 'library.tag-' || tag FROM tag;
UPDATE carlina.taxonomy_states AS state SET generation = generation + 1, active_taxonomy_version_id = pg_temp.id('tags', library.n)
FROM library WHERE library.library_id = state.library_id;
-- Four photos in ten have up to four tags, mostly the same few.
INSERT INTO carlina.user_tag_revisions (user_tag_revision_id, asset_id, observed_revision_id, library_id, generation, operation, taxonomy_version_id, taxonomy_generation,
    created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('tagging', photo.n), asset_id, revision_id, library_id, 1, 'set', active_taxonomy_version_id, state.generation,
    user_id, session_id, 'library', 'library', repeat('a', 64)
FROM photo JOIN carlina.taxonomy_states AS state USING (library_id), person WHERE pg_temp.chance(photo.n, 11) < 0.4 AND person.n = 2;
INSERT INTO carlina.user_tag_states (asset_id, library_id, generation, head_user_tag_revision_id, active_user_tag_revision_id)
SELECT asset_id, library_id, 1, user_tag_revision_id, user_tag_revision_id FROM carlina.user_tag_revisions WHERE request_id = 'library';
INSERT INTO carlina.user_tag_revision_members (user_tag_revision_id, asset_id, library_id, node_id)
SELECT DISTINCT pg_temp.id('tagging', n), asset_id, photo.library_id, node_id
FROM photo CROSS JOIN generate_series(1, 1 + n % 4) AS place
JOIN tag ON tag.library_id = photo.library_id
    AND tag.tag = 1 + floor(CASE WHEN photo.source < 4 THEN 200 ELSE 60 END * power(pg_temp.chance(n, 11 + place), 3))::integer
WHERE pg_temp.chance(n, 11) < 0.4;
INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, node_id, 'person' FROM carlina.user_tag_revision_members;

-- 40 albums in the first library, one of them with a 28th of all photos.
CREATE TEMP TABLE album ON COMMIT DROP AS
SELECT album, pg_temp.id('album', album) AS album_id, library_id,
    CASE album WHEN 1 THEN photos / 28 ELSE 1 + photos * (100 + album * 37 % 350) / 142000 END AS size, photos
FROM generate_series(1, 40) AS album, library, (SELECT current_setting('library.photos')::integer AS photos) AS total WHERE library.n = 1;
CREATE TEMP TABLE member ON COMMIT DROP AS
SELECT album, album_id, library_id, asset_id, revision_id, row_number() OVER (PARTITION BY album ORDER BY n) AS place
FROM (
    SELECT DISTINCT album, album_id, photo.library_id, asset_id, revision_id, n
    FROM album CROSS JOIN generate_series(1, size) AS place
    JOIN photo ON photo.n = 1 + (album::bigint * 997 + place * 20) % floor(photos * 0.74)::integer
) AS chosen;
INSERT INTO carlina.albums (album_id, library_id) SELECT album_id, library_id FROM album;
INSERT INTO carlina.album_revisions (album_revision_id, album_id, library_id, generation, operation, predecessor_revision_id, name, archived,
    next_ordinal, member_asset_id, member_ordinal, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('album ' || album, place + 1), album_id, library_id, place + 1, CASE place WHEN 0 THEN 'create' ELSE 'add' END,
    CASE WHEN place > 0 THEN pg_temp.id('album ' || album, place) END, 'Album ' || album, false,
    place + 1, asset_id, NULLIF(place, 0), user_id, session_id, 'library', 'library ' || album || ' ' || place, repeat('a', 64)
FROM (SELECT album, album_id, library_id, place, asset_id FROM member UNION ALL SELECT album, album_id, library_id, 0, NULL FROM album) AS step, person
WHERE person.n = 2;
INSERT INTO carlina.album_states (album_id, library_id, generation, head_album_revision_id, name, archived, next_ordinal)
SELECT DISTINCT ON (album_id) album_id, library_id, generation, album_revision_id, name, false, next_ordinal
FROM carlina.album_revisions WHERE request_id = 'library' ORDER BY album_id, generation DESC;
INSERT INTO carlina.album_member_revisions (album_member_revision_id, album_revision_id, album_id, library_id, asset_id, operation, ordinal)
SELECT pg_temp.id('member of album ' || album, place), pg_temp.id('album ' || album, place + 1), album_id, library_id, asset_id, 'add', place FROM member;
INSERT INTO carlina.album_member_states (album_id, asset_id, library_id, generation, head_album_member_revision_id, included, ordinal)
SELECT album_id, asset_id, library_id, 1, pg_temp.id('member of album ' || album, place), true, place FROM member;
INSERT INTO carlina.album_member_order_revisions (album_member_order_revision_id, album_revision_id, album_id, asset_id, library_id, member_ordinal,
    generation, operation, observed_revision_id, rank)
SELECT pg_temp.id('order of album ' || album, place), pg_temp.id('album ' || album, place + 1), album_id, asset_id, library_id, place, 1, 'add', revision_id, place * 1024 FROM member;
INSERT INTO carlina.album_member_order_states (album_id, asset_id, library_id, member_ordinal, generation, head_album_member_order_revision_id, included, rank)
SELECT album_id, asset_id, library_id, place, 1, pg_temp.id('order of album ' || album, place), true, place * 1024 FROM member;
UPDATE carlina.album_library_projection_states SET generation = generation + (SELECT count(*) FROM member) + 40 WHERE library_id = (SELECT library_id FROM library WHERE n = 1);

-- Two smart albums: a tag with everything below it since 2015, and part of a name.
INSERT INTO carlina.smart_albums (smart_album_id, library_id) SELECT pg_temp.id('smart album', number), library_id FROM generate_series(1, 2) AS number, library WHERE library.n = 1;
INSERT INTO carlina.smart_album_revisions (smart_album_revision_id, smart_album_id, library_id, generation, operation, name, archived, filename_terms,
    capture_after, tag_branch_node_ids, sort, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('smart album version', smart.n), pg_temp.id('smart album', smart.n), library_id, 1, 'create', 'Smart album ' || smart.n, false, terms,
    after, branches, 'capture_newest', user_id, session_id, 'library', 'library ' || smart.n, repeat('a', 64)
FROM (VALUES (1, '{}'::text[], timestamptz '2015-01-01', ARRAY[pg_temp.id('tag of library 1', 1)]), (2, '{img_2019}', NULL, '{}')) AS smart (n, terms, after, branches), library, person
WHERE library.n = 1 AND person.n = 2;
INSERT INTO carlina.smart_album_states (smart_album_id, library_id, generation, head_smart_album_revision_id, name, archived, expression_version,
    filename_terms, capture_after, exact_tag_node_ids, tag_branch_node_ids, sort)
SELECT smart_album_id, library_id, 1, smart_album_revision_id, name, false, 1, filename_terms, capture_after, '{}', tag_branch_node_ids, sort
FROM carlina.smart_album_revisions WHERE request_id = 'library';

-- Favourites and ratings, of the first two people and of the library.
INSERT INTO carlina.asset_preference_revisions (asset_preference_revision_id, asset_id, library_id, scope_user_id, observed_revision_id, generation, operation,
    favorite, rating, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('preference of ' || person.n, photo.n), asset_id, library_id, user_id, revision_id, 1, 'set',
    photo.n % 43 = 0, CASE WHEN photo.n % 17 = 0 THEN 1 + photo.n % 5 END, user_id, session_id, 'library', 'library', repeat('a', 64)
FROM photo, person WHERE person.n < 3 AND photo.source < 4 AND (photo.n % 43 = 0 OR photo.n % 17 = 0);
INSERT INTO carlina.asset_preference_states (asset_id, library_id, scope_user_id, generation, head_asset_preference_revision_id, favorite, rating)
SELECT asset_id, library_id, scope_user_id, 1, asset_preference_revision_id, favorite, rating FROM carlina.asset_preference_revisions WHERE request_id = 'library';
INSERT INTO carlina.library_asset_preference_revisions (library_asset_preference_revision_id, asset_id, library_id, observed_revision_id, generation, operation,
    favorite, rating, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT pg_temp.id('library preference', photo.n), asset_id, library_id, revision_id, 1, 'set',
    photo.n % 90 = 0, CASE WHEN photo.n % 14 = 0 THEN 1 + photo.n % 5 END, user_id, session_id, 'library', 'library', repeat('a', 64)
FROM photo, person WHERE person.n = 2 AND photo.source < 4 AND (photo.n % 90 = 0 OR photo.n % 14 = 0);
INSERT INTO carlina.library_asset_preference_states (asset_id, library_id, generation, head_library_asset_preference_revision_id, favorite, rating)
SELECT asset_id, library_id, 1, library_asset_preference_revision_id, favorite, rating FROM carlina.library_asset_preference_revisions WHERE request_id = 'library';

-- A tenth of the uploaded photos is in the trash.
UPDATE carlina.assets AS asset SET state = 'trashed', trashed_at = now() - pg_temp.chance(n, 20) * interval '20 days', lifecycle_generation = 2
FROM photo WHERE photo.asset_id = asset.asset_id AND photo.source = 3 AND n % 10 = 0;

DO $$ DECLARE index record; BEGIN
    FOR index IN SELECT * FROM dropped_index LOOP EXECUTE index.definition; END LOOP;
END $$;
COMMIT;
