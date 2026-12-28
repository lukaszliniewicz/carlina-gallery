-- Another file can be where that of a photo was. Then the photo is not deleted for good.
ALTER TABLE carlina.managed_purge_intents
    DROP CONSTRAINT managed_purge_intents_failure,
    ADD CONSTRAINT managed_purge_intents_failure CHECK (failure_code IS NULL OR failure_code IN (
        'authority_lost', 'plan_blocked', 'store_ambiguous', 'store_unavailable', 'lease_recovered', 'file_changed'));
ALTER TABLE carlina.managed_purge_events
    DROP CONSTRAINT managed_purge_events_failure,
    ADD CONSTRAINT managed_purge_events_failure CHECK (failure_code IS NULL OR failure_code IN (
        'authority_lost', 'plan_blocked', 'store_ambiguous', 'store_unavailable', 'lease_recovered', 'file_changed'));

-- A photo in a folder that the gallery may change can also be deleted for good, with the same questions and
-- limits as a photo that the gallery keeps itself. There is no plan with blobs, only
-- the one file in the trash. What the checks have in common for a confirmation and for
-- the purge itself is in one function. It locks everything that it has looked at.
CREATE FUNCTION carlina.check_purge_of_file(of_photo uuid, of_library uuid, of_revision uuid, of_state text, of_generation bigint,
    of_rule bigint, of_hold bigint, by_person uuid, by_session uuid) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    PERFORM FROM carlina.source_assets AS shown
    JOIN carlina.source_bindings AS source ON source.source_binding_id = shown.source_binding_id
    JOIN carlina.source_objects AS file ON file.source_object_id = shown.source_object_id
    JOIN carlina.assets AS photo ON photo.asset_id = shown.asset_id
    JOIN carlina.asset_revisions AS shown_revision ON shown_revision.revision_id = photo.current_revision_id
    JOIN carlina.retention_library_policy_states AS rule ON rule.library_id = photo.library_id
    JOIN carlina.asset_retention_hold_states AS keep ON keep.asset_id = photo.asset_id
    JOIN carlina.sessions AS signed_in ON signed_in.session_id = by_session AND signed_in.user_id = by_person
    JOIN carlina.users AS owner ON owner.user_id = by_person
    JOIN carlina.library_memberships AS member ON member.library_id = photo.library_id AND member.user_id = by_person
    WHERE shown.asset_id = of_photo AND photo.library_id = of_library AND photo.current_revision_id = of_revision AND shown_revision.state = 'ready'
      AND photo.state = of_state AND photo.lifecycle_generation = of_generation AND photo.trashed_at <= clock_timestamp() - interval '30 days'
      AND source.state = 'active' AND source.may_change AND file.state = 'active' AND file.mutation_state = 'trashed' AND file.trash_path IS NOT NULL
      AND rule.generation = of_rule AND rule.eligibility_enabled AND keep.generation = of_hold AND NOT keep.held
      AND signed_in.revoked_at IS NULL AND signed_in.auth_revision = owner.auth_revision
      AND signed_in.idle_expires_at > clock_timestamp() AND signed_in.absolute_expires_at > clock_timestamp()
      AND owner.state = 'active' AND member.state = 'active' AND member.role = 'owner'
    FOR SHARE OF shown, source, file, photo, shown_revision, rule, keep, signed_in, owner, member;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'only the owner of a gallery can delete a file for good, after thirty days in the trash' USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION carlina.validate_confirmation_for_file() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM carlina.check_purge_of_file(NEW.asset_id, NEW.library_id, NEW.revision_id, 'trashed', NEW.lifecycle_generation,
        NEW.policy_generation, NEW.hold_generation, NEW.user_id, NEW.session_id);
    RETURN NULL;
END;
$$;

-- The event, the audit log and the state of the photo are checked with the photo.
CREATE FUNCTION carlina.validate_purge_of_file() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM carlina.check_purge_of_file(NEW.asset_id, NEW.library_id, NEW.observed_revision_id, 'purge_pending', NEW.execution_generation,
        NEW.policy_generation, NEW.hold_generation, NEW.created_by_user_id, NEW.created_by_session_id);
    IF NOT EXISTS (
        SELECT FROM carlina.managed_purge_confirmations AS answer
        WHERE answer.token_digest = NEW.confirmation_digest AND answer.asset_id = NEW.asset_id AND answer.revision_id = NEW.observed_revision_id
          AND answer.lifecycle_generation = NEW.execution_generation - 1
          AND answer.policy_generation = NEW.policy_generation AND answer.hold_generation = NEW.hold_generation
          AND answer.user_id = NEW.created_by_user_id AND answer.session_id = NEW.created_by_session_id
          AND answer.consumed_at BETWEEN answer.created_at AND answer.expires_at
          AND answer.created_xid <> pg_current_xact_id() AND answer.xmin::text::xid8 = pg_current_xact_id()
    ) OR EXISTS (SELECT FROM carlina.managed_purge_plan_items WHERE purge_id = NEW.purge_id)
      OR NOT EXISTS (SELECT FROM carlina.assets WHERE asset_id = NEW.asset_id AND lifecycle_purge_id = NEW.purge_id)
      OR NOT EXISTS (
        SELECT FROM carlina.jobs
        WHERE queue = 'source' AND kind = 'source.purge' AND idempotency_key = 'source.purge.' || NEW.purge_id::text
          AND payload = jsonb_build_object('purge_id', NEW.purge_id::text) AND state = 'queued' AND xmin::text::xid8 = pg_current_xact_id()
    ) THEN
        RAISE EXCEPTION 'a file is deleted for good only with a confirmation that was just used, by its own job' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.photo_has_file(photo_id uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo_id);
$$;

DROP TRIGGER managed_purge_confirmations_publication ON carlina.managed_purge_confirmations;
CREATE CONSTRAINT TRIGGER managed_purge_confirmations_publication AFTER INSERT ON carlina.managed_purge_confirmations
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NOT carlina.photo_has_file(new.asset_id))
EXECUTE FUNCTION carlina.validate_managed_purge_confirmation_publication();
CREATE CONSTRAINT TRIGGER managed_purge_confirmations_for_file AFTER INSERT ON carlina.managed_purge_confirmations
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (carlina.photo_has_file(new.asset_id))
EXECUTE FUNCTION carlina.validate_confirmation_for_file();

DROP TRIGGER managed_purge_intents_publication ON carlina.managed_purge_intents;
CREATE CONSTRAINT TRIGGER managed_purge_intents_publication AFTER INSERT ON carlina.managed_purge_intents
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NOT carlina.photo_has_file(new.asset_id))
EXECUTE FUNCTION carlina.validate_managed_purge_intent_publication();
CREATE CONSTRAINT TRIGGER managed_purge_intents_for_file AFTER INSERT ON carlina.managed_purge_intents
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (carlina.photo_has_file(new.asset_id))
EXECUTE FUNCTION carlina.validate_purge_of_file();
