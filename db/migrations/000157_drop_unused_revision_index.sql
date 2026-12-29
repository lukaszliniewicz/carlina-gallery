-- It served the backfill of capture dates, which is gone. Nothing else reads
-- revisions oldest first: asset_revisions_library_created has the same columns.
DROP INDEX carlina.asset_revisions_candidate_backfill_frontier;
