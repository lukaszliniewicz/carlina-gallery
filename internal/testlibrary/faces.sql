-- Puts faces into the photos of library.sql, three for every two photos, and people
-- who have them: forty with a name in each library, some thousand groups, and many
-- faces that are alone. The face of a person is as much like another one of them as
-- it is with real models, and people are not alike.
BEGIN;
SET LOCAL session_replication_role = replica;
SET LOCAL work_mem = '128MB';
CREATE FUNCTION pg_temp.chance(n bigint, salt integer) RETURNS double precision LANGUAGE sql IMMUTABLE AS $$
    SELECT (hashint8extended(n, salt) & 1048575) / 1048576.0::double precision
$$;

CREATE TEMP TABLE photo ON COMMIT DROP AS
SELECT row_number() OVER (ORDER BY asset.asset_id) AS n, asset.asset_id, asset.library_id, asset.current_revision_id AS revision_id,
    library.preview_store_id AS store_id, listed.origin_id, dense_rank() OVER (ORDER BY asset.library_id) AS library
FROM carlina.assets AS asset JOIN carlina.libraries AS library USING (library_id) JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
LEFT JOIN carlina.listed_photos AS listed ON listed.asset_id = asset.asset_id AND listed.trashed_at IS NULL
WHERE revision.inspection_version = 'library';
CREATE UNIQUE INDEX ON photo (n);
ANALYZE photo;

-- number is that of the person: below 41 with a name, below 10000 a group.
CREATE TEMP TABLE face ON COMMIT DROP AS
SELECT DISTINCT ON (photo.asset_id, given.number) md5('face ' || given.n)::uuid AS face_id, given.n, given.number,
    md5('person ' || photo.library || ' ' || given.number)::uuid AS person,
    photo.asset_id, photo.library_id, photo.revision_id, photo.store_id, photo.origin_id, photo.library
FROM (
    SELECT n, 1 + floor(pg_temp.chance(n / 5, 1) * photos)::bigint AS photo_n,
        CASE WHEN pg_temp.chance(n, 2) < 0.55 THEN 1 + floor(40 * pg_temp.chance(n, 3) ^ 2)::bigint
            WHEN pg_temp.chance(n, 2) < 0.75 THEN 100 + floor(least(9000, photos / 30) * pg_temp.chance(n, 3) ^ 2)::bigint
            ELSE 10000 + n END AS number
    FROM (SELECT count(*) AS photos FROM photo) AS size, generate_series(1, 3 * photos / 2) AS n
) AS given JOIN photo ON photo.n = given.photo_n
ORDER BY photo.asset_id, given.number, given.n;

INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector) SELECT revision_id, asset_id, library_id, 'library' FROM photo;
INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
    cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
SELECT face_id, revision_id, pg_temp.chance(n, 4) * 0.9, 0.25, 0.1, 0.1, array_fill(0.5::real, ARRAY[10]), 0.9, 60 + pg_temp.chance(n, 5) * 600, store_id,
    0, 0, 1, 1, 10000, md5(n::text) || md5(n::text)
FROM face ORDER BY face_id;
INSERT INTO carlina.people (person_id, library_id, name, hidden)
SELECT DISTINCT person, library_id, CASE WHEN number <= 40 THEN 'Person ' || number ELSE '' END, number > 40 AND pg_temp.chance(number, 6) < 0.05 FROM face;
INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, confirmed, likeness)
SELECT face_id, person, asset_id, origin_id, number <= 40 AND pg_temp.chance(n, 7) < 0.3, CASE WHEN number < 10000 THEN 0.5 + pg_temp.chance(n, 8) / 2 ELSE 0 END
FROM face ORDER BY face_id;
INSERT INTO carlina.people_pairs (one, other, likeness)
SELECT least(one, other), greatest(one, other), 0.45 + pg_temp.chance(number, 9) / 4
FROM (
    SELECT DISTINCT number, person AS one, md5('person ' || library || ' ' || number + 1)::uuid AS other FROM face WHERE number BETWEEN 100 AND 140 AND number % 2 = 0
) AS pair WHERE EXISTS (SELECT FROM carlina.people WHERE person_id = pair.other);

SELECT setseed(0.5);
CREATE TEMP TABLE direction ON COMMIT DROP AS
SELECT n, l2_normalize(array_agg((random() - 0.5)::real ORDER BY place)::halfvec) AS vector
FROM generate_series(0, 2999) AS n, generate_series(1, 128) AS place GROUP BY n;
INSERT INTO carlina.face_vectors (face_id, model, embedding)
SELECT face.face_id, 'sface-2021dec-1', l2_normalize(
    l2_normalize(one.vector + other.vector + third.vector) + own.vector * array_fill(0.7::real, ARRAY[128])::halfvec)
FROM (SELECT face_id, n, abs(hashtext(person::text)::bigint) AS looks, abs(hashtext(person::text || ' again')::bigint) AS more FROM face) AS face
JOIN direction AS one ON one.n = looks % 2000 JOIN direction AS other ON other.n = looks / 2000 % 2000 JOIN direction AS third ON third.n = more % 2000
JOIN direction AS own ON own.n = 2000 + face.n % 1000;
INSERT INTO carlina.exemplars (face_id, person_id, library_id, confirmed, model, embedding)
SELECT face_id, person, library_id, confirmed, model, embedding
FROM (
    SELECT member.face_id, face.person, face.library_id, member.confirmed, row_number() OVER (PARTITION BY face.person ORDER BY face.n) AS place
    FROM face JOIN carlina.person_faces AS member USING (face_id) WHERE member.confirmed OR face.number > 40
) AS chosen JOIN carlina.face_vectors USING (face_id) WHERE place <= 100;
COMMIT;
