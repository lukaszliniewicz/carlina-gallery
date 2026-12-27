-- Schema 66 records the immutable future origin authority, while schema 16 is
-- still the live runtime selector.  Pin every durable remote identity that
-- names a Nextcloud origin before a later resolver can safely consume schema
-- 66.  Legacy URL fields remain only as an exact, checked projection for the
-- current code; this migration never guesses an origin from a host prefix.

CREATE TABLE carlina.nextcloud_origin_pin_witnesses (
    origin_revision_id uuid PRIMARY KEY REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id) ON DELETE RESTRICT,
    origin_id uuid NOT NULL,
    definition_digest character(64) NOT NULL,
    canonical_origin text NOT NULL,
    CONSTRAINT nextcloud_origin_pin_witnesses_revision_fk FOREIGN KEY
        (origin_revision_id, origin_id, definition_digest)
        REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id, origin_id, definition_digest)
        ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_pin_witnesses_definition_fk FOREIGN KEY
        (origin_id, canonical_origin)
        REFERENCES carlina.nextcloud_origin_definitions(origin_id, canonical_origin)
        ON DELETE RESTRICT
);

-- The revision table's composite identities do not expose its canonical origin
-- directly.  This witness binds the entire immutable revision projection and
-- is the foreign-key target used by legacy URL projections.  It intentionally
-- permits same-canonical public/private_lan successor definitions.
ALTER TABLE carlina.nextcloud_origin_pin_witnesses
    ADD CONSTRAINT nextcloud_origin_pin_witnesses_canonical_shape CHECK (carlina.nextcloud_origin_canonical_shape_v1(canonical_origin)),
    ADD CONSTRAINT nextcloud_origin_pin_witnesses_projection_unique
        UNIQUE (origin_revision_id, origin_id, definition_digest, canonical_origin),
    ADD CONSTRAINT nextcloud_origin_pin_witnesses_pin_projection_unique
        UNIQUE (origin_revision_id, canonical_origin);

INSERT INTO carlina.nextcloud_origin_pin_witnesses (origin_revision_id, origin_id, definition_digest, canonical_origin)
SELECT revision.origin_revision_id, revision.origin_id, revision.definition_digest, definition.canonical_origin
FROM carlina.nextcloud_origin_revisions AS revision
JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id = revision.origin_id
ORDER BY definition.canonical_origin;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM carlina.installation AS installation
        LEFT JOIN carlina.nextcloud_origin_pin_witnesses AS witness
          ON witness.origin_revision_id = installation.nextcloud_runtime_revision_id
         AND witness.canonical_origin = installation.nextcloud_runtime_origin
        WHERE installation.singleton
          AND installation.nextcloud_runtime_generation > 0
          AND witness.origin_revision_id IS NULL
    ) THEN
        RAISE EXCEPTION 'schema 16 selected Nextcloud revision cannot be pinned to schema 66'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

ALTER TABLE carlina.nextcloud_login_flows
    ADD COLUMN origin_revision_id uuid;
ALTER TABLE carlina.external_identities
    ADD COLUMN origin_revision_id uuid;
ALTER TABLE carlina.connector_accounts
    ADD COLUMN origin_revision_id uuid;
ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD COLUMN origin_revision_id uuid;

-- A legacy durable row names no revision, so it can be imported only when the
-- schema-16 singleton has one exact selected revision and every such row names
-- that same canonical origin.  Do not use any staged/current schema-66 lookup
-- to infer a replacement.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM carlina.installation AS installation
        WHERE installation.singleton
          AND installation.nextcloud_runtime_generation = 0
          AND (
              EXISTS (SELECT 1 FROM carlina.nextcloud_login_flows)
              OR EXISTS (SELECT 1 FROM carlina.external_identities WHERE provider='nextcloud')
              OR EXISTS (SELECT 1 FROM carlina.connector_accounts WHERE provider='nextcloud')
              OR EXISTS (SELECT 1 FROM carlina.nextcloud_credential_cleanups)
          )
    ) OR EXISTS (
        SELECT 1
        FROM carlina.installation AS installation
        WHERE installation.singleton AND installation.nextcloud_runtime_generation > 0
          AND (
              EXISTS (SELECT 1 FROM carlina.nextcloud_login_flows AS flow WHERE flow.expected_server_url <> installation.nextcloud_runtime_origin)
              OR EXISTS (SELECT 1 FROM carlina.external_identities AS identity_row WHERE identity_row.provider='nextcloud' AND identity_row.issuer <> installation.nextcloud_runtime_origin)
              OR EXISTS (SELECT 1 FROM carlina.connector_accounts AS account WHERE account.provider='nextcloud' AND account.server_url <> installation.nextcloud_runtime_origin)
              OR EXISTS (SELECT 1 FROM carlina.nextcloud_credential_cleanups AS cleanup WHERE cleanup.server_url <> installation.nextcloud_runtime_origin)
          )
    ) THEN
        RAISE EXCEPTION 'legacy Nextcloud durable authority cannot be pinned'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM carlina.connector_accounts AS account
        JOIN carlina.external_identities AS identity_row ON identity_row.identity_id = account.external_identity_id
        WHERE account.provider = 'nextcloud'
          AND (identity_row.provider <> 'nextcloud' OR identity_row.issuer <> account.server_url)
    ) THEN
        RAISE EXCEPTION 'legacy Nextcloud account and external identity disagree'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

UPDATE carlina.nextcloud_login_flows AS flow
SET origin_revision_id = installation.nextcloud_runtime_revision_id
FROM carlina.installation AS installation
WHERE installation.singleton AND installation.nextcloud_runtime_generation > 0
  AND flow.expected_server_url = installation.nextcloud_runtime_origin;

UPDATE carlina.external_identities AS identity_row
SET origin_revision_id = installation.nextcloud_runtime_revision_id
FROM carlina.installation AS installation
WHERE installation.singleton AND installation.nextcloud_runtime_generation > 0
  AND identity_row.provider = 'nextcloud' AND identity_row.issuer = installation.nextcloud_runtime_origin;

UPDATE carlina.connector_accounts AS account
SET origin_revision_id = installation.nextcloud_runtime_revision_id
FROM carlina.installation AS installation
WHERE installation.singleton AND installation.nextcloud_runtime_generation > 0
  AND account.provider = 'nextcloud' AND account.server_url = installation.nextcloud_runtime_origin;

UPDATE carlina.nextcloud_credential_cleanups AS cleanup
SET origin_revision_id = installation.nextcloud_runtime_revision_id
FROM carlina.installation AS installation
WHERE installation.singleton AND installation.nextcloud_runtime_generation > 0
  AND cleanup.server_url = installation.nextcloud_runtime_origin;

ALTER TABLE carlina.nextcloud_login_flows
    ALTER COLUMN origin_revision_id SET NOT NULL,
    ADD CONSTRAINT nextcloud_login_flows_origin_pin_fk FOREIGN KEY (origin_revision_id, expected_server_url)
        REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id, canonical_origin) ON DELETE RESTRICT;
ALTER TABLE carlina.nextcloud_credential_cleanups
    ALTER COLUMN origin_revision_id SET NOT NULL,
    ADD CONSTRAINT nextcloud_credential_cleanups_origin_pin_fk FOREIGN KEY (origin_revision_id, server_url)
        REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id, canonical_origin) ON DELETE RESTRICT;
ALTER TABLE carlina.external_identities
    ADD CONSTRAINT external_identities_nextcloud_origin_shape CHECK (
        (provider = 'nextcloud' AND origin_revision_id IS NOT NULL)
        OR (provider <> 'nextcloud' AND origin_revision_id IS NULL)
    ),
    ADD CONSTRAINT external_identities_identity_owner_origin_unique
        UNIQUE (identity_id, user_id, origin_revision_id),
    ADD CONSTRAINT external_identities_nextcloud_origin_pin_fk FOREIGN KEY (origin_revision_id, issuer)
        REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id, canonical_origin) ON DELETE RESTRICT;
ALTER TABLE carlina.connector_accounts
    ADD CONSTRAINT connector_accounts_nextcloud_origin_shape CHECK (
        (provider = 'nextcloud' AND origin_revision_id IS NOT NULL)
        OR (provider <> 'nextcloud' AND origin_revision_id IS NULL)
    ),
    ADD CONSTRAINT connector_accounts_nextcloud_origin_pin_fk FOREIGN KEY (origin_revision_id, server_url)
        REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id, canonical_origin) ON DELETE RESTRICT,
    ADD CONSTRAINT connector_accounts_external_identity_origin_owner_fk
        FOREIGN KEY (external_identity_id, user_id, origin_revision_id)
        REFERENCES carlina.external_identities(identity_id, user_id, origin_revision_id) ON DELETE RESTRICT;

-- Schema 5 keyed Nextcloud identity exclusively by canonical URL.  That would
-- strand a legitimate same-canonical public/private_lan successor.  Preserve
-- the exact old URL uniqueness for all other providers, but bind Nextcloud's
-- remote subject to the immutable origin revision instead.
ALTER TABLE carlina.external_identities
    DROP CONSTRAINT external_identities_provider_issuer_subject_key;
ALTER TABLE carlina.connector_accounts
    DROP CONSTRAINT connector_accounts_provider_server_url_external_subject_key;
CREATE UNIQUE INDEX external_identities_non_nextcloud_provider_issuer_subject_unique
    ON carlina.external_identities(provider, issuer, subject)
    WHERE provider <> 'nextcloud';
CREATE UNIQUE INDEX external_identities_nextcloud_origin_subject_unique
    ON carlina.external_identities(origin_revision_id, subject)
    WHERE provider = 'nextcloud';
CREATE UNIQUE INDEX connector_accounts_non_nextcloud_provider_server_subject_unique
    ON carlina.connector_accounts(provider, server_url, external_subject)
    WHERE provider <> 'nextcloud';
CREATE UNIQUE INDEX connector_accounts_nextcloud_origin_subject_unique
    ON carlina.connector_accounts(origin_revision_id, external_subject)
    WHERE provider = 'nextcloud';

CREATE FUNCTION carlina.reject_nextcloud_origin_pin_witness_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin pin witnesses are immutable' USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.reject_nextcloud_origin_pin_rewrite()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'nextcloud_login_flows' THEN
        IF OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
           OR OLD.expected_server_url IS DISTINCT FROM NEW.expected_server_url THEN
            RAISE EXCEPTION 'Nextcloud login flow origin pin is immutable' USING ERRCODE = '55000';
        END IF;
    ELSIF TG_TABLE_NAME = 'nextcloud_credential_cleanups' THEN
        IF OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
           OR OLD.server_url IS DISTINCT FROM NEW.server_url THEN
            RAISE EXCEPTION 'Nextcloud credential cleanup origin pin is immutable' USING ERRCODE = '55000';
        END IF;
    ELSIF TG_TABLE_NAME = 'external_identities' THEN
        IF OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
           OR OLD.provider IS DISTINCT FROM NEW.provider
           OR (OLD.origin_revision_id IS NOT NULL AND OLD.issuer IS DISTINCT FROM NEW.issuer) THEN
            RAISE EXCEPTION 'Nextcloud external identity origin pin is immutable' USING ERRCODE = '55000';
        END IF;
    ELSIF TG_TABLE_NAME = 'connector_accounts' THEN
        IF OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
           OR OLD.provider IS DISTINCT FROM NEW.provider
           OR (OLD.origin_revision_id IS NOT NULL AND OLD.server_url IS DISTINCT FROM NEW.server_url) THEN
            RAISE EXCEPTION 'Nextcloud connector account origin pin is immutable' USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER nextcloud_origin_pin_witnesses_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.nextcloud_origin_pin_witnesses
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_witness_mutation();
CREATE TRIGGER nextcloud_origin_pin_witnesses_reject_truncate
    BEFORE TRUNCATE ON carlina.nextcloud_origin_pin_witnesses
    FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_witness_mutation();
CREATE TRIGGER nextcloud_login_flows_reject_origin_pin_rewrite
    BEFORE UPDATE ON carlina.nextcloud_login_flows
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_rewrite();
CREATE TRIGGER external_identities_reject_origin_pin_rewrite
    BEFORE UPDATE ON carlina.external_identities
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_rewrite();
CREATE TRIGGER connector_accounts_reject_origin_pin_rewrite
    BEFORE UPDATE ON carlina.connector_accounts
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_rewrite();
CREATE TRIGGER nextcloud_credential_cleanups_reject_origin_pin_rewrite
    BEFORE UPDATE ON carlina.nextcloud_credential_cleanups
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_pin_rewrite();
COMMENT ON TABLE carlina.nextcloud_origin_pin_witnesses IS
    'Immutable schema-67 exact canonical-origin witnesses for durable Nextcloud pins; legacy URL columns are only checked projections.';
