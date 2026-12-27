-- Managed-original purge is deliberately a separate, irreversible authority.
-- It retains catalog/history tombstones and never reaches a source provider.

ALTER TABLE carlina.assets DROP CONSTRAINT assets_state_value;
ALTER TABLE carlina.assets DROP CONSTRAINT assets_trash_shape;
ALTER TABLE carlina.assets
  ADD COLUMN purged_at timestamptz,
  ADD COLUMN lifecycle_purge_id uuid,
  ADD CONSTRAINT assets_state_value CHECK (state IN ('active','trash_pending','trashed','restore_pending','purge_pending','purged')),
  ADD CONSTRAINT assets_trash_shape CHECK (
    (state='active' AND trashed_at IS NULL AND purged_at IS NULL) OR
    (state IN ('trash_pending','trashed','restore_pending','purge_pending') AND trashed_at IS NOT NULL AND purged_at IS NULL) OR
    (state='purged' AND trashed_at IS NOT NULL AND purged_at IS NOT NULL)
  );

ALTER TABLE carlina.blobs DROP CONSTRAINT blobs_state_value;
ALTER TABLE carlina.blobs ADD CONSTRAINT blobs_state_value CHECK (state IN ('available','orphaned','deleting','purge_pending','purged'));

CREATE TABLE carlina.managed_purge_confirmations (
  confirmation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  asset_id uuid NOT NULL,
  library_id uuid NOT NULL,
  revision_id uuid NOT NULL,
  lifecycle_generation bigint NOT NULL,
  policy_generation bigint NOT NULL,
  hold_generation bigint NOT NULL,
  user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
  session_id uuid NOT NULL,
  token_digest character(64) NOT NULL,
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
	-- A confirmation must predate the command transaction.  Its row xmin is
	-- deliberately changed by consumption, so retain the creation witness.
	created_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
  CONSTRAINT managed_purge_confirmations_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_confirmations_revision_fk FOREIGN KEY(revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_confirmations_session_fk FOREIGN KEY(session_id,user_id) REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_confirmations_digest CHECK(token_digest ~ '^[0-9a-f]{64}$'),
  CONSTRAINT managed_purge_confirmations_lifetime CHECK(expires_at>created_at AND expires_at<=created_at+interval '5 minutes')
);
CREATE INDEX managed_purge_confirmations_expiry ON carlina.managed_purge_confirmations(expires_at) WHERE consumed_at IS NULL;

CREATE FUNCTION carlina.validate_managed_purge_confirmation_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- Predicate checks alone do not serialize a repeatable-read direct-DML
  -- command with a concurrent revoke or hold. Lock the complete authority
  -- witness before evaluating the deferred publication predicate.
  PERFORM 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.session_id AND s.user_id=NEW.user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.revision_id
      AND a.state='trashed' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.lifecycle_generation=NEW.lifecycle_generation AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
    FOR UPDATE OF a FOR SHARE OF r,b,p,h,s,u,m;
  IF NOT FOUND THEN RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE;
  IF FOUND THEN RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.session_id AND s.user_id=NEW.user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.revision_id
      AND a.state='trashed' AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.lifecycle_generation=NEW.lifecycle_generation AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
      AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id)
  ) THEN
    RAISE EXCEPTION 'managed purge confirmation requires exact current eligible owner authority' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER managed_purge_confirmations_publication AFTER INSERT ON carlina.managed_purge_confirmations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_confirmation_publication();

CREATE FUNCTION carlina.reject_managed_purge_confirmation_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.confirmation_id=OLD.confirmation_id AND NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id AND NEW.revision_id=OLD.revision_id
     AND NEW.lifecycle_generation=OLD.lifecycle_generation AND NEW.policy_generation=OLD.policy_generation AND NEW.hold_generation=OLD.hold_generation
     AND NEW.user_id=OLD.user_id AND NEW.session_id=OLD.session_id AND NEW.token_digest=OLD.token_digest AND NEW.expires_at=OLD.expires_at
     AND NEW.created_at=OLD.created_at AND NEW.created_xid=OLD.created_xid AND OLD.consumed_at IS NULL AND NEW.consumed_at IS NOT NULL
     AND NEW.consumed_at>=OLD.created_at AND NEW.consumed_at<=OLD.expires_at THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'managed purge confirmation is immutable' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER managed_purge_confirmations_immutable BEFORE UPDATE ON carlina.managed_purge_confirmations FOR EACH ROW EXECUTE FUNCTION carlina.reject_managed_purge_confirmation_rewrite();

CREATE TABLE carlina.managed_purge_intents (
  purge_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  asset_id uuid NOT NULL,
  library_id uuid NOT NULL,
  observed_revision_id uuid NOT NULL,
  execution_generation bigint NOT NULL,
  policy_generation bigint NOT NULL,
  hold_generation bigint NOT NULL,
  created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
  created_by_session_id uuid NOT NULL,
  request_id text NOT NULL,
  idempotency_key text NOT NULL,
  command_sha256 character(64) NOT NULL,
  -- A non-secret sentinel default lets the deferred publication fence classify
  -- forged direct-DML attempts as its deliberate 23514 authority failure;
  -- Repository publication always supplies the real confirmation digest.
  confirmation_digest character(64) NOT NULL DEFAULT repeat('0',64),
  state text NOT NULL DEFAULT 'pending',
  failure_code text,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  completed_at timestamptz,
  CONSTRAINT managed_purge_intents_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_intents_revision_fk FOREIGN KEY(observed_revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_intents_session_fk FOREIGN KEY(created_by_session_id,created_by_user_id) REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_intents_generation CHECK(execution_generation>0 AND policy_generation>=0 AND hold_generation>=0),
  CONSTRAINT managed_purge_intents_state CHECK(state IN ('pending','completed','reconcile_required','rolled_back')),
  CONSTRAINT managed_purge_intents_failure CHECK(failure_code IS NULL OR failure_code IN ('authority_lost','plan_blocked','store_ambiguous','store_unavailable','lease_recovered')),
  CONSTRAINT managed_purge_intents_shape CHECK((state='pending' AND completed_at IS NULL) OR (state<>'pending' AND completed_at IS NOT NULL)),
  CONSTRAINT managed_purge_intents_request CHECK(request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128),
  CONSTRAINT managed_purge_intents_idempotency CHECK(idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512),
  CONSTRAINT managed_purge_intents_digest CHECK(command_sha256 ~ '^[0-9a-f]{64}$'),
	CONSTRAINT managed_purge_intents_confirmation_digest CHECK(confirmation_digest ~ '^[0-9a-f]{64}$'),
  UNIQUE(asset_id,created_by_user_id,idempotency_key),
  UNIQUE(purge_id,asset_id,library_id)
);

ALTER TABLE carlina.assets ADD CONSTRAINT assets_lifecycle_purge_fk FOREIGN KEY(lifecycle_purge_id) REFERENCES carlina.managed_purge_intents(purge_id) DEFERRABLE INITIALLY DEFERRED;

-- Schema43's reversible source-mutation validator remains authoritative for
-- rows without a purge provenance. A purge transition has separate immutable
-- intent/plan proof and must not be misinterpreted as trash/restore.
DROP TRIGGER assets_source_mutation_transition ON carlina.assets;
CREATE CONSTRAINT TRIGGER assets_source_mutation_transition
AFTER UPDATE OF state,lifecycle_generation,lifecycle_mutation_id ON carlina.assets
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (NEW.lifecycle_purge_id IS NULL AND OLD.lifecycle_purge_id IS NULL)
EXECUTE FUNCTION carlina.validate_source_mutation_asset_transition();

CREATE TABLE carlina.managed_purge_plan_items (
  purge_id uuid NOT NULL,
  ordinal integer NOT NULL,
  blob_id uuid NOT NULL,
  library_id uuid NOT NULL,
  backend_key text NOT NULL,
  store_id uuid NOT NULL,
  object_key text NOT NULL,
  sha256 character(64) NOT NULL,
  byte_length bigint NOT NULL,
  delete_started_at timestamptz,
	delete_started_job_id uuid,
	delete_started_attempt integer,
	delete_started_lease_token uuid,
  verified_at timestamptz,
  PRIMARY KEY(purge_id,ordinal),
  UNIQUE(purge_id,blob_id),
  CONSTRAINT managed_purge_plan_items_intent_fk FOREIGN KEY(purge_id) REFERENCES carlina.managed_purge_intents(purge_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_plan_items_blob_fk FOREIGN KEY(blob_id,library_id) REFERENCES carlina.blobs(blob_id,library_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_plan_items_store_fk FOREIGN KEY(store_id) REFERENCES carlina.stores(store_id) ON DELETE RESTRICT,
  CONSTRAINT managed_purge_plan_items_ordinal CHECK(ordinal>0),
  CONSTRAINT managed_purge_plan_items_backend CHECK(backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'),
  CONSTRAINT managed_purge_plan_items_key CHECK(length(object_key) BETWEEN 1 AND 1024 AND object_key=btrim(object_key)),
  CONSTRAINT managed_purge_plan_items_sha CHECK(sha256 ~ '^[0-9a-f]{64}$'),
  CONSTRAINT managed_purge_plan_items_bytes CHECK(byte_length>=0)
	,CONSTRAINT managed_purge_plan_items_marker_shape CHECK(
	  (delete_started_at IS NULL AND delete_started_job_id IS NULL AND delete_started_attempt IS NULL AND delete_started_lease_token IS NULL AND verified_at IS NULL) OR
	  (delete_started_at IS NOT NULL AND delete_started_job_id IS NOT NULL AND delete_started_attempt IS NOT NULL AND delete_started_lease_token IS NOT NULL)
	)
	,CONSTRAINT managed_purge_plan_items_marker_attempt CHECK(delete_started_attempt IS NULL OR delete_started_attempt>0)
);

CREATE TABLE carlina.managed_purge_events (
  purge_event_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  purge_id uuid NOT NULL REFERENCES carlina.managed_purge_intents(purge_id) ON DELETE RESTRICT,
  asset_id uuid NOT NULL,
  library_id uuid NOT NULL,
  transition text NOT NULL,
  generation bigint NOT NULL,
  failure_code text,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT managed_purge_events_transition CHECK(transition IN ('requested','delete_started','completed','reconcile_required','rolled_back')),
  CONSTRAINT managed_purge_events_failure CHECK(failure_code IS NULL OR failure_code IN ('authority_lost','plan_blocked','store_ambiguous','store_unavailable','lease_recovered')),
  UNIQUE(purge_id,transition,generation)
);

CREATE INDEX managed_purge_intents_pending ON carlina.managed_purge_intents(state,created_at) WHERE state IN ('pending','reconcile_required');
INSERT INTO carlina.domain_recovered_job_kinds(queue,kind) VALUES('source','source.purge') ON CONFLICT DO NOTHING;

CREATE FUNCTION carlina.reject_managed_purge_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'managed purge authority is immutable' USING ERRCODE='55000'; END IF;
  IF TG_TABLE_NAME='managed_purge_intents' THEN
    IF NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id AND NEW.observed_revision_id=OLD.observed_revision_id AND NEW.execution_generation=OLD.execution_generation
       AND NEW.policy_generation=OLD.policy_generation AND NEW.hold_generation=OLD.hold_generation AND NEW.created_by_user_id=OLD.created_by_user_id AND NEW.created_by_session_id=OLD.created_by_session_id
	   AND NEW.request_id=OLD.request_id AND NEW.idempotency_key=OLD.idempotency_key AND NEW.command_sha256=OLD.command_sha256 AND NEW.confirmation_digest=OLD.confirmation_digest
       AND ((OLD.state='pending' AND NEW.state IN ('completed','reconcile_required','rolled_back')) OR (OLD.state='reconcile_required' AND NEW.state='completed')) THEN RETURN NEW; END IF;
  ELSIF TG_TABLE_NAME='managed_purge_plan_items' THEN
    IF NEW.purge_id=OLD.purge_id AND NEW.ordinal=OLD.ordinal AND NEW.blob_id=OLD.blob_id AND NEW.library_id=OLD.library_id AND NEW.backend_key=OLD.backend_key
       AND NEW.store_id=OLD.store_id AND NEW.object_key=OLD.object_key AND NEW.sha256=OLD.sha256 AND NEW.byte_length=OLD.byte_length
       AND (NEW.delete_started_at IS NOT DISTINCT FROM OLD.delete_started_at OR (OLD.delete_started_at IS NULL AND NEW.delete_started_at IS NOT NULL AND NEW.delete_started_job_id IS NOT NULL AND NEW.delete_started_attempt IS NOT NULL AND NEW.delete_started_lease_token IS NOT NULL))
       AND (NEW.delete_started_job_id IS NOT DISTINCT FROM OLD.delete_started_job_id OR OLD.delete_started_job_id IS NULL)
       AND (NEW.delete_started_attempt IS NOT DISTINCT FROM OLD.delete_started_attempt OR OLD.delete_started_attempt IS NULL)
       AND (NEW.delete_started_lease_token IS NOT DISTINCT FROM OLD.delete_started_lease_token OR OLD.delete_started_lease_token IS NULL)
       AND (NEW.verified_at IS NOT DISTINCT FROM OLD.verified_at OR (OLD.verified_at IS NULL AND NEW.verified_at IS NOT NULL)) THEN RETURN NEW; END IF;
  END IF;
  RAISE EXCEPTION 'managed purge authority is immutable' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER managed_purge_intents_immutable BEFORE UPDATE OR DELETE ON carlina.managed_purge_intents FOR EACH ROW EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();
CREATE TRIGGER managed_purge_plan_items_immutable BEFORE UPDATE OR DELETE ON carlina.managed_purge_plan_items FOR EACH ROW EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();
CREATE TRIGGER managed_purge_events_immutable BEFORE UPDATE OR DELETE ON carlina.managed_purge_events FOR EACH ROW EXECUTE FUNCTION carlina.reject_managed_purge_rewrite();

CREATE FUNCTION carlina.validate_managed_purge_intent_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.created_by_session_id AND s.user_id=NEW.created_by_user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id
      AND a.state='purge_pending' AND a.lifecycle_generation=NEW.execution_generation AND a.lifecycle_purge_id=NEW.purge_id
      AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='purge_pending' AND b.purpose='original'
      AND p.generation=NEW.policy_generation AND p.eligibility_enabled AND h.generation=NEW.hold_generation AND NOT h.held
      AND a.trashed_at<=clock_timestamp()-interval '30 days' AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
      AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner'
    FOR UPDATE OF a FOR SHARE OF r,b,p,h,s,u,m;
  IF NOT FOUND THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id FOR SHARE;
  IF FOUND THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
    JOIN carlina.retention_library_policy_states p ON p.library_id=a.library_id
    JOIN carlina.asset_retention_hold_states h ON h.asset_id=a.asset_id AND h.library_id=a.library_id
    JOIN carlina.sessions s ON s.session_id=NEW.created_by_session_id AND s.user_id=NEW.created_by_user_id
    JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=a.library_id AND m.user_id=u.user_id
    WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id
      AND a.state='purge_pending' AND a.lifecycle_generation=NEW.execution_generation AND a.lifecycle_purge_id=NEW.purge_id
      AND a.source_attachment_generation=0 AND r.state='ready' AND p.generation=NEW.policy_generation AND p.eligibility_enabled
      AND h.generation=NEW.hold_generation AND NOT h.held AND a.trashed_at<=clock_timestamp()-interval '30 days'
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
      AND u.state='active' AND m.state='active' AND m.role='owner'
      AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id)
  ) THEN RAISE EXCEPTION 'managed purge intent requires exact current eligible owner authority' USING ERRCODE='23514'; END IF;
  -- A digest alone is not a confirmation proof.  The exact bound confirmation
  -- must have been live and atomically consumed by this publication; keeping
  -- the update XID prevents direct DML from attaching an old consumed row.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.managed_purge_confirmations c
    WHERE c.token_digest=NEW.confirmation_digest AND c.asset_id=NEW.asset_id AND c.library_id=NEW.library_id
      AND c.revision_id=NEW.observed_revision_id AND c.lifecycle_generation=NEW.execution_generation-1
      AND c.policy_generation=NEW.policy_generation AND c.hold_generation=NEW.hold_generation
      AND c.user_id=NEW.created_by_user_id AND c.session_id=NEW.created_by_session_id
      AND c.created_at<c.expires_at AND c.consumed_at BETWEEN c.created_at AND c.expires_at
      AND c.created_xid<>pg_current_xact_id() AND c.xmin::text::xid8=pg_current_xact_id()
  ) THEN RAISE EXCEPTION 'managed purge intent requires an exact same-transaction consumed confirmation' USING ERRCODE='23514'; END IF;
  -- The private plan must be exactly the complete immutable original history,
  -- not merely a nonempty collection of pending blobs.  This is repeated in
  -- the deferred publication proof so direct SQL cannot publish a partial plan.
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id)
     OR EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (b.state<>'purge_pending' OR b.purpose<>'original'))
     OR EXISTS(
       WITH ids AS (
         SELECT DISTINCT r.blob_id FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
           WHERE r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND b.purpose='original'
         UNION
         SELECT DISTINCT i.blob_id FROM carlina.managed_ingests i JOIN carlina.blobs b ON b.blob_id=i.blob_id AND b.library_id=i.library_id
           WHERE i.asset_id=NEW.asset_id AND i.library_id=NEW.library_id AND b.purpose='original'
       ) SELECT 1 FROM ids WHERE NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND p.blob_id=ids.blob_id)
     )
     OR EXISTS(
       SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND NOT EXISTS(
         SELECT 1 FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND r.blob_id=p.blob_id AND b.purpose='original'
         UNION ALL
         SELECT 1 FROM carlina.managed_ingests i JOIN carlina.blobs b ON b.blob_id=i.blob_id AND b.library_id=i.library_id WHERE i.asset_id=NEW.asset_id AND i.library_id=NEW.library_id AND i.blob_id=p.blob_id AND b.purpose='original'
       )
     ) THEN
    RAISE EXCEPTION 'managed purge intent requires complete pending tombstone plan' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||NEW.purge_id::text AND j.payload=jsonb_build_object('purge_id',NEW.purge_id::text) AND j.state='queued' AND j.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction source purge job' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=NEW.purge_id AND e.transition='requested' AND e.generation=NEW.execution_generation AND e.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction requested event' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=NEW.created_by_user_id AND a.actor_session_id=NEW.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.requested' AND a.subject_type='managed_purge' AND a.subject_id=NEW.purge_id::text AND a.outcome='success' AND a.request_id=NEW.request_id AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge intent requires same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER managed_purge_intents_publication AFTER INSERT ON carlina.managed_purge_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_intent_publication();

-- Events are proof-bearing state-machine facts, not a caller-writable way to
-- satisfy an asset/epoch validator.  Each event must be reverse-linked to the
-- matching intent transition and durable worker witness in this transaction.
CREATE FUNCTION carlina.validate_managed_purge_event_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record;
BEGIN
  SELECT * INTO i FROM carlina.managed_purge_intents WHERE purge_id=NEW.purge_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id THEN
    RAISE EXCEPTION 'managed purge event lacks exact intent' USING ERRCODE='23514';
  END IF;
  IF NEW.transition='requested' THEN
    -- The intent publication validator owns the same-xact confirmation, job,
    -- audit, plan and epoch proof.  This reverse-link prevents a standalone
    -- requested event from naming an unrelated intent/asset while avoiding a
    -- fragile dependence on later in-transaction row-version bookkeeping.
    IF NEW.generation<>i.execution_generation OR i.state<>'pending'
       OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=i.asset_id AND a.lifecycle_purge_id=i.purge_id AND a.state='purge_pending' AND a.lifecycle_generation=i.execution_generation) THEN
      RAISE EXCEPTION 'managed purge requested event lacks publication proof' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.transition='delete_started' THEN
    IF NEW.generation<>i.execution_generation OR NEW.failure_code IS NOT NULL OR NOT EXISTS(
      SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.jobs j ON j.job_id=p.delete_started_job_id
      WHERE p.purge_id=i.purge_id AND p.delete_started_at IS NOT NULL AND j.queue='source' AND j.kind='source.purge'
        AND j.idempotency_key='source.purge.'||i.purge_id::text AND p.xmin::text::xid8=pg_current_xact_id() AND j.xmin::text::xid8=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'managed purge delete marker event lacks exact lease proof' USING ERRCODE='23514'; END IF;
  ELSIF NEW.transition IN ('completed','rolled_back','reconcile_required') THEN
    IF i.state<>NEW.transition OR i.completed_at IS NULL OR NEW.generation<>(CASE WHEN NEW.transition='reconcile_required' THEN i.execution_generation ELSE i.execution_generation+1 END) THEN
      RAISE EXCEPTION 'managed purge terminal event lacks exact terminal intent' USING ERRCODE='23514';
    END IF;
  ELSE
    RAISE EXCEPTION 'managed purge event transition is not permitted' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER managed_purge_events_publication AFTER INSERT ON carlina.managed_purge_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_event_publication();

CREATE FUNCTION carlina.validate_managed_purge_intent_terminal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE expected_generation bigint; expected_event text;
BEGIN
  IF NEW.state=OLD.state THEN RETURN NULL; END IF;
  IF NOT ((OLD.state='pending' AND NEW.state IN ('completed','rolled_back','reconcile_required')) OR (OLD.state='reconcile_required' AND NEW.state='completed'))
     OR NEW.completed_at IS NULL THEN
    RAISE EXCEPTION 'managed purge terminal intent transition is not permitted' USING ERRCODE='23514';
  END IF;
  expected_event:=NEW.state;
  expected_generation:=CASE WHEN NEW.state='reconcile_required' THEN NEW.execution_generation ELSE NEW.execution_generation+1 END;
  IF NEW.state='completed' AND (EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (p.verified_at IS NULL OR b.state<>'purged'))
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='purged' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=expected_generation AND a.purged_at IS NOT NULL)) THEN
    RAISE EXCEPTION 'managed purge completion lacks complete tombstone plan' USING ERRCODE='23514';
  END IF;
  IF NEW.state='rolled_back' AND (EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=NEW.purge_id AND (p.delete_started_at IS NOT NULL OR b.state<>'available'))
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='trashed' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=expected_generation AND a.purged_at IS NULL)) THEN
    RAISE EXCEPTION 'managed purge rollback lacks untouched available plan' USING ERRCODE='23514';
  END IF;
  IF NEW.state='reconcile_required' AND (NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p WHERE p.purge_id=NEW.purge_id AND p.delete_started_at IS NOT NULL)
      OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.state='purge_pending' AND a.lifecycle_purge_id=NEW.purge_id AND a.lifecycle_generation=NEW.execution_generation)) THEN
    RAISE EXCEPTION 'managed purge reconciliation lacks causal marker' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=NEW.purge_id AND e.transition=expected_event AND e.generation=expected_generation AND e.failure_code IS NOT DISTINCT FROM NEW.failure_code AND e.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=NEW.created_by_user_id AND a.actor_session_id=NEW.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.'||expected_event AND a.subject_type='managed_purge' AND a.subject_id=NEW.purge_id::text AND a.request_id=NEW.request_id AND a.xmin::text::xid8=pg_current_xact_id())
     OR (NEW.state IN ('completed','rolled_back') AND NOT EXISTS(SELECT 1 FROM carlina.trash_library_projection_states p WHERE p.library_id=NEW.library_id AND p.last_projection_xid=pg_current_xact_id()))
     OR NOT EXISTS(SELECT 1 FROM carlina.jobs j JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=j.attempt_count WHERE j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||NEW.purge_id::text AND j.state IN ('succeeded','dead','cancelled') AND j.xmin::text::xid8=pg_current_xact_id() AND ja.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge terminal intent requires exact event audit epoch and terminal job' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER managed_purge_intents_terminal AFTER UPDATE OF state,failure_code,completed_at ON carlina.managed_purge_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_intent_terminal();

-- Purge provenance is a one-way lifecycle state machine.  The older
-- source-mutation trigger remains responsible for rows with no purge
-- provenance; this companion validator seals the new provenance columns and
-- makes every lifecycle publication carry exact intent/event/audit/epoch proof.
CREATE FUNCTION carlina.validate_managed_purge_asset_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record; transition_name text;
BEGIN
  IF OLD.lifecycle_purge_id IS NULL AND NEW.lifecycle_purge_id IS NULL
     AND OLD.purged_at IS NOT DISTINCT FROM NEW.purged_at THEN RETURN NULL; END IF;
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id
     OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.lifecycle_purge_id IS NULL THEN
    RAISE EXCEPTION 'managed purge lifecycle provenance is immutable and generation fenced' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.managed_purge_intents WHERE purge_id=NEW.lifecycle_purge_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'managed purge lifecycle lacks exact intent provenance' USING ERRCODE='23514';
  END IF;
  IF OLD.state='trashed' AND NEW.state='purge_pending' AND OLD.lifecycle_purge_id IS NULL
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested';
  ELSIF OLD.state='purge_pending' AND NEW.state='purged' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NOT NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='completed'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.verified_at IS NULL OR b.state<>'purged')) THEN
    transition_name:='completed';
  ELSIF OLD.state='purge_pending' AND NEW.state='trashed' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='rolled_back'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.delete_started_at IS NOT NULL OR b.state<>'available')) THEN
    transition_name:='rolled_back';
  ELSE
    RAISE EXCEPTION 'managed purge lifecycle transition is not permitted' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=i.purge_id AND e.asset_id=NEW.asset_id AND e.library_id=NEW.library_id AND e.transition=transition_name AND e.generation=NEW.lifecycle_generation AND e.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.'||transition_name AND a.subject_type='managed_purge' AND a.subject_id=i.purge_id::text AND a.outcome='success' AND a.request_id=i.request_id AND (a.details->>'generation')=NEW.lifecycle_generation::text AND a.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.trash_library_projection_states p WHERE p.library_id=NEW.library_id AND p.last_projection_xid=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge lifecycle requires same-transaction event audit and Trash epoch' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER assets_managed_purge_transition
AFTER UPDATE OF state,lifecycle_generation,lifecycle_purge_id,purged_at ON carlina.assets
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_asset_transition();

-- Blob tombstones fence all new publication.  They are themselves sensitive
-- state, so only the exact command publication, verified worker completion,
-- or pre-effect rollback transitions below may change them.  In particular a
-- bare UPDATE blobs SET state='purge_pending' is rejected (55000).
CREATE FUNCTION carlina.guard_managed_purge_blob_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state IS NOT DISTINCT FROM OLD.state THEN RETURN NEW; END IF;
  IF OLD.state NOT IN ('purge_pending','purged') AND NEW.state NOT IN ('purge_pending','purged') THEN RETURN NEW; END IF;
  IF OLD.state='available' AND NEW.state='purge_pending' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.xmin::text::xid8=pg_current_xact_id() AND i.xmin::text::xid8=pg_current_xact_id()
      AND i.state='pending'
  ) THEN RETURN NEW; END IF;
  IF OLD.state='purge_pending' AND NEW.state='purged' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.delete_started_at IS NOT NULL AND p.verified_at IS NOT NULL
      AND i.state IN ('pending','reconcile_required')
  ) THEN RETURN NEW; END IF;
  IF OLD.state='purge_pending' AND NEW.state='available' AND EXISTS(
    SELECT 1 FROM carlina.managed_purge_plan_items p
    JOIN carlina.managed_purge_intents i ON i.purge_id=p.purge_id
    WHERE p.blob_id=NEW.blob_id AND p.library_id=NEW.library_id
      AND p.delete_started_at IS NULL AND i.state='rolled_back'
  ) THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'managed purge blob tombstone is immutable' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER blobs_managed_purge_state_guard BEFORE UPDATE OF state ON carlina.blobs FOR EACH ROW EXECUTE FUNCTION carlina.guard_managed_purge_blob_state();

CREATE FUNCTION carlina.validate_managed_purge_plan_marker() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.delete_started_at IS NULL AND NEW.delete_started_at IS NOT NULL THEN
    IF NOT EXISTS(
      SELECT 1 FROM carlina.managed_purge_intents i
      JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
      JOIN carlina.jobs j ON j.job_id=NEW.delete_started_job_id
      JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=NEW.delete_started_attempt AND ja.lease_token=NEW.delete_started_lease_token
      WHERE i.purge_id=NEW.purge_id AND a.lifecycle_purge_id=i.purge_id AND a.state='purge_pending' AND a.lifecycle_generation=i.execution_generation
        AND j.queue='source' AND j.kind='source.purge' AND j.idempotency_key='source.purge.'||i.purge_id::text
        AND j.state='running' AND j.lease_token=NEW.delete_started_lease_token AND j.attempt_count=NEW.delete_started_attempt
        AND j.lease_expires_at>clock_timestamp() AND j.cancel_requested_at IS NULL AND ja.status='running'
        AND j.xmin::text::xid8=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'managed purge marker requires exact live heartbeated lease' USING ERRCODE='23514'; END IF;
  END IF;
  IF OLD.verified_at IS NULL AND NEW.verified_at IS NOT NULL AND NOT (
    EXISTS(
      SELECT 1 FROM carlina.jobs j JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=NEW.delete_started_attempt AND ja.lease_token=NEW.delete_started_lease_token
      WHERE j.job_id=NEW.delete_started_job_id AND j.queue='source' AND j.kind='source.purge' AND j.lease_token=NEW.delete_started_lease_token AND j.xmin::text::xid8=pg_current_xact_id()
    ) OR EXISTS(
      SELECT 1 FROM carlina.managed_purge_intents i JOIN carlina.jobs j ON j.idempotency_key='source.purge.'||i.purge_id::text
      WHERE i.purge_id=NEW.purge_id AND j.queue='source' AND j.kind='source.purge' AND j.xmin::text::xid8=pg_current_xact_id()
    )
  ) THEN RAISE EXCEPTION 'managed purge verification requires exact current or recovery lease proof' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER managed_purge_plan_marker_valid AFTER UPDATE OF delete_started_at,verified_at ON carlina.managed_purge_plan_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_managed_purge_plan_marker();

-- A terminal/pending purge tombstone is never a publication source. This
-- fences future immutable revision and managed-ingest references before any
-- store deletion begins.
CREATE FUNCTION carlina.reject_purged_blob_reference() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS(SELECT 1 FROM carlina.blobs b WHERE b.blob_id=NEW.blob_id AND b.library_id=NEW.library_id AND b.state IN ('purge_pending','purged') FOR SHARE) THEN
    RAISE EXCEPTION 'purge tombstone cannot receive a new reference' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER asset_revisions_purged_blob_guard BEFORE INSERT ON carlina.asset_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference();
CREATE TRIGGER managed_ingests_purged_blob_guard BEFORE INSERT ON carlina.managed_ingests FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference();

CREATE FUNCTION carlina.reject_purged_blob_reference_value(ref_blob uuid, ref_library uuid) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF ref_blob IS NOT NULL AND EXISTS(SELECT 1 FROM carlina.blobs b WHERE b.blob_id=ref_blob AND b.library_id=ref_library AND b.state IN ('purge_pending','purged') FOR SHARE) THEN
    RAISE EXCEPTION 'purge tombstone cannot receive a new reference' USING ERRCODE='23514';
  END IF;
END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_cache() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.cache_blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_derivative() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_tile() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_source() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.source_blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_eviction() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE FUNCTION carlina.reject_purged_blob_reference_eviction_head() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM carlina.reject_purged_blob_reference_value(NEW.active_blob_id,NEW.library_id); PERFORM carlina.reject_purged_blob_reference_value(NEW.next_blob_id,NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER asset_revisions_purged_blob_update_guard BEFORE UPDATE OF blob_id,library_id ON carlina.asset_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference();
CREATE TRIGGER managed_ingests_purged_blob_update_guard BEFORE UPDATE OF blob_id,library_id ON carlina.managed_ingests FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference();
CREATE TRIGGER source_materializations_purged_blob_guard BEFORE INSERT OR UPDATE OF cache_blob_id,library_id ON carlina.source_materializations FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_cache();
CREATE TRIGGER derivatives_purged_blob_guard BEFORE INSERT OR UPDATE OF blob_id,library_id ON carlina.derivatives FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_derivative();
CREATE TRIGGER deep_zoom_tiles_purged_blob_guard BEFORE INSERT OR UPDATE OF blob_id,library_id ON carlina.deep_zoom_tiles FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_tile();
CREATE TRIGGER derivative_operations_purged_blob_guard BEFORE INSERT OR UPDATE OF source_blob_id,library_id ON carlina.derivative_operations FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_source();
CREATE TRIGGER deep_zoom_pyramids_purged_blob_guard BEFORE INSERT OR UPDATE OF source_blob_id,library_id ON carlina.deep_zoom_pyramids FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_source();
CREATE TRIGGER deep_zoom_eviction_blobs_purged_blob_guard BEFORE INSERT OR UPDATE OF blob_id,library_id ON carlina.deep_zoom_eviction_blobs FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_eviction();
CREATE TRIGGER deep_zoom_evictions_purged_blob_guard BEFORE INSERT OR UPDATE OF active_blob_id,next_blob_id,library_id ON carlina.deep_zoom_evictions FOR EACH ROW EXECUTE FUNCTION carlina.reject_purged_blob_reference_eviction_head();

CREATE OR REPLACE FUNCTION carlina.validate_trash_library_projection_event_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='UPDATE' AND NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id())
     AND NOT EXISTS(SELECT 1 FROM carlina.retention_projection_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id())
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.library_id=NEW.library_id AND e.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'trash library projection requires same-transaction lifecycle, retention or purge event' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

COMMENT ON TABLE carlina.managed_purge_intents IS 'Immutable owner-confirmed managed-original purge authority; it retains catalog/history tombstones.';
COMMENT ON TABLE carlina.managed_purge_plan_items IS 'Private frozen physical original-blob plan. Object identity never leaves worker/core storage authority.';
