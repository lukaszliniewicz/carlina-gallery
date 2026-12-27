-- Photos that AI models describe. internal/queue works with these tables.

-- An entry says which photos, what a model is asked about them, and who does it.
CREATE TABLE carlina.queue_entries (
    entry_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    name text NOT NULL,
    selection jsonb NOT NULL CHECK (jsonb_typeof(selection) = 'object'),
    details text[] NOT NULL CHECK (cardinality(details) > 0 AND details <@ ARRAY['tags', 'caption', 'text', 'landmarks']),
    -- Without a provider, programs of the person do the work and name their model.
    provider text,
    model text,
    language text NOT NULL,
    instructions text NOT NULL,
    condition text NOT NULL,
    facts text[] NOT NULL CHECK (facts <@ ARRAY['date', 'place', 'folder', 'tags']),
    size text NOT NULL CHECK (size IN ('medium', 'large')),
    -- As long as there is a trial, only photos with a position below zero are given
    -- out and finished. There are as many of them.
    trial integer CHECK (trial > 0),
    -- Photos that come into the selection later are added.
    live boolean NOT NULL,
    -- Results from before the entry do not count.
    again boolean NOT NULL,
    paused boolean NOT NULL DEFAULT FALSE,
    -- The entries of a person are worked on in this order.
    turn integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    looked_at timestamptz NOT NULL DEFAULT now(),
    -- An entry whose results stay is kept for them.
    removed_at timestamptz,
    CHECK ((provider IS NULL) = (model IS NULL))
);
CREATE INDEX queue_entries_person ON carlina.queue_entries (user_id, turn) WHERE removed_at IS NULL;

CREATE TABLE carlina.queue_photos (
    entry_id uuid NOT NULL REFERENCES carlina.queue_entries (entry_id) ON DELETE CASCADE,
    asset_id uuid NOT NULL REFERENCES carlina.assets (asset_id) ON DELETE CASCADE,
    -- Library by library, because each has its own tags.
    position bigint NOT NULL,
    state text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'claimed', 'done', 'skipped', 'failed')),
    not_before timestamptz NOT NULL DEFAULT now(),
    -- The last claim stays, so that a result can come late or twice.
    claim_id uuid,
    number smallint,
    claimed_until timestamptz,
    session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE SET NULL,
    model text,
    revision_id uuid,
    failures smallint NOT NULL DEFAULT 0,
    lapses smallint NOT NULL DEFAULT 0,
    reason text,
    finished_at timestamptz,
    PRIMARY KEY (entry_id, asset_id),
    CHECK ((finished_at IS NOT NULL) = (state IN ('done', 'skipped', 'failed'))),
    CHECK (state <> 'claimed' OR claim_id IS NOT NULL AND number IS NOT NULL AND claimed_until IS NOT NULL AND revision_id IS NOT NULL)
);
CREATE INDEX queue_photos_waiting ON carlina.queue_photos (entry_id, position) WHERE state = 'waiting';
-- For the numbers of an entry, which its page asks for all the time.
CREATE INDEX queue_photos_state ON carlina.queue_photos (entry_id, state);
CREATE INDEX queue_photos_claimed ON carlina.queue_photos (claimed_until) WHERE state = 'claimed';
CREATE INDEX queue_photos_finished ON carlina.queue_photos (entry_id, finished_at, asset_id) WHERE finished_at IS NOT NULL;
CREATE INDEX queue_photos_photo ON carlina.queue_photos (asset_id);
CREATE INDEX queue_photos_claim ON carlina.queue_photos (claim_id) WHERE claim_id IS NOT NULL;

ALTER TABLE carlina.photo_descriptions ADD FOREIGN KEY (entry_id) REFERENCES carlina.queue_entries (entry_id);
CREATE INDEX photo_descriptions_entry ON carlina.photo_descriptions (entry_id) WHERE entry_id IS NOT NULL;
CREATE INDEX photo_descriptions_proposed ON carlina.photo_descriptions (asset_id) WHERE shown AND proposed <> '{}';

-- The details that a photo has. What a person has said never gets old, also if they
-- said that there is nothing.
CREATE VIEW carlina.known_details AS
SELECT asset_id, revision_id, detail, made_at FROM carlina.photo_descriptions WHERE shown
UNION ALL
SELECT asset.asset_id, asset.current_revision_id, said.detail, 'infinity'
FROM carlina.analysis_review_states AS state
JOIN carlina.analysis_review_revisions AS entry ON entry.review_revision_id = state.head_id
JOIN carlina.assets AS asset ON asset.asset_id = state.asset_id
CROSS JOIN LATERAL (VALUES ('caption', 'caption_override'), ('text', 'text_override'), ('landmarks', 'landmark_override')) AS said (detail, key)
WHERE jsonb_typeof(entry.snapshot -> said.key) <> 'null';

-- What people have made of names that models proposed: a tag, or nothing.
CREATE TABLE carlina.tag_decisions (
    library_id uuid NOT NULL,
    -- The name in lower case.
    called text NOT NULL,
    tag_id uuid,
    PRIMARY KEY (library_id, called),
    FOREIGN KEY (library_id) REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    FOREIGN KEY (library_id, tag_id) REFERENCES carlina.taxonomy_stable_nodes (library_id, node_id) ON DELETE CASCADE
);
