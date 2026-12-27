package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func durationSeconds(n int) time.Duration { return time.Duration(n) * time.Second }
func loadBatch(ctx context.Context, tx pgx.Tx, run runRecord, id string) (Batch, error) {
	b := Batch{RunID: run.ID, Items: []Item{}}
	var generation int64
	if !ValidUUID(id) {
		return b, ErrInvalidInput
	}
	e := tx.QueryRow(ctx, `SELECT batch_id::text,batch_token,worker_id,generation,reason FROM carlina.analysis_batches WHERE batch_id=$1::uuid AND run_id=$2::uuid`, id, run.ID).Scan(&b.ID, &b.Token, &b.WorkerID, &generation, &b.Reason)
	if e != nil {
		return b, safeDB(e)
	}
	rows, e := tx.Query(ctx, `SELECT i.item_id::text,i.asset_id::text,i.revision_id::text,bi.input_sha256,bi.input_bytes,bi.width,bi.height,bi.lease_token::text,bi.lease_expires_at,bi.attempt,j.state='running' AND j.lease_token=bi.lease_token AND j.lease_owner=$3 AND j.attempt_count=bi.attempt AND j.lease_expires_at>clock_timestamp() AND j.cancel_requested_at IS NULL FROM carlina.analysis_batch_items bi JOIN carlina.analysis_run_items i ON i.item_id=bi.item_id AND i.run_id=bi.run_id JOIN carlina.jobs j ON j.job_id=i.job_id WHERE bi.batch_id=$1::uuid AND bi.run_id=$2::uuid ORDER BY i.ordinal`, id, run.ID, b.WorkerID)
	if e != nil {
		return b, safeDB(e)
	}
	defer rows.Close()
	b.LeaseValid = generation == run.Generation && !run.Cancelled
	for rows.Next() {
		var item Item
		var live bool
		if e = rows.Scan(&item.ID, &item.AssetID, &item.RevisionID, &item.InputSHA256, &item.InputBytes, &item.Width, &item.Height, &item.LeaseToken, &item.LeaseExpiresAt, &item.Attempt, &live); e != nil {
			return b, safeDB(e)
		}
		b.Items = append(b.Items, item)
		b.LeaseValid = b.LeaseValid && live
	}
	return b, safeDB(rows.Err())
}
func attachManifest(b *Batch, run runRecord, known string) {
	if known != run.ManifestHash {
		m := run.Manifest
		b.Manifest = &m
	}
}
func (r *Repository) Claim(ctx context.Context, actor Actor, input ClaimInput) (Batch, error) {
	input.WorkerID = strings.TrimSpace(input.WorkerID)
	if !ValidUUID(input.RunID) || !ValidKey(input.RequestKey) || input.WorkerID == "" || len(input.WorkerID) > 200 || input.Limit < 0 || input.Limit > MaxBatchItems || input.KnownManifestHash != "" && !ValidDigest(input.KnownManifestHash) {
		return Batch{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return Batch{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Batch{}, e
	}
	run, e := loadRun(ctx, tx, g, input.RunID)
	if e != nil {
		return Batch{}, e
	}
	if input.Limit == 0 {
		input.Limit = run.BatchSize
	}
	if input.Limit > run.BatchSize {
		return Batch{}, ErrLimit
	}
	digest, e := CanonicalDigest(input)
	if e != nil {
		return Batch{}, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Batch{}, e
	}
	if e = lockAllAssets(ctx, tx, g, run); e != nil {
		return Batch{}, e
	}
	var batchID, oldDigest string
	e = tx.QueryRow(ctx, `SELECT batch_id::text,request_digest FROM carlina.analysis_batches WHERE run_id=$1::uuid AND request_key=$2`, run.ID, input.RequestKey).Scan(&batchID, &oldDigest)
	if e == nil {
		if digest != oldDigest {
			return Batch{}, ErrConflict
		}
		if e = lockAllItems(ctx, tx, g, run); e != nil {
			return Batch{}, e
		}
		b, e := loadBatch(ctx, tx, run, batchID)
		if e != nil {
			return Batch{}, e
		}
		b.Replay = true
		if !b.LeaseValid && b.Reason == "" {
			b.Reason = "claim_not_live"
		}
		if e = loadCounts(ctx, tx, &run); e != nil {
			return Batch{}, e
		}
		b.Complete = run.Counts.Queued+run.Counts.Running == 0
		if b.Complete && b.Reason == "" {
			b.Reason = "completed"
		}
		if run.Cancelled && b.Reason == "" {
			b.Reason = "cancelled"
		}
		attachManifest(&b, run, input.KnownManifestHash)
		if e = commit(ctx, tx); e != nil {
			return Batch{}, e
		}
		return b, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return Batch{}, safeDB(e)
	}
	if run.Cancelled {
		return Batch{}, ErrConflict
	}
	if e = sortOutPicturesTx(ctx, tx, run); e != nil {
		return Batch{}, e
	}
	var inflight int
	e = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.analysis_batches b WHERE b.run_id=$1::uuid AND b.generation=$2 AND EXISTS(SELECT 1 FROM carlina.analysis_batch_items bi JOIN carlina.jobs j ON j.job_id=bi.job_id WHERE bi.batch_id=b.batch_id AND j.state='running' AND j.lease_token=bi.lease_token AND j.attempt_count=bi.attempt AND j.lease_owner=b.worker_id AND j.lease_expires_at>clock_timestamp() AND j.cancel_requested_at IS NULL)`, run.ID, run.Generation).Scan(&inflight)
	if e != nil {
		return Batch{}, safeDB(e)
	}
	b := Batch{RunID: run.ID, Items: []Item{}}
	attachManifest(&b, run, input.KnownManifestHash)
	if inflight >= run.MaxInFlight {
		b.Reason = "held"
		if e = commit(ctx, tx); e != nil {
			return Batch{}, e
		}
		return b, nil
	}
	jr, e := r.jobRepository(run.LeaseSeconds)
	if e != nil {
		return Batch{}, ErrInvalidInput
	}
	claimed := []claimedItem{}
	var claimedBytes, claimedPixels int64
	for n := 0; n < input.Limit; n++ {
		// A candidate owns a savepoint, so admission refusal consumes no lease,
		// attempt or retry. Earlier accepted candidates remain in the parent tx.
		candidate, e := tx.Begin(ctx)
		if e != nil {
			return Batch{}, safeDB(e)
		}
		job, ok, e := jr.ClaimQueueTx(ctx, candidate, queue(run.ID), input.WorkerID)
		if e != nil {
			return Batch{}, safeDB(e)
		}
		if !ok {
			if e = candidate.Commit(ctx); e != nil {
				return Batch{}, safeDB(e)
			}
			break
		}
		if job.Kind != "analysis-asset-v1" {
			return Batch{}, ErrConflict
		}
		item := claimedItem{job: job}
		if e = candidate.QueryRow(ctx, `SELECT `+frozenColumns+` FROM carlina.analysis_run_items i WHERE i.run_id=$1::uuid AND i.job_id=$2::uuid`, run.ID, job.ID).Scan(item.columns()...); e != nil {
			return Batch{}, safeDB(e)
		}
		item.picture, e = readyPicture(ctx, candidate, item.RevisionID, run.Picture)
		if errors.Is(e, ErrInputNotReady) {
			// Its file has just turned out to be missing. The next claim lets the
			// photo wait for a new one.
			if e = candidate.Rollback(ctx); e != nil {
				return Batch{}, safeDB(e)
			}
			break
		}
		if e != nil {
			return Batch{}, e
		}
		pixels := int64(item.picture.Width) * int64(item.picture.Height)
		if item.picture.Bytes > MaxBatchBytes-claimedBytes || pixels > MaxBatchPixels-claimedPixels {
			if e = candidate.Rollback(ctx); e != nil {
				return Batch{}, safeDB(e)
			}
			if len(claimed) == 0 {
				return Batch{}, ErrLimit
			}
			b.Reason = "batch_budget"
			break
		}
		if e = candidate.Commit(ctx); e != nil {
			return Batch{}, safeDB(e)
		}
		claimed = append(claimed, item)
		claimedBytes += item.picture.Bytes
		claimedPixels += pixels
	}
	if len(claimed) == 0 {
		if e = loadCounts(ctx, tx, &run); e != nil {
			return Batch{}, e
		}
		b.Complete = run.Counts.Queued+run.Counts.Running == 0
		b.Reason = "waiting"
		if b.Complete {
			b.Reason = "completed"
		}
		if e = commit(ctx, tx); e != nil {
			return Batch{}, e
		}
		return b, nil
	}
	b.ID, e = uuid(ctx, tx)
	if e != nil {
		return Batch{}, e
	}
	b.Token, _, e = NewToken()
	if e != nil {
		return Batch{}, e
	}
	b.WorkerID = input.WorkerID
	b.LeaseValid = true
	for _, i := range claimed {
		if e = checkItem(ctx, tx, g, run, i.frozenItem); e != nil {
			return Batch{}, e
		}
		_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_batch_items(batch_id,run_id,item_id,job_id,lease_token,attempt,lease_expires_at,preview_id,store_id,input_sha256,input_bytes,width,height)
 SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::uuid,store.store_id,$10,$11,$12,$13 FROM carlina.stores store WHERE store.backend_key=$9`, b.ID, run.ID, i.ID, i.job.ID, i.job.LeaseToken, i.job.AttemptCount, i.job.LeaseExpiresAt, i.picture.ID, i.picture.BackendKey, i.picture.SHA256, i.picture.Bytes, i.picture.Width, i.picture.Height)
		if e != nil {
			return Batch{}, safeDB(e)
		}
		i.LeaseToken = i.job.LeaseToken
		i.Attempt = int(i.job.AttemptCount)
		i.LeaseExpiresAt = *i.job.LeaseExpiresAt
		i.InputSHA256, i.InputBytes, i.Width, i.Height = i.picture.SHA256, i.picture.Bytes, i.picture.Width, i.picture.Height
		b.Items = append(b.Items, i.Item)
	}
	_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_batches(batch_id,run_id,request_key,request_digest,worker_id,batch_token,generation,reason) VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8)`, b.ID, run.ID, input.RequestKey, digest, b.WorkerID, b.Token, run.Generation, b.Reason)
	if e != nil {
		return Batch{}, safeDB(e)
	}
	if e = commit(ctx, tx); e != nil {
		return Batch{}, e
	}
	return b, nil
}

// claimedItem is a photo that a worker holds, with the picture it was given. The
// picture stays the same for the whole claim, even if the preview is replaced
// meanwhile: its file stays for days.
type claimedItem struct {
	frozenItem
	job     jobs.Job
	picture previews.File
}

func ownedItem(ctx context.Context, tx pgx.Tx, run runRecord, b Batch, id, token string) (claimedItem, jobs.Lease, error) {
	var i claimedItem
	var lease jobs.Lease
	if !ValidUUID(id) || !ValidUUID(token) {
		return i, lease, ErrLeaseLost
	}
	picture := &i.picture
	e := tx.QueryRow(ctx, `SELECT `+frozenColumns+`,bi.preview_id::text,store.backend_key,bi.input_sha256,bi.input_bytes,bi.width,bi.height
 FROM carlina.analysis_run_items i JOIN carlina.analysis_batch_items bi ON bi.item_id=i.item_id AND bi.run_id=i.run_id JOIN carlina.stores store ON store.store_id=bi.store_id
 WHERE bi.batch_id=$1::uuid AND bi.item_id=$2::uuid AND bi.lease_token=$3::uuid AND i.run_id=$4::uuid`, b.ID, id, token, run.ID).Scan(append(i.columns(), &picture.ID, &picture.BackendKey, &picture.SHA256, &picture.Bytes, &picture.Width, &picture.Height)...)
	if errors.Is(e, pgx.ErrNoRows) {
		return i, lease, ErrLeaseLost
	}
	if e != nil {
		return i, lease, safeDB(e)
	}
	picture.ObjectKey, e = storage.PreviewObjectKey(picture.ID)
	return i, jobs.Lease{JobID: i.JobID, WorkerID: b.WorkerID, Token: token}, e
}
func verifyBatchToken(b Batch, input BatchInput) error {
	if len(input.BatchToken) != 43 || b.Token != input.BatchToken {
		return ErrLeaseLost
	}
	return nil
}
func (r *Repository) changeBatch(ctx context.Context, actor Actor, input BatchInput, renew bool) (Batch, error) {
	if !ValidUUID(input.RunID) || !ValidUUID(input.BatchID) {
		return Batch{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return Batch{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Batch{}, e
	}
	run, e := loadRun(ctx, tx, g, input.RunID)
	if e != nil {
		return Batch{}, e
	}
	if run.Cancelled {
		return Batch{}, ErrLeaseLost
	}
	b, e := loadBatch(ctx, tx, run, input.BatchID)
	if e != nil {
		return Batch{}, e
	}
	if e = verifyBatchToken(b, input); e != nil {
		return Batch{}, e
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_batches WHERE batch_id=$1::uuid AND generation=$2`, b.ID, run.Generation); e != nil {
		return Batch{}, ErrLeaseLost
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Batch{}, e
	}
	if e = lockAllAssets(ctx, tx, g, run); e != nil {
		return Batch{}, e
	}
	jr, e := r.jobRepository(run.LeaseSeconds)
	if e != nil {
		return Batch{}, ErrInvalidInput
	}
	for index, item := range b.Items {
		i, lease, e := ownedItem(ctx, tx, run, b, item.ID, item.LeaseToken)
		if e != nil {
			return Batch{}, e
		}
		var done bool
		e = tx.QueryRow(ctx, `SELECT state='succeeded' FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, i.JobID).Scan(&done)
		if e != nil {
			return Batch{}, safeDB(e)
		}
		if done {
			continue
		}
		if _, e = jr.LockLiveLeaseTx(ctx, tx, lease); e != nil {
			return Batch{}, safeDB(e)
		}
		if e = checkItem(ctx, tx, g, run, i.frozenItem); e != nil {
			return Batch{}, e
		}
		if renew {
			job, e := jr.HeartbeatTx(ctx, tx, lease, nil)
			if e != nil {
				return Batch{}, safeDB(e)
			}
			b.Items[index].LeaseExpiresAt = *job.LeaseExpiresAt
		} else {
			if _, e = jr.ContinueTx(ctx, tx, lease, jobs.Failure{Code: "analysis_released", Retryable: true}); e != nil {
				return Batch{}, safeDB(e)
			}
		}
	}
	b.LeaseValid = renew
	b.Reason = "released"
	if renew {
		b.Reason = "renewed"
	}
	if e = commit(ctx, tx); e != nil {
		return Batch{}, e
	}
	return b, nil
}
func (r *Repository) Renew(ctx context.Context, a Actor, i BatchInput) (Batch, error) {
	return r.changeBatch(ctx, a, i, true)
}
func (r *Repository) Release(ctx context.Context, a Actor, i BatchInput) (Batch, error) {
	return r.changeBatch(ctx, a, i, false)
}
func (r *Repository) Cancel(ctx context.Context, actor Actor, input RunCommand) (Run, error) {
	tx, e := begin(ctx, r)
	if e != nil {
		return Run{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Run{}, e
	}
	run, e := loadRun(ctx, tx, g, input.RunID)
	if e != nil {
		return Run{}, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Run{}, e
	}
	if e = lockAllAssets(ctx, tx, g, run); e != nil {
		return Run{}, e
	}
	if e = r.cancelWithJobs(ctx, tx, run.ID); e != nil {
		return Run{}, e
	}
	run, e = loadRun(ctx, tx, g, run.ID)
	if e != nil {
		return Run{}, e
	}
	if e = loadCounts(ctx, tx, &run); e != nil {
		return Run{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Run{}, e
	}
	return run.Run, nil
}
func (r *Repository) cancelWithJobs(ctx context.Context, tx pgx.Tx, id string) error {
	if e := require(ctx, tx, `SELECT TRUE FROM carlina.analysis_run_states WHERE run_id=$1::uuid FOR UPDATE`, id); e != nil {
		return e
	}
	if _, e := tx.Exec(ctx, `UPDATE carlina.analysis_run_states SET generation=generation+1,cancelled_at=clock_timestamp() WHERE run_id=$1::uuid AND cancelled_at IS NULL`, id); e != nil {
		return safeDB(e)
	}
	rows, e := tx.Query(ctx, `SELECT job_id::text FROM carlina.analysis_run_items WHERE run_id=$1::uuid ORDER BY job_id`, id)
	if e != nil {
		return safeDB(e)
	}
	ids := []string{}
	for rows.Next() {
		var job string
		if e = rows.Scan(&job); e != nil {
			rows.Close()
			return safeDB(e)
		}
		ids = append(ids, job)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return safeDB(e)
	}
	jr, e := r.jobRepository(300)
	if e != nil {
		return ErrConflict
	}
	for _, job := range ids {
		if _, e = jr.RequestCancellationTx(ctx, tx, job); e != nil {
			return safeDB(e)
		}
	}
	return nil
}
func (r *Repository) AuthorizeInput(ctx context.Context, actor Actor, input InputRequest) (InputTicket, error) {
	if !ValidUUID(input.RunID) || !ValidUUID(input.BatchID) || !ValidUUID(input.ItemID) || !ValidUUID(input.LeaseToken) || !ValidDigest(input.InputSHA256) {
		return InputTicket{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return InputTicket{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return InputTicket{}, e
	}
	run, e := loadRun(ctx, tx, g, input.RunID)
	if e != nil {
		return InputTicket{}, e
	}
	b, e := loadBatch(ctx, tx, run, input.BatchID)
	if e != nil {
		return InputTicket{}, e
	}
	if run.Cancelled {
		return InputTicket{}, ErrLeaseLost
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_batches WHERE batch_id=$1::uuid AND generation=$2`, b.ID, run.Generation); e != nil {
		return InputTicket{}, ErrLeaseLost
	}
	i, lease, e := ownedItem(ctx, tx, run, b, input.ItemID, input.LeaseToken)
	if e != nil {
		return InputTicket{}, e
	}
	if i.picture.SHA256 != input.InputSHA256 {
		return InputTicket{}, ErrConflict
	}
	if e = lockAsset(ctx, tx, g, i.AssetID); e != nil {
		return InputTicket{}, e
	}
	jr, e := r.jobRepository(run.LeaseSeconds)
	if e != nil {
		return InputTicket{}, ErrConflict
	}
	job, e := jr.LockLiveLeaseTx(ctx, tx, lease)
	if e != nil {
		return InputTicket{}, safeDB(e)
	}
	if job.CancelRequestedAt != nil {
		return InputTicket{}, ErrLeaseLost
	}
	if e = checkItem(ctx, tx, g, run, i.frozenItem); e != nil {
		return InputTicket{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return InputTicket{}, e
	}
	return InputTicket{Picture: i.picture}, nil
}
func (r *Repository) Submit(ctx context.Context, actor Actor, input SubmitInput) (Submission, error) {
	if !ValidUUID(input.RunID) || !ValidUUID(input.BatchID) || !ValidKey(input.RequestKey) || len(input.BatchToken) != 43 || len(input.Items) < 1 || len(input.Items) > MaxBatchItems || int64(len(jsonBytes(input))) > MaxRequestBytes {
		return Submission{}, ErrInvalidInput
	}
	digest, e := CanonicalDigest(input)
	if e != nil {
		return Submission{}, e
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return Submission{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Submission{}, e
	}
	run, e := loadRun(ctx, tx, g, input.RunID)
	if e != nil {
		return Submission{}, e
	}
	b, e := loadBatch(ctx, tx, run, input.BatchID)
	if e != nil {
		return Submission{}, e
	}
	if e = verifyBatchToken(b, BatchInput{BatchToken: input.BatchToken}); e != nil {
		return Submission{}, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Submission{}, e
	}
	if e = lockAllAssets(ctx, tx, g, run); e != nil {
		return Submission{}, e
	}
	var oldDigest string
	var receipt []byte
	e = tx.QueryRow(ctx, `SELECT request_digest,receipt FROM carlina.analysis_submissions WHERE run_id=$1::uuid AND request_key=$2`, run.ID, input.RequestKey).Scan(&oldDigest, &receipt)
	if e == nil {
		if oldDigest != digest {
			return Submission{}, ErrConflict
		}
		if e = lockAllItems(ctx, tx, g, run); e != nil {
			return Submission{}, e
		}
		var s Submission
		if json.Unmarshal(receipt, &s) != nil {
			return Submission{}, ErrConflict
		}
		s.Replay = true
		if e = commit(ctx, tx); e != nil {
			return Submission{}, e
		}
		return s, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return Submission{}, safeDB(e)
	}
	if run.Cancelled {
		return Submission{}, ErrLeaseLost
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_batches WHERE batch_id=$1::uuid AND generation=$2`, b.ID, run.Generation); e != nil {
		return Submission{}, ErrLeaseLost
	}
	jr, e := r.jobRepository(run.LeaseSeconds)
	if e != nil {
		return Submission{}, ErrConflict
	}
	type pending struct {
		i       claimedItem
		lease   jobs.Lease
		raw     map[Component]json.RawMessage
		results map[Component]ComponentResult
	}
	selected := make([]pending, 0, len(input.Items))
	seen := map[string]bool{}
	// Check the entire envelope and live leases before processing any result.
	for _, submitted := range input.Items {
		if seen[submitted.ItemID] || !ValidDigest(submitted.InputSHA256) {
			return Submission{}, ErrInvalidInput
		}
		seen[submitted.ItemID] = true
		i, lease, e := ownedItem(ctx, tx, run, b, submitted.ItemID, submitted.LeaseToken)
		if e != nil {
			return Submission{}, e
		}
		if i.picture.SHA256 != submitted.InputSHA256 {
			return Submission{}, ErrConflict
		}
		if _, e = jr.LockLiveLeaseTx(ctx, tx, lease); e != nil {
			return Submission{}, safeDB(e)
		}
		if e = checkItem(ctx, tx, g, run, i.frozenItem); e != nil {
			return Submission{}, e
		}
		selected = append(selected, pending{i: i, lease: lease, raw: submitted.Components})
	}
	for index := range selected {
		results, e := ValidateComponents(selected[index].raw, run.Manifest)
		if e != nil {
			return Submission{}, e
		}
		selected[index].results = results
	}
	s := Submission{RunID: run.ID, Items: []ItemReceipt{}}
	s.ID, e = uuid(ctx, tx)
	if e != nil {
		return Submission{}, e
	}
	if _, e = tx.Exec(ctx, `UPDATE carlina.analysis_run_states SET publication_generation=publication_generation+1 WHERE run_id=$1::uuid`, run.ID); e != nil {
		return Submission{}, safeDB(e)
	}
	publication := run.Publication + 1
	var ready []descriptions.Result
	for _, item := range selected {
		receipt := ItemReceipt{ItemID: item.i.ID, Published: []Component{}, Failed: []Component{}}
		for _, component := range run.Components {
			result := item.results[component]
			if result.Status == "ok" {
				receipt.Published = append(receipt.Published, component)
				described, e := described(component, result)
				if e != nil {
					return Submission{}, e
				}
				described.PhotoID, described.Version, described.Model = item.i.AssetID, item.i.RevisionID, run.Model
				ready = append(ready, described)
			} else {
				receipt.Failed = append(receipt.Failed, component)
			}
			_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_component_results(item_id,run_id,batch_id,submission_id,component,result,publication_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6::jsonb,$7)`, item.i.ID, run.ID, b.ID, s.ID, string(component), jsonBytes(result), publication)
			if e != nil {
				return Submission{}, safeDB(e)
			}
		}
		if _, e = jr.CompleteTx(ctx, tx, item.lease, jobs.Completion{Result: jsonBytes(map[string]string{"submission_id": s.ID})}); e != nil {
			return Submission{}, safeDB(e)
		}
		s.Items = append(s.Items, receipt)
	}
	_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_submissions(submission_id,run_id,batch_id,request_key,request_digest,receipt,publication_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::jsonb,$7)`, s.ID, run.ID, b.ID, input.RequestKey, digest, jsonBytes(s), publication)
	if e != nil {
		return Submission{}, safeDB(e)
	}
	if e = descriptions.Store(ctx, tx, ready); e != nil {
		return Submission{}, safeDB(e)
	}
	for _, item := range selected {
		if e = refreshGalleryProjection(ctx, tx, g.LibraryID, ReviewTarget{AssetID: item.i.AssetID, RevisionID: item.i.RevisionID}); e != nil {
			return Submission{}, e
		}
	}
	if e = commit(ctx, tx); e != nil {
		return Submission{}, e
	}
	return s, nil
}
