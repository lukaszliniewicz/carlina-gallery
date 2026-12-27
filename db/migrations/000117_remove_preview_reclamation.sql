-- A command deleted the files of old previews after an administrator had
-- confirmed a list of them. The new previews have a list of files to delete
-- that is worked off without anybody asking.

DROP TABLE carlina.derivative_blob_reclamations;
DROP FUNCTION carlina.guard_derivative_blob_reclamation();

DROP INDEX carlina.blobs_ordinary_derivative_frontier, carlina.blobs_object_key_reclamation,
    carlina.analysis_run_items_reclamation, carlina.embedding_run_items_reclamation;
