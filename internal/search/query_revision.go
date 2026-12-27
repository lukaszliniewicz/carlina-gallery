package search

// Keep the current-revision lookup parameterized by its primary key. Correlated
// run/asset/revision predicates can otherwise be estimated as one row and make
// PostgreSQL repeatedly scan every revision (observed at 10k assets). The local
// materialization prevents flattening that lookup; all identity, current-state
// and source-visibility predicates still apply before ranking and LIMIT.
const embeddingRevisionJoinSQL = `
		JOIN LATERAL (
			WITH keyed_revision AS MATERIALIZED (
				SELECT candidate.revision_id, candidate.asset_id, candidate.library_id,
					candidate.blob_id, candidate.state, candidate.source_filename,
					candidate.width, candidate.height, candidate.captured_at
				FROM carlina.asset_revisions AS candidate
				WHERE candidate.revision_id = embedding.revision_id
			)
			SELECT * FROM keyed_revision
		) AS revision
		  ON revision.revision_id = embedding.revision_id
		 AND revision.asset_id = embedding.asset_id AND revision.library_id = embedding.library_id
		 AND revision.state = 'ready'
`
