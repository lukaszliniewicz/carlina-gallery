-- Passive, explicitly disclosed, run-scoped analysis. Durable jobs own leases.
CREATE TABLE carlina.analysis_access_grants (
 access_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 library_id uuid NOT NULL REFERENCES carlina.libraries(library_id),
 user_id uuid NOT NULL REFERENCES carlina.users(user_id), auth_revision bigint NOT NULL CHECK(auth_revision>0),
 token_hash character(64) NOT NULL UNIQUE CHECK(token_hash ~ '^[0-9a-f]{64}$'),
 destination text NOT NULL CHECK(length(destination) BETWEEN 1 AND 200 AND destination=btrim(destination)),
 recipe text NOT NULL CHECK(recipe IN ('catalogue','screen')), allow_managed boolean NOT NULL,
 approved_sources jsonb NOT NULL CHECK(jsonb_typeof(approved_sources)='array' AND jsonb_array_length(approved_sources)<=64),
 approved_external boolean NOT NULL CHECK(approved_external),
 created_at timestamptz NOT NULL DEFAULT statement_timestamp(), expires_at timestamptz NOT NULL,
 CHECK(expires_at>=created_at+interval '300 seconds' AND expires_at<=created_at+interval '7 days'), CHECK(allow_managed OR jsonb_array_length(approved_sources)>0), UNIQUE(access_id,library_id)
);
CREATE TABLE carlina.analysis_access_revocations (
 access_id uuid PRIMARY KEY REFERENCES carlina.analysis_access_grants(access_id),
 library_id uuid NOT NULL REFERENCES carlina.libraries(library_id),
 user_id uuid NOT NULL REFERENCES carlina.users(user_id), created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(access_id,library_id) REFERENCES carlina.analysis_access_grants(access_id,library_id)
);
CREATE TABLE carlina.analysis_runs (
 run_id uuid PRIMARY KEY, access_id uuid NOT NULL, library_id uuid NOT NULL,
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 1 AND 512), request_digest character(64) NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 definition jsonb NOT NULL CHECK(jsonb_typeof(definition)='object'), manifest jsonb NOT NULL CHECK(jsonb_typeof(manifest)='object'),
 manifest_hash character(64) NOT NULL CHECK(manifest_hash ~ '^[0-9a-f]{64}$'),
 taxonomy_version_id uuid NOT NULL, policy_binding_id uuid NOT NULL, policy_generation bigint NOT NULL CHECK(policy_generation>0),
 policy_id uuid NOT NULL, policy_digest character(64) NOT NULL CHECK(policy_digest ~ '^[0-9a-f]{64}$'),
 item_count integer NOT NULL CHECK(item_count BETWEEN 1 AND 1000),
 batch_size integer NOT NULL CHECK(batch_size BETWEEN 1 AND 8), max_in_flight integer NOT NULL CHECK(max_in_flight BETWEEN 1 AND 4),
 lease_seconds integer NOT NULL CHECK(lease_seconds BETWEEN 30 AND 900), created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(access_id,library_id) REFERENCES carlina.analysis_access_grants(access_id,library_id),
 FOREIGN KEY(taxonomy_version_id,library_id) REFERENCES carlina.taxonomy_versions(taxonomy_version_id,library_id),
 FOREIGN KEY(policy_binding_id,library_id,policy_generation) REFERENCES carlina.library_derivative_policy_bindings(binding_id,library_id,generation),
 UNIQUE(access_id,request_key), UNIQUE(run_id,library_id)
);
CREATE TABLE carlina.analysis_run_states (
 run_id uuid PRIMARY KEY REFERENCES carlina.analysis_runs(run_id), generation bigint NOT NULL DEFAULT 1 CHECK(generation BETWEEN 1 AND 2),
 cancelled_at timestamptz, publication_generation bigint NOT NULL DEFAULT 0 CHECK(publication_generation>=0), CHECK((generation=1 AND cancelled_at IS NULL) OR (generation=2 AND cancelled_at IS NOT NULL))
);
CREATE TABLE carlina.analysis_run_items (
 item_id uuid PRIMARY KEY, run_id uuid NOT NULL, library_id uuid NOT NULL, ordinal integer NOT NULL CHECK(ordinal BETWEEN 1 AND 1000),
 asset_id uuid NOT NULL, revision_id uuid NOT NULL, derivative_id uuid NOT NULL REFERENCES carlina.derivatives(derivative_id),
 input_sha256 character(64) NOT NULL CHECK(input_sha256 ~ '^[0-9a-f]{64}$'), input_bytes bigint NOT NULL CHECK(input_bytes BETWEEN 1 AND 4194304),
 width integer NOT NULL CHECK(width>0),height integer NOT NULL CHECK(height>0),
 source_attachment_generation bigint NOT NULL CHECK(source_attachment_generation>=0), focal_revision bigint NOT NULL CHECK(focal_revision>0),
 job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs(job_id),
 FOREIGN KEY(run_id,library_id) REFERENCES carlina.analysis_runs(run_id,library_id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
 FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
 FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
 UNIQUE(run_id,ordinal),UNIQUE(run_id,asset_id),UNIQUE(item_id,run_id)
);
CREATE TABLE carlina.analysis_batches (
 batch_id uuid PRIMARY KEY, run_id uuid NOT NULL REFERENCES carlina.analysis_runs(run_id),
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 1 AND 512), request_digest character(64) NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 worker_id text NOT NULL CHECK(length(worker_id) BETWEEN 1 AND 200 AND worker_id=btrim(worker_id)),
 batch_token text NOT NULL CHECK(batch_token ~ '^[A-Za-z0-9_-]{43}$'), generation bigint NOT NULL CHECK(generation>0),
 reason text NOT NULL DEFAULT '' CHECK(reason IN ('','batch_budget')),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(), UNIQUE(run_id,request_key),UNIQUE(batch_id,run_id)
);
CREATE TABLE carlina.analysis_batch_items (
 batch_id uuid NOT NULL,run_id uuid NOT NULL,item_id uuid NOT NULL,job_id uuid NOT NULL REFERENCES carlina.jobs(job_id),
 lease_token uuid NOT NULL, attempt integer NOT NULL CHECK(attempt>0), lease_expires_at timestamptz NOT NULL,
 PRIMARY KEY(batch_id,item_id),
 FOREIGN KEY(batch_id,run_id) REFERENCES carlina.analysis_batches(batch_id,run_id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(item_id,run_id) REFERENCES carlina.analysis_run_items(item_id,run_id),
 FOREIGN KEY(job_id,attempt) REFERENCES carlina.job_attempts(job_id,attempt_number)
);
CREATE TABLE carlina.analysis_submissions (
 submission_id uuid PRIMARY KEY,run_id uuid NOT NULL REFERENCES carlina.analysis_runs(run_id),batch_id uuid NOT NULL,
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 1 AND 512), request_digest character(64) NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 receipt jsonb NOT NULL CHECK(jsonb_typeof(receipt)='object'),publication_generation bigint NOT NULL CHECK(publication_generation>0),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(batch_id,run_id) REFERENCES carlina.analysis_batches(batch_id,run_id),
 UNIQUE(run_id,request_key),UNIQUE(run_id,publication_generation),UNIQUE(submission_id,run_id,batch_id)
);
CREATE TABLE carlina.analysis_component_results (
 item_id uuid NOT NULL,run_id uuid NOT NULL,batch_id uuid NOT NULL,submission_id uuid NOT NULL,
 component text NOT NULL CHECK(component IN ('tags','caption','ocr','landmarks')),
 result jsonb NOT NULL CHECK(jsonb_typeof(result)='object' AND result->>'source'='model' AND result->>'status' IN ('ok','failed','not_assessed')),
 publication_generation bigint NOT NULL CHECK(publication_generation>0),
 PRIMARY KEY(item_id,component),
 FOREIGN KEY(item_id,run_id) REFERENCES carlina.analysis_run_items(item_id,run_id),
 FOREIGN KEY(batch_id,item_id) REFERENCES carlina.analysis_batch_items(batch_id,item_id),
 FOREIGN KEY(submission_id,run_id,batch_id) REFERENCES carlina.analysis_submissions(submission_id,run_id,batch_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE carlina.analysis_review_revisions (
 review_revision_id uuid PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,library_id uuid NOT NULL,
 generation bigint NOT NULL CHECK(generation>0),user_id uuid NOT NULL REFERENCES carlina.users(user_id),session_id uuid NOT NULL,
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 1 AND 512), request_digest character(64) NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(session_id,user_id) REFERENCES carlina.sessions(session_id,user_id),
 FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
 FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
 FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
 UNIQUE(asset_id,revision_id,generation),UNIQUE(asset_id,revision_id,user_id,request_key),
 UNIQUE(review_revision_id,asset_id,revision_id,library_id,generation)
);
CREATE TABLE carlina.analysis_review_states (
 asset_id uuid NOT NULL,revision_id uuid NOT NULL,library_id uuid NOT NULL,generation bigint NOT NULL DEFAULT 0 CHECK(generation>=0),head_id uuid,
 PRIMARY KEY(asset_id,revision_id),
 FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
 FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
 FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
 FOREIGN KEY(head_id,asset_id,revision_id,library_id,generation) REFERENCES carlina.analysis_review_revisions(review_revision_id,asset_id,revision_id,library_id,generation),
 CHECK((generation=0 AND head_id IS NULL) OR (generation>0 AND head_id IS NOT NULL))
);
CREATE FUNCTION carlina.reject_analysis_history_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'analysis history is immutable' USING ERRCODE='55000'; END; $$;
DO $$ DECLARE relation text; BEGIN
 FOREACH relation IN ARRAY ARRAY['analysis_access_grants','analysis_access_revocations','analysis_runs','analysis_run_items','analysis_batches','analysis_batch_items','analysis_submissions','analysis_component_results','analysis_review_revisions'] LOOP
 EXECUTE format('CREATE TRIGGER %I BEFORE UPDATE OR DELETE ON carlina.%I FOR EACH ROW EXECUTE FUNCTION carlina.reject_analysis_history_rewrite()',relation||'_immutable',relation);
 END LOOP;
END; $$;
CREATE FUNCTION carlina.guard_analysis_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'analysis head cannot be deleted' USING ERRCODE='55000'; END IF;
 IF TG_TABLE_NAME='analysis_run_states' THEN
  IF NEW.run_id<>OLD.run_id OR NEW.publication_generation NOT BETWEEN OLD.publication_generation AND OLD.publication_generation+1
   OR NOT ((NEW.generation=OLD.generation AND NEW.cancelled_at IS NOT DISTINCT FROM OLD.cancelled_at)
    OR (OLD.cancelled_at IS NULL AND NEW.cancelled_at IS NOT NULL AND NEW.generation=OLD.generation+1 AND NEW.publication_generation=OLD.publication_generation))
   OR (NEW.publication_generation<>OLD.publication_generation AND NEW.cancelled_at IS NOT NULL)
   THEN RAISE EXCEPTION 'invalid analysis run transition' USING ERRCODE='23514'; END IF;
 ELSE
  IF NEW.asset_id<>OLD.asset_id OR NEW.revision_id<>OLD.revision_id OR NEW.library_id<>OLD.library_id OR NEW.generation<>OLD.generation+1 OR NEW.head_id IS NOT DISTINCT FROM OLD.head_id
   THEN RAISE EXCEPTION 'invalid analysis review transition' USING ERRCODE='23514'; END IF;
 END IF; RETURN NEW;
END; $$;
CREATE TRIGGER analysis_run_states_guard BEFORE UPDATE OR DELETE ON carlina.analysis_run_states FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_head();
CREATE TRIGGER analysis_review_states_guard BEFORE UPDATE OR DELETE ON carlina.analysis_review_states FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_head();
CREATE FUNCTION carlina.guard_analysis_snapshot_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='analysis_run_items' THEN
  IF EXISTS(SELECT 1 FROM carlina.analysis_runs WHERE run_id=NEW.run_id) THEN
   RAISE EXCEPTION 'published analysis snapshot is closed' USING ERRCODE='55000'; END IF;
 ELSIF TG_TABLE_NAME='analysis_batch_items' THEN
  IF EXISTS(SELECT 1 FROM carlina.analysis_batches WHERE batch_id=NEW.batch_id) THEN
   RAISE EXCEPTION 'published analysis snapshot is closed' USING ERRCODE='55000'; END IF;
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER analysis_run_items_closed BEFORE INSERT ON carlina.analysis_run_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_snapshot_member();
CREATE TRIGGER analysis_batch_items_closed BEFORE INSERT ON carlina.analysis_batch_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_snapshot_member();
-- SQL guards protect direct writes as well as the repository's locked path.
-- Same source predicate as internal/access/source_visibility.go; repository
-- transactions additionally lock every mutable witness through access helpers.
CREATE FUNCTION carlina.analysis_current_asset_visible(p_asset uuid,p_library uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
 WHERE asset.asset_id=p_asset AND asset.library_id=p_library AND asset.state='active' AND revision.state='ready' AND (asset.source_attachment_generation=0 OR EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=asset.asset_id AND attached.library_id=asset.library_id)) AND
	(
		(
		EXISTS (
			SELECT 1
			FROM carlina.source_assets AS source_asset
			JOIN carlina.source_objects AS source_object
			  ON source_object.source_object_id = source_asset.source_object_id
			 AND source_object.source_grant_id = source_asset.source_grant_id
			 AND source_object.connector_account_id = source_asset.connector_account_id
			 AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization
			  ON source_materialization.source_object_id = source_object.source_object_id
			 AND source_materialization.source_binding_id = source_asset.source_binding_id
			 AND source_materialization.asset_id = source_asset.asset_id
			 AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.asset_revisions AS source_revision
			  ON source_revision.revision_id = source_materialization.revision_id
			 AND source_revision.asset_id = source_asset.asset_id
			 AND source_revision.library_id = source_asset.library_id
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = source_asset.source_grant_id
			 AND source_grant.connector_account_id = source_asset.connector_account_id
			 AND source_grant.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding
			  ON source_binding.nextcloud_source_grant_id = source_grant.source_grant_id
			 AND source_binding.source_binding_id = source_grant.source_grant_id
			 AND source_binding.kind = 'nextcloud_dav'
			JOIN carlina.source_selection_policies AS source_selection_policy
			  ON source_selection_policy.policy_id = source_binding.active_policy_id
			 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_selection_decision
			  ON source_selection_decision.source_object_id = source_object.source_object_id
			 AND source_selection_decision.policy_id = source_selection_policy.policy_id
			 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.connector_accounts AS connector_account
			  ON connector_account.connector_account_id = source_asset.connector_account_id
			JOIN carlina.users AS source_owner
			  ON source_owner.user_id = connector_account.user_id
			JOIN carlina.library_memberships AS source_owner_membership
			  ON source_owner_membership.library_id = source_asset.library_id
			 AND source_owner_membership.user_id = connector_account.user_id
			WHERE source_asset.asset_id = asset.asset_id
			  AND source_asset.library_id = asset.library_id
			  AND source_materialization.state = 'cached'
			  AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag
			  AND source_materialization.source_byte_length = source_object.content_length
			  AND source_materialization.source_media_type = source_object.media_type
			  AND source_revision.source_filename = source_object.name
			  AND source_revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active'
			  AND NOT source_object.is_collection
			  AND source_grant.state = 'active'
			  AND source_binding.state = 'active'
			  AND source_selection_decision.action = 'include'
			  AND connector_account.state = 'active'
			  AND source_owner.state = 'active'
			  AND source_owner_membership.state = 'active'
			  AND EXISTS (
				SELECT 1
				FROM carlina.connector_credentials AS source_credential
				WHERE source_credential.connector_account_id = connector_account.connector_account_id
				  AND source_credential.secret_kind = 'app_password'
				  AND source_credential.state = 'active'
			  )
		)
		OR EXISTS (
			SELECT 1
			FROM carlina.source_assets AS source_asset
			JOIN carlina.source_objects AS source_object
			  ON source_object.source_object_id = source_asset.source_object_id
			 AND source_object.source_binding_id = source_asset.source_binding_id
			 AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization
			  ON source_materialization.source_object_id = source_object.source_object_id
			 AND source_materialization.source_binding_id = source_asset.source_binding_id
			 AND source_materialization.asset_id = source_asset.asset_id
			 AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.asset_revisions AS source_revision
			  ON source_revision.revision_id = source_materialization.revision_id
			 AND source_revision.asset_id = source_asset.asset_id
			 AND source_revision.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding
			  ON source_binding.source_binding_id = source_asset.source_binding_id
			 AND source_binding.library_id = source_asset.library_id
			 AND source_binding.kind = 'local_readonly'
			JOIN carlina.source_selection_policies AS source_selection_policy
			  ON source_selection_policy.policy_id = source_binding.active_policy_id
			 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_selection_decision
			  ON source_selection_decision.source_object_id = source_object.source_object_id
			 AND source_selection_decision.policy_id = source_selection_policy.policy_id
			 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.users AS source_creator ON source_creator.user_id = source_binding.created_by
			JOIN carlina.library_memberships AS source_creator_membership
			  ON source_creator_membership.library_id = source_binding.library_id
			 AND source_creator_membership.user_id = source_binding.created_by
			WHERE source_asset.asset_id = asset.asset_id
			  AND source_asset.library_id = asset.library_id
			  AND source_materialization.state = 'cached'
			  AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag
			  AND source_materialization.source_byte_length = source_object.content_length
			  AND source_materialization.source_media_type = source_object.media_type
			  AND source_revision.source_filename = source_object.name
			  AND source_revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active'
			  AND NOT source_object.is_collection
			  AND source_binding.state = 'active'
			  AND source_binding.runtime_available
			  AND source_selection_decision.action = 'include'
			  AND source_creator.state = 'active'
			  AND source_creator_membership.state = 'active'
			  AND source_creator_membership.role IN ('owner', 'manager', 'contributor')
		)
		)
		OR (
			NOT EXISTS (
				SELECT 1
				FROM carlina.source_assets AS managed_local_source_asset
				WHERE managed_local_source_asset.asset_id = asset.asset_id
				  AND managed_local_source_asset.library_id = asset.library_id
			)
			AND current_revision_blob.purpose = 'original'
		)
	)
); $$;
CREATE FUNCTION carlina.analysis_grant_sources_current(p_access uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS(
 SELECT 1 FROM carlina.analysis_access_grants g CROSS JOIN LATERAL jsonb_array_elements(g.approved_sources) approved
 WHERE g.access_id=p_access AND NOT EXISTS(
 SELECT 1 FROM carlina.source_bindings b WHERE b.source_binding_id=(approved->>'id')::uuid AND b.library_id=g.library_id AND b.state='active'
 AND b.active_policy_id=(approved->>'policy_id')::uuid AND b.selection_generation=(approved->>'selection')::bigint AND b.authority_revision=(approved->>'authority')::bigint AND b.kind=approved->>'kind'
 AND ((b.kind='local_readonly' AND b.runtime_available AND EXISTS(SELECT 1 FROM carlina.library_memberships m WHERE m.library_id=g.library_id AND m.user_id=g.user_id AND m.state='active' AND m.role='owner'))
 OR (b.kind='nextcloud_dav' AND b.nextcloud_source_grant_id=(approved->>'grant_id')::uuid AND EXISTS(SELECT 1 FROM carlina.source_grants sg JOIN carlina.connector_accounts c ON c.connector_account_id=sg.connector_account_id WHERE sg.source_grant_id=b.nextcloud_source_grant_id AND sg.library_id=g.library_id AND sg.state='active' AND sg.grant_revision=(approved->>'grant_revision')::bigint AND c.connector_account_id=(approved->>'connector_id')::uuid AND c.state='active' AND c.user_id=g.user_id))))
 ); $$;
CREATE FUNCTION carlina.guard_analysis_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record; i record; b record; g record;
BEGIN
 SELECT * INTO r FROM carlina.analysis_runs WHERE run_id=NEW.run_id;
 SELECT * INTO i FROM carlina.analysis_run_items WHERE item_id=NEW.item_id AND run_id=NEW.run_id;
 SELECT * INTO b FROM carlina.analysis_batches WHERE batch_id=NEW.batch_id AND run_id=NEW.run_id;
 SELECT * INTO g FROM carlina.analysis_access_grants WHERE access_id=r.access_id;
 IF r IS NULL OR i IS NULL OR b IS NULL OR g IS NULL
 OR EXISTS(SELECT 1 FROM carlina.analysis_submissions WHERE submission_id=NEW.submission_id)
 OR NOT (r.manifest->'components' ? NEW.component)
 OR NOT carlina.analysis_grant_sources_current(g.access_id)
 OR NOT carlina.analysis_current_asset_visible(i.asset_id,r.library_id)
 OR NOT ((g.allow_managed AND i.source_attachment_generation=0 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=i.asset_id AND sa.library_id=r.library_id))
 OR EXISTS(SELECT 1 FROM carlina.source_assets sa CROSS JOIN LATERAL jsonb_array_elements(g.approved_sources) approved WHERE sa.asset_id=i.asset_id AND sa.library_id=r.library_id AND sa.source_binding_id=(approved->>'id')::uuid))
 OR g.expires_at<=clock_timestamp() OR EXISTS(SELECT 1 FROM carlina.analysis_access_revocations WHERE access_id=g.access_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=r.library_id
  WHERE u.user_id=g.user_id AND u.state='active' AND u.auth_revision=g.auth_revision AND m.state='active' AND m.role IN ('owner','manager'))
 OR NOT EXISTS(SELECT 1 FROM carlina.analysis_run_states s WHERE s.run_id=r.run_id AND s.cancelled_at IS NULL AND s.generation=b.generation AND s.publication_generation=NEW.publication_generation)
 OR NOT EXISTS(SELECT 1 FROM carlina.analysis_batch_items bi JOIN carlina.jobs j ON j.job_id=bi.job_id
  JOIN carlina.job_attempts a ON a.job_id=j.job_id AND a.attempt_number=bi.attempt AND a.lease_token=bi.lease_token
  WHERE bi.batch_id=b.batch_id AND bi.item_id=i.item_id AND bi.job_id=i.job_id AND j.state='running' AND j.cancel_requested_at IS NULL
   AND j.lease_owner=b.worker_id AND j.lease_token=bi.lease_token AND j.attempt_count=bi.attempt AND j.lease_expires_at>clock_timestamp() AND a.status='running'
   AND j.queue='analysis-'||replace(r.run_id::text,'-','') AND j.kind='analysis-asset-v1' AND j.payload=jsonb_build_object('item_id',i.item_id::text))
 OR NOT EXISTS(SELECT 1 FROM carlina.assets a JOIN carlina.asset_revisions v ON v.revision_id=a.current_revision_id AND v.asset_id=a.asset_id AND v.library_id=a.library_id
  JOIN carlina.derivatives d ON d.derivative_id=i.derivative_id AND d.asset_id=a.asset_id AND d.revision_id=v.revision_id AND d.library_id=a.library_id
  JOIN carlina.blobs blob ON blob.blob_id=d.blob_id AND blob.library_id=d.library_id
  JOIN carlina.derivative_variants variant ON variant.variant_id=d.variant_id AND variant.policy_id=r.policy_id
  JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=r.policy_id
  JOIN carlina.derivative_formats format ON format.format_id=variant.format_id AND format.policy_id=r.policy_id
  WHERE a.asset_id=i.asset_id AND a.library_id=r.library_id AND a.state='active' AND v.state='ready' AND v.revision_id=i.revision_id
   AND a.focal_revision=i.focal_revision AND a.source_attachment_generation=i.source_attachment_generation
   AND d.source_focal_revision=i.focal_revision AND d.derivative_policy_binding_id=r.policy_binding_id AND d.derivative_policy_binding_generation=r.policy_generation
   AND d.completed_at IS NOT NULL AND blob.state='available' AND blob.sha256=i.input_sha256 AND blob.byte_length=i.input_bytes AND blob.media_type='image/jpeg'
   AND d.output_width=i.width AND d.output_height=i.height AND recipe.recipe_key=g.recipe AND recipe.fit='contain' AND format.format_key='jpeg')
 OR NOT EXISTS(SELECT 1 FROM carlina.taxonomy_states WHERE library_id=r.library_id AND active_taxonomy_version_id=r.taxonomy_version_id)
 THEN RAISE EXCEPTION 'analysis publication authority or lease is stale' USING ERRCODE='23514'; END IF;
 PERFORM carlina.require_executable_derivative_policy_binding(r.library_id,r.policy_binding_id,r.policy_generation,r.policy_id,r.policy_digest);
 RETURN NEW;
END; $$;
CREATE TRIGGER analysis_component_publication_guard BEFORE INSERT ON carlina.analysis_component_results FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_publication();
CREATE FUNCTION carlina.validate_analysis_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE n integer;
BEGIN
 IF TG_TABLE_NAME='analysis_runs' THEN
  SELECT count(*) INTO n FROM carlina.analysis_run_items WHERE run_id=NEW.run_id;
  IF n<>NEW.item_count OR (SELECT max(ordinal) FROM carlina.analysis_run_items WHERE run_id=NEW.run_id)<>n THEN
   RAISE EXCEPTION 'analysis run snapshot is incomplete' USING ERRCODE='23514'; END IF;
 ELSIF TG_TABLE_NAME='analysis_batches' THEN
  SELECT count(*) INTO n FROM carlina.analysis_batch_items bi JOIN carlina.analysis_run_items i ON i.item_id=bi.item_id
   JOIN carlina.jobs j ON j.job_id=bi.job_id JOIN carlina.job_attempts a ON a.job_id=j.job_id AND a.attempt_number=bi.attempt AND a.lease_token=bi.lease_token
   WHERE bi.batch_id=NEW.batch_id AND bi.run_id=NEW.run_id AND i.job_id=bi.job_id AND a.worker_id=NEW.worker_id;
  IF n<1 OR n>(SELECT batch_size FROM carlina.analysis_runs WHERE run_id=NEW.run_id)
   OR n<>(SELECT count(*) FROM carlina.analysis_batch_items WHERE batch_id=NEW.batch_id) THEN
   RAISE EXCEPTION 'analysis batch snapshot is invalid' USING ERRCODE='23514'; END IF;
 ELSE
  IF NOT EXISTS(SELECT 1 FROM carlina.analysis_component_results WHERE submission_id=NEW.submission_id)
   OR EXISTS(SELECT 1 FROM carlina.analysis_component_results c JOIN carlina.analysis_run_items i ON i.item_id=c.item_id
    JOIN carlina.jobs j ON j.job_id=i.job_id WHERE c.submission_id=NEW.submission_id AND (j.state<>'succeeded' OR c.publication_generation<>NEW.publication_generation))
   OR EXISTS(SELECT 1 FROM carlina.analysis_component_results c JOIN carlina.analysis_runs r ON r.run_id=c.run_id
    WHERE c.submission_id=NEW.submission_id GROUP BY c.item_id,r.manifest HAVING count(*)<>jsonb_array_length(r.manifest->'components')) THEN
    RAISE EXCEPTION 'analysis submission is incomplete' USING ERRCODE='23514'; END IF;
 END IF; RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER analysis_run_snapshot AFTER INSERT ON carlina.analysis_runs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_snapshot();
CREATE CONSTRAINT TRIGGER analysis_batch_snapshot AFTER INSERT ON carlina.analysis_batches DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_snapshot();
CREATE CONSTRAINT TRIGGER analysis_submission_snapshot AFTER INSERT ON carlina.analysis_submissions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_snapshot();

CREATE FUNCTION carlina.guard_analysis_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=NEW.library_id
 WHERE s.session_id=NEW.session_id AND u.user_id=NEW.user_id AND u.state='active' AND s.auth_revision=u.auth_revision AND s.revoked_at IS NULL
 AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND m.state='active' AND m.role IN ('owner','manager','contributor'))
 OR NOT carlina.analysis_current_asset_visible(NEW.asset_id,NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.assets WHERE asset_id=NEW.asset_id AND current_revision_id=NEW.revision_id AND library_id=NEW.library_id)
 OR NOT EXISTS(SELECT 1 FROM carlina.analysis_review_states WHERE asset_id=NEW.asset_id AND revision_id=NEW.revision_id AND library_id=NEW.library_id AND generation=NEW.generation-1)
 OR NEW.snapshot->>'asset_id' IS DISTINCT FROM NEW.asset_id::text OR NEW.snapshot->>'revision_id' IS DISTINCT FROM NEW.revision_id::text
 OR (NEW.snapshot->>'expected_generation')::bigint IS DISTINCT FROM NEW.generation-1
 OR NEW.snapshot->>'request_key' IS DISTINCT FROM NEW.request_key
 OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(NEW.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb)) id WHERE NOT EXISTS(SELECT 1 FROM carlina.taxonomy_stable_nodes n WHERE n.library_id=NEW.library_id AND n.node_id=id::uuid))
 THEN RAISE EXCEPTION 'analysis human review requires current contributor and CAS authority' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE TRIGGER analysis_review_authority BEFORE INSERT ON carlina.analysis_review_revisions FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_review();
CREATE FUNCTION carlina.guard_analysis_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=NEW.library_id WHERE u.user_id=NEW.user_id AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager')
 AND u.auth_revision=NEW.auth_revision) THEN
 RAISE EXCEPTION 'analysis grant requires current administrator authority' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE TRIGGER analysis_grant_authority BEFORE INSERT ON carlina.analysis_access_grants FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_access();
-- Revocation has no source-current dependency, so a stale grant can be removed.
CREATE FUNCTION carlina.guard_analysis_revocation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=NEW.library_id WHERE u.user_id=NEW.user_id AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager')) THEN
 RAISE EXCEPTION 'analysis revocation requires current administrator authority' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE TRIGGER analysis_revocation_authority BEFORE INSERT ON carlina.analysis_access_revocations FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_revocation();
ALTER TABLE carlina.analysis_component_results ADD CONSTRAINT analysis_result_envelope CHECK(
 (result->>'status'='failed' AND result-ARRAY['status','source','code']='{}'::jsonb AND result->>'code' IN ('missing_component','invalid_component','executor_failed','not_assessed'))
 OR (result->>'status'='ok' AND result-ARRAY['status','source','data']='{}'::jsonb AND jsonb_typeof(result->'data')='object' AND result->'data'->>'status'='ok')
);
CREATE FUNCTION carlina.validate_analysis_access_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT carlina.analysis_grant_sources_current(NEW.access_id) THEN RAISE EXCEPTION 'analysis approval snapshot is stale' USING ERRCODE='23514'; END IF; RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER analysis_access_snapshot AFTER INSERT ON carlina.analysis_access_grants DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_access_snapshot();
CREATE FUNCTION carlina.guard_analysis_item_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.derivatives d JOIN carlina.blobs b ON b.blob_id=d.blob_id AND b.library_id=d.library_id
 JOIN carlina.jobs j ON j.job_id=NEW.job_id WHERE d.derivative_id=NEW.derivative_id AND d.library_id=NEW.library_id AND d.asset_id=NEW.asset_id AND d.revision_id=NEW.revision_id
 AND d.source_focal_revision=NEW.focal_revision AND d.output_width=NEW.width AND d.output_height=NEW.height AND b.sha256=NEW.input_sha256 AND b.byte_length=NEW.input_bytes AND b.media_type='image/jpeg'
 AND j.queue='analysis-'||replace(NEW.run_id::text,'-','') AND j.kind='analysis-asset-v1' AND j.payload=jsonb_build_object('item_id',NEW.item_id::text) AND j.max_attempts=3) THEN
 RAISE EXCEPTION 'analysis item must freeze exact JPEG and job identity' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE TRIGGER analysis_item_identity BEFORE INSERT ON carlina.analysis_run_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_item_identity();
CREATE FUNCTION carlina.validate_analysis_head_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' AND (NEW.generation<>1 OR NEW.publication_generation<>0 OR NEW.cancelled_at IS NOT NULL) THEN
 RAISE EXCEPTION 'analysis run must begin unpublished' USING ERRCODE='23514'; END IF;
 IF TG_OP='UPDATE' AND NEW.publication_generation<>OLD.publication_generation AND NOT EXISTS(SELECT 1 FROM carlina.analysis_submissions s WHERE s.run_id=NEW.run_id AND s.publication_generation=NEW.publication_generation AND s.xmin::text::xid8=pg_current_xact_id()) THEN
 RAISE EXCEPTION 'analysis publication head needs same-transaction receipt' USING ERRCODE='23514'; END IF; RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER analysis_head_publication AFTER INSERT OR UPDATE ON carlina.analysis_run_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_head_publication();
