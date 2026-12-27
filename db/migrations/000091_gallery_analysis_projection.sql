-- Current-version derived analysis. Immutable run history remains run-scoped.
-- No historical backfill: disposable development installations rebuild at 91.
-- pg_trgm is already installed by migration 33.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE carlina.analysis_asset_component_heads (
 asset_id uuid NOT NULL, revision_id uuid NOT NULL, component text NOT NULL,
 library_id uuid NOT NULL, item_id uuid NOT NULL, generation bigint NOT NULL CHECK(generation>=1),
 PRIMARY KEY(asset_id,revision_id,component),
 FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
 FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
 FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
 FOREIGN KEY(item_id,component) REFERENCES carlina.analysis_component_results(item_id,component)
);
CREATE FUNCTION carlina.guard_analysis_component_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'analysis head cannot be deleted' USING ERRCODE='55000'; END IF;
 PERFORM 1 FROM carlina.assets WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id FOR UPDATE;
 IF NOT EXISTS(SELECT 1 FROM carlina.analysis_run_items i JOIN carlina.analysis_component_results c ON c.item_id=i.item_id
 WHERE i.item_id=NEW.item_id AND i.asset_id=NEW.asset_id AND i.revision_id=NEW.revision_id AND i.library_id=NEW.library_id AND c.component=NEW.component
 AND c.xmin::text::bigint=(txid_current() % 4294967296))
 THEN RAISE EXCEPTION 'invalid analysis head provenance' USING ERRCODE='23514'; END IF;
 IF TG_OP='INSERT' THEN
  IF NEW.generation<>1 THEN RAISE EXCEPTION 'invalid analysis head generation' USING ERRCODE='23514'; END IF;
 ELSE
  IF (NEW.asset_id,NEW.revision_id,NEW.component,NEW.library_id) IS DISTINCT FROM (OLD.asset_id,OLD.revision_id,OLD.component,OLD.library_id)
   OR NEW.generation<>OLD.generation+1 OR NEW.item_id=OLD.item_id
   OR (EXISTS(SELECT 1 FROM carlina.analysis_component_results WHERE item_id=OLD.item_id AND component=OLD.component AND result->>'status'='ok')
    AND NOT EXISTS(SELECT 1 FROM carlina.analysis_component_results WHERE item_id=NEW.item_id AND component=NEW.component AND result->>'status'='ok'))
  THEN RAISE EXCEPTION 'invalid analysis head transition' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER analysis_asset_component_heads_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.analysis_asset_component_heads FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_component_head();
CREATE FUNCTION carlina.publish_analysis_component_head() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i carlina.analysis_run_items;
BEGIN
 SELECT * INTO STRICT i FROM carlina.analysis_run_items WHERE item_id=NEW.item_id;
 -- Asset authority serializes publications; timestamps never decide the winner.
 PERFORM 1 FROM carlina.assets WHERE asset_id=i.asset_id AND library_id=i.library_id FOR UPDATE;
 INSERT INTO carlina.analysis_asset_component_heads(asset_id,revision_id,component,library_id,item_id,generation)
 VALUES(i.asset_id,i.revision_id,NEW.component,i.library_id,NEW.item_id,1)
 ON CONFLICT(asset_id,revision_id,component) DO UPDATE
 SET item_id=EXCLUDED.item_id,generation=analysis_asset_component_heads.generation+1
 WHERE NEW.result->>'status'='ok' OR NOT EXISTS(
 SELECT 1 FROM carlina.analysis_component_results prior_result WHERE prior_result.item_id=analysis_asset_component_heads.item_id AND prior_result.component=NEW.component AND prior_result.result->>'status'='ok');
 RETURN NEW;
END; $$;
CREATE TRIGGER analysis_component_results_head AFTER INSERT ON carlina.analysis_component_results FOR EACH ROW EXECUTE FUNCTION carlina.publish_analysis_component_head();

CREATE TABLE carlina.asset_analysis_projections (
 asset_id uuid NOT NULL,revision_id uuid NOT NULL,library_id uuid NOT NULL,
 generation bigint NOT NULL CHECK(generation>=1),
 component_generations jsonb NOT NULL CHECK(jsonb_typeof(component_generations)='object'),
 review_generation bigint NOT NULL CHECK(review_generation>=0),
 components jsonb NOT NULL CHECK(jsonb_typeof(components)='object' AND octet_length(components::text)<=524288),
 model_tag_node_ids uuid[] NOT NULL CHECK(cardinality(model_tag_node_ids)<=64),
 provenance jsonb NOT NULL CHECK(jsonb_typeof(provenance)='object' AND octet_length(provenance::text)<=16384),
 search_text text NOT NULL CHECK(octet_length(search_text)<=65536 AND search_text=normalize(search_text,NFC)),
 PRIMARY KEY(asset_id,revision_id),
 FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id),
 FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
 FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id)
);
CREATE INDEX asset_analysis_projections_text ON carlina.asset_analysis_projections USING gin(lower(search_text) gin_trgm_ops);
CREATE INDEX asset_analysis_projections_tags ON carlina.asset_analysis_projections USING gin(model_tag_node_ids);
CREATE FUNCTION carlina.analysis_projection_current(p carlina.asset_analysis_projections) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT p.review_generation=COALESCE((SELECT generation FROM carlina.analysis_review_states WHERE asset_id=p.asset_id AND revision_id=p.revision_id AND library_id=p.library_id),0)
 AND p.component_generations=COALESCE((SELECT jsonb_object_agg(component,generation) FROM carlina.analysis_asset_component_heads WHERE asset_id=p.asset_id AND revision_id=p.revision_id AND library_id=p.library_id),'{}'::jsonb)
$$;
CREATE FUNCTION carlina.guard_asset_analysis_projection() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'analysis projection cannot be deleted' USING ERRCODE='55000'; END IF;
 PERFORM 1 FROM carlina.assets WHERE asset_id=NEW.asset_id AND library_id=NEW.library_id FOR UPDATE;
 IF TG_OP='INSERT' THEN
  IF NEW.generation<>1 THEN RAISE EXCEPTION 'invalid analysis projection generation' USING ERRCODE='23514'; END IF;
 ELSE
  IF (NEW.asset_id,NEW.revision_id,NEW.library_id) IS DISTINCT FROM (OLD.asset_id,OLD.revision_id,OLD.library_id) OR NEW.generation<>OLD.generation+1
  THEN RAISE EXCEPTION 'invalid analysis projection transition' USING ERRCODE='23514'; END IF;
 END IF;
 IF NOT carlina.analysis_projection_current(NEW)
 OR NEW.model_tag_node_ids IS DISTINCT FROM ARRAY(SELECT DISTINCT id FROM unnest(NEW.model_tag_node_ids) id WHERE id IS NOT NULL ORDER BY id)
 OR EXISTS(SELECT 1 FROM unnest(NEW.model_tag_node_ids) id WHERE NOT EXISTS(SELECT 1 FROM carlina.taxonomy_stable_nodes n WHERE n.library_id=NEW.library_id AND n.node_id=id))
 THEN RAISE EXCEPTION 'invalid analysis projection witnesses' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER asset_analysis_projections_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.asset_analysis_projections FOR EACH ROW EXECUTE FUNCTION carlina.guard_asset_analysis_projection();
CREATE TABLE carlina.library_analysis_projection_epochs (
 library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id),generation bigint NOT NULL CHECK(generation>=1)
);
CREATE FUNCTION carlina.guard_analysis_projection_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'analysis epoch cannot be deleted' USING ERRCODE='55000'; END IF;
 IF (TG_OP='INSERT' AND NEW.generation<>1) OR (TG_OP='UPDATE' AND (NEW.library_id<>OLD.library_id OR NEW.generation<>OLD.generation+1))
 THEN RAISE EXCEPTION 'invalid analysis epoch transition' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER library_analysis_projection_epochs_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_analysis_projection_epochs FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_projection_epoch();
CREATE FUNCTION carlina.bump_analysis_projection_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 -- Producer already owns asset locks. Never acquire an asset lock from an epoch.
 INSERT INTO carlina.library_analysis_projection_epochs(library_id,generation) VALUES(NEW.library_id,1)
 ON CONFLICT(library_id) DO UPDATE SET generation=library_analysis_projection_epochs.generation+1;
 RETURN NEW;
END; $$;
CREATE TRIGGER asset_analysis_projections_epoch AFTER INSERT OR UPDATE ON carlina.asset_analysis_projections FOR EACH ROW EXECUTE FUNCTION carlina.bump_analysis_projection_epoch();

-- Current taxonomy supplies labels/branches. Never index raw model proposals.
-- Caller retains current session/source authority and the associated locks.
CREATE FUNCTION carlina.gallery_effective_analysis_tags(p_user_id uuid,p_library_ids uuid[],p_asset_id uuid DEFAULT NULL,p_pattern text DEFAULT NULL)
RETURNS TABLE(asset_id uuid,revision_id uuid,library_id uuid,node_id uuid,label text,facet text,ancestors uuid[],source text,deprecated boolean)
LANGUAGE sql STABLE AS $$
 WITH RECURSIVE libraries AS MATERIALIZED (
  SELECT m.library_id FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.state='active'
  WHERE u.user_id=p_user_id AND u.state='active' AND (cardinality(p_library_ids)=0 OR m.library_id=ANY(p_library_ids))
 ), tree AS (
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,s.node_key AS facet,ARRAY[]::uuid[] AS ancestors,n.deprecated
  FROM libraries l JOIN carlina.taxonomy_states t ON t.library_id=l.library_id
  JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=t.active_taxonomy_version_id AND n.library_id=t.library_id
  JOIN carlina.taxonomy_stable_nodes s ON s.node_id=n.node_id AND s.library_id=n.library_id WHERE n.parent_node_id IS NULL
  UNION ALL
  SELECT n.library_id,n.taxonomy_version_id,n.node_id,n.label,parent.facet,parent.ancestors||parent.node_id,n.deprecated
  FROM tree parent JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=parent.taxonomy_version_id AND n.library_id=parent.library_id AND n.parent_node_id=parent.node_id
 ), matching_nodes AS MATERIALIZED (
  SELECT * FROM tree WHERE p_pattern IS NULL OR lower(tree.label) LIKE p_pattern ESCAPE E'\\'
 ), matching_ids AS MATERIALIZED (
  SELECT library_id,array_agg(node_id) ids FROM matching_nodes GROUP BY library_id
 ), current_user_tags AS MATERIALIZED (
  SELECT a.asset_id,a.current_revision_id AS revision_id,a.library_id,m.node_id
  FROM matching_nodes n JOIN carlina.user_tag_revision_members m ON m.node_id=n.node_id AND m.library_id=n.library_id
  JOIN carlina.user_tag_states s ON s.asset_id=m.asset_id AND s.revision_id=m.revision_id AND s.library_id=m.library_id AND s.active_user_tag_revision_id=m.user_tag_revision_id
  JOIN carlina.assets a ON a.asset_id=s.asset_id AND a.library_id=s.library_id AND a.current_revision_id=s.revision_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  WHERE p_asset_id IS NULL OR a.asset_id=p_asset_id
 ), current_model AS MATERIALIZED (
  SELECT p.asset_id,p.revision_id,p.library_id,p.model_tag_node_ids,
   ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(review.snapshot->'blocked_node_ids','null'::jsonb),'[]'::jsonb))::uuid) blocked
  FROM matching_ids n JOIN carlina.asset_analysis_projections p ON p.library_id=n.library_id AND p.model_tag_node_ids && n.ids
  JOIN carlina.assets a ON a.asset_id=p.asset_id AND a.library_id=p.library_id AND a.current_revision_id=p.revision_id AND a.state='active'
  JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.revision_id=a.current_revision_id AND r.library_id=a.library_id AND r.state='ready'
  LEFT JOIN carlina.analysis_review_states rs ON rs.asset_id=p.asset_id AND rs.revision_id=p.revision_id AND rs.library_id=p.library_id
  LEFT JOIN carlina.analysis_review_revisions review ON review.review_revision_id=rs.head_id
  WHERE (p_asset_id IS NULL OR p.asset_id=p_asset_id) AND carlina.analysis_projection_current(p)
 ), assertions AS (
  SELECT u.asset_id,u.revision_id,u.library_id,u.node_id,'user'::text AS source FROM current_user_tags u
  UNION ALL
  SELECT p.asset_id,p.revision_id,p.library_id,n.node_id,'model'::text
  FROM current_model p JOIN matching_nodes n ON n.library_id=p.library_id AND n.node_id=ANY(p.model_tag_node_ids)
  WHERE NOT (n.node_id=ANY(p.blocked) OR n.ancestors && p.blocked)
   AND (n.facet<>'media' OR NOT EXISTS(
    SELECT 1 FROM carlina.user_tag_states s JOIN carlina.user_tag_revision_members m ON m.user_tag_revision_id=s.active_user_tag_revision_id AND m.asset_id=s.asset_id AND m.revision_id=s.revision_id AND m.library_id=s.library_id
    JOIN tree human_node ON human_node.node_id=m.node_id AND human_node.library_id=m.library_id AND human_node.facet='media'
    WHERE s.asset_id=p.asset_id AND s.revision_id=p.revision_id AND s.library_id=p.library_id))
 )
 SELECT DISTINCT ON (a.asset_id,a.revision_id,a.node_id) a.asset_id,a.revision_id,a.library_id,n.node_id,n.label,n.facet,n.ancestors,a.source,n.deprecated
 FROM assertions a JOIN matching_nodes n ON n.node_id=a.node_id AND n.library_id=a.library_id
 ORDER BY a.asset_id,a.revision_id,a.node_id,a.source DESC
$$;
