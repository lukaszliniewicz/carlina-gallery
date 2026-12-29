-- An app password that could not be deleted from Nextcloud waits longer after each
-- attempt, as the ones that never belonged to an account do already.
ALTER TABLE carlina.connector_credentials
    ADD COLUMN deletion_attempts integer NOT NULL DEFAULT 0 CHECK (deletion_attempts >= 0),
    ADD COLUMN next_deletion_at timestamptz;
