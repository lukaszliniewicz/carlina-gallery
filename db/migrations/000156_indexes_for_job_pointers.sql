-- Finished jobs are deleted. PostgreSQL then looks in every table that points to
-- a job, which without an index means reading the table once for each job.
CREATE INDEX source_input_holds_job ON carlina.source_input_holds (job_id);
CREATE INDEX source_materializations_inspection_job ON carlina.source_materializations (inspection_job_id);
CREATE INDEX analysis_direct_observations_job ON carlina.analysis_direct_observations (job_id, attempt);
