-- The gallery also changes folders and moves photos in Nextcloud, for the person whose
-- account it is. Nextcloud itself says what that person may do there, so nobody has to
-- allow it here first.
ALTER TABLE carlina.source_bindings DROP CONSTRAINT source_bindings_may_change;
UPDATE carlina.source_bindings SET may_change = true WHERE kind = 'nextcloud_dav' AND state = 'active';

-- All sources about the same files as one: they have the same folder of the operator, or
-- are in the same account of Nextcloud. Paths begin at the top of that for all of them.
CREATE FUNCTION carlina.same_files(source uuid) RETURNS SETOF uuid LANGUAGE sql STABLE AS $$
    SELECT other.source_binding_id
    FROM carlina.source_bindings AS mine
    JOIN carlina.source_bindings AS other ON other.kind = mine.kind
    LEFT JOIN carlina.source_grants AS my_grant ON my_grant.source_grant_id = mine.nextcloud_source_grant_id
    LEFT JOIN carlina.source_grants AS its_grant ON its_grant.source_grant_id = other.nextcloud_source_grant_id
    WHERE mine.source_binding_id = source AND CASE mine.kind
        WHEN 'nextcloud_dav' THEN its_grant.connector_account_id = my_grant.connector_account_id
        ELSE other.root_reference = mine.root_reference END
$$;

CREATE OR REPLACE FUNCTION carlina.is_moving(source uuid, place text, since timestamptz DEFAULT 'infinity') RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.file_moves AS move
        CROSS JOIN unnest(move.from_paths || move.via_paths || move.to_paths) AS moved (path)
        WHERE move.source_binding_id IN (SELECT carlina.same_files(source)) AND (move.done_at IS NULL OR move.done_at >= since) AND moved.path <> ''
          AND (place = moved.path OR move.kind <> 'files' AND starts_with(place, moved.path || '/')))
$$;

-- A photo that goes to the trash of Nextcloud alone has a request of its own there, see
-- nextcloud_mutation_targets. One that goes with its folder, or comes back out of such a
-- folder, has a place in the trash like a file on this server.
ALTER TABLE carlina.source_objects
    DROP CONSTRAINT source_objects_trash_path,
    DROP CONSTRAINT source_objects_moving_to,
    ADD CONSTRAINT source_objects_trash_path CHECK (trash_path IS NULL OR mutation_state IN ('trashed', 'restore_pending')),
    ADD CONSTRAINT source_objects_moving_to CHECK (moving_to IS NULL OR mutation_state IN ('trash_pending', 'restore_pending'));

DROP TRIGGER source_objects_nextcloud_mutation_transition ON carlina.source_objects;
CREATE TRIGGER source_objects_nextcloud_mutation_transition
BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects FOR EACH ROW
WHEN (new.source_grant_id IS NOT NULL AND COALESCE(old.trash_path, old.moving_to, new.moving_to) IS NULL
    AND NOT (old.mutation_state = 'trashed' AND new.mutation_state = 'active'))
EXECUTE FUNCTION carlina.validate_nextcloud_mutation_object_transition();
DROP TRIGGER source_objects_local_transition ON carlina.source_objects;
CREATE TRIGGER source_objects_local_transition
BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects FOR EACH ROW
WHEN ((new.source_grant_id IS NULL OR COALESCE(old.trash_path, old.moving_to, new.moving_to) IS NOT NULL)
    AND NOT (old.mutation_state = 'trashed' AND new.mutation_state = 'active'))
EXECUTE FUNCTION carlina.validate_local_file_transition();

-- What is in the trash of Nextcloud goes for good only there. This check has no other
-- change than that.
DO $$
BEGIN
    EXECUTE replace(pg_get_functiondef('carlina.check_purge_of_file'::regproc), 'source.may_change', 'source.may_change AND source.kind = ''local_readonly''');
END;
$$;

-- Nextcloud has reasons of its own why something stays where it is.
ALTER TABLE carlina.asset_lifecycle_events
    DROP CONSTRAINT asset_lifecycle_events_failure_code,
    ADD CONSTRAINT asset_lifecycle_events_failure_code CHECK (failure_code IN (
        'source.authority_lost', 'source.execution_failed', 'source.cancelled',
        'source.refused', 'source.busy', 'source.no_trash', 'source.outcome_unknown',
        'source.changed', 'source.away', 'source.read_only', 'source.not_permitted', 'source.disk_full', 'source.drive_unsuitable',
        'source.locked', 'source.no_room', 'source.unreachable', 'source.password_refused'));
