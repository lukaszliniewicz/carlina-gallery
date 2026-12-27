package search

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func requireBuildLeaseTx(ctx context.Context, tx pgx.Tx, lease jobs.Lease, payload RunPayload) error {
	var live bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.jobs WHERE job_id=$1::uuid
 AND queue='embedding' AND kind='embedding.run_build' AND state='running' AND lease_owner=$2
 AND lease_token=$3::uuid AND lease_expires_at>clock_timestamp() AND cancel_requested_at IS NULL
 AND payload->>'run_id'=$4 AND payload->>'generation_token'=$5)`, lease.JobID, lease.WorkerID, lease.Token, payload.RunID, payload.GenerationToken).Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return jobs.ErrLeaseLost
	}
	return nil
}

// expansionTarget is a photo of a new run. FactID names the vector that the
// revision already has in the space of the run, whichever run it comes from.
type expansionTarget struct {
	AssetID, RevisionID, FactID string
	Eligible, SourceBound       bool
}

// loadExpansionTargetsTx locks the photos in a fixed order and checks for all of
// them at once whether they may be read. The rules of a source for folders and
// purposes are left to processingItemEligibleTx.
func loadExpansionTargetsTx(ctx context.Context, tx pgx.Tx, run managedRun, assetIDs []string) (map[string]expansionTarget, error) {
	if _, err := tx.Exec(ctx, `SELECT FROM carlina.assets WHERE library_id=$1::uuid AND asset_id=ANY($2::uuid[]) ORDER BY asset_id FOR SHARE`, run.LibraryID, assetIDs); err != nil {
		return nil, fmt.Errorf("lock photos of an embedding run: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT item.asset_id::text,item.revision_id::text,COALESCE(fact.fact_id::text,''),
 (asset.current_revision_id=item.revision_id AND asset.state='active' AND revision.state='ready'
 AND asset.source_attachment_generation=item.source_attachment_generation
 AND `+access.CurrentAssetSourceVisibilitySQL+`
 AND (item.processing_source_binding_id IS NOT NULL OR (run.allow_managed AND item.source_attachment_generation=0
 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=item.asset_id AND attached.library_id=item.library_id)))
 AND (NOT (run.disclosure_approved OR provider.requires_disclosure) OR EXISTS(SELECT 1 FROM carlina.users actor
 JOIN carlina.library_memberships manager ON manager.user_id=actor.user_id AND manager.library_id=run.library_id
 WHERE actor.user_id=run.created_by AND actor.state='active' AND manager.state='active' AND manager.role IN('owner','manager')))),
 item.processing_source_binding_id IS NOT NULL
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id
 JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 JOIN carlina.assets asset ON asset.asset_id=item.asset_id AND asset.library_id=item.library_id
 JOIN carlina.asset_revisions revision ON revision.revision_id=item.revision_id AND revision.asset_id=item.asset_id AND revision.library_id=item.library_id
 JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
 LEFT JOIN carlina.embedding_facts fact ON fact.space_id=item.space_id AND fact.revision_id=item.revision_id
 WHERE item.run_id=$1::uuid AND item.asset_id=ANY($2::uuid[]) AND item.state='pending'`, run.ID, assetIDs)
	if err != nil {
		return nil, fmt.Errorf("check photos of an embedding run: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[expansionTarget])
	if err != nil {
		return nil, fmt.Errorf("check photos of an embedding run: %w", err)
	}
	targets := make(map[string]expansionTarget, len(found))
	for _, target := range found {
		targets[target.AssetID] = target
	}
	return targets, nil
}

// shareVectorsTx takes the vectors that these photos already have over into the
// run. It checks again that they may be read, because the first check was made
// before the photos were gone through one by one.
func shareVectorsTx(ctx context.Context, tx pgx.Tx, run managedRun, lease jobs.Lease, shared []expansionTarget) error {
	if len(shared) == 0 {
		return nil
	}
	assetIDs := make([]string, len(shared))
	for index, target := range shared {
		assetIDs[index] = target.AssetID
	}
	current, err := loadExpansionTargetsTx(ctx, tx, run, assetIDs)
	if err != nil {
		return err
	}
	for _, target := range shared {
		if current[target.AssetID] != target {
			return ErrEmbeddingTargetOld
		}
	}
	step := func(statement string, arguments ...any) error {
		command, err := tx.Exec(ctx, statement, append([]any{run.ID, run.GenerationToken, assetIDs}, arguments...)...)
		if err != nil {
			return fmt.Errorf("share embedding vectors: %w", err)
		}
		if command.RowsAffected() != int64(len(shared)) {
			return ErrRunFenced
		}
		return nil
	}
	if err := step(`UPDATE carlina.embedding_run_items SET processing_eligible=true
 WHERE run_id=$1::uuid AND generation_token=$2::uuid AND asset_id=ANY($3::uuid[]) AND state='pending' AND job_id IS NULL`); err != nil {
		return err
	}
	if err := step(`INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token)
 SELECT item.run_id,item.library_id,item.space_id,item.asset_id,item.revision_id,fact.dimension,fact.fact_id,$4::uuid,$5::uuid
 FROM carlina.embedding_run_items item JOIN carlina.embedding_facts fact ON fact.space_id=item.space_id AND fact.revision_id=item.revision_id
 WHERE item.run_id=$1::uuid AND item.generation_token=$2::uuid AND item.asset_id=ANY($3::uuid[])`, lease.JobID, lease.Token); err != nil {
		return err
	}
	if err := step(`UPDATE carlina.embedding_run_items SET state='succeeded',finished_at=clock_timestamp(),updated_at=clock_timestamp()
 WHERE run_id=$1::uuid AND generation_token=$2::uuid AND asset_id=ANY($3::uuid[]) AND state='pending'`); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.embedding_runs SET succeeded_items=succeeded_items+$2,reused_items=reused_items+$2,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.ID, len(shared))
	return err
}

// publishVectorTx shows the vector of a revision in the index of a run. It
// reports false when the revision has none yet.
func publishVectorTx(ctx context.Context, tx pgx.Tx, run managedRun, lease jobs.Lease, payload AssetPayload) (bool, error) {
	command, err := tx.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token)
 SELECT $1::uuid,library_id,space_id,asset_id,revision_id,dimension,fact_id,$5::uuid,$6::uuid
 FROM carlina.embedding_facts WHERE space_id=$2::uuid AND revision_id=$3::uuid AND asset_id=$4::uuid`,
		run.ID, run.SpaceID, payload.RevisionID, payload.AssetID, lease.JobID, lease.Token)
	if err != nil {
		return false, fmt.Errorf("publish embedding vector: %w", err)
	}
	return command.RowsAffected() == 1, nil
}
