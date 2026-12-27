-- Nextcloud's active server is database authority, not a process-environment
-- value. The protected setup document seeds the immutable allowed-origin set;
-- an active selection is one immutable revision behind the installation
-- pointer. Browser-managed successor selection can be added without changing
-- this authority model.

CREATE TABLE carlina.nextcloud_allowed_origins (
    origin text PRIMARY KEY,
    ordinal smallint NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_allowed_origins_ordinal_bounds CHECK (ordinal BETWEEN 1 AND 64),
    CONSTRAINT nextcloud_allowed_origins_text_shape CHECK (
        origin = btrim(origin)
        AND octet_length(origin) BETWEEN 8 AND 2048
        AND origin !~ '[[:cntrl:]]'
    )
);

CREATE TABLE carlina.nextcloud_runtime_revisions (
    revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    generation bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    origin text NOT NULL REFERENCES carlina.nextcloud_allowed_origins (origin) ON DELETE RESTRICT,
    supersedes_revision_id uuid REFERENCES carlina.nextcloud_runtime_revisions (revision_id) ON DELETE RESTRICT,
    created_by uuid REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT nextcloud_runtime_revisions_generation_positive CHECK (generation > 0),
    UNIQUE (revision_id, generation, origin)
);

ALTER TABLE carlina.installation
    ADD COLUMN nextcloud_authority_initialized boolean NOT NULL DEFAULT false,
    ADD COLUMN nextcloud_runtime_revision_id uuid,
    ADD COLUMN nextcloud_runtime_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN nextcloud_runtime_origin text,
    ADD CONSTRAINT installation_nextcloud_runtime_shape CHECK (
        (NOT nextcloud_authority_initialized
            AND nextcloud_runtime_revision_id IS NULL
            AND nextcloud_runtime_generation = 0
            AND nextcloud_runtime_origin IS NULL)
        OR
        (nextcloud_authority_initialized
            AND nextcloud_runtime_revision_id IS NULL
            AND nextcloud_runtime_generation = 0
            AND nextcloud_runtime_origin IS NULL)
        OR
        (nextcloud_authority_initialized
            AND nextcloud_runtime_revision_id IS NOT NULL
            AND nextcloud_runtime_generation > 0
            AND nextcloud_runtime_origin IS NOT NULL)
    ),
    ADD CONSTRAINT installation_nextcloud_runtime_revision_fk
        FOREIGN KEY (
            nextcloud_runtime_revision_id,
            nextcloud_runtime_generation,
            nextcloud_runtime_origin
        ) REFERENCES carlina.nextcloud_runtime_revisions (
            revision_id,
            generation,
            origin
        ) ON DELETE RESTRICT;

CREATE INDEX nextcloud_runtime_revisions_created
    ON carlina.nextcloud_runtime_revisions (generation DESC, revision_id DESC);

CREATE FUNCTION carlina.reject_nextcloud_allowed_origin_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud allowed origins are immutable' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER nextcloud_allowed_origins_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.nextcloud_allowed_origins
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_allowed_origin_mutation();

CREATE FUNCTION carlina.reject_nextcloud_runtime_revision_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud runtime revisions are immutable' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER nextcloud_runtime_revisions_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.nextcloud_runtime_revisions
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_runtime_revision_mutation();

COMMENT ON TABLE carlina.nextcloud_allowed_origins IS
    'Immutable setup-seeded Nextcloud origins eligible for database runtime selection';
COMMENT ON TABLE carlina.nextcloud_runtime_revisions IS
    'Immutable versioned active Nextcloud origin selections';
