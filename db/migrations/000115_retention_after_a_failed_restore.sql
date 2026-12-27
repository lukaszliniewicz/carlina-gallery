-- A photo is in the trash after it was moved there, and also after a restore
-- that failed. This only knew the first, so a hold on such a photo was refused.
-- Nothing else in the function has changed.
CREATE OR REPLACE FUNCTION carlina.validate_retention_projection_event() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE actor_user uuid; actor_session uuid; operation_name text; subject text; event_type_name text; g bigint; observed_revision uuid; target_live boolean;
BEGIN
  IF NEW.event_kind='policy' THEN
    SELECT created_by_user_id,created_by_session_id,'set',policy_revision_id::text,generation INTO actor_user,actor_session,operation_name,subject,g FROM carlina.retention_library_policy_revisions WHERE policy_revision_id=NEW.policy_revision_id AND library_id=NEW.library_id;
    event_type_name:='retention.policy.set';
  ELSE
    SELECT created_by_user_id,created_by_session_id,operation,hold_revision_id::text,generation,observed_revision_id INTO actor_user,actor_session,operation_name,subject,g,observed_revision FROM carlina.asset_retention_hold_revisions WHERE hold_revision_id=NEW.hold_revision_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    event_type_name:='retention.hold.'||operation_name;
    -- A hold is a Trash-surface command, not general asset metadata. Reprove
    -- the exact current lifecycle/source authority here so direct DML cannot
    -- publish a syntactically coherent head for active, stale or revoked data.
    SELECT TRUE INTO target_live FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
      WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=observed_revision AND a.state IN ('trash_pending','trashed','restore_pending') AND r.state='ready' AND b.state='available' AND a.source_attachment_generation=0 AND b.purpose='original' AND NOT EXISTS(SELECT 1 FROM carlina.source_assets managed_source WHERE managed_source.asset_id=a.asset_id AND managed_source.library_id=a.library_id)
      FOR SHARE OF a,r,b;
    IF target_live IS DISTINCT FROM TRUE THEN
      SELECT TRUE INTO target_live FROM carlina.assets a JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
        JOIN carlina.source_assets sa ON sa.asset_id=a.asset_id AND sa.library_id=a.library_id
        JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
        JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
        JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
        JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
        JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
        JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=sa.library_id AND owner_membership.user_id=ca.user_id
        JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active'
        JOIN carlina.source_selection_policies policy ON policy.policy_id=sb.active_policy_id AND policy.source_binding_id=sb.source_binding_id
        JOIN carlina.source_selection_decisions decision ON decision.source_object_id=so.source_object_id AND decision.policy_id=policy.policy_id AND decision.source_binding_id=sb.source_binding_id
        JOIN carlina.source_mutation_intents intent ON intent.mutation_id=a.lifecycle_mutation_id AND intent.target_kind='nextcloud_dav'
        WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=observed_revision AND a.state IN ('trash_pending','trashed','restore_pending') AND r.state='ready' AND b.state='available'
          AND so.mutation_id=intent.mutation_id AND so.mutation_generation=a.lifecycle_generation AND NOT so.is_collection
          AND ((a.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND intent.execution_generation=a.lifecycle_generation) OR (a.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND intent.execution_generation+1=a.lifecycle_generation))
          AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision AND ca.state='active' AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor') AND decision.action='include'
        FOR SHARE OF a,r,b,sa,so,sb,sg,ca,owner_user,owner_membership,credential,policy,decision,intent;
    END IF;
    IF target_live IS DISTINCT FROM TRUE THEN RAISE EXCEPTION 'retention hold publication requires exact current Trash source authority' USING ERRCODE='23514'; END IF;
  END IF;
  IF actor_user IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=s.user_id WHERE s.session_id=actor_session AND s.user_id=actor_user AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner' FOR SHARE OF s,u,m) THEN RAISE EXCEPTION 'retention publication requires live owner session authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=actor_user AND a.actor_session_id=actor_session AND a.library_id=NEW.library_id AND a.event_type=event_type_name AND a.subject_type='retention' AND a.subject_id=subject AND a.outcome='success' AND (a.details->>'generation')=g::text AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'retention publication requires matching same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
