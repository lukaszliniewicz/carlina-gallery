-- This is a dormant successor to schema 16's singleton runtime selection.  It
-- records a complete, immutable multi-origin authority, but schema 16 remains
-- the sole runtime authority until a later exact-pinning cutover.  In
-- particular, an imported bootstrap row is not evidence that Login Flow, OCS,
-- DAV, TLS, or network-policy validation ever ran.

CREATE FUNCTION carlina.nextcloud_origin_definition_digest_v1(
    canonical_origin text,
    network_policy text
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE
STRICT
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.nextcloud-origin-definition.v1' || E'\n' ||
        canonical_origin || E'\n' || network_policy,
        'UTF8'
    )), 'hex')::character(64);
$$;

CREATE FUNCTION carlina.nextcloud_origin_authority_digest_v1(snapshot_lines text)
RETURNS character(64)
LANGUAGE sql
IMMUTABLE
STRICT
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.nextcloud-origin-authority.v1' || E'\n' || snapshot_lines,
        'UTF8'
    )), 'hex')::character(64);
$$;

CREATE FUNCTION carlina.nextcloud_origin_canonical_shape_v1(value text)
RETURNS boolean
LANGUAGE plpgsql
IMMUTABLE
STRICT
AS $$
DECLARE
    port_text text;
    port_number bigint;
    literal text;
    host_text text;
    label text;
    parsed inet;
BEGIN
    IF value <> btrim(value) OR value <> lower(value) OR octet_length(value) NOT BETWEEN 9 AND 2048
       OR value ~ '[[:cntrl:][:space:]]'
       OR value !~ '^https://(localhost|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[0-9a-f:]+\])(:[1-9][0-9]{0,4})?$' THEN
        RETURN false;
    END IF;
    -- A terminal decimal port is unambiguous even for a bracketed IPv6 host:
    -- an address literal itself ends in ']'.
    port_text := substring(value from ':([0-9]+)$');
    IF port_text IS NOT NULL THEN
        port_number := port_text::bigint;
        IF port_number NOT BETWEEN 1 AND 65535 OR port_number = 443 THEN
            RETURN false;
        END IF;
    END IF;
    IF value LIKE 'https://[%' THEN
        literal := substring(value from '^https://\[([0-9a-f:]+)\](?::[0-9]+)?$');
        BEGIN
            parsed := literal::inet;
        EXCEPTION WHEN others THEN
            RETURN false;
        END;
        IF family(parsed) <> 6 OR host(parsed) <> literal THEN
            RETURN false;
        END IF;
    ELSE
        host_text := substring(value from '^https://([^/:]+)(?::[0-9]+)?$');
        IF host_text <> 'localhost' THEN
            IF octet_length(host_text) > 253 THEN
                RETURN false;
            END IF;
            FOREACH label IN ARRAY string_to_array(host_text, '.') LOOP
                IF octet_length(label) NOT BETWEEN 1 AND 63 THEN
                    RETURN false;
                END IF;
            END LOOP;
        END IF;
    END IF;
    RETURN true;
END;
$$;

-- The old setup authority predates explicit LAN policy and permits a narrow
-- loopback HTTP compatibility case.  This successor is HTTPS-only.  Reject
-- such a legacy installation rather than silently changing its runtime
-- behavior; migration rollback leaves schema 16 authoritative and intact.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM carlina.nextcloud_allowed_origins
        WHERE NOT carlina.nextcloud_origin_canonical_shape_v1(origin)
    ) THEN
        RAISE EXCEPTION 'legacy Nextcloud origin cannot be imported into HTTPS origin authority'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM carlina.installation AS installation
        LEFT JOIN carlina.nextcloud_runtime_revisions AS revision
          ON revision.revision_id = installation.nextcloud_runtime_revision_id
        LEFT JOIN carlina.nextcloud_allowed_origins AS allowed
          ON allowed.origin = installation.nextcloud_runtime_origin
        WHERE installation.singleton
          AND (
              (installation.nextcloud_runtime_generation = 0
                AND (installation.nextcloud_runtime_revision_id IS NOT NULL
                  OR installation.nextcloud_runtime_origin IS NOT NULL))
              OR
              (installation.nextcloud_runtime_generation > 0
                AND (revision.revision_id IS NULL OR allowed.origin IS NULL
                  OR revision.generation <> installation.nextcloud_runtime_generation
                  OR revision.origin <> installation.nextcloud_runtime_origin))
          )
    ) THEN
        RAISE EXCEPTION 'legacy Nextcloud runtime pointer cannot be imported'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE TABLE carlina.nextcloud_origin_definitions (
    origin_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    definition_version smallint NOT NULL DEFAULT 1,
    canonical_origin text NOT NULL,
    network_policy text NOT NULL,
    definition_digest character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_definitions_version CHECK (definition_version = 1),
    CONSTRAINT nextcloud_origin_definitions_origin_shape CHECK (carlina.nextcloud_origin_canonical_shape_v1(canonical_origin)),
    CONSTRAINT nextcloud_origin_definitions_network_policy CHECK (network_policy IN ('public', 'private_lan')),
    CONSTRAINT nextcloud_origin_definitions_digest CHECK (definition_digest = carlina.nextcloud_origin_definition_digest_v1(canonical_origin, network_policy)),
    UNIQUE (canonical_origin, network_policy),
    UNIQUE (canonical_origin, definition_digest),
    UNIQUE (origin_id, canonical_origin),
    UNIQUE (origin_id, definition_digest)
);

CREATE TABLE carlina.nextcloud_origin_revisions (
    origin_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    revision_generation bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    origin_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_definitions(origin_id) ON DELETE RESTRICT,
    definition_digest character(64) NOT NULL,
    predecessor_origin_revision_id uuid REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id) ON DELETE RESTRICT,
    provenance text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_revisions_generation_positive CHECK (revision_generation > 0),
    CONSTRAINT nextcloud_origin_revisions_provenance CHECK (provenance IN ('migration', 'administrator')),
    CONSTRAINT nextcloud_origin_revisions_migration_root CHECK (provenance = 'administrator' OR predecessor_origin_revision_id IS NULL),
    CONSTRAINT nextcloud_origin_revisions_no_self_predecessor CHECK (predecessor_origin_revision_id IS NULL OR predecessor_origin_revision_id <> origin_revision_id),
    CONSTRAINT nextcloud_origin_revisions_definition_fk FOREIGN KEY (origin_id, definition_digest)
        REFERENCES carlina.nextcloud_origin_definitions(origin_id, definition_digest) ON DELETE RESTRICT,
    UNIQUE (origin_revision_id, origin_id, definition_digest),
    UNIQUE (origin_revision_id, origin_id)
);

CREATE TABLE carlina.nextcloud_origin_validation_facts (
    validation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    origin_revision_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id) ON DELETE RESTRICT,
    validation_kind text NOT NULL,
    validation_state text NOT NULL,
    proof_digest character(64),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_validation_facts_kind CHECK (validation_kind IN ('login_flow_ocs_dav')),
    CONSTRAINT nextcloud_origin_validation_facts_state CHECK (validation_state IN ('succeeded', 'failed')),
    CONSTRAINT nextcloud_origin_validation_facts_proof CHECK (
        (validation_state = 'succeeded' AND proof_digest ~ '^[0-9a-f]{64}$')
        OR (validation_state = 'failed' AND proof_digest IS NULL)
    ),
    UNIQUE (validation_id, origin_revision_id, validation_state)
);

CREATE TABLE carlina.nextcloud_origin_lifecycle_revisions (
    lifecycle_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    lifecycle_generation bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    origin_revision_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id) ON DELETE RESTRICT,
    origin_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_definitions(origin_id) ON DELETE RESTRICT,
    state text NOT NULL,
    validation_state text NOT NULL,
    validation_fact_id bigint,
    validation_fact_state text,
    predecessor_lifecycle_revision_id uuid REFERENCES carlina.nextcloud_origin_lifecycle_revisions(lifecycle_revision_id) ON DELETE RESTRICT,
    provenance text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_generation_positive CHECK (lifecycle_generation > 0),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_state CHECK (state IN ('staged', 'active', 'paused', 'retired')),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_validation CHECK (validation_state IN ('unvalidated_bootstrap', 'unvalidated', 'validation_failed', 'validated')),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_provenance CHECK (provenance IN ('migration', 'administrator')),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_fact_pair CHECK ((validation_fact_id IS NULL) = (validation_fact_state IS NULL)),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_shape CHECK (
        (provenance='migration' AND validation_state='unvalidated_bootstrap'
         AND validation_fact_id IS NULL AND state IN ('staged','active') AND predecessor_lifecycle_revision_id IS NULL)
        OR (provenance='administrator' AND validation_state='unvalidated'
            AND validation_fact_id IS NULL AND state IN ('staged','paused','retired')
            AND (predecessor_lifecycle_revision_id IS NOT NULL OR state='staged'))
        OR (provenance='administrator' AND validation_state='validation_failed'
            AND validation_fact_id IS NOT NULL AND validation_fact_state='failed' AND state IN ('staged','paused','retired')
            AND predecessor_lifecycle_revision_id IS NOT NULL)
        OR (provenance='administrator' AND validation_state='validated'
            AND validation_fact_id IS NOT NULL AND validation_fact_state='succeeded'
            AND predecessor_lifecycle_revision_id IS NOT NULL)
    ),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_no_self_predecessor CHECK (predecessor_lifecycle_revision_id IS NULL OR predecessor_lifecycle_revision_id <> lifecycle_revision_id),
    CONSTRAINT nextcloud_origin_lifecycle_revisions_origin_fk FOREIGN KEY (origin_revision_id, origin_id)
        REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id, origin_id) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_lifecycle_revisions_validation_fk FOREIGN KEY (validation_fact_id, origin_revision_id, validation_fact_state)
        REFERENCES carlina.nextcloud_origin_validation_facts(validation_id, origin_revision_id, validation_state) ON DELETE RESTRICT,
    UNIQUE (lifecycle_revision_id, lifecycle_generation, origin_id, state)
);

CREATE TABLE carlina.nextcloud_origin_lifecycle_heads (
    canonical_origin text PRIMARY KEY,
    origin_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_definitions(origin_id) ON DELETE RESTRICT,
    lifecycle_revision_id uuid NOT NULL,
    lifecycle_generation bigint NOT NULL,
    state text NOT NULL,
    CONSTRAINT nextcloud_origin_lifecycle_heads_shape CHECK (state IN ('staged', 'active', 'paused', 'retired')),
    CONSTRAINT nextcloud_origin_lifecycle_heads_origin_fk FOREIGN KEY (origin_id, canonical_origin)
        REFERENCES carlina.nextcloud_origin_definitions(origin_id, canonical_origin) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_lifecycle_heads_revision_fk FOREIGN KEY
        (lifecycle_revision_id, lifecycle_generation, origin_id, state)
        REFERENCES carlina.nextcloud_origin_lifecycle_revisions(
            lifecycle_revision_id, lifecycle_generation, origin_id, state
        ) ON DELETE RESTRICT
);

CREATE TABLE carlina.nextcloud_origin_authority_generations (
    authority_generation bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    authority_generation_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    predecessor_authority_generation bigint REFERENCES carlina.nextcloud_origin_authority_generations(authority_generation) ON DELETE RESTRICT,
    authority_digest character(64) NOT NULL,
    provenance text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_origin_authority_generations_positive CHECK (authority_generation > 0),
    CONSTRAINT nextcloud_origin_authority_generations_provenance CHECK (provenance IN ('migration', 'administrator')),
    CONSTRAINT nextcloud_origin_authority_generations_root CHECK (
        (provenance = 'migration' AND predecessor_authority_generation IS NULL)
        OR (provenance = 'administrator' AND predecessor_authority_generation IS NOT NULL)
    ),
    CONSTRAINT nextcloud_origin_authority_generations_no_self_predecessor CHECK (predecessor_authority_generation IS NULL OR predecessor_authority_generation <> authority_generation),
    CONSTRAINT nextcloud_origin_authority_generations_digest CHECK (authority_digest ~ '^[0-9a-f]{64}$'),
    UNIQUE (authority_generation, authority_generation_id, authority_digest)
);

CREATE TABLE carlina.nextcloud_origin_authority_memberships (
    authority_generation bigint NOT NULL REFERENCES carlina.nextcloud_origin_authority_generations(authority_generation) ON DELETE RESTRICT,
    origin_id uuid NOT NULL REFERENCES carlina.nextcloud_origin_definitions(origin_id) ON DELETE RESTRICT,
    canonical_origin text NOT NULL,
    lifecycle_revision_id uuid NOT NULL,
    lifecycle_generation bigint NOT NULL,
    state text NOT NULL,
    PRIMARY KEY (authority_generation, origin_id),
    CONSTRAINT nextcloud_origin_authority_memberships_state CHECK (state IN ('staged', 'active', 'paused', 'retired')),
    CONSTRAINT nextcloud_origin_authority_memberships_origin_fk FOREIGN KEY (origin_id, canonical_origin)
        REFERENCES carlina.nextcloud_origin_definitions(origin_id, canonical_origin) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_authority_memberships_lifecycle_fk FOREIGN KEY
        (lifecycle_revision_id, lifecycle_generation, origin_id, state)
        REFERENCES carlina.nextcloud_origin_lifecycle_revisions(
            lifecycle_revision_id, lifecycle_generation, origin_id, state
        ) ON DELETE RESTRICT,
    UNIQUE (authority_generation, canonical_origin)
);

CREATE TABLE carlina.nextcloud_origin_authority_head (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    authority_generation bigint NOT NULL,
    authority_generation_id uuid NOT NULL,
    authority_digest character(64) NOT NULL,
    CONSTRAINT nextcloud_origin_authority_head_generation_fk FOREIGN KEY
        (authority_generation, authority_generation_id, authority_digest)
        REFERENCES carlina.nextcloud_origin_authority_generations(
            authority_generation, authority_generation_id, authority_digest
        ) ON DELETE RESTRICT
);

-- Import one exact root revision per legacy allowed origin.  A currently
-- selected legacy runtime revision has a provable one-to-one mapping and keeps
-- its UUID.  Other legacy runtime history remains historical schema-16 data;
-- it is deliberately not misrepresented as this authority's successor chain.
INSERT INTO carlina.nextcloud_origin_definitions (
    canonical_origin, network_policy, definition_digest
)
SELECT allowed.origin, 'public',
       carlina.nextcloud_origin_definition_digest_v1(allowed.origin, 'public')
FROM carlina.nextcloud_allowed_origins AS allowed
ORDER BY allowed.ordinal;

INSERT INTO carlina.nextcloud_origin_revisions (
    origin_revision_id, origin_id, definition_digest, provenance
)
SELECT CASE
           WHEN installation.nextcloud_runtime_generation > 0
            AND installation.nextcloud_runtime_origin = definition.canonical_origin
           THEN installation.nextcloud_runtime_revision_id
           ELSE gen_random_uuid()
       END,
       definition.origin_id,
       definition.definition_digest,
       'migration'
FROM carlina.nextcloud_origin_definitions AS definition
CROSS JOIN carlina.installation AS installation
WHERE installation.singleton
ORDER BY definition.canonical_origin;

INSERT INTO carlina.nextcloud_origin_lifecycle_revisions (
    origin_revision_id, origin_id, state, validation_state, provenance
)
SELECT revision.origin_revision_id, revision.origin_id,
       CASE WHEN installation.nextcloud_runtime_generation > 0
                 AND installation.nextcloud_runtime_origin = definition.canonical_origin
            THEN 'active' ELSE 'staged' END,
       'unvalidated_bootstrap',
       'migration'
FROM carlina.nextcloud_origin_revisions AS revision
JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id = revision.origin_id
CROSS JOIN carlina.installation AS installation
WHERE installation.singleton
ORDER BY definition.canonical_origin;

INSERT INTO carlina.nextcloud_origin_lifecycle_heads (
    canonical_origin, origin_id, lifecycle_revision_id, lifecycle_generation, state
)
SELECT definition.canonical_origin, revision.origin_id, lifecycle.lifecycle_revision_id, lifecycle.lifecycle_generation, lifecycle.state
FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
JOIN carlina.nextcloud_origin_revisions AS revision ON revision.origin_revision_id = lifecycle.origin_revision_id
JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id;

INSERT INTO carlina.nextcloud_origin_authority_generations (
    authority_digest, provenance
)
SELECT carlina.nextcloud_origin_authority_digest_v1(
    COALESCE((
        SELECT string_agg(
            definition.canonical_origin || E'\n' || lifecycle.lifecycle_revision_id::text || E'\n' || lifecycle.state,
            E'\n' ORDER BY definition.canonical_origin
        )
        FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle
        JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id = lifecycle.origin_id
    ), '')
), 'migration';

INSERT INTO carlina.nextcloud_origin_authority_memberships (
    authority_generation, origin_id, canonical_origin, lifecycle_revision_id, lifecycle_generation, state
)
SELECT generation.authority_generation, lifecycle.origin_id, lifecycle.canonical_origin, lifecycle.lifecycle_revision_id,
       lifecycle.lifecycle_generation, lifecycle.state
FROM carlina.nextcloud_origin_authority_generations AS generation
CROSS JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle
WHERE generation.authority_generation = 1;

INSERT INTO carlina.nextcloud_origin_authority_head (
    singleton, authority_generation, authority_generation_id, authority_digest
)
SELECT true, authority_generation, authority_generation_id, authority_digest
FROM carlina.nextcloud_origin_authority_generations
WHERE authority_generation = 1;

CREATE FUNCTION carlina.reject_nextcloud_origin_definition_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin definitions are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_revision_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin revisions are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_validation_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin validation facts are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_lifecycle_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin lifecycle revisions are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_head_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin heads require a guarded validated command' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_authority_generation_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin authority generations are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_authority_head_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin authority head requires a guarded validated command' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER nextcloud_origin_definitions_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_definitions FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_definition_mutation();
CREATE TRIGGER nextcloud_origin_definitions_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_definitions FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_definition_mutation();
CREATE TRIGGER nextcloud_origin_revisions_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_revision_mutation();
CREATE TRIGGER nextcloud_origin_revisions_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_revisions FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_revision_mutation();
CREATE TRIGGER nextcloud_origin_validation_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_validation_facts FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_validation_mutation();
CREATE TRIGGER nextcloud_origin_validation_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_validation_facts FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_validation_mutation();
CREATE TRIGGER nextcloud_origin_lifecycle_revisions_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_lifecycle_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_lifecycle_mutation();
CREATE TRIGGER nextcloud_origin_lifecycle_revisions_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_lifecycle_revisions FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_lifecycle_mutation();
CREATE TRIGGER nextcloud_origin_lifecycle_heads_reject_mutation BEFORE INSERT OR UPDATE OR DELETE ON carlina.nextcloud_origin_lifecycle_heads FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_lifecycle_heads_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_lifecycle_heads FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_generations_reject_mutation BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_authority_generations FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_authority_generation_mutation();
CREATE TRIGGER nextcloud_origin_authority_generations_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_authority_generations FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_authority_generation_mutation();
CREATE TRIGGER nextcloud_origin_authority_memberships_reject_mutation BEFORE INSERT OR UPDATE OR DELETE ON carlina.nextcloud_origin_authority_memberships FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_memberships_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_authority_memberships FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_head_reject_mutation BEFORE INSERT OR UPDATE OR DELETE ON carlina.nextcloud_origin_authority_head FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_authority_head_mutation();
CREATE TRIGGER nextcloud_origin_authority_head_reject_truncate BEFORE TRUNCATE ON carlina.nextcloud_origin_authority_head FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_authority_head_mutation();

COMMENT ON TABLE carlina.nextcloud_origin_definitions IS
    'Immutable canonical HTTPS Nextcloud origins with an explicit future network policy; no dial-time enforcement is implied here.';
COMMENT ON TABLE carlina.nextcloud_origin_validation_facts IS
    'Append-only closed Login Flow plus OCS/DAV validation outcomes. Bootstrap imports create no validation fact.';
COMMENT ON TABLE carlina.nextcloud_origin_lifecycle_revisions IS
    'Append-only origin lifecycle. unvalidated_bootstrap is migration provenance, not a successful remote validation.';
COMMENT ON TABLE carlina.nextcloud_origin_authority_head IS
    'Dormant installation-wide multi-origin authority head. Schema-16 remains the only runtime authority until a later exact cutover.';
