-- An account of Nextcloud that one person has disconnected can belong to somebody else by
-- now. It has another row then, but the files are the same. So a move that has no answer yet
-- also counts for that person, and their scans find out what has become of it.
CREATE OR REPLACE FUNCTION carlina.same_files(source uuid) RETURNS SETOF uuid LANGUAGE sql STABLE AS $$
    SELECT other.source_binding_id
    FROM carlina.source_bindings AS mine
    JOIN carlina.source_bindings AS other ON other.kind = mine.kind
    LEFT JOIN carlina.source_grants AS my_grant ON my_grant.source_grant_id = mine.nextcloud_source_grant_id
    LEFT JOIN carlina.connector_accounts AS my_account ON my_account.connector_account_id = my_grant.connector_account_id
    LEFT JOIN carlina.source_grants AS its_grant ON its_grant.source_grant_id = other.nextcloud_source_grant_id
    LEFT JOIN carlina.connector_accounts AS its_account ON its_account.connector_account_id = its_grant.connector_account_id
    WHERE mine.source_binding_id = source AND CASE mine.kind
        WHEN 'nextcloud_dav' THEN (its_account.provider, its_account.server_url, its_account.external_subject)
            = (my_account.provider, my_account.server_url, my_account.external_subject)
        ELSE other.root_reference = mine.root_reference END
$$;
