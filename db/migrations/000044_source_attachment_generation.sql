-- Source attachment is a one-way authority witness.  A source mapping can
-- only be attached while a newly-created asset is still pristine; subsequent
-- managed-original lifecycle publication requires that no attachment has ever
-- occurred, not merely that no source_assets row happens to be visible.

ALTER TABLE carlina.assets
    ADD COLUMN source_attachment_generation bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT assets_source_attachment_generation_nonnegative CHECK(source_attachment_generation >= 0);

UPDATE carlina.assets AS asset
SET source_attachment_generation=1
WHERE EXISTS(
    SELECT 1 FROM carlina.source_assets AS source_asset
    WHERE source_asset.asset_id=asset.asset_id AND source_asset.library_id=asset.library_id
);

CREATE FUNCTION carlina.guard_source_attachment_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.source_attachment_generation IS DISTINCT FROM OLD.source_attachment_generation THEN
    IF NEW.source_attachment_generation<>OLD.source_attachment_generation+1 OR pg_trigger_depth()<>2 THEN
      RAISE EXCEPTION 'source attachment generation may advance only through source asset insertion' USING ERRCODE='23514';
    END IF;
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER assets_guard_source_attachment_generation
BEFORE UPDATE OF source_attachment_generation ON carlina.assets
FOR EACH ROW EXECUTE FUNCTION carlina.guard_source_attachment_generation();

CREATE FUNCTION carlina.advance_source_attachment_generation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE advanced bigint;
BEGIN
  IF TG_OP='UPDATE' AND NEW.asset_id=OLD.asset_id AND NEW.library_id=OLD.library_id THEN
    RETURN NEW;
  END IF;
  UPDATE carlina.assets
  SET source_attachment_generation=source_attachment_generation+1,
      updated_at=clock_timestamp()
  WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id
    AND state='active'
    AND lifecycle_generation=0
    AND lifecycle_mutation_id IS NULL
  RETURNING source_attachment_generation INTO advanced;
  IF advanced IS NULL THEN
    RAISE EXCEPTION 'source asset attachment requires pristine active asset lifecycle authority' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER source_assets_advance_attachment_generation
BEFORE INSERT OR UPDATE OF asset_id,library_id ON carlina.source_assets
FOR EACH ROW EXECUTE FUNCTION carlina.advance_source_attachment_generation();

CREATE OR REPLACE FUNCTION carlina.validate_source_mutation_asset_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record; transition_name text; expected_to text; expected_from text; managed_original boolean;
BEGIN
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition must advance exactly one fenced generation without replacing its revision' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.lifecycle_mutation_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition lacks exact mutation provenance' USING ERRCODE='23514';
  END IF;
  IF NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested'; expected_from:=CASE i.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END; expected_to:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END;
  ELSIF NEW.lifecycle_generation=i.execution_generation+1 THEN
    transition_name:=CASE WHEN NEW.state IN ('active','trashed') AND NEW.state<>CASE i.operation WHEN 'trash' THEN 'trashed' ELSE 'active' END THEN 'rolled_back' ELSE 'completed' END;
    expected_from:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END; expected_to:=NEW.state;
  ELSE RAISE EXCEPTION 'asset lifecycle generation does not belong to mutation intent' USING ERRCODE='23514'; END IF;
  IF OLD.state<>expected_from OR NEW.state<>expected_to OR NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.asset_id=NEW.asset_id AND e.generation=NEW.lifecycle_generation AND e.mutation_id=i.mutation_id AND e.transition=transition_name AND e.from_state=OLD.state AND e.to_state=NEW.state AND e.observed_revision_id=NEW.current_revision_id) THEN
    RAISE EXCEPTION 'asset lifecycle publication is unlinked or rewinds state' USING ERRCODE='23514';
  END IF;
  SELECT TRUE INTO managed_original FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.revision_id=NEW.current_revision_id AND r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND r.state='ready' AND b.state='available' AND b.purpose='original' FOR SHARE OF r,b;
  IF NEW.source_attachment_generation<>0 OR managed_original IS DISTINCT FROM TRUE OR EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN
    RAISE EXCEPTION 'source mutation requires current managed original authority' USING ERRCODE='23514';
  END IF;
  IF transition_name='requested' AND NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE s.session_id=i.created_by_session_id AND s.user_id=i.created_by_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF s,u,m) THEN
    RAISE EXCEPTION 'source mutation request requires live session contributor authority' USING ERRCODE='23514';
  END IF;
  IF transition_name='completed' AND NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE u.user_id=i.created_by_user_id AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF u,m) THEN
    RAISE EXCEPTION 'source mutation terminal publication requires live durable contributor authority' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='source_mutation.'||i.operation AND a.subject_type='source_mutation' AND a.subject_id=i.mutation_id::text AND a.outcome='success' AND a.request_id=i.request_id AND a.details=jsonb_build_object('operation',i.operation,'transition',transition_name,'generation',NEW.lifecycle_generation) AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'source mutation publication requires matching same-transaction audit' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

COMMENT ON COLUMN carlina.assets.source_attachment_generation IS 'Monotonic source-attachment witness. A nonzero value permanently disqualifies the asset from managed-original mutation authority.';
