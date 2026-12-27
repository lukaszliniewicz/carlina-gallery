-- A photo is not moved to the trash of Nextcloud while Nextcloud has none, because
-- the file would be deleted for good. The person learns that this was the reason.
ALTER TABLE carlina.asset_lifecycle_events
    DROP CONSTRAINT asset_lifecycle_events_failure_code,
    ADD CONSTRAINT asset_lifecycle_events_failure_code CHECK (
        failure_code IS NULL OR failure_code IN (
            'source.authority_lost', 'source.execution_failed', 'source.cancelled',
            'source.refused', 'source.busy', 'source.no_trash', 'source.outcome_unknown'
        )
    );
