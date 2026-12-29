-- A folder of this server that was removed from a library comes back with its photos
-- when somebody adds it again. It is theirs from then on: whoever had it before may
-- have left the library, and then nobody would see it, and no scan would read it.
CREATE OR REPLACE FUNCTION carlina.reject_source_binding_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    converted boolean;
    added_again boolean;
BEGIN
    IF ROW(NEW.created_by, NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind,
        NEW.library_id, NEW.nextcloud_source_grant_id)
        IS NOT DISTINCT FROM
        ROW(OLD.created_by, OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind,
        OLD.library_id, OLD.nextcloud_source_grant_id) THEN
        RETURN NEW;
    END IF;
    added_again := OLD.state = 'revoked' AND NEW.state = 'active' AND OLD.kind = 'local_readonly'
        AND ROW(NEW.provenance, NEW.root_reference, NEW.local_root_path, NEW.kind,
            NEW.library_id, NEW.nextcloud_source_grant_id)
            IS NOT DISTINCT FROM
            ROW(OLD.provenance, OLD.root_reference, OLD.local_root_path, OLD.kind,
            OLD.library_id, OLD.nextcloud_source_grant_id);
    IF added_again THEN
        RETURN NEW;
    END IF;
    converted := OLD.kind = 'nextcloud_dav' AND NEW.kind = 'local_readonly'
        AND OLD.nextcloud_source_grant_id IS NOT NULL
        AND NEW.nextcloud_source_grant_id IS NULL
        AND NEW.local_root_path IS NOT NULL
        AND NEW.created_by IS NOT DISTINCT FROM OLD.created_by
        AND NEW.provenance IS NOT DISTINCT FROM OLD.provenance
        AND NEW.library_id IS NOT DISTINCT FROM OLD.library_id
        AND EXISTS (
            SELECT 1 FROM carlina.source_grants AS source_grant
            WHERE source_grant.source_grant_id = OLD.nextcloud_source_grant_id
              AND source_grant.changed_over_at IS NOT NULL
        );
    IF converted THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'source binding identity and provenance are immutable' USING ERRCODE = '55000';
END;
$$;
