-- Somebody else can connect a Nextcloud account that was disconnected. The old row
-- stays with the person who had it, because their folders and history hang on it.
ALTER TABLE carlina.connector_accounts
    DROP CONSTRAINT connector_accounts_provider_server_url_external_subject_key,
    ADD UNIQUE (provider, server_url, external_subject, user_id);
CREATE UNIQUE INDEX connector_accounts_one_user
    ON carlina.connector_accounts (provider, server_url, external_subject) WHERE state <> 'revoked';

ALTER TABLE carlina.external_identities
    DROP CONSTRAINT external_identities_provider_issuer_subject_key,
    ADD UNIQUE (provider, issuer, subject, user_id);
CREATE UNIQUE INDEX external_identities_one_user
    ON carlina.external_identities (provider, issuer, subject) WHERE state = 'linked';
