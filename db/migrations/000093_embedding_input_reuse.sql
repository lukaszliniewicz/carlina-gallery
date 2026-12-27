-- Only executions which actually selected an input can prove exact reuse.
-- Historical vectors deliberately retain NULL fingerprints.
ALTER TABLE carlina.embedding_run_items
  ADD COLUMN input_sha256 character(64),
  ADD COLUMN input_byte_length bigint,
  ADD COLUMN input_focal_revision bigint,
  ADD CONSTRAINT embedding_run_items_input_witness_shape CHECK (
    num_nonnulls(input_sha256, input_byte_length, input_focal_revision) IN (0, 3)
    AND (input_sha256 IS NULL OR (input_sha256 ~ '^[0-9a-f]{64}$'
      AND input_byte_length > 0 AND input_focal_revision >= 0))
  );

ALTER TABLE carlina.asset_embeddings
  ADD COLUMN input_sha256 character(64),
  ADD COLUMN input_byte_length bigint,
  ADD COLUMN input_focal_revision bigint,
  ADD COLUMN reused_from_run_id uuid,
  ADD CONSTRAINT asset_embeddings_input_witness_shape CHECK (
    num_nonnulls(input_sha256, input_byte_length, input_focal_revision) IN (0, 3)
    AND (input_sha256 IS NULL OR (input_sha256 ~ '^[0-9a-f]{64}$'
      AND input_byte_length > 0 AND input_focal_revision >= 0))
  ),
  ADD CONSTRAINT asset_embeddings_reuse_provenance_shape CHECK (
    reused_from_run_id IS NULL OR (reused_from_run_id <> run_id AND input_sha256 IS NOT NULL)
  );

-- Provenance is descriptive, not a lifetime dependency on the donor run.
CREATE INDEX asset_embeddings_exact_input_reuse
  ON carlina.asset_embeddings (library_id, space_id, asset_id, revision_id, input_sha256)
  WHERE input_sha256 IS NOT NULL;

ALTER TABLE carlina.embedding_runs
  ADD COLUMN reused_items integer NOT NULL DEFAULT 0,
  ADD CONSTRAINT embedding_runs_reused_items_bounds CHECK (
    reused_items >= 0 AND reused_items <= succeeded_items
  );
