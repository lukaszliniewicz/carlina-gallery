-- Who hears of what the gallery has changed on the disk: Nextcloud, for a folder on this
-- server that it shows as well, and one address that an administrator has chosen. That
-- address is in the settings, and its row here has no folder.
CREATE TABLE carlina.change_listeners (
    listener_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid UNIQUE REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    connector_account_id uuid REFERENCES carlina.connector_accounts (connector_account_id) ON DELETE CASCADE,
    -- What the folder is called in that account.
    nextcloud_path text,
    secret_nonce bytea,
    secret_ciphertext bytea,
    worked_at timestamptz,
    -- Why it did not work the last time, and how often that was so since it last worked.
    problem text,
    failures integer NOT NULL DEFAULT 0,
    next_try_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (num_nonnulls(connector_account_id, nextcloud_path) = CASE WHEN source_binding_id IS NULL THEN 0 ELSE 2 END),
    CHECK (num_nonnulls(secret_nonce, secret_ciphertext) = CASE WHEN source_binding_id IS NULL THEN 2 ELSE 0 END)
);
CREATE UNIQUE INDEX change_listeners_one_address ON carlina.change_listeners ((TRUE)) WHERE source_binding_id IS NULL;

-- What each of them has not heard yet. Paths begin at the top of the folder that the
-- operator offers. A new file comes from nowhere, and one that is deleted for good goes there.
CREATE TABLE carlina.unheard_changes (
    change_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    listener_id uuid NOT NULL REFERENCES carlina.change_listeners (listener_id) ON DELETE CASCADE,
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    root_reference text NOT NULL,
    from_path text,
    to_path text,
    is_folder boolean NOT NULL,
    changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (num_nonnulls(from_path, to_path) > 0)
);
CREATE INDEX unheard_changes_by_listener ON carlina.unheard_changes (listener_id, change_id);
CREATE INDEX unheard_changes_by_source ON carlina.unheard_changes (source_binding_id);
