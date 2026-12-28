-- Files keep their names, also those with a space at an end, a tab or a
-- backslash. The checks refused them, and with them the whole folder.
ALTER TABLE carlina.source_objects
    DROP CONSTRAINT source_objects_external_id_format,
    ADD CONSTRAINT source_objects_external_id_format CHECK (length(external_id) BETWEEN 1 AND 1024),
    DROP CONSTRAINT source_objects_path_format,
    ADD CONSTRAINT source_objects_path_format CHECK (length(path) BETWEEN 1 AND 4096 AND path LIKE '/%'),
    DROP CONSTRAINT source_objects_name_format,
    ADD CONSTRAINT source_objects_name_format CHECK (length(name) BETWEEN 1 AND 1024);
ALTER TABLE carlina.source_selection_decisions
    DROP CONSTRAINT source_selection_decisions_normalized_path_format,
    ADD CONSTRAINT source_selection_decisions_normalized_path_format CHECK (
        octet_length(normalized_path) BETWEEN 1 AND 4096
        AND normalized_path LIKE '/%'
        AND normalized_path !~ '//'
        AND normalized_path !~ E'(^|/)(\\.{1,2})(/|$)'
    );
ALTER TABLE carlina.source_grants
    DROP CONSTRAINT source_grants_root_path_format,
    ADD CONSTRAINT source_grants_root_path_format CHECK (length(root_path) BETWEEN 1 AND 2048 AND root_path LIKE '/%');
ALTER TABLE carlina.source_bindings
    DROP CONSTRAINT source_bindings_root_reference_format,
    ADD CONSTRAINT source_bindings_root_reference_format CHECK (length(root_reference) BETWEEN 1 AND 4096);
ALTER TABLE carlina.source_materializations
    DROP CONSTRAINT source_materializations_source_name,
    ADD CONSTRAINT source_materializations_source_name CHECK (length(source_name) BETWEEN 1 AND 1024);
ALTER TABLE carlina.asset_revisions
    DROP CONSTRAINT asset_revisions_filename_format,
    ADD CONSTRAINT asset_revisions_filename_format CHECK (length(source_filename) BETWEEN 1 AND 1024);
ALTER TABLE carlina.nextcloud_mutation_targets
    DROP CONSTRAINT nextcloud_mutation_targets_private_path,
    ADD CONSTRAINT nextcloud_mutation_targets_private_path CHECK (length(source_path) BETWEEN 1 AND 4096 AND source_path LIKE '/%'),
    DROP CONSTRAINT nextcloud_mutation_targets_name,
    ADD CONSTRAINT nextcloud_mutation_targets_name CHECK (length(source_name) BETWEEN 1 AND 1024);
ALTER TABLE carlina.nextcloud_mutation_remote_evidence
    DROP CONSTRAINT nextcloud_mutation_remote_evidence_href,
    ADD CONSTRAINT nextcloud_mutation_remote_evidence_href CHECK (length(private_href) BETWEEN 1 AND 8192 AND private_href LIKE '/%'),
    DROP CONSTRAINT nextcloud_mutation_remote_evidence_path,
    ADD CONSTRAINT nextcloud_mutation_remote_evidence_path CHECK (length(observed_path) BETWEEN 1 AND 4096 AND observed_path LIKE '/%'),
    DROP CONSTRAINT nextcloud_mutation_remote_evidence_name,
    ADD CONSTRAINT nextcloud_mutation_remote_evidence_name CHECK (length(observed_name) BETWEEN 1 AND 1024);
