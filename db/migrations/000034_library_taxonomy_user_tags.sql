-- Schema 34: complete, immutable library taxonomy snapshots and revision-scoped
-- user tag assertions.  Labels and source paths are deliberately not audit data.

CREATE TABLE carlina.taxonomy_stable_nodes (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    node_id uuid NOT NULL DEFAULT gen_random_uuid(),
    node_key text NOT NULL,
    root_cardinality text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (library_id, node_id),
    UNIQUE (library_id, node_key),
    CONSTRAINT taxonomy_stable_nodes_key_format CHECK (node_key ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT taxonomy_stable_nodes_root_cardinality CHECK (root_cardinality IS NULL OR root_cardinality IN ('single', 'multiple'))
);

CREATE TABLE carlina.taxonomy_versions (
    taxonomy_version_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_version_id uuid,
    restores_version_id uuid,
    created_by_user_id uuid REFERENCES carlina.users (user_id),
    created_by_session_id uuid REFERENCES carlina.sessions (session_id),
    request_id text,
    idempotency_key text,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT taxonomy_versions_generation_positive CHECK (generation > 0),
    CONSTRAINT taxonomy_versions_operation_value CHECK (operation IN ('seed', 'create', 'rename', 'move', 'deprecate', 'reactivate', 'restore')),
    CONSTRAINT taxonomy_versions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT taxonomy_versions_request_format CHECK (request_id IS NULL OR (request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128)),
    CONSTRAINT taxonomy_versions_idempotency_format CHECK (idempotency_key IS NULL OR (idempotency_key = btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]')),
    CONSTRAINT taxonomy_versions_system_or_actor CHECK (
        (operation = 'seed' AND created_by_user_id IS NULL AND created_by_session_id IS NULL AND request_id IS NULL AND idempotency_key IS NULL)
        OR (operation <> 'seed' AND created_by_user_id IS NOT NULL AND created_by_session_id IS NOT NULL AND request_id IS NOT NULL AND idempotency_key IS NOT NULL)
    ),
    CONSTRAINT taxonomy_versions_identity_unique UNIQUE (taxonomy_version_id, library_id),
    CONSTRAINT taxonomy_versions_generation_unique UNIQUE (library_id, generation),
    CONSTRAINT taxonomy_versions_predecessor_fk FOREIGN KEY (predecessor_version_id, library_id) REFERENCES carlina.taxonomy_versions (taxonomy_version_id, library_id),
    CONSTRAINT taxonomy_versions_restores_fk FOREIGN KEY (restores_version_id, library_id) REFERENCES carlina.taxonomy_versions (taxonomy_version_id, library_id)
);

CREATE UNIQUE INDEX taxonomy_versions_replay ON carlina.taxonomy_versions (library_id, created_by_user_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX taxonomy_versions_library_history ON carlina.taxonomy_versions (library_id, generation DESC, taxonomy_version_id DESC);

CREATE TABLE carlina.taxonomy_version_nodes (
    taxonomy_version_id uuid NOT NULL,
    library_id uuid NOT NULL,
    node_id uuid NOT NULL,
    parent_node_id uuid,
    label text NOT NULL,
    slug text NOT NULL,
    cardinality text NOT NULL,
    deprecated boolean NOT NULL DEFAULT false,
    PRIMARY KEY (taxonomy_version_id, node_id),
    CONSTRAINT taxonomy_version_nodes_version_fk FOREIGN KEY (taxonomy_version_id, library_id) REFERENCES carlina.taxonomy_versions (taxonomy_version_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT taxonomy_version_nodes_stable_fk FOREIGN KEY (library_id, node_id) REFERENCES carlina.taxonomy_stable_nodes (library_id, node_id) ON DELETE CASCADE,
    CONSTRAINT taxonomy_version_nodes_parent_not_self CHECK (parent_node_id IS NULL OR parent_node_id <> node_id),
    CONSTRAINT taxonomy_version_nodes_label_format CHECK (label = btrim(label) AND label = normalize(label, NFC) AND length(label) BETWEEN 1 AND 160 AND label !~ '[[:cntrl:]]'),
    CONSTRAINT taxonomy_version_nodes_slug_format CHECK (slug = lower(slug) AND slug = normalize(slug, NFC) AND slug ~ '^[a-z0-9]+(?:-[a-z0-9]+){0,15}$' AND length(slug) BETWEEN 1 AND 80),
    CONSTRAINT taxonomy_version_nodes_cardinality_value CHECK (cardinality IN ('single', 'multiple'))
);
CREATE INDEX taxonomy_version_nodes_version_parent ON carlina.taxonomy_version_nodes (taxonomy_version_id, parent_node_id, node_id);

CREATE TABLE carlina.taxonomy_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    active_taxonomy_version_id uuid,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT taxonomy_states_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT taxonomy_states_active_fk FOREIGN KEY (active_taxonomy_version_id, library_id) REFERENCES carlina.taxonomy_versions (taxonomy_version_id, library_id) ON DELETE CASCADE,
    CONSTRAINT taxonomy_states_shape CHECK ((generation = 0 AND active_taxonomy_version_id IS NULL) OR (generation > 0 AND active_taxonomy_version_id IS NOT NULL))
);

CREATE FUNCTION carlina.reject_taxonomy_immutable_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Library deletion is the sole lifecycle cleanup path in this schema.
    -- It is distinguishable from ordinary SQL by the absent root row and the
    -- nested FK-action trigger; no application-controlled bypass exists.
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'taxonomy history is immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER taxonomy_versions_immutable BEFORE UPDATE OR DELETE ON carlina.taxonomy_versions FOR EACH ROW EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE TRIGGER taxonomy_version_nodes_immutable BEFORE UPDATE OR DELETE ON carlina.taxonomy_version_nodes FOR EACH ROW EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE TRIGGER taxonomy_stable_nodes_immutable BEFORE UPDATE OR DELETE ON carlina.taxonomy_stable_nodes FOR EACH ROW EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();
CREATE TRIGGER taxonomy_states_delete_guard BEFORE DELETE ON carlina.taxonomy_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_taxonomy_immutable_mutation();

-- Construction inserts snapshot members before their immutable parent under a
-- deferred FK. Once the parent exists, later membership INSERTs are history
-- rewrites and must fail even though INSERT is otherwise not an UPDATE/DELETE.
CREATE FUNCTION carlina.reject_published_taxonomy_member_insert()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.taxonomy_versions WHERE taxonomy_version_id = NEW.taxonomy_version_id) THEN
        RAISE EXCEPTION 'published taxonomy snapshot membership is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER taxonomy_version_nodes_published_immutable
BEFORE INSERT ON carlina.taxonomy_version_nodes
FOR EACH ROW EXECUTE FUNCTION carlina.reject_published_taxonomy_member_insert();

CREATE FUNCTION carlina.validate_taxonomy_version_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    snapshot_version uuid := NEW.taxonomy_version_id;
    snapshot_library uuid := NEW.library_id;
    snapshot_generation bigint;
    snapshot_operation text;
    snapshot_predecessor uuid;
    snapshot_restore uuid;
    predecessor_generation bigint;
    restore_generation bigint;
    snapshot_count integer;
    stable_count integer;
    root_count integer;
BEGIN
    -- A complete snapshot is meaningful only with a truthful append-only
    -- history.  This runs deferred so snapshot members may be constructed
    -- before their immutable version parent is published.
    SELECT generation,operation,predecessor_version_id,restores_version_id
      INTO snapshot_generation,snapshot_operation,snapshot_predecessor,snapshot_restore
      FROM carlina.taxonomy_versions
     WHERE taxonomy_version_id = snapshot_version AND library_id = snapshot_library;
    IF snapshot_generation IS NULL THEN
        RETURN NULL;
    END IF;
    IF snapshot_operation = 'seed' THEN
        IF snapshot_generation <> 1 OR snapshot_predecessor IS NOT NULL OR snapshot_restore IS NOT NULL THEN
            RAISE EXCEPTION 'taxonomy seed must be generation one without history pointers' USING ERRCODE = '23514';
        END IF;
    ELSE
        IF snapshot_generation <= 1 OR snapshot_predecessor IS NULL THEN
            RAISE EXCEPTION 'non-seed taxonomy version requires an immediate predecessor' USING ERRCODE = '23514';
        END IF;
        SELECT generation INTO predecessor_generation
          FROM carlina.taxonomy_versions
         WHERE taxonomy_version_id = snapshot_predecessor AND library_id = snapshot_library;
        IF predecessor_generation IS NULL OR predecessor_generation <> snapshot_generation - 1 THEN
            RAISE EXCEPTION 'taxonomy predecessor generation must be adjacent' USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM carlina.taxonomy_version_nodes current_node
              JOIN carlina.taxonomy_version_nodes predecessor_node
                ON predecessor_node.taxonomy_version_id = snapshot_predecessor
               AND predecessor_node.node_id = current_node.node_id
             WHERE current_node.taxonomy_version_id = snapshot_version
               AND current_node.cardinality <> predecessor_node.cardinality
        ) THEN
            RAISE EXCEPTION 'stable taxonomy node cardinality is immutable across adjacent versions' USING ERRCODE = '23514';
        END IF;
        IF (snapshot_operation = 'restore' AND snapshot_restore IS NULL)
           OR (snapshot_operation <> 'restore' AND snapshot_restore IS NOT NULL) THEN
            RAISE EXCEPTION 'taxonomy restore pointer must match its operation' USING ERRCODE = '23514';
        END IF;
        IF snapshot_operation = 'restore' THEN
            SELECT generation INTO restore_generation
              FROM carlina.taxonomy_versions
             WHERE taxonomy_version_id = snapshot_restore AND library_id = snapshot_library;
            IF restore_generation IS NULL OR restore_generation >= snapshot_generation THEN
                RAISE EXCEPTION 'taxonomy restore target must be an older same-library version' USING ERRCODE = '23514';
            END IF;
            -- Every node that existed in the historical target is restored
            -- byte-for-byte at the safe browser-data layer. Stable IDs made
            -- later remain as tombstones copied from the immediate head.
            IF EXISTS (
                SELECT 1
                  FROM carlina.taxonomy_version_nodes target
                  LEFT JOIN carlina.taxonomy_version_nodes restored
                    ON restored.taxonomy_version_id = snapshot_version
                   AND restored.node_id = target.node_id
                 WHERE target.taxonomy_version_id = snapshot_restore
                   AND (restored.node_id IS NULL
                     OR restored.parent_node_id IS DISTINCT FROM target.parent_node_id
                     OR restored.label IS DISTINCT FROM target.label
                     OR restored.slug IS DISTINCT FROM target.slug
                     OR restored.cardinality IS DISTINCT FROM target.cardinality
                     OR restored.deprecated IS DISTINCT FROM target.deprecated)
            ) OR EXISTS (
                SELECT 1
                  FROM carlina.taxonomy_version_nodes restored
                  LEFT JOIN carlina.taxonomy_version_nodes target
                    ON target.taxonomy_version_id = snapshot_restore
                   AND target.node_id = restored.node_id
                  LEFT JOIN carlina.taxonomy_version_nodes predecessor
                    ON predecessor.taxonomy_version_id = snapshot_predecessor
                   AND predecessor.node_id = restored.node_id
                 WHERE restored.taxonomy_version_id = snapshot_version
                   AND target.node_id IS NULL
                   AND (predecessor.node_id IS NULL
                     OR restored.parent_node_id IS DISTINCT FROM predecessor.parent_node_id
                     OR restored.label IS DISTINCT FROM predecessor.label
                     OR restored.slug IS DISTINCT FROM predecessor.slug
                     OR restored.cardinality IS DISTINCT FROM predecessor.cardinality
                     OR restored.deprecated IS NOT TRUE)
            ) THEN
                RAISE EXCEPTION 'taxonomy restore must clone its target and retain later nodes as deprecated predecessor tombstones' USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    SELECT count(*) INTO snapshot_count FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id = snapshot_version AND library_id = snapshot_library;
    SELECT count(*) INTO stable_count FROM carlina.taxonomy_stable_nodes WHERE library_id = snapshot_library;
    IF snapshot_count <> stable_count OR snapshot_count < 5 OR snapshot_count > 512 THEN
        RAISE EXCEPTION 'taxonomy snapshot must represent each stable node exactly once and stay within node bounds' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.taxonomy_version_nodes n
        LEFT JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = n.taxonomy_version_id AND p.node_id = n.parent_node_id
        WHERE n.taxonomy_version_id = snapshot_version AND n.parent_node_id IS NOT NULL AND p.node_id IS NULL
    ) THEN
        RAISE EXCEPTION 'taxonomy snapshot parent must exist in its complete snapshot' USING ERRCODE = '23514';
    END IF;
    SELECT count(*) INTO root_count FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id = snapshot_version AND parent_node_id IS NULL;
    IF root_count <> 5 OR EXISTS (
        SELECT 1 FROM carlina.taxonomy_stable_nodes s
        LEFT JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id = snapshot_version AND n.node_id = s.node_id
        WHERE s.library_id = snapshot_library AND s.root_cardinality IS NOT NULL
          AND (n.parent_node_id IS NOT NULL OR n.cardinality <> s.root_cardinality OR n.deprecated)
    ) THEN
        RAISE EXCEPTION 'taxonomy root facets and cardinality are fixed' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        WITH RECURSIVE walk AS (
            SELECT n.node_id, n.parent_node_id, ARRAY[n.node_id] AS chain, 1 AS depth
            FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT p.node_id, p.parent_node_id, w.chain || p.node_id, w.depth + 1
            FROM walk w JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = snapshot_version AND p.node_id = w.parent_node_id
            WHERE w.parent_node_id IS NOT NULL AND NOT p.node_id = ANY(w.chain)
        )
        SELECT 1 FROM walk WHERE depth > 8
    ) OR EXISTS (
        WITH RECURSIVE walk AS (
            SELECT n.node_id, n.parent_node_id, ARRAY[n.node_id] AS chain
            FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT p.node_id, p.parent_node_id, w.chain || p.node_id
            FROM walk w JOIN carlina.taxonomy_version_nodes p ON p.taxonomy_version_id = snapshot_version AND p.node_id = w.parent_node_id
            WHERE w.parent_node_id IS NOT NULL AND NOT p.node_id = ANY(w.chain)
        )
        SELECT 1 FROM walk WHERE parent_node_id = ANY(chain)
    ) THEN
        RAISE EXCEPTION 'taxonomy snapshot contains a cycle or exceeds maximum depth' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        WITH RECURSIVE ancestry AS (
            SELECT n.node_id, n.parent_node_id, n.cardinality, n.node_id AS descendant_id
            FROM carlina.taxonomy_version_nodes n
            WHERE n.taxonomy_version_id = snapshot_version
            UNION ALL
            SELECT parent.node_id, parent.parent_node_id, parent.cardinality, ancestry.descendant_id
            FROM ancestry
            JOIN carlina.taxonomy_version_nodes parent
              ON parent.taxonomy_version_id = snapshot_version
             AND parent.node_id = ancestry.parent_node_id
            WHERE ancestry.parent_node_id IS NOT NULL
        )
        SELECT 1
        FROM ancestry descendant
        JOIN ancestry root ON root.descendant_id = descendant.descendant_id
                         AND root.parent_node_id IS NULL
        WHERE descendant.cardinality <> root.cardinality
    ) THEN
        RAISE EXCEPTION 'taxonomy descendant cardinality must match its root facet' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT 1 FROM carlina.taxonomy_version_nodes
        WHERE taxonomy_version_id = snapshot_version AND NOT deprecated
        GROUP BY parent_node_id, lower(normalize(slug, NFC)) HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'active taxonomy sibling slugs must be unique' USING ERRCODE = '23505';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER taxonomy_version_nodes_complete
AFTER INSERT ON carlina.taxonomy_version_nodes DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_taxonomy_version_snapshot();

-- A node-row trigger alone cannot see a zero-node version.  The version-level
-- deferred trigger closes that hole and also makes direct SQL obey the same
-- complete-snapshot contract as repository commands.
CREATE CONSTRAINT TRIGGER taxonomy_versions_complete
AFTER INSERT ON carlina.taxonomy_versions DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_taxonomy_version_snapshot();

-- A published version is not historical authority until the same transaction
-- advances the mutable state head to it. This prevents an orphan successor
-- from consuming the next generation and wedging future CAS commands.
CREATE FUNCTION carlina.validate_taxonomy_version_state_link()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE state_generation bigint;
DECLARE state_version uuid;
BEGIN
    SELECT generation,active_taxonomy_version_id INTO state_generation,state_version
      FROM carlina.taxonomy_states WHERE library_id = NEW.library_id;
    IF state_generation IS NULL OR state_generation <> NEW.generation
       OR state_version IS DISTINCT FROM NEW.taxonomy_version_id THEN
        RAISE EXCEPTION 'published taxonomy version must be the committed taxonomy state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER taxonomy_versions_state_link
AFTER INSERT ON carlina.taxonomy_versions DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_taxonomy_version_state_link();

CREATE FUNCTION carlina.validate_taxonomy_stable_node_coverage()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE active_version uuid;
DECLARE snapshot_count integer;
DECLARE stable_count integer;
BEGIN
    SELECT active_taxonomy_version_id INTO active_version
    FROM carlina.taxonomy_states WHERE library_id = NEW.library_id;
    IF active_version IS NULL THEN
        RETURN NULL;
    END IF;
    SELECT count(*) INTO snapshot_count FROM carlina.taxonomy_version_nodes
    WHERE taxonomy_version_id = active_version AND library_id = NEW.library_id;
    SELECT count(*) INTO stable_count FROM carlina.taxonomy_stable_nodes
    WHERE library_id = NEW.library_id;
    IF snapshot_count <> stable_count THEN
        RAISE EXCEPTION 'new stable taxonomy node must be represented by the active complete snapshot' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER taxonomy_stable_nodes_active_coverage
AFTER INSERT ON carlina.taxonomy_stable_nodes DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_taxonomy_stable_node_coverage();

CREATE FUNCTION carlina.validate_taxonomy_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE current_generation bigint;
DECLARE current_operation text;
DECLARE current_predecessor uuid;
BEGIN
    IF NEW.active_taxonomy_version_id IS NOT NULL THEN
        SELECT generation,operation,predecessor_version_id
          INTO current_generation,current_operation,current_predecessor
          FROM carlina.taxonomy_versions
         WHERE taxonomy_version_id = NEW.active_taxonomy_version_id AND library_id = NEW.library_id;
        IF current_generation IS NULL OR current_generation <> NEW.generation THEN
            RAISE EXCEPTION 'taxonomy state generation must match active complete snapshot' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 1 OR current_operation <> 'seed' OR current_predecessor IS NOT NULL THEN
            RAISE EXCEPTION 'taxonomy state must initialize at the seed snapshot' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.generation <> OLD.generation + 1
       OR current_predecessor IS DISTINCT FROM OLD.active_taxonomy_version_id THEN
        RAISE EXCEPTION 'taxonomy state must advance by one from its prior active snapshot' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER taxonomy_states_valid AFTER INSERT OR UPDATE ON carlina.taxonomy_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_taxonomy_state();

CREATE FUNCTION carlina.seed_library_taxonomy(seed_library_id uuid)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE seed_version uuid;
DECLARE node_record record;
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.taxonomy_states WHERE library_id = seed_library_id) THEN RETURN; END IF;
    SELECT gen_random_uuid() INTO seed_version;
    FOR node_record IN SELECT * FROM (VALUES
        ('media',NULL,'media','media','single'),('media.photograph','media','photograph','photograph',NULL),('media.digital','media.photograph','digital','digital',NULL),('media.film-scan','media.photograph','film-scan','film-scan',NULL),('media.instant','media.photograph','instant','instant',NULL),
        ('media.artwork','media','artwork','artwork',NULL),('media.painting','media.artwork','painting','painting',NULL),('media.drawing','media.artwork','drawing','drawing',NULL),('media.digital-art','media.artwork','digital-art','digital-art',NULL),('media.illustration','media.artwork','illustration','illustration',NULL),('media.print','media.artwork','print','print',NULL),('media.sculpture','media.artwork','sculpture','sculpture',NULL),('media.document','media','document','document',NULL),('media.page','media.document','page','page',NULL),('media.receipt','media.document','receipt','receipt',NULL),('media.sign','media.document','sign','sign',NULL),('media.slide','media.document','slide','slide',NULL),('media.screenshot','media.document','screenshot','screenshot',NULL),('media.generated-image','media','generated-image','generated-image',NULL),
        ('subject',NULL,'subject','subject','multiple'),('subject.person','subject','person','person',NULL),('subject.individual','subject.person','individual','individual',NULL),('subject.group','subject.person','group','group',NULL),('subject.animal','subject','animal','animal',NULL),('subject.plant','subject','plant','plant',NULL),('subject.food','subject','food','food',NULL),('subject.object','subject','object','object',NULL),('subject.vehicle','subject','vehicle','vehicle',NULL),('subject.building','subject','building','building',NULL),('subject.text','subject','text','text',NULL),
        ('scene',NULL,'scene','scene','multiple'),('scene.setting','scene','setting','setting',NULL),('scene.indoor','scene.setting','indoor','indoor',NULL),('scene.outdoor','scene.setting','outdoor','outdoor',NULL),('scene.mixed','scene.setting','mixed','mixed',NULL),('scene.environment','scene','environment','environment',NULL),('scene.nature','scene.environment','nature','nature',NULL),('scene.urban','scene.environment','urban','urban',NULL),('scene.landscape','scene','landscape','landscape',NULL),('scene.waterscape','scene','waterscape','waterscape',NULL),('scene.sky','scene','sky','sky',NULL),('scene.season','scene','season','season',NULL),('scene.spring','scene.season','spring','spring',NULL),('scene.summer','scene.season','summer','summer',NULL),('scene.autumn','scene.season','autumn','autumn',NULL),('scene.winter','scene.season','winter','winter',NULL),('scene.time-of-day','scene','time-of-day','time-of-day',NULL),('scene.daytime','scene.time-of-day','daytime','daytime',NULL),('scene.golden-hour','scene.time-of-day','golden-hour','golden-hour',NULL),('scene.night','scene.time-of-day','night','night',NULL),
        ('activity-and-event',NULL,'activity-and-event','activity-and-event','multiple'),('activity-and-event.travel','activity-and-event','travel','travel',NULL),('activity-and-event.family','activity-and-event','family','family',NULL),('activity-and-event.celebration','activity-and-event','celebration','celebration',NULL),('activity-and-event.sport','activity-and-event','sport','sport',NULL),('activity-and-event.performance','activity-and-event','performance','performance',NULL),('activity-and-event.work','activity-and-event','work','work',NULL),('activity-and-event.meal','activity-and-event','meal','meal',NULL),
        ('visual',NULL,'visual','visual','multiple'),('visual.portrait','visual','portrait','portrait',NULL),('visual.landscape-orientation','visual','landscape-orientation','landscape-orientation',NULL),('visual.macro','visual','macro','macro',NULL),('visual.aerial','visual','aerial','aerial',NULL),('visual.night','visual','night','night',NULL),('visual.monochrome','visual','monochrome','monochrome',NULL),('visual.panorama','visual','panorama','panorama',NULL)
    ) AS template(node_key,parent_key,label,slug,root_cardinality) LOOP
        INSERT INTO carlina.taxonomy_stable_nodes (library_id,node_key,root_cardinality) VALUES (seed_library_id,node_record.node_key,node_record.root_cardinality);
    END LOOP;
    INSERT INTO carlina.taxonomy_version_nodes (taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality)
    SELECT seed_version, seed_library_id, child.node_id, parent.node_id, template.label, template.slug,
        COALESCE(child.root_cardinality, root.root_cardinality)
    FROM (VALUES
        ('media',NULL,'media','media'),('media.photograph','media','photograph','photograph'),('media.digital','media.photograph','digital','digital'),('media.film-scan','media.photograph','film-scan','film-scan'),('media.instant','media.photograph','instant','instant'),('media.artwork','media','artwork','artwork'),('media.painting','media.artwork','painting','painting'),('media.drawing','media.artwork','drawing','drawing'),('media.digital-art','media.artwork','digital-art','digital-art'),('media.illustration','media.artwork','illustration','illustration'),('media.print','media.artwork','print','print'),('media.sculpture','media.artwork','sculpture','sculpture'),('media.document','media','document','document'),('media.page','media.document','page','page'),('media.receipt','media.document','receipt','receipt'),('media.sign','media.document','sign','sign'),('media.slide','media.document','slide','slide'),('media.screenshot','media.document','screenshot','screenshot'),('media.generated-image','media','generated-image','generated-image'),
        ('subject',NULL,'subject','subject'),('subject.person','subject','person','person'),('subject.individual','subject.person','individual','individual'),('subject.group','subject.person','group','group'),('subject.animal','subject','animal','animal'),('subject.plant','subject','plant','plant'),('subject.food','subject','food','food'),('subject.object','subject','object','object'),('subject.vehicle','subject','vehicle','vehicle'),('subject.building','subject','building','building'),('subject.text','subject','text','text'),
        ('scene',NULL,'scene','scene'),('scene.setting','scene','setting','setting'),('scene.indoor','scene.setting','indoor','indoor'),('scene.outdoor','scene.setting','outdoor','outdoor'),('scene.mixed','scene.setting','mixed','mixed'),('scene.environment','scene','environment','environment'),('scene.nature','scene.environment','nature','nature'),('scene.urban','scene.environment','urban','urban'),('scene.landscape','scene','landscape','landscape'),('scene.waterscape','scene','waterscape','waterscape'),('scene.sky','scene','sky','sky'),('scene.season','scene','season','season'),('scene.spring','scene.season','spring','spring'),('scene.summer','scene.season','summer','summer'),('scene.autumn','scene.season','autumn','autumn'),('scene.winter','scene.season','winter','winter'),('scene.time-of-day','scene','time-of-day','time-of-day'),('scene.daytime','scene.time-of-day','daytime','daytime'),('scene.golden-hour','scene.time-of-day','golden-hour','golden-hour'),('scene.night','scene.time-of-day','night','night'),
        ('activity-and-event',NULL,'activity-and-event','activity-and-event'),('activity-and-event.travel','activity-and-event','travel','travel'),('activity-and-event.family','activity-and-event','family','family'),('activity-and-event.celebration','activity-and-event','celebration','celebration'),('activity-and-event.sport','activity-and-event','sport','sport'),('activity-and-event.performance','activity-and-event','performance','performance'),('activity-and-event.work','activity-and-event','work','work'),('activity-and-event.meal','activity-and-event','meal','meal'),
        ('visual',NULL,'visual','visual'),('visual.portrait','visual','portrait','portrait'),('visual.landscape-orientation','visual','landscape-orientation','landscape-orientation'),('visual.macro','visual','macro','macro'),('visual.aerial','visual','aerial','aerial'),('visual.night','visual','night','night'),('visual.monochrome','visual','monochrome','monochrome'),('visual.panorama','visual','panorama','panorama')
    ) AS template(node_key,parent_key,label,slug)
    JOIN carlina.taxonomy_stable_nodes child ON child.library_id = seed_library_id AND child.node_key = template.node_key
    LEFT JOIN carlina.taxonomy_stable_nodes parent ON parent.library_id = seed_library_id AND parent.node_key = template.parent_key
    JOIN carlina.taxonomy_stable_nodes root ON root.library_id = seed_library_id AND root.node_key = split_part(template.node_key,'.',1);
    INSERT INTO carlina.taxonomy_versions (taxonomy_version_id,library_id,generation,operation,command_sha256)
    VALUES (seed_version,seed_library_id,1,'seed','2825469564ae27840b9515476899728ebd9c03061337469ef9117b0dbef8f12d');
    INSERT INTO carlina.taxonomy_states (library_id,generation,active_taxonomy_version_id) VALUES (seed_library_id,1,seed_version);
END;
$$;

CREATE FUNCTION carlina.seed_taxonomy_after_library_insert()
RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.seed_library_taxonomy(NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER libraries_taxonomy_seed AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.seed_taxonomy_after_library_insert();
SELECT carlina.seed_library_taxonomy(library_id) FROM carlina.libraries;

CREATE TABLE carlina.user_tag_revisions (
    user_tag_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    taxonomy_version_id uuid NOT NULL,
    taxonomy_generation bigint NOT NULL,
    supersedes_revision_id uuid,
    restores_revision_id uuid,
    source text NOT NULL DEFAULT 'user',
    confidence numeric,
    salience numeric,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id),
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT user_tag_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT user_tag_revisions_revision_asset_fk FOREIGN KEY (revision_id, asset_id) REFERENCES carlina.asset_revisions (revision_id, asset_id),
    CONSTRAINT user_tag_revisions_revision_library_fk FOREIGN KEY (revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT user_tag_revisions_taxonomy_fk FOREIGN KEY (taxonomy_version_id, library_id) REFERENCES carlina.taxonomy_versions (taxonomy_version_id, library_id) ON DELETE CASCADE,
    CONSTRAINT user_tag_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT user_tag_revisions_operation_value CHECK (operation IN ('set', 'restore')),
    CONSTRAINT user_tag_revisions_source_value CHECK (source = 'user'),
    CONSTRAINT user_tag_revisions_user_weights_null CHECK (confidence IS NULL AND salience IS NULL),
    CONSTRAINT user_tag_revisions_request_format CHECK (request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128),
    CONSTRAINT user_tag_revisions_idempotency_format CHECK (idempotency_key = btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT user_tag_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT user_tag_revisions_identity_unique UNIQUE (user_tag_revision_id, asset_id, revision_id, library_id),
    CONSTRAINT user_tag_revisions_generation_unique UNIQUE (asset_id, revision_id, generation),
    CONSTRAINT user_tag_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, asset_id, revision_id, library_id) REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id),
    CONSTRAINT user_tag_revisions_restores_fk FOREIGN KEY (restores_revision_id, asset_id, revision_id, library_id) REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id)
);
CREATE UNIQUE INDEX user_tag_revisions_replay ON carlina.user_tag_revisions (asset_id, revision_id, created_by_user_id, idempotency_key);
CREATE INDEX user_tag_revisions_history ON carlina.user_tag_revisions (asset_id, revision_id, generation DESC, user_tag_revision_id DESC);

CREATE TABLE carlina.user_tag_revision_members (
    user_tag_revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL,
    node_id uuid NOT NULL,
    PRIMARY KEY (user_tag_revision_id, node_id),
    CONSTRAINT user_tag_revision_members_revision_fk FOREIGN KEY (user_tag_revision_id, asset_id, revision_id, library_id) REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT user_tag_revision_members_node_fk FOREIGN KEY (library_id, node_id) REFERENCES carlina.taxonomy_stable_nodes (library_id, node_id) ON DELETE CASCADE
);

CREATE TABLE carlina.user_tag_states (
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 0,
    head_user_tag_revision_id uuid,
    active_user_tag_revision_id uuid,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (asset_id, revision_id),
    CONSTRAINT user_tag_states_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT user_tag_states_revision_fk FOREIGN KEY (revision_id, asset_id) REFERENCES carlina.asset_revisions (revision_id, asset_id),
    CONSTRAINT user_tag_states_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT user_tag_states_head_fk FOREIGN KEY (head_user_tag_revision_id, asset_id, revision_id, library_id) REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id) ON DELETE CASCADE,
    CONSTRAINT user_tag_states_active_fk FOREIGN KEY (active_user_tag_revision_id, asset_id, revision_id, library_id) REFERENCES carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id) ON DELETE CASCADE,
    CONSTRAINT user_tag_states_shape CHECK ((generation = 0 AND head_user_tag_revision_id IS NULL AND active_user_tag_revision_id IS NULL) OR (generation > 0 AND head_user_tag_revision_id IS NOT NULL AND active_user_tag_revision_id = head_user_tag_revision_id))
);

CREATE FUNCTION carlina.reject_user_tag_immutable_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'user tag history is immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER user_tag_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.user_tag_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();
CREATE TRIGGER user_tag_revision_members_immutable BEFORE UPDATE OR DELETE ON carlina.user_tag_revision_members FOR EACH ROW EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();
CREATE TRIGGER user_tag_states_delete_guard BEFORE DELETE ON carlina.user_tag_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_user_tag_immutable_mutation();

CREATE FUNCTION carlina.reject_published_user_tag_member_insert()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.user_tag_revisions WHERE user_tag_revision_id = NEW.user_tag_revision_id) THEN
        RAISE EXCEPTION 'published user tag snapshot membership is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER user_tag_revision_members_published_immutable
BEFORE INSERT ON carlina.user_tag_revision_members
FOR EACH ROW EXECUTE FUNCTION carlina.reject_published_user_tag_member_insert();

CREATE FUNCTION carlina.validate_user_tag_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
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
           AND revision_id = NEW.revision_id
           AND library_id = NEW.library_id;
        IF restores_generation IS NULL OR restores_generation >= tag_generation
           OR restores_taxonomy_version IS DISTINCT FROM tag_version
           OR restores_taxonomy_generation IS DISTINCT FROM tag_taxonomy_generation THEN
            RAISE EXCEPTION 'user tag restore must target older same-revision history with its exact taxonomy version' USING ERRCODE = '23514';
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
CREATE CONSTRAINT TRIGGER user_tag_revision_members_complete AFTER INSERT ON carlina.user_tag_revision_members DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_user_tag_revision_snapshot();
CREATE CONSTRAINT TRIGGER user_tag_revisions_complete AFTER INSERT ON carlina.user_tag_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_user_tag_revision_snapshot();

CREATE FUNCTION carlina.validate_user_tag_revision_state_link()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE state_generation bigint;
DECLARE state_head uuid;
DECLARE state_active uuid;
BEGIN
    SELECT generation,head_user_tag_revision_id,active_user_tag_revision_id
      INTO state_generation,state_head,state_active
      FROM carlina.user_tag_states
     WHERE asset_id = NEW.asset_id AND revision_id = NEW.revision_id AND library_id = NEW.library_id;
    IF state_generation IS NULL OR state_generation <> NEW.generation
       OR state_head IS DISTINCT FROM NEW.user_tag_revision_id
       OR state_active IS DISTINCT FROM NEW.user_tag_revision_id THEN
        RAISE EXCEPTION 'published user tag revision must be the committed user tag state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER user_tag_revisions_state_link
AFTER INSERT ON carlina.user_tag_revisions DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_user_tag_revision_state_link();

CREATE FUNCTION carlina.validate_user_tag_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE head_generation bigint;
DECLARE head_supersedes uuid;
BEGIN
    IF NEW.head_user_tag_revision_id IS NOT NULL THEN
        SELECT generation,supersedes_revision_id INTO head_generation,head_supersedes FROM carlina.user_tag_revisions WHERE user_tag_revision_id = NEW.head_user_tag_revision_id AND asset_id = NEW.asset_id AND revision_id = NEW.revision_id AND library_id = NEW.library_id;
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
CREATE CONSTRAINT TRIGGER user_tag_states_valid AFTER INSERT OR UPDATE ON carlina.user_tag_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_user_tag_state();

COMMENT ON TABLE carlina.taxonomy_versions IS 'Complete immutable per-library taxonomy snapshots; stable node IDs never disappear from a later snapshot.';
COMMENT ON TABLE carlina.user_tag_revisions IS 'Append-only exact-current-revision user tag snapshots; no source path, raw metadata, or private evidence is retained here.';
