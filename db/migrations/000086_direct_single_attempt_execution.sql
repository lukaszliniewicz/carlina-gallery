-- Permit the two supported retry budgets at insertion, then check which one
-- applies after the same transaction has published any direct binding.
CREATE OR REPLACE FUNCTION carlina.guard_analysis_item_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.derivatives d JOIN carlina.blobs b ON b.blob_id=d.blob_id AND b.library_id=d.library_id
 JOIN carlina.jobs j ON j.job_id=NEW.job_id WHERE d.derivative_id=NEW.derivative_id AND d.library_id=NEW.library_id AND d.asset_id=NEW.asset_id AND d.revision_id=NEW.revision_id
 AND d.source_focal_revision=NEW.focal_revision AND d.output_width=NEW.width AND d.output_height=NEW.height AND b.sha256=NEW.input_sha256 AND b.byte_length=NEW.input_bytes AND b.media_type='image/jpeg'
 AND j.queue='analysis-'||replace(NEW.run_id::text,'-','') AND j.kind='analysis-asset-v1' AND j.payload=jsonb_build_object('item_id',NEW.item_id::text) AND j.max_attempts IN (1,3)) THEN
 RAISE EXCEPTION 'analysis item must freeze exact JPEG and job identity' USING ERRCODE='23514'; END IF; RETURN NEW;
END; $$;
CREATE FUNCTION carlina.validate_analysis_item_retry_budget() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.job_id=NEW.job_id AND j.max_attempts=CASE WHEN EXISTS(SELECT 1 FROM carlina.analysis_direct_bindings b WHERE b.run_id=NEW.run_id) THEN 1 ELSE 3 END) THEN
  RAISE EXCEPTION 'analysis item retry budget does not match execution mode' USING ERRCODE='23514';
 END IF;
 RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER analysis_item_retry_budget AFTER INSERT ON carlina.analysis_run_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_analysis_item_retry_budget();
