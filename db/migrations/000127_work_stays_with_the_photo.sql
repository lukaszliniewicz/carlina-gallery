-- What people do to a photo belongs to the photo. Tags, and what somebody changed
-- in the description by an AI service, were filed under the version of its file.
-- With the next version of the file they were gone. They now stay, as favourites,
-- ratings, captions, dates and places do already. Every entry of a history still
-- says which version the person looked at.
ALTER TABLE carlina.user_tag_revisions DISABLE TRIGGER USER;
ALTER TABLE carlina.user_tag_states DISABLE TRIGGER USER;
ALTER TABLE carlina.analysis_review_revisions DISABLE TRIGGER USER;
ALTER TABLE carlina.analysis_review_states DISABLE TRIGGER USER;
ALTER TABLE carlina.asset_analysis_projections DISABLE TRIGGER USER;

ALTER TABLE carlina.user_tag_states
    DROP CONSTRAINT user_tag_states_head_fk, DROP CONSTRAINT user_tag_states_active_fk;
ALTER TABLE carlina.user_tag_revision_members DROP CONSTRAINT user_tag_revision_members_revision_fk, DROP COLUMN revision_id;
ALTER TABLE carlina.user_tag_revisions
    DROP CONSTRAINT user_tag_revisions_supersedes_fk, DROP CONSTRAINT user_tag_revisions_restores_fk,
    DROP CONSTRAINT user_tag_revisions_identity_unique, DROP CONSTRAINT user_tag_revisions_generation_unique;
DROP INDEX carlina.user_tag_revisions_replay, carlina.user_tag_revisions_history;
ALTER TABLE carlina.user_tag_revisions RENAME COLUMN revision_id TO observed_revision_id;

-- The histories of all versions of a file become one, in the order in which they
-- were written. The last entry counts, so tags that were lost come back.
UPDATE carlina.user_tag_revisions AS entry
SET generation = ordered.generation, supersedes_revision_id = ordered.previous
FROM (
    SELECT user_tag_revision_id, row_number() OVER history AS generation, lag(user_tag_revision_id) OVER history AS previous
    FROM carlina.user_tag_revisions
    WINDOW history AS (PARTITION BY asset_id ORDER BY created_at, generation, user_tag_revision_id)
) AS ordered
WHERE ordered.user_tag_revision_id = entry.user_tag_revision_id
  AND (ordered.generation, ordered.previous) IS DISTINCT FROM (entry.generation, entry.supersedes_revision_id);
-- A key that was used for two versions stays with the later one. The other entry
-- gets one that nobody can have chosen.
UPDATE carlina.user_tag_revisions AS entry SET idempotency_key = 'merged:' || gen_random_uuid()
WHERE EXISTS (
    SELECT FROM carlina.user_tag_revisions AS later
    WHERE later.asset_id = entry.asset_id AND later.created_by_user_id = entry.created_by_user_id
      AND later.idempotency_key = entry.idempotency_key AND later.generation > entry.generation);
DELETE FROM carlina.user_tag_states;
ALTER TABLE carlina.user_tag_states DROP COLUMN revision_id, ADD PRIMARY KEY (asset_id);
INSERT INTO carlina.user_tag_states (asset_id, library_id, generation, head_user_tag_revision_id, active_user_tag_revision_id)
SELECT DISTINCT ON (asset_id) asset_id, library_id, generation, user_tag_revision_id, user_tag_revision_id
FROM carlina.user_tag_revisions ORDER BY asset_id, generation DESC;

ALTER TABLE carlina.user_tag_revisions
    ADD CONSTRAINT user_tag_revisions_identity_unique UNIQUE (user_tag_revision_id, asset_id, library_id),
    ADD CONSTRAINT user_tag_revisions_generation_unique UNIQUE (asset_id, generation),
    ADD CONSTRAINT user_tag_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id),
    ADD CONSTRAINT user_tag_revisions_restores_fk FOREIGN KEY (restores_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id);
CREATE UNIQUE INDEX user_tag_revisions_replay ON carlina.user_tag_revisions (asset_id, created_by_user_id, idempotency_key);
ALTER TABLE carlina.user_tag_revision_members
    ADD CONSTRAINT user_tag_revision_members_revision_fk FOREIGN KEY (user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE carlina.user_tag_states
    ADD CONSTRAINT user_tag_states_head_fk FOREIGN KEY (head_user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_tag_states_active_fk FOREIGN KEY (active_user_tag_revision_id, asset_id, library_id)
        REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id) ON DELETE CASCADE;
CREATE INDEX user_tag_states_active_revision_asset_library
    ON carlina.user_tag_states (active_user_tag_revision_id, asset_id, library_id) WHERE active_user_tag_revision_id IS NOT NULL;

-- The same for the changes to descriptions.
ALTER TABLE carlina.analysis_review_states DROP CONSTRAINT analysis_review_states_head_id_asset_id_revision_id_librar_fkey;
ALTER TABLE carlina.analysis_review_revisions
    DROP CONSTRAINT analysis_review_revisions_asset_id_revision_id_generation_key,
    DROP CONSTRAINT analysis_review_revisions_asset_id_revision_id_user_id_requ_key,
    DROP CONSTRAINT analysis_review_revisions_review_revision_id_asset_id_revis_key;
UPDATE carlina.analysis_review_revisions AS entry SET generation = ordered.generation
FROM (
    SELECT review_revision_id, row_number() OVER (PARTITION BY asset_id ORDER BY created_at, generation, review_revision_id) AS generation
    FROM carlina.analysis_review_revisions
) AS ordered
WHERE ordered.review_revision_id = entry.review_revision_id AND ordered.generation <> entry.generation;
UPDATE carlina.analysis_review_revisions AS entry SET request_key = 'merged:' || gen_random_uuid()
WHERE EXISTS (
    SELECT FROM carlina.analysis_review_revisions AS later
    WHERE later.asset_id = entry.asset_id AND later.user_id = entry.user_id
      AND later.request_key = entry.request_key AND later.generation > entry.generation);
DELETE FROM carlina.analysis_review_states;
ALTER TABLE carlina.analysis_review_states
    DROP COLUMN revision_id, ADD PRIMARY KEY (asset_id),
    -- The words of the person, so that a search finds them whether or not the
    -- present version of the file has been analysed.
    ADD COLUMN search_text text NOT NULL DEFAULT '' CHECK (octet_length(search_text) <= 65536);
INSERT INTO carlina.analysis_review_states (asset_id, library_id, generation, head_id, search_text)
SELECT DISTINCT ON (asset_id) asset_id, library_id, generation, review_revision_id,
    normalize(btrim(regexp_replace(concat_ws(' ', snapshot ->> 'caption_override', snapshot ->> 'text_override', (
        SELECT string_agg(name, ' ') FROM jsonb_array_elements_text(
            COALESCE(NULLIF(snapshot -> 'landmark_override', 'null'::jsonb), '[]'::jsonb)) AS name)), '\s+', ' ', 'g')), NFC)
FROM carlina.analysis_review_revisions ORDER BY asset_id, generation DESC;
UPDATE carlina.asset_analysis_projections AS projection SET review_generation = review.generation
FROM carlina.analysis_review_states AS review
JOIN carlina.analysis_review_revisions AS entry ON entry.review_revision_id = review.head_id
WHERE review.asset_id = projection.asset_id AND entry.revision_id = projection.revision_id;
ALTER TABLE carlina.analysis_review_revisions
    ADD UNIQUE (asset_id, generation), ADD UNIQUE (asset_id, user_id, request_key),
    ADD UNIQUE (review_revision_id, asset_id, library_id, generation);
ALTER TABLE carlina.analysis_review_states
    ADD FOREIGN KEY (head_id, asset_id, library_id, generation)
        REFERENCES carlina.analysis_review_revisions (review_revision_id, asset_id, library_id, generation);

ALTER TABLE carlina.user_tag_revisions ENABLE TRIGGER USER;
ALTER TABLE carlina.user_tag_states ENABLE TRIGGER USER;
ALTER TABLE carlina.analysis_review_revisions ENABLE TRIGGER USER;
ALTER TABLE carlina.analysis_review_states ENABLE TRIGGER USER;
ALTER TABLE carlina.asset_analysis_projections ENABLE TRIGGER USER;

CREATE OR REPLACE FUNCTION carlina.validate_user_tag_revision_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE tag_revision uuid := NEW.user_tag_revision_id;
DECLARE tag_version uuid;
DECLARE tag_operation text;
DECLARE tag_generation bigint;
DECLARE prior_generation bigint;
DECLARE tag_taxonomy_generation bigint;
DECLARE referenced_taxonomy_generation bigint;
DECLARE restores_revision uuid;
DECLARE restores_generation bigint;
DECLARE restores_taxonomy_version uuid;
DECLARE restores_taxonomy_generation bigint;
BEGIN
    SELECT taxonomy_version_id,operation,generation,taxonomy_generation,restores_revision_id
      INTO tag_version,tag_operation,tag_generation,tag_taxonomy_generation,restores_revision
      FROM carlina.user_tag_revisions WHERE user_tag_revision_id = tag_revision;
    SELECT generation INTO referenced_taxonomy_generation
      FROM carlina.taxonomy_versions
     WHERE taxonomy_version_id = tag_version
       AND library_id = NEW.library_id;
    IF referenced_taxonomy_generation IS NULL OR tag_taxonomy_generation <> referenced_taxonomy_generation THEN
        RAISE EXCEPTION 'user tag taxonomy generation must match its referenced taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF tag_operation = 'set' AND NOT EXISTS (
        SELECT 1
          FROM carlina.taxonomy_states
         WHERE library_id = NEW.library_id
           AND generation = tag_taxonomy_generation
           AND active_taxonomy_version_id = tag_version
    ) THEN
        RAISE EXCEPTION 'user tag set must reference the current active taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF (tag_operation = 'set' AND restores_revision IS NOT NULL)
       OR (tag_operation = 'restore' AND restores_revision IS NULL) THEN
        RAISE EXCEPTION 'user tag restore pointer must match its operation' USING ERRCODE = '23514';
    END IF;
    IF tag_generation = 1 THEN
        IF (SELECT supersedes_revision_id IS NOT NULL FROM carlina.user_tag_revisions WHERE user_tag_revision_id = tag_revision) THEN RAISE EXCEPTION 'first user tag revision cannot supersede history' USING ERRCODE = '23514'; END IF;
    ELSE
        SELECT generation INTO prior_generation FROM carlina.user_tag_revisions WHERE user_tag_revision_id = (SELECT supersedes_revision_id FROM carlina.user_tag_revisions WHERE user_tag_revision_id = tag_revision);
        IF prior_generation IS NULL OR prior_generation <> tag_generation - 1 THEN RAISE EXCEPTION 'user tag predecessor generation mismatch' USING ERRCODE = '23514'; END IF;
    END IF;
    IF tag_operation = 'restore' THEN
        SELECT generation,taxonomy_version_id,taxonomy_generation
          INTO restores_generation,restores_taxonomy_version,restores_taxonomy_generation
          FROM carlina.user_tag_revisions
         WHERE user_tag_revision_id = restores_revision
           AND asset_id = NEW.asset_id
           AND library_id = NEW.library_id;
        IF restores_generation IS NULL OR restores_generation >= tag_generation
           OR restores_taxonomy_version IS DISTINCT FROM tag_version
           OR restores_taxonomy_generation IS DISTINCT FROM tag_taxonomy_generation THEN
            RAISE EXCEPTION 'user tag restore must target an older entry of the same photo with its exact taxonomy version' USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            (SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = tag_revision
             EXCEPT
             SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = restores_revision)
            UNION ALL
            (SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = restores_revision
             EXCEPT
             SELECT node_id FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = tag_revision)
        ) THEN
            RAISE EXCEPTION 'user tag restore must clone its target member set exactly' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.user_tag_revision_members m
        LEFT JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id = tag_version AND n.node_id = m.node_id
        WHERE m.user_tag_revision_id = tag_revision
          AND (
              n.node_id IS NULL
              OR (
                  tag_operation = 'set'
                  AND (n.deprecated OR EXISTS (SELECT 1 FROM carlina.taxonomy_version_nodes child WHERE child.taxonomy_version_id = tag_version AND child.parent_node_id = n.node_id))
                  AND NOT EXISTS (
                      SELECT 1 FROM carlina.user_tag_revision_members prior_member
                      JOIN carlina.user_tag_revisions prior ON prior.user_tag_revision_id = prior_member.user_tag_revision_id
                      WHERE prior_member.user_tag_revision_id = (SELECT supersedes_revision_id FROM carlina.user_tag_revisions WHERE user_tag_revision_id = tag_revision)
                        AND prior_member.node_id = m.node_id
                  )
              )
          )
    ) THEN RAISE EXCEPTION 'new user tags must be active leaves; legacy selections require immediate preservation' USING ERRCODE = '23514'; END IF;
    IF (SELECT count(*) FROM carlina.user_tag_revision_members WHERE user_tag_revision_id = tag_revision) > 64 THEN RAISE EXCEPTION 'user tag selection exceeds cap' USING ERRCODE = '23514'; END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.user_tag_revision_members m JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id = tag_version AND n.node_id = m.node_id
        JOIN carlina.taxonomy_version_nodes root ON root.taxonomy_version_id = tag_version AND root.node_id = (WITH RECURSIVE a AS (SELECT n.node_id,n.parent_node_id UNION ALL SELECT p.node_id,p.parent_node_id FROM a JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id=tag_version AND p.node_id=a.parent_node_id) SELECT node_id FROM a WHERE parent_node_id IS NULL)
        WHERE m.user_tag_revision_id = tag_revision AND root.cardinality='single'
        GROUP BY root.node_id HAVING count(*) > 1
    ) THEN RAISE EXCEPTION 'single-cardinality taxonomy facet accepts one leaf' USING ERRCODE = '23514'; END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_user_tag_revision_state_link() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE state_generation bigint;
DECLARE state_head uuid;
DECLARE state_active uuid;
BEGIN
    SELECT generation,head_user_tag_revision_id,active_user_tag_revision_id
      INTO state_generation,state_head,state_active
      FROM carlina.user_tag_states
     WHERE asset_id = NEW.asset_id AND library_id = NEW.library_id;
    IF state_generation IS NULL OR state_generation <> NEW.generation
       OR state_head IS DISTINCT FROM NEW.user_tag_revision_id
       OR state_active IS DISTINCT FROM NEW.user_tag_revision_id THEN
        RAISE EXCEPTION 'published user tag revision must be the committed user tag state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_user_tag_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE head_generation bigint;
DECLARE head_supersedes uuid;
BEGIN
    IF NEW.head_user_tag_revision_id IS NOT NULL THEN
        SELECT generation,supersedes_revision_id INTO head_generation,head_supersedes FROM carlina.user_tag_revisions WHERE user_tag_revision_id = NEW.head_user_tag_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
        IF head_generation IS NULL OR head_generation <> NEW.generation THEN RAISE EXCEPTION 'user tag state head generation mismatch' USING ERRCODE = '23514'; END IF;
    END IF;
    IF TG_OP = 'INSERT' AND (NEW.generation <> 0 OR NEW.head_user_tag_revision_id IS NOT NULL OR NEW.active_user_tag_revision_id IS NOT NULL) THEN
        RAISE EXCEPTION 'user tag state must initialize empty at generation zero' USING ERRCODE = '23514';
    ELSIF TG_OP = 'UPDATE' AND (NEW.generation <> OLD.generation + 1 OR head_supersedes IS DISTINCT FROM OLD.head_user_tag_revision_id) THEN
        RAISE EXCEPTION 'user tag state must advance by one from its prior head revision' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.guard_analysis_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'analysis head cannot be deleted' USING ERRCODE='55000'; END IF;
 IF TG_TABLE_NAME='analysis_run_states' THEN
  IF NEW.run_id<>OLD.run_id OR NEW.publication_generation NOT BETWEEN OLD.publication_generation AND OLD.publication_generation+1
   OR NOT ((NEW.generation=OLD.generation AND NEW.cancelled_at IS NOT DISTINCT FROM OLD.cancelled_at)
    OR (OLD.cancelled_at IS NULL AND NEW.cancelled_at IS NOT NULL AND NEW.generation=OLD.generation+1 AND NEW.publication_generation=OLD.publication_generation))
   OR (NEW.publication_generation<>OLD.publication_generation AND NEW.cancelled_at IS NOT NULL)
   THEN RAISE EXCEPTION 'invalid analysis run transition' USING ERRCODE='23514'; END IF;
 ELSE
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.generation<>OLD.generation+1 OR NEW.head_id IS NOT DISTINCT FROM OLD.head_id
   THEN RAISE EXCEPTION 'invalid analysis review transition' USING ERRCODE='23514'; END IF;
 END IF; RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_analysis_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=NEW.library_id
 WHERE s.session_id=NEW.session_id AND u.user_id=NEW.user_id AND u.state='active' AND s.auth_revision=u.auth_revision AND s.revoked_at IS NULL
 AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND m.state='active' AND m.role IN ('owner','manager','contributor'))
 OR NOT carlina.analysis_current_asset_visible(NEW.asset_id,NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.assets WHERE asset_id=NEW.asset_id AND current_revision_id=NEW.revision_id AND library_id=NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.analysis_review_states WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id AND generation=NEW.generation-1)
 OR NEW.snapshot->>'asset_id' IS DISTINCT FROM NEW.asset_id::text OR NEW.snapshot->>'revision_id' IS DISTINCT FROM NEW.revision_id::text
 OR (NEW.snapshot->>'expected_generation')::bigint IS DISTINCT FROM NEW.generation-1
 OR NEW.snapshot->>'request_key' IS DISTINCT FROM NEW.request_key
 OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(NEW.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb)) id WHERE NOT EXISTS(SELECT 1 FROM carlina.taxonomy_stable_nodes n WHERE n.library_id=NEW.library_id AND n.node_id=id::uuid))
 THEN RAISE EXCEPTION 'analysis human review requires current contributor and CAS authority' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.analysis_projection_current(p carlina.asset_analysis_projections) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT p.review_generation=COALESCE((SELECT generation FROM carlina.analysis_review_states WHERE asset_id=p.asset_id AND library_id=p.library_id),0)
 AND p.component_generations=COALESCE((SELECT jsonb_object_agg(component,generation) FROM carlina.analysis_asset_component_heads WHERE asset_id=p.asset_id AND revision_id=p.revision_id AND library_id=p.library_id),'{}'::jsonb)
$$;

CREATE OR REPLACE FUNCTION carlina.gallery_effective_analysis_tags(p_user_id uuid, p_library_ids uuid[], p_asset_id uuid, p_pattern text, p_node_ids uuid[]) RETURNS TABLE(asset_id uuid, revision_id uuid, library_id uuid, node_id uuid, label text, facet text, ancestors uuid[], source text, deprecated boolean) LANGUAGE sql STABLE AS $$
 WITH RECURSIVE libraries AS MATERIALIZED (
  SELECT m.library_id FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.state='active'
  WHERE u.user_id=p_user_id AND u.state='active' AND (cardinality(p_library_ids)=0 OR m.library_id=ANY(p_library_ids))
 ), tree AS (
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,s.node_key AS facet,ARRAY[]::uuid[] AS ancestors,n.deprecated
  FROM libraries l JOIN carlina.taxonomy_states t ON t.library_id=l.library_id
  JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=t.active_taxonomy_version_id AND n.library_id=t.library_id
  JOIN carlina.taxonomy_stable_nodes s ON s.node_id=n.node_id AND s.library_id=n.library_id WHERE n.parent_node_id IS NULL
  UNION ALL
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,parent.facet,parent.ancestors||parent.node_id,n.deprecated
  FROM tree parent JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=parent.taxonomy_version_id AND n.library_id=parent.library_id AND n.parent_node_id=parent.node_id
 ), matching_nodes AS MATERIALIZED (
  SELECT * FROM tree WHERE (p_node_ids IS NULL OR tree.node_id=ANY(p_node_ids)) AND (p_pattern IS NULL OR lower(tree.label) LIKE p_pattern ESCAPE E'\\')
 ), matching_ids AS MATERIALIZED (
  SELECT library_id,array_agg(node_id) ids FROM matching_nodes GROUP BY library_id
 ), current_user_tags AS MATERIALIZED (
  SELECT a.asset_id,a.current_revision_id AS revision_id,a.library_id,m.node_id
  FROM matching_nodes n JOIN carlina.user_tag_revision_members m ON m.node_id=n.node_id AND m.library_id=n.library_id
  JOIN carlina.user_tag_states s ON s.asset_id=m.asset_id AND s.library_id=m.library_id AND s.active_user_tag_revision_id=m.user_tag_revision_id
  JOIN carlina.assets a ON a.asset_id=s.asset_id AND a.library_id=s.library_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  WHERE p_asset_id IS NULL OR a.asset_id=p_asset_id
 ), current_model AS MATERIALIZED (
  SELECT p.asset_id,p.revision_id,p.library_id,p.model_tag_node_ids,
   ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(review.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb))::uuid) blocked
  FROM matching_ids n JOIN carlina.asset_analysis_projections p ON p.library_id=n.library_id AND p.model_tag_node_ids && n.ids
  JOIN carlina.assets a ON a.asset_id=p.asset_id AND a.library_id=p.library_id AND a.current_revision_id=p.revision_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  LEFT JOIN carlina.analysis_review_states rs ON rs.asset_id=p.asset_id AND rs.library_id=p.library_id
  LEFT JOIN carlina.analysis_review_revisions review ON review.review_revision_id=rs.head_id
  WHERE (p_asset_id IS NULL OR p.asset_id=p_asset_id) AND p.component_generations=COALESCE((SELECT jsonb_object_agg(component,generation) FROM carlina.analysis_asset_component_heads WHERE asset_id=p.asset_id AND revision_id=p.revision_id AND library_id=p.library_id),'{}'::jsonb)
 ), assertions AS (
  SELECT u.asset_id,u.revision_id,u.library_id,u.node_id,'user'::text AS source FROM current_user_tags u
  UNION ALL
  SELECT p.asset_id,p.revision_id,p.library_id,n.node_id,'model'::text
  FROM current_model p JOIN matching_nodes n ON n.library_id=p.library_id AND n.node_id=ANY(p.model_tag_node_ids)
  WHERE NOT (n.node_id=ANY(p.blocked) OR n.ancestors && p.blocked)
   AND (n.facet<>'media' OR NOT EXISTS(
    SELECT 1 FROM carlina.user_tag_states s JOIN carlina.user_tag_revision_members m ON m.user_tag_revision_id=s.active_user_tag_revision_id AND m.asset_id=s.asset_id AND m.library_id=s.library_id
    JOIN tree human_node ON human_node.node_id=m.node_id AND human_node.library_id=m.library_id AND human_node.facet='media'
    WHERE s.asset_id=p.asset_id AND s.library_id=p.library_id))
 )
 SELECT DISTINCT ON (a.asset_id,a.revision_id,a.node_id) a.asset_id,a.revision_id,a.library_id,n.node_id,n.label,n.facet,n.ancestors,a.source,n.deprecated
 FROM assertions a JOIN matching_nodes n ON n.node_id=a.node_id AND n.library_id=a.library_id
 ORDER BY a.asset_id,a.revision_id,a.node_id,a.source DESC
$$;
