package sourcemutation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	BatchJobKind     = "source.mutation.batch"
	batchDriverLimit = 20
)

type batchPayload struct {
	BatchID    string `json:"batch_id"`
	Generation int64  `json:"generation"`
	Sequence   int64  `json:"sequence"`
}

func validBatchInput(in BatchInput) bool {
	if len(in.Items) < 1 || len(in.Items) > 100 || strings.TrimSpace(in.IdempotencyKey) != in.IdempotencyKey || len(in.IdempotencyKey) < 1 || len(in.IdempotencyKey) > 200 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range in.Items {
		if !uuid.MatchString(item.AssetID) || !uuid.MatchString(item.ExpectedRevisionID) || seen[item.AssetID] {
			return false
		}
		seen[item.AssetID] = true
	}
	return true
}
func validBatchCommand(in BatchCommandInput) bool {
	return uuid.MatchString(in.BatchID) && in.ExpectedGeneration >= 1 && (in.Operation == BatchCancel || in.Operation == BatchRetry) && strings.TrimSpace(in.IdempotencyKey) == in.IdempotencyKey && len(in.IdempotencyKey) > 0 && len(in.IdempotencyKey) <= 200
}
func batchDigest(kind string, generation int64, items []BatchItemInput) string {
	copyItems := append([]BatchItemInput(nil), items...)
	b, _ := json.Marshal(struct {
		K string
		G int64
		I []BatchItemInput
	}{kind, generation, copyItems})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func batchPayloadJSON(id string, generation, sequence int64) json.RawMessage {
	b, _ := json.Marshal(batchPayload{BatchID: id, Generation: generation, Sequence: sequence})
	return b
}
func decodeBatchPayload(raw json.RawMessage) (batchPayload, error) {
	var p batchPayload
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || d.Decode(&struct{}{}) == nil || !uuid.MatchString(p.BatchID) || p.Generation < 1 || p.Sequence < 0 {
		return batchPayload{}, ErrInvalidPayload
	}
	return p, nil
}

func (r *Repository) StartBatch(ctx context.Context, actor Actor, in BatchInput) (BatchStatus, error) {
	if !validActor(actor, true) || !validBatchInput(in) {
		return BatchStatus{}, ErrInvalidInput
	}
	d := batchDigest("start", 1, in.Items)
	retryCtx, cancel := boundedContext(ctx)
	defer cancel()
	for attempt := 0; ; attempt++ {
		s, err := r.startBatchOnce(retryCtx, actor, in, d)
		if err == nil || !concurrency(err) {
			return s, classify(err)
		}
		if waitRetry(retryCtx, attempt) != nil {
			return BatchStatus{}, ErrGeneration
		}
	}
}
func (r *Repository) startBatchOnce(ctx context.Context, actor Actor, in BatchInput, digest string) (BatchStatus, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return BatchStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := authorizeBatchSession(ctx, tx, actor, true); err != nil {
		return BatchStatus{}, err
	}
	var id, existing string
	err = tx.QueryRow(ctx, `SELECT batch_id::text,command_sha256 FROM carlina.source_mutation_batches WHERE created_by_user_id=$1::uuid AND idempotency_key=$2 FOR UPDATE`, actor.UserID, in.IdempotencyKey).Scan(&id, &existing)
	if err == nil {
		if existing != digest {
			return BatchStatus{}, ErrReplayConflict
		}
		s, e := readBatchStatus(ctx, tx, actor, id)
		if e == nil {
			s.Replayed = true
		}
		if e != nil {
			return BatchStatus{}, e
		}
		return s, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return BatchStatus{}, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO carlina.source_mutation_batches(state,generation,item_count,created_by_user_id,created_by_session_id,request_id,command_sha256,idempotency_key) VALUES('queued',1,$1,$2::uuid,$3::uuid,$4,$5,$6) RETURNING batch_id::text`, len(in.Items), actor.UserID, actor.SessionID, actor.RequestID, digest, in.IdempotencyKey).Scan(&id)
	if err != nil {
		return BatchStatus{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_commands(batch_id,command,expected_generation,resulting_generation,command_sha256,actor_user_id,actor_session_id,request_id,idempotency_key) VALUES($1::uuid,'start',0,1,$2,$3::uuid,$4::uuid,$5,$6)`, id, digest, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey); err != nil {
		return BatchStatus{}, err
	}
	if err = insertBatchAudit(ctx, tx, actor, id, "start", 1, len(in.Items)); err != nil {
		return BatchStatus{}, err
	}
	for n, item := range in.Items {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_items(batch_id,ordinal,asset_id,expected_revision_id) VALUES($1::uuid,$2,$3::uuid,$4::uuid)`, id, n+1, item.AssetID, item.ExpectedRevisionID); err != nil {
			return BatchStatus{}, err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_item_states(batch_id,ordinal) VALUES($1::uuid,$2)`, id, n+1); err != nil {
			return BatchStatus{}, err
		}
	}
	enqueued, err := r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: BatchJobKind, Payload: batchPayloadJSON(id, 1, 0), Priority: 850, IdempotencyKey: "source.mutation.batch." + id + ".1.0", MaxAttempts: 5})
	if err != nil {
		return BatchStatus{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_jobs(job_id,batch_id,generation,sequence)VALUES($1::uuid,$2::uuid,1,0)`, enqueued.Job.ID, id); err != nil {
		return BatchStatus{}, err
	}
	s, err := readBatchStatus(ctx, tx, actor, id)
	if err != nil {
		return BatchStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return BatchStatus{}, err
	}
	return s, nil
}

func (r *Repository) BatchStatus(ctx context.Context, actor Actor, id string) (BatchStatus, error) {
	if !validActor(actor, false) || !uuid.MatchString(id) {
		return BatchStatus{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return BatchStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = authorizeBatchSession(ctx, tx, actor, false); err != nil {
		return BatchStatus{}, classify(err)
	}
	s, err := readBatchStatus(ctx, tx, actor, id)
	if err != nil {
		return BatchStatus{}, classify(err)
	}
	return s, tx.Commit(ctx)
}

func (r *Repository) ApplyBatchCommand(ctx context.Context, actor Actor, in BatchCommandInput) (BatchStatus, error) {
	if !validActor(actor, true) || !validBatchCommand(in) {
		return BatchStatus{}, ErrInvalidInput
	}
	d := batchDigest(string(in.Operation), in.ExpectedGeneration, nil)
	retryCtx, cancel := boundedContext(ctx)
	defer cancel()
	for n := 0; ; n++ {
		s, e := r.applyBatchCommandOnce(retryCtx, actor, in, d)
		if !database.IsTransactionConflict(e) {
			return s, classify(e)
		}
		if waitRetry(retryCtx, n) != nil {
			return BatchStatus{}, ErrGeneration
		}
	}
}
func (r *Repository) applyBatchCommandOnce(ctx context.Context, actor Actor, in BatchCommandInput, digest string) (BatchStatus, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return BatchStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = authorizeBatchSession(ctx, tx, actor, true); err != nil {
		return BatchStatus{}, err
	}
	var generation int64
	var state string
	err = tx.QueryRow(ctx, `SELECT generation,state FROM carlina.source_mutation_batches WHERE batch_id=$1::uuid AND created_by_user_id=$2::uuid FOR UPDATE`, in.BatchID, actor.UserID).Scan(&generation, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return BatchStatus{}, ErrNotFound
	}
	if err != nil {
		return BatchStatus{}, err
	}
	var existing string
	err = tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.source_mutation_batch_commands WHERE batch_id=$1::uuid AND actor_user_id=$2::uuid AND idempotency_key=$3`, in.BatchID, actor.UserID, in.IdempotencyKey).Scan(&existing)
	if err == nil {
		if existing != digest {
			return BatchStatus{}, ErrReplayConflict
		}
		s, e := readBatchStatus(ctx, tx, actor, in.BatchID)
		if e == nil {
			s.Replayed = true
		}
		if e != nil {
			return BatchStatus{}, e
		}
		return s, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return BatchStatus{}, err
	}
	if generation != in.ExpectedGeneration {
		return BatchStatus{}, ErrGeneration
	}
	if in.Operation == BatchCancel {
		if state == "completed" || state == "cancelled" || state == "dead" {
			return BatchStatus{}, ErrGeneration
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_commands(batch_id,command,expected_generation,resulting_generation,command_sha256,actor_user_id,actor_session_id,request_id,idempotency_key)VALUES($1::uuid,'cancel',$2,$3,$4,$5::uuid,$6::uuid,$7,$8)`, in.BatchID, generation, generation+1, digest, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey); err != nil {
			return BatchStatus{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='cancelled',code='cancelled' WHERE batch_id=$1::uuid AND state='queued'`, in.BatchID); err != nil {
			return BatchStatus{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='cancelled',generation=$2,completed_at=clock_timestamp() WHERE batch_id=$1::uuid`, in.BatchID, generation+1); err != nil {
			return BatchStatus{}, err
		}
		if err = insertBatchAudit(ctx, tx, actor, in.BatchID, string(in.Operation), generation+1, 0); err != nil {
			return BatchStatus{}, err
		}
	} else {
		if state != "completed" && state != "cancelled" && state != "dead" {
			return BatchStatus{}, ErrGeneration
		}
		// Retry only failed/cancelled unissued rows; each is re-preflighted by
		// the next driver execution under the creator's live authority.
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_commands(batch_id,command,expected_generation,resulting_generation,command_sha256,actor_user_id,actor_session_id,request_id,idempotency_key)VALUES($1::uuid,'retry',$2,$3,$4,$5::uuid,$6::uuid,$7,$8)`, in.BatchID, generation, generation+1, digest, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey); err != nil {
			return BatchStatus{}, err
		}
		reset, updateErr := tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='queued',code=NULL WHERE batch_id=$1::uuid AND state IN('failed','cancelled')`, in.BatchID)
		if updateErr != nil {
			return BatchStatus{}, updateErr
		}
		if reset.RowsAffected() == 0 {
			return BatchStatus{}, ErrGeneration
		}
		enqueued, e := r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: BatchJobKind, Payload: batchPayloadJSON(in.BatchID, generation+1, 0), Priority: 850, IdempotencyKey: "source.mutation.batch." + in.BatchID + fmt.Sprintf(".%d.0", generation+1), MaxAttempts: 5})
		if e != nil {
			return BatchStatus{}, e
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_jobs(job_id,batch_id,generation,sequence) VALUES($1::uuid,$2::uuid,$3,0)`, enqueued.Job.ID, in.BatchID, generation+1); err != nil {
			return BatchStatus{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='queued',generation=$2,completed_at=NULL WHERE batch_id=$1::uuid`, in.BatchID, generation+1); err != nil {
			return BatchStatus{}, err
		}
		if err = insertBatchAudit(ctx, tx, actor, in.BatchID, string(in.Operation), generation+1, 0); err != nil {
			return BatchStatus{}, err
		}
	}
	s, err := readBatchStatus(ctx, tx, actor, in.BatchID)
	if err != nil {
		return BatchStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return BatchStatus{}, err
	}
	return s, nil
}

func authorizeBatchSession(ctx context.Context, tx pgx.Tx, actor Actor, lock bool) error {
	query := `SELECT s.session_id::text FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active'`
	if lock {
		query += ` FOR SHARE OF s,u`
	}
	var sessionID string
	err := tx.QueryRow(ctx, query, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccessDenied
	}
	if err != nil {
		return err
	}
	return nil
}

func insertBatchAudit(ctx context.Context, tx pgx.Tx, actor Actor, batchID, operation string, generation int64, itemCount int) error {
	if itemCount == 0 {
		if err := tx.QueryRow(ctx, `SELECT item_count FROM carlina.source_mutation_batches WHERE batch_id=$1::uuid`, batchID).Scan(&itemCount); err != nil {
			return err
		}
	}
	details, _ := json.Marshal(map[string]any{"operation": operation, "generation": generation, "item_count": itemCount})
	_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,NULL,$3,'source_mutation_batch',$4,'success',$5,$6::jsonb)`, actor.UserID, actor.SessionID, "source_mutation_batch."+operation, batchID, actor.RequestID, details)
	return err
}
func readBatchStatus(ctx context.Context, tx pgx.Tx, actor Actor, id string) (BatchStatus, error) {
	var s BatchStatus
	err := tx.QueryRow(ctx, `SELECT batch_id::text,state,generation,item_count FROM carlina.source_mutation_batches WHERE batch_id=$1::uuid AND created_by_user_id=$2::uuid`, id, actor.UserID).Scan(&s.BatchID, &s.State, &s.Generation, &s.Total)
	if errors.Is(err, pgx.ErrNoRows) {
		return BatchStatus{}, ErrNotFound
	}
	if err != nil {
		return BatchStatus{}, err
	}
	rows, err := tx.Query(ctx, `SELECT state,count(*) FROM carlina.source_mutation_batch_item_states WHERE batch_id=$1::uuid GROUP BY state`, id)
	if err != nil {
		return BatchStatus{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int64
		if err = rows.Scan(&state, &n); err != nil {
			return BatchStatus{}, err
		}
		switch state {
		case "queued":
			s.Queued = n
		case "issued":
			s.Issued = n
		case "failed":
			s.Failed = n
		case "cancelled":
			s.Cancelled = n
		}
	}
	if err = rows.Err(); err != nil {
		return BatchStatus{}, err
	}
	// An item ordinal is private enough to become an asset correlation handle.
	// Re-run the same catalog/source visibility boundary used by Status before
	// returning it; aggregate counts intentionally remain non-identifying.
	itemRows, err := tx.Query(ctx, `SELECT i.asset_id::text,s.ordinal,s.state,COALESCE(s.code,'') FROM carlina.source_mutation_batch_item_states s JOIN carlina.source_mutation_batch_items i ON i.batch_id=s.batch_id AND i.ordinal=s.ordinal WHERE s.batch_id=$1::uuid ORDER BY s.ordinal`, id)
	if err != nil {
		return BatchStatus{}, err
	}
	type privateBatchItem struct {
		asset  string
		status BatchItemStatus
	}
	privateItems := []privateBatchItem{}
	for itemRows.Next() {
		var assetID string
		var i BatchItemStatus
		if err = itemRows.Scan(&assetID, &i.Ordinal, &i.State, &i.Code); err != nil {
			itemRows.Close()
			return BatchStatus{}, err
		}
		privateItems = append(privateItems, privateBatchItem{asset: assetID, status: i})
	}
	if err = itemRows.Err(); err != nil {
		itemRows.Close()
		return BatchStatus{}, err
	}
	itemRows.Close()
	for _, item := range privateItems {
		if _, visibleErr := authorize(ctx, tx, actor, item.asset, false); visibleErr == nil {
			s.Items = append(s.Items, item.status)
		}
	}
	return s, nil
}

// ProcessSourceMutationBatch issues at most twenty ordinary source mutations
// in one leased transaction. It never executes, completes, or cancels a child
// source.mutation job.
func (r *Repository) ProcessSourceMutationBatch(ctx context.Context, job jobs.Job) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, r.processSourceMutationBatchOnce(ctx, job)
	})
	return err
}

func (r *Repository) processSourceMutationBatchOnce(ctx context.Context, job jobs.Job) error {
	if job.Kind != BatchJobKind {
		return ErrInvalidPayload
	}
	p, err := decodeBatchPayload(job.Payload)
	if err != nil {
		return err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var actor Actor
	var state string
	var generation int64
	err = tx.QueryRow(ctx, `SELECT command.actor_user_id::text,command.actor_session_id::text,command.request_id,batch.state,batch.generation FROM carlina.source_mutation_batches batch JOIN carlina.source_mutation_batch_commands command ON command.batch_id=batch.batch_id AND command.resulting_generation=batch.generation WHERE batch.batch_id=$1::uuid FOR UPDATE OF batch`, p.BatchID).Scan(&actor.UserID, &actor.SessionID, &actor.RequestID, &state, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var linked bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_jobs WHERE job_id=$1::uuid AND batch_id=$2::uuid AND generation=$3 AND sequence=$4)`, job.ID, p.BatchID, p.Generation, p.Sequence).Scan(&linked); err != nil {
		return err
	}
	if !linked {
		return ErrInvalidPayload
	}
	current, err := r.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil)
	if err != nil {
		return err
	}
	if current.CancelRequestedAt != nil {
		return jobs.ErrCancellationRequested
	}
	if generation != p.Generation || state == "cancelled" || state == "completed" || state == "dead" {
		_, err = r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"terminal"}`)})
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// The start command had a browser CSRF proof. The worker does not replay a
	// browser request; it rechecks only the live creator session and each exact
	// item authority before using that durable command.
	if err = r.liveBatchActor(ctx, tx, &actor); err != nil {
		if database.IsTransactionConflict(err) {
			return err
		}
		if err = r.failQueuedBatchItems(ctx, tx, p.BatchID, "authority_lost"); err != nil {
			return err
		}
		if _, err = r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"authority_lost"}`)}); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='completed',completed_at=clock_timestamp() WHERE batch_id=$1::uuid AND state NOT IN('completed','cancelled','dead')`, p.BatchID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var ids []struct {
		ordinal         int
		asset, revision string
	}
	// Presentation keeps the caller's ordinal, while issuance follows the
	// repository-wide UUID order before taking asset/source fences. That keeps
	// two overlapping batches from inventing a reverse lock order.
	rows, err := tx.Query(ctx, `SELECT i.ordinal,i.asset_id::text,i.expected_revision_id::text FROM carlina.source_mutation_batch_items i JOIN carlina.source_mutation_batch_item_states s ON s.batch_id=i.batch_id AND s.ordinal=i.ordinal WHERE i.batch_id=$1::uuid AND s.state='queued' ORDER BY i.asset_id FOR UPDATE OF s LIMIT $2`, p.BatchID, batchDriverLimit)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v struct {
			ordinal         int
			asset, revision string
		}
		if err = rows.Scan(&v.ordinal, &v.asset, &v.revision); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, v)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range ids {
		current, err = r.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil)
		if err != nil {
			return err
		}
		if current.CancelRequestedAt != nil {
			return jobs.ErrCancellationRequested
		}
		preflight, preflightErr := authorize(ctx, tx, actor, item.asset, false)
		if preflightErr != nil {
			if !batchItemUnavailable(preflightErr) {
				return preflightErr
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='unavailable' WHERE batch_id=$1::uuid AND ordinal=$2 AND state='queued'`, p.BatchID, item.ordinal); err != nil {
				return err
			}
			continue
		}
		in := Input{AssetID: item.asset, ExpectedRevisionID: item.revision, ExpectedGeneration: preflight.generation, Operation: Trash, IdempotencyKey: fmt.Sprintf("source.mutation.batch.%s.%d", p.BatchID, item.ordinal)}
		status, e := r.applyInTx(ctx, tx, actor, in, digestInput(in))
		if e != nil {
			if !batchItemUnavailable(e) {
				return e
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='unavailable' WHERE batch_id=$1::uuid AND ordinal=$2 AND state='queued'`, p.BatchID, item.ordinal); err != nil {
				return err
			}
			continue
		}
		if status.ActiveMutation == nil {
			if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='unavailable' WHERE batch_id=$1::uuid AND ordinal=$2 AND state='queued'`, p.BatchID, item.ordinal); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='issued',code=NULL,mutation_id=$3::uuid WHERE batch_id=$1::uuid AND ordinal=$2 AND state='queued'`, p.BatchID, item.ordinal, status.ActiveMutation.MutationID); err != nil {
			return err
		}
	}
	var queued int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.source_mutation_batch_item_states WHERE batch_id=$1::uuid AND state='queued'`, p.BatchID).Scan(&queued); err != nil {
		return err
	}
	if queued == 0 {
		if _, err = r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"issued"}`)}); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='completed',completed_at=clock_timestamp() WHERE batch_id=$1::uuid AND state NOT IN('completed','cancelled','dead')`, p.BatchID); err != nil {
			return err
		}
	} else {
		if err = r.enqueueBatchContinuation(ctx, tx, p.BatchID, p.Generation, p.Sequence+1); err != nil {
			return err
		}
		if _, err = r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"continued"}`)}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func batchItemUnavailable(err error) bool {
	return errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrGeneration) ||
		errors.Is(err, ErrRevision) || errors.Is(err, ErrReplayConflict) || errors.Is(err, ErrUnsupported)
}
func (r *Repository) enqueueBatchContinuation(ctx context.Context, tx pgx.Tx, id string, generation, sequence int64) error {
	key := fmt.Sprintf("source.mutation.batch.%s.%d.%d", id, generation, sequence)
	queued, err := r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: BatchJobKind, Payload: batchPayloadJSON(id, generation, sequence), Priority: 850, IdempotencyKey: key, MaxAttempts: 5})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_jobs(job_id,batch_id,generation,sequence) VALUES($1::uuid,$2::uuid,$3,$4)`, queued.Job.ID, id, generation, sequence)
	return err
}
func (r *Repository) liveBatchActor(ctx context.Context, tx pgx.Tx, a *Actor) error {
	var hash string
	err := tx.QueryRow(ctx, `SELECT s.csrf_hash FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' FOR SHARE OF s,u`, a.SessionID, a.UserID).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccessDenied
	}
	if err == nil {
		a.CSRFHash = hash
	}
	return err
}
func (r *Repository) failQueuedBatchItems(ctx context.Context, tx pgx.Tx, id, code string) error {
	_, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code=$2 WHERE batch_id=$1::uuid AND state='queued'`, id, code)
	return err
}
func (r *Repository) FailSourceMutationBatch(ctx context.Context, job jobs.Job, f jobs.Failure) (jobs.Job, error) {
	if job.Kind != BatchJobKind {
		return jobs.Job{}, ErrInvalidPayload
	}
	p, err := decodeBatchPayload(job.Payload)
	if err != nil {
		return jobs.Job{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation int64
	var state string
	err = tx.QueryRow(ctx, `SELECT generation,state FROM carlina.source_mutation_batches WHERE batch_id=$1::uuid FOR UPDATE`, p.BatchID).Scan(&generation, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		failed, failErr := r.jobs.FailTx(ctx, tx, job.CurrentLease(), f)
		if failErr != nil {
			return jobs.Job{}, failErr
		}
		return failed, tx.Commit(ctx)
	}
	if err != nil {
		return jobs.Job{}, err
	}
	var linked bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_jobs WHERE job_id=$1::uuid AND batch_id=$2::uuid AND generation=$3 AND sequence=$4)`, job.ID, p.BatchID, p.Generation, p.Sequence).Scan(&linked); err != nil {
		return jobs.Job{}, err
	}
	if !linked {
		failed, failErr := r.jobs.FailTx(ctx, tx, job.CurrentLease(), f)
		if failErr != nil {
			return jobs.Job{}, failErr
		}
		return failed, tx.Commit(ctx)
	}
	if generation != p.Generation || state == "completed" || state == "cancelled" || state == "dead" {
		completed, completeErr := r.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"stale"}`)})
		if completeErr != nil {
			return jobs.Job{}, completeErr
		}
		return completed, tx.Commit(ctx)
	}
	failed, err := r.jobs.FailTx(ctx, tx, job.CurrentLease(), f)
	if err != nil {
		return jobs.Job{}, err
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		if _, err = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='driver_failed' WHERE batch_id=$1::uuid AND state='queued'`, p.BatchID); err != nil {
			return jobs.Job{}, err
		}
		updated, updateErr := tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='dead',completed_at=clock_timestamp() WHERE batch_id=$1::uuid AND generation=$2 AND state='queued'`, p.BatchID, p.Generation)
		if updateErr != nil {
			return jobs.Job{}, updateErr
		}
		if updated.RowsAffected() != 1 {
			return jobs.Job{}, ErrGeneration
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}

type BatchReapSummary struct{ Retried, Dead, Cancelled int }

func (r *Repository) ReapExpiredSourceMutationBatches(ctx context.Context, limit int) (BatchReapSummary, error) {
	candidates, err := r.jobs.ListExpiredDomainRecoveryJobs(ctx, "source", BatchJobKind, limit)
	if err != nil {
		return BatchReapSummary{}, err
	}
	var s BatchReapSummary
	for _, job := range candidates {
		p, e := decodeBatchPayload(job.Payload)
		if e != nil {
			tx, beginErr := r.pool.Begin(ctx)
			if beginErr != nil {
				return s, beginErr
			}
			recovered, recoverErr := r.jobs.RecoverExpiredDomainJobTx(ctx, tx, job.ID, "source", BatchJobKind, job.IdempotencyKey, jobs.Failure{Code: "source.mutation_batch_invalid", Message: "source mutation batch payload is invalid", Retryable: false})
			if recoverErr == nil {
				recoverErr = tx.Commit(ctx)
			} else {
				tx.Rollback(ctx) //nolint:errcheck
			}
			if errors.Is(recoverErr, jobs.ErrLeaseLost) || errors.Is(recoverErr, jobs.ErrNotFound) {
				continue
			}
			if recoverErr != nil {
				return s, recoverErr
			}
			if recovered.State == jobs.StateDead {
				s.Dead++
			} else if recovered.State == jobs.StateCancelled {
				s.Cancelled++
			}
			continue
		}
		tx, e := r.pool.Begin(ctx)
		if e != nil {
			return s, e
		}
		var generation int64
		var state string
		rootErr := tx.QueryRow(ctx, `SELECT generation,state FROM carlina.source_mutation_batches WHERE batch_id=$1::uuid FOR UPDATE`, p.BatchID).Scan(&generation, &state)
		if rootErr != nil && !errors.Is(rootErr, pgx.ErrNoRows) {
			tx.Rollback(ctx) //nolint:errcheck
			return s, rootErr
		}
		linked := false
		if rootErr == nil {
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_jobs WHERE job_id=$1::uuid AND batch_id=$2::uuid AND generation=$3 AND sequence=$4)`, job.ID, p.BatchID, p.Generation, p.Sequence).Scan(&linked); e != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return s, e
			}
		}
		recovered, e := r.jobs.RecoverExpiredDomainJobTx(ctx, tx, job.ID, "source", BatchJobKind, job.IdempotencyKey, jobs.Failure{Code: "source.mutation_batch_lease_expired", Message: "source mutation batch worker lease expired", Retryable: true})
		if e == nil {
			current := rootErr == nil && linked && generation == p.Generation && state == "queued"
			if current && (recovered.State == jobs.StateDead || recovered.State == jobs.StateCancelled) {
				_, e = tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='driver_failed' WHERE batch_id=$1::uuid AND state='queued'`, p.BatchID)
				if e == nil {
					updated, updateErr := tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='dead',completed_at=clock_timestamp() WHERE batch_id=$1::uuid AND generation=$2 AND state='queued'`, p.BatchID, p.Generation)
					e = updateErr
					if updateErr == nil && updated.RowsAffected() != 1 {
						e = ErrGeneration
					}
				}
			}
			if e == nil {
				e = tx.Commit(ctx)
			}
		} else {
			tx.Rollback(ctx)
		}
		if errors.Is(e, jobs.ErrLeaseLost) || errors.Is(e, jobs.ErrNotFound) {
			continue
		}
		if e != nil {
			return s, e
		}
		switch recovered.State {
		case jobs.StateQueued:
			s.Retried++
		case jobs.StateDead:
			s.Dead++
		case jobs.StateCancelled:
			s.Cancelled++
		}
	}
	return s, nil
}
