-- The initial setup path has exactly one durable, user-selectable deferral:
-- its creating Photos-library owner may skip optional AI configuration.  An
-- absent row is deliberately meaningful (not skipped); runtime completion is
-- always derived from the active installation configuration instead.
CREATE TABLE carlina.initial_library_onboarding_ai_skips (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    skipped_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (library_id, user_id),
    CONSTRAINT initial_library_onboarding_ai_skips_membership_fk
        FOREIGN KEY (library_id, user_id)
        REFERENCES carlina.library_memberships (library_id, user_id)
        ON DELETE CASCADE
);
