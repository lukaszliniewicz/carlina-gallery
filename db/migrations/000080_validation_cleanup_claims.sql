-- Durable claims serialize direct staged-origin cleanup with the background
-- retry worker.  Existing validation obligations remain unclaimed until a
-- worker acquires them; no historical row is reinterpreted or refreshed.

ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD COLUMN cleanup_claim_id uuid,
    ADD COLUMN cleanup_claimed_at timestamptz,
    ADD COLUMN cleanup_claim_expires_at timestamptz,
    ADD CONSTRAINT nextcloud_credential_cleanups_claim_shape CHECK (
        (cleanup_scope = 'connector' AND cleanup_claim_id IS NULL
            AND cleanup_claimed_at IS NULL AND cleanup_claim_expires_at IS NULL)
        OR (state = 'deleted' AND cleanup_claim_id IS NULL
            AND cleanup_claimed_at IS NULL AND cleanup_claim_expires_at IS NULL)
        OR (cleanup_scope = 'origin_validation' AND state = 'pending' AND (
            (cleanup_claim_id IS NULL AND cleanup_claimed_at IS NULL AND cleanup_claim_expires_at IS NULL)
            OR (cleanup_claim_id IS NOT NULL AND cleanup_claimed_at IS NOT NULL
                AND cleanup_claim_expires_at IS NOT NULL
                AND cleanup_claim_expires_at > cleanup_claimed_at
                AND cleanup_claim_expires_at <= cleanup_claimed_at + interval '8 minutes')
        ))
    );

CREATE FUNCTION carlina.reject_nextcloud_credential_cleanup_authority_rewrite()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.cleanup_id IS DISTINCT FROM NEW.cleanup_id
       OR OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
       OR OLD.server_url IS DISTINCT FROM NEW.server_url
       OR OLD.login_name IS DISTINCT FROM NEW.login_name
       OR OLD.secret_hash IS DISTINCT FROM NEW.secret_hash
       OR OLD.reason IS DISTINCT FROM NEW.reason
       OR OLD.cleanup_scope IS DISTINCT FROM NEW.cleanup_scope
       OR OLD.origin_validation_attempt_id IS DISTINCT FROM NEW.origin_validation_attempt_id
       OR OLD.created_at IS DISTINCT FROM NEW.created_at THEN
        RAISE EXCEPTION 'Nextcloud credential cleanup authority is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER nextcloud_credential_cleanups_reject_authority_rewrite
    BEFORE UPDATE ON carlina.nextcloud_credential_cleanups
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_credential_cleanup_authority_rewrite();
