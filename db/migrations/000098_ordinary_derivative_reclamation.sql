-- Ordinary derivative history remains immutable. Only current blob availability
-- crosses the physical deletion boundary; intent survives an uncertain effect.
CREATE TABLE carlina.derivative_blob_reclamations (
 reclamation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 blob_id uuid NOT NULL REFERENCES carlina.blobs(blob_id) ON DELETE RESTRICT,
 library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
 store_id uuid NOT NULL REFERENCES carlina.stores(store_id) ON DELETE RESTRICT,
 object_key text NOT NULL,
 sha256 character(64) NOT NULL CHECK(sha256 ~ '^[0-9a-f]{64}$'),
 byte_length bigint NOT NULL CHECK(byte_length BETWEEN 1 AND 67108864),
 media_type text NOT NULL,
 source_derivative_id uuid NOT NULL REFERENCES carlina.derivatives(derivative_id) ON DELETE RESTRICT,
 replacement_derivative_id uuid NOT NULL REFERENCES carlina.derivatives(derivative_id) ON DELETE RESTRICT,
 replacement_blob_id uuid NOT NULL REFERENCES carlina.blobs(blob_id) ON DELETE RESTRICT,
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object' AND octet_length(snapshot::text)<=65536),
 state text NOT NULL DEFAULT 'claimed' CHECK(state IN ('claimed','reclaimed','retained')),
 outcome text CHECK(outcome IN ('deleted','already_missing','protected','busy','changed','replacement_unavailable','object_conflict')),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 completed_at timestamptz,
 CHECK((state='claimed' AND outcome IS NULL AND completed_at IS NULL)
    OR (state='reclaimed' AND outcome IN ('deleted','already_missing') AND completed_at IS NOT NULL)
    OR (state='retained' AND outcome IN ('protected','busy','changed','replacement_unavailable','object_conflict') AND completed_at IS NOT NULL)),
 CHECK(blob_id<>replacement_blob_id AND source_derivative_id<>replacement_derivative_id)
);
CREATE UNIQUE INDEX derivative_blob_reclamations_one_claim
 ON carlina.derivative_blob_reclamations(blob_id) WHERE state='claimed';
CREATE INDEX derivative_blob_reclamations_pending
 ON carlina.derivative_blob_reclamations(library_id,store_id,created_at,reclamation_id) WHERE state='claimed';
-- Bounded physical inventory, cross-store aliases and exact consumer witnesses.
CREATE INDEX blobs_ordinary_derivative_frontier
 ON carlina.blobs(library_id,store_id,created_at,blob_id) WHERE purpose='derivative' AND state='available';
CREATE INDEX blobs_object_key_reclamation ON carlina.blobs(object_key,store_id);
CREATE INDEX analysis_run_items_reclamation ON carlina.analysis_run_items(derivative_id,job_id);
CREATE INDEX review_pregeneration_claims_reclamation ON carlina.review_pregeneration_claims(derivative_id,expires_at);
CREATE INDEX embedding_run_items_reclamation
 ON carlina.embedding_run_items(library_id,asset_id,revision_id,run_id) WHERE state IN ('pending','queued','waiting','running');
CREATE INDEX derivative_preparation_work_reclamation
 ON carlina.library_derivative_preparation_work_items(library_id,asset_id,revision_id,focal_revision,run_id);

CREATE FUNCTION carlina.guard_derivative_blob_reclamation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'claimed' OR NOT EXISTS(
   SELECT 1 FROM carlina.blobs b
   JOIN carlina.derivatives d ON d.derivative_id=NEW.source_derivative_id AND d.blob_id=b.blob_id AND d.library_id=b.library_id
   JOIN carlina.derivative_variants v ON v.variant_id=d.variant_id
   JOIN carlina.derivative_formats f ON f.format_id=v.format_id AND f.policy_id=v.policy_id AND f.media_type=b.media_type
   JOIN carlina.derivatives replacement ON replacement.derivative_id=NEW.replacement_derivative_id AND replacement.blob_id=NEW.replacement_blob_id AND replacement.library_id=b.library_id AND replacement.asset_id=d.asset_id
   JOIN carlina.derivative_variants rv ON rv.variant_id=replacement.variant_id AND rv.generator_contract=v.generator_contract
   JOIN carlina.derivative_formats rf ON rf.format_id=rv.format_id AND rf.policy_id=rv.policy_id AND rf.format_key=f.format_key
   JOIN carlina.blobs rb ON rb.blob_id=replacement.blob_id AND rb.library_id=b.library_id AND rb.store_id=b.store_id
     AND rb.purpose='derivative' AND rb.state='available' AND rb.media_type=rf.media_type AND rb.media_type=b.media_type AND rb.byte_length BETWEEN 1 AND 67108864
   WHERE b.blob_id=NEW.blob_id AND b.library_id=NEW.library_id AND b.store_id=NEW.store_id AND b.purpose='derivative'
    AND b.state='available' AND b.object_key=NEW.object_key AND b.sha256=NEW.sha256 AND b.byte_length=NEW.byte_length AND b.media_type=NEW.media_type
    AND NEW.snapshot @> jsonb_build_object(
     'BlobID',NEW.blob_id,'StoreID',NEW.store_id,'Key',NEW.object_key,'SHA256',NEW.sha256,'Bytes',NEW.byte_length,'MediaType',NEW.media_type,
     'DerivativeID',NEW.source_derivative_id,'ReplacementDerivativeID',NEW.replacement_derivative_id,'ReplacementBlobID',NEW.replacement_blob_id,
     'ReplacementKey',rb.object_key,'ReplacementSHA256',rb.sha256,'ReplacementBytes',rb.byte_length,'ReplacementMediaType',rb.media_type,
     'FormatKey',f.format_key,'Extension',f.file_extension,'ReplacementFormatKey',rf.format_key,'ReplacementExtension',rf.file_extension)
    AND NEW.snapshot->'Source'=to_jsonb(d) AND NEW.snapshot->'Replacement'=to_jsonb(replacement)
  ) THEN RAISE EXCEPTION 'derivative reclamation requires an exact blob and snapshot witness' USING ERRCODE='23514'; END IF;
  RETURN NEW;
 END IF;
 IF TG_OP<>'UPDATE' THEN RAISE EXCEPTION 'derivative reclamation history is immutable' USING ERRCODE='55000'; END IF;
 IF OLD.state<>'claimed' OR NEW.state NOT IN ('reclaimed','retained') OR
  (to_jsonb(NEW)-ARRAY['state','outcome','completed_at']) IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['state','outcome','completed_at']) THEN
  RAISE EXCEPTION 'derivative reclamation permits only one terminal transition' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER derivative_blob_reclamations_guard BEFORE INSERT OR UPDATE OR DELETE
 ON carlina.derivative_blob_reclamations FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_blob_reclamation();
CREATE TRIGGER derivative_blob_reclamations_no_truncate BEFORE TRUNCATE
 ON carlina.derivative_blob_reclamations FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_derivative_blob_reclamation();
