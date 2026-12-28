-- Lets a model that does not exist know all photos of library.sql, and switches
-- search on for every library. Every photo is near one of 200 subjects.
BEGIN;
SET LOCAL session_replication_role = replica;
INSERT INTO carlina.embedding_provider_profiles (provider_id, provider_key, kind, display_name, config_digest, capabilities, requires_disclosure, state)
VALUES ('00000000-0000-4000-8000-0000000000a1', 'library', 'openclip', 'Model of the library', repeat('a', 64), '{}', false, 'active');
INSERT INTO carlina.embedding_spaces (space_id, provider_id, space_key, version, display_name, model_id, model_revision, dimension, native_dimension,
    adapter_contract, preprocessing_digest, input_recipe_key, input_format_key, definition_digest, state)
VALUES ('00000000-0000-4000-8000-0000000000a2', '00000000-0000-4000-8000-0000000000a1', 'library', 1, 'Model of the library', 'library', '1', 768, 768,
    'library-v1', repeat('a', 64), 'catalogue', 'jpeg', repeat('b', 64), 'active');
UPDATE carlina.installation SET search_space_id = '00000000-0000-4000-8000-0000000000a2';
INSERT INTO carlina.library_search (library_id, enabled, changed_by)
SELECT DISTINCT ON (library_id) library_id, true, user_id FROM carlina.library_memberships WHERE role = 'owner' ORDER BY library_id, user_id;

SELECT setseed(0.5);
CREATE TEMP TABLE direction ON COMMIT DROP AS
SELECT n, l2_normalize(array_agg((random() - 0.5)::real ORDER BY place)::halfvec) AS vector
FROM generate_series(0, 1199) AS n, generate_series(1, 768) AS place GROUP BY n;
INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding)
SELECT photo.revision_id, '00000000-0000-4000-8000-0000000000a2', l2_normalize(subject.vector + own.vector)
FROM (
    SELECT revision_id, abs(hashtext(revision_id::text)::bigint) AS number FROM carlina.asset_revisions WHERE inspection_version = 'library'
) AS photo
JOIN direction AS subject ON subject.n = number % 200
JOIN direction AS own ON own.n = 200 + number / 200 % 1000;
COMMIT;
