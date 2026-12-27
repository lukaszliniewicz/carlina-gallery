-- Schema 77 records source content identity independently of temporary input bytes.
ALTER TABLE carlina.blobs
    DROP CONSTRAINT blobs_purpose_value,
    ADD CONSTRAINT blobs_purpose_value CHECK (
        purpose IN ('original', 'derivative', 'cache', 'source')
    ),
    ADD CONSTRAINT blobs_source_object_key_canonical CHECK (
        purpose <> 'source'
        OR object_key = 'sources/' || library_id::text || '/' || sha256
    );

ALTER TABLE carlina.source_materializations
    ADD CONSTRAINT source_materializations_revision_input_identity_unique
        UNIQUE (materialization_id, revision_id, library_id);

CREATE TABLE carlina.source_revision_inputs (
    revision_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    materialization_id uuid NOT NULL,
    acquisition_job_id uuid NOT NULL REFERENCES carlina.jobs (job_id),
    acquisition_generation bigint NOT NULL DEFAULT 1,
    input_id uuid UNIQUE REFERENCES carlina.source_input_reservations (input_id)
        ON DELETE SET NULL,
    CONSTRAINT source_revision_inputs_acquisition_generation_positive
        CHECK (acquisition_generation > 0),
    CONSTRAINT source_revision_inputs_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id) ON DELETE CASCADE,
    CONSTRAINT source_revision_inputs_materialization_revision_library_fk
        FOREIGN KEY (materialization_id, revision_id, library_id)
        REFERENCES carlina.source_materializations (materialization_id, revision_id, library_id)
        ON DELETE CASCADE
);

COMMENT ON TABLE carlina.source_revision_inputs IS
    'Physical-input acquisition coordinates for a source revision; durable content facts remain on the revision and blob';

CREATE OR REPLACE FUNCTION carlina.validate_asset_preference_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.asset_preference_revisions%ROWTYPE;
DECLARE publication_asset_id uuid;
BEGIN
    -- Historical preference heads deliberately survive a later replacement,
    -- but every newly published command must have observed the exact current
    -- ready, deliverable revision at its own commit frontier. This closes the
    -- direct-SQL path that could otherwise name an older revision of the same
    -- logical asset while advancing a valid-looking state and cursor epoch.
    SELECT asset.asset_id INTO publication_asset_id
        FROM carlina.assets asset
        JOIN carlina.asset_revisions revision
          ON revision.asset_id = asset.asset_id
         AND revision.library_id = asset.library_id
         AND revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs blob
          ON blob.blob_id = revision.blob_id AND blob.library_id = revision.library_id
        WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id
          AND asset.state = 'active'
          AND asset.current_revision_id = NEW.observed_revision_id
          AND revision.state = 'ready'
          AND blob.state = 'available' AND blob.purpose IN ('original','cache', 'source')
        FOR SHARE OF asset, revision, blob;
    IF publication_asset_id IS NULL THEN
        RAISE EXCEPTION 'asset preference publication must observe the exact current ready deliverable revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first asset preference revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT * INTO prior FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.supersedes_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF prior.asset_preference_revision_id IS NULL OR prior.generation <> NEW.generation - 1 THEN
            RAISE EXCEPTION 'asset preference predecessor must be adjacent' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.operation = 'restore' THEN
        SELECT * INTO restored FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.restores_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF restored.asset_preference_revision_id IS NULL OR restored.generation >= NEW.generation
           OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN
            RAISE EXCEPTION 'asset preference restore must exactly clone older owned history' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.asset_preference_states state
         WHERE state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id
           AND state.scope_kind=NEW.scope_kind AND state.scope_user_id=NEW.scope_user_id
           AND state.generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'asset preference revision must be published through its state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_album_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous carlina.album_revisions%ROWTYPE;
BEGIN
    IF NEW.operation='create' THEN
        IF NEW.archived OR NEW.next_ordinal<>1 OR NEW.cover_asset_id IS NOT NULL THEN RAISE EXCEPTION 'album create snapshot must be active, no-cover, and ordinal one' USING ERRCODE='23514'; END IF;
        IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album create must be published through its state head' USING ERRCODE='23514'; END IF;
        RETURN NULL;
    END IF;
    SELECT * INTO previous FROM carlina.album_revisions WHERE album_revision_id=NEW.predecessor_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF previous.album_revision_id IS NULL OR previous.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'album command predecessor must be adjacent' USING ERRCODE='23514'; END IF;
    IF (NEW.operation='rename' AND (previous.archived OR NEW.name IS NOT DISTINCT FROM previous.name OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='archive' AND (previous.archived OR NOT NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='reactivate' AND (NOT previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='add' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.member_ordinal<>previous.next_ordinal OR NEW.next_ordinal<>previous.next_ordinal+1 OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='remove' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM CASE WHEN previous.cover_asset_id=NEW.member_asset_id THEN NULL ELSE previous.cover_asset_id END))
       OR (NEW.operation='set_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='clear_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR previous.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT NULL))
       OR (NEW.operation IN ('set_caption','clear_caption','restore_caption','move_member') AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id)) THEN
        RAISE EXCEPTION 'album command snapshot is inconsistent with predecessor' USING ERRCODE='23514';
    END IF;
    IF NEW.operation IN ('add','remove') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.library_id=NEW.library_id AND event.asset_id=NEW.member_asset_id AND event.operation=NEW.operation AND event.ordinal=NEW.member_ordinal) THEN RAISE EXCEPTION 'album member command requires its immutable member event' USING ERRCODE='23514'; END IF;
    IF NEW.operation IN ('add','remove','move_member') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_order_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.library_id=NEW.library_id AND event.asset_id=NEW.member_asset_id AND event.member_ordinal=NEW.member_ordinal AND event.operation=NEW.operation) THEN RAISE EXCEPTION 'album member command requires its immutable order event' USING ERRCODE='23514'; END IF;
    IF NEW.operation IN ('set_caption','clear_caption','restore_caption') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_caption_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.asset_id=NEW.member_asset_id AND event.library_id=NEW.library_id AND event.member_ordinal=NEW.member_ordinal AND event.operation=NEW.operation) THEN RAISE EXCEPTION 'album caption command requires its immutable caption event' USING ERRCODE='23514'; END IF;
    IF NEW.cover_asset_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.library_id=NEW.library_id AND member.asset_id=NEW.cover_asset_id AND member.included) THEN RAISE EXCEPTION 'album cover must be an included member' USING ERRCODE='23514'; END IF;
    IF NEW.operation='set_cover' AND NOT EXISTS (SELECT 1 FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id WHERE asset.asset_id=NEW.cover_asset_id AND asset.library_id=NEW.library_id AND asset.current_revision_id=NEW.cover_observed_revision_id AND asset.state='active' AND revision.state='ready' AND blob.state='available' AND blob.purpose IN ('original','cache', 'source') FOR SHARE OF asset,revision,blob) THEN RAISE EXCEPTION 'album cover publication must observe the exact current ready deliverable revision' USING ERRCODE='23514'; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album command must be published through its state head' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_album_member_caption_revision()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
DECLARE predecessor carlina.album_member_caption_revisions%ROWTYPE;
DECLARE restored carlina.album_member_caption_revisions%ROWTYPE;
BEGIN
    SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF command.album_revision_id IS NULL OR command.operation<>NEW.operation OR command.member_asset_id IS DISTINCT FROM NEW.asset_id OR command.member_ordinal<>NEW.member_ordinal THEN
        RAISE EXCEPTION 'album caption event must exactly represent its command' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.album_member_states member
        WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id
          AND member.included AND member.ordinal=NEW.member_ordinal
    ) THEN
        RAISE EXCEPTION 'album caption must target the current included member incarnation' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.assets asset
        JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
        JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
        WHERE asset.asset_id=NEW.asset_id AND asset.library_id=NEW.library_id
          AND asset.current_revision_id=NEW.observed_revision_id
          AND asset.state='active' AND revision.state='ready'
          AND blob.state='available' AND blob.purpose IN ('original','cache', 'source')
        FOR SHARE OF asset,revision,blob
    ) THEN
        RAISE EXCEPTION 'album caption publication must observe the exact current ready deliverable revision' USING ERRCODE='23514';
    END IF;
    IF NEW.generation=1 THEN
        IF NEW.predecessor_caption_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first album caption event cannot have a predecessor' USING ERRCODE='23514';
        END IF;
    ELSE
        SELECT * INTO predecessor FROM carlina.album_member_caption_revisions
        WHERE album_member_caption_revision_id=NEW.predecessor_caption_revision_id AND album_id=NEW.album_id
          AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF predecessor.album_member_caption_revision_id IS NULL OR predecessor.generation<>NEW.generation-1 THEN
            RAISE EXCEPTION 'album caption predecessor must be adjacent and local to its member incarnation' USING ERRCODE='23514';
        END IF;
    END IF;
    IF NEW.operation='set_caption' AND NEW.generation>1 AND NEW.caption IS NOT DISTINCT FROM predecessor.caption THEN
        RAISE EXCEPTION 'album caption set cannot be a no-op' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='clear_caption' AND (NEW.generation=1 OR predecessor.caption IS NULL) THEN
        RAISE EXCEPTION 'album caption clear requires a current nonempty caption' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='restore_caption' THEN
        SELECT * INTO restored FROM carlina.album_member_caption_revisions
        WHERE album_member_caption_revision_id=NEW.restore_caption_revision_id AND album_id=NEW.album_id
          AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF NEW.generation=1 OR restored.album_member_caption_revision_id IS NULL OR restored.generation>=NEW.generation-1 OR NEW.restore_caption_revision_id=NEW.predecessor_caption_revision_id OR NEW.caption IS DISTINCT FROM restored.caption OR NEW.caption IS NOT DISTINCT FROM predecessor.caption THEN
            RAISE EXCEPTION 'album caption restore must exactly clone an earlier noncurrent distinct local snapshot' USING ERRCODE='23514';
        END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=command.generation) THEN
        RAISE EXCEPTION 'album caption command must be published through its state head' USING ERRCODE='23514';
    END IF;
    -- A child event is not merely an annotation on a published parent: every
    -- valid event must be covered by a same-incarnation caption head in this
    -- transaction (or by a later head when several caption commands publish
    -- together). The state validator below still proves that final head is
    -- exact and newest, so >= is intentional here.
    IF NOT EXISTS (
        SELECT 1 FROM carlina.album_member_caption_states state
        WHERE state.album_id=NEW.album_id AND state.asset_id=NEW.asset_id
          AND state.library_id=NEW.library_id AND state.member_ordinal=NEW.member_ordinal
          AND state.generation>=NEW.generation
    ) THEN
        RAISE EXCEPTION 'album caption event must be published through its caption state head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_album_member_order_revision()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
DECLARE predecessor carlina.album_member_order_revisions%ROWTYPE;
DECLARE expected_included boolean;
BEGIN
    IF NEW.operation='bootstrap' THEN
        IF NOT EXISTS (SELECT 1 FROM carlina.album_member_order_bootstraps bootstrap WHERE bootstrap.album_id=NEW.album_id AND bootstrap.asset_id=NEW.asset_id AND bootstrap.library_id=NEW.library_id AND bootstrap.member_ordinal=NEW.member_ordinal) OR NEW.rank<>NEW.member_ordinal::numeric*1024 THEN RAISE EXCEPTION 'album order bootstrap must exactly match migration candidate' USING ERRCODE='23514'; END IF;
        expected_included := true;
    ELSE
        SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
        IF command.album_revision_id IS NULL OR command.operation<>NEW.operation OR command.member_asset_id IS DISTINCT FROM NEW.asset_id OR command.member_ordinal<>NEW.member_ordinal THEN RAISE EXCEPTION 'album order event must exactly represent its command' USING ERRCODE='23514'; END IF;
        expected_included := NEW.operation<>'remove';
        IF NOT EXISTS (SELECT 1 FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id WHERE asset.asset_id=NEW.asset_id AND asset.library_id=NEW.library_id AND asset.current_revision_id=NEW.observed_revision_id AND asset.state='active' AND revision.state='ready' AND blob.state='available' AND blob.purpose IN ('original','cache', 'source') FOR SHARE OF asset,revision,blob) THEN RAISE EXCEPTION 'album order publication must observe the exact current ready deliverable revision' USING ERRCODE='23514'; END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id AND member.ordinal=NEW.member_ordinal AND member.included=expected_included) THEN RAISE EXCEPTION 'album order must target the exact current member-incarnation transition' USING ERRCODE='23514'; END IF;
    IF NEW.generation>1 THEN
        SELECT * INTO predecessor FROM carlina.album_member_order_revisions WHERE album_member_order_revision_id=NEW.predecessor_order_revision_id AND album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF predecessor.album_member_order_revision_id IS NULL OR predecessor.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'album order predecessor must be adjacent and local to its member incarnation' USING ERRCODE='23514'; END IF;
    END IF;
    IF NEW.operation='remove' AND NEW.rank IS DISTINCT FROM predecessor.rank THEN RAISE EXCEPTION 'album order removal must retain its prior private rank' USING ERRCODE='23514'; END IF;
    IF NEW.operation='move_member' AND NEW.rank IS NOT DISTINCT FROM predecessor.rank THEN RAISE EXCEPTION 'album member move cannot publish a no-op rank' USING ERRCODE='23514'; END IF;
    IF NEW.operation<>'bootstrap' AND NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=command.generation) THEN RAISE EXCEPTION 'album order command must be published through its state head' USING ERRCODE='23514'; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_member_order_states state WHERE state.album_id=NEW.album_id AND state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id AND state.member_ordinal=NEW.member_ordinal AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album order event must be published through its order state head' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_asset_preference_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.library_asset_preference_revisions%ROWTYPE;
DECLARE source_kind text;
DECLARE source_locked boolean;
BEGIN
  SELECT sb.kind INTO source_kind FROM carlina.source_assets sa JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE OF sa,sb;
  IF source_kind='nextcloud_dav' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_grant_id=sa.source_grant_id AND so.connector_account_id=sa.connector_account_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.nextcloud_source_grant_id=sg.source_grant_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id JOIN carlina.users su ON su.user_id=ca.user_id JOIN carlina.library_memberships smem ON smem.library_id=sa.library_id AND smem.user_id=ca.user_id JOIN carlina.connector_credentials cc ON cc.connector_account_id=ca.connector_account_id AND cc.secret_kind='app_password' WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sg.state='active' AND sb.state='active' AND sd.action='include' AND ca.state='active' AND su.state='active' AND smem.state='active' AND cc.state='active' FOR SHARE OF sa,so,sm,sg,sb,sp,sd,ca,su,smem,cc;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF source_kind='local_readonly' THEN
    SELECT TRUE INTO source_locked FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id JOIN carlina.users su ON su.user_id=sb.created_by JOIN carlina.library_memberships smem ON smem.library_id=sb.library_id AND smem.user_id=sb.created_by WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=NEW.observed_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sb.runtime_available AND sd.action='include' AND su.state='active' AND smem.state='active' AND smem.role IN ('owner','manager','contributor') FOR SHARE OF sa,so,sm,sb,sp,sd,su,smem;
    IF source_locked IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  ELSIF EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='active' AND a.current_revision_id=NEW.observed_revision_id AND r.state='ready' AND b.state='available' AND b.purpose IN ('original','cache', 'source') AND ((NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id) AND b.purpose='original') OR EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.library_id=sa.library_id JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id AND so.state='active' AND so.mutation_state='active' AND NOT so.is_collection AND sm.state='cached' AND sm.revision_id=a.current_revision_id AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type AND sb.state='active' AND sd.action='include')) FOR SHARE OF a,r,b) THEN RAISE EXCEPTION 'library preference publication must observe exact current ready deliverable source-visible revision' USING ERRCODE='23514'; END IF;
  IF NEW.generation=1 THEN IF NEW.supersedes_revision_id IS NOT NULL THEN RAISE EXCEPTION 'first library preference cannot supersede history' USING ERRCODE='23514'; END IF;
  ELSE SELECT * INTO prior FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.supersedes_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF prior.library_asset_preference_revision_id IS NULL OR prior.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'library preference predecessor must be adjacent' USING ERRCODE='23514'; END IF; END IF;
  IF NEW.operation='restore' THEN SELECT * INTO restored FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=NEW.restores_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id; IF restored.library_asset_preference_revision_id IS NULL OR restored.generation>=NEW.generation OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN RAISE EXCEPTION 'library preference restore must clone older history' USING ERRCODE='23514'; END IF; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.library_asset_preference_states s WHERE s.asset_id=NEW.asset_id AND s.library_id=NEW.library_id AND s.generation>=NEW.generation) THEN RAISE EXCEPTION 'library preference revision requires state publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
